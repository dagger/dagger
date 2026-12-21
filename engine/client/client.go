package client

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/Khan/genqlient/graphql"
	"github.com/dagger/dagger/engine/session/sockets"
	controlapi "github.com/dagger/dagger/internal/buildkit/api/services/control"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	bkauth "github.com/dagger/dagger/internal/buildkit/session/auth"
	"github.com/dagger/dagger/internal/buildkit/session/auth/authprovider"
	"github.com/dagger/dagger/internal/buildkit/session/filesync"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/docker/cli/cli/config"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vito/go-sse/sse"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"golang.org/x/net/http2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"dagger.io/dagger"
	"github.com/dagger/dagger/analytics"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/drivers"
	"github.com/dagger/dagger/engine/client/imageload"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/session/h2c"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/pipe"
	"github.com/dagger/dagger/engine/session/prompt"
	"github.com/dagger/dagger/engine/session/store"
	"github.com/dagger/dagger/engine/session/terminal"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/cloud/auth"
	telemetry "github.com/dagger/otel-go"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

type SessionAttachable interface {
	Register(*grpc.Server)
}

const (
	// cache configs that should be applied to be import and export
	cacheConfigEnvName = "_EXPERIMENTAL_DAGGER_CACHE_CONFIG"
	// cache configs for imports only
	cacheImportsConfigEnvName = "_EXPERIMENTAL_DAGGER_CACHE_IMPORT_CONFIG"
	// cache configs for exports only
	cacheExportsConfigEnvName = "_EXPERIMENTAL_DAGGER_CACHE_EXPORT_CONFIG"
	// allow enabling scale-out of checks to support cloud
	enableChecksScaleOutEnvName = "_EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT"
	// cloudClaimIDEnvName carries the Dagger Cloud claim identifier to a
	// client connected straight to an assigned engine; a Cloud connector
	// carries its own.
	cloudClaimIDEnvName = "DAGGER_CLOUD_CLAIM_ID"
	// shutdown timeout, default is 10s
	shutdownTimeoutEnvName = "_EXPERIMENTAL_DAGGER_SHUTDOWN_TIMEOUT"
)

type Params struct {
	// IdentityTokens are short-lived credentials for service imports only.
	// Never copy them into ClientMetadata or forward them to nested clients.
	IdentityTokens []string `json:"-"`
	// ShareCredentials obtains audience-specific credentials if the initial
	// import was denied. Arguments are the audience and local peer fingerprint.
	ShareCredentials func(context.Context, string, string) []string `json:"-"`

	DefaultProviders DefaultProviders
	SharedSecrets    []string

	// The id to connect to the API server with. If blank, will be set to a
	// new random value.
	ID string

	// The id of the session to connect to, or if blank a new one should be started.
	SessionID string

	Version string

	SecretToken string

	RunnerHost string // host of dagger engine runner serving buildkit apis

	CloudURLCallback func(context.Context, string, string, bool)

	EngineTrace   sdktrace.SpanExporter
	EngineLogs    sdklog.Exporter
	EngineMetrics []sdkmetric.Exporter

	// EngineTraceWithoutCloud, EngineLogsWithoutCloud and
	// EngineMetricsWithoutCloud replace EngineTrace, EngineLogs and
	// EngineMetrics when the engine publishes the session's telemetry to Dagger
	// Cloud itself (EngineCloudTelemetry): the same destinations, without this
	// client's Cloud exporters.
	EngineTraceWithoutCloud   sdktrace.SpanExporter
	EngineLogsWithoutCloud    sdklog.Exporter
	EngineMetricsWithoutCloud []sdkmetric.Exporter

	// Log level (0 = INFO)
	LogLevel slog.Level

	Interactive        bool
	InteractiveCommand []string

	WithTerminal terminal.WithTerminalFunc
	ConfirmXcode mac.ConfirmXcodeFunc

	DesktopCredentials mac.DesktopCredentialsHandler

	AllowedLLMModules []string

	PromptHandler prompt.PromptHandler
	// PromptQueue has the engine queue the prompts this client owns, for it
	// to answer over HTTP (/v1/prompts), instead of asking PromptHandler.
	PromptQueue bool
	// CLI helper for client-local SSH key unlocking; not a general command hook.
	SSHAskpassExecutable string

	Stdin  io.Reader
	Stdout io.Writer

	ImageLoaderBackend imageload.Backend

	Module       string
	ExtraModules []engine.ExtraModule
	Function     string
	ExecCmd      []string
	// GitRemote and WorkspacePath tell Dagger Cloud the repository and the
	// workspace in it that the client runs in, when it requests an engine.
	GitRemote     string
	WorkspacePath string

	EagerRuntime bool

	LoadWorkspaceModules bool
	SingleQuery          bool

	SkipWorkspaceModules bool

	SuppressCompatWorkspaceWarning bool

	// Workspace explicitly declares workspace binding for this client.
	Workspace *string

	// WorkspaceEnv explicitly selects the workspace environment overlay for this client.
	WorkspaceEnv *string

	// UserConfigPath is the caller-host path to the user-level Dagger config
	// file, read by the engine for user-level workspace overrides.
	UserConfigPath string

	// LLMConfig is this client's LLM routing configuration; credentials in
	// it are secret URIs the engine resolves against this client.
	LLMConfig *engine.LLMConfig

	// WorkspaceModuleScope hints at the workspace module this client's first
	// schema introspection targets (the leading CLI command token, unresolved).
	WorkspaceModuleScope string

	CloudAuth           *auth.Cloud
	EnableCloudScaleOut bool

	// EngineCloudTelemetry asks the engine to publish the session's telemetry
	// to Dagger Cloud itself, with CloudAuth, at CloudURL, instead of this
	// client forwarding it. The engine refreshes an expiring OAuth token from
	// CloudCredentialsPath on this client's host and writes it back there.
	EngineCloudTelemetry bool
	CloudURL             string
	CloudCredentialsPath string

	// EngineLogsPresence asks the engine's log push to omit display text
	// (GET /v1/logs?display=presence): EngineLogs then receives every other
	// record plus one body-less presence record per span with logs, and the
	// frontend reads display text on demand with QueryLogs. Set it only when
	// nothing receiving EngineLogs needs display text but a frontend that
	// reads it on demand. The client still asks only an engine that serves
	// the mode and stores the client's own telemetry (IngestsTelemetry: the
	// frontend reads the client's own display text from the store too), and,
	// with EngineCloudTelemetry, only one that confirmed it publishes to
	// Cloud itself; LogsPresence reports the outcome.
	EngineLogsPresence bool

	// Profile enables engine wall-clock profiling (wcprof) for this session.
	Profile bool
	// ProfileEBPF names the eBPF programs to profile the session with.
	ProfileEBPF []string

	// HostPolicy limits what this client does on its host for the engine.
	// Nil serves every host request. See HostPolicy.
	HostPolicy *HostPolicy
}

type Client struct {
	sharingPeer   string
	nativeServers sockets.Router
	Params

	eg *errgroup.Group

	connector   drivers.Connector
	imageLoader *imageload.Loader

	internalCtx    context.Context
	internalCancel context.CancelCauseFunc

	closeCtx      context.Context
	closeRequests context.CancelCauseFunc
	closeMu       sync.RWMutex

	// closing is set when Close starts. The engine closes the session
	// attachables connection as part of an orderly shutdown, which must not be
	// mistaken for a lost session.
	closing atomic.Bool
	// interruptStopTimeout is how long the engine gives an interrupted
	// session's work to stop gracefully (Interrupt). Shutdown waits for it on
	// top of its own timeout.
	interruptStopTimeout atomic.Int64
	// sessionLost is the cause recorded when the engine closed the session
	// attachables connection before Close started. The engine retires the
	// session when it does that, so every later request fails with this cause.
	sessionLost atomic.Pointer[error]

	// hostPolicy enforces Params.HostPolicy. Nil when there is no policy.
	hostPolicy *hostPolicyEnforcer

	telemetry *errgroup.Group
	// telemetryHTTP is the subscriptions' transport, which outlives Close's
	// request cancellation; live log queries use it too.
	telemetryHTTP *httpClient
	// telemetryFeatures lists the live telemetry features the engine named
	// on its trace subscription, and logsPresence whether the log push omits
	// display text. Both are settled before Connect returns.
	telemetryFeatures map[string]bool
	// telemetryFrameAt is when the trace or log subscription last delivered
	// a batch (UnixNano), for WaitTelemetryIdle.
	telemetryFrameAt atomic.Int64
	// traceDelivered and logsDelivered are how far the trace and log
	// subscriptions have delivered, for TelemetryBarrier.
	traceDelivered, logsDelivered deliveredCursor
	logsPresence                  bool

	// ingestsTelemetry and publishesTelemetry record what the engine
	// answered on this client's trace stream: whether it stores the
	// telemetry the client posts about itself (ExportSpans, ...), and
	// whether it publishes the session's telemetry to Cloud.
	ingestsTelemetry   bool
	publishesTelemetry bool

	httpClient *httpClient
	bkClient   *bkclient.Client
	bkVersion  string
	bkName     string
	numCPU     int
	sessionSrv *SessionAttachablesServer

	// A client for the dagger API that is directly hooked up to this engine client.
	// Currently used for the dagger CLI so it can avoid making a subprocess of itself...
	daggerClient *dagger.Client
	providerMu   sync.Mutex
	imports      map[string]*engine.ImportedService

	upstreamCacheImportOptions []*controlapi.CacheOptionsEntry
	upstreamCacheExportOptions []*controlapi.CacheOptionsEntry

	hostname       string
	stableClientID string

	// primarySpan is the span Connect was called under (e.g. the CLI's
	// command span): the span this client's session is presented as.
	primarySpan trace.SpanContext

	nestedSessionPort int
	// nestedSessionToken authenticates a nested client to the exec's session.
	// SecretToken stays the token this client serves its own children with.
	nestedSessionToken string

	labels enginetel.Labels

	isCloudScaleOutClient bool
}

// nestedSessionPortEnv names the port of the session that an exec, or a
// parent CLI (`dagger run`), serves to the processes it starts.
const nestedSessionPortEnv = "DAGGER_SESSION_PORT"

// NestedSession reports whether Connect joins the session of the exec or CLI
// that started this process, as a nested client of it. The engine delivers a
// nested client's telemetry to its ancestors as well as to the client itself.
func NestedSession() bool {
	_, ok := os.LookupEnv(nestedSessionPortEnv)
	return ok
}

func (params Params) validateProviderAccess() error {
	if err := ValidateSharedSecrets(params.SharedSecrets); err != nil {
		return err
	}
	if err := params.DefaultProviders.Validate(); err != nil {
		return err
	}
	if params.HostPolicy != nil && (params.DefaultProviders != (DefaultProviders{}) || len(params.SharedSecrets) != 0) {
		return errors.New("host policy does not allow provider sockets")
	}
	if NestedSession() && (params.DefaultProviders != (DefaultProviders{}) || len(params.SharedSecrets) != 0) {
		return errors.New("select providers on the client that starts the session")
	}
	return nil
}

func Connect(ctx context.Context, params Params) (_ *Client, rerr error) {
	loadWorkspaceModules, err := normalizeWorkspaceModuleLoading(
		params.LoadWorkspaceModules,
		params.SkipWorkspaceModules,
	)
	if err != nil {
		return nil, err
	}
	params.LoadWorkspaceModules = loadWorkspaceModules
	params.SkipWorkspaceModules = false

	if err := params.validateProviderAccess(); err != nil {
		return nil, err
	}
	c := &Client{Params: params}

	if params.HostPolicy != nil {
		c.hostPolicy, err = newHostPolicyEnforcer(params.HostPolicy)
		if err != nil {
			return nil, err
		}
	}

	if c.ID == "" {
		c.ID = os.Getenv("DAGGER_SESSION_CLIENT_ID")
	}
	if c.ID == "" {
		c.ID = rand.Text()
	}
	configuredSessionID := c.SessionID
	if c.SessionID == "" {
		c.SessionID = rand.Text()
	}
	if c.SecretToken == "" {
		c.SecretToken = uuid.New().String()
	}

	c.EnableCloudScaleOut = c.EnableCloudScaleOut || os.Getenv(enableChecksScaleOutEnvName) != ""

	// NB: decouple from the originator's cancel ctx
	c.internalCtx, c.internalCancel = context.WithCancelCause(context.WithoutCancel(ctx))
	c.closeCtx, c.closeRequests = context.WithCancelCause(context.WithoutCancel(ctx))

	c.eg, c.internalCtx = errgroup.WithContext(c.internalCtx)

	defer func() {
		if rerr != nil {
			c.closeRequests(errors.New("Connect failed"))
			c.internalCancel(errors.New("Connect failed"))
			if closer, ok := c.connector.(io.Closer); ok {
				rerr = errors.Join(rerr, closer.Close())
			}
		}
	}()

	workdir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get workdir: %w", err)
	}

	c.labels = enginetel.LoadDefaultLabels(workdir, engine.Version)

	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("get hostname: %w", err)
	}
	c.hostname = hostname

	connectSpanOpts := []trace.SpanStartOption{}
	if configuredSessionID != "" {
		// infer that this is not a main client caller, server ID is never set for those currently
		connectSpanOpts = append(connectSpanOpts, telemetry.Internal())
	}

	// The caller's span, not the connect span below, is what the session is
	// presented as (the CLI's command span for `dagger agent`, `dagger
	// session`, ...).
	c.primarySpan = trace.SpanContextFromContext(ctx)

	// NB: don't propagate this ctx, we don't want everything tucked beneath connect
	connectCtx, span := Tracer(ctx).Start(ctx, "connect", connectSpanOpts...)
	defer telemetry.EndWithCause(span, &rerr)
	slog := slog.SpanLogger(connectCtx, InstrumentationLibrary)

	if nestedSessionPortVal, isNestedSession := os.LookupEnv(nestedSessionPortEnv); isNestedSession {
		if err := c.connectNested(connectCtx, nestedSessionPortVal); err != nil {
			return nil, err
		}
		return c, nil
	}

	// Check if any of the upstream cache importers/exporters are enabled.
	// Note that this is not the cache service support in engine/cache/, that
	// is a different feature which is configured in the engine daemon.
	c.upstreamCacheImportOptions, c.upstreamCacheExportOptions, err = allCacheConfigsFromEnv()
	if err != nil {
		return nil, fmt.Errorf("cache config from env: %w", err)
	}

	c.stableClientID = GetHostStableID(slog)

	if err := c.startEngine(connectCtx, params); err != nil {
		return nil, fmt.Errorf("start engine: %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, c.bkClient.Close())
		}
	}()
	if !engine.CheckVersionCompatibility(engine.NormalizeVersion(c.bkVersion), engine.MinimumEngineVersion) {
		return nil, fmt.Errorf("incompatible engine version %s", engine.NormalizeVersion(c.bkVersion))
	}

	if err := c.startSession(connectCtx); err != nil {
		return nil, fmt.Errorf("start session: %w", err)
	}

	defer func() {
		if rerr != nil {
			c.sessionSrv.Stop()
			_ = c.daggerClient.Close()
		}
	}()

	if err := c.subscribeTelemetry(connectCtx); err != nil {
		return nil, fmt.Errorf("subscribe to telemetry: %w", err)
	}

	return c, nil
}

// connectNested is Connect for a nested client (see NestedSession): it joins
// the session of the exec or CLI that started this process, whose session
// port nestedSessionPortVal names, instead of starting an engine and a
// session of its own.
func (c *Client) connectNested(ctx context.Context, nestedSessionPortVal string) (rerr error) {
	if c.hostPolicy != nil {
		// A nested client uses the host services of the session that it
		// joins, so it cannot apply its own policy to them.
		return fmt.Errorf("a host policy cannot apply to a nested session (%s is set)", nestedSessionPortEnv)
	}
	nestedSessionPort, err := strconv.Atoi(nestedSessionPortVal)
	if err != nil {
		return fmt.Errorf("parse DAGGER_SESSION_PORT: %w", err)
	}
	c.nestedSessionPort = nestedSessionPort
	c.nestedSessionToken = os.Getenv("DAGGER_SESSION_TOKEN")
	numCPUVal := os.Getenv("DAGGER_ENGINE_NUM_CPU")
	if numCPUVal != "" {
		numCPU, err := strconv.Atoi(numCPUVal)
		if err != nil {
			return fmt.Errorf("parse DAGGER_ENGINE_NUM_CPU: %w", err)
		}
		c.numCPU = numCPU
	}
	// The exec's bootstrap attachables serve SDKs, but cannot handle a CLI's
	// interactive prompts. Give an interactive CLI its own channel before
	// init seals its logical client to the bootstrap channel. Do not do this
	// for session proxies (`dagger run`, `dagger session`, ...), which
	// share their own client's attachables, nor for an engine that would
	// not bind the channel to this client: only the exec's own session
	// port, as the engine advertises it, does.
	if port := os.Getenv(nestedSessionPortEnv); c.PromptHandler != nil &&
		os.Getenv(engine.NestedClientIDEnv) != "" &&
		port != "" && os.Getenv(engine.NestedClientAttachablesEnv) == port {
		if err := c.startSession(ctx); err != nil {
			return fmt.Errorf("start nested session: %w", err)
		}
		defer func() {
			if rerr != nil {
				c.sessionSrv.Stop()
			}
		}()
	}
	c.httpClient = c.newHTTPClient()
	if err := c.init(ctx); err != nil {
		return fmt.Errorf("initialize nested client: %w", err)
	}
	if err := c.subscribeTelemetry(ctx); err != nil {
		return fmt.Errorf("subscribe to telemetry: %w", err)
	}
	if err := c.daggerConnect(ctx); err != nil {
		return fmt.Errorf("failed to connect to dagger: %w", err)
	}
	return nil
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

type EngineToEngineParams struct {
	Params

	// The caller's session grpc conn, which will be proxied back to
	CallerSessionConn *grpc.ClientConn

	// important we forward the original client's stable id so that filesync
	// caching can work as expected
	StableClientID string

	Labels enginetel.Labels
}

// ConnectEngineToEngine connects a Dagger client to another Dagger engine using an existing session connection.
// Session attachables are proxied back to the original client.
func ConnectEngineToEngine(ctx context.Context, params EngineToEngineParams) (_ *Client, rerr error) {
	loadWorkspaceModules, err := normalizeWorkspaceModuleLoading(
		params.LoadWorkspaceModules,
		params.SkipWorkspaceModules,
	)
	if err != nil {
		return nil, err
	}
	params.LoadWorkspaceModules = loadWorkspaceModules
	params.SkipWorkspaceModules = false

	c := &Client{
		Params:                params.Params,
		isCloudScaleOutClient: true,
	}

	if c.ID == "" {
		c.ID = os.Getenv("DAGGER_SESSION_CLIENT_ID")
	}
	if c.ID == "" {
		c.ID = rand.Text()
	}
	if c.SessionID == "" {
		c.SessionID = rand.Text()
	}
	if c.SecretToken == "" {
		c.SecretToken = uuid.New().String()
	}

	// NB: decouple from the originator's cancel ctx
	c.internalCtx, c.internalCancel = context.WithCancelCause(context.WithoutCancel(ctx))
	c.closeCtx, c.closeRequests = context.WithCancelCause(context.WithoutCancel(ctx))

	c.eg, c.internalCtx = errgroup.WithContext(c.internalCtx)

	defer func() {
		if rerr != nil {
			c.internalCancel(errors.New("Connect failed"))
			if closer, ok := c.connector.(io.Closer); ok {
				rerr = errors.Join(rerr, closer.Close())
			}
		}
	}()

	c.labels = params.Labels

	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("get hostname: %w", err)
	}
	c.hostname = hostname

	c.stableClientID = params.StableClientID

	// NB: don't propagate this ctx, we don't want everything tucked beneath connect
	connectCtx, span := Tracer(ctx).Start(ctx, "connect to cloud engine")
	defer telemetry.EndWithCause(span, &rerr)

	if err := c.startEngine(connectCtx, params.Params); err != nil {
		return nil, fmt.Errorf("start engine: %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, c.bkClient.Close())
		}
	}()
	if !engine.CheckVersionCompatibility(engine.NormalizeVersion(c.bkVersion), engine.MinimumEngineVersion) {
		return nil, fmt.Errorf("incompatible engine version %s", engine.NormalizeVersion(c.bkVersion))
	}

	if err := c.startE2ESession(connectCtx, params.CallerSessionConn); err != nil {
		return nil, fmt.Errorf("start session: %w", err)
	}

	defer func() {
		if rerr != nil {
			c.sessionSrv.Stop()
		}
	}()

	if err := c.subscribeTelemetry(connectCtx); err != nil {
		return nil, fmt.Errorf("subscribe to telemetry: %w", err)
	}

	if err := c.daggerConnect(ctx); err != nil {
		return nil, fmt.Errorf("failed to connect to dagger: %w", err)
	}

	return c, nil
}

func (c *Client) startEngine(ctx context.Context, params Params) (rerr error) {
	remote, err := url.Parse(c.RunnerHost)
	if err != nil {
		return fmt.Errorf("parse runner host: %w", err)
	}

	driver, err := drivers.GetDriver(ctx, remote)
	if err != nil {
		return err
	}

	cloudToken := os.Getenv(drivers.EnvDaggerCloudToken)

	if c.CloudURLCallback != nil {
		if url, msg, ok := enginetel.URLForTrace(ctx); ok {
			c.CloudURLCallback(ctx, url, msg, ok)
		} else {
			c.CloudURLCallback(ctx, "https://dagger.cloud/traces/setup", "", ok)
		}
	}

	provisionCtx, provisionSpan := Tracer(ctx).Start(ctx, "starting engine")
	provisionCtx, provisionCancel := context.WithTimeout(provisionCtx, 10*time.Minute)
	c.connector, err = driver.Provision(provisionCtx, remote, &drivers.DriverOpts{
		DaggerCloudToken: cloudToken,
		GPUSupport:       os.Getenv(drivers.EnvGPUSupport),
		Module:           params.Module,
		Function:         params.Function,
		ExecCmd:          params.ExecCmd,
		GitRemote:        params.GitRemote,
		WorkspacePath:    params.WorkspacePath,
		ClientID:         c.ID,
		CloudAuth:        params.CloudAuth,
	})
	provisionCancel()
	telemetry.EndWithCause(provisionSpan, &err)
	if err != nil {
		return err
	}

	ctx, span := Tracer(ctx).Start(ctx, "connecting to engine", telemetry.Encapsulate())
	defer telemetry.EndWithCause(span, &rerr)

	slog := slog.SpanLogger(ctx, InstrumentationLibrary)
	slog.Debug("connecting", "runner", c.RunnerHost)

	bkCtx, span := Tracer(ctx).Start(ctx, "creating client")
	bkClient, bkInfo, err := newBuildkitClient(bkCtx, remote, c.connector)
	telemetry.EndWithCause(span, &err)
	if err != nil {
		return fmt.Errorf("new client: %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, bkClient.Close())
		}
	}()
	c.bkClient = bkClient
	c.bkVersion = bkInfo.BuildkitVersion.Version
	c.bkName = bkInfo.BuildkitVersion.Revision
	c.numCPU = bkInfo.SystemInfo.NumCPU

	slog.Info("connected", "name", c.bkName, "client-version", engine.Version, "server-version", c.bkVersion)

	imageBackend := c.ImageLoaderBackend
	if imageBackend == nil {
		imageBackend = driver.ImageLoader(ctx)
	}
	if imageBackend != nil {
		imgloadCtx, span := Tracer(ctx).Start(ctx, "configuring image store")
		c.imageLoader, err = imageBackend.Loader(imgloadCtx)
		if err != nil {
			err = fmt.Errorf("failed to get image loader: %w", err)
		}
		telemetry.EndWithCause(span, &err)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) telemetryContext(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-c.internalCtx.Done():
			cancel(context.Cause(c.internalCtx))
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (c *Client) subscribeTelemetry(ctx context.Context) error {
	return c.subscribeTelemetryWith(ctx, c.newTelemetryHTTPClient())
}

func (c *Client) subscribeTelemetryWith(ctx context.Context, hc *httpClient) (rerr error) {
	// Keep telemetry alive across the caller's cancellation and the server's
	// shutdown drain, but tie it to the client-owned internal lifetime so a
	// failed initialization or rejected /shutdown cannot strand telemetry streams.
	ctx, cancel := c.telemetryContext(ctx)
	defer func() {
		if rerr != nil {
			cancel(rerr)
		}
	}()

	ctx, span := Tracer(ctx).Start(ctx, "subscribing to telemetry",
		telemetry.Encapsulated())
	defer telemetry.EndWithCause(span, &rerr)

	slog := slog.With("client", c.ID)

	slog.Debug("subscribing to telemetry", "remote", c.RunnerHost)

	c.telemetry = new(errgroup.Group)
	c.telemetryHTTP = hc
	// The three subscriptions don't depend on each other, so they're made at
	// once: with a remote engine, each one waits a round trip for its answer.
	// The first to fail cancels the others, so connecting reports its error
	// instead of waiting on an answer that may never come.
	var subscriptions errgroup.Group
	subscribe := func(name string, export func(context.Context, *httpClient) error) {
		subscriptions.Go(func() error {
			if err := export(ctx, hc); err != nil {
				err = fmt.Errorf("export %s: %w", name, err)
				cancel(err)
				return err
			}
			return nil
		})
	}
	if c.EngineTrace != nil {
		subscribe("traces", c.exportTraces)
	}
	if c.EngineLogs != nil {
		subscribe("logs", c.exportLogs)
	}
	if c.EngineMetrics != nil {
		subscribe("metrics", c.exportMetrics)
	}
	if err := subscriptions.Wait(); err != nil {
		// A subscription cancelled by the first failure may return before
		// it; report the failure that cancelled them.
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	return nil
}

func (c *Client) startSession(ctx context.Context) (rerr error) {
	ctx, sessionSpan := Tracer(ctx).Start(ctx, "starting session", telemetry.Encapsulate())
	defer telemetry.EndWithCause(sessionSpan, &rerr)

	clientMetadata := c.clientMetadata()
	c.internalCtx = engine.ContextWithClientMetadata(c.internalCtx, &clientMetadata)

	// Nested clients and scale-out proxies never sign as the host.
	var signer clientidentity.Signer
	if c.nestedSessionPort == 0 {
		var err error
		if c.DefaultProviders.shared() {
			if _, err := clientidentity.Load(); err != nil {
				return fmt.Errorf("load provider identity: %w", err)
			}
		}
		signer, err = clientidentity.ForSession()
		if err == nil {
			c.sharingPeer, err = signer.Fingerprint()
		}
		if err != nil {
			return fmt.Errorf("load client identity: %w", err)
		}
	}

	attachables, err := c.sessionAttachables(ctx)
	if err != nil {
		return err
	}

	sessionConn, err := c.DialContext(ctx, "", "")
	if err != nil {
		return fmt.Errorf("dial for session attachables: %w", err)
	}
	defer func() {
		if rerr != nil {
			sessionConn.Close()
		}
	}()

	attachables = append(attachables, &c.nativeServers)
	c.sessionSrv, err = connectSessionAttachablesWithIdentity(ctx,
		sessionConn,
		c.AppendHTTPRequestHeaders(http.Header{}), signer,
		attachables...,
	)
	if err != nil {
		return fmt.Errorf("connect session attachables: %w", err)
	}

	// A shared provider can call back into the SDK as soon as the engine
	// opens the session. Initialize both clients before serving requests.
	c.httpClient = c.newHTTPClient()
	if c.nestedSessionPort == 0 {
		if err := c.daggerConnect(ctx); err != nil {
			return fmt.Errorf("failed to connect to dagger: %w", err)
		}
	}
	c.runSessionAttachables()
	return nil
}

// sessionAttachables returns the host services that this client serves to
// the engine.
func (c *Client) sessionAttachables(ctx context.Context) ([]SessionAttachable, error) {
	if c.hostPolicy != nil {
		return c.hostPolicy.attachables(ctx)
	}

	gitProvider := git.NewGitAttachable(ctx, git.GitAttachableOpts{
		PromptHandler:        c.Params.PromptHandler,
		SSHAskpassExecutable: c.Params.SSHAskpassExecutable,
	})
	registryProvider := authprovider.NewDockerAuthProvider(config.LoadDefaultConfigFile(os.Stderr), nil)
	registryAuth, ok := registryProvider.(bkauth.AuthServer)
	if !ok {
		return nil, errors.New("the registry auth provider does not serve credentials")
	}
	providers := newHostProviders(gitProvider, registryAuth)
	providers[sockets.ProviderURL(sockets.Secrets)] = func(s *grpc.Server) {
		streams.RegisterSecretProviderServer(s, sharedSecrets{allowed: c.SharedSecrets})
	}
	c.configureAuth(providers)
	windowsProvider := c.configureWindows(providers)
	macProvider, localMac, err := mac.NewVMHostAttachable(trace.ContextWithSpan(c.internalCtx, trace.SpanFromContext(ctx)), c.clientMetadata().ClientStableID, c.Params.DesktopCredentials, c.Params.ConfirmXcode)
	if err != nil {
		return nil, err
	}
	if addr := c.DefaultProviders.Mac; addr != "" {
		cc, err := c.providerDialer(addr, sockets.Mac).connect()
		if err != nil {
			return nil, errors.Join(err, macProvider.Close())
		}
		// Session setup can fail before runSessionAttachables takes ownership.
		context.AfterFunc(c.internalCtx, func() { _ = cc.Close() })
		macProvider = mac.WithExecutionSocket(macProvider, cc)
	}
	providers[sockets.ProviderURL(sockets.Mac)] = func(s *grpc.Server) {
		mac.RegisterExecutionServer(s, localMac)
	}
	attachables := []SessionAttachable{
		macProvider,
		SocketProvider{EnableHostNetworkAccess: true, Providers: providers},
		c.secretProvider(),
		registryProvider,
		h2c.NewTunnelListenerAttachable(ctx),
		terminal.NewTerminalAttachable(ctx, c.Params.WithTerminal),
		gitProvider,
	}

	if windowsProvider != nil {
		attachables = append(attachables, windowsProvider)
	}
	if c.Params.Stdin != nil && c.Params.Stdout != nil {
		// pipe
		attachables = append(attachables, pipe.NewPipeAttachable(ctx, c.Params.Stdin, c.Params.Stdout))
	}

	// filesync
	filesyncer, err := NewFilesyncer()
	if err != nil {
		return nil, fmt.Errorf("new filesyncer: %w", err)
	}
	attachables = append(attachables, filesyncer.AsSource(), filesyncer.AsTarget())
	if c.Params.PromptHandler != nil {
		attachables = append(attachables, prompt.NewPromptAttachable(c.Params.PromptHandler))
	}

	if c.imageLoader != nil {
		attachable, err := store.NewImageLoaderAttachable(c.imageLoader)
		if err != nil {
			return nil, err
		}
		attachables = append(attachables, attachable)
	}
	return attachables, nil
}

func (c *Client) startE2ESession(ctx context.Context, callerSessionConn *grpc.ClientConn) (rerr error) {
	ctx, span := Tracer(ctx).Start(ctx, "starting scale-out session",
		telemetry.Encapsulated())
	defer telemetry.EndWithCause(span, &rerr)

	clientMetadata := c.clientMetadata()
	c.internalCtx = engine.ContextWithClientMetadata(c.internalCtx, &clientMetadata)

	// session attachables that proxy back to the original caller's session
	attachables := []SessionAttachable{
		FilesyncSourceProxy{
			Client: filesync.NewFileSyncClient(callerSessionConn),
		},
		FilesyncTargetProxy{
			Client: filesync.NewFileSendClient(callerSessionConn),
		},
		secretprovider.NewSecretProviderProxy(secrets.NewSecretsClient(callerSessionConn)),
		NewSocketSessionProxy(sshforward.NewSSHClient(callerSessionConn)),
		NewAuthProxy(bkauth.NewAuthClient(callerSessionConn)),
		h2c.NewTunnelListenerProxy(h2c.NewTunnelListenerClient(callerSessionConn)),
		terminal.NewTerminalProxy(terminal.NewTerminalClient(callerSessionConn)),
		git.NewGitAttachableProxy(git.NewGitClient(callerSessionConn)),
		pipe.NewPipeProxy(pipe.NewPipeClient(callerSessionConn)),
		prompt.NewPromptProxy(prompt.NewPromptClient(callerSessionConn)),
		store.NewStoreProxy(callerSessionConn),
		&sockets.Router{Upstream: callerSessionConn},
	}

	sessionConn, err := c.DialContext(ctx, "", "")
	if err != nil {
		return fmt.Errorf("dial for session attachables: %w", err)
	}
	defer func() {
		if rerr != nil {
			sessionConn.Close()
		}
	}()

	c.sessionSrv, err = ConnectSessionAttachables(ctx,
		sessionConn,
		c.AppendHTTPRequestHeaders(http.Header{}),
		attachables...,
	)
	if err != nil {
		return fmt.Errorf("connect session attachables: %w", err)
	}

	c.runSessionAttachables()

	c.httpClient = c.newHTTPClient()
	return nil
}

// runSessionAttachables keeps host services available through shutdown. A
// cancelled command still needs them to persist workspace locks and finish
// other cleanup; Close stops them after the engine acknowledges shutdown.
func (c *Client) runSessionAttachables() {
	c.eg.Go(func() (rerr error) {
		for _, attachable := range c.sessionSrv.Attachables {
			if provider, ok := attachable.(mac.VMHostAttachable); ok {
				defer func() { rerr = errors.Join(rerr, provider.Close()) }()
			}
		}
		ctx, cancel, err := c.withClientCloseCancel(c.internalCtx)
		if err != nil {
			return err
		}
		defer cancel(errors.New("session attachables stopped"))
		c.sessionSrv.Run(ctx)
		if ctx.Err() == nil && !c.closing.Load() {
			// Neither Close nor a failed init stopped the attachables: the
			// engine closed the connection, and with it retired the session.
			err := c.sessionLostError(time.Now())
			c.sessionLost.Store(&err)
			slog.Error("engine closed the session", "error", err)
		}
		return nil
	})
}

// sessionLostError explains a session the engine retired by closing its
// attachables connection. Without it, every later request fails with the
// engine's generic "session was already used and released" error.
func (c *Client) sessionLostError(now time.Time) error {
	return fmt.Errorf("engine closed session %q: it closed this client's session attachables connection, "+
		"which it does when the client fails its health checks (for example, when the client process or its machine stalls) "+
		"or when the engine shuts down; the longest this client went without a health check was %s; "+
		"the session and its state (services, secrets, cached results) are gone, so start a new session",
		c.SessionID, c.sessionSrv.health.longestGap(now).Truncate(100*time.Millisecond))
}

// SessionLost returns the cause recorded when the engine closed this client's
// session, or nil while the session is live.
func (c *Client) SessionLost() error {
	if err := c.sessionLost.Load(); err != nil {
		return *err
	}
	return nil
}

// HostPolicyViolation returns the first host request that the host policy
// refused, or nil. A refusal fails the session: Close returns it.
func (c *Client) HostPolicyViolation() error {
	if c.hostPolicy == nil {
		return nil
	}
	return c.hostPolicy.err()
}

// How long the engine has to answer the session attachables request. It's
// generous, since the engine answers before any slow client setup; it bounds a
// connection that was opened but never delivered to the engine, so the caller
// fails instead of hanging forever.
var sessionAttachablesHandshakeTimeout = time.Minute

func ConnectSessionAttachables(
	ctx context.Context,
	conn net.Conn,
	headers http.Header,
	attachables ...SessionAttachable,
) (_ *SessionAttachablesServer, rerr error) {
	return connectSessionAttachablesWithIdentity(ctx, conn, headers, clientidentity.Signer{}, attachables...)
}

func connectSessionAttachablesWithIdentity(ctx context.Context, conn net.Conn, headers http.Header, signer clientidentity.Signer, attachables ...SessionAttachable) (_ *SessionAttachablesServer, rerr error) {
	if signer.Enabled() {
		headers.Set(clientidentity.OfferHeader, clientidentity.Protocol)
	}
	// The handshake reads and writes conn directly, so neither ctx nor any
	// transport timeout reaches it. Unblock it by closing conn if ctx ends or
	// the engine doesn't answer in time. Closing, not a deadline: conns from
	// command-backed drivers (docker, ssh, kube-pod) ignore deadlines.
	handshakeCtx, cancel := context.WithTimeoutCause(ctx, sessionAttachablesHandshakeTimeout,
		fmt.Errorf("engine did not answer within %s", sessionAttachablesHandshakeTimeout))
	defer cancel()
	stop := context.AfterFunc(handshakeCtx, func() {
		conn.Close()
	})
	defer func() {
		// if conn was closed, it's unusable even if the handshake finished
		if !stop() {
			rerr = context.Cause(handshakeCtx)
		}
	}()

	sessionSrv := NewSessionAttachablesServer(ctx, conn, attachables...)
	for _, methodURL := range sessionSrv.MethodURLs {
		headers.Add(engine.SessionMethodNameMetaKey, methodURL)
	}
	telemetry.Propagator.Inject(ctx, propagation.HeaderCarrier(headers))

	req := &http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme: "http",
			Host:   "dagger",
			Path:   engine.SessionAttachablesEndpoint,
		},
		Header: headers,
		Host:   "dagger",
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.Body != nil {
		defer resp.Body.Close()
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		var respBody []byte
		if resp.Body != nil {
			respBody, _ = io.ReadAll(resp.Body)
		}
		return nil, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(respBody))
	}

	// Finish reading the HTTP response before allowing gRPC traffic.
	if err := signer.Respond(conn, resp.Header.Get(clientidentity.ChallengeHeader), headers.Get(engine.ClientMetadataMetaKey)); err != nil {
		return nil, fmt.Errorf("acknowledge session attachables: %w", err)
	}
	return sessionSrv, nil
}

func NewSessionAttachablesServer(ctx context.Context, conn net.Conn, attachables ...SessionAttachable) *SessionAttachablesServer {
	srv := grpc.NewServer()
	healthSrv := newHealthCheckObserver(time.Now())
	grpc_health_v1.RegisterHealthServer(srv, healthSrv)
	for _, attachable := range attachables {
		attachable.Register(srv)
	}

	var methodURLs []string
	for name, svc := range srv.GetServiceInfo() {
		for _, method := range svc.Methods {
			methodURLs = append(methodURLs, sessionMethodURL(name, method.Name))
		}
	}

	return &SessionAttachablesServer{
		Server:      srv,
		Attachables: attachables,
		MethodURLs:  methodURLs,
		Conn:        conn,
		health:      healthSrv,
	}
}

func sessionMethodURL(service, method string) string {
	return "/" + service + "/" + method
}

type SessionAttachablesServer struct {
	*grpc.Server
	MethodURLs  []string
	Conn        net.Conn
	Attachables []SessionAttachable

	health *healthCheckObserver
}

// healthCheckObserver serves the standard gRPC health service that the engine
// polls to check that this client is alive, and records the longest gap
// between those checks. When the engine retires a session for failed health
// checks, a long gap shows the checks stopped reaching this client, and a
// short one that they kept arriving; it does not say which side stalled.
type healthCheckObserver struct {
	*health.Server

	mu      sync.Mutex
	last    time.Time
	longest time.Duration
}

func newHealthCheckObserver(start time.Time) *healthCheckObserver {
	return &healthCheckObserver{Server: health.NewServer(), last: start}
}

func (h *healthCheckObserver) Check(ctx context.Context, req *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	h.observe(time.Now())
	return h.Server.Check(ctx, req)
}

func (h *healthCheckObserver) observe(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.longest = max(h.longest, now.Sub(h.last))
	h.last = now
}

// longestGap returns the longest time between health checks, counting the
// time from the last check until now.
func (h *healthCheckObserver) longestGap(now time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return max(h.longest, now.Sub(h.last))
}

func (srv *SessionAttachablesServer) Run(ctx context.Context) {
	defer srv.Conn.Close()
	defer srv.Stop()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		//nolint:staticcheck // SA1019: x/net's HTTP/2 client and server are deprecated in favor of net/http's; moving off them is its own change
		(&http2.Server{}).ServeConn(srv.Conn, &http2.ServeConnOpts{
			Context: ctx,
			Handler: srv.Server,
		})
	}()

	select {
	case <-ctx.Done():
	case <-doneCh:
	}
}

func (c *Client) daggerConnect(ctx context.Context) error {
	var err error
	if c.DefaultProviders.shared() {
		c.daggerClient, err = c.providerSDK(context.WithoutCancel(ctx))
		return err
	}
	c.daggerClient, err = dagger.Connect(
		context.WithoutCancel(ctx),
		dagger.WithConn(EngineConn(c)),
	)
	return err
}

func (c *Client) Close() error {
	return c.CloseWithContext(context.WithoutCancel(c.internalCtx))
}

// CloseWithContext uses one caller-controlled deadline for graceful shutdown
// and telemetry draining. Transport cleanup still runs when the deadline expires.
func (c *Client) CloseWithContext(ctx context.Context) (rerr error) {
	// A session with a host policy refusal failed, even when the caller, or a
	// module, handled the error of the refused request.
	defer func() {
		if err := c.HostPolicyViolation(); err != nil {
			rerr = errors.Join(err, rerr)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, c.shutdownTimeout())
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		if c.internalCancel != nil {
			c.internalCancel(context.Cause(ctx))
		}
	})
	defer stop()
	c.closing.Store(true)
	// shutdown happens outside of c.closeMu, since it requires a connection
	if lostErr := c.SessionLost(); lostErr != nil {
		// The engine already retired the session, so it would reject the
		// shutdown request. Report why the session ended instead.
		rerr = errors.Join(rerr, lostErr)
	} else if shutdownErr := c.shutdownServer(ctx); shutdownErr != nil {
		rerr = errors.Join(rerr, fmt.Errorf("shutdown: %w", shutdownErr))
	} else if c.telemetry != nil {
		// A successful /shutdown has flushed the session's telemetry and
		// marked this client's streams as terminating; the server ends them
		// once it has sent everything. Drain them now, before internalCancel
		// closes the connections from our side, or the final spans (including
		// the error that ended the run) never reach the frontend.
		//
		// Telemetry transport failures are logged rather than returned: the
		// run's own work has already completed, and callers join Close errors
		// into the run's exit status.
		drained := make(chan error, 1)
		go func() { drained <- c.telemetry.Wait() }()
		select {
		case err := <-drained:
			if err != nil {
				slog.Warn("telemetry drain failed after shutdown", "err", err)
			}
		case <-ctx.Done():
			slog.Warn("telemetry drain timed out after shutdown", "timeout", c.shutdownTimeout())
		}
	}

	c.closeMu.Lock()
	defer c.closeMu.Unlock()

	select {
	case <-c.closeCtx.Done():
		// already closed
		return nil
	default:
	}

	c.closeRequests(errors.New("Client.Close"))

	if c.internalCancel != nil {
		c.internalCancel(errors.New("Client.Close"))
	}

	if c.daggerClient != nil {
		c.eg.Go(c.daggerClient.Close)
	}

	if c.httpClient != nil {
		c.eg.Go(c.httpClient.Close)
	}

	if c.sessionSrv != nil {
		c.eg.Go(func() error {
			c.sessionSrv.Stop()
			return nil
		})
		for _, attachable := range c.sessionSrv.Attachables {
			if _, ok := attachable.(mac.VMHostAttachable); ok {
				continue // Closed by runSessionAttachables on shutdown or session loss.
			}
			closeable, ok := attachable.(io.Closer)
			if !ok {
				continue
			}
			c.eg.Go(func() error {
				return closeable.Close()
			})
		}
	}
	if c.bkClient != nil {
		c.eg.Go(c.bkClient.Close)
	}
	if closer, ok := c.connector.(io.Closer); ok {
		c.eg.Go(closer.Close)
	}
	if err := c.eg.Wait(); err != nil {
		rerr = errors.Join(rerr, err)
	}

	// Wait for telemetry to finish draining. Transport errors are logged, not
	// returned, for the same reason as the post-shutdown drain above.
	if c.telemetry != nil {
		if err := c.telemetry.Wait(); err != nil {
			slog.Warn("telemetry drain failed", "err", err)
		}
	}

	return rerr
}

type otlpConsumer struct {
	httpClient *httpClient
	path       string
	// query is the subscription's raw query string, if any.
	query    string
	traceID  trace.TraceID
	clientID string
	eg       *errgroup.Group

	// reconnectDelay overrides telemetryReconnectDelay; zero uses the default.
	reconnectDelay time.Duration
	// connectAttempts overrides telemetryConnectAttempts; zero uses the default.
	connectAttempts int

	// enginePublishes records whether the engine confirmed, on the stream's
	// first response, that it publishes the session's telemetry to Cloud.
	// Reconnects keep that answer, so forwarding never flips midway. Only
	// the consuming goroutine touches it after the first connect.
	enginePublishes bool
	// features lists the optional live telemetry features (LiveFeature*)
	// the engine named on the first response.
	features map[string]bool
	// engineIngests records whether the engine stores the telemetry the
	// client posts about itself (engine.ClientTelemetryIngestHeader), from
	// the stream's first response.
	engineIngests bool
	// delivered, when set, tracks the cursor of the last frame the
	// callback returned from.
	delivered *deliveredCursor
}

// liveTelemetryFeatures parses a subscription response's LiveFeaturesHeader.
func liveTelemetryFeatures(resp *http.Response) map[string]bool {
	features := map[string]bool{}
	for _, f := range strings.Split(resp.Header.Get(enginetel.LiveFeaturesHeader), ",") {
		if f = strings.TrimSpace(f); f != "" {
			features[f] = true
		}
	}
	return features
}

// confirmsEnginePublishing reports whether a telemetry stream's response
// confirms that the engine publishes the session's telemetry to Cloud.
func confirmsEnginePublishing(resp *http.Response) bool {
	return resp.Header.Get(engine.CloudTelemetryPublisherHeader) == engine.CloudTelemetryPublisherEngine
}

const (
	// telemetryReconnectDelay is the pause between connection attempts.
	telemetryReconnectDelay = time.Second
	// telemetryConnectAttempts bounds consecutive transient failures per
	// connect. Beyond it the engine is treated as persistently unavailable,
	// since httpHandlerFunc maps unclassified handler errors to 500s that
	// would otherwise be retried forever.
	telemetryConnectAttempts = 10
)

var errPermanentTelemetryConnection = errors.New("permanent telemetry connection failure")

type liveTelemetryEncoding uint8

const (
	liveTelemetryBinary liveTelemetryEncoding = iota
	liveTelemetryProtoJSON
)

func (c *otlpConsumer) Consume(ctx context.Context, cb func([]byte, liveTelemetryEncoding) error) (rerr error) {
	ctx, span := Tracer(ctx).Start(ctx, "consuming "+c.path)
	defer telemetry.EndWithCause(span, &rerr)

	logger := slog.With("path", c.path, "traceID", c.traceID, "clientID", c.clientID)
	defer func() {
		if rerr != nil {
			logger.Error("consume failed", "err", rerr)
		} else {
			logger.ExtraDebug("done consuming", "ctxErr", ctx.Err())
		}
	}()

	resp, err := c.connect(ctx, 0)
	if err != nil {
		return fmt.Errorf("connect to OTLP stream: %w", err)
	}
	c.enginePublishes = confirmsEnginePublishing(resp)
	c.features = liveTelemetryFeatures(resp)
	c.engineIngests = resp.Header.Get(engine.ClientTelemetryIngestHeader) == engine.ClientTelemetryIngestStore
	span.SetAttributes(attribute.Bool("dagger.io/telemetry.engine_publishes", c.enginePublishes))

	c.eg.Go(func() error {
		defer c.delivered.end()
		cursor := int64(0)
		for {
			current := resp
			stopClose := context.AfterFunc(ctx, func() { _ = current.Body.Close() })
			complete, err := c.consumeResponse(current, &cursor, cb, span, logger)
			stopClose()
			_ = current.Body.Close()
			if complete || ctx.Err() != nil {
				// Cancellation and terminal frames end the background
				// consumer normally.
				return nil
			}
			if errors.Is(err, enginetel.ErrInvalidLiveFrame) || errors.Is(err, enginetel.ErrLiveStream) {
				return fmt.Errorf("decode OTLP stream: %w", err)
			}
			logger.Debug("reconnecting to OTLP stream", "cursor", cursor, "err", err)

			if err := c.waitForReconnect(ctx); err != nil {
				return nil
			}
			resp, err = c.connect(ctx, cursor) //nolint:bodyclose // The outer loop closes every response after consumeResponse.
			if ctx.Err() != nil {
				if resp != nil {
					resp.Body.Close()
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("reconnect to OTLP stream: %w", err)
			}
			if confirmsEnginePublishing(resp) != c.enginePublishes {
				logger.Warn("engine changed its Cloud telemetry publishing on reconnect; keeping the first answer", "enginePublishes", c.enginePublishes)
			}
		}
	})

	return nil
}

func (c *otlpConsumer) connect(ctx context.Context, cursor int64) (*http.Response, error) {
	attempts := c.connectAttempts
	if attempts <= 0 {
		attempts = telemetryConnectAttempts
	}
	for attempt := 1; ; attempt++ {
		resp, err := c.connectOnce(ctx, cursor)
		if err == nil || errors.Is(err, errPermanentTelemetryConnection) {
			return resp, err
		}
		if attempt >= attempts {
			return nil, fmt.Errorf("%w: giving up after %d attempts: %w", errPermanentTelemetryConnection, attempt, err)
		}
		if err := c.waitForReconnect(ctx); err != nil {
			return nil, err
		}
	}
}

func (c *otlpConsumer) waitForReconnect(ctx context.Context) error {
	delay := c.reconnectDelay
	if delay <= 0 {
		delay = telemetryReconnectDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *otlpConsumer) connectOnce(ctx context.Context, cursor int64) (*http.Response, error) {
	req := (&http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme:   "http",
			Host:     "dagger",
			Path:     c.path,
			RawQuery: c.query,
		},
		Header: make(http.Header),
	}).WithContext(ctx)
	req.Header.Set("Accept", enginetel.LiveContentType+", "+enginetel.LegacyLiveContentType)
	if cursor > 0 {
		value := strconv.FormatInt(cursor, 10)
		req.Header.Set(enginetel.LiveCursorHeader, value)
		req.Header.Set(enginetel.LegacyLiveCursorHeader, value)
		req.Header.Set("Last-Event-ID", value)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		err := fmt.Errorf("unexpected status %d: %s", resp.StatusCode, body)
		switch resp.StatusCode {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, err
		default:
			return nil, fmt.Errorf("%w: %w", errPermanentTelemetryConnection, err)
		}
	}
	if _, err := liveTelemetryResponseEncoding(resp); err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %w", errPermanentTelemetryConnection, err)
	}
	return resp, nil
}

func liveTelemetryResponseEncoding(resp *http.Response) (liveTelemetryEncoding, error) {
	contentType := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return 0, fmt.Errorf("unexpected content type %q", contentType)
	}
	switch mediaType {
	case enginetel.LiveContentType:
		return liveTelemetryBinary, nil
	case enginetel.LegacyLiveContentType:
		return liveTelemetryProtoJSON, nil
	default:
		return 0, fmt.Errorf("unexpected content type %q", contentType)
	}
}

func (c *otlpConsumer) consumeResponse(
	resp *http.Response,
	cursor *int64,
	cb func([]byte, liveTelemetryEncoding) error,
	span trace.Span,
	logger *slog.Logger,
) (bool, error) {
	encoding, err := liveTelemetryResponseEncoding(resp)
	if err != nil {
		return false, err
	}
	if encoding == liveTelemetryProtoJSON {
		return c.consumeSSEResponse(resp, cursor, cb, span, logger)
	}

	for {
		kind, next, data, err := enginetel.ReadLiveFrame(resp.Body)
		if err != nil {
			return false, err
		}
		switch kind {
		case enginetel.LiveFrameHello:
			// The server announces where it resumed from; that is our own
			// cursor echoed back, so it neither advances nor validates state.
			logger.ExtraDebug("subscribed to OTLP stream", "cursor", next)
		case enginetel.LiveFrameTerminal:
			if next != *cursor {
				return false, fmt.Errorf("%w: terminal cursor %d, expected %d", enginetel.ErrInvalidLiveFrame, next, *cursor)
			}
			return true, nil
		default:
			if err := consumeTelemetryPayload(next, data, liveTelemetryBinary, cursor, cb, span, logger); err != nil {
				return false, err
			}
			c.delivered.advance(*cursor)
		}
	}
}

func (c *otlpConsumer) consumeSSEResponse(
	resp *http.Response,
	cursor *int64,
	cb func([]byte, liveTelemetryEncoding) error,
	span trace.Span,
	logger *slog.Logger,
) (bool, error) {
	reader := sse.NewReadCloser(resp.Body)
	for {
		event, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if event.Name == "subscribed" || len(event.Data) == 0 {
			continue
		}
		next, err := strconv.ParseInt(event.ID, 10, 64)
		if err != nil || next < 0 {
			return false, fmt.Errorf("%w: invalid SSE cursor %q", enginetel.ErrInvalidLiveFrame, event.ID)
		}
		if err := consumeTelemetryPayload(next, event.Data, liveTelemetryProtoJSON, cursor, cb, span, logger); err != nil {
			return false, err
		}
		c.delivered.advance(*cursor)
	}
}

func consumeTelemetryPayload(
	next int64,
	data []byte,
	encoding liveTelemetryEncoding,
	cursor *int64,
	cb func([]byte, liveTelemetryEncoding) error,
	span trace.Span,
	logger *slog.Logger,
) error {
	if next <= *cursor {
		return fmt.Errorf("%w: non-increasing cursor %d after %d", enginetel.ErrInvalidLiveFrame, next, *cursor)
	}
	*cursor = next

	span.AddEvent("data", trace.WithAttributes(
		attribute.Int64("cursor", next),
		attribute.Int("bytes", len(data)),
	))
	if err := cb(data, encoding); err != nil {
		logger.Warn("consume error", "err", err)
		span.AddEvent("consume error", trace.WithAttributes(
			attribute.String("error", err.Error()),
		))
	}
	return nil
}

func unmarshalLiveTelemetry(data []byte, encoding liveTelemetryEncoding, message proto.Message) error {
	if encoding == liveTelemetryProtoJSON {
		return protojson.Unmarshal(data, message)
	}
	return proto.Unmarshal(data, message)
}

// forwardsWithoutCloud reports whether a stream's telemetry goes everywhere
// but this client's Cloud exporters: this client asked the engine to publish
// to Cloud, and the engine confirmed on the stream. Otherwise, for an older
// engine, or one that could not set up its Cloud exporters, this client
// forwards it to Cloud as before.
func (c *Client) forwardsWithoutCloud(confirmed bool) bool {
	return confirmed && c.EngineCloudTelemetry
}

func (c *Client) engineTrace(confirmed bool) sdktrace.SpanExporter {
	if c.forwardsWithoutCloud(confirmed) && c.EngineTraceWithoutCloud != nil {
		return c.EngineTraceWithoutCloud
	}
	return c.EngineTrace
}

func (c *Client) engineLogs(confirmed bool) sdklog.Exporter {
	if c.forwardsWithoutCloud(confirmed) && c.EngineLogsWithoutCloud != nil {
		return c.EngineLogsWithoutCloud
	}
	return c.EngineLogs
}

func (c *Client) engineMetrics(confirmed bool) []sdkmetric.Exporter {
	if c.forwardsWithoutCloud(confirmed) && c.EngineMetricsWithoutCloud != nil {
		return c.EngineMetricsWithoutCloud
	}
	return c.EngineMetrics
}

func (c *Client) exportTraces(ctx context.Context, httpClient *httpClient) error {
	exp := &otlpConsumer{
		path:       "/v1/traces",
		traceID:    trace.SpanContextFromContext(ctx).TraceID(),
		clientID:   c.ID,
		httpClient: httpClient,
		eg:         c.telemetry,
		delivered:  &c.traceDelivered,
	}

	if err := exp.Consume(ctx, func(data []byte, encoding liveTelemetryEncoding) error {
		c.telemetryFrameAt.Store(time.Now().UnixNano())
		var req coltracepb.ExportTraceServiceRequest
		if err := unmarshalLiveTelemetry(data, encoding, &req); err != nil {
			return fmt.Errorf("unmarshal: %w", err)
		}

		// The remote engine relays what its containers posted, as is.
		enginetel.NormalizeTraceRequest(&req)
		spans := telemetry.SpansFromPB(req.GetResourceSpans())

		slog.ExtraDebug("received spans from engine", "len", len(spans))

		for _, span := range spans {
			slog.ExtraDebug("received span from engine", "span", span.Name(), "id", span.SpanContext().SpanID(), "endTime", span.EndTime())
		}

		if err := c.engineTrace(exp.enginePublishes).ExportSpans(ctx, spans); err != nil {
			return fmt.Errorf("export %d spans: %w", len(spans), err)
		}

		return nil
	}); err != nil {
		return err
	}
	// Consume reads the first response's answers before it returns; the
	// consuming goroutine never changes them. The trace subscription
	// connects first, so they settle the log subscription's mode.
	c.ingestsTelemetry = exp.engineIngests && c.nestedSessionPort == 0
	c.publishesTelemetry = c.forwardsWithoutCloud(exp.enginePublishes)
	c.telemetryFeatures = exp.features
	// The frontend reads all of the session's display text from the store,
	// so it must hold this client's own too.
	c.logsPresence = c.EngineLogsPresence &&
		exp.features[enginetel.LiveFeatureLogPresence] &&
		c.ingestsTelemetry &&
		(!c.EngineCloudTelemetry || exp.enginePublishes)
	return nil
}

func (c *Client) exportLogs(ctx context.Context, httpClient *httpClient) error {
	exp := &otlpConsumer{
		path:       "/v1/logs",
		traceID:    trace.SpanContextFromContext(ctx).TraceID(),
		clientID:   c.ID,
		httpClient: httpClient,
		eg:         c.telemetry,
		delivered:  &c.logsDelivered,
	}
	if c.logsPresence {
		exp.query = url.Values{enginetel.LiveDisplayParam: {enginetel.LiveDisplayPresence}}.Encode()
	}

	return exp.Consume(ctx, func(data []byte, encoding liveTelemetryEncoding) error {
		c.telemetryFrameAt.Store(time.Now().UnixNano())
		var req collogspb.ExportLogsServiceRequest
		if err := unmarshalLiveTelemetry(data, encoding, &req); err != nil {
			return fmt.Errorf("unmarshal spans: %w", err)
		}
		enginetel.NormalizeLogsRequest(&req)
		if err := telemetry.ReexportLogsFromPB(ctx, c.engineLogs(exp.enginePublishes), req.GetResourceLogs()); err != nil {
			return fmt.Errorf("re-export logs: %w", err)
		}
		return nil
	})
}

func (c *Client) exportMetrics(ctx context.Context, httpClient *httpClient) error {
	exp := &otlpConsumer{
		path:       "/v1/metrics",
		traceID:    trace.SpanContextFromContext(ctx).TraceID(),
		clientID:   c.ID,
		httpClient: httpClient,
		eg:         c.telemetry,
	}

	return exp.Consume(ctx, func(data []byte, encoding liveTelemetryEncoding) error {
		var req colmetricspb.ExportMetricsServiceRequest
		if err := unmarshalLiveTelemetry(data, encoding, &req); err != nil {
			return fmt.Errorf("unmarshal metrics: %w", err)
		}
		enginetel.NormalizeMetricsRequest(&req)
		if err := enginetel.ReexportMetricsFromPB(ctx, c.engineMetrics(exp.enginePublishes), &req); err != nil {
			return fmt.Errorf("re-export metrics: %w", err)
		}
		return nil
	})
}

func (c *Client) init(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", "http://dagger"+engine.InitEndpoint, nil)
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}

	req.SetBasicAuth(c.engineToken(), "")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("do init: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	return resp.Body.Close()
}

func clientShutdownTimeout() time.Duration {
	timeout := 10 * time.Second
	if timeoutStr, ok := os.LookupEnv(shutdownTimeoutEnvName); ok {
		if interval, err := time.ParseDuration(timeoutStr); err == nil {
			timeout = interval
		} else {
			slog.Warn("invalid "+shutdownTimeoutEnvName+" value, using default 10 seconds", "error", err)
		}
	}
	return timeout
}

// shutdownTimeout bounds the whole shutdown: the client's shutdown timeout,
// plus the stop timeout of an interrupted session, whose work the engine
// stops gracefully before it shuts the session down.
func (c *Client) shutdownTimeout() time.Duration {
	return clientShutdownTimeout() + time.Duration(c.interruptStopTimeout.Load())
}

// Interrupt asks the engine to stop the session's work: its services and the
// execs that its cancelled requests leave get SIGTERM, and SIGKILL after
// stopTimeout. Call it before cancelling the requests, so the engine knows to
// stop their execs gracefully. With force, whatever is still stopping gets
// SIGKILL at once.
func (c *Client) Interrupt(ctx context.Context, stopTimeout time.Duration, force bool) error {
	query := url.Values{}
	if force {
		query.Set(engine.InterruptForceParam, "true")
	} else {
		query.Set(engine.InterruptStopTimeoutParam, stopTimeout.String())
		if stopTimeout > 0 {
			c.interruptStopTimeout.Store(int64(stopTimeout))
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://dagger"+engine.InterruptEndpoint+"?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}
	req.SetBasicAuth(c.engineToken(), "")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("interrupt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("interrupt: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *Client) shutdownServer(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.shutdownTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "http://dagger"+engine.ShutdownEndpoint, nil)
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}

	req.SetBasicAuth(c.engineToken(), "")

	timing := newRequestTiming()
	req = req.WithContext(httptrace.WithClientTrace(ctx, timing.trace()))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("do shutdown (%s): %w", timing, err)
	}

	return resp.Body.Close()
}

// requestTiming records how far a request to the engine got, so an error can
// say whether the request waited for a connection or for the engine's answer.
// The transport may retry a request on another connection; the timing then
// describes the last attempt.
type requestTiming struct {
	start time.Time

	mu       sync.Mutex
	attempts int
	gotConn  time.Duration
	reused   bool
	wrote    time.Duration
}

func newRequestTiming() *requestTiming {
	return &requestTiming{start: time.Now()}
}

func (t *requestTiming) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.attempts++
			t.gotConn, t.reused, t.wrote = 0, false, 0
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.gotConn = time.Since(t.start)
			t.reused = info.Reused
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.wrote = time.Since(t.start)
		},
	}
}

func (t *requestTiming) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	elapsed := time.Since(t.start).Round(time.Millisecond)
	var s string
	switch {
	case t.gotConn == 0:
		s = fmt.Sprintf("no connection to the engine after %s", elapsed)
	case t.wrote == 0:
		s = fmt.Sprintf("%s connection after %s, request not sent after %s", t.connKind(), t.gotConn.Round(time.Millisecond), elapsed)
	default:
		s = fmt.Sprintf("%s connection after %s, request sent after %s, no response after %s", t.connKind(), t.gotConn.Round(time.Millisecond), t.wrote.Round(time.Millisecond), elapsed)
	}
	if t.attempts > 1 {
		s = fmt.Sprintf("connection attempt %d: %s", t.attempts, s)
	}
	return s
}

func (t *requestTiming) connKind() string {
	if t.reused {
		return "reused"
	}
	return "new"
}

func (c *Client) withClientCloseCancel(ctx context.Context) (context.Context, context.CancelCauseFunc, error) {
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	select {
	case <-c.closeCtx.Done():
		return nil, nil, errors.New("client closed")
	default:
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-c.closeCtx.Done():
			cancel(fmt.Errorf("client closed: %w", context.Cause(c.closeCtx)))
		case <-ctx.Done():
		}
	}()
	return ctx, cancel, nil
}

func (c *Client) DialContext(ctx context.Context, _, _ string) (conn net.Conn, err error) {
	ctx, cancel, err := c.withClientCloseCancel(ctx)
	if err != nil {
		return nil, err
	}
	conn, err = c.dialContextNoClientClose(ctx)
	if err != nil {
		return nil, err
	}
	go func() {
		<-c.closeCtx.Done()
		cancel(errors.New("dial context closed"))
		conn.Close()
	}()
	return conn, nil
}

func (c *Client) engineToken() string {
	if c.nestedSessionPort != 0 {
		return c.nestedSessionToken
	}
	return c.SecretToken
}

func (c *Client) dialContextNoClientClose(ctx context.Context) (net.Conn, error) {
	isNestedSession := c.nestedSessionPort != 0
	if isNestedSession {
		return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", c.nestedSessionPort))
	} else {
		return c.connector.Connect(ctx)
	}
}

func (c *Client) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// propagate span from per-request client headers, otherwise all spans
	// end up beneath the client session span
	ctx := telemetry.Propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))

	ctx, cancel, err := c.withClientCloseCancel(ctx)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("client has closed: " + err.Error()))
		return
	}
	r = r.WithContext(ctx)
	defer cancel(errors.New("client done serving HTTP"))

	if c.SecretToken != "" {
		username, _, ok := r.BasicAuth()
		if !ok || username != c.SecretToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="Access to the Dagger engine session"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	if err := c.SessionLost(); err != nil {
		writeSessionLost(w, r, err)
		return
	}

	// A local SDK request may have no child metadata. Do not proxy a
	// sharing operation as the client that signed the session challenge.
	if r.URL.Path == engine.ShareServiceEndpoint || r.URL.Path == engine.ImportServiceEndpoint {
		http.Error(w, "service sharing requires a top-level client", http.StatusForbidden)
		return
	}
	if r.URL.Path == streams.ServerPath {
		c.nativeServers.ServeHTTP(w, r)
		return
	}

	// A child that is a Dagger client itself, such as the CLI, sends its own
	// client metadata. Pass it on as this client's child, so the engine serves
	// it as a nested client of this one, with a lifetime of its own, rather
	// than as this client.
	if md := r.Header.Get(engine.ClientMetadataMetaKey); md != "" {
		r.Header.Add(engine.ChildClientMetadataMetaKey, md)
		r.Header.Del(engine.ClientMetadataMetaKey)
	}

	proxyReq := &http.Request{
		Method: r.Method,
		URL: &url.URL{
			Scheme:     "http",
			Host:       "dagger",
			Path:       r.URL.Path,
			RawPath:    r.URL.RawPath,
			RawQuery:   r.URL.RawQuery,
			ForceQuery: r.URL.ForceQuery,
		},
		Header: r.Header,
		Body:   r.Body,
	}
	proxyReq = proxyReq.WithContext(ctx)

	// handle the case of dagger shell websocket, which hijacks the connection and uses it as a raw net.Conn
	if proxyReq.Header["Upgrade"] != nil && proxyReq.Header["Upgrade"][0] == "websocket" {
		c.serveHijackedHTTP(ctx, cancel, w, proxyReq)
		return
	}

	resp, err := c.httpClient.Do(proxyReq)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("http do: " + err.Error()))
		return
	}
	defer resp.Body.Close()
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	// Flush the headers right away rather than waiting for the first body
	// write. The telemetry streams no longer depend on this — the engine
	// writes a DTS1 hello frame (or the SSE "subscribed" event) right after
	// the headers, and those body bytes flush through writeFlusher below —
	// but it is cheap and keeps other streamed responses, and any nested
	// client waiting on headers alone, from stalling behind an idle body.
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	_, err = io.Copy(writeFlusher{w}, resp.Body)
	if err != nil && !errors.Is(err, context.Canceled) {
		// The headers are sent already: abort the response, so the client
		// sees an error rather than a clean end. A stream that its client
		// resets ends here too, so do not log a stack trace.
		panic(http.ErrAbortHandler)
	}
	// Forward trailers, such as the status of a gRPC call. They are known
	// only once the body is read.
	for k, vs := range resp.Trailer {
		for _, v := range vs {
			w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}

// writeSessionLost answers a request on a session the engine has retired. A
// query gets the body the engine itself sends for a released session, a
// GraphQL error with status 200, so SDKs surface the cause the same way.
func writeSessionLost(w http.ResponseWriter, r *http.Request, err error) {
	if r.URL.Path != engine.QueryEndpoint {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	body, marshalErr := json.Marshal(graphql.Response{
		Errors: gqlerror.List{{Message: err.Error()}},
	})
	if marshalErr != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// writeFlusher flushes after every write.
//
// This is particularly important for streamed response bodies like /v1/logs and /v1/traces,
// and possibly GraphQL subscriptions in the future, though those might use WebSockets anyway,
// which is already given special treatment.
type writeFlusher struct {
	http.ResponseWriter
}

func (w writeFlusher) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		return n, err
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, nil
}

func (c *Client) serveHijackedHTTP(ctx context.Context, cancel context.CancelCauseFunc, w http.ResponseWriter, r *http.Request) {
	slog.Warn("serving hijacked HTTP with trace", "ctx", trace.SpanContextFromContext(ctx).TraceID())

	serverConn, err := c.DialContext(ctx, "", "")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("dial server: " + err.Error()))
		return
	}
	// DialContext handles closing returned conn when Client is closed

	// Hijack the client conn so we can use it as a raw net.Conn and proxy that w/ the server.
	// Note that after hijacking no more headers can be written, we can only panic (which will
	// get caught by the http server that called ServeHTTP)
	hij, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("not a hijacker"))
		return
	}
	clientConn, _, err := hij.Hijack()
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("hijack: " + err.Error())) //nolint:gosec // G705: a plain-text proxy error, not rendered as HTML
		return
	}
	go func() {
		<-c.closeCtx.Done()
		cancel(errors.New("client closing hijacked HTTP"))
		clientConn.Close()
	}()

	// send the initial client http upgrade request to the server
	r.Header = c.AppendHTTPRequestHeaders(r.Header)
	if err := r.Write(serverConn); err != nil {
		panic(fmt.Errorf("write upgrade request: %w", err))
	}

	// proxy the connections both directions
	var eg errgroup.Group
	eg.Go(func() error {
		defer serverConn.Close()
		defer clientConn.Close()
		_, err := io.Copy(serverConn, clientConn)
		if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("copy client to server: %w", err)
		}
		return nil
	})
	eg.Go(func() error {
		defer serverConn.Close()
		defer clientConn.Close()
		_, err := io.Copy(clientConn, serverConn)
		if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("copy server to client: %w", err)
		}
		return nil
	})
	if err := eg.Wait(); err != nil {
		panic(err)
	}
}

func (c *Client) Do(
	ctx context.Context,
	query string,
	opName string,
	variables map[string]any,
	data any,
) (rerr error) {
	ctx, cancel, err := c.withClientCloseCancel(ctx)
	if err != nil {
		return err
	}
	defer cancel(errors.New("Client.Do done"))
	if err := c.SessionLost(); err != nil {
		return err
	}

	gqlClient := graphql.NewClient("http://dagger"+engine.QueryEndpoint, c.httpClient)

	req := &graphql.Request{
		Query:     query,
		Variables: variables,
		OpName:    opName,
	}
	resp := &graphql.Response{}

	err = gqlClient.MakeRequest(ctx, req, resp)
	if err != nil {
		return fmt.Errorf("make request: %w", err)
	}
	if resp.Errors != nil {
		errs := make([]error, len(resp.Errors))
		for i, err := range resp.Errors {
			errs[i] = err
		}
		return errors.Join(errs...)
	}

	if data != nil {
		dataBytes, err := json.Marshal(resp.Data)
		if err != nil {
			return fmt.Errorf("marshal data: %w", err)
		}
		err = json.Unmarshal(dataBytes, data)
		if err != nil {
			return fmt.Errorf("unmarshal data: %w", err)
		}
	}
	return nil
}

// A client to the Dagger API hooked up directly with this engine client.
func (c *Client) Dagger() *dagger.Client {
	return c.daggerClient
}

// NumCPU returns the number of CPUs available on the engine host.
func (c *Client) NumCPU() int {
	return c.numCPU
}

// env is in form k1=v1,k2=v2;k3=v3... with ';' used to separate multiple cache configs.
// any value that itself needs ';' can use '\;' to escape it.
func cacheConfigFromEnv(envName string) ([]*controlapi.CacheOptionsEntry, error) {
	envVal, ok := os.LookupEnv(envName)
	if !ok {
		return nil, nil
	}
	configKVs := strings.Split(envVal, ";")
	// handle '\;' as an escape in case ';' needs to be used in a cache config setting rather than as
	// a delimiter between multiple cache configs
	for i := len(configKVs) - 2; i >= 0; i-- {
		if strings.HasSuffix(configKVs[i], `\`) {
			configKVs[i] = configKVs[i][:len(configKVs[i])-1] + ";" + configKVs[i+1]
			configKVs = slices.Delete(configKVs, i+1, i+2)
		}
	}

	cacheConfigs := make([]*controlapi.CacheOptionsEntry, 0, len(configKVs))
	for _, kvsStr := range configKVs {
		kvs := strings.Split(kvsStr, ",")
		if len(kvs) == 0 {
			continue
		}
		attrs := make(map[string]string)
		for _, kv := range kvs {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid form for cache config %q", kv)
			}
			attrs[parts[0]] = parts[1]
		}
		typeVal, ok := attrs["type"]
		if !ok {
			return nil, fmt.Errorf("missing type in cache config: %q", envVal)
		}
		delete(attrs, "type")
		cacheConfigs = append(cacheConfigs, &controlapi.CacheOptionsEntry{
			Type:  typeVal,
			Attrs: attrs,
		})
	}
	return cacheConfigs, nil
}

func allCacheConfigsFromEnv() (cacheImportConfigs []*controlapi.CacheOptionsEntry, cacheExportConfigs []*controlapi.CacheOptionsEntry, rerr error) {
	// cache import only configs
	cacheImportConfigs, err := cacheConfigFromEnv(cacheImportsConfigEnvName)
	if err != nil {
		return nil, nil, fmt.Errorf("cache import config from env: %w", err)
	}

	// cache export only configs
	cacheExportConfigs, err = cacheConfigFromEnv(cacheExportsConfigEnvName)
	if err != nil {
		return nil, nil, fmt.Errorf("cache export config from env: %w", err)
	}

	// this env sets configs for both imports and exports
	cacheConfigs, err := cacheConfigFromEnv(cacheConfigEnvName)
	if err != nil {
		return nil, nil, fmt.Errorf("cache config from env: %w", err)
	}
	for _, cfg := range cacheConfigs {
		cacheImportConfigs = append(cacheImportConfigs, cfg)
		cacheExportConfigs = append(cacheExportConfigs, cfg)
	}

	return cacheImportConfigs, cacheExportConfigs, nil
}

func (c *Client) clientMetadata() engine.ClientMetadata {
	sshAuthSock := os.Getenv("SSH_AUTH_SOCK")
	// expand ~ into absolute path for consistent behavior with CLI
	// ⚠️ When updating clientMetadata's logic, please also update setupNestedClient
	// for consistent behavior of CLI inside nested execution
	homeDir, err := os.UserHomeDir()
	if err == nil {
		expandedPath, err := pathutil.ExpandHomeDir(homeDir, sshAuthSock)
		if err == nil {
			sshAuthSock = expandedPath
		}
	}

	clientVersion := c.Version
	if clientVersion == "" {
		clientVersion = engine.Version
	}

	var cloudOrg string
	if o, _ := auth.CurrentOrgName(); o != "" {
		cloudOrg = o
	}

	var remoteEngineID string
	cloudClaimID := os.Getenv(cloudClaimIDEnvName)
	if c.connector != nil {
		remoteEngineID = c.connector.EngineID()
		if claimID := c.connector.ClaimID(); claimID != "" {
			cloudClaimID = claimID
		}
	}

	md := engine.ClientMetadata{
		ClientID:                       c.ID,
		ClientVersion:                  clientVersion,
		SessionID:                      c.SessionID,
		ClientSecretToken:              c.SecretToken,
		ClientHostname:                 c.hostname,
		ClientStableID:                 c.stableClientID,
		DefaultGitAuth:                 c.DefaultProviders.GitAuth != "",
		DefaultRegistryAuth:            c.DefaultProviders.RegistryAuth != "",
		UpstreamCacheImportConfig:      c.upstreamCacheImportOptions,
		UpstreamCacheExportConfig:      c.upstreamCacheExportOptions,
		Labels:                         c.labels.AsMap(),
		CloudOrg:                       cloudOrg,
		CloudEngine:                    strings.HasPrefix(c.RunnerHost, engine.CloudRunnerHostPrefix),
		DoNotTrack:                     analytics.DoNotTrack(),
		Interactive:                    c.Interactive,
		InteractiveCommand:             c.InteractiveCommand,
		SSHAuthSocketPath:              sshAuthSock,
		AllowedLLMModules:              c.AllowedLLMModules,
		EagerRuntime:                   c.EagerRuntime,
		SingleQuery:                    c.SingleQuery,
		SuppressCompatWorkspaceWarning: c.SuppressCompatWorkspaceWarning,
		CloudAuth:                      c.CloudAuth,
		EnableCloudScaleOut:            c.EnableCloudScaleOut,
		CloudScaleOutEngineID:          remoteEngineID,
		CloudClaimID:                   cloudClaimID,
		Profile:                        c.Profile,
		ProfileEBPF:                    c.ProfileEBPF,
		PromptQueue:                    c.PromptQueue,
	}
	if c.primarySpan.IsValid() {
		md.PrimaryTraceID = c.primarySpan.TraceID().String()
		md.PrimarySpanID = c.primarySpan.SpanID().String()
	}
	if c.EngineCloudTelemetry && c.CloudAuth != nil {
		md.CloudTelemetryPublisher = engine.CloudTelemetryPublisherEngine
		md.CloudURL = c.CloudURL
		md.CredentialsPath = c.CloudCredentialsPath
	}

	md.ExtraModules = slices.Clone(c.ExtraModules)
	if c.Module != "" {
		md.ExtraModules = []engine.ExtraModule{{Ref: c.Module, Main: true}}
	}
	if c.Module == "" && c.LoadWorkspaceModules {
		md.LoadWorkspaceModules = true
	}
	// The scope only narrows workspace module loading, so it travels only
	// when this client asks for it.
	if md.LoadWorkspaceModules {
		md.WorkspaceModuleScope = c.WorkspaceModuleScope
	}
	if c.Workspace != nil {
		md.Workspace = c.Workspace
	}
	if c.WorkspaceEnv != nil {
		md.WorkspaceEnv = c.WorkspaceEnv
	}
	if c.UserConfigPath != "" {
		md.UserConfigPath = c.UserConfigPath
	}
	if !c.LLMConfig.IsEmpty() {
		md.LLMConfig = c.LLMConfig
	}

	return md
}

func (c *Client) AppendHTTPRequestHeaders(headers http.Header) http.Header {
	return c.clientMetadata().AppendToHTTPHeaders(headers)
}

func (c *Client) newHTTPClient() *httpClient {
	return &httpClient{
		inner: &http.Client{
			//nolint:staticcheck // SA1019: x/net's HTTP/2 client and server are deprecated in favor of net/http's; moving off them is its own change
			Transport: &http2.Transport{
				AllowHTTP: true,
				DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
					return c.DialContext(ctx, network, addr)
				},
			},
		},
		headers:     c.AppendHTTPRequestHeaders(http.Header{}),
		secretToken: c.engineToken(),
	}
}

func (c *Client) newTelemetryHTTPClient() *httpClient {
	return &httpClient{
		inner: &http.Client{
			//nolint:staticcheck // SA1019: x/net's HTTP/2 client and server are deprecated in favor of net/http's; moving off them is its own change
			Transport: &http2.Transport{
				AllowHTTP: true,
				DialTLSContext: func(ctx context.Context, _, _ string, _ *tls.Config) (net.Conn, error) {
					return c.dialContextNoClientClose(ctx)
				},
			},
		},
		headers:     c.AppendHTTPRequestHeaders(http.Header{}),
		secretToken: c.engineToken(),
	}
}

type httpClient struct {
	inner       *http.Client
	headers     http.Header
	secretToken string
}

func (c *httpClient) Do(req *http.Request) (*http.Response, error) {
	for k, v := range c.headers {
		if req.Header == nil {
			req.Header = http.Header{}
		}
		req.Header[k] = v
	}
	telemetry.Propagator.Inject(req.Context(), propagation.HeaderCarrier(req.Header))
	if engine.TelemetrySuppressedFromContext(req.Context()) {
		req.Header.Set(engine.SuppressTelemetryHeader, "true")
	}
	req.SetBasicAuth(c.secretToken, "")

	// We're making a request to the engine HTTP/2 server, but these headers are not
	// allowed in HTTP 2+, so unset them in case they came from an HTTP/1 client that
	// we are proxying a request for.
	req.Header.Del("Connection")
	req.Header.Del("Keep-Alive")

	return c.inner.Do(req)
}

func (c *httpClient) Close() error {
	c.inner.CloseIdleConnections()
	return nil
}

func EngineConn(engineClient *Client) DirectConn {
	return func(req *http.Request) (*http.Response, error) {
		if err := engineClient.SessionLost(); err != nil {
			return nil, err
		}
		return engineClient.httpClient.Do(req)
	}
}

type DirectConn func(*http.Request) (*http.Response, error)

func (f DirectConn) Do(r *http.Request) (*http.Response, error) {
	return f(r)
}

func (f DirectConn) Host() string {
	return "dagger"
}

func (f DirectConn) Close() error {
	return nil
}
