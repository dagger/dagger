package daggercmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/dagger/dagger/internal/shareauth"
	"github.com/spf13/cobra"
)

const hostProvidersName = "host-providers"

var shareCmd = &cobra.Command{
	Use:   "share MATRIX|LINK --allow IDENTITY [--as NAME]",
	Short: "Share a service with clients on the same engine",
	Long: `Share a service with clients on the same engine. Press Ctrl+C to stop sharing.

Each --allow rule grants access independently.

  - peer://ID
  - github://github.com/OWNER/REPO@BRANCH
  - gitlab://HOST/GROUP/PROJECT@BRANCH
  - user://EMAIL
  - org://ORG
  - token://ORG/TOKEN_NAME`,
	Example: "  dagger share web --allow user://bob@example.com\n  dagger -m core share host-providers --only-endpoint mac --allow github://github.com/acme/app@main",
	GroupID: "daily",
	Args:    cobra.ExactArgs(1),
	RunE:    runShare,
}

func init() {
	flags := shareCmd.Flags()
	flags.String("as", "", "Shared name (defaults to the service name)")
	flags.StringArray("allow", nil, "Grant access to an `identity` (repeat for more)")
	flags.StringArray("allow-secret", nil, "Allow an exact op:// reference on the secrets endpoint (repeat for more)")
	flags.StringArray("only-endpoint", nil, "Share only this endpoint (repeat for more, required for host providers and endpoints without TCP bindings)")
	// Keep commands from the first preview working.
	flags.StringArray("endpoint", nil, "")
	_ = flags.MarkHidden("endpoint")
}

func runShare(cmd *cobra.Command, args []string) error {
	name, _ := cmd.Flags().GetString("as")
	values, _ := cmd.Flags().GetStringArray("allow")
	rules, err := shareRules(cmd.Context(), values)
	if err != nil {
		return err
	}
	recipient := strings.Join(values, ", ")
	endpoints, _ := cmd.Flags().GetStringArray("only-endpoint")
	if cmd.Flags().Changed("endpoint") {
		if cmd.Flags().Changed("only-endpoint") {
			return errors.New("cannot combine --endpoint and --only-endpoint")
		}
		endpoints, _ = cmd.Flags().GetStringArray("endpoint")
	}
	if isCoreModuleSelected() {
		if args[0] != hostProvidersName && args[0] != "providers" {
			return errors.New("use -m core share host-providers to share host providers")
		}
		if len(endpoints) == 0 {
			return errors.New("select each host provider to share with --only-endpoint")
		}
	}
	params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, args)
	if err != nil {
		return err
	}
	refs, _ := cmd.Flags().GetStringArray("allow-secret")
	sharesSecrets := isCoreModuleSelected() && slices.Contains(endpoints, "secrets")
	if sharesSecrets != (len(refs) > 0) {
		return errors.New("use --allow-secret with -m core share host-providers --only-endpoint secrets")
	}
	if err := client.ValidateSharedSecrets(refs); err != nil {
		return err
	}
	params.SharedSecrets = refs
	if _, err := clientidentity.Load(); err != nil {
		return err
	}
	// Capture stdout before the engine redirects command output into the trace.
	// The recipient needs the address while this command is still running.
	out := cmd.OutOrStdout()
	return withArtifactEngine(cmd.Context(), params, func(ctx context.Context, c *client.Client) error {
		id, defaultName, err := serviceToShare(ctx, c, cmd, args)
		if err != nil {
			return err
		}
		name := cmp.Or(name, defaultName)
		if !client.ValidShareName(name) {
			return errors.New("use --as to specify a name with up to 63 lowercase letters, digits or internal hyphens")
		}
		request := engine.ShareServiceRequest{ServiceID: string(id), Name: name, Allow: rules, Endpoints: endpoints}
		data, err := json.Marshal(request)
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
		if err := printShare(out, granted, name, recipient, isCoreModuleSelected()); err != nil {
			return err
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

func printShare(out io.Writer, granted engine.ServiceShare, name, recipient string, providers bool) error {
	owner, err := clientidentity.PeerID(granted.Owner)
	if err != nil {
		return err
	}
	for _, ep := range granted.Endpoints {
		if !client.ValidShareName(ep) {
			return errors.New("invalid endpoint in share response")
		}
	}
	fmt.Fprintf(out, "Sharing %s (%s) with %s\n", name, strings.Join(granted.Endpoints, ", "), recipient)
	if strings.Contains(recipient, "gitlab://") {
		fmt.Fprintf(out, "GitLab CI job settings\n  id_tokens:\n    DAGGER_OIDC_TOKEN:\n      aud: %s\n", shareauth.Audience(granted.Owner, name))
	}
	if strings.Contains(recipient, "github://") {
		fmt.Fprintln(out, "Give the GitHub Actions job id-token: write permission.")
	}
	address := owner + "::" + name
	if providers {
		var flags []string
		for _, endpoint := range granted.Endpoints {
			switch endpoint {
			case "registry-auth":
				flags = append(flags, "--default-registry-auth-provider "+address)
			case "secrets":
				flags = append(flags, "--secret-provider op="+address)
			default:
				flags = append(flags, "--"+endpoint+"-provider "+address)
			}
		}
		fmt.Fprintf(out, "Run on the recipient machine\n  dagger %s check\n", strings.Join(flags, " "))
	} else if granted.Tunnel {
		fmt.Fprintf(out, "Run on the recipient machine\n  dagger start %s\n", address)
	} else {
		fmt.Fprintf(out, "Shared service address: %s\n", address)
	}
	fmt.Fprintln(out, "Press Ctrl+C to stop sharing.")
	return nil
}

// Leave socket URLs (including IPv6 literals) and artifact links alone.
func splitPeerAddress(address string) (string, string, bool) {
	owner, name, ok := strings.Cut(address, "::")
	return owner, name, ok && (strings.HasPrefix(owner, "sha256:") || !strings.ContainsAny(owner, "/:=?#[]"))
}

func startSharedService(ctx context.Context, address string) error {
	peer, name, ok := splitPeerAddress(address)
	if !ok || !client.ValidShareName(name) {
		return errors.New("expected PEER::NAME")
	}
	owner, err := clientidentity.ParsePeerID(peer)
	if err != nil {
		return err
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

func serviceToShare(ctx context.Context, c *client.Client, cmd *cobra.Command, args []string) (core.ID, string, error) {
	if isCoreModuleSelected() {
		id, err := core.NewQuery(c.Dagger()).Host().Providers().ID(ctx)
		return id, hostProvidersName, err
	}
	dag := c.Dagger()
	ws := core.NewQuery(dag).CurrentWorkspace()
	all, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, true)
	if err != nil {
		return "", "", err
	}
	services, err := commandArtifactTargets(ctx, dag, ws, cmd, all)
	if err != nil {
		return "", "", err
	}
	ctx = artifactExecutionContext(ctx)
	results, err := evaluateArtifacts(ctx, dag, services, false, 0)
	if err != nil {
		return "", "", err
	}
	if err := artifactResultErrors(results); err != nil {
		return "", "", err
	}
	if len(results) != 1 || results[0].Value == nil || results[0].Value.Type != "Service" {
		return "", "", errors.New("select exactly one service to share")
	}

	var name string
	if path := results[0].Artifact.Path; len(path) > 0 {
		name = cliName(path[len(path)-1])
	}
	return results[0].Value.ID, name, nil
}
