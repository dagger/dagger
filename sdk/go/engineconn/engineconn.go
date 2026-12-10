package engineconn

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/Khan/genqlient/graphql"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type EngineConn interface {
	graphql.Doer
	Host() string
	Close() error
}

// StreamDoer is an EngineConn that can open streams on the session port.
// A stream is a gRPC call over HTTP/2, such as a connection to a socket.
type StreamDoer interface {
	DoStream(req *http.Request) (*http.Response, error)
}

type Config struct {
	Workdir         string
	Workspace       string
	LogOutput       io.Writer
	RunnerHost      string
	Conn            EngineConn
	VersionOverride string
	Verbosity       int
	ExtraEnv        []string
	// UnsetEnv removes inherited variables from a new CLI subprocess. ExtraEnv
	// is applied afterwards and may explicitly reintroduce a removed variable.
	// It does not affect selection of an existing session by Get.
	UnsetEnv             []string
	LoadWorkspaceModules bool
	SkipWorkspaceModules bool
}

type ConnectParams struct {
	Port         int    `json:"port"`
	SessionToken string `json:"session_token"`
}

func Get(ctx context.Context, cfg *Config) (EngineConn, error) {
	// Prefer explicitly set conn
	if cfg.Conn != nil {
		return cfg.Conn, nil
	}

	loadWorkspaceModules, err := normalizeWorkspaceModuleLoading(
		cfg.LoadWorkspaceModules,
		cfg.SkipWorkspaceModules,
	)
	if err != nil {
		return nil, err
	}
	cfg = &Config{
		Workdir:              cfg.Workdir,
		Workspace:            cfg.Workspace,
		LogOutput:            cfg.LogOutput,
		RunnerHost:           cfg.RunnerHost,
		VersionOverride:      cfg.VersionOverride,
		Verbosity:            cfg.Verbosity,
		ExtraEnv:             cfg.ExtraEnv,
		UnsetEnv:             cfg.UnsetEnv,
		LoadWorkspaceModules: loadWorkspaceModules,
	}

	// Try DAGGER_SESSION_PORT next
	conn, ok, err := FromSessionEnv()
	if err != nil {
		return nil, err
	}
	if ok {
		if cfg.Workdir != "" {
			return nil, fmt.Errorf("cannot configure workdir for existing session (please use --workdir or host.directory with absolute paths instead)")
		}
		if cfg.Workspace != "" {
			return nil, fmt.Errorf("cannot configure workspace for existing session")
		}
		if cfg.LoadWorkspaceModules {
			return nil, fmt.Errorf("cannot configure workspace module loading for existing session")
		}
		return conn, nil
	}

	// Try _EXPERIMENTAL_DAGGER_CLI_BIN next
	conn, ok, err = FromLocalCLI(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if ok {
		return conn, nil
	}

	// Fallback to downloading the CLI
	conn, err = FromDownloadedCLI(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func normalizeWorkspaceModuleLoading(loadWorkspaceModules, skipWorkspaceModules bool) (bool, error) {
	if loadWorkspaceModules && skipWorkspaceModules {
		return false, fmt.Errorf("load workspace modules and skip workspace modules are mutually exclusive")
	}
	if skipWorkspaceModules {
		return false, nil
	}
	return loadWorkspaceModules, nil
}

func fallbackSpanContext(ctx context.Context) context.Context {
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	return propagator.Extract(ctx, newEnvCarrier(true))
}

func defaultHTTPClient(p *ConnectParams) *http.Client {
	return sessionHTTPClient(p, &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port))
		},
		// Every request goes to this one host. Keep as many idle connections
		// for it as Go's default transport keeps in all, not its default of
		// 2 per host, so concurrent requests reuse them instead of dialing.
		MaxIdleConnsPerHost: 100,
	})
}

// streamHTTPClient returns a client for streams: they need HTTP/2, which the
// session port serves without TLS.
func streamHTTPClient(p *ConnectParams) *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return sessionHTTPClient(p, &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port))
		},
		Protocols: protocols,
	})
}

func sessionHTTPClient(p *ConnectParams, dialTransport *http.Transport) *http.Client {
	return &http.Client{
		Transport: RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
			r.SetBasicAuth(p.SessionToken, "")

			// detect $TRACEPARENT set by 'dagger run'
			r = r.WithContext(fallbackSpanContext(r.Context()))

			// propagate span context via headers (i.e. for Dagger-in-Dagger)
			propagator.Inject(r.Context(), propagation.HeaderCarrier(r.Header))

			return dialTransport.RoundTrip(r)
		}),
	}
}

type RoundTripperFunc func(*http.Request) (*http.Response, error)

func (f RoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
