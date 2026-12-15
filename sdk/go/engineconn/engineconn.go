package engineconn

import (
	"context"
	"encoding/json"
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

// ExtraModule describes one additional module in the client's API.
type ExtraModule struct {
	// Ref is a local path or a remote module reference.
	Ref string `json:"ref"`
	// Name overrides the module's name in the API.
	Name string `json:"name,omitempty"`
	// Main also makes the module's functions available on the query root.
	Main bool `json:"main,omitempty"`
}

// MarshalJSON also sends the old name for Main to older engines.
func (m ExtraModule) MarshalJSON() ([]byte, error) {
	type module ExtraModule
	return json.Marshal(struct {
		module
		Entrypoint bool `json:"entrypoint,omitempty"`
	}{module(m), m.Main})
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
	ExtraModules         []ExtraModule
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
	for _, m := range cfg.ExtraModules {
		if m.Ref == "" {
			return nil, fmt.Errorf("extra module requires a module ref")
		}
	}
	cfg = &Config{
		ExtraModules:         cfg.ExtraModules,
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
	conn, ok, err := fromSessionEnv(cfg)
	if err != nil {
		return nil, err
	}
	if ok {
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
	dialTransport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port))
		},
		// Every request goes to this one host. Keep as many idle connections
		// for it as Go's default transport keeps in all, not its default of
		// 2 per host, so concurrent requests reuse them instead of dialing.
		MaxIdleConnsPerHost: 100,
	}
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
