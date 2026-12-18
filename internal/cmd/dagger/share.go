package daggercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/spf13/cobra"
)

var shareCmd = &cobra.Command{
	Use:     "share MATRIX|LINK --as NAME --allow-peer FINGERPRINT",
	Short:   "Give one peer access to a service on the same engine until you stop this command",
	GroupID: "daily",
	Args:    cobra.ExactArgs(1),
	RunE:    runShare,
}

func init() {
	flags := shareCmd.Flags()
	flags.String("as", "", "Name for the shared service")
	flags.String("allow-peer", "", "Recipient fingerprint from dagger identity")
	flags.StringArray("endpoint", nil, "Share only this named endpoint (repeat for more, required for endpoints without TCP bindings)")
}

func runShare(cmd *cobra.Command, args []string) error {
	name, _ := cmd.Flags().GetString("as")
	peer, _ := cmd.Flags().GetString("allow-peer")
	endpoints, _ := cmd.Flags().GetStringArray("endpoint")
	if name == "" || !clientidentity.ValidFingerprint(peer) {
		return errors.New("provide --as NAME and --allow-peer with the recipient's dagger identity fingerprint")
	}
	params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, args)
	if err != nil {
		return err
	}
	if _, err := clientidentity.Load(); err != nil {
		return err
	}
	// Capture stdout before the engine redirects command output into the trace.
	// The recipient needs the address while this command is still running.
	out := cmd.OutOrStdout()
	return withArtifactEngine(cmd.Context(), params, func(ctx context.Context, c *client.Client) error {
		dag := c.Dagger()
		ws := core.NewQuery(dag).CurrentWorkspace()
		all, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, true)
		if err != nil {
			return err
		}
		services, err := commandArtifactTargets(ctx, dag, ws, cmd, all)
		if err != nil {
			return err
		}
		ctx = artifactExecutionContext(ctx)
		results, err := evaluateArtifacts(ctx, dag, services, false, 0)
		if err != nil {
			return err
		}
		if err := artifactResultErrors(results); err != nil {
			return err
		}
		if len(results) != 1 || results[0].Value == nil || results[0].Value.Type != "Service" {
			return errors.New("select exactly one service to share")
		}
		data, err := json.Marshal(engine.ShareServiceRequest{ServiceID: string(results[0].Value.ID), Name: name, AllowPeer: peer, Endpoints: endpoints})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dagger"+engine.ShareServiceEndpoint, bytes.NewReader(data))
		if err != nil {
			return err
		}
		resp, err := client.EngineConn(c).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return fmt.Errorf("share service: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		var granted engine.ServiceShare
		if err := json.NewDecoder(resp.Body).Decode(&granted); err != nil {
			return err
		}
		fmt.Fprintf(out, "Sharing %s (%s) with %s\n", name, strings.Join(granted.Endpoints, ", "), peer)
		if granted.Tunnel {
			fmt.Fprintf(out, "Run on the recipient machine\n  dagger start %s::%s\n", granted.Owner, name)
		} else {
			fmt.Fprintf(out, "Shared service address: %s::%s\n", granted.Owner, name)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		return errors.New("service sharing stopped")
	})
}

func startSharedService(ctx context.Context, address string) error {
	owner, name, _ := strings.Cut(address, "::")
	if !clientidentity.ValidFingerprint(owner) || name == "" {
		return errors.New("expected FINGERPRINT::NAME")
	}
	if _, err := clientidentity.Load(); err != nil {
		return err
	}
	return withEngine(ctx, client.Params{SkipWorkspaceModules: true}, func(ctx context.Context, c *client.Client) error {
		imported, watch, err := c.ImportService(ctx, owner, name)
		if err != nil {
			return err
		}
		defer watch.Close()
		tunnelCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		go func() {
			_, err := io.Copy(io.Discard, watch)
			if err == nil {
				err = errors.New("service sharing stopped")
			}
			cancel(err)
		}()
		dag := c.Dagger()
		id := core.ID(imported.ServiceID)
		service := core.Ref[*core.Service](core.NewQuery(dag), id)
		eps, err := serviceEndpoints(tunnelCtx, dag, id)
		if err != nil {
			return err
		}
		service, eps, err = automaticStartService(address, service, eps, map[int]string{})
		if err != nil {
			return err
		}
		err = runServiceTunnel(tunnelCtx, dag, address, service, eps)
		if ctx.Err() == nil && tunnelCtx.Err() != nil {
			return context.Cause(tunnelCtx)
		}
		return err
	})
}
