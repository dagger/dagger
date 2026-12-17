package daggercmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

var (
	sessionLabels               = enginetel.NewLabelFlag()
	sessionVersion              string
	sessionExtraModules         []string
	sessionLoadWorkspaceModules bool
	sessionSkipWorkspaceModules bool
	sessionWorkspace            string
)

func sessionCmd() *cobra.Command {
	return newSessionCmd(true)
}

var apiSessionCmd = newSessionCmd(true)
var sessionAliasCmd = newSessionCmd(true)

func newSessionCmd(hidden bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "session [options]",
		Long:         "WARNING: this is an internal-only command used by Dagger SDKs to communicate with the Dagger Engine. It is not intended to be used by humans directly.",
		Hidden:       hidden,
		RunE:         EngineSession,
		SilenceUsage: true,
		Annotations: map[string]string{
			showFinalProgressKey: "true",
			// SDKs spawn `dagger session` and pipe its stderr to the user's
			// log output as the live progress stream. The report frontend
			// renders only once at exit -- for a long-lived session that
			// leaves the stream empty the whole run -- so keep the streaming
			// plain frontend.
			progressDefaultKey: "plain",
		},
	}
	cmd.Flags().StringArrayVar(&sessionExtraModules, "extra-module", nil, "load a module for this client (one JSON object per flag)")
	cmd.Flags().StringVar(&sessionVersion, "version", "", "")
	// This is not used by kept for backward compatibility.
	// We don't want SDKs failing because this flag is not defined.
	cmd.Flags().Var(&sessionLabels, "label", "label that identifies the source of this session (e.g, --label 'dagger.io/sdk.name:python' --label 'dagger.io/sdk.version:0.5.2' --label 'dagger.io/sdk.async:true')")
	cmd.Flags().StringVarP(&sessionWorkspace, "workspace", "W", "", "select the workspace to load")
	cmd.Flags().BoolVar(&sessionLoadWorkspaceModules, "load-workspace-modules", false, "load workspace modules")
	cmd.Flags().BoolVar(&sessionSkipWorkspaceModules, "skip-workspace-modules", false, "skip loading workspace modules")
	cmd.Flags().BoolVar(&sessionPromptQueue, "prompt-queue", false, sessionPromptQueueUsage)
	return cmd
}

// sessionPromptQueueUsage documents the prompt queue protocol for the
// processes that start `dagger session`; engine/server/prompt_queue.go has
// the full JSON shapes.
const sessionPromptQueueUsage = `answer this session's prompts over HTTP instead of failing them for lack of a terminal.
Approvals (e.g. an agent's git push) and questions (Query.prompt) wait, however long, until answered or canceled.
On the session port, with the session token as the basic auth username:
  GET /v1/prompts: {"prompts":[{"id","type","kind","title","message","requester","traceId","spanId","persistentKey","createdAt",<type>:{...}}]};
    type is boolean, string, secret, choice or approval. With "Accept: text/event-stream", SSE "added" (data: a prompt)
    and "removed" (data: {"id","reason"}) events, starting with the pending prompts.
  POST /v1/prompts/{id}: {"boolean":true} | {"string":"..."} | {"secret":"..."} | {"choice":{"id","other","notes"}} |
    {"approval":"deny"|"once"|"session"|"forever"}; 204 accepted, 400 invalid, 404 unknown, 409 already answered or canceled.
"forever" lasts the session: remembering it beyond is the caller's, under persistentKey`

// sessionPromptQueue is --prompt-queue (see sessionPromptQueueUsage).
var sessionPromptQueue bool

type connectParams struct {
	Port         int    `json:"port"`
	SessionToken string `json:"session_token"`
}

func EngineSession(cmd *cobra.Command, args []string) error {
	// discard SIGPIPE, which can happen when stdout or stderr are closed
	// (possibly from the spawning process going away)
	//
	// see https://pkg.go.dev/os/signal#hdr-SIGPIPE for more info
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	ctx := cmd.Context()
	if silent {
		// SDK callers with no progress consumer use silent sessions. Keep the
		// frontend lifecycle, but do not install its retaining dagui exporters;
		// independent exporters such as Dagger Cloud remain configured.
		ctx = withoutFrontendTelemetry(ctx)
	}

	sessionToken, err := uuid.NewRandom()
	if err != nil {
		return err
	}

	signalCh := make(chan os.Signal, 1)
	signal.Notify(signalCh, syscall.SIGINT, syscall.SIGTERM)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}

	// shutdown if requested via signal
	go func() {
		<-signalCh
		l.Close()
	}()

	// shutdown if our parent closes stdin
	go func() {
		io.Copy(io.Discard, os.Stdin)
		l.Close()
	}()

	port := l.Addr().(*net.TCPAddr).Port

	params, err := sessionClientParams(sessionToken.String())
	if err != nil {
		return err
	}

	return withEngine(ctx, params, func(ctx context.Context, sess *client.Client) error {
		// Requests maintain their original trace context from the client, rather
		// than appearing beneath the dagger session span, so in order to see any
		// logs we need to reveal everything.
		Frontend.RevealAllSpans()

		srv := sessionServer(ctx, sess)

		paramBytes, err := json.Marshal(connectParams{
			Port:         port,
			SessionToken: sessionToken.String(),
		})
		if err != nil {
			return err
		}
		paramBytes = append(paramBytes, '\n')
		go func() {
			if _, err := os.Stdout.Write(paramBytes); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), err)
				l.Close()
			}
		}()

		err = srv.Serve(l)
		// if error is "use of closed network connection", it's expected
		if err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}
		return nil
	})
}

func sessionClientParams(secretToken string) (client.Params, error) {
	if sessionLoadWorkspaceModules && sessionSkipWorkspaceModules {
		return client.Params{}, fmt.Errorf("--load-workspace-modules and --skip-workspace-modules are mutually exclusive")
	}
	if sessionPromptQueue && client.NestedSession() {
		// The engine never queues a nested client's prompts: they go
		// where the session it joins asks them.
		return client.Params{}, fmt.Errorf("--prompt-queue needs a session of its own, not one joining the session of DAGGER_SESSION_PORT")
	}

	params := client.Params{
		SecretToken:          secretToken,
		Version:              sessionVersion,
		LoadWorkspaceModules: sessionLoadWorkspaceModules,
		PromptQueue:          sessionPromptQueue,
	}
	if sessionWorkspace != "" {
		params.Workspace = &sessionWorkspace
	}
	for _, raw := range sessionExtraModules {
		var module engine.ExtraModule
		if err := json.Unmarshal([]byte(raw), &module); err != nil {
			return client.Params{}, fmt.Errorf("invalid --extra-module: %w", err)
		}
		if module.Ref == "" {
			return client.Params{}, fmt.Errorf("--extra-module requires a module ref")
		}
		params.ExtraModules = append(params.ExtraModules, module)
	}
	if err := applyWorkspaceClientParams(&params); err != nil {
		return client.Params{}, err
	}
	return params, nil
}
