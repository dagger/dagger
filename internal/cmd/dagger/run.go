package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	telemetry "github.com/dagger/otel-go"
)

var apiWithSessionCmd = &cobra.Command{
	Use:     "with-session [options] <command>...",
	Aliases: []string{"exec"},
	Short:   "Run a command with a connected Dagger API session (DAGGER_SESSION_PORT/TOKEN injected)",
	Long: strings.ReplaceAll(
		`Run an external command with a live Dagger API session attached.

´DAGGER_SESSION_PORT´ and ´DAGGER_SESSION_TOKEN´ are injected into the
command's environment so the command can talk to the engine directly.
Progress is rendered live in the TUI.

For example:
´´´shell
jq -n '{query:"{container{id}}"}' | \
  dagger api with-session sh -c 'curl -s \
    -u $DAGGER_SESSION_TOKEN: \
    -H "content-type:application/json" \
    -d @- \
    http://127.0.0.1:$DAGGER_SESSION_PORT/query'
´´´`,
		"´",
		"`",
	),
	Example: strings.TrimSpace(`
dagger api with-session go run main.go
dagger api with-session node index.mjs
dagger api with-session python main.py
`,
	),
	RunE:         Run,
	Args:         cobra.MinimumNArgs(1),
	SilenceUsage: true,
	Annotations: map[string]string{
		printTraceLinkKey:    "true",
		showFinalProgressKey: "true",
		// Keep `dagger api exec` working for CLI 1.0 beta users. The command
		// was documented in v1.0.0-beta.4 through v1.0.0-beta.7 before being
		// renamed to `dagger api with-session` for v1.0.0-beta.8.
		hiddenAliasesAnnotation: "exec",
	},
}

var runCmd = &cobra.Command{
	Use:          "run [options] <command>...",
	Hidden:       true,
	RunE:         Run,
	Args:         cobra.MinimumNArgs(1),
	SilenceUsage: true,
	Annotations: map[string]string{
		printTraceLinkKey:    "true",
		showFinalProgressKey: "true",
	},
}

var waitDelay time.Duration
var runFocus bool
var runLoadWorkspaceModules bool
var runVersion string

func init() {
	// don't require -- to disambiguate subcommand flags
	apiWithSessionCmd.Flags().SetInterspersed(false)
	runCmd.Flags().SetInterspersed(false)

	apiWithSessionCmd.Flags().DurationVar(
		&waitDelay,
		"cleanup-timeout",
		10*time.Second,
		"max duration to wait between SIGTERM and SIGKILL on interrupt",
	)
	runCmd.Flags().DurationVar(
		&waitDelay,
		"cleanup-timeout",
		10*time.Second,
		"max duration to wait between SIGTERM and SIGKILL on interrupt",
	)

	apiWithSessionCmd.Flags().BoolVar(&runFocus, "focus", false, "Only show output for focused commands.")
	runCmd.Flags().BoolVar(&runFocus, "focus", false, "Only show output for focused commands.")
	apiWithSessionCmd.Flags().BoolVar(&runLoadWorkspaceModules, "load-workspace-modules", false, "load workspace modules")
	runCmd.Flags().BoolVar(&runLoadWorkspaceModules, "load-workspace-modules", false, "load workspace modules")
	if err := apiWithSessionCmd.Flags().MarkHidden("load-workspace-modules"); err != nil {
		fmt.Fprintln(stderr, "Error hiding flag: load-workspace-modules", err)
		os.Exit(1)
	}
	if err := runCmd.Flags().MarkHidden("load-workspace-modules"); err != nil {
		fmt.Fprintln(stderr, "Error hiding flag: load-workspace-modules", err)
		os.Exit(1)
	}
	apiWithSessionCmd.Flags().StringVar(&runVersion, "version", "", "client version the run's own client, and SDK clients that reuse its session, announce to the engine")
	runCmd.Flags().StringVar(&runVersion, "version", "", "client version the run's own client, and SDK clients that reuse its session, announce to the engine")
	if err := apiWithSessionCmd.Flags().MarkHidden("version"); err != nil {
		fmt.Fprintln(stderr, "Error hiding flag: version", err)
		os.Exit(1)
	}
	if err := runCmd.Flags().MarkHidden("version"); err != nil {
		fmt.Fprintln(stderr, "Error hiding flag: version", err)
		os.Exit(1)
	}
}

func Run(cmd *cobra.Command, args []string) error {
	if isPrintTraceLinkEnabled(cmd.Annotations) {
		cmd.SetContext(idtui.WithPrintTraceLink(cmd.Context(), true))
	}

	err := run(cmd, args)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "run canceled")
			return idtui.ExitError{OriginalCode: 2}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return idtui.ExitError{OriginalCode: exitErr.ExitCode()}
		}
		return err
	}

	return nil
}

func sessionProxyEnv(env []string, port, token string) []string {
	// This is a CLI proxy, not the exec's attachable-capable endpoint, even
	// when this command itself runs inside a privileged exec. os/exec keeps
	// the last value of each variable when constructing the subprocess env.
	return append(env,
		"DAGGER_SESSION_PORT="+port,
		"DAGGER_SESSION_TOKEN="+token,
		engine.NestedClientIDEnv+"=",
	)
}

func run(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()

	u, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("generate uuid: %w", err)
	}
	sessionToken := u.String()

	// Proxy OTel to the CLI and out through its locally configured exporters
	// so that it makes it to the TUI and into Cloud without having to also
	// configure the underlying command.
	otelEnv, err := setupTelemetryProxy(ctx)
	if err != nil {
		return fmt.Errorf("setup telemetry proxy: %w", err)
	}

	return withEngine(ctx, runClientParams(sessionToken), func(ctx context.Context, engineClient *client.Client) error {
		sessionL, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return fmt.Errorf("session listen: %w", err)
		}
		defer sessionL.Close()

		sessionPort := fmt.Sprintf("%d", sessionL.Addr().(*net.TCPAddr).Port)
		env := sessionProxyEnv(os.Environ(), sessionPort, sessionToken)
		env = append(env, telemetry.PropagationEnv(ctx)...)
		env = append(env, otelEnv...)

		subCmd := exec.CommandContext(ctx, args[0], args[1:]...) // #nosec

		subCmd.Env = env

		// allow piping to the command
		subCmd.Stdin = stdin

		// NB: go run lets its child process roam free when you interrupt it, so
		// make sure they all get signalled. (you don't normally notice this in a
		// shell because Ctrl+C sends to the process group.)
		ensureChildProcessesAreKilled(subCmd)

		srv := sessionServer(ctx, engineClient)
		go srv.Serve(sessionL)

		var cmdErr error
		if !silent {
			if stdoutIsTTY {
				subCmd.Stdout = cmd.OutOrStdout()
			} else {
				subCmd.Stdout = stdout
			}

			if stderrIsTTY {
				subCmd.Stderr = cmd.ErrOrStderr()
			} else {
				subCmd.Stderr = stderr
			}

			cmdErr = subCmd.Run()
		} else {
			subCmd.Stdout = stdout
			subCmd.Stderr = stderr
			cmdErr = subCmd.Run()
		}

		return cmdErr
	})
}

func runClientParams(sessionToken string) client.Params {
	return client.Params{
		SecretToken:          sessionToken,
		Version:              runVersion,
		LoadWorkspaceModules: runLoadWorkspaceModules,
	}
}

// sessionServer serves the session of `dagger run` or `dagger session` to
// child processes. It speaks unencrypted HTTP/2 as well as HTTP/1, since
// HTTP/2 is the only protocol of a Dagger CLI's engine client.
func sessionServer(ctx context.Context, sess http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Handler: sess,
		// NOTE: no ReadHeaderTimeout (gosec G112) — see cmd/engine/main.go. On
		// Go >= 1.26.6 it becomes a hard lifetime cap on unencrypted HTTP/2
		// connections.
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
		Protocols: protocols,
		HTTP2:     engine.SessionHTTP2Config(),
	}
}

// setupTelemetryProxy creates an OpenTelemetry proxy server and returns
// environment variables so that child processes can export to it.
func setupTelemetryProxy(ctx context.Context) ([]string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to create telemetry proxy listener: %w", err)
	}

	otelProto := "http/protobuf"
	otelEndpoint := "http://" + listener.Addr().String()

	mux := http.NewServeMux()

	// Handle traces
	mux.HandleFunc("/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		body, bodyErr := io.ReadAll(r.Body)
		if bodyErr != nil {
			http.Error(w, bodyErr.Error(), http.StatusBadRequest)
			return
		}
		var req coltracepb.ExportTraceServiceRequest
		if unmarshalErr := proto.Unmarshal(body, &req); unmarshalErr != nil {
			http.Error(w, unmarshalErr.Error(), http.StatusBadRequest)
			return
		}

		enginetel.NormalizeTraceRequest(&req) // child processes post arbitrary OTLP
		spans := telemetry.SpansFromPB(req.ResourceSpans)
		forwarder := telemetry.SpanForwarder{Processors: telemetry.SpanProcessors}
		if exportErr := forwarder.ExportSpans(r.Context(), spans); exportErr != nil {
			http.Error(w, exportErr.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	// Handle logs
	mux.HandleFunc("/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		body, bodyErr := io.ReadAll(r.Body)
		if bodyErr != nil {
			http.Error(w, bodyErr.Error(), http.StatusBadRequest)
			return
		}
		var req collogspb.ExportLogsServiceRequest
		if unmarshalErr := proto.Unmarshal(body, &req); unmarshalErr != nil {
			http.Error(w, unmarshalErr.Error(), http.StatusBadRequest)
			return
		}
		enginetel.NormalizeLogsRequest(&req)
		forwarder := telemetry.LogForwarder{Processors: telemetry.LogProcessors}
		if exportErr := telemetry.ReexportLogsFromPB(r.Context(), forwarder, req.GetResourceLogs()); exportErr != nil {
			http.Error(w, exportErr.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	// Handle metrics
	mux.HandleFunc("/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		body, bodyErr := io.ReadAll(r.Body)
		if bodyErr != nil {
			http.Error(w, bodyErr.Error(), http.StatusBadRequest)
			return
		}
		var req colmetricspb.ExportMetricsServiceRequest
		if unmarshalErr := proto.Unmarshal(body, &req); unmarshalErr != nil {
			http.Error(w, unmarshalErr.Error(), http.StatusBadRequest)
			return
		}
		enginetel.NormalizeMetricsRequest(&req)
		if exportErr := enginetel.ReexportMetricsFromPB(r.Context(), telemetry.MetricExporters, &req); exportErr != nil {
			http.Error(w, exportErr.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	// Start serving in the background
	server := &http.Server{Handler: mux}

	go func() {
		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			slog.Warn("failed to serve telemetry proxy", "error", serveErr)
		}
	}()

	// Clean up when the context is canceled
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	otelEnv := []string{
		engine.OTelExporterProtocolEnv + "=" + otelProto,
		engine.OTelExporterEndpointEnv + "=" + otelEndpoint,
		engine.OTelTracesProtocolEnv + "=" + otelProto,
		engine.OTelTracesEndpointEnv + "=" + otelEndpoint + "/v1/traces",
		// Indicate that the /v1/trace endpoint accepts live telemetry.
		engine.OTelTracesLiveEnv + "=1",
		// Dagger sets up log+metric exporters too. Explicitly set them
		// so things can detect support for it.
		engine.OTelLogsProtocolEnv + "=" + otelProto,
		engine.OTelLogsEndpointEnv + "=" + otelEndpoint + "/v1/logs",
		engine.OTelMetricsProtocolEnv + "=" + otelProto,
		engine.OTelMetricsEndpointEnv + "=" + otelEndpoint + "/v1/metrics",
	}
	// Signal-specific exporter selection enables auto-configuring SDKs; endpoint
	// vars alone are not enough. Preserve an explicit user setting, e.g. "none".
	if _, ok := os.LookupEnv(engine.OTelTracesExporterEnv); !ok {
		otelEnv = append(otelEnv, engine.OTelTracesExporterEnv+"=otlp")
	}
	return otelEnv, nil
}
