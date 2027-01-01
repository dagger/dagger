package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/Khan/genqlient/graphql"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/dagger/dagger/engine/session/sockets"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/internal/buildkit/util/flightcontrol"
	telemetry "github.com/dagger/otel-go"
	"github.com/sirupsen/logrus"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"resenje.org/singleflight"

	"github.com/dagger/dagger/analytics"
	"github.com/dagger/dagger/auth"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/schema"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/ebpf/wcbpf"
	"github.com/dagger/dagger/engine/engineutil"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/dagger/dagger/util/gitutil"
)

type daggerSession struct {
	sessionID          string
	archiveMu          sync.Mutex
	archiveManifest    *archive.Manifest
	archiveExpected    agentcontrol.Expectation
	archiveCloseErr    error
	archiveRegisterErr error
	// archivePendingTitle is a title published before the archive existed.
	archivePendingTitle pendingArchiveTitle
	mainClientCallerID  string
	// cloudClaimID is the Dagger Cloud claim the main client connected under,
	// set when the session is initialized.
	cloudClaimID string
	// startedAt is when the session initialized. Among plain sessions
	// sharing a trace, the earliest-started (outermost) one retains it.
	startedAt time.Time

	// schemaBuilderMemo holds the schemas built for module dependency sets
	// (e.g. a Module's Deps) by any of the session's clients. A function
	// call made from inside a module runs in a fresh nested client, so a
	// per-client memo would rebuild the callee's schema on every call. It
	// is cleared once the session's client scopes have drained.
	schemaBuilderMemo atomic.Pointer[core.SchemaBuilderMemo]

	// checkoutRepos records the repositories made of the clients' own
	// checkouts, which the Query of every client shares. It is allocated on
	// its own: the engine's cached modules keep the Query of the client that
	// loaded them, and a pointer into this struct would keep the whole
	// session with it.
	checkoutRepos *core.CheckoutRegistry

	// wcprofEnabled means this session opted into wall-clock profiling
	// (ClientMetadata.Profile); work for all its clients (including nested
	// module/SDK clients) is recorded even when engine-global recording is
	// off.
	wcprofEnabled bool
	// releaseEBPF releases the eBPF programs the session asked for with its
	// profile (ClientMetadata.ProfileEBPF); nil when it asked for none.
	releaseEBPF func()

	// phase is the session's run of PhaseSession (wcprof_phase.go), from its
	// initialization to the end of its removal: an op over it when it is
	// profiled, and an armed CPU profile's marks. Written under lifecycleMu.
	phase *phaseRun

	// state is read lock-free by observer paths and written only under
	// lifecycleMu. The zero value is sessionStateUninitialized.
	state atomicSessionState

	// lifecycleMu serializes this session's initialization and teardown. It is
	// held across the (potentially slow, up to ~60s) init and teardown work, but
	// NO observer path (Clients/activeClientIDs/clientRecordFromIDs) ever acquires it,
	// so a session stuck initializing or tearing down can never stall the
	// active-clients API or the client-DB GC.
	lifecycleMu sync.Mutex

	// scopeMu is the single serialization point for client lifecycle lease
	// acquisition, release, closing, and session teardown.
	scopeMu        sync.Mutex
	nextScopeID    uint64
	scopeAuthority *engine.ClientScopeAuthority
	scopeWaitCh    chan struct{}

	clientRecords  map[string]*clientRecord  // clientID -> stable identity and routing record
	clientRuntimes map[string]*clientRuntime // clientID -> published non-quiescent execution runtime
	clientMu       sync.RWMutex

	attachables *sessionAttachableManager

	// engineUtilClient is the session-owned engine gateway. Its caller routing
	// is derived from immutable client metadata in context and the session's
	// record/attachable graph, so host access never requires the metadata
	// owner's retained execution runtime.
	engineUtilClient *engineutil.Client
	getClientCaller  func(context.Context, string) (engineutil.SessionCaller, error)

	closingCtx       context.Context
	cancelClosing    context.CancelCauseFunc
	closeClosingOnce sync.Once

	// mainAttachablesCtx ends the main client's attachables. They outlive
	// closingCtx: the main client's shutdown refreshes the Cloud token through
	// them until its final Cloud flush, and ends them after it.
	mainAttachablesCtx context.Context
	endMainAttachables context.CancelCauseFunc

	// wcprofTraceID / wcprofRootSpanID are this session's trace and its session-root
	// (POST /query) span, captured once on the first traced main-client query (when
	// the propagated ids are in hand). At teardown removeDaggerSession stamps the
	// EXACT final engine span count on a carrier span parented here (so it lands in
	// this trace) and Reaps the counter entry. See wcprofSpanCounter
	// (engine/server/wcprofcount.go).
	wcprofTraceID    trace.TraceID
	wcprofRootSpanID trace.SpanID
	wcprofTraceOnce  sync.Once
	// cacheSpans counts the session's cache spans, which the same carrier
	// declares (see cacheSpanCounter).
	cacheSpans *cacheSpanCounter

	// closed after the shutdown endpoint is called
	shutdownCh        chan struct{}
	closeShutdownOnce sync.Once

	// interrupt is the session's graceful interrupt, which its main client
	// asks for with the interrupt endpoint.
	interrupt *sessionInterrupt

	// telemetryEnded is closed once shutdownTelemetry has written the
	// session's last telemetry, the session-end carrier included, to the
	// client stores.
	telemetryEnded   chan struct{}
	endTelemetryOnce sync.Once

	// the http endpoints being served (as a map since APIs like shellEndpoint can add more)
	endpoints  map[string]http.Handler
	endpointMu sync.RWMutex

	// Session-owned trace and log pipelines capture an origin client ID from
	// each emission context and resolve the immutable ancestry graph at export.
	tracerProvider *sdktrace.TracerProvider
	// spanProcessors are tracerProvider's processors, for its shutdown to
	// shut down when the provider can't (enginetel.ShutdownTracerProvider).
	spanProcessors []sdktrace.SpanProcessor
	// spanQueue counts the spans of the bounded live span lane, to report
	// those it dropped when the session's telemetry shuts down.
	spanQueue enginetel.SpanQueueCounts
	// protectedSpans is the session's lossless lane for call and cache
	// spans; its unbounded queue's peak is reported at shutdown.
	protectedSpans *enginetel.ProtectedSpanProcessor
	loggerProvider *sdklog.LoggerProvider
	// logProcessors are loggerProvider's processors, for its shutdown to
	// shut down when the provider can't (enginetel.ShutdownLoggerProvider).
	logProcessors  []sdklog.Processor
	spanExporter   sdktrace.SpanExporter
	logExporter    sdklog.Exporter
	telemetryDebug LifecycleTelemetryCounts
	// workloadTracerProvider sends spans only to the workload export.
	workloadTracerProvider *sdktrace.TracerProvider
	// workloadUses holds the results that the session has used, for the
	// workload export.
	workloadUses *enginetel.WorkloadUses

	// Dagger Cloud publishing, set up when the main client asked the engine
	// to publish the session's telemetry. cloudForwarder publishes the spans
	// and logs from the main client's store and owns their exporters; the
	// metric queue is shared by every client's periodic reader, so the
	// session shuts it down itself.
	cloudForwarder *cloudForwarder
	cloudMetrics   *cloudMetricQueue
	// cloudBound bounds every flush, shutdown and metric export of the Cloud
	// exporters; cloudFlushers publish what the session has sent so far.
	cloudBound    cloudFlushBound
	cloudFlushers []func(context.Context)
	// cloudRefresh admits OAuth token refreshes until the main client's
	// shutdown starts.
	cloudRefresh      *cloudRefreshGate
	cloudPrepareToken func(context.Context) error
	// cloudTokenExpiry is when the session's Cloud token expires, in Unix
	// nanoseconds, or zero when it does not. Token refreshes update it.
	cloudTokenExpiry atomic.Int64

	// informed when a client goes away to prevent hanging on drain
	telemetryPubSub *PubSub
	seenKeys        sync.Map
	// seenKeysRetired says seenKeys is dropped (see retireDeliveryState).
	seenKeysRetired atomic.Bool

	// callPayloadTargets tracks, per immutable call payload digest, where each
	// client delivery target stands in the payload pipeline (see
	// callPayloadState). Producers claim under this lock before any recipe
	// work; the span and log exporters take and settle under it around each
	// write. It is never held across I/O.
	callPayloadMu      sync.Mutex
	callPayloadTargets map[string]map[string]callPayloadState
	// callPayloadCovered records, per digest, the targets for which a
	// completed closure walk has claimed the digest and its whole closure, so
	// later walks can stop there. A release clears it, since the released
	// frame may sit inside any covered closure; callPayloadEpoch counts
	// releases so a walk that raced one records nothing.
	callPayloadCovered map[string]map[string]struct{}
	callPayloadEpoch   uint64
	// callPayloadLost records each (digest, target) whose final export
	// attempt failed (see enginetel.IsFinalExportAttempt) and nothing has
	// claimed or taken since. While one is pending on a route, a replay whose
	// root someone already claimed walks its closure once more, since that
	// claim no longer proves the closure reached the client. A repair walk
	// claims only pending pairs, and marks each one it claims repaired for
	// good, so every repair copy spends at least one pair: a payload gets at
	// most one repair copy per target it was lost for, however many walks run
	// and whatever becomes of the copies. callPayloadLostTargets
	// counts the pending pairs per target and callPayloadLostCount in total,
	// so a replay with nothing lost tests one integer inside the root claim
	// it makes anyway, and route checks never scan the pairs.
	callPayloadLost        map[callPayloadKey]callPayloadLoss
	callPayloadLostTargets map[string]int
	callPayloadLostCount   int
	// callPayloadRepaired records, per root, the targets for which a replay
	// started a repair walk since the last loss, so each root walks at most
	// once per loss.
	callPayloadRepaired map[string]map[string]struct{}
	// callPayloadsRetired says the session has ended and its state above is
	// dropped (see retireDeliveryState): nothing is claimed, taken or recorded
	// any more.
	callPayloadsRetired bool

	services    *core.Services
	agents      *core.AgentRuntimes
	mcpSessions *core.MCPSessions
	resolver    *serverresolver.Resolver

	analytics analytics.Tracker

	authProvider *auth.RegistryAuthProvider

	dagqlMu       sync.Mutex
	dagqlCond     *sync.Cond
	dagqlInFlight int
	dagqlClosing  bool

	interactive        bool
	interactiveCommand []string

	allowedLLMModules []string

	// approvals remembers the owners' session grants (see requestApproval)
	approvals approvalGrants
	// promptAnswers remembers the answers to prompts asked to be remembered
	// (see Server.Prompt)
	promptAnswers promptAnswers
	// promptQueues holds the prompts queued for the clients that answer
	// them over HTTP (see prompt_queue.go)
	promptQueues promptQueues
	// gitRemoteDefaults remembers push destinations' default branches, and
	// ownerOrigins the origins of the owners' workspace checkouts (see
	// git_push_policy.go).
	gitRemoteDefaults gitRemoteDefaults
	ownerOrigins      ownerOrigins
	checkoutOrigins   checkoutOrigins

	lockFiles  map[workspaceLockKey]*workspaceLockState
	lockFileMu sync.RWMutex
	// remoteLocks is guarded by lockFileMu.
	remoteLocks map[remoteLockKey]*remoteLockState
}

type workspaceLockKey struct {
	ownerClientID string
	lockPath      string
}

// remoteLockKey names the lock of a remote Git workspace.
type remoteLockKey struct {
	// root is the result ID of the tree that holds the lock.
	root     uint64
	lockPath string
}

type remoteLockState struct {
	// mu is held while the lock is read, so lookups made at once read it once.
	mu sync.Mutex
	// lock is nil until it has been read, and is not changed after that.
	lock *workspace.Lock
}

type workspaceLockState struct {
	ws       *core.Workspace
	lockPath string
	lock     *workspace.Lock
	delta    *workspace.Lock
	// readDigest is the digest of the lock as it was read, without the lookups
	// staged since.
	readDigest string
	loaded     bool
	dirty      bool
}

// daggerSessionState is the lifecycle state of a session. It is intentionally
// int-backed (rather than string) so it can be stored in an atomic and read by
// observers without locking; the zero value is sessionStateUninitialized.
type daggerSessionState int32

const (
	sessionStateUninitialized daggerSessionState = iota
	sessionStateInitialized
	sessionStateRemoved
)

func (s daggerSessionState) String() string {
	switch s {
	case sessionStateUninitialized:
		return "uninitialized"
	case sessionStateInitialized:
		return "initialized"
	case sessionStateRemoved:
		return "removed"
	default:
		return fmt.Sprintf("unknown(%d)", int32(s))
	}
}

// atomicSessionState wraps the session's lifecycle state so it can be read
// lock-free by observer paths (Clients/activeClientIDs/clientRecordFromIDs). Writes
// only ever happen while holding the session's lifecycleMu, which serializes
// state transitions; the atomic is what makes concurrent lock-free reads safe.
type atomicSessionState struct {
	v atomic.Int32
}

func (a *atomicSessionState) Load() daggerSessionState   { return daggerSessionState(a.v.Load()) }
func (a *atomicSessionState) Store(s daggerSessionState) { a.v.Store(int32(s)) }

// clientRecord is the stable, lightweight identity and routing descriptor for
// one client. Records remain published for the entire session independently of
// retained executable runtimes.
type clientRecord struct {
	// SDKs inside an exec reach this session port directly.
	nativeServers  sockets.Router
	daggerSession  *daggerSession
	clientID       string
	clientVersion  string
	secretToken    string
	clientMetadata *engine.ClientMetadata
	// metadataSealed and clientMetadata bootstrap mutation are protected by
	// daggerSession.scopeMu. Once sealed, clientMetadata is immutable and every
	// externally returned value is a deep clone of it.
	metadataSealed bool

	// Live LLM configuration is separate from immutable bootstrap metadata.
	// Protected by daggerSession.scopeMu; revision > 0 includes explicit reset.
	llmConfig         *engine.LLMConfig
	llmConfigRevision uint64

	// closed after the shutdown endpoint is called
	shutdownCh        chan struct{}
	closeShutdownOnce sync.Once

	// If the client is nested, parentClientIDs is its immutable ancestry from
	// the session root to its direct parent.
	parentClientIDs []string

	// accepting is protected by the session scopeMu and changes monotonically
	// from true to false. The opaque transport handle is stable record identity;
	// its typed lease is owned by the currently published runtime.
	accepting       bool
	nestedTransport *engine.NestedClientTransport

	// closedAt records the serialized reachability close from any source.
	// quiescentAt records the one transition that atomically unpublished the
	// runtime. shutdownAt separately records the first /shutdown signal for
	// diagnostics; none of these fields drive reclamation.
	closedAt    time.Time
	quiescentAt time.Time
	shutdownAt  time.Time

	// Nested clients created by one exec route through its exact bootstrap
	// attachables client; this is sealed at transport registration and never
	// selected from request metadata.
	attachablesClientID string

	// attachablesFromExecHelper says that the exec's session helper registers
	// the attachables, so waits for them end with the exec. Sealed with
	// attachablesClientID.
	attachablesFromExecHelper bool

	// Synthetic clients may route host services through this stable ancestor ID.
	hostServiceProxyClientID string

	// telemetryUnread says nothing reads this client's telemetry store, so
	// telemetry is not written to it and it has none. Sealed at transport
	// registration. It is set for an exec's own identity, shared by its SDK
	// calls and its session helper, and for in-engine SDK clients: none of
	// them subscribe. Root clients, and nested clients registered under an
	// identity of their own (a CLI, which subscribes to its own stream), keep
	// their store.
	telemetryUnread bool

	// SDK clients execute inside the engine and have no host-side attachables.
	// Reject their attachable lookups instead of waiting or proxying to an ancestor.
	inertAttachables bool

	// ownsAttachables says that this nested client registers attachables of
	// its own and owns the host they serve, as a root client owns its: an
	// interactive CLI in an exec (see RegisterNestedCLITransportForExec). It
	// is then a root of ownership for gitPushOwner, unless it serves a
	// module. Sealed at transport registration by the engine, from how the
	// client first connected, never taken from client metadata.
	ownsAttachables bool

	// children are the nested clients this client serves to its own child
	// processes, by client ID (see serveChildClient). A closed child stays, so
	// its ID is never bound again. Once childrenClosed is set, the client has
	// closed and takes no new children.
	childrenMu     sync.Mutex
	children       map[string]*childClient
	childrenClosed bool
}

// clientRuntime is reclaimable executable state for a client record. A runtime
// is published only while reachability or a typed executable/durable lease can
// still use it. Its record remains session-long after the runtime is atomically
// unpublished at the client's quiescent transition.
type clientRuntime struct {
	*clientRecord

	// lifecycleLeases and transport ownership are protected by scopeMu.
	lifecycleLeases        map[uint64]clientLifecycleLeaseRecord
	transportLease         *engine.ClientLifecycleLease
	parentClientScopeLease *engine.ClientLifecycleLease
	reclaiming             bool

	state   clientRuntimeState
	stateMu sync.RWMutex
	// the number of active http requests to any endpoint from this client,
	// used to determine when to cleanup the client+session
	activeCount int

	dag       *dagql.Server
	dagqlRoot *core.Query

	// if the client is coming from a module, this is that module
	mod dagql.ObjectResult[*core.Module]

	// the set of modules being served to this client, with per-module
	// install policy (constructor vs type-only)
	servedMods *core.SchemaBuilder
	// the names of the served modules the client served itself, with -m or
	// through the API, as opposed to its workspace's (guarded by stateMu)
	clientModuleNames map[string]struct{}
	// the default deps that each client/module starts out with (currently just core)
	defaultDeps *core.SchemaBuilder
	// schema builders memoized per module set for this client's handle
	// loads (core.Query.ModDepsForCall); dropped with the client's heavy
	// state so the servers it holds never outlive the client
	schemaBuilderMemo *core.SchemaBuilderMemo

	// If the client is itself from a function call in a user module, this is set with the
	// metadata of that ongoing function call
	fnCall *core.FunctionCall

	// gitIdentityDecisions remembers the owner's answers to Git identity
	// requests by the call that asked (see gitIdentityMemoKey).
	gitIdentityDecisions sync.Map

	cloudArtifactMu         sync.Mutex
	cloudArtifactClients    map[string]*engineclient.Client
	cloudArtifactLLMConfigs map[string]*cloudLLMConfigState
	cloudArtifactClosed     bool
	cloudArtifactConnect    singleflight.Group[string, *engineclient.Client]

	// Trace and log providers are session-owned. These lightweight bound
	// exporters are retained only for integrations that deliver telemetry for a
	// known client without an emission context (for example cloud scale-out).
	spanExporter sdktrace.SpanExporter
	logExporter  sdklog.Exporter

	// Retain the recovered telemetry store while this runtime can produce data.
	// Readers hold independent references and can outlive runtime reclamation.
	telemetryDBMu sync.Mutex
	telemetryDB   *clientdb.DB

	// Metrics are owned by the live runtime. The typed lease invariant proves
	// that no producer remains when the runtime becomes quiescent, so its one
	// provider and periodic reader can be flushed and shut down at reclamation.
	metricMu              sync.Mutex
	meterProvider         *sdkmetric.MeterProvider
	metricExporter        sdkmetric.Exporter
	workloadReadings      *enginetel.WorkloadReadings
	workloadMeterProvider *sdkmetric.MeterProvider
	telemetryDebug        LifecycleTelemetryCounts

	// Workspace and extra module loading is deferred from initializeClientRuntime
	// to serveQuery because it requires the client's engine utility session, which
	// isn't available during initialization (the session attachables request
	// is blocked on the same locks that initializeClientRuntime holds).

	// Whether this client should detect its own workspace binding.
	// Non-module clients detect their own workspace; module clients inherit a
	// parent workspace binding instead.
	pendingWorkspaceLoad bool
	workspaceMu          sync.Mutex
	workspaceLoaded      bool
	workspaceErr         error

	// workspaceReadEpoch is a monotonically bumped token folded into cached
	// Workspace.file / Workspace.directory host reads' per-client cache
	// namespace. Bumped on Workspace.export so a long-lived session re-reads
	// the host after the workspace's on-disk content changed under it, instead
	// of serving a stale per-client host.directory snapshot cached earlier in
	// the session. Atomic (not guarded by workspaceMu) so a read resolver can
	// consult it without risking the workspaceMu that ensureWorkspaceLoaded
	// holds across module loading.
	workspaceReadEpoch atomic.Uint64

	// Cached workspace result from ensureWorkspaceLoaded.
	workspace *core.Workspace

	pendingModules      []pendingModule      // gathered in detectAndLoadWorkspaceWithRootfs
	pendingExtraModules []engine.ExtraModule // populated from clientMD, can arrive late
	modulesMu           sync.Mutex
	extraModulesLoaded  bool
	extraModulesErr     error
	// load failures by moduleProgressName; failed modules stay pending to keep
	// reporting their error
	failedModules map[string]error

	reportedFailedModules map[string]bool
	// configErr is a workspace config that could not be made effective — a
	// failed [[include]], or a module left without a source — for a client
	// that does not auto-load modules. The workspace still binds, so a config
	// edit can repair it, and EnsureWorkspaceModules returns it.
	configErr error
	// whether a workspace main module has been served (extras outrank ambient)
	mainServed bool
	// resolved identities already served, for cross-batch deduplication
	servedModuleKeys map[string]struct{}
	// served workspace module names, so demand filters recognize them without
	// reloading
	servedWorkspaceModuleNames map[string]struct{}
	// whether the client-declared workspace module scope was applied; the
	// scope is one-shot so later introspections load everything (guarded by
	// modulesMu)
	workspaceModuleScopeConsumed bool
	singleQueryMu                sync.Mutex
	singleQueryServed            bool
}

func (srv *Server) getCoreSchemaBase(ctx context.Context) (*schema.CoreSchemaBase, error) {
	srv.coreSchemaBaseMu.Lock()
	defer srv.coreSchemaBaseMu.Unlock()

	if srv.coreSchemaBase != nil {
		return srv.coreSchemaBase, nil
	}

	base, err := schema.NewCoreSchemaBase(ctx, srv)
	if err != nil {
		return nil, err
	}
	srv.coreSchemaBase = base
	return base, nil
}

type clientRuntimeState string

const (
	clientStateUninitialized clientRuntimeState = "uninitialized"
	clientStateInitialized   clientRuntimeState = "initialized"
	clientStateReclaimed     clientRuntimeState = "reclaimed"
)

func (client *clientRuntime) String() string {
	return fmt.Sprintf("<Client %s: %s>", client.clientID, client.state)
}

func (client *clientRuntime) closeCloudArtifactClients(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sessionTelemetryFlushTimeout)
	defer cancel()
	if budget := client.daggerSession.cloudBound.budget; budget != nil {
		if deadline, ok := budget.current(); ok {
			var cancelBudget context.CancelFunc
			ctx, cancelBudget = context.WithDeadline(ctx, deadline)
			defer cancelBudget()
		}
	}
	client.cloudArtifactMu.Lock()
	client.cloudArtifactClosed = true
	clients := client.cloudArtifactClients
	client.cloudArtifactClients = nil
	client.cloudArtifactMu.Unlock()
	var group errgroup.Group
	for _, remote := range clients {
		group.Go(func() error { return remote.CloseWithContext(ctx) })
	}
	return group.Wait()
}

// releaseHeavyState drops every execution-only edge after the runtime has been
// atomically unpublished. Released leases let go of the session, but anything
// else that still reaches this small shell cannot retain a DagQL/schema graph
// through the fields cleared here. Zero typed leases proves no legitimate
// execution can race these writes.
func (client *clientRuntime) releaseHeavyState() {
	if err := client.closeCloudArtifactClients(context.Background()); err != nil {
		slog.Error("close cloud artifact clients", "error", err)
	}
	client.stateMu.Lock()
	client.state = clientStateReclaimed
	client.dag = nil
	client.dagqlRoot = nil
	client.mod = dagql.ObjectResult[*core.Module]{}
	client.servedMods = nil
	client.clientModuleNames = nil
	client.defaultDeps = nil
	client.schemaBuilderMemo = nil
	client.fnCall = nil
	client.spanExporter = nil
	client.logExporter = nil
	client.stateMu.Unlock()

	if err := client.closeTelemetryDB(); err != nil {
		slog.Error("error closing quiescent client telemetry store", "clientID", client.clientID, "error", err)
	}

	client.workspaceMu.Lock()
	client.pendingWorkspaceLoad = false
	client.workspaceLoaded = false
	client.workspaceErr = nil
	client.workspace = nil
	client.workspaceMu.Unlock()

	client.modulesMu.Lock()
	client.pendingModules = nil
	client.pendingExtraModules = nil
	client.extraModulesLoaded = false
	client.extraModulesErr = nil
	client.failedModules = nil
	client.reportedFailedModules = nil
	client.configErr = nil
	client.mainServed = false
	client.servedModuleKeys = nil
	client.servedWorkspaceModuleNames = nil
	client.workspaceModuleScopeConsumed = false
	client.modulesMu.Unlock()
}

// parentClientIDsForRegistration validates a client's requested place in the
// session graph and returns its immutable root-to-direct-parent ancestry. An
// intentional root must be explicit; every nested client must name a live,
// ancestry-consistent parent record already published in this session.
func (sess *daggerSession) parentClientIDsForRegistration(clientID, parentClientID string, root bool) ([]string, error) {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()

	var parentIDs []string
	switch {
	case root && parentClientID != "":
		return nil, fmt.Errorf("root client %q cannot specify parent %q", clientID, parentClientID)
	case root:
		// Intentional roots have an explicitly empty route.
	case parentClientID == "":
		return nil, fmt.Errorf("nested client %q is missing parent client ID", clientID)
	case parentClientID == clientID:
		return nil, fmt.Errorf("client ancestry cycle: client %q cannot be its own parent", clientID)
	default:
		parent, ok := sess.clientRecords[parentClientID]
		if !ok {
			return nil, fmt.Errorf("parent client %q not found for nested client %q", parentClientID, clientID)
		}
		parentIDs = append(slices.Clone(parent.parentClientIDs), parentClientID)
	}

	seen := map[string]struct{}{clientID: {}}
	for i, ancestorID := range parentIDs {
		if ancestorID == "" {
			return nil, fmt.Errorf("client %q has empty ancestor at route index %d", clientID, i)
		}
		if _, ok := seen[ancestorID]; ok {
			return nil, fmt.Errorf("client ancestry cycle: client %q reaches %q more than once", clientID, ancestorID)
		}
		seen[ancestorID] = struct{}{}

		ancestor, ok := sess.clientRecords[ancestorID]
		if !ok {
			return nil, fmt.Errorf("ancestor client %q not found for client %q", ancestorID, clientID)
		}
		if !slices.Equal(ancestor.parentClientIDs, parentIDs[:i]) {
			return nil, fmt.Errorf("ancestor client %q has mismatched ancestry for client %q", ancestorID, clientID)
		}
	}

	if existing, ok := sess.clientRecords[clientID]; ok && !slices.Equal(existing.parentClientIDs, parentIDs) {
		return nil, fmt.Errorf("client %q already exists with different parent ancestry", clientID)
	}
	return parentIDs, nil
}

// ancestorRuntimes resolves executable ancestors for operations that need
// module or engine state. Record-only ancestry and telemetry routing never call
// this method and therefore do not imply runtime ownership.
func (sess *daggerSession) ancestorRuntimes(record *clientRecord) ([]*clientRuntime, error) {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()

	ancestors := make([]*clientRuntime, 0, len(record.parentClientIDs))
	for _, parentID := range record.parentClientIDs {
		parent, ok := sess.clientRuntimes[parentID]
		if !ok {
			return nil, fmt.Errorf("ancestor client runtime %q not found for client %q", parentID, record.clientID)
		}
		ancestors = append(ancestors, parent)
	}
	return ancestors, nil
}

// telemetryRouteClientIDs returns the clients whose stores receive record's
// telemetry, in nested-to-ancestor fan-out order: the origin first, followed
// by ancestors from the root to the direct parent, leaving out clients whose
// store nothing reads (see clientRecord.telemetryUnread).
func (sess *daggerSession) telemetryRouteClientIDs(record *clientRecord) ([]string, error) {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()

	for i, parentID := range record.parentClientIDs {
		parent, ok := sess.clientRecords[parentID]
		if !ok {
			return nil, fmt.Errorf("telemetry ancestor client %q not found for client %q", parentID, record.clientID)
		}
		if !slices.Equal(parent.parentClientIDs, record.parentClientIDs[:i]) {
			return nil, fmt.Errorf("telemetry ancestor client %q has mismatched ancestry for client %q", parentID, record.clientID)
		}
	}
	return sess.telemetryReadersLocked(record, record.parentClientIDs), nil
}

// telemetryRouteOriginClientID resolves an immutable origin ID through the
// session's validated client record graph to the clients whose stores receive
// its telemetry (see telemetryRouteClientIDs). Exporters call this at batch delivery
// time, so routing does not retain or require a client runtime.
func (sess *daggerSession) telemetryRouteOriginClientID(originClientID string) ([]string, error) {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()

	record, ok := sess.clientRecords[originClientID]
	if !ok {
		return nil, fmt.Errorf("telemetry origin client %q not found", originClientID)
	}
	route := make([]string, 0, len(record.parentClientIDs)+1)
	route = append(route, originClientID)
	seen := map[string]struct{}{originClientID: {}}
	for _, parentID := range record.parentClientIDs {
		parent, ok := sess.clientRecords[parentID]
		if !ok {
			return nil, fmt.Errorf("telemetry ancestor client %q not found for client %q", parentID, originClientID)
		}
		if _, duplicate := seen[parentID]; duplicate {
			return nil, fmt.Errorf("telemetry route for client %q reaches %q more than once", originClientID, parentID)
		}
		seen[parentID] = struct{}{}
		if len(parent.parentClientIDs) != len(route)-1 || !slices.Equal(parent.parentClientIDs, route[1:]) {
			return nil, fmt.Errorf("telemetry ancestor client %q has mismatched ancestry for client %q", parentID, originClientID)
		}
		route = append(route, parentID)
	}
	return sess.telemetryReadersLocked(record, record.parentClientIDs), nil
}

// telemetryReadersLocked returns origin and its validated ancestors, in that
// order, leaving out clients whose store nothing reads (see
// clientRecord.telemetryUnread). Requires clientMu.
func (sess *daggerSession) telemetryReadersLocked(origin *clientRecord, ancestorIDs []string) []string {
	readers := make([]string, 0, len(ancestorIDs)+1)
	if !origin.telemetryUnread {
		readers = append(readers, origin.clientID)
	}
	for _, ancestorID := range ancestorIDs {
		if !sess.clientRecords[ancestorID].telemetryUnread {
			readers = append(readers, ancestorID)
		}
	}
	return readers
}

// telemetryDeliveryClientIDs preserves the delivery-domain key order used by
// call-payload claims: ancestors root-to-direct, followed by the origin.
func (sess *daggerSession) telemetryDeliveryClientIDs(record *clientRecord) ([]string, error) {
	route, err := sess.telemetryRouteClientIDs(record)
	if err != nil {
		return nil, err
	}
	if record.telemetryUnread {
		return route, nil
	}
	return append(slices.Clone(route[1:]), route[0]), nil
}

// retainTelemetryDB is called during initialization with a request lease held.
// A client whose store nothing reads has none to retain.
func (client *clientRuntime) retainTelemetryDB(ctx context.Context) error {
	if client.telemetryUnread {
		return nil
	}
	client.telemetryDBMu.Lock()
	defer client.telemetryDBMu.Unlock()
	if client.telemetryDB != nil {
		return nil
	}
	db, err := client.telemetryStore(ctx)
	if err != nil {
		return err
	}
	client.telemetryDB = db
	return nil
}

func (client *clientRuntime) closeTelemetryDB() error {
	client.telemetryDBMu.Lock()
	db := client.telemetryDB
	client.telemetryDB = nil
	client.telemetryDBMu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}

// TelemetryDB opens the client's telemetry store with its indexes built, for
// readers that look spans and logs up by their relationships.
// NOTE: be sure to defer closing the DB when done with it, otherwise it may leak
func (record *clientRecord) TelemetryDB(ctx context.Context) (*clientdb.DB, error) {
	return record.daggerSession.telemetryPubSub.srv.clientDBs.Open(ctx, record.clientID)
}

// telemetryStore opens the client's telemetry store without building its
// indexes, for holding it open and for reading its rows in order. Indexes
// are built when a reader that needs them opens it (see TelemetryDB), so a
// session that never has one builds none. Close it when done with it.
func (record *clientRecord) telemetryStore(ctx context.Context) (*clientdb.DB, error) {
	return record.daggerSession.telemetryPubSub.srv.clientDBs.OpenForAppend(ctx, record.clientID)
}

// slowDrainOp flags a shutdown-drain operation that ate a meaningful chunk of
// the drain budget: the CLI allows 10s for the whole shutdown.
const slowDrainOp = 2 * time.Second

func timedProviderOp(ctx context.Context, errs *error, op func(context.Context) error) time.Duration {
	start := time.Now()
	*errs = errors.Join(*errs, op(ctx))
	return time.Since(start)
}

func (sess *daggerSession) clientMetricRuntimes() []*clientRuntime {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()
	clients := make([]*clientRuntime, 0, len(sess.clientRuntimes))
	for _, client := range sess.clientRuntimes {
		clients = append(clients, client)
	}
	return clients
}

func runClientMetricOp(
	ctx context.Context,
	clients []*clientRuntime,
	name string,
	op func(*clientRuntime, context.Context) error,
) error {
	var eg errgroup.Group
	for _, client := range clients {
		eg.Go(func() error {
			if err := op(client, ctx); err != nil {
				return fmt.Errorf("%s for client %s: %w", name, client.clientID, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

func (client *clientRuntime) flushMetrics(ctx context.Context) error {
	client.metricMu.Lock()
	defer client.metricMu.Unlock()
	if client.meterProvider == nil {
		return nil
	}
	var errs error
	if client.workloadMeterProvider != nil {
		errs = client.workloadMeterProvider.ForceFlush(ctx)
	}
	return errors.Join(errs, client.meterProvider.ForceFlush(ctx))
}

func (client *clientRuntime) shutdownMetrics(ctx context.Context) error {
	client.metricMu.Lock()
	if client.meterProvider == nil {
		client.metricMu.Unlock()
		return nil
	}
	var errs error
	if client.workloadMeterProvider != nil {
		errs = errors.Join(errs, client.workloadMeterProvider.Shutdown(ctx))
		client.workloadMeterProvider = nil
	}
	// MeterProvider.Shutdown performs each reader's final collection before it
	// stops the reader. A preceding ForceFlush would collect every reader twice.
	errs = errors.Join(errs, client.meterProvider.Shutdown(ctx))
	client.meterProvider = nil
	client.metricExporter = nil
	client.metricMu.Unlock()

	client.stateMu.Lock()
	client.telemetryDebug.MeterProviders = 0
	client.telemetryDebug.ConfiguredMetricReaders = 0
	client.stateMu.Unlock()
	return errs
}

// shutdownTelemetry is the final session telemetry barrier. Callers must first
// stop and drain every producer and complete cleanup that can emit telemetry.
// Client metrics shut down first so exporter cleanup telemetry is still
// accepted by the session trace/log providers before their final flush.
//
// ctx is the shutdown's own time limit, which exporting protected spans may
// overrun (enginetel.ShutdownTracerProvider). stopCtx is the caller's limit,
// which nothing may; ctx must end when it does.
func (sess *daggerSession) shutdownTelemetry(ctx, stopCtx context.Context) error {
	start := time.Now()
	var errs error
	var traceDur, logDur, metricDur time.Duration
	metricStart := time.Now()
	clients := sess.clientMetricRuntimes()
	errs = errors.Join(errs, runClientMetricOp(ctx, clients, "shutdown metrics", (*clientRuntime).shutdownMetrics))
	metricDur = time.Since(metricStart)
	if sess.tracerProvider != nil {
		traceDur = timedProviderOp(ctx, &errs, sess.tracerProvider.ForceFlush)
	}
	if sess.loggerProvider != nil {
		logDur = timedProviderOp(ctx, &errs, sess.loggerProvider.ForceFlush)
	}
	if sess.tracerProvider != nil {
		var drained bool
		var shutdownErr error
		traceDur += timedProviderOp(ctx, &shutdownErr, func(ctx context.Context) (err error) {
			drained, err = enginetel.ShutdownTracerProvider(ctx, stopCtx, sess.tracerProvider, sess.spanProcessors...)
			return err
		})
		errs = errors.Join(errs, shutdownErr)
		// The bounded lane drops spans rather than stall the session; report
		// how many.
		sess.spanQueue.LogShutdown(slog.With("sessionID", sess.sessionID), drained, shutdownErr)
		// The protected lane never drops on overflow and its queue is
		// unbounded; report the most it held, and what it still held when its
		// shutdown ran out of time.
		if sess.protectedSpans != nil {
			queued, peak := sess.protectedSpans.QueueStats()
			slog.Info("session telemetry protected spans", "sessionID", sess.sessionID, "queued", queued, "peak", peak)
			if held := sess.protectedSpans.Held(); held > 0 {
				slog.Warn("session telemetry protected spans not exported in time", "sessionID", sess.sessionID, "undelivered", held, "error", shutdownErr)
			}
		}
	}
	if sess.workloadTracerProvider != nil {
		traceDur += timedProviderOp(ctx, &errs, sess.workloadTracerProvider.Shutdown)
	}
	if sess.loggerProvider != nil {
		logDur += timedProviderOp(ctx, &errs, func(ctx context.Context) error {
			return enginetel.ShutdownLoggerProvider(ctx, sess.loggerProvider, sess.logProcessors...)
		})
	}
	if sess.cloudForwarder != nil {
		// Nothing reaches the store anymore: the forwarder publishes the
		// rest to Cloud in the background, never holding the teardown.
		sess.cloudForwarder.finish()
	}
	if sess.cloudMetrics != nil {
		// Likewise the session's last metrics: the queue publishes them in
		// the background, never holding the teardown.
		sess.cloudMetrics.finish()
	}
	for _, client := range clients {
		errs = errors.Join(errs, client.closeTelemetryDB())
	}
	if sess.telemetryEnded != nil {
		sess.endTelemetryOnce.Do(func() { close(sess.telemetryEnded) })
	}
	logClientTelemetryOp(slog.With("sessionID", sess.sessionID), "session telemetry shutdown", start, traceDur, logDur, metricDur, errs)
	return errs
}

func logClientTelemetryOp(lg *slog.Logger, what string, start time.Time, traceDur, logDur, metricDur time.Duration, errs error) {
	total := time.Since(start)
	lg = lg.With(
		"duration", total,
		"traces", traceDur,
		"logs", logDur,
		"metrics", metricDur,
		"error", errs,
	)
	switch {
	case total > slowDrainOp:
		lg.Warn("slow " + what)
	case total > 100*time.Millisecond:
		lg.Debug(what)
	default:
		lg.ExtraDebug(what)
	}
}

func (sess *daggerSession) getMainClientCaller(ctx context.Context) (engineutil.SessionCaller, error) {
	return sess.getClientCaller(ctx, sess.mainClientCallerID)
}

func (sess *daggerSession) LoadOrStoreTelemetrySeenKey(key string) bool {
	if sess.seenKeysRetired.Load() {
		return true
	}
	_, seen := sess.seenKeys.LoadOrStore(key, struct{}{})
	sess.dropRetiredSeenKey(key)
	return seen
}

func (sess *daggerSession) StoreTelemetrySeenKey(key string) {
	if sess.seenKeysRetired.Load() {
		return
	}
	sess.seenKeys.Store(key, struct{}{})
	sess.dropRetiredSeenKey(key)
}

// dropRetiredSeenKey takes back a key stored while retireDeliveryState ran:
// either its Clear or this sees the key.
func (sess *daggerSession) dropRetiredSeenKey(key string) {
	if sess.seenKeysRetired.Load() {
		sess.seenKeys.Delete(key)
	}
}

// retireDeliveryState drops what the session kept to deliver each call payload
// once per client and to show each call once. Both grow with every distinct
// call, and mean nothing once the session's telemetry has shut down. A caller
// that outlives the session finds every key seen and nothing to deliver, and
// cannot start the state over.
func (sess *daggerSession) retireDeliveryState() {
	sess.seenKeysRetired.Store(true)
	sess.seenKeys.Clear()

	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	sess.callPayloadsRetired = true
	sess.callPayloadTargets = nil
	sess.callPayloadCovered = nil
	sess.callPayloadLost = nil
	sess.callPayloadLostTargets = nil
	sess.callPayloadLostCount = 0
	sess.callPayloadRepaired = nil
}

// inflightSessionTelemetryFlushes counts engine-wide concurrent session-level
// telemetry flushes. A flush that includes metrics fans out to every live
// client runtime in its session, so concurrent flushes multiply pressure on
// the same client stores; the gauge makes that amplification visible next to
// each flush's duration.
var inflightSessionTelemetryFlushes atomic.Int64

// FlushTelemetry flushes the session's traces and logs, then the metrics of
// every live client runtime. It is the barrier for callers that read or hand
// out everything the session recorded so far: the CLI's end barrier, archive
// lookups, the telemetry store's readers and client shutdown.
func (sess *daggerSession) FlushTelemetry(ctx context.Context, reason string) error {
	return sess.flushTelemetry(ctx, reason, "session", true)
}

// FlushTracesAndLogs flushes the session's trace and log providers and no
// client's metrics. A caller that only needs the spans and logs it produced
// stored uses it, because the metric flush fans out to every live client
// runtime in the session, which grows with the session's concurrent calls.
func (sess *daggerSession) FlushTracesAndLogs(ctx context.Context, reason string) error {
	return sess.flushTelemetry(ctx, reason, "traces and logs", false)
}

// flushTelemetry flushes the session's trace and log providers, and the
// metrics of every live client runtime when withMetrics is set. scope says
// which kind of flush it is in the logs.
func (sess *daggerSession) flushTelemetry(ctx context.Context, reason, scope string, withMetrics bool) error {
	inflight := inflightSessionTelemetryFlushes.Add(1)
	defer inflightSessionTelemetryFlushes.Add(-1)

	var clients []*clientRuntime
	if withMetrics {
		clients = sess.clientMetricRuntimes()
	}
	sess.clientMu.RLock()
	records := len(sess.clientRecords)
	sess.clientMu.RUnlock()

	lg := slog.With(
		"sessionID", sess.sessionID,
		"scope", scope,
		"reason", reason,
		"clients", records,
		"inflightSessionFlushes", inflight)
	lg.Debug("flushing session telemetry")

	start := time.Now()
	var errs error
	var traceDur, logDur, metricDur time.Duration
	// A call's recipe closure spans both providers: a spanned call's own
	// frame rides its protected call span, the rest of the closure rides
	// payload logs. Flush both, spans first, before reporting.
	if sess.tracerProvider != nil {
		traceDur = timedProviderOp(ctx, &errs, sess.tracerProvider.ForceFlush)
	}
	if sess.loggerProvider != nil {
		logDur = timedProviderOp(ctx, &errs, sess.loggerProvider.ForceFlush)
	}
	if withMetrics {
		metricStart := time.Now()
		errs = errors.Join(errs, runClientMetricOp(ctx, clients, "flush metrics", (*clientRuntime).flushMetrics))
		metricDur = time.Since(metricStart)
	}
	logClientTelemetryOp(lg, "session telemetry flush", start, traceDur, logDur, metricDur, errs)
	return errs
}

const metricReaderInterval = 5 * time.Second

func (srv *Server) initializeClientMetrics(client *clientRuntime) {
	exporter := clientMetricExporter{
		record: client.clientRecord,
		ps:     srv.telemetryPubSub,
	}
	meterOpts := []sdkmetric.Option{
		sdkmetric.WithResource(telemetry.Resource),
		sdkmetric.WithView(engineutil.ResourceMetricsView()),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(
			// Contexts keep the meter provider, and so this exporter, past
			// the session.
			enginetel.ReleaseMetricExporter(exporter),
			sdkmetric.WithInterval(metricReaderInterval),
		)),
	}
	readers, providers := 1, 1
	if cloudMetrics := client.daggerSession.cloudMetrics; cloudMetrics != nil {
		// Each client's reader shuts its exporter down with the client; the
		// session owns the Cloud exporter.
		meterOpts = append(meterOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(
			enginetel.ReleaseMetricExporter(enginetel.SharedMetricExporter{Exporter: cloudMetrics}),
			sdkmetric.WithInterval(metricReaderInterval),
		)))
		readers++
	}
	client.metricMu.Lock()
	if exporter := srv.workloadExport.MetricExporter(); exporter != nil {
		interval := srv.workloadExport.SampleInterval()
		client.workloadReadings = enginetel.NewWorkloadReadings(interval)
		// A separate provider prevents ordinary SDK instruments from being
		// exported a second time, and keeps raw points out of real-time routes.
		client.workloadMeterProvider = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(srv.workloadExport.SessionResource(client.daggerSession.sessionID)),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter,
				sdkmetric.WithProducer(client.workloadReadings),
				sdkmetric.WithInterval(interval),
			)),
		)
		readers++
		providers++
	}
	client.metricExporter = exporter
	client.meterProvider = sdkmetric.NewMeterProvider(meterOpts...)
	client.metricMu.Unlock()
	client.telemetryDebug = LifecycleTelemetryCounts{
		MeterProviders:          providers,
		ConfiguredMetricReaders: readers,
	}
}

func (srv *Server) initializeSessionTelemetry(sess *daggerSession, clientMetadata *engine.ClientMetadata) {
	cloudEngine := clientMetadata != nil && clientMetadata.CloudEngine
	sess.telemetryEnded = make(chan struct{})
	srv.initializeSessionCloudTelemetry(sess, clientMetadata)
	spanExporter := sessionSpanExporter{sess: sess, ps: srv.telemetryPubSub}
	logExporter := sessionLogExporter{sess: sess, ps: srv.telemetryPubSub}
	sess.spanExporter = spanExporter
	sess.logExporter = logExporter

	// Keep the raised link limit used by wcprof wait edges. One bounded trace
	// queue plus a protected queue for call and cache spans, and an ordinary log queue
	// plus payload-only and control-only protected queues, serve the entire
	// session. Metric readers are owned by each client.
	spanLimits := sdktrace.NewSpanLimits()
	spanLimits.LinkCountLimit = 16384
	sess.cacheSpans = &cacheSpanCounter{}
	tracerOpts := []sdktrace.TracerProviderOption{sdktrace.WithRawSpanLimits(spanLimits)}
	spanProcessors := []sdktrace.SpanProcessor{
		dagql.NewWcprofLazyParentProcessor(),
		wcprofSpanMarker{counter: srv.wcprofSpanCount, sess: sess},
		sess.cacheSpans,
		// Stamp origin before the live processors freeze their start snapshots.
		telemetryOriginSpanProcessor{sessionID: sess.sessionID},
	}
	// Every session span and log record names this engine instance, the
	// session, the engine's cache and whether the engine runs with the remote
	// cache, so a span's dagger.io/cache.result.id names one entry of one
	// cache.
	resourceAttrs := srv.sessionResourceAttrs(sess.sessionID)
	tracerResource, err := sessionTracerResource(telemetry.Resource, resourceAttrs, cloudEngine)
	if err != nil {
		slog.Warn("failed to create session telemetry resource", "error", err)
	} else {
		tracerOpts = append(tracerOpts, sdktrace.WithResource(tracerResource))
	}
	// A call span is the only carrier of its call's frame (see
	// core/telemetry.go), a cache span is how the remote cache learns the
	// cache and is counted for the session's end, and a check is only reported
	// with its own span and the request span above it, so they take a
	// lossless, retrying lane of their own, like call payload logs; the
	// bounded live processor carries every other span and may drop them on
	// overflow.
	protectedSpans := enginetel.NewProtectedSpanProcessor(spanExporter)
	sess.protectedSpans = protectedSpans
	spanProcessors = append(spanProcessors,
		protectedSpans,
		enginetel.WithoutProtectedSpans(enginetel.NewCountedLargeQueueLiveSpanProcessor(spanExporter, &sess.spanQueue)),
	)
	loggerResource, err := withSessionResource(telemetry.Resource, resourceAttrs)
	if err != nil {
		slog.Warn("failed to create session log resource", "error", err)
		loggerResource = telemetry.Resource
	}
	callPayloads := enginetel.NewCallPayloadBatchProcessor(logExporter)
	// Stamp origin before either batch processor copies the record. Call
	// payloads take their own lossless, retrying, on-demand batch path so
	// sparse closures reach clients before fast calls finish and recipe
	// bursts never evict ordinary logs (exec output) from the bounded queue;
	// the ordinary 250ms batch processor carries everything else. Agent
	// control records follow the call frames queued before them.
	logProcessors := []sdklog.Processor{
		telemetryOriginLogProcessor{sessionID: sess.sessionID},
		callPayloads,
		enginetel.NewControlBatchProcessor(controlAfterCallsExporter{
			next:  logExporter,
			calls: []func(context.Context) error{protectedSpans.ForceFlush, callPayloads.ForceFlush},
		}),
		enginetel.WithoutCallPayloads(enginetel.NewLogBatchProcessor(logExporter)),
	}
	loggerOpts := []sdklog.LoggerProviderOption{sdklog.WithResource(loggerResource)}
	// The exporters below the providers hold the session, and contexts and
	// spans hold the providers past its end. Each processor is let go of once
	// it has shut down, so they don't keep the session.
	sess.logProcessors = make([]sdklog.Processor, 0, len(logProcessors))
	for _, processor := range logProcessors {
		processor = enginetel.ReleaseLogProcessor(processor)
		sess.logProcessors = append(sess.logProcessors, processor)
		loggerOpts = append(loggerOpts, sdklog.WithProcessor(processor))
	}
	// Span: wcprof lazy parent, wcprof count, cache spans, origin, call
	// spans, live, and workload export when enabled.
	// Log: origin, call payloads, controls, ordinary.
	// A session that publishes to Cloud does so from the main client's
	// store (see cloudForwarder), so Cloud adds no processor here.
	if processor := srv.workloadExport.SpanProcessor(sess.sessionID); processor != nil {
		spanProcessors = append(spanProcessors, processor)
	}
	sess.spanProcessors = make([]sdktrace.SpanProcessor, 0, len(spanProcessors))
	for _, processor := range spanProcessors {
		processor = enginetel.ReleaseSpanProcessor(processor)
		sess.spanProcessors = append(sess.spanProcessors, processor)
		tracerOpts = append(tracerOpts, sdktrace.WithSpanProcessor(processor))
	}
	sess.tracerProvider = sdktrace.NewTracerProvider(tracerOpts...)
	sess.workloadTracerProvider = srv.workloadExport.WorkloadTracerProvider(sess.sessionID, dagql.NewWcprofLazyParentProcessor())
	tracerProviders, configuredSpanProcessors := 1, len(sess.spanProcessors)
	if sess.workloadTracerProvider != nil {
		tracerProviders++
		configuredSpanProcessors++
		sess.workloadUses = enginetel.NewWorkloadUses()
	}
	sess.loggerProvider = sdklog.NewLoggerProvider(loggerOpts...)
	sess.telemetryDebug = LifecycleTelemetryCounts{
		TracerProviders:          tracerProviders,
		LoggerProviders:          1,
		ConfiguredSpanProcessors: configuredSpanProcessors,
		ConfiguredLogProcessors:  len(sess.logProcessors),
		ConfiguredSpanQueueSlots: enginetel.LargeSpanQueueSize,
		ConfiguredLogQueueSlots:  enginetel.LogQueueSize,
	}
}

// requires that sess.lifecycleMu is held
func (srv *Server) initializeDaggerSession(
	clientMetadata *engine.ClientMetadata,
	sess *daggerSession,
	failureCleanups *cleanups.Cleanups,
) error {
	slog.Info("initializing new session", "session", clientMetadata.SessionID)
	defer slog.Debug("initialized new session", "session", clientMetadata.SessionID)

	// NOTE: sessionID, mainClientCallerID and the clients map are set at
	// construction (before the session is published) and are immutable /
	// clientMu-protected thereafter; they are deliberately not assigned here.
	sess.wcprofEnabled = clientMetadata.Profile
	if sess.wcprofEnabled && len(clientMetadata.ProfileEBPF) > 0 {
		release, err := wcbpf.Acquire(clientMetadata.ProfileEBPF)
		if err != nil {
			return err
		}
		sess.releaseEBPF = release
		failureCleanups.Add("release eBPF programs", cleanups.Infallible(release))
	}
	sess.startedAt = time.Now()
	sess.attachables = newSessionAttachableManager()
	sess.endpoints = map[string]http.Handler{}
	sess.closingCtx, sess.cancelClosing = context.WithCancelCause(context.Background())
	sess.mainAttachablesCtx, sess.endMainAttachables = context.WithCancelCause(context.Background())
	sess.shutdownCh = make(chan struct{})
	sess.services = core.NewServices()
	sess.agents = core.NewAgentRuntimesWithIndex(srv.agentIndex)
	sess.mcpSessions = core.NewMCPSessions()
	sess.authProvider = auth.NewRegistryAuthProvider()
	sess.resolver = serverresolver.New(serverresolver.Opts{
		Hosts: srv.registryHosts,
		Auth: serverresolver.NewSessionAuthSource(
			sess.authProvider,
			func(ctx context.Context) (*grpc.ClientConn, error) {
				return srv.sessionMainClientConn(ctx, sess)
			},
		),
		ContentStore: srv.contentStore,
		LeaseManager: srv.leaseManager,
	})
	failureCleanups.Add("close session resolver", sess.resolver.Close)
	sess.dagqlCond = sync.NewCond(&sess.dagqlMu)
	sess.telemetryPubSub = srv.telemetryPubSub
	srv.initializeSessionTelemetry(sess, clientMetadata)
	failureCleanups.Add("shutdown session telemetry", func() error {
		return sess.shutdownTelemetry(context.Background(), context.Background())
	})
	sess.interactive = clientMetadata.Interactive
	sess.interactiveCommand = clientMetadata.InteractiveCommand
	sess.allowedLLMModules = clientMetadata.AllowedLLMModules

	sess.analytics = analytics.New(analytics.Config{
		DoNotTrack: clientMetadata.DoNotTrack || analytics.DoNotTrack(),
		Labels:     sessionAnalyticsLabels(clientMetadata, srv.engineName),
	})
	failureCleanups.Add("close session analytics", sess.analytics.Close)

	// NOTE: state is NOT set to sessionStateInitialized here. getOrInitClient
	// performs that atomic transition as its last step, after the main client
	// record is published, so observers never see initialized session resources
	// without their root identity record.
	return nil
}

func sessionAnalyticsLabels(clientMetadata *engine.ClientMetadata, engineName string) enginetel.Labels {
	return enginetel.NewLabels(maps.Clone(clientMetadata.Labels), nil, nil).
		WithEngineLabel(engineName).
		WithServerLabels(
			engine.Version,
			runtime.GOOS,
			runtime.GOARCH,
			false,
		)
}

var errSessionClosing = engine.ErrSessionClosing

// beginClosing starts the session's closing: what runs for the session through
// its closing context stops, and so does work that detached from the session
// but depends on its client, through the scope authority.
func (sess *daggerSession) beginClosing() {
	sess.closeClosingOnce.Do(func() {
		if sess.cancelClosing != nil {
			sess.cancelClosing(errSessionClosing)
		}
		sess.scopeAuthority.BeginClosing()
	})
}

func (sess *daggerSession) withClosingCancel(ctx context.Context) context.Context {
	return withCancelFrom(ctx, sess.closingCtx)
}

// endMainClientAttachables ends the main client's attachables. The main
// client's shutdown calls it once no refresh may reach through them any more,
// and session removal calls it in case that shutdown never came.
func (sess *daggerSession) endMainClientAttachables() {
	if sess.endMainAttachables != nil {
		sess.endMainAttachables(errSessionClosing)
	}
}

// withAttachablesCancel returns the context that a client's attachables live
// on. The main client's outlive the session's closing; see mainAttachablesCtx.
func (sess *daggerSession) withAttachablesCancel(ctx context.Context, clientID string) context.Context {
	if clientID == sess.mainClientCallerID && sess.mainAttachablesCtx != nil {
		return withCancelFrom(ctx, sess.mainAttachablesCtx)
	}
	return sess.withClosingCancel(ctx)
}

// withCancelFrom returns ctx, also canceled when src is done.
func withCancelFrom(ctx, src context.Context) context.Context {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-src.Done():
			cancel(context.Cause(src))
		case <-ctx.Done():
		}
	}()
	return ctx
}

// requires that sess.lifecycleMu is held.
//
// removeDaggerSession does NOT remove the session from srv.daggerSessions; it
// leaves it in place as a "removed" tombstone so observers see the removed state
// and a concurrent same-ID getOrInitClient fails instead of using the session
// while its cache is being released. The caller must call retireSession after
// releasing lifecycleMu.
func (srv *Server) removeDaggerSession(ctx context.Context, sess *daggerSession) error {
	slog := slog.With("session", sess.sessionID)

	slog.Info("removing session; stopping client services and flushing")
	defer slog.Debug("session removed")

	// Publish the removed state first (atomic) so observers holding a stale
	// snapshot pointer, and any concurrent same-id getOrInitClient, observe it
	// immediately and skip/bail instead of using a tearing-down session. The
	// session is intentionally left in srv.daggerSessions as a tombstone until
	// the caller retires it after lifecycleMu is released.
	sess.markSessionRemoved()
	srv.sessionLedger.sessionTearingDown(sess.sessionID)
	sess.beginClientScopeTeardown()
	sess.beginClosing()
	sess.endMainClientAttachables()
	// The session counts as live until its teardown ends, and then says
	// whether it sent its completion marker.
	var marker bool
	defer func() {
		srv.sessionLedger.sessionEnded(sess.sessionID, sess.mainClientCallerID, sess.cloudClaimID, marker)
	}()

	// check if the local cache needs pruning after session is removed, prune if so
	defer func() {
		if srv.isShuttingDown() {
			return
		}
		time.AfterFunc(time.Second, srv.throttledSessionGC)
	}()

	var errs error

	// Teardown must not be cancelled by the request that triggered it, but it
	// honors a deadline when the caller has one. Engine graceful stop bounds
	// its whole shutdown with one, and a session whose producer ignores
	// cancellation must not hold the engine up forever. Reaps pass no deadline
	// and wait as long as the session's producers need.
	teardownCtx := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		var cancelDeadline context.CancelFunc
		teardownCtx, cancelDeadline = context.WithDeadline(teardownCtx, deadline)
		defer cancelDeadline()
	}
	// in theory none of this should block very long, but add a safeguard just in case
	ctx, cancel := context.WithTimeout(teardownCtx, 60*time.Second)
	defer cancel()

	// A profiled session records its removal and the removal's main steps as
	// ops under the session's own op. They are native only, like that op: the
	// session's telemetry is itself shut down here.
	teardown := sess.phase.beginTeardown()

	// Whatever is still stopping gracefully is killed: the client is gone.
	sess.interrupt.forceStop()
	step := teardown.beginStep("session.stopServices")
	if err := sess.services.StopSessionServices(ctx, sess.sessionID); err != nil {
		slog.Warn("error stopping services", "error", err)
		errs = errors.Join(errs, fmt.Errorf("stop client services: %w", err))
	}
	step.end()

	slog.Debug("stopped services")

	// Errors that make the archive's final cut untrustworthy; see
	// finalizeSessionArchive. Other teardown errors do not affect sealing.
	var archiveErrs error

	if sess.agents != nil {
		closeErr := sess.closeArchiveControl(ctx)
		errs = errors.Join(errs, closeErr)
		archiveErrs = errors.Join(archiveErrs, closeErr)
		if err := sess.agents.KillAll(ctx, errors.New("session closed")); err != nil {
			slog.Warn("error stopping agents", "error", err)
			killErr := fmt.Errorf("stop session agents: %w", err)
			errs = errors.Join(errs, killErr)
			archiveErrs = errors.Join(archiveErrs, killErr)
		}
	}

	if sess.resolver != nil {
		errs = errors.Join(errs, sess.resolver.Close())
		sess.resolver = nil
	}

	// Drain in-flight queries before declaring the wcprof completeness count and
	// before shutting telemetry down below: it makes the per-trace span count EXACT
	// (no query is still creating spans) and means a late query's telemetry is
	// recorded before its provider closes rather than lost.
	step = teardown.beginStep("session.drainQueries")
	sess.dagqlMu.Lock()
	sess.dagqlClosing = true
	for sess.dagqlInFlight > 0 {
		sess.dagqlCond.Wait()
	}
	sess.dagqlMu.Unlock()
	step.end()

	// cleanup analytics and telemetry
	errs = errors.Join(errs, sess.analytics.Close())

	// Handler-origin queries were drained above for telemetry completeness. A
	// canceled handler's detached cache executor may still be unwinding, so the
	// cache provides its own operation accounting and deferred cleanup safety.

	// ReleaseSession may assign cleanup to an active detached cache operation.
	// WaitSessionRelease turns that handoff into the completion barrier required
	// before the final telemetry flush: cleanup hooks may themselves emit spans,
	// logs, or metrics.
	step = teardown.beginStep("session.releaseCache")
	beforeDagqlEntries := srv.engineCache.Size()
	beforeDagqlStats := srv.engineCache.EntryStats()
	cacheReleaseErr := srv.engineCache.ReleaseSession(ctx, sess.sessionID)
	if cacheReleaseErr != nil {
		slog.Error("error releasing dagql cache", "error", cacheReleaseErr)
		errs = errors.Join(errs, fmt.Errorf("release dagql cache: %w", cacheReleaseErr))
	} else if waitErr := srv.engineCache.WaitSessionRelease(teardownCtx, sess.sessionID); waitErr != nil {
		slog.Error("error waiting for dagql cache release", "error", waitErr)
		errs = errors.Join(errs, fmt.Errorf("wait for dagql cache release: %w", waitErr))
	}
	// ReleaseSession tombstones the cache before this wait, and session removal
	// prevents new client-scope acquisition. Waiting without the best-effort
	// cleanup deadline is deliberate: shutting telemetry down while an accepted
	// producer is still running violates the session's final-delivery contract.
	if err := sess.waitForClientScopeDrain(teardownCtx); err != nil {
		slog.Error("error waiting for client scopes to drain", "error", err)
		errs = errors.Join(errs, fmt.Errorf("wait for client scopes: %w", err))
	}
	step.end()
	// Nothing of the session runs any more, not even a detached executor that
	// was still unwinding after its queries, so the volumes it mounted are done
	// with. Their saves are counted before the session ends below.
	srv.saveSessionVolumes(sess.sessionID, sess.cloudClaimID)
	sess.schemaBuilderMemo.Store(nil)
	afterDagqlEntries := srv.engineCache.Size()
	afterDagqlStats := srv.engineCache.EntryStats()
	if afterDagqlEntries != beforeDagqlEntries {
		slog.Debug(
			"released dagql cache refs for session",
			"beforeEntries", beforeDagqlEntries,
			"afterEntries", afterDagqlEntries,
			"beforeRetainedCalls", beforeDagqlStats.RetainedCalls,
			"afterRetainedCalls", afterDagqlStats.RetainedCalls,
		)
	} else {
		slog.Debug(
			"session dagql cache release did not change base cache size",
			"entries", afterDagqlEntries,
			"retainedCalls", afterDagqlStats.RetainedCalls,
		)
	}

	// Every telemetry-producing request, background runtime, container,
	// analytics hook, and cache cleanup is now stopped. Stamp the exact final
	// wcprof count, then make metric/trace/log ForceFlush+Shutdown the final
	// delivery barrier for the session-owned providers.
	telemetryCtx, cancelTelemetry := context.WithTimeout(teardownCtx, 60*time.Second)
	defer cancelTelemetry()
	step = teardown.beginStep("session.shutdownTelemetry")
	marker = srv.stampSessionComplete(telemetryCtx, sess)
	srv.wcprofSpanCount.Reap(sess.wcprofTraceID)
	telemetryErr := sess.shutdownTelemetry(telemetryCtx, teardownCtx)
	errs = errors.Join(errs, telemetryErr)
	archiveErrs = errors.Join(archiveErrs, telemetryErr)
	errs = errors.Join(errs, srv.finalizeSessionArchive(telemetryCtx, sess, archiveErrs))
	srv.retireSessionTelemetryStores(sess)
	sess.retireDeliveryState()
	step.end()

	// ensure this chan is closed even if the client never explicitly called the /shutdown endpoint
	sess.closeShutdownOnce.Do(func() {
		close(sess.shutdownCh)
	})

	teardown.end()
	sess.phase.end(srv)
	if sess.releaseEBPF != nil {
		sess.releaseEBPF()
	}
	return errs
}

// retireSessionTelemetryStores deletes the session's telemetry stores once its
// final telemetry is written: nothing can read them after the session ends but
// an archive, which keeps its store, and a Cloud forwarder or a draining
// subscription, which the store waits for (see clientdb.DBs.Retire).
func (srv *Server) retireSessionTelemetryStores(sess *daggerSession) {
	if srv.clientDBs == nil {
		return
	}
	var keep map[string]bool
	if srv.archives != nil {
		keep = srv.archives.KeepSet()
	}
	sess.clientMu.RLock()
	clientIDs := make([]string, 0, len(sess.clientRecords))
	for clientID, record := range sess.clientRecords {
		if !record.telemetryUnread && !keep[clientID] {
			clientIDs = append(clientIDs, clientID)
		}
	}
	sess.clientMu.RUnlock()
	for _, clientID := range clientIDs {
		if err := srv.clientDBs.Retire(clientID); err != nil {
			slog.Warn("retire client telemetry store", "session", sess.sessionID, "client", clientID, "err", err)
		}
	}
}

// deleteSession drops a session from the registry only when the map entry is
// still this exact session pointer. It is used for failed initialization, which
// does not make the session ID single-use.
func (srv *Server) deleteSession(sess *daggerSession) {
	srv.daggerSessionsMu.Lock()
	if srv.daggerSessions[sess.sessionID] == sess {
		delete(srv.daggerSessions, sess.sessionID)
	}
	srv.daggerSessionsMu.Unlock()
}

// retireSession records a successfully initialized session ID as released and
// atomically removes that session's registry tombstone. Call only after teardown
// is complete and lifecycleMu has been released.
func (srv *Server) retireSession(sess *daggerSession) {
	srv.daggerSessionsMu.Lock()
	if srv.daggerSessions[sess.sessionID] == sess {
		if srv.releasedSessionIDs == nil {
			srv.releasedSessionIDs = make(map[string]struct{})
		}
		srv.releasedSessionIDs[sess.sessionID] = struct{}{}
		delete(srv.daggerSessions, sess.sessionID)
	}
	srv.daggerSessionsMu.Unlock()
}

// getOrCreateSessionLocked returns the registry session for sessionID. A newly
// created session is published with lifecycleMu held so its caller is the sole
// initializer. The caller must hold daggerSessionsMu.
func (srv *Server) getOrCreateSessionLocked(sessionID, clientID string) (*daggerSession, bool, error) {
	if sess := srv.daggerSessions[sessionID]; sess != nil {
		return sess, false, nil
	}
	if _, released := srv.releasedSessionIDs[sessionID]; released {
		return nil, false, fmt.Errorf("session %q was already used and released; session IDs cannot be reused within one engine lifetime", sessionID)
	}
	sess := &daggerSession{
		sessionID:          sessionID,
		mainClientCallerID: clientID,
		clientRecords:      map[string]*clientRecord{},
		clientRuntimes:     map[string]*clientRuntime{},
		interrupt:          newSessionInterrupt(),
		// The authority exists from the start, so that beginClosing reaches it
		// without a lock, whatever lease was issued before.
		scopeAuthority: engine.NewClientScopeAuthority(),
		checkoutRepos:  &core.CheckoutRegistry{},
	}
	sess.schemaBuilderMemo.Store(core.NewSchemaBuilderMemo())
	sess.lifecycleMu.Lock()
	srv.daggerSessions[sessionID] = sess
	return sess, true, nil
}

// stampSessionComplete declares the EXACT engine span total for the session's trace
// (the wcprof completeness checksum). It is called from teardown once
// the session's queries are drained and its services stopped, so the counter is at
// its final value. It writes that total on a dedicated carrier span — parented at
// the session-root span recorded in serveQuery so it lands in this trace, named
// wcprofSessionCompleteSpanName so the counter excludes it from the total and the
// loader drops it from the compiled ops. The session's final trace/log barrier
// flushes the carrier after all cleanup producers have stopped. A recorded trace
// that never ran a traced main query gets no carrier and so fails the loader's
// completeness check by default (unverifiable → refused). Nothing is counted while
// wcprof isn't recording, so such a session declares no count.
//
// The carrier also marks the session's end for its cache spans: it declares
// how many spans of this session named a cache entry
// (dagger.io/cache.session.spans). The wcprof count is per trace, and the
// first session to end in a shared trace reaps it, so a later session can
// have cache spans and a zero wcprof count. The carrier is sent when either
// count is above zero, and carries the wcprof count only when it is; the
// loader ignores a carrier with no count. It reports whether it sent the
// carrier: the remote cache service reads it as the session's end.
func (srv *Server) stampSessionComplete(ctx context.Context, sess *daggerSession) bool {
	if !sess.wcprofTraceID.IsValid() || !sess.wcprofRootSpanID.IsValid() {
		return false
	}
	n := srv.wcprofSpanCount.Final(sess.wcprofTraceID)
	cacheSpans := sess.cacheSpans.Count()
	if n == 0 && cacheSpans == 0 {
		return false
	}
	sess.clientMu.RLock()
	mainRecord := sess.clientRecords[sess.mainClientCallerID]
	sess.clientMu.RUnlock()
	if mainRecord == nil || sess.tracerProvider == nil {
		return false
	}
	// Parent the carrier at the recorded session-root span so it inherits this
	// trace (a teardown ctx carries no span); the loader excludes it from ops, but a
	// real parent also keeps it from ever reading as an orphaned-parent false root.
	parentCtx := trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    sess.wcprofTraceID,
		SpanID:     sess.wcprofRootSpanID,
		TraceFlags: trace.FlagsSampled,
	}))
	parentCtx = engine.ContextWithClientMetadata(parentCtx, mainRecord.clientMetadata)
	attrs := []attribute.KeyValue{
		attribute.Bool(telemetryattrs.WcprofSessionCompleteAttr, true),
		attribute.String(telemetryattrs.CacheSessionSpansAttr, strconv.FormatInt(cacheSpans, 10)),
		// The carrier is protocol bookkeeping, not a unit of work: keep it
		// out of rendered trees (TUI and Cloud); the loader reads its
		// attributes regardless.
		attribute.Bool(telemetry.UIInternalAttr, true),
	}
	if n > 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.WcprofSessionSpanCountAttr, strconv.Itoa(n)))
	}
	_, span := sess.tracerProvider.Tracer(InstrumentationLibrary).Start(
		parentCtx, wcprofSessionCompleteSpanName,
		trace.WithAttributes(attrs...),
	)
	span.End()
	return true
}

type ClientInitOpts struct {
	*engine.ClientMetadata

	// NestedTransport proves that a nested proxy was explicitly registered
	// before serving. It is nil only for intentional root transports.
	NestedTransport *engine.NestedClientTransport

	// ParentClientID names the client that delegated reachability to this nested
	// client. It is required for nested clients and forbidden for explicit roots.
	ParentClientID string

	// RootClient explicitly marks a session/root transport. Empty parent IDs do
	// not implicitly create roots.
	RootClient bool

	// BootstrapOnly allows registration-adjacent attachable, /init, and shutdown
	// requests to reconcile metadata without constructing the executable runtime.
	// The first non-bootstrap request seals metadata before initialization.
	BootstrapOnly bool

	// requestOwner and requestLeaseOut connect HTTP admission to the request
	// scope without opening a second lease after the serialization point.
	requestOwner    string
	requestLeaseOut **engine.ClientLifecycleLease

	// InertAttachables marks an in-engine SDK client that must not access any
	// caller-host session attachables.
	InertAttachables bool

	// If set, host-backed services for this client may proxy through this
	// ancestor when this client has no session attachables of its own.
	HostServiceProxyClientID string

	// If the client is running from a function in a module, this is that module.
	ModuleContext dagql.ObjectResult[*core.Module]

	// If the client is running from a function in a module, this is that function call.
	FunctionCall *core.FunctionCall
}

// initializeSessionEngineClient publishes the one engine gateway shared by all
// client runtimes in a session. Caller selection comes from ClientMetadata in
// context and resolves only through session records and attachables; the gateway
// never closes over a client runtime.
//
// requires that sess.lifecycleMu is held
func (srv *Server) initializeSessionEngineClient(ctx context.Context, sess *daggerSession) error {
	if sess.engineUtilClient != nil {
		return nil
	}

	var callerG singleflight.Group[string, engineutil.SessionCaller]
	sess.getClientCaller = func(ctx context.Context, id string) (engineutil.SessionCaller, error) {
		// The flight's ctx ends when every caller's has: waits for a nested
		// exec's attachables have no fixed bound, so a canceled query must not
		// hold on to one.
		caller, _, err := callerG.Do(ctx, id, func(ctx context.Context) (engineutil.SessionCaller, error) {
			caller, err := srv.clientAttachableCallerWithin(ctx, sess.sessionID, id, false, defaultAttachablesWait)
			return caller, err
		})
		return caller, err
	}

	dialer := &net.Dialer{}
	dialer.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if len(srv.dns.Nameservers) == 0 {
				return nil, errors.New("no nameservers configured")
			}

			var errs []error
			for _, ns := range srv.dns.Nameservers {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ns, "53"))
				if err != nil {
					errs = append(errs, err)
					continue
				}

				return conn, nil
			}

			return nil, errors.Join(errs...)
		},
	}

	engineUtilOpts := *srv.engineUtilOpts
	engineUtilOpts.Dialer = dialer
	engineUtilOpts.GetClientCaller = sess.getClientCaller
	engineUtilOpts.GetHostServiceCaller = sess.resolveHostServiceCaller
	engineUtilOpts.GetMainClientCaller = sess.getMainClientCaller
	engineUtilOpts.GetRegistryResolver = srv.RegistryResolver
	engineUtilOpts.Interactive = sess.interactive
	engineUtilOpts.InteractiveCommand = sess.interactiveCommand
	engineUtilOpts.GracefulStop = sess.interrupt.gracefulStop
	engineUtilClient, err := engineutil.NewClient(ctx, &engineUtilOpts)
	if err != nil {
		return fmt.Errorf("failed to create session engine client: %w", err)
	}
	sess.engineUtilClient = engineUtilClient
	return nil
}

// requires that client.stateMu is held
func (srv *Server) initializeClientRuntime(
	ctx context.Context,
	client *clientRuntime,
	opts *ClientInitOpts,
) (rerr error) {
	if err := client.retainTelemetryDB(ctx); err != nil {
		return fmt.Errorf("retain client telemetry store: %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, client.closeTelemetryDB())
		}
	}()

	slog := slog.With(
		"isMainClient", client.clientID == client.daggerSession.mainClientCallerID,
		"sessionID", client.daggerSession.sessionID,
		"clientID", client.clientID,
		"mainClientID", client.daggerSession.mainClientCallerID,
	)
	slog.Info("initializing new client")
	if err := srv.initializeSessionEngineClient(ctx, client.daggerSession); err != nil {
		return err
	}

	client.fnCall = opts.FunctionCall

	// setup the graphql server + module/function state for the client
	client.dagqlRoot = core.NewRoot(srv)
	client.dagqlRoot.UseCheckoutRegistry(client.daggerSession.checkoutRepos)
	ctx = dagql.ContextWithOperationLeaseProvider(ctx, dagql.OperationLeaseProviderFunc(func(ctx context.Context) (context.Context, func(context.Context) error, error) {
		if leaseID, ok := leases.FromContext(ctx); ok && leaseID != "" {
			return ctx, func(context.Context) error { return nil }, nil
		}
		return bkcache.WithLazyLease(ctx, srv.leaseManager, bkcache.MakeTemporary)
	}))
	// make query available via context to all APIs
	ctx = core.ContextWithQuery(ctx, client.dagqlRoot)

	coreSchemaBase, err := srv.getCoreSchemaBase(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize core schema base: %w", err)
	}
	// A client's core view is that of the version it runs. A module client
	// that declared its version (e.g. an SDK library announcing itself) is
	// capped at the engine's view, like a module's engineVersion
	// (ModuleAPIViewVersion): it runs inside a module this engine loaded.
	coreView := call.View(engine.APIViewVersion(client.clientVersion))
	if opts.ModuleContext.Self() != nil && client.clientMetadata.ClientVersionDeclared {
		coreView = call.View(engine.ModuleAPIViewVersion(client.clientVersion))
	}
	client.dag, err = coreSchemaBase.Fork(ctx, client.dagqlRoot, coreView)
	if err != nil {
		return fmt.Errorf("failed to fork core schema base: %w", err)
	}
	coreMod := coreSchemaBase.CoreMod(coreView)
	client.defaultDeps = core.NewSchemaBuilder(client.dagqlRoot, []core.Mod{coreMod})
	client.servedMods = core.NewSchemaBuilder(client.dagqlRoot, []core.Mod{coreMod}).ClientOwned()
	client.schemaBuilderMemo = core.NewSchemaBuilderMemo()

	if opts.ModuleContext.Self() != nil {
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return fmt.Errorf("failed to get engine cache for module context: %w", err)
		}

		attached, err := cache.AttachResult(ctx, opts.SessionID, client.dag, opts.ModuleContext)
		if err != nil {
			return fmt.Errorf("attach module context during client init: %w", err)
		}
		modInst, ok := attached.(dagql.ObjectResult[*core.Module])
		if !ok {
			return fmt.Errorf("attach module context during client init: expected %T, got %T", opts.ModuleContext, attached)
		}
		client.mod = modInst

		// A module client that didn't declare its version gets the core view
		// of the module it calls from: the view of the engine version it
		// declares, capped at the engine's own
		// (engine.ModuleAPIViewVersion), whose naming rules the typedefs
		// its runtime declares are named by (see
		// core.ModuleSource.NamingView). A declared client keeps its own
		// core view; serveQuery still names its typedefs by the module's
		// (core.ContextWithNamingView).
		if !client.clientMetadata.ClientVersionDeclared {
			coreView = client.mod.Self().Source.Value.Self().NamingView()
			client.dag.View = coreView
			coreMod = coreSchemaBase.CoreMod(coreView)
		}

		client.defaultDeps = core.NewSchemaBuilder(client.dagqlRoot, []core.Mod{coreMod})
		servedDeps := client.mod.Self().Deps
		if client.clientMetadata.SDKEntrypoint {
			// The module's entrypoint is the one client its own dependencies
			// feed (core.Module.EntrypointDeps).
			servedDeps = client.mod.Self().SDKDeps()
		}
		servedMods := servedDeps.WithRoot(client.dagqlRoot)
		if client.clientMetadata.ClientVersionDeclared {
			servedMods = servedMods.WithCoreMod(coreMod)
		}
		if len(client.mod.Self().ObjectDefs) > 0 {
			servedMods = servedMods.Append(core.NewUserMod(client.mod))
		}
		if deps := nestedServedDeps(client.clientMetadata); deps != nil && opts.InertAttachables {
			// A DangEval snippet in a module's scope also reaches the
			// conversation's bound tool objects: their modules' types,
			// beside the module's own API.
			for _, mod := range deps.Mods() {
				if mod.Name() != core.ModuleName {
					servedMods = servedMods.With(mod, core.InstallOpts{SkipConstructor: true})
				}
			}
		}
		client.servedMods = servedMods.ClientOwned()
	} else if deps := nestedServedDeps(client.clientMetadata); deps != nil && opts.InertAttachables {
		// An in-engine client running for a conversation (DangEval) serves
		// the conversation's API, as a module client serves its module's
		// dependencies, without the conversation's host access.
		client.servedMods = deps.WithRoot(client.dagqlRoot).ClientOwned()
	} else if !opts.InertAttachables {
		// Only a client that can read its host detects its own workspace. An
		// in-engine SDK client without a module, such as one that evaluates an
		// entrypoint's sources, inherits its parent's like a module client.
		client.pendingWorkspaceLoad = true
		if clientMD := client.clientMetadata; clientMD != nil && len(clientMD.ExtraModules) > 0 {
			client.pendingExtraModules = clientMD.ExtraModules
		}
	}

	// Trace and log providers are session-owned. These bound exporters stamp
	// telemetry delivered without an emission context (cloud scale-out) with
	// this client's immutable origin before using the same session router.
	client.spanExporter = originSpanExporter{
		origin: client.clientID,
		next:   client.daggerSession.spanExporter,
	}
	client.logExporter = originLogExporter{
		origin: client.clientID,
		next:   client.daggerSession.logExporter,
	}
	// Metric aggregation is client-bound so its exporter already knows the
	// immutable origin. The lifecycle lease transition flushes and shuts down
	// this provider before discarding the quiescent runtime.
	srv.initializeClientMetrics(client)

	client.state = clientStateInitialized
	return nil
}

// nestedServedDeps is the schema an in-engine nested client was given to
// serve (engine.ClientMetadata.ServedDeps), or nil.
func nestedServedDeps(md *engine.ClientMetadata) *core.SchemaBuilder {
	if md == nil {
		return nil
	}
	deps, _ := md.ServedDeps.(*core.SchemaBuilder)
	return deps
}

func (sess *daggerSession) resolveClientAttachableCaller(
	ctx context.Context,
	record *clientRecord,
	ifAvailable bool,
	wait func(context.Context, string) (engineutil.SessionCaller, error),
) (engineutil.SessionCaller, bool, error) {
	sess.scopeMu.Lock()
	inertAttachables := record.inertAttachables
	attachablesClientID := record.attachablesClientID
	hostServiceProxyClientID := record.hostServiceProxyClientID
	parentClientIDs := slices.Clone(record.parentClientIDs)
	sess.scopeMu.Unlock()
	if inertAttachables {
		return nil, false, status.Error(codes.PermissionDenied, "SDK client access to host session attachables is denied")
	}
	if attachablesClientID == "" {
		attachablesClientID = record.clientID
	}
	if sess.attachables != nil {
		if caller, ok := sess.attachables.Lookup(attachablesClientID); ok {
			return caller, true, nil
		}
	}

	// Synthetic nested clients with an explicit host-service proxy may follow
	// that route; normal nested clients must keep waiting for their own exact
	// attachable so an initialization race cannot accidentally use a parent.
	if hostServiceProxyClientID != "" {
		if !slices.Contains(parentClientIDs, hostServiceProxyClientID) {
			return nil, false, fmt.Errorf("host service proxy client %q not found for client %q", hostServiceProxyClientID, record.clientID)
		}
		sess.clientMu.RLock()
		proxyRecord := sess.clientRecords[hostServiceProxyClientID]
		sess.clientMu.RUnlock()
		if proxyRecord == nil {
			return nil, false, fmt.Errorf("host service proxy client %q not found for client %q", hostServiceProxyClientID, record.clientID)
		}
		return sess.resolveClientAttachableCaller(ctx, proxyRecord, ifAvailable, wait)
	}

	if ifAvailable {
		return nil, false, nil
	}
	if wait == nil {
		return nil, false, fmt.Errorf("session client caller gateway is not initialized")
	}
	caller, err := wait(ctx, attachablesClientID)
	if err != nil {
		return nil, false, err
	}
	if caller == nil {
		return nil, false, fmt.Errorf("session attachable caller for client %q was nil", record.clientID)
	}
	return caller, true, nil
}

func (sess *daggerSession) resolveHostServiceCaller(
	ctx context.Context,
	id string,
) (engineutil.SessionCaller, error) {
	sess.clientMu.RLock()
	record := sess.clientRecords[id]
	sess.clientMu.RUnlock()
	if record == nil {
		if sess.getClientCaller == nil {
			return nil, fmt.Errorf("session client caller gateway is not initialized")
		}
		return sess.getClientCaller(ctx, id)
	}

	caller, _, err := sess.resolveClientAttachableCaller(ctx, record, false, sess.getClientCaller)
	return caller, err
}

func (srv *Server) sessionFromID(sessID string) (*daggerSession, error) {
	if sessID == "" {
		return nil, fmt.Errorf("missing session ID")
	}
	srv.daggerSessionsMu.RLock()
	sess, ok := srv.daggerSessions[sessID]
	srv.daggerSessionsMu.RUnlock()
	if !ok {
		return nil, flightcontrol.RetryableError{Err: fmt.Errorf("session %q %w", sessID, errSessionNotFound)}
	}

	// Purpose-specific lookups remain lock-free with respect to lifecycleMu so
	// observers cannot block behind initialization or teardown.
	switch st := sess.state.Load(); st {
	case sessionStateInitialized:
		// continue
	case sessionStateRemoved:
		return nil, flightcontrol.RetryableError{Err: fmt.Errorf("session %q %w", sessID, errSessionNotFound)}
	case sessionStateUninitialized:
		return nil, fmt.Errorf("session %q not initialized", sessID)
	default:
		return nil, fmt.Errorf("session %q has unknown state %s", sessID, st)
	}
	return sess, nil
}

// clientRecordFromIDs resolves stable client identity without consulting or
// retaining executable runtime state.
func (srv *Server) clientRecordFromIDs(sessID, clientID string) (*clientRecord, error) {
	if clientID == "" {
		return nil, fmt.Errorf("missing client ID")
	}
	sess, err := srv.sessionFromID(sessID)
	if err != nil {
		return nil, err
	}
	sess.clientMu.RLock()
	record, ok := sess.clientRecords[clientID]
	sess.clientMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("client record %q %w", clientID, core.ErrClientRecordNotFound)
	}
	if sess.state.Load() == sessionStateRemoved {
		return nil, flightcontrol.RetryableError{Err: fmt.Errorf("session %q %w", sessID, errSessionNotFound)}
	}
	return record, nil
}

// errSessionNotFound is the error of a session the server doesn't hold:
// not created yet, or removed.
var errSessionNotFound = errors.New("not found")

// telemetryRecordErr is the error a telemetry request at path gets when its
// client record can't be found. A span query comes from a client the
// session streamed to, so a session not found has ended: 410 Gone, as it
// can't answer again.
func telemetryRecordErr(path string, err error) error {
	err = fmt.Errorf("get client record: %w", err)
	if path == enginetel.LiveSpanQueryPath && errors.Is(err, errSessionNotFound) {
		return httpErr(err, http.StatusGone)
	}
	return err
}

// clientRuntimeForRecord resolves retained execution state after the caller has
// deliberately selected the runtime path. It does not acquire ownership; entry
// points that execute work must validate a ClientScope first.
func (sess *daggerSession) clientRuntimeForRecord(record *clientRecord) (*clientRuntime, error) {
	sess.clientMu.RLock()
	runtime, ok := sess.clientRuntimes[record.clientID]
	sess.clientMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("client runtime %q not retained", record.clientID)
	}
	if runtime.clientRecord != record {
		return nil, fmt.Errorf("client runtime %q does not match its record", record.clientID)
	}
	return runtime, nil
}

// executableClientFromContext requires both a retained runtime and a valid held
// ClientScope from that exact session. Metadata alone is never execution
// authority.
func (srv *Server) executableClientFromContext(ctx context.Context) (*clientRuntime, error) {
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok {
		return nil, errors.New("executable client lookup requires a client scope")
	}
	record, err := srv.clientRecordFromIDs(scope.SessionID(), scope.ClientID())
	if err != nil {
		return nil, err
	}
	runtime, err := record.daggerSession.clientRuntimeForRecord(record)
	if err != nil {
		return nil, err
	}
	sess := runtime.daggerSession
	sess.scopeMu.Lock()
	valid := scope.CanDelegateTo(sess.scopeAuthority)
	sess.scopeMu.Unlock()
	if !valid {
		return nil, fmt.Errorf("client scope for %q/%q is not held by the current session", scope.SessionID(), scope.ClientID())
	}
	return runtime, nil
}

// workspaceRuntimeFromContext resolves the runtime whose workspace-scoped
// schema state should be used. Ordinarily that is the exact runtime authorized
// by ClientScope. A Workspace passed down into a nested module deliberately
// stamps its owner's metadata onto the context, however, and schema operations
// must then resolve against that owner's served modules rather than the nested
// module's own served schema.
//
// Metadata alone is never sufficient authority: the selected owner must be the
// scoped runtime itself or one of its validated ancestors. A live descendant's
// parent-scope lease chain retains every such ancestor for the duration of the
// current scope, so this does not resurrect or reach through a reclaimed
// runtime.
func (srv *Server) workspaceRuntimeFromContext(ctx context.Context) (*clientRuntime, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("workspace runtime metadata: %w", err)
	}
	if metadata.SessionID != client.daggerSession.sessionID {
		return nil, fmt.Errorf(
			"workspace runtime session %q does not match executable scope session %q",
			metadata.SessionID, client.daggerSession.sessionID,
		)
	}
	if metadata.ClientID == client.clientID {
		return client, nil
	}

	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace runtime ancestry: %w", err)
	}
	for _, ancestor := range ancestors {
		if ancestor.clientID == metadata.ClientID {
			return ancestor, nil
		}
	}
	return nil, fmt.Errorf(
		"workspace owner client %q is not the executable client %q or one of its ancestors",
		metadata.ClientID, client.clientID,
	)
}

func (srv *Server) clientRecordFromContext(ctx context.Context) (*clientRecord, error) {
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get client metadata for session call: %w", err)
	}
	return srv.clientRecordFromIDs(metadata.SessionID, metadata.ClientID)
}

// initialize session+client if needed, return:
// * the initialized client
// * a cleanup func to run when the call is done
//
//nolint:gocyclo // session/client initialization is an intentionally linear state machine.
func (srv *Server) getOrInitClient(
	ctx context.Context,
	opts *ClientInitOpts,
) (_ *clientRuntime, _ func() error, rerr error) {
	if opts == nil || opts.ClientMetadata == nil {
		return nil, nil, errors.New("client metadata is required")
	}
	metadata, err := cloneClientMetadata(opts.ClientMetadata)
	if err != nil {
		return nil, nil, err
	}
	optsCopy := *opts
	optsCopy.ClientMetadata = metadata
	opts = &optsCopy

	if srv.isShuttingDown() {
		return nil, nil, errServerShuttingDown
	}

	sessionID := opts.SessionID
	if sessionID == "" {
		return nil, nil, fmt.Errorf("session ID is required")
	}
	clientID := opts.ClientID
	if clientID == "" {
		return nil, nil, fmt.Errorf("client ID is required")
	}
	token := opts.ClientSecretToken
	if token == "" {
		return nil, nil, fmt.Errorf("client secret token is required")
	}

	// cleanup to do if this method fails; the failure handler that runs these is
	// installed below, once we hold the session's lifecycleMu (so it can publish
	// the removed tombstone before unlocking, then drop it only after cleanups).
	failureCleanups := &cleanups.Cleanups{}

	// get or initialize the session as a whole

	// Every request of a session looks it up here, so an existing session is
	// found under the read lock, and only a new one takes the write lock.
	srv.daggerSessionsMu.RLock()
	if srv.isShuttingDown() {
		srv.daggerSessionsMu.RUnlock()
		return nil, nil, errServerShuttingDown
	}
	sess := srv.daggerSessions[sessionID]
	srv.daggerSessionsMu.RUnlock()
	createdSession := false
	if sess == nil {
		srv.daggerSessionsMu.Lock()
		if srv.isShuttingDown() {
			srv.daggerSessionsMu.Unlock()
			return nil, nil, errServerShuttingDown
		}
		// A newly constructed session is still unreachable when lifecycleMu is
		// acquired, so this is the one unpublished-object exception to the rule that
		// lifecycleMu and daggerSessionsMu are not nested.
		sess, createdSession, err = srv.getOrCreateSessionLocked(sessionID, clientID)
		if err != nil {
			srv.daggerSessionsMu.Unlock()
			return nil, nil, err
		}
		srv.daggerSessionsMu.Unlock()
	}

	if !createdSession {
		// Fast, lock-free check: if the session is already a removed tombstone,
		// bail immediately rather than blocking on lifecycleMu for the (possibly
		// ~60s) teardown. Once teardown finishes, future attempts with this ID
		// receive a permanent error from the released-session registry.
		if sess.state.Load() == sessionStateRemoved {
			return nil, nil, flightcontrol.RetryableError{Err: fmt.Errorf("session %q removed", sessionID)}
		}
		sess.lifecycleMu.Lock()
	}

	// We now hold sess.lifecycleMu. The deferred handler below manages the unlock
	// for both success and failure. On failure of a session WE created it:
	// publishes the removed tombstone (while still holding lifecycleMu, so a
	// waiting same-id caller observes removed and bails instead of resurrecting a
	// half-built session), releases the lock, runs resource cleanups, and only
	// THEN drops the tombstone from the registry — so no fresh same-id session can
	// be created while this one's resources are still being released.
	lifecycleHeld := true
	unlockLifecycle := func() {
		if lifecycleHeld {
			lifecycleHeld = false
			sess.lifecycleMu.Unlock()
		}
	}
	defer func() {
		if rerr == nil {
			unlockLifecycle()
			return
		}
		if createdSession {
			sess.markSessionRemoved()
		}
		unlockLifecycle()
		rerr = errors.Join(rerr, failureCleanups.Run())
		// No engineCache.ReleaseSession is needed here: session-scoped cache refs
		// are only attached (via AttachResult) during nested-client init carrying
		// Env/Module context, which always targets an already-existing session
		// (createdSession=false). In current in-tree call paths a created session
		// is always a main-client session that has attached nothing session-scoped,
		// so there is nothing to release before dropping the tombstone.
		if createdSession {
			srv.deleteSession(sess)
		}
	}()

	switch sess.state.Load() {
	case sessionStateUninitialized:
		if err := srv.initializeDaggerSession(opts.ClientMetadata, sess, failureCleanups); err != nil {
			return nil, nil, fmt.Errorf("initialize session: %w", err)
		}
	case sessionStateInitialized:
		// nothing to do
	case sessionStateRemoved:
		return nil, nil, flightcontrol.RetryableError{Err: fmt.Errorf("session %q removed", sessionID)}
	}

	// Get or create the client record. Explicitly registered nested records and
	// root bootstrap requests may publish an uninitialized record; executable
	// state is only published after metadata seals under scopeMu. lifecycleMu
	// prevents concurrent creation of the same record.
	sess.clientMu.RLock()
	record, recordExists := sess.clientRecords[clientID]
	client, runtimeExists := sess.clientRuntimes[clientID]
	sess.clientMu.RUnlock()
	if recordExists && !runtimeExists {
		// Quiescent records remain session-long and are permanent closed-ID
		// tombstones. They can route metadata/telemetry but can never republish an
		// executable runtime.
		return nil, nil, fmt.Errorf("client %q is permanently closed", clientID)
	}
	if !recordExists && runtimeExists {
		return nil, nil, fmt.Errorf("client %q runtime is published without its record", clientID)
	}
	clientExists := recordExists
	if clientExists && client.clientRecord != record {
		return nil, nil, fmt.Errorf("client %q runtime does not match its record", clientID)
	}

	parentClientIDs, err := sess.parentClientIDsForRegistration(clientID, opts.ParentClientID, opts.RootClient)
	if err != nil {
		return nil, nil, fmt.Errorf("validate client ancestry: %w", err)
	}

	// Nested clients must already have an explicitly registered transport. The
	// scope lock is the metadata bootstrap/seal and request-admission
	// serialization point, but runtime initialization must run outside it:
	// initialization can perform DagQL work that clones a ClientScope and therefore
	// needs to acquire this same lock. A provisional request lease, published below
	// before releasing scopeMu, keeps the runtime alive if its transport closes
	// while initialization is in progress.
	if !opts.RootClient {
		if opts.NestedTransport == nil {
			return nil, nil, fmt.Errorf("nested client %q has no registered transport handle", clientID)
		}
		if !clientExists {
			return nil, nil, fmt.Errorf("nested client %q transport is not registered", clientID)
		}
	}

	sess.scopeMu.Lock()
	scopeHeld := true
	unlockScope := func() {
		if !scopeHeld {
			return
		}
		scopeHeld = false
		sess.scopeMu.Unlock()
	}
	defer unlockScope()

	if !clientExists {
		record = &clientRecord{
			daggerSession:   sess,
			clientID:        clientID,
			shutdownCh:      make(chan struct{}),
			parentClientIDs: parentClientIDs,
			accepting:       true,
		}
		client = &clientRuntime{
			clientRecord:    record,
			state:           clientStateUninitialized,
			lifecycleLeases: make(map[uint64]clientLifecycleLeaseRecord),
		}
	} else if !record.accepting {
		return nil, nil, fmt.Errorf("client %q is closed", clientID)
	}
	if opts.NestedTransport != nil {
		if client.nestedTransport != opts.NestedTransport {
			return nil, nil, fmt.Errorf("nested client %q transport ownership does not match", clientID)
		}
		if client.transportLease == nil || !client.transportLease.Held() || opts.NestedTransport.Closed() {
			return nil, nil, fmt.Errorf("nested client %q transport is closed", clientID)
		}
	}
	if err := sess.mergeClientMetadataLocked(client.clientRecord, opts.ClientMetadata); err != nil {
		return nil, nil, err
	}
	if client.clientMetadata.ClientSecretToken != token {
		return nil, nil, fmt.Errorf("client %q registered with different secret token", clientID)
	}
	if opts.InertAttachables && opts.HostServiceProxyClientID != "" {
		return nil, nil, fmt.Errorf("client %q cannot combine inert attachables with a host service proxy", clientID)
	}
	if opts.InertAttachables {
		client.inertAttachables = true
	}
	if opts.HostServiceProxyClientID != "" && client.hostServiceProxyClientID != "" && client.hostServiceProxyClientID != opts.HostServiceProxyClientID {
		unlockScope()
		return nil, nil, fmt.Errorf("client %q already exists with different host service proxy client %q", clientID, client.hostServiceProxyClientID)
	}
	if opts.HostServiceProxyClientID != "" {
		client.hostServiceProxyClientID = opts.HostServiceProxyClientID
	}

	client.stateMu.Lock()
	initializeRuntime := false
	switch client.state {
	case clientStateUninitialized:
		if !opts.BootstrapOnly {
			if err := sess.sealClientMetadataLocked(client.clientRecord); err != nil {
				client.stateMu.Unlock()
				unlockScope()
				return nil, nil, fmt.Errorf("seal client metadata: %w", err)
			}
			initializeRuntime = true
		}
	case clientStateInitialized:
		// Metadata was reconciled above against the sealed snapshot. Identical
		// replay is accepted; completion or conflict after seal is rejected.
	}

	// Every admitted HTTP connection, including bootstrap-only requests, owns a
	// typed request lease before the serialization lock is released. During first
	// initialization this is a provisional owner: transport close may mark the
	// record closed, but cannot reclaim its runtime until initialization returns
	// and this lease is either handed to the request or released on error.
	requestOwner := opts.requestOwner
	if requestOwner == "" {
		requestOwner = "client connection"
	}
	requestLease := sess.newClientLifecycleLeaseLocked(client, engine.ClientLeaseRequest, requestOwner)
	requestAdmitted := false
	defer func() {
		if !requestAdmitted {
			requestLease.Release()
		}
	}()
	unlockScope()

	if initializeRuntime {
		if err := srv.initializeClientRuntime(ctx, client, opts); err != nil {
			client.stateMu.Unlock()
			return nil, nil, fmt.Errorf("initialize client: %w", err)
		}
	}
	client.stateMu.Unlock()

	// Re-enter the admission serialization point after slow initialization. A
	// transport whose proxy-side close marker won meanwhile must not return an
	// executable request scope. The provisional request lease kept its runtime
	// retained so this check and the close callback can finish in either order.
	sess.scopeMu.Lock()
	scopeHeld = true
	if opts.NestedTransport != nil && opts.NestedTransport.Closed() {
		sess.markClientClosedLocked(client.clientRecord)
		unlockScope()
		return nil, nil, fmt.Errorf("nested client %q transport closed during initialization", clientID)
	}

	if opts.RootClient && !clientExists {
		// Root records and transport ownership are published on their first
		// request. Unlike executable request scopes, the transport lease carries no
		// metadata snapshot, so adjacent bootstrap metadata may still merge before
		// the first executable request seals the record. Nested registration no
		// longer serializes on lifecycleMu, so the ID must be re-checked at the
		// publication point rather than trusted from the lookup above.
		sess.clientMu.Lock()
		if _, duplicate := sess.clientRecords[clientID]; duplicate {
			sess.clientMu.Unlock()
			unlockScope()
			_ = client.shutdownMetrics(ctx)
			_ = client.closeTelemetryDB()
			return nil, nil, fmt.Errorf("client %q was concurrently registered as a nested client", clientID)
		}
		sess.clientRecords[clientID] = record
		sess.clientRuntimes[clientID] = client
		sess.clientMu.Unlock()
		client.transportLease = sess.newClientLifecycleLeaseLocked(client, engine.ClientLeaseTransport, clientID)
	}

	// increment the number of active connections from this client
	client.stateMu.Lock()
	client.activeCount++
	client.stateMu.Unlock()

	// If this call initialized the session, mark it initialized now — as the
	// LAST step, after the main client record has been published — so observers
	// never see initialized session resources without the root identity.
	if sess.state.Load() == sessionStateUninitialized {
		sess.cloudClaimID = opts.CloudClaimID
		sess.state.Store(sessionStateInitialized)
		// From here, removal ends the session's phase.
		phaseCtx := context.Background()
		if sess.wcprofEnabled {
			wcprof.EnsureRecorder()
			phaseCtx = wcprof.ContextWithProfiling(phaseCtx)
		}
		sess.phase = srv.beginSessionPhase(phaseCtx, sess.sessionID)
		srv.sessionLedger.sessionStarted(sess.sessionID, sess.mainClientCallerID, sess.cloudClaimID)
	}
	if opts.requestLeaseOut != nil {
		*opts.requestLeaseOut = requestLease
	}
	requestAdmitted = true
	unlockScope()

	var (
		cleanupOnce sync.Once
		cleanupErr  error
	)
	return client, func() error {
		cleanupOnce.Do(func() {
			srv.releaseClientConnection(ctx, sess, client)
			requestLease.Release()
		})
		return cleanupErr
	}, nil
}

// releaseClientConnection is the per-request cleanup for a connection obtained
// via getOrInitClient. When the main client's last connection closes it only
// SCHEDULES teardown (reapDaggerSession) rather than running it: this cleanup
// runs in the request handler before the response is flushed — typically the
// main client's /shutdown POST — and the client enforces a hard budget
// (default 10s) on that response, while teardown is unbounded (the dagql cache
// release alone is proportional to the session's cache footprint).
func (srv *Server) releaseClientConnection(ctx context.Context, sess *daggerSession, client *clientRuntime) {
	client.stateMu.Lock()
	client.activeCount--
	activeCount := client.activeCount
	client.stateMu.Unlock()

	if activeCount > 0 {
		return
	}

	slog.With(
		"sessionID", sess.sessionID,
		"clientID", client.clientID,
	).Info("all client connections closed")

	if client.clientID != sess.mainClientCallerID {
		return
	}

	// The teardown decision itself is (re-)made inside reapDaggerSession under
	// lifecycleMu, so a concurrent getOrInitClient (which bumps activeCount
	// under lifecycleMu) either lands before the reap and aborts it, or
	// observes the removed tombstone and returns a retryable teardown error.
	go srv.reapDaggerSession(context.WithoutCancel(ctx), sess, client)
}

// reapDaggerSession tears down a session in the background after the main
// client's last connection closed. It re-checks the teardown conditions under
// lifecycleMu because the session may have changed since the disconnect that
// scheduled it: a reconnected main client abandons the reap (the next last
// disconnect schedules a fresh one), and an already-removed session (a
// concurrent reap or GracefulStop won the race) is left alone.
func (srv *Server) reapDaggerSession(ctx context.Context, sess *daggerSession, mainClient *clientRuntime) {
	sess.lifecycleMu.Lock()

	if sess.state.Load() != sessionStateInitialized {
		// Already removed, or never fully initialized: nothing to tear down.
		sess.lifecycleMu.Unlock()
		return
	}

	mainClient.stateMu.RLock()
	activeCount := mainClient.activeCount
	mainClient.stateMu.RUnlock()
	if activeCount > 0 {
		// The main client reconnected before this reap ran; the session is
		// live again.
		sess.lifecycleMu.Unlock()
		return
	}

	err := srv.removeDaggerSession(ctx, sess)
	sess.lifecycleMu.Unlock()
	// Retire the ID and drop the registry tombstone in one operation now that
	// teardown is complete and lifecycleMu is released.
	srv.retireSession(sess)
	if err != nil {
		slog.Error("session teardown failed",
			"sessionID", sess.sessionID,
			"error", err,
		)
	}
}

// ServeHTTP serves clients directly hitting the engine API (i.e. main client callers, not nested execs like module functions)
func (srv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	clientMetadata, err := engine.ClientMetadataFromHTTPHeaders(r.Header)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to get client metadata: %v", err), http.StatusInternalServerError)
		return
	}

	if !engine.CheckVersionCompatibility(engine.NormalizeVersion(clientMetadata.ClientVersion), engine.MinimumClientVersion) {
		http.Error(w, fmt.Sprintf("incompatible client version %s", engine.NormalizeVersion(clientMetadata.ClientVersion)), http.StatusInternalServerError)
		return
	}

	httpHandlerFunc(srv.serveHTTPToClient, &ClientInitOpts{
		ClientMetadata: clientMetadata,
		RootClient:     true,
	}).ServeHTTP(w, r)
}

// ServeHTTPToNewSession serves an exec's new session endpoint the same way the
// engine's main listener serves clients: gRPC requests go to the control API
// the client handshake uses, and every other request is a root client, so each
// client that connects starts its own session.
func (srv *Server) ServeHTTPToNewSession(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("content-type"), "application/grpc") &&
		// A client's streams are calls of its session, as its queries are.
		!strings.HasPrefix(r.URL.Path, engine.StreamPathPrefix) {
		srv.newSessionGRPCOnce.Do(func() {
			srv.newSessionGRPC = grpc.NewServer()
			srv.Register(srv.newSessionGRPC)
		})
		srv.newSessionGRPC.ServeHTTP(w, r)
		return
	}
	srv.ServeHTTP(w, r)
}

// ServeHTTPToNestedClient serves nested clients, including module function calls.
func (srv *Server) ServeHTTPToNestedClient(
	w http.ResponseWriter,
	r *http.Request,
	transport *engine.NestedClientTransport,
	nestedClientMetadata *engine.ClientMetadata,
	callerClientID string,
	inertAttachables bool,
	moduleCtx dagql.AnyObjectResult,
	functionCall dagql.Typed,
) {
	if transport == nil {
		http.Error(w, "nested client transport is not registered", http.StatusServiceUnavailable)
		return
	}
	if transport.Closed() {
		if r.URL.Path == engine.ShutdownEndpoint {
			// /shutdown is an additional idempotent close signal. Proxy cleanup
			// may have won first, so acknowledge retries without reopening or
			// looking up the permanently closed client record.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// A registered nested transport has exactly one lifetime. Gone is
		// deliberately non-retryable: in particular, SSE clients retry 503s
		// forever while establishing their initial telemetry subscription.
		http.Error(w, "nested client transport is closed", http.StatusGone)
		return
	}
	if nestedClientMetadata == nil {
		http.Error(w, "nested client metadata is nil", http.StatusInternalServerError)
		return
	}
	clientMetadata := nestedClientMetadataForRequest(r.Header, nestedClientMetadata)
	clientMetadata.InertAttachables = inertAttachables

	var moduleContext dagql.ObjectResult[*core.Module]
	if moduleCtx != nil {
		typed, ok := moduleCtx.(dagql.ObjectResult[*core.Module])
		if !ok {
			http.Error(w, fmt.Sprintf("nested client module context is %T, not Module", moduleCtx), http.StatusInternalServerError)
			return
		}
		if typed.Self() != nil {
			moduleContext = typed
		}
	}

	var fnCall *core.FunctionCall
	if functionCall != nil {
		typed, ok := functionCall.(*core.FunctionCall)
		if !ok {
			http.Error(w, fmt.Sprintf("nested client function call is %T, not FunctionCall", functionCall), http.StatusInternalServerError)
			return
		}
		fnCall = typed
	}

	httpHandlerFunc(srv.serveHTTPToClient, &ClientInitOpts{
		ClientMetadata:   clientMetadata,
		NestedTransport:  transport,
		ParentClientID:   callerClientID,
		InertAttachables: inertAttachables,
		ModuleContext:    moduleContext,
		FunctionCall:     fnCall,
	}).ServeHTTP(w, r)
}

func nestedClientMetadataForRequest(h http.Header, nestedClientMetadata *engine.ClientMetadata) *engine.ClientMetadata {
	clientMetadata := *nestedClientMetadata
	clientMetadata.AllowedLLMModules = slices.Clone(nestedClientMetadata.AllowedLLMModules)
	if clientMetadata.ClientVersion == "" {
		clientMetadata.ClientVersion = engine.Version
	}
	clientMetadata.Labels = map[string]string{}
	// Only a root client opts in to answering its prompts from a queue: a
	// nested client (a module's, or a container's) never does.
	clientMetadata.PromptQueue = false

	var extraModules []engine.ExtraModule
	var loadWorkspaceModules bool
	var singleQuery bool
	var workspaceModuleScope string
	var eagerRuntime bool
	var suppressCompatWorkspaceWarning bool
	var workspaceRef *string
	var workspaceEnv *string
	var userConfigPath string
	var llmConfig *engine.LLMConfig
	if md, _ := engine.ClientMetadataFromHTTPHeaders(h); md != nil {
		if md.ClientVersion != "" {
			clientMetadata.ClientVersion = md.ClientVersion
			clientMetadata.ClientVersionDeclared = true
		}
		clientMetadata.AllowedLLMModules = slices.Clone(md.AllowedLLMModules)
		extraModules = md.ExtraModules
		loadWorkspaceModules = md.LoadWorkspaceModules
		singleQuery = md.SingleQuery
		// A nested CLI declares its own scope in its own request headers; the
		// parent's scope is never inherited (the struct copy above is reset
		// here like the other load-shaping fields).
		workspaceModuleScope = md.WorkspaceModuleScope
		eagerRuntime = md.EagerRuntime
		suppressCompatWorkspaceWarning = md.SuppressCompatWorkspaceWarning
		if declaredWorkspace, ok := workspaceRefFromClientMetadata(md); ok {
			ref := declaredWorkspace
			workspaceRef = &ref
		}
		if declaredEnv, ok := workspaceEnvFromClientMetadata(md); ok {
			env := declaredEnv
			workspaceEnv = &env
		}
		userConfigPath = md.UserConfigPath
		llmConfig = md.LLMConfig
	}

	clientMetadata.ExtraModules = extraModules
	clientMetadata.LoadWorkspaceModules = loadWorkspaceModules
	clientMetadata.SingleQuery = singleQuery
	clientMetadata.WorkspaceModuleScope = workspaceModuleScope
	clientMetadata.EagerRuntime = eagerRuntime
	clientMetadata.SuppressCompatWorkspaceWarning = suppressCompatWorkspaceWarning
	clientMetadata.Workspace = workspaceRef
	clientMetadata.WorkspaceEnv = workspaceEnv
	clientMetadata.UserConfigPath = userConfigPath
	clientMetadata.LLMConfig = llmConfig
	return &clientMetadata
}

const InstrumentationLibrary = "dagger.io/engine.server"

func (srv *Server) serveHTTPToClient(w http.ResponseWriter, r *http.Request, opts *ClientInitOpts) (rerr error) {
	if srv.isShuttingDown() {
		switch r.URL.Path {
		case engine.QueryEndpoint:
			return gqlErr(errServerShuttingDown, http.StatusServiceUnavailable)
		default:
			return httpErr(errServerShuttingDown, http.StatusServiceUnavailable)
		}
	}

	ctx := srv.withShutdownCancel(r.Context())

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(fmt.Errorf("http request done for client %q", opts.ClientID))

	clientMetadata := opts.ClientMetadata
	ctx = engine.ContextWithClientMetadata(ctx, clientMetadata)

	// propagate span context and baggage from the client
	ctx = telemetry.Propagator.Extract(ctx, propagation.HeaderCarrier(r.Header))

	// Check if repeated telemetry is requested via baggage
	baggage := baggage.FromContext(ctx)
	if member := baggage.Member("repeat-telemetry"); member.Value() != "" {
		ctx = dagql.WithRepeatedTelemetry(ctx)
	}
	// The module process of a call made as the engine's own work, such as an
	// SDK building a module's runtime, does the engine's own work too, as
	// does any process it starts.
	if opts.FunctionCall.EngineWork() || clientMetadata.EngineWork {
		ctx = dagql.WithInternalTelemetry(core.WithEngineWork(ctx))
	}

	spanCtx := trace.SpanContextFromContext(ctx)
	traceID, spanID := spanCtx.TraceID().String(), spanCtx.SpanID().String()
	ctx = bklog.WithLogger(ctx, bklog.G(ctx).WithFields(logrus.Fields{
		"trace":           traceID,
		"span":            spanID,
		"client_id":       clientMetadata.ClientID,
		"client_hostname": clientMetadata.ClientHostname,
		"session_id":      clientMetadata.SessionID,
	}))
	ctx = slog.WithLogger(ctx, slog.FromContext(ctx).With(
		"client_id", clientMetadata.ClientID,
		"client_hostname", clientMetadata.ClientHostname,
		"session_id", clientMetadata.SessionID,
		"trace", traceID,
		"span", spanID,
	))
	ctx = dagql.ContextWithCache(ctx, srv.engineCache)

	// Log the method and some headers, which gqlgen's handler checks, to debug transport errors
	// such as https://github.com/dagger/dagger/issues/7592. This runs for every request, and the
	// engine logs at debug level by default, so it's logged, and its fields built, only at trace
	// level.
	if logger := bklog.G(ctx); logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		logger.WithFields(logrus.Fields{
			"path":          r.URL.Path,
			"method":        r.Method,
			"upgradeHeader": r.Header.Get("Upgrade"),
			"contentType":   r.Header.Get("Content-Type"),
			"trace":         traceID,
			"span":          spanID,
		}).Trace("handling http request")
	}

	if r.URL.Path == "/v1/telemetry/archives" || strings.HasPrefix(r.URL.Path, "/v1/telemetry/archives/") {
		record, err := srv.archiveRequestRecord(clientMetadata.ClientID, clientMetadata.SessionID, clientMetadata.ClientSecretToken)
		if err != nil {
			return httpErr(err, http.StatusUnauthorized)
		}
		return srv.serveArchiveHTTP(w, r.WithContext(ctx), record)
	}

	childMetadata := r.Header.Values(engine.ChildClientMetadataMetaKey)

	if len(childMetadata) == 0 && (r.URL.Path == promptQueuePath || strings.HasPrefix(r.URL.Path, promptQueuePath+"/")) {
		// Like telemetry, the queue needs only the stable client record:
		// a stream may stay open for as long as the client.
		record, err := srv.promptQueueRecord(clientMetadata.ClientID, clientMetadata.SessionID, clientMetadata.ClientSecretToken)
		if err != nil {
			return err
		}
		return srv.servePromptQueueHTTP(w, r.WithContext(ctx), record)
	}

	var mux *http.ServeMux
	switch path := r.URL.Path; {
	case len(childMetadata) == 0 && isClientTelemetryPath(path):
		// Telemetry subscriptions require only the stable client record.
		record, err := srv.clientRecordFromIDs(clientMetadata.SessionID, clientMetadata.ClientID)
		if err != nil {
			return telemetryRecordErr(path, err)
		}
		mux = http.NewServeMux()
		mux.HandleFunc("GET /v1/traces", httpHandlerFunc(srv.telemetryPubSub.TracesSubscribeHandler, record))
		mux.HandleFunc("GET /v1/logs", httpHandlerFunc(srv.telemetryPubSub.LogsSubscribeHandler, record))
		mux.HandleFunc("GET /v1/metrics", httpHandlerFunc(srv.telemetryPubSub.MetricsSubscribeHandler, record))
		mux.HandleFunc("POST /v1/logs/query", httpHandlerFunc(srv.telemetryPubSub.LogsQueryHandler, record))
		mux.HandleFunc("POST /v1/logs/search", httpHandlerFunc(srv.telemetryPubSub.LogsSearchHandler, record))
		mux.HandleFunc("POST "+enginetel.LiveFlushPath, httpHandlerFunc(srv.telemetryPubSub.FlushHandler, record))
		mux.HandleFunc("POST "+enginetel.LiveSpanQueryPath, httpHandlerFunc(srv.telemetryPubSub.SpansQueryHandler, record))
		// The client's own telemetry (engine.ClientTelemetryIngestHeader).
		ps := srv.telemetryPubSub
		mux.HandleFunc("POST /v1/traces", ps.clientIngestHandler(ps.ingestClientTraces, record))
		mux.HandleFunc("POST /v1/logs", ps.clientIngestHandler(ps.ingestClientLogs, record))
		mux.HandleFunc("POST /v1/metrics", ps.clientIngestHandler(ps.ingestClientMetrics, record))
	default:
		requestOpts := *opts
		requestOpts.requestOwner = r.Method + " " + r.URL.Path
		var requestLease *engine.ClientLifecycleLease
		requestOpts.requestLeaseOut = &requestLease
		switch r.URL.Path {
		case engine.SessionAttachablesEndpoint, engine.InitEndpoint, engine.ShutdownEndpoint:
			// A child's request needs its parent's executable scope to register
			// the child, whatever the child asks for.
			requestOpts.BootstrapOnly = len(childMetadata) == 0
		}
		client, cleanup, err := srv.getOrInitClient(ctx, &requestOpts)
		if err != nil {
			err = fmt.Errorf("get or init client: %w", err)
			switch r.URL.Path {
			case engine.QueryEndpoint:
				err = gqlErr(err, http.StatusInternalServerError)
			default:
				err = httpErr(err, http.StatusInternalServerError)
			}
			return err
		}

		if requestLease == nil || !requestLease.Held() {
			_ = cleanup()
			return httpErr(fmt.Errorf("accepted request for client %q has no lifecycle lease", client.clientID), http.StatusInternalServerError)
		}
		if client.daggerSession.clientMetadataSealed(client.clientRecord) {
			requestScope, err := engine.NewClientScope(client.clientMetadata, requestLease)
			if err != nil {
				_ = cleanup()
				return httpErr(fmt.Errorf("create request client scope: %w", err), http.StatusInternalServerError)
			}
			ctx, err = engine.ContextWithClientScope(ctx, requestScope)
			if err != nil {
				_ = cleanup()
				return httpErr(fmt.Errorf("install request client scope: %w", err), http.StatusInternalServerError)
			}
		} else if !requestOpts.BootstrapOnly {
			_ = cleanup()
			return httpErr(fmt.Errorf("client %q metadata was not sealed for executable request", client.clientID), http.StatusInternalServerError)
		}
		defer func() {
			err := cleanup()
			if err != nil {
				bklog.G(ctx).WithError(err).Error("client serve cleanup failed")
				rerr = errors.Join(rerr, err)
			}
		}()

		if len(childMetadata) > 0 {
			return srv.serveChildClient(ctx, w, r, client, childMetadata)
		}

		sess := client.daggerSession
		ctx = analytics.WithContext(ctx, sess.analytics)
		r = r.WithContext(ctx)

		srv.serveClientEndpoints(w, r, client)
		return nil
	}

	mux.ServeHTTP(w, r)
	return nil
}

func isClientTelemetryPath(path string) bool {
	switch path {
	case "/v1/traces", "/v1/logs", "/v1/metrics", "/v1/logs/query", "/v1/logs/search",
		enginetel.LiveFlushPath, enginetel.LiveSpanQueryPath:
		return true
	default:
		return false
	}
}

func (srv *Server) serveClientEndpoints(w http.ResponseWriter, r *http.Request, client *clientRuntime) {
	sess := client.daggerSession
	// The session's built-in endpoints are exact paths, so while no endpoint was mixed in through
	// MuxEndpoint they're served without building a mux for every request; any other request
	// goes through the mux as before, which also keeps a mixed-in pattern's precedence.
	sess.endpointMu.RLock()
	mixedIn := len(sess.endpoints) > 0
	sess.endpointMu.RUnlock()
	switch path := r.URL.Path; {
	case path == streams.ServerPath && client.nestedTransport != nil:
		client.nativeServers.ServeHTTP(w, r.WithContext(sess.withClosingCancel(r.Context())))
		return
	case strings.HasPrefix(path, engine.StreamPathPrefix):
		srv.serveStream(w, r.WithContext(sess.withClosingCancel(r.Context())))
		return
	case mixedIn:
	case path == engine.QueryEndpoint:
		httpHandlerFunc(srv.serveQuery, client).ServeHTTP(w, r)
		return
	case path == engine.SessionAttachablesEndpoint:
		httpHandlerFunc(srv.serveSessionAttachables, client.clientRecord).ServeHTTP(w, r)
		return
	case path == engine.InitEndpoint:
		httpHandlerFunc(srv.serveInit, client).ServeHTTP(w, r)
		return
	case path == engine.LLMConfigEndpoint:
		httpHandlerFunc(srv.serveLLMConfig, client).ServeHTTP(w, r)
		return
	case path == engine.ShutdownEndpoint:
		httpHandlerFunc(srv.serveShutdown, client).ServeHTTP(w, r)
		return
	case path == engine.InterruptEndpoint:
		httpHandlerFunc(srv.serveInterrupt, client).ServeHTTP(w, r)
		return
	}
	mux := http.NewServeMux()
	mux.Handle(engine.SessionAttachablesEndpoint, httpHandlerFunc(srv.serveSessionAttachables, client.clientRecord))
	mux.Handle(engine.QueryEndpoint, httpHandlerFunc(srv.serveQuery, client))
	mux.Handle(engine.InitEndpoint, httpHandlerFunc(srv.serveInit, client))
	mux.Handle(engine.ShutdownEndpoint, httpHandlerFunc(srv.serveShutdown, client))
	mux.Handle(engine.InterruptEndpoint, httpHandlerFunc(srv.serveInterrupt, client))
	mux.Handle(engine.LLMConfigEndpoint, httpHandlerFunc(srv.serveLLMConfig, client))
	sess.endpointMu.RLock()
	for path, handler := range sess.endpoints {
		mux.Handle(path, handler)
	}
	sess.endpointMu.RUnlock()
	mux.ServeHTTP(w, r)
}

// serveChildClient serves a request that parent forwarded for a Dagger client
// it serves to its own child processes. The child joins the session as a
// nested client of parent, like a CLI in a container exec joins its caller's
// session, so its shutdown ends only itself. ctx holds parent's request scope,
// which registers the child; the child's request itself runs in r's context.
func (srv *Server) serveChildClient(ctx context.Context, w http.ResponseWriter, r *http.Request, parent *clientRuntime, childMetadata []string) error {
	direct := childMetadata[len(childMetadata)-1]
	h := http.Header{}
	h.Set(engine.ClientMetadataMetaKey, direct)
	md, err := engine.ClientMetadataFromHTTPHeaders(h)
	if err != nil {
		return httpErr(fmt.Errorf("invalid child client metadata: %w", err), http.StatusBadRequest)
	}
	if md.ClientID == "" {
		return httpErr(errors.New("child client metadata is missing client ID"), http.StatusBadRequest)
	}
	child, err := srv.childClient(ctx, parent, md.ClientID, h)
	if err != nil {
		return httpErr(fmt.Errorf("serve child client %q: %w", md.ClientID, err), http.StatusInternalServerError)
	}

	// The request now speaks for the child, and carries on the children it
	// serves in turn.
	r.Header.Set(engine.ClientMetadataMetaKey, direct)
	r.Header.Del(engine.ChildClientMetadataMetaKey)
	for _, grandchild := range childMetadata[:len(childMetadata)-1] {
		r.Header.Add(engine.ChildClientMetadataMetaKey, grandchild)
	}
	srv.ServeHTTPToNestedClient(w, r, child.transport, child.metadata, parent.clientID, false, nil, nil)
	return nil
}

func (srv *Server) serveSessionAttachables(w http.ResponseWriter, r *http.Request, record *clientRecord) (rerr error) {
	ctx := r.Context()
	slog.DebugContext(ctx, "session attachables handling conn", "clientID", record.clientID)
	defer func() {
		slog.DebugContext(ctx, "session attachables handle conn done",
			"err", rerr,
			"ctxErr", ctx.Err(),
			"clientID", record.clientID,
		)
	}()
	if record.attachablesClientID != "" && record.attachablesClientID != record.clientID {
		return httpErr(fmt.Errorf(
			"client %q uses exec attachables %q and cannot register another channel",
			record.clientID,
			record.attachablesClientID,
		), http.StatusBadRequest)
	}

	// verify this isn't overwriting an existing active session
	if _, ok := record.daggerSession.attachables.Lookup(record.clientID); ok {
		err := fmt.Errorf("session attachables for client %q already exist", record.clientID)
		return httpErr(err, http.StatusBadRequest)
	}

	// hijack the connection so we can use it for our gRPC client
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return errors.New("handler does not support hijack")
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return fmt.Errorf("failed to hijack connection: %w", err)
	}
	// From here on, a failure closes the connection: net/http no longer owns
	// it. A nested exec's session helper starts alongside the command, so the
	// exec can end, closing the helper's connection, in the middle of this
	// handshake.
	defer func() {
		if rerr != nil {
			conn.Close()
			rerr = hijackedError{rerr}
		}
	}()
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("failed to clear deadline: %w", err)
	}

	// confirm to the client that everything went swimmingly and we're ready to become a gRPC client
	resp := &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Header:     http.Header{},
	}
	resp.Header.Set("Connection", "Upgrade")
	resp.Header.Set("Upgrade", "h2c")
	if err := resp.Write(conn); err != nil {
		return fmt.Errorf("failed to write response: %w", err)
	}

	// The client confirms it has fully read the response and is ready to serve gRPC by sending
	// a single byte ack. This prevents race conditions where we start trying to connect gRPC clients
	// before the response has been fully read, which can mix http and gRPC traffic.
	ack := make([]byte, 1)
	if _, err := conn.Read(ack); err != nil {
		return fmt.Errorf("failed to read ack: %w", err)
	}

	ctx = record.daggerSession.withAttachablesCancel(ctx, record.clientID)

	// Disable collecting otel metrics on these grpc connections for now. We don't use them and
	// they add noticeable memory allocation overhead, especially for heavy filesync use cases.
	ctx = trace.ContextWithSpan(ctx, trace.SpanFromContext(nil)) //nolint:staticcheck // we have to provide a nil context...

	err = record.daggerSession.attachables.Register(ctx, record.clientID, conn, r.Header.Values(engine.SessionMethodNameMetaKey))
	if err != nil {
		panic(fmt.Errorf("handle session attachables: %w", err))
	}
	return nil
}

// withRequestTelemetrySuppression applies a request's telemetry opt-out (the
// engine.SuppressTelemetryHeader header): when opted out, the returned context
// is marked with dagql.WithTelemetrySuppressed so core.AroundFunc emits no
// spans, no seen-keys, and no call payloads for the request's selection, not
// even a hidden call's cache report, and the returned bool tells serveQuery
// to skip the per-request wrapper span as well.
func withRequestTelemetrySuppression(ctx context.Context, r *http.Request) (context.Context, bool) {
	if r.Header.Get(engine.SuppressTelemetryHeader) != "true" {
		return ctx, false
	}
	return dagql.WithTelemetrySuppressed(ctx), true
}

func recoverQueryPanic(ctx context.Context, result *error) {
	if v := recover(); v != nil {
		bklog.G(ctx).Errorf("panic serving schema: %v %s", v, string(debug.Stack()))
		switch v := v.(type) {
		case error:
			*result = gqlErr(v, http.StatusInternalServerError)
		case string:
			*result = gqlErr(errors.New(v), http.StatusInternalServerError)
		default:
			*result = gqlErr(errors.New("internal server error"), http.StatusInternalServerError)
		}
	}
}

// beginServeQueryOp begins a profiled request's session.serveQuery op. A
// request the engine stamped on arrival is served from then: its routing here
// is the op's first part, session.route.
func beginServeQueryOp(ctx context.Context, clientID string) (context.Context, *wcprof.Op) {
	arrival := wcprof.RequestArrival(ctx)
	routedNS := wcprof.NowNS()
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindSessionPhase, "session.serveQuery", wcprof.OpOpts{
		ClientID: clientID,
		Start:    arrival,
	})
	if !arrival.IsZero() {
		wcprof.RecordOp(ctx, wcprof.OpKindSessionPhase, "session.route", wcprof.OpOpts{ClientID: clientID}, wcprof.TimeNS(arrival), routedNS, wcprof.OutcomeOK)
	}
	return ctx, op
}

// queryRequestSpanAttrs are the attributes of a query's request span, whose
// parent is the one in ctx. A nested client's request made directly under the
// traceparent its exec's container got names the exec as its causal parent
// (wcprof.parent): that traceparent is the call that made the exec, beside the
// exec, so a profile would otherwise count the client's work as running
// alongside the exec rather than in it. A request under a span of the
// client's own keeps that parent: the engine names the exec on that span as
// the container exports it (telemetry.StampWcprofHost).
func queryRequestSpanAttrs(ctx context.Context, md *engine.ClientMetadata) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.Bool(telemetry.UIPassthroughAttr, true),
		attribute.Bool(telemetryattrs.QueryRequestSpanAttr, true),
	}
	if engineID := md.CloudScaleOutEngineID; engineID != "" {
		attrs = append(attrs, attribute.String(telemetry.EngineIDAttr, engineID))
	}
	if host := dagql.OTelHostExecFromContext(ctx); host.ExecRun.IsValid() && host.Propagated.IsValid() &&
		trace.SpanContextFromContext(ctx).SpanID() == host.Propagated.SpanID() {
		attrs = append(attrs, attribute.String(telemetryattrs.WcprofParentAttr, host.ExecRun.SpanID().String()))
	}
	return attrs
}

// clientRequestContext installs the client state shared by GraphQL queries
// and socket streams after each handler starts its own request span.
func (srv *Server) clientRequestContext(ctx context.Context, client *clientRuntime) context.Context {
	sess := client.daggerSession
	// Install the session-owned logger and lifecycle-bound client meter provider.
	ctx = telemetry.WithLoggerProvider(ctx, sess.loggerProvider)
	ctx = telemetry.WithMeterProvider(ctx, client.meterProvider)
	ctx = enginetel.WithWorkloadReadings(ctx, client.workloadReadings)
	ctx = enginetel.WithWorkloadTracer(ctx, sess.workloadTracerProvider)
	ctx = enginetel.WithWorkloadUses(ctx, sess.workloadUses)

	ctx = dagql.ContextWithOperationLeaseProvider(ctx, dagql.OperationLeaseProviderFunc(func(ctx context.Context) (context.Context, func(context.Context) error, error) {
		if leaseID, ok := leases.FromContext(ctx); ok && leaseID != "" {
			return ctx, func(context.Context) error { return nil }, nil
		}
		return bkcache.WithLazyLease(ctx, srv.leaseManager, bkcache.MakeTemporary)
	}))

	// make query available via context to all APIs
	ctx = core.ContextWithQuery(ctx, client.dagqlRoot)
	if client.fnCall != nil && client.fnCall.ResultScope != nil {
		ctx = dagql.WithResultScope(ctx, client.fnCall.ResultScope)
	}
	// A module client's calls are made under the function call it answers.
	ctx = client.fnCall.ContextForRequests(ctx)
	if client.clientMetadata.SDKEntrypoint {
		// What the entrypoint looks up is of how the module runs, and not of what its
		// function does.
		ctx = dagql.WithoutLiveLookups(ctx)
	}

	// A module client's typedef constructors name the module's declarations
	// by the module's rules, even when the client declared a core view of
	// its own (see initializeClientRuntime).
	return client.withModuleNaming(ctx)
}

func (srv *Server) serveQuery(w http.ResponseWriter, r *http.Request, client *clientRuntime) (rerr error) {
	sess := client.daggerSession

	// Profiling is recorded for this request if the engine is recording
	// globally, or this session opted in (in which case contexts are marked
	// so only this session's work records).
	profiledSession := sess.wcprofEnabled ||
		(client.clientMetadata != nil && client.clientMetadata.Profile)
	if profiledSession {
		wcprof.EnsureRecorder()
	}
	profiling := profiledSession || wcprof.GloballyEnabled()
	sess.dagqlMu.Lock()
	if sess.dagqlClosing {
		sess.dagqlMu.Unlock()
		return gqlErr(errSessionClosing, http.StatusServiceUnavailable)
	}
	sess.dagqlInFlight++
	sess.dagqlMu.Unlock()
	defer func() {
		sess.dagqlMu.Lock()
		sess.dagqlInFlight--
		if sess.dagqlInFlight == 0 {
			sess.dagqlCond.Broadcast()
		}
		sess.dagqlMu.Unlock()
	}()

	ctx := sess.withClosingCancel(r.Context())

	// A request may opt out of telemetry wholesale (e.g. the CLI's context
	// visualizer polling ever-growing read-only conversation state, whose
	// telemetry volume would otherwise grow quadratically): mark the context
	// so core.AroundFunc emits nothing for the whole selection.
	ctx, telemetrySuppressed := withRequestTelemetrySuppression(ctx, r)
	// The caller's span (e.g. a client-reported task making this request),
	// before this request's own span below replaces it in ctx.
	callerSpan := trace.SpanContextFromContext(ctx)

	// turn panics into graphql errors — must be set up before any code that
	// could panic (including ensureExtraModulesLoaded and schema loading).
	defer recoverQueryPanic(ctx, &rerr)

	// only record telemetry if the request is traced, otherwise
	// we end up with orphaned spans in their own separate traces from tests etc.
	// A telemetry-suppressed request skips the wrapper span too: a suppressed
	// poll must contribute zero spans to the client's telemetry DB.
	if !telemetrySuppressed && trace.SpanContextFromContext(ctx).IsValid() {
		// create a span to record telemetry into the client's DB
		//
		// downstream components must use otel.SpanFromContext(ctx).TracerProvider()
		clientTracer := sess.tracerProvider.Tracer(InstrumentationLibrary)
		var span trace.Span
		ctx, span = clientTracer.Start(ctx,
			fmt.Sprintf("%s %s", r.Method, r.URL.Path),
			trace.WithAttributes(queryRequestSpanAttrs(ctx, client.clientMetadata)...),
		)
		defer telemetry.EndWithCause(span, &rerr)

		// A module process is the direct child of the client its function call
		// runs under; that call's plumbing span takes its dependency loading.
		if len(client.parentClientIDs) > 0 {
			if parents, err := sess.ancestorRuntimes(client.clientRecord); err == nil {
				if plumbing := parents[len(parents)-1].fnCall.PlumbingSpanContext(); plumbing.IsValid() {
					ctx = core.WithModuleProcessRequest(ctx, plumbing)
				}
			}
		}

		// wcprof completeness checksum: record this trace and its
		// session-root span once, from the OUTERMOST query (a main client has no
		// parents; nested module-runtime clients do). The engine span total is NOT
		// declared here — a command issues many queries under one trace and a per-query
		// stamp is only a running floor (it cannot see a whole trailing query drop or
		// post-query async padding). It is declared ONCE, exactly, at session teardown
		// (removeDaggerSession) on a carrier span parented at the ids recorded here.
		if len(client.parentClientIDs) == 0 {
			sess.wcprofTraceOnce.Do(func() {
				sc := trace.SpanContextFromContext(ctx)
				sess.wcprofTraceID = sc.TraceID()
				sess.wcprofRootSpanID = sc.SpanID()
			})
		}
	}

	ctx = srv.clientRequestContext(ctx, client)

	var profServeOp *wcprof.Op
	if profiling {
		if profiledSession {
			ctx = wcprof.ContextWithProfiling(ctx)
		}
		ctx, profServeOp = beginServeQueryOp(ctx, client.clientID)
		if callerSpan.IsValid() {
			// Resolves, in the dump, to the caller's op when the caller
			// reported itself (see engine/wcprof/contract).
			wcprof.LinkOTelParent(ctx, profServeOp.ID(), callerSpan.TraceID().String(), callerSpan.SpanID().String())
		}
		defer func() {
			profServeOp.EndErr(rerr)
		}()
	}

	r = r.WithContext(ctx)

	sess.scopeMu.Lock()
	waitForAttachables := !client.inertAttachables && client.hostServiceProxyClientID == ""
	sess.scopeMu.Unlock()
	if waitForAttachables {
		profWait := wcprof.BeginWaitIdent(ctx, "session:attachables", wcprof.WaitReasonIO)
		_, err := sess.getClientCaller(ctx, client.clientID)
		profWait.End()
		if err != nil {
			return gqlErr(fmt.Errorf("waiting for client session attachables: %w", err), http.StatusInternalServerError)
		}
	}

	if err := client.claimSingleQueryRequest(); err != nil {
		return gqlErr(err, http.StatusBadRequest)
	}

	// Load workspace modules and extra modules (e.g. from -m flag). These are
	// deferred from initializeClientRuntime because they need the client's
	// session attachables, which only become available after the session
	// attachables handshake completes (after init locks are released).
	wsCtx, wsOp := wcprof.BeginOp(ctx, wcprof.OpKindSessionPhase, "session.workspaceLoad", wcprof.OpOpts{ClientID: client.clientID})
	err := srv.ensureWorkspaceLoaded(wsCtx, client)
	wsOp.EndErr(err)
	if err != nil {
		return gqlErr(fmt.Errorf("loading workspace: %w", err), http.StatusInternalServerError)
	}
	modCtx, modOp := wcprof.BeginOp(ctx, wcprof.OpKindSessionPhase, "session.modulesLoad", wcprof.OpOpts{ClientID: client.clientID})
	err = srv.ensureRequestModulesLoaded(modCtx, client, r)
	modOp.EndErr(err)
	if err != nil {
		return gqlErr(fmt.Errorf("loading modules: %w", err), http.StatusInternalServerError)
	}

	// get the schema we're gonna serve to this client based on which modules they have loaded, if any
	schemaCtx, schemaOp := wcprof.BeginOp(ctx, wcprof.OpKindSessionPhase, "session.schemaBuild", wcprof.OpOpts{ClientID: client.clientID})
	schema, err := client.servedMods.Schema(schemaCtx)
	schemaOp.EndErr(err)
	if err != nil {
		return gqlErr(fmt.Errorf("failed to get schema: %w", err), http.StatusBadRequest)
	}

	queryCtx := ctx
	if profiling {
		var queryOp *wcprof.Op
		queryCtx, queryOp = wcprof.BeginOp(ctx, wcprof.OpKindSessionPhase, "session.query", wcprof.OpOpts{ClientID: client.clientID})
		defer queryOp.End(wcprof.OutcomeOK)
		r = r.WithContext(queryCtx)
	}

	_, handlerStep := dagql.BeginStep(queryCtx, "graphql.handler")
	gqlSrv := schema.Handler()
	handlerStep.End(nil)
	// NB: break glass when needed, in dagql.NewDefaultHandler, since the handler is shared by
	// every request to this schema:
	// gqlSrv.AroundResponses(func(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	// 	res := next(ctx)
	// 	pl, err := json.Marshal(res)
	// 	slog.Debug("graphql response", "response", string(pl), "error", err)
	// 	return res
	// })

	dagql.ServeHTTPWithWriteStep(gqlSrv, w, r)
	return nil
}

// withModuleNaming returns ctx for serving a query of client. A module
// client that declared its version is served the core view of that version,
// but the typedef constructors still name its module's declarations by the
// module's rules: they select at the module's NamingView
// (core.ContextWithNamingView). Other clients' core view already is it, or
// they have no module.
func (client *clientRuntime) withModuleNaming(ctx context.Context) context.Context {
	mod := client.mod.Self()
	if mod == nil || client.clientMetadata == nil || !client.clientMetadata.ClientVersionDeclared {
		return ctx
	}
	return core.ContextWithNamingView(ctx, mod.Source.Value.Self().NamingView())
}

func (client *clientRuntime) claimSingleQueryRequest() error {
	if client.clientMetadata == nil || !client.clientMetadata.SingleQuery {
		return nil
	}

	client.singleQueryMu.Lock()
	defer client.singleQueryMu.Unlock()
	if client.singleQueryServed {
		return errors.New("client declared single_query but sent multiple GraphQL requests")
	}
	client.singleQueryServed = true
	return nil
}

// ensureRequestModulesLoaded loads the modules this request demands, read from
// the request's root fields: fields naming pending modules demand those, and
// full-schema or unrecognized fields demand everything. The rest stay pending.
func (srv *Server) ensureRequestModulesLoaded(ctx context.Context, client *clientRuntime, r *http.Request) error {
	return srv.ensureRequestModulesLoadedWithPostLoad(ctx, client, r, nil)
}

// ensureRequestModulesLoadedWithPostLoad is split out so synchronization-
// sensitive tests can observe the client immediately after module loading
// returns, before any subsequent request finalization.
func (srv *Server) ensureRequestModulesLoadedWithPostLoad(ctx context.Context, client *clientRuntime, r *http.Request, postLoad func()) error {
	var filter func([]pendingModule) []pendingModule
	scopeApplied := false
	if !client.autoLoadWorkspaceModules() {
		filter = func([]pendingModule) []pendingModule { return nil }
	} else if client.hasPendingWorkspaceModules() {
		if ok, rootFields, err := dagql.PeekRootFields(r); err == nil && ok {
			filter = func(mods []pendingModule) []pendingModule {
				// runs under client.modulesMu, which also guards
				// servedWorkspaceModuleNames and workspaceModuleScopeConsumed
				scope := client.pendingWorkspaceModuleScopeLocked()
				selected, applied := filterPendingWorkspaceModulesForScopedRootFields(mods, client.servedWorkspaceModuleNames, client.failedModules, rootFields, scope, client.mainServed)
				if applied {
					scopeApplied = true
					names := make([]string, 0, len(selected))
					for _, mod := range selected {
						names = append(names, moduleProgressName(mod))
					}
					slog.Debug("narrowing workspace module load to client scope",
						"scope", scope,
						"modules", names)
				}
				return selected
			}
		}
	}
	_, err := srv.ensureModulesLoadedModeWithSuccess(ctx, client, filter, core.ModuleLoadStrict, func() {
		// Consume only after a successful load, but before modulesMu is
		// released, so another request cannot claim the one-shot scope.
		if scopeApplied {
			client.workspaceModuleScopeConsumed = true
		}
	})
	if postLoad != nil {
		postLoad()
	}
	return err
}

// pendingWorkspaceModuleScopeLocked returns the client-declared workspace
// module scope while it is still consumable. client.modulesMu must be held.
func (client *clientRuntime) pendingWorkspaceModuleScopeLocked() string {
	if client.workspaceModuleScopeConsumed || client.clientMetadata == nil {
		return ""
	}
	return client.clientMetadata.WorkspaceModuleScope
}

func (client *clientRuntime) hasPendingWorkspaceModules() bool {
	client.modulesMu.Lock()
	defer client.modulesMu.Unlock()
	return len(client.pendingModules) > 0
}

func (client *clientRuntime) autoLoadWorkspaceModules() bool {
	md := client.clientMetadata
	return client.pendingWorkspaceLoad && md != nil && md.LoadWorkspaceModules && !md.SkipWorkspaceModules
}

func (srv *Server) serveInit(w http.ResponseWriter, _ *http.Request, client *clientRuntime) (rerr error) {
	sess := client.daggerSession
	slog := slog.With(
		"isMainClient", client.clientID == sess.mainClientCallerID,
		"sessionID", sess.sessionID,
		"clientID", client.clientID,
		"mainClientID", sess.mainClientCallerID)

	slog.Trace("initialized client")

	// nothing to actually do, client was passed in
	w.WriteHeader(http.StatusNoContent)

	return nil
}

func (srv *Server) serveShutdown(w http.ResponseWriter, r *http.Request, client *clientRuntime) (rerr error) {
	ctx := r.Context()
	var shutdownErr error

	sess := client.daggerSession
	isMainClient := client.clientID == sess.mainClientCallerID
	slog := slog.With(
		"isMainClient", isMainClient,
		"sessionID", sess.sessionID,
		"clientID", client.clientID,
		"mainClientID", sess.mainClientCallerID)

	slog.Info("client shutdown")
	sess.scopeMu.Lock()
	if client.shutdownAt.IsZero() {
		client.shutdownAt = time.Now()
	}
	sess.scopeMu.Unlock()
	// Reachability closes independently from this accepted shutdown request. An
	// initialized request keeps its scope and may still delegate cleanup work; a
	// close-before-init bootstrap request deliberately has no executable scope.
	// A nested /shutdown is an additional idempotent signal to the proxy-owned
	// registration handle; intentional roots close their direct transport.
	if client.nestedTransport != nil {
		client.nestedTransport.Close()
	} else {
		sess.closeClientScope(client)
	}
	shutdownStart := time.Now()
	defer func() {
		slog.Info("client shutdown done", "duration", time.Since(shutdownStart), "error", shutdownErr)
	}()

	// drainPhase times one shutdown drain phase, logging before and after: the
	// client enforces a hard deadline on the whole shutdown request, so a
	// phase that stalls (or wedges forever on an uncancellable context) must
	// be attributable from the engine log alone.
	drainPhase := func(name string, fn func() error) error {
		slog.Debug("shutdown drain phase starting", "phase", name)
		start := time.Now()
		err := fn()
		slog.Info("shutdown drain phase done", "phase", name, "duration", time.Since(start), "error", err)
		return err
	}

	if isMainClient {
		defer sess.startCloudShutdownBudget()()
	}
	if err := drainPhase("close cloud artifact clients", func() error {
		return client.closeCloudArtifactClients(context.WithoutCancel(ctx))
	}); err != nil {
		shutdownErr = errors.Join(shutdownErr, err)
	}

	if isMainClient {
		slog.Info("main client is shutting down")
		// Remote clients and telemetry share the shutdown budget started above.
		err := drainPhase("flush workspace locks", func() error {
			return srv.flushWorkspaceLocks(context.WithoutCancel(ctx), client)
		})
		if err != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("flush workspace locks: %w", err))
			slog.Error("failed to flush workspace locks", "error", err)
		}

		// Preserve the pre-closing drain point for tokens that cannot safely
		// outlive the client. Cloud checks can begin dependent work as soon as the
		// load result is published; refresh remains enabled until the final metric
		// collection and conditional drain below.
		_ = drainPhase("flush session Cloud telemetry before closing", func() error {
			sess.flushSessionCloudTelemetryForShutdown(ctx)
			return nil
		})

		// this must be done after lockfile flushing (since lockfiles make use of attachables to write data to host).
		// The main client's attachables outlive it, for the final Cloud flush below.
		sess.beginClosing()

		// Stop services, since the main client is going away, and we
		// want the client to see them stop. Stop errors are not surfaced
		// (matching prior behavior), so the phase always returns nil.
		_ = drainPhase("stop session services", func() error {
			if sess.interrupt.interrupted() {
				// An interrupted session's services and execs are stopping
				// gracefully; let them, within the interrupt's deadline.
				if err := sess.interrupt.wait(ctx); err != nil {
					slog.Warn("graceful stops did not finish before shutdown", "error", err)
				}
			}
			sess.services.StopSessionServices(ctx, sess.sessionID)
			return nil
		})

		// Stop every periodic metric reader after the last metric-producing
		// shutdown work. Reader shutdown performs one final collection, so no
		// Cloud metric can be enqueued after the later queue barrier.
		metricsErr := drainPhase("shutdown session metrics", func() error {
			clients := sess.clientMetricRuntimes()
			return runClientMetricOp(ctx, clients, "shutdown metrics", (*clientRuntime).shutdownMetrics)
		})
		if metricsErr != nil {
			slog.Error("failed to shutdown session metrics", "error", metricsErr)
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("shutdown session metrics: %w", metricsErr))
		}

		defer func() {
			// Signal shutdown at the very end, _after_ flushing telemetry/etc.,
			// so we can respect the shutdownCh to short-circuit any telemetry
			// subscribers that appeared _while_ shutting down.
			sess.closeShutdownOnce.Do(func() {
				close(sess.shutdownCh)
			})
		}()
	} else {
		err := drainPhase("flush workspace locks", func() error {
			return srv.flushWorkspaceLocks(context.WithoutCancel(ctx), client)
		})
		if err != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("flush workspace locks: %w", err))
			slog.Error("failed to flush workspace locks", "error", err)
		}
	}

	// Trace/log providers are session-owned, while every live runtime owns its
	// metric aggregation. Flush both layers before acknowledging that the
	// client's current telemetry is durable.
	flushErr := drainPhase("flush session telemetry", func() error {
		return sess.FlushTelemetry(ctx, "client shutdown")
	})
	if flushErr != nil {
		slog.Error("failed to flush telemetry", "error", flushErr)
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("flush telemetry: %w", flushErr))
	}

	if isMainClient {
		// All metric readers are stopped and the session providers have completed
		// their final flush. If the token cannot safely outlive the client, drain
		// the three Cloud signals while its attachables can still refresh OAuth.
		// Otherwise the existing forwarder and metric queue finish in the
		// background. No later refresh may reach through those attachables.
		_ = drainPhase("flush final session Cloud telemetry", func() error {
			sess.flushSessionCloudTelemetryForShutdown(ctx)
			sess.stopCloudTokenRefresh(ctx)
			return nil
		})
		sess.endMainClientAttachables()
	}

	client.closeShutdownOnce.Do(func() {
		close(client.shutdownCh)
	})

	return shutdownErr
}

// Stitch in the given module to the list being served to the current client.
// When includeDependencies is true, dependency modules are also served with
// their constructors on the Query root.
// When main is true, the module's main-object methods are promoted
// onto the Query root.
//
// Under the replay of a read plan (core.ActiveModuleCall) the module is served
// to the calls of that plan, which run as the function's module does though no
// client of it exists: the client of ctx is the one that made the call the plan
// answers, and is served nothing.
func (srv *Server) ServeModule(ctx context.Context, mod dagql.ObjectResult[*core.Module], includeDependencies bool, main bool) error {
	if active, ok := core.ActiveModuleCallFromContext(ctx); ok {
		if includeDependencies {
			return errors.New("a plan made again serves no module with its dependencies")
		}
		return active.UpdateDeps(func(deps *core.SchemaBuilder) (*core.SchemaBuilder, error) {
			return servedWith(deps, core.NewUserMod(mod), core.InstallOpts{Main: main})
		})
	}
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return err
	}

	client.stateMu.Lock()
	defer client.stateMu.Unlock()
	defer client.noteClientModulesLocked(client.servedMods)

	if err := srv.serveModule(client, core.NewUserMod(mod), core.InstallOpts{Main: main}); err != nil {
		return err
	}
	if includeDependencies {
		for _, dep := range mod.Self().Deps.Mods() {
			if err := srv.serveModule(client, dep, core.InstallOpts{}); err != nil {
				return fmt.Errorf("error serving dependency %s: %w", dep.Name(), err)
			}
		}

		// Also serve toolchains so their functions are available in the
		// client schema (e.g. when `dagger shell` `.cd`s into a module).
		if mod.Self().Source.Valid && mod.Self().Source.Value.Self() != nil {
			src := mod.Self().Source.Value
			defaultPathContextSrc := src
			if mod.Self().ContextSource.Valid && mod.Self().ContextSource.Value.Self() != nil {
				defaultPathContextSrc = mod.Self().ContextSource.Value
			}
			for i, tcSrc := range src.Self().Toolchains {
				if tcSrc.Self() == nil {
					continue
				}
				var cfg *modules.ModuleConfigDependency
				if i < len(src.Self().ConfigToolchains) {
					cfg = src.Self().ConfigToolchains[i]
				}
				pending, err := pendingRelatedModule(defaultPathContextSrc, tcSrc.Self(), cfg, false)
				if err != nil {
					return err
				}
				tcMod, err := srv.resolveModuleSourceAsModule(ctx, client.dag, dagql.ObjectResult[*core.Workspace]{}, tcSrc, pending)
				if err != nil {
					return fmt.Errorf("error resolving toolchain module: %w", err)
				}
				if err := srv.serveModule(client, core.NewUserMod(tcMod), core.InstallOpts{}); err != nil {
					return fmt.Errorf("error serving toolchain %s: %w", tcMod.Self().Name(), err)
				}
			}
		}
	}
	return nil
}

// serveModule adds a module to the client's served set with the given install
// policy.
//
// Not threadsafe: client.stateMu must be held when calling.
func (srv *Server) serveModule(client *clientRuntime, mod core.Mod, opts core.InstallOpts) error {
	served, err := servedWith(client.servedMods, mod, opts)
	if err != nil {
		return err
	}
	client.servedMods = served
	return nil
}

// servedWith is the modules served with mod added under the given install
// policy, or an error if a module of its name is served from another source.
// It is the one rule for what a client may be served, which a client is
// served by and the replay of a read plan serves its calls by.
func servedWith(served *core.SchemaBuilder, mod core.Mod, opts core.InstallOpts) (*core.SchemaBuilder, error) {
	existing, ok := served.Lookup(mod.Name())
	if ok {
		if !isSameModuleReference(existing.GetSource(), mod.GetSource()) {
			return nil, fmt.Errorf("module %s (source: %s | pin: %s) already exists with different source %s (pin: %s)",
				mod.Name(), mod.GetSource().AsString(), mod.GetSource().Pin(), existing.GetSource().AsString(), existing.GetSource().Pin(),
			)
		}
	}
	// With handles deduplication and promotion internally.
	return served.With(mod, opts).ClientOwned(), nil
}

// Returns true if the module source a is the same as b or they come from the
// core module.
// Returns false if:
// - AsString() of a and b are different
// - Pin() of a and b are different
func isSameModuleReference(a *core.ModuleSource, b *core.ModuleSource) bool {
	// If one of them is empty, that means they are from code module so they shouldn't
	// be compared.
	if a.AsString() == "" || b.AsString() == "" {
		return true
	}

	// Match by canonical module identity:
	// - local: absolute source-code path (context dir + sourceSubpath)
	// - git: clone ref + sourceSubpath
	// plus pin equality for immutable provenance.
	if canonicalModuleReference(a) != canonicalModuleReference(b) {
		return false
	}
	return a.Pin() == b.Pin()
}
func (srv *Server) CurrentWorkspaceLock(ctx context.Context, requireWritable bool) (_ *workspace.Lock, _ bool, rerr error) {
	defer func() { noteFailedLockRead(ctx, rerr) }()
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		dagql.MarkAmbientRevision(ctx)
		return nil, false, err
	}
	if !requireWritable {
		lock, ok, err := client.daggerSession.remoteWorkspaceLock(ctx, client.workspace)
		if err != nil || ok {
			return lock, ok, err
		}
	}

	ws, key, lockPath, ok, err := srv.currentWorkspaceLockBinding(client)
	if err != nil || !ok {
		return nil, ok, err
	}

	sess := client.daggerSession

	sess.lockFileMu.RLock()
	if state, ok := sess.lockFiles[key]; ok && state.loaded {
		cloned, err := state.lock.Clone()
		sess.lockFileMu.RUnlock()
		return cloned, true, err
	}
	sess.lockFileMu.RUnlock()

	sess.lockFileMu.Lock()
	defer sess.lockFileMu.Unlock()

	state, err := srv.loadWorkspaceLockStateLocked(ctx, client, ws, key, lockPath)
	if err != nil {
		return nil, false, err
	}
	cloned, err := state.lock.Clone()
	if err != nil {
		return nil, false, err
	}
	return cloned, true, nil
}

// CurrentWorkspaceLockDigest is the digest of the lock that the client under
// ctx is served, as the session read it. The function that asks for it, as a module's
// entrypoint runtime does when its cache identity is made, has read all of the
// workspace's lock.
func (srv *Server) CurrentWorkspaceLockDigest(ctx context.Context) (_ string, rerr error) {
	defer func() { noteFailedLockRead(ctx, rerr) }()
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		dagql.MarkAmbientRevision(ctx)
		return "", err
	}
	dagql.MarkWorkspaceLockRead(ctx)
	sess := client.daggerSession
	// Nothing is staged in a remote workspace's lock.
	lock, ok, err := sess.remoteWorkspaceLock(ctx, client.workspace)
	if err != nil {
		return "", err
	}
	if ok {
		return lock.Digest()
	}

	ws, key, lockPath, ok, err := srv.currentWorkspaceLockBinding(client)
	if err != nil || !ok {
		return "", err
	}
	sess.lockFileMu.RLock()
	state, ok := sess.lockFiles[key]
	loaded := ok && state.loaded
	sess.lockFileMu.RUnlock()
	if !loaded {
		sess.lockFileMu.Lock()
		state, err = srv.loadWorkspaceLockStateLocked(ctx, client, ws, key, lockPath)
		sess.lockFileMu.Unlock()
		if err != nil {
			return "", err
		}
	}
	return state.readDigest, nil
}

// noteFailedLockRead notes that the work under ctx asked for the lock of its client's
// workspace and got err, if that is one. No lookup says so then (core.NoteWorkspaceLookup).
// What a function returns when it can't have the lock is no answer for another client of the
// session, which can have a lock of its own, nor for any once the lock can be read. A plan
// can't compare a failure.
func noteFailedLockRead(ctx context.Context, err error) {
	if err != nil {
		dagql.MarkWorkspaceLockRead(ctx)
		dagql.MarkUnverifiableRead(ctx)
	}
}

func (srv *Server) SetCurrentWorkspaceLookup(
	ctx context.Context,
	namespace string,
	operation string,
	inputs []any,
	value string,
) error {
	return srv.stageCurrentWorkspaceLookup(ctx, func(state *workspaceLockState) error {
		return state.stage(namespace, operation, inputs, value)
	})
}

// GetOrSetCurrentWorkspaceLookup is the value that the lock of the client's workspace has for
// a lookup, or value, staged there, if it has none. Of two calls of the session that found
// none and resolved the lookup at the same time, both get the value of the first.
func (srv *Server) GetOrSetCurrentWorkspaceLookup(
	ctx context.Context,
	namespace, operation string,
	inputs []any,
	value string,
) (string, error) {
	err := srv.stageCurrentWorkspaceLookup(ctx, func(state *workspaceLockState) error {
		if had, ok := state.lock.GetLookup(namespace, operation, inputs); ok {
			value = had
			return nil
		}
		return state.stage(namespace, operation, inputs, value)
	})
	return value, err
}

// stageCurrentWorkspaceLookup runs stage on the state of the lock of the client's workspace,
// and nothing else on it meanwhile.
func (srv *Server) stageCurrentWorkspaceLookup(ctx context.Context, stage func(*workspaceLockState) error) error {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return err
	}

	ws, key, lockPath, ok, err := srv.currentWorkspaceLockBinding(client)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("workspace lock is not available")
	}

	sess := client.daggerSession
	sess.lockFileMu.Lock()
	defer sess.lockFileMu.Unlock()

	state, err := srv.loadWorkspaceLockStateLocked(ctx, client, ws, key, lockPath)
	if err != nil {
		return err
	}
	return stage(state)
}

// stage sets the value of a lookup in the lock, and in what of it the session writes back.
func (state *workspaceLockState) stage(namespace, operation string, inputs []any, value string) error {
	if err := state.lock.SetLookup(namespace, operation, inputs, value); err != nil {
		return err
	}
	if err := state.delta.SetLookup(namespace, operation, inputs, value); err != nil {
		return err
	}
	state.dirty = true
	return nil
}

func (srv *Server) currentWorkspaceLockBinding(client *clientRuntime) (*core.Workspace, workspaceLockKey, string, bool, error) {
	ws := client.workspace
	if ws == nil || ws.HostPath() == "" || ws.LockFile == "" {
		return nil, workspaceLockKey{}, "", false, nil
	}
	lockPath, err := workspaceLockPath(ws)
	if err != nil {
		return nil, workspaceLockKey{}, "", false, err
	}
	return ws, workspaceLockKey{
		ownerClientID: ws.ClientID,
		lockPath:      lockPath,
	}, lockPath, true, nil
}

func (srv *Server) loadWorkspaceLockStateLocked(
	ctx context.Context,
	client *clientRuntime,
	ws *core.Workspace,
	key workspaceLockKey,
	lockPath string,
) (*workspaceLockState, error) {
	sess := client.daggerSession
	if sess.lockFiles == nil {
		sess.lockFiles = make(map[workspaceLockKey]*workspaceLockState)
	}
	if state, ok := sess.lockFiles[key]; ok && state.loaded {
		return state, nil
	}

	// The session keeps the lock, so reading its file is no read of the function
	// that looks something up first.
	workspaceCtx, bk, err := srv.workspaceOwnerAccess(dagql.WithoutReadState(ctx), sess, ws)
	if err != nil {
		return nil, err
	}
	lock, err := readWorkspaceLockState(workspaceCtx, bk, ws)
	if err != nil {
		return nil, err
	}
	readDigest, err := lock.Digest()
	if err != nil {
		return nil, err
	}

	state := &workspaceLockState{
		ws:         ws.Clone(),
		lockPath:   lockPath,
		lock:       lock,
		delta:      workspace.NewLock(),
		readDigest: readDigest,
		loaded:     true,
	}
	sess.lockFiles[key] = state
	return state, nil
}

func (srv *Server) workspaceOwnerAccess(
	ctx context.Context,
	sess *daggerSession,
	ws *core.Workspace,
) (context.Context, *engineutil.Client, error) {
	if ws.ClientID == "" {
		return nil, nil, fmt.Errorf("workspace has no client ID")
	}

	caller, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("workspace owner access requires executable scope: %w", err)
	}
	if caller.daggerSession != sess {
		return nil, nil, fmt.Errorf("workspace owner session %q does not match executable scope session %q", sess.sessionID, caller.daggerSession.sessionID)
	}
	ownerRecord, err := srv.clientRecordFromIDs(sess.sessionID, ws.ClientID)
	if err != nil {
		return nil, nil, fmt.Errorf("workspace owner client: %w", err)
	}
	ownerMetadata, err := sess.clientMetadataSnapshot(ownerRecord)
	if err != nil {
		return nil, nil, fmt.Errorf("workspace owner client metadata: %w", err)
	}
	if sess.engineUtilClient == nil {
		return nil, nil, fmt.Errorf("workspace owner engine gateway not initialized")
	}

	workspaceCtx := engine.ContextWithClientMetadata(ctx, ownerMetadata)
	return workspaceCtx, sess.engineUtilClient, nil
}

func workspaceLockPath(ws *core.Workspace) (string, error) {
	if ws == nil {
		return "", fmt.Errorf("workspace is required")
	}
	if ws.HostPath() == "" {
		return "", fmt.Errorf("workspace has no host path")
	}
	if ws.LockFile == "" {
		return "", fmt.Errorf("workspace lockfile is not selected")
	}
	return filepath.Join(ws.HostPath(), ws.LockFile), nil
}

func readWorkspaceLockState(ctx context.Context, bk interface {
	ReadCallerHostFile(ctx context.Context, path string) ([]byte, error)
}, ws *core.Workspace) (*workspace.Lock, error) {
	lockPath, err := workspaceLockPath(ws)
	if err != nil {
		return nil, err
	}
	readPath := lockPath

	data, err := bk.ReadCallerHostFile(ctx, lockPath)
	if err != nil {
		if isWorkspaceLockNotFound(err) {
			legacyPath := legacyWorkspaceLockPath(ws)
			if legacyPath == "" || legacyPath == lockPath {
				return workspace.NewLock(), nil
			}
			data, err = bk.ReadCallerHostFile(ctx, legacyPath)
			if err != nil {
				if isWorkspaceLockNotFound(err) {
					return workspace.NewLock(), nil
				}
				return nil, fmt.Errorf("reading legacy lock: %w", err)
			}
			readPath = legacyPath
		} else {
			return nil, fmt.Errorf("reading lock: %w", err)
		}
	}

	lock, err := workspace.ParseLock(data)
	if err != nil {
		if versionErr := workspace.FutureLockfileVersionError(err); versionErr != nil {
			return nil, versionErr
		}
		if conflictErr := workspace.LockfileMergeConflictError(err); conflictErr != nil {
			return nil, conflictErr
		}
		console(ctx, "Warning: resetting invalid workspace lockfile.")
		slog.WarnContext(ctx, "invalid workspace lockfile; using an empty lock", "path", readPath, "error", err)
		return workspace.NewLock(), nil
	}
	return lock, nil
}

// remoteWorkspaceLock returns a copy of the lock committed with a remote Git
// workspace. The workspace's tree, config and lock all come from the one
// commit its selector resolved to when the session loaded it, so the lock
// applies whether the selector named that commit or a branch or tag. Nothing
// writes back to it, so the session reads it once for each tree. ok is false
// for any other workspace.
func (sess *daggerSession) remoteWorkspaceLock(ctx context.Context, ws *core.Workspace) (_ *workspace.Lock, ok bool, _ error) {
	if ws == nil || ws.LockFile == "" {
		return nil, false, nil
	}
	if _, ok := ws.Source().(*core.WorkspaceSourceGitRef); !ok {
		return nil, false, nil
	}

	root := ws.Rootfs()
	if root.Self() == nil {
		return nil, true, fmt.Errorf("remote Git workspace has no root filesystem")
	}
	rootID, err := root.ID()
	if err != nil {
		return nil, true, fmt.Errorf("remote Git workspace root filesystem: %w", err)
	}
	key := remoteLockKey{root: rootID.EngineResultID(), lockPath: ws.LockFile}
	lock, err := sess.keptRemoteLock(key, func() (*workspace.Lock, error) {
		return readRemoteWorkspaceLock(ctx, ws, root)
	})
	return lock, true, err
}

// keptRemoteLock returns a copy of the session's lock for key, loading it if
// the session has none. A failed load keeps nothing: the next lookup loads
// again. load reads the tree through dagql, so it runs without lockFileMu,
// which a lookup made on the way would take again.
func (sess *daggerSession) keptRemoteLock(key remoteLockKey, load func() (*workspace.Lock, error)) (*workspace.Lock, error) {
	sess.lockFileMu.Lock()
	state := sess.remoteLocks[key]
	if state == nil {
		state = &remoteLockState{}
		if sess.remoteLocks == nil {
			sess.remoteLocks = make(map[remoteLockKey]*remoteLockState)
		}
		sess.remoteLocks[key] = state
	}
	sess.lockFileMu.Unlock()

	state.mu.Lock()
	lock := state.lock
	if lock == nil {
		var err error
		if lock, err = load(); err != nil {
			state.mu.Unlock()
			return nil, err
		}
		state.lock = lock
	}
	state.mu.Unlock()
	return lock.Clone()
}

// readRemoteWorkspaceLock reads the lock from the tree of a remote Git
// workspace, root.
func readRemoteWorkspaceLock(ctx context.Context, ws *core.Workspace, root dagql.ObjectResult[*core.Directory]) (*workspace.Lock, error) {
	var statFS core.StatFS = &core.DirectoryStatFS{Dir: root}
	readFile := func(ctx context.Context, path string) ([]byte, error) {
		return core.DirectoryReadFile(ctx, root, path)
	}
	if fs, ok := ws.GitSparseTreeFS(); ok {
		statFS, readFile = fs, fs.ReadFile
	}
	return readWorkspaceLockFromTree(ctx, statFS, readFile, ws.LockFile)
}

func readWorkspaceLockFromTree(
	ctx context.Context,
	statFS core.StatFS,
	readFile func(context.Context, string) ([]byte, error),
	lockPath string,
) (*workspace.Lock, error) {
	lockPath = filepath.ToSlash(lockPath)
	legacyPath := filepath.ToSlash(workspace.LegacyLockFilePathForCanonical(lockPath))

	_, exists, err := core.StatFSExists(ctx, statFS, lockPath)
	if err != nil {
		return nil, fmt.Errorf("reading lock: %w", err)
	}
	if !exists {
		lockPath = legacyPath
		_, exists, err = core.StatFSExists(ctx, statFS, lockPath)
		if err != nil {
			return nil, fmt.Errorf("reading legacy lock: %w", err)
		}
	}
	if !exists {
		return workspace.NewLock(), nil
	}

	data, err := readFile(ctx, lockPath)
	if err != nil {
		if lockPath == legacyPath {
			return nil, fmt.Errorf("reading legacy lock: %w", err)
		}
		return nil, fmt.Errorf("reading lock: %w", err)
	}
	lock, err := workspace.ParseLock(data)
	if err != nil {
		if versionErr := workspace.FutureLockfileVersionError(err); versionErr != nil {
			return nil, versionErr
		}
		if conflictErr := workspace.LockfileMergeConflictError(err); conflictErr != nil {
			return nil, conflictErr
		}
		console(ctx, "Warning: ignoring invalid workspace lockfile.")
		slog.WarnContext(ctx, "invalid workspace lockfile in remote Git workspace; ignoring it", "path", lockPath, "error", err)
		return workspace.NewLock(), nil
	}
	return lock, nil
}

func legacyWorkspaceLockPath(ws *core.Workspace) string {
	if ws == nil || ws.HostPath() == "" || ws.LockFile == "" {
		return ""
	}
	return filepath.Join(ws.HostPath(), workspace.LegacyLockFilePathForCanonical(ws.LockFile))
}

func isWorkspaceLockNotFound(err error) bool {
	return errors.Is(err, os.ErrNotExist) || status.Code(err) == codes.NotFound
}

func exportWorkspaceLockToHost(ctx context.Context, bk *engineutil.Client, ws *core.Workspace, lock *workspace.Lock) error {
	lockBytes, err := lock.Marshal()
	if err != nil {
		return fmt.Errorf("marshal lock: %w", err)
	}

	lockPath, err := workspaceLockPath(ws)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp("", "workspace-lock-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.Write(lockBytes); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := bk.LocalFileExport(ctx, tmpFile.Name(), workspace.LockFileName, lockPath, true); err != nil {
		return fmt.Errorf("export lock: %w", err)
	}
	return nil
}

func (srv *Server) flushWorkspaceLocks(ctx context.Context, client *clientRuntime) error {
	sess := client.daggerSession

	type pendingWorkspaceLockExport struct {
		ws       *core.Workspace
		lockPath string
		delta    *workspace.Lock
	}

	var pending []pendingWorkspaceLockExport

	sess.lockFileMu.RLock()
	for _, state := range sess.lockFiles {
		if state == nil || !state.loaded || !state.dirty {
			continue
		}
		delta, err := state.delta.Clone()
		if err != nil {
			sess.lockFileMu.RUnlock()
			return fmt.Errorf("clone workspace lock delta for %s: %w", state.lockPath, err)
		}
		if state.ws.ClientID == client.clientID {
			pending = append(pending, pendingWorkspaceLockExport{
				ws:       state.ws.Clone(),
				lockPath: state.lockPath,
				delta:    delta,
			})
		}
	}
	sess.lockFileMu.RUnlock()

	var flushErr error
	for _, export := range pending {
		lg := slog.With("lockPath", export.lockPath, "clientID", client.clientID)
		// Log before the host roundtrip: it runs on an uncancellable context
		// against the client's session attachables, so if the client is gone
		// it can wedge here and this line is the only breadcrumb.
		lg.Debug("flushing workspace lock")
		lockStart := time.Now()
		srv.locker.Lock(export.lockPath)
		lockWait := time.Since(lockStart)

		workspaceCtx, bk, err := srv.workspaceOwnerAccess(ctx, sess, export.ws)
		if err == nil {
			var latest *workspace.Lock
			latest, err = readWorkspaceLockState(workspaceCtx, bk, export.ws)
			if err == nil {
				err = latest.Merge(export.delta)
			}
			if err == nil {
				err = exportWorkspaceLockToHost(workspaceCtx, bk, export.ws, latest)
			}
		}

		srv.locker.Unlock(export.lockPath)

		lg = lg.With("duration", time.Since(lockStart), "lockWait", lockWait, "error", err)
		if time.Since(lockStart) > slowDrainOp {
			lg.Warn("slow workspace lock flush")
		} else {
			lg.Debug("workspace lock flush done")
		}

		if err != nil {
			flushErr = errors.Join(flushErr, fmt.Errorf("flush workspace lock %s: %w", export.lockPath, err))
		}
	}

	return flushErr
}

// If the current client is coming from a function, return the module that function is from
//
// Under the replay of a read plan, it is the module the plan is made again
// for (core.ActiveModuleCall). Otherwise it is a read of the commit the
// caller runs at, which a function that is being recorded has no record of
// unless the call that made it covers it (dagql.MarkAmbientRevision).
func (srv *Server) CurrentModule(ctx context.Context) (dagql.ObjectResult[*core.Module], error) {
	var zero dagql.ObjectResult[*core.Module]
	if active, ok := core.ActiveModuleCallFromContext(ctx); ok {
		return active.Module(), nil
	}
	dagql.MarkAmbientRevision(ctx)
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return zero, err
	}
	if client.clientID == client.daggerSession.mainClientCallerID {
		return zero, fmt.Errorf("%w: main client caller has no current module", core.ErrNoCurrentModule)
	}
	if client.mod.Self() != nil {
		return client.mod, nil
	}

	return zero, core.ErrNoCurrentModule
}

// If the current client is a module client or a client created by a module function, returns that module.
func (srv *Server) ModuleParent(ctx context.Context) (dagql.ObjectResult[*core.Module], error) {
	var zero dagql.ObjectResult[*core.Module]
	if active, ok := core.ActiveModuleCallFromContext(ctx); ok {
		return active.Module(), nil
	}
	dagql.MarkAmbientRevision(ctx)
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return zero, err
	}
	if client.mod.Self() != nil {
		return client.mod, nil
	}
	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return zero, fmt.Errorf("resolve module parent ancestry: %w", err)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		parent := ancestors[i]
		if parent.mod.Self() != nil {
			return parent.mod, nil
		}
	}
	return zero, core.ErrNoCurrentModule
}

// EnclosingFunctionCall returns the function call whose work the current
// client does: the nearest of the client and its ancestors that a function
// call created. A process that a call's code starts, a module entrypoint's
// included, does that call's work. A plan that is made again in place of a function
// does no call's: what its steps borrow or read is nothing to the call that
// the function was called by, which is told of the function's result.
func (srv *Server) EnclosingFunctionCall(ctx context.Context) (*core.FunctionCall, error) {
	if _, ok := core.ActiveModuleCallFromContext(ctx); ok {
		return nil, core.ErrNoCurrentFunctionCall
	}
	dagql.MarkAmbientRevision(ctx)
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.fnCall != nil {
		return client.fnCall, nil
	}
	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return nil, fmt.Errorf("resolve enclosing function call: %w", err)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		if ancestors[i].fnCall != nil {
			return ancestors[i].fnCall, nil
		}
	}
	return nil, core.ErrNoCurrentFunctionCall
}

// If the current client is coming from a function, return the function call metadata
func (srv *Server) CurrentFunctionCall(ctx context.Context) (*core.FunctionCall, error) {
	dagql.MarkAmbientRevision(ctx)
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.clientID == client.daggerSession.mainClientCallerID {
		return nil, fmt.Errorf("%w: main client caller has no current module", core.ErrNoCurrentModule)
	}
	if client.fnCall == nil {
		return nil, core.ErrNoCurrentFunctionCall
	}
	return client.fnCall, nil
}

// Return the modules being served to the current client
func (srv *Server) CurrentServedDeps(ctx context.Context) (*core.SchemaBuilder, error) {
	if active, ok := core.ActiveModuleCallFromContext(ctx); ok {
		return active.Deps(), nil
	}
	dagql.MarkAmbientRevision(ctx)
	client, err := srv.workspaceRuntimeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.servedMods, nil
}

// Return the modules the current client served beside its workspace's own,
// with -m or through the API, sorted by name. A module served only for its
// types, such as a dependency of a main module, isn't listed by artifact
// discovery and isn't returned.
func (srv *Server) CurrentClientModules(ctx context.Context) ([]core.WorkspaceClientModule, error) {
	client, err := srv.workspaceRuntimeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	client.stateMu.Lock()
	served := client.servedMods
	names := slices.Sorted(maps.Keys(client.clientModuleNames))
	client.stateMu.Unlock()
	if served == nil {
		return nil, nil
	}
	var mods []core.WorkspaceClientModule
	digests := new(dagql.HeldDigests)
	for _, name := range names {
		mod, ok := served.Lookup(name)
		if !ok || mod.ModuleResult().Self() == nil {
			continue
		}
		opts, _ := served.InstallOpts(name)
		if opts.SkipConstructor {
			continue
		}
		// The served module's own key is per client; its implementation's is
		// the same wherever the same module is loaded.
		dgst, err := core.ModuleCodeDigest(ctx, digests, mod.ModuleResult())
		if err != nil {
			return nil, fmt.Errorf("client module %s: %w", name, err)
		}
		mods = append(mods, core.WorkspaceClientModule{Name: name, Digest: dgst, Main: opts.Main})
	}
	return mods, nil
}

// noteClientModulesLocked records the modules served since before as ones
// the client served itself. client.stateMu must be held.
func (client *clientRuntime) noteClientModulesLocked(before *core.SchemaBuilder) {
	for _, mod := range client.servedMods.Mods() {
		if _, ok := before.Lookup(mod.Name()); ok {
			continue
		}
		if client.clientModuleNames == nil {
			client.clientModuleNames = make(map[string]struct{})
		}
		client.clientModuleNames[mod.Name()] = struct{}{}
	}
}

// The Client metadata of the main client caller (i.e. the one who created the
// session, typically the CLI invoked by the user)
func (srv *Server) MainClientCallerMetadata(ctx context.Context) (*engine.ClientMetadata, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	mainRecord, err := srv.clientRecordFromIDs(record.daggerSession.sessionID, record.daggerSession.mainClientCallerID)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve session main client: %w", err)
	}
	return record.daggerSession.clientMetadataSnapshot(mainRecord)
}

// The Client metadata of a specific client ID within the same session as the
// current client.
func (srv *Server) SpecificClientMetadata(ctx context.Context, clientID string) (*engine.ClientMetadata, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	requested, err := srv.clientRecordFromIDs(record.daggerSession.sessionID, clientID)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve session client: %w", err)
	}
	return record.daggerSession.clientMetadataSnapshot(requested)
}

// defaultAttachablesWait bounds how long a client's queries wait for its
// session attachables to register, except for those a nested exec's session
// helper registers: those waits last as long as the exec (see
// sessionAttachableManager.Expect).
const defaultAttachablesWait = 10 * time.Second

func (srv *Server) clientAttachableCaller(
	ctx context.Context,
	sessID, clientID string,
	ifAvailable bool,
) (engineutil.SessionCaller, error) {
	return srv.clientAttachableCallerWithin(ctx, sessID, clientID, ifAvailable, 0)
}

// clientAttachableCallerWithin is clientAttachableCaller with the wait for the
// attachables bounded by timeout (0 means only ctx bounds it).
func (srv *Server) clientAttachableCallerWithin(
	ctx context.Context,
	sessID, clientID string,
	ifAvailable bool,
	timeout time.Duration,
) (engineutil.SessionCaller, error) {
	record, err := srv.clientRecordFromIDs(sessID, clientID)
	if err != nil {
		return nil, err
	}
	// Filesystem operations reach this gateway directly, without passing through
	// resolveClientAttachableCaller. In-engine SDK clients never register
	// attachables, so reject them here too rather than waiting out the timeout.
	record.daggerSession.scopeMu.Lock()
	inertAttachables := record.inertAttachables
	attachablesClientID := record.attachablesClientID
	fromExecHelper := record.attachablesFromExecHelper
	record.daggerSession.scopeMu.Unlock()
	if inertAttachables {
		return nil, status.Error(codes.PermissionDenied, "SDK client access to host session attachables is denied")
	}
	if attachablesClientID == "" {
		attachablesClientID = record.clientID
	}
	if ifAvailable {
		caller, _ := record.daggerSession.attachables.Lookup(attachablesClientID)
		return caller, nil
	}
	ctx, cancel := record.daggerSession.attachables.waitContext(ctx, timeout, fromExecHelper)
	defer cancel()
	caller, err := record.daggerSession.attachables.Wait(ctx, attachablesClientID, fromExecHelper)
	if err != nil {
		return nil, err
	}
	if caller == nil {
		return nil, fmt.Errorf("session attachable caller for client %q was nil", clientID)
	}
	return caller, nil
}

func (srv *Server) SpecificClientAttachableConn(ctx context.Context, clientID string, opts core.SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, false, err
	}
	requested, err := srv.clientRecordFromIDs(record.daggerSession.sessionID, clientID)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get session attachable caller for client %q: %w", clientID, err)
	}
	wait := func(ctx context.Context, id string) (engineutil.SessionCaller, error) {
		caller, err := srv.clientAttachableCaller(ctx, record.daggerSession.sessionID, id, false)
		return caller, err
	}
	caller, ok, err := record.daggerSession.resolveClientAttachableCaller(ctx, requested, opts.IfAvailable, wait)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get session attachable caller for client %q: %w", clientID, err)
	}
	if !ok {
		return nil, false, nil
	}

	conn := caller.Conn()
	if conn == nil {
		return nil, false, fmt.Errorf("session attachable conn for client %q was nil", clientID)
	}
	return conn, true, nil
}

// SessionScopedContext returns a context that lives for the remainder of the
// current client's session: it is detached from the given context's
// cancellation and is canceled when the session begins closing.
func (srv *Server) SessionScopedContext(ctx context.Context) (context.Context, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return record.daggerSession.withClosingCancel(context.WithoutCancel(ctx)), nil
}

func (srv *Server) sessionMainClientConn(ctx context.Context, sess *daggerSession) (*grpc.ClientConn, error) {
	if sess == nil {
		return nil, errors.New("session is nil")
	}
	record, err := srv.clientRecordFromIDs(sess.sessionID, sess.mainClientCallerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get main client %q: %w", sess.mainClientCallerID, err)
	}
	caller, err := srv.clientAttachableCaller(ctx, sess.sessionID, record.clientID, false)
	if err != nil {
		return nil, fmt.Errorf("failed to get main client caller %q: %w", sess.mainClientCallerID, err)
	}
	if caller == nil {
		return nil, fmt.Errorf("main client caller %q was nil", sess.mainClientCallerID)
	}
	conn := caller.Conn()
	if conn == nil {
		return nil, fmt.Errorf("main client conn %q was nil", sess.mainClientCallerID)
	}
	return conn, nil
}

// The nearest ancestor client that is not a module (either a caller from the host like the CLI
// or a nested exec). Useful for figuring out where local sources should be resolved from through
// chains of dependency modules.
func (srv *Server) nonModuleParentClient(ctx context.Context) (*clientRuntime, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.mod.Self() == nil {
		// not a module client, return the current client
		return client, nil
	}
	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return nil, fmt.Errorf("resolve non-module parent ancestry: %w", err)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		parent := ancestors[i]
		if parent.mod.Self() == nil {
			// not a module client: match
			return parent, nil
		}
	}
	return nil, fmt.Errorf("no non-module parent found")
}

// The nearest ancestor client that is not a module (either a caller from the host like the CLI
// or a nested exec). Useful for figuring out where local sources should be resolved from through
// chains of dependency modules.
func (srv *Server) NonModuleParentClientMetadata(ctx context.Context) (*engine.ClientMetadata, error) {
	client, err := srv.nonModuleParentClient(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.clientMetadataSnapshot(client.clientRecord)
}

// The nearest non-module client above the module ModuleParent returns: the
// client whose host that module was loaded from. Unlike
// NonModuleParentClientMetadata, a nested exec under the module is skipped.
func (srv *Server) ModuleParentHostClientMetadata(ctx context.Context) (*engine.ClientMetadata, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return nil, fmt.Errorf("resolve module parent host ancestry: %w", err)
	}
	chain := append(slices.Clone(ancestors), client)
	// The module that a read plan is made again for is one that the client calls.
	_, foundModule := core.ActiveModuleCallFromContext(ctx)
	for i := len(chain) - 1; i >= 0; i-- {
		switch {
		case chain[i].mod.Self() != nil:
			foundModule = true
		case foundModule:
			return client.daggerSession.clientMetadataSnapshot(chain[i].clientRecord)
		}
	}
	if !foundModule {
		return nil, core.ErrNoCurrentModule
	}
	return nil, fmt.Errorf("no non-module parent found")
}

// The default deps of every user module (currently just core)
func (srv *Server) DefaultDeps(ctx context.Context) (*core.SchemaBuilder, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.defaultDeps.Clone(), nil
}

// SchemaBuilderMemo returns the current client's memo of schema builders by
// module set. Builders derived from DefaultDeps do not carry it, so a builder
// stored in a long-lived value (a decoded Module's Deps) cannot pin it.
func (srv *Server) SchemaBuilderMemo(ctx context.Context) (*core.SchemaBuilderMemo, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.schemaBuilderMemo, nil
}

// SessionSchemaBuilderMemo returns the current session's memo of module
// dependency schemas, or nil once the session is tearing down.
func (srv *Server) SessionSchemaBuilderMemo(ctx context.Context) (*core.SchemaBuilderMemo, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.schemaBuilderMemo.Load(), nil
}

func (srv *Server) TelemetrySeenKeyStore(ctx context.Context) (dagql.TelemetrySeenKeyStore, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return record.daggerSession, nil
}

// CallPayloadSeenKeyStore returns the claim store for call-payload telemetry
// (core/dag_call_telemetry.go), scoped to the current client's delivery route
// — the client and its ancestors, exactly the DBs PubSub fans its telemetry
// out to — rather than the whole session. Claims are per (digest, target), so
// a client attaching later still receives every frame on its own first walk.
func (srv *Server) CallPayloadSeenKeyStore(ctx context.Context) (dagql.CallPayloadSeenKeyStore, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	targets, err := record.daggerSession.telemetryDeliveryClientIDs(record)
	if err != nil {
		return nil, fmt.Errorf("resolve call payload delivery route: %w", err)
	}
	return &callPayloadDeliveryStore{
		session: record.daggerSession,
		targets: targets,
	}, nil
}

// callPayloadDeliveryStore is the producer's view of the session's per-target
// payload state, bound to one route.
type callPayloadDeliveryStore struct {
	session *daggerSession
	targets []string
}

var _ dagql.CallPayloadClosureStore = (*callPayloadDeliveryStore)(nil)

func (s *callPayloadDeliveryStore) ClaimCallPayload(digest string) bool {
	return len(s.session.claimCallPayload(digest, s.targets)) > 0
}

func (s *callPayloadDeliveryStore) ClaimCallPayloadRoot(digest string) (claimed, repair bool) {
	sess := s.session
	if digest == "" || len(s.targets) == 0 {
		return false, false
	}
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		return false, false
	}
	// claimCallPayload's loop, without collecting the claimed targets.
	states := sess.callPayloadStates(digest, true)
	for _, target := range s.targets {
		if states[target] == callPayloadUnclaimed {
			states[target] = callPayloadClaimed
			sess.recoverCallPayloadLocked(digest, target)
			claimed = true
		}
	}
	if claimed || sess.callPayloadLostCount == 0 {
		return claimed, false
	}
	return false, sess.startCallPayloadRepairLocked(digest, s.targets)
}

func (s *callPayloadDeliveryStore) CallPayloadReleaseEpoch() uint64 {
	s.session.callPayloadMu.Lock()
	defer s.session.callPayloadMu.Unlock()
	return s.session.callPayloadEpoch
}

func (s *callPayloadDeliveryStore) CallPayloadClosureCovered(digest string) bool {
	s.session.callPayloadMu.Lock()
	defer s.session.callPayloadMu.Unlock()
	return s.session.callPayloadsRetired || coversTargets(s.session.callPayloadCovered[digest], s.targets)
}

// frameState reports whether every target's store has the frame, and whether
// an export is writing it to one of them.
func (s *callPayloadDeliveryStore) frameState(digest string) (delivered, writing bool) {
	s.session.callPayloadMu.Lock()
	defer s.session.callPayloadMu.Unlock()
	states := s.session.callPayloadTargets[digest]
	delivered = true
	for _, target := range s.targets {
		delivered = delivered && states[target] == callPayloadDelivered
		writing = writing || states[target] == callPayloadWriting
	}
	return delivered, writing
}

func (s *callPayloadDeliveryStore) ClaimCallPayloadForRepair(digest string) (claimed, refused bool) {
	targets, refused := s.session.claimCallPayloadForRepair(digest, s.targets)
	return len(targets) > 0, refused
}

// startCallPayloadRepairLocked decides whether a call whose root is already
// claimed must walk its closure for a lost payload, and if so counts that
// walk as started. Requires callPayloadMu.
func (sess *daggerSession) startCallPayloadRepairLocked(root string, targets []string) bool {
	if sess.callPayloadLostCount == 0 {
		return false
	}
	lost := false
	for _, target := range targets {
		if sess.callPayloadLostTargets[target] > 0 {
			lost = true
			break
		}
	}
	// A root covered since the loss had its whole closure claimed after the
	// release that preceded it, so nothing it reaches is still lost.
	if !lost || coversTargets(sess.callPayloadCovered[root], targets) {
		return false
	}
	repaired := sess.callPayloadRepaired[root]
	if coversTargets(repaired, targets) {
		return false
	}
	if repaired == nil {
		if sess.callPayloadRepaired == nil {
			sess.callPayloadRepaired = map[string]map[string]struct{}{}
		}
		repaired = make(map[string]struct{}, len(targets))
		sess.callPayloadRepaired[root] = repaired
	}
	for _, target := range targets {
		repaired[target] = struct{}{}
	}
	return true
}

// coversTargets reports whether set holds every target.
func coversTargets(set map[string]struct{}, targets []string) bool {
	if len(set) == 0 {
		return false
	}
	for _, target := range targets {
		if _, ok := set[target]; !ok {
			return false
		}
	}
	return true
}

func (s *callPayloadDeliveryStore) CoverCallPayloadClosures(digests []string, epoch uint64) bool {
	sess := s.session
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		// The walk has nothing left to claim over again.
		return true
	}
	if epoch != sess.callPayloadEpoch {
		return false
	}
	if sess.callPayloadCovered == nil {
		sess.callPayloadCovered = map[string]map[string]struct{}{}
	}
	for _, digest := range digests {
		covered := sess.callPayloadCovered[digest]
		if covered == nil {
			covered = make(map[string]struct{}, len(s.targets))
			sess.callPayloadCovered[digest] = covered
		}
		for _, target := range s.targets {
			covered[target] = struct{}{}
		}
	}
	return true
}

// callPayloadState is one (digest, target) pair's position in the payload
// pipeline. The producer claims a target before doing any recipe work and
// then hands the frame to exactly one carrier: its recording span (the
// dagger.io/dag.call attribute, on the protected call span lane) or a payload
// log record. That carrier's session exporter takes the claim exclusively for
// the duration of a DB write and then settles it, so overlapping deliveries
// of the same digest (sibling routes sharing an ancestor, a retried batch
// racing a fresh walk, a span and a log for the same frame) never write the
// same payload twice and a failed write never leaves a target stuck.
type callPayloadState uint8

const (
	// callPayloadUnclaimed: no producer has claimed the target, or its last
	// write failed. The failed span or record may still be queued for retry,
	// but a fresh walk is free to emit the frame again; the exporters dedupe
	// either way.
	callPayloadUnclaimed callPayloadState = iota
	// callPayloadClaimed: a producer claimed the target and its span or
	// record is queued for export.
	callPayloadClaimed
	// callPayloadWriting: a session exporter owns the target while it writes.
	callPayloadWriting
	// callPayloadDelivered: the target's DB has appended the payload, on a
	// call span or a payload log record.
	callPayloadDelivered
)

func (sess *daggerSession) callPayloadStates(digest string, create bool) map[string]callPayloadState {
	states := sess.callPayloadTargets[digest]
	if states == nil && create {
		if sess.callPayloadTargets == nil {
			sess.callPayloadTargets = map[string]map[string]callPayloadState{}
		}
		states = map[string]callPayloadState{}
		sess.callPayloadTargets[digest] = states
	}
	return states
}

// claimCallPayload moves every unclaimed target on the route to claimed and
// returns them, in route order. Observing and claiming the whole missing
// subset is one critical section, so concurrent overlapping routes assign each
// target to exactly one claimant.
func (sess *daggerSession) claimCallPayload(digest string, targets []string) []string {
	if digest == "" || len(targets) == 0 {
		return nil
	}
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		return nil
	}

	states := sess.callPayloadStates(digest, true)
	claimed := make([]string, 0, len(targets))
	for _, target := range targets {
		if states[target] == callPayloadUnclaimed {
			states[target] = callPayloadClaimed
			claimed = append(claimed, target)
			sess.recoverCallPayloadLocked(digest, target)
		}
	}
	return claimed
}

// callPayloadKey names one target's copy of one call payload.
type callPayloadKey struct {
	digest, target string
}

// callPayloadLoss is a lost pair's repair state (see callPayloadLost).
type callPayloadLoss uint8

const (
	// callPayloadLossPending: lost, and nothing has claimed it since.
	callPayloadLossPending callPayloadLoss = iota + 1
	// callPayloadLossRepaired: a repair walk claimed it, so repair walks
	// leave it alone from now on, whatever becomes of that copy.
	callPayloadLossRepaired
)

// claimCallPayloadForRepair is claimCallPayload for a repair walk: it claims
// only the targets with a pending loss, marking each repaired, and reports
// refused if it left any other target unclaimed. Those are either retried by
// their own export (a failure that was not final) or already had their repair
// copy.
func (sess *daggerSession) claimCallPayloadForRepair(digest string, targets []string) (claimed []string, refused bool) {
	if digest == "" || len(targets) == 0 {
		return nil, false
	}
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		return nil, false
	}

	states := sess.callPayloadStates(digest, true)
	claimed = make([]string, 0, len(targets))
	for _, target := range targets {
		if states[target] != callPayloadUnclaimed {
			continue
		}
		key := callPayloadKey{digest, target}
		if sess.callPayloadLost[key] != callPayloadLossPending {
			refused = true
			continue
		}
		sess.settleCallPayloadLossLocked(key)
		sess.callPayloadLost[key] = callPayloadLossRepaired
		states[target] = callPayloadClaimed
		claimed = append(claimed, target)
	}
	return claimed, refused
}

// loseCallPayloadLocked records that the final export attempt for a target
// failed (see callPayloadLost). Requires callPayloadMu.
func (sess *daggerSession) loseCallPayloadLocked(digest, target string) {
	if strings.HasPrefix(digest, controlPayloadKeyPrefix) {
		// No recipe walk can emit a control record again.
		return
	}
	key := callPayloadKey{digest, target}
	if sess.callPayloadLost[key] != 0 {
		// Its one repair copy is spent.
		return
	}
	if sess.callPayloadLost == nil {
		sess.callPayloadLost = map[callPayloadKey]callPayloadLoss{}
		sess.callPayloadLostTargets = map[string]int{}
	}
	sess.callPayloadLost[key] = callPayloadLossPending
	sess.callPayloadLostTargets[target]++
	sess.callPayloadLostCount++
	// Every root may reach the lost payload, including those already
	// repaired.
	sess.callPayloadRepaired = nil
}

// recoverCallPayloadLocked forgets a pending loss once a producer claims the
// target again or an exporter takes it, outside a repair walk: that copy is
// no repair, so a later loss is repairable again. Requires callPayloadMu.
func (sess *daggerSession) recoverCallPayloadLocked(digest, target string) {
	if sess.callPayloadLostCount == 0 {
		return
	}
	key := callPayloadKey{digest, target}
	if sess.callPayloadLost[key] != callPayloadLossPending {
		return
	}
	sess.settleCallPayloadLossLocked(key)
	delete(sess.callPayloadLost, key)
}

// settleCallPayloadLossLocked takes a pending loss off the counts. Requires
// callPayloadMu.
func (sess *daggerSession) settleCallPayloadLossLocked(key callPayloadKey) {
	if sess.callPayloadLostTargets[key.target]--; sess.callPayloadLostTargets[key.target] == 0 {
		delete(sess.callPayloadLostTargets, key.target)
	}
	if sess.callPayloadLostCount--; sess.callPayloadLostCount == 0 {
		// Nothing left to repair: no replay asks again until the next loss.
		sess.callPayloadRepaired = nil
	}
}

// takeCallPayloadForWrite gives the caller exclusive ownership of every route
// target that still needs the digest and is not already being written by
// another export, returning them in route order. Each returned target must be
// settled afterwards: delivered on success, released on failure.
func (sess *daggerSession) takeCallPayloadForWrite(digest string, targets []string) []string {
	if digest == "" || len(targets) == 0 {
		return nil
	}
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		return nil
	}

	states := sess.callPayloadStates(digest, true)
	taken := make([]string, 0, len(targets))
	for _, target := range targets {
		switch states[target] {
		case callPayloadUnclaimed, callPayloadClaimed:
			states[target] = callPayloadWriting
			taken = append(taken, target)
			sess.recoverCallPayloadLocked(digest, target)
		case callPayloadWriting, callPayloadDelivered:
			// Another export owns it, or it is already there.
		}
	}
	return taken
}

// settleCallPayload records the outcome of a delivery attempt. delivered
// marks each target done for good. Otherwise the targets are released so the
// span's or record's retry can deliver them — or, when final reports that the
// protected processor gives up on it, a later closure walk that reaches the
// frame: the loss makes replays of already claimed roots walk again (see
// callPayloadLost).
func (sess *daggerSession) settleCallPayload(digest string, targets []string, delivered, final bool) {
	if digest == "" || len(targets) == 0 {
		return
	}
	sess.callPayloadMu.Lock()
	defer sess.callPayloadMu.Unlock()
	if sess.callPayloadsRetired {
		return
	}

	states := sess.callPayloadStates(digest, true)
	for _, target := range targets {
		switch {
		case delivered:
			states[target] = callPayloadDelivered
		case states[target] == callPayloadWriting:
			delete(states, target)
			// Any covered closure may contain this frame, and a walk that
			// stops at a covered digest would never reach it again.
			sess.callPayloadCovered = nil
			sess.callPayloadEpoch++
			if final {
				sess.loseCallPayloadLocked(digest, target)
			}
		}
	}
}

// The DagQL server for the current client's session
func (srv *Server) Server(ctx context.Context) (*dagql.Server, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.dag, nil
}

// Mix in this http endpoint+handler to the current client's session
func (srv *Server) MuxEndpoint(ctx context.Context, path string, handler http.Handler) error {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return err
	}
	client.daggerSession.endpointMu.Lock()
	defer client.daggerSession.endpointMu.Unlock()
	client.daggerSession.endpoints[path] = handler
	return nil
}

// The auth provider for the current client
func (srv *Server) Auth(ctx context.Context) (*auth.RegistryAuthProvider, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.authProvider, nil
}

// The session-owned engine utility gateway for the current executable scope.
func (srv *Server) Engine(ctx context.Context) (*engineutil.Client, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.daggerSession.engineUtilClient == nil {
		return nil, errors.New("session engine gateway not initialized")
	}
	return client.daggerSession.engineUtilClient, nil
}

func (srv *Server) RegistryResolver(ctx context.Context) (*serverresolver.Resolver, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.daggerSession.resolver == nil {
		return nil, errors.New("session registry resolver not initialized")
	}
	return client.daggerSession.resolver, nil
}

// The services for the current client's session
func (srv *Server) Services(ctx context.Context) (*core.Services, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.services, nil
}

// The agent runtimes for the current client's session
func (srv *Server) Agents(ctx context.Context) (*core.AgentRuntimes, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.agents, nil
}

// The live MCP sessions for the current client's session
func (srv *Server) MCPSessions(ctx context.Context) (*core.MCPSessions, error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return client.daggerSession.mcpSessions, nil
}

// The default platform for the engine as a whole
func (srv *Server) Platform() core.Platform {
	return core.Platform(srv.defaultPlatform)
}

// The content store for the engine as a whole
func (srv *Server) OCIStore() content.Store {
	return srv.contentStore
}

// The dns configuration for the engine as a whole
func (srv *Server) DNS() *oci.DNSConfig {
	return srv.dns
}

// The lease manager for the engine as a whole
func (srv *Server) LeaseManager() *bkcache.LeaseManager {
	return srv.leaseManager
}

// A shared engine-wide salt used when creating cache keys for secrets based on their plaintext
func (srv *Server) SecretSalt() []byte {
	return srv.secretSalt
}

// FlushSessionTracesAndLogs stores the session's spans and logs recorded so
// far, as core.Server documents. It flushes no client's metrics.
func (srv *Server) FlushSessionTracesAndLogs(ctx context.Context) error {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return err
	}
	return record.daggerSession.FlushTracesAndLogs(ctx, "FlushSessionTracesAndLogs API")
}

func (srv *Server) ClientTelemetry(ctx context.Context, sessID, clientID string) (*clientdb.DB, error) {
	record, err := srv.clientRecordFromIDs(sessID, clientID)
	if err != nil {
		return nil, err
	}
	// Flush the one session-owned telemetry pipeline before captureLogs walks the
	// requested DB.
	if err := record.daggerSession.FlushTelemetry(ctx, "ClientTelemetry API"); err != nil {
		return nil, fmt.Errorf("flush telemetry: %w", err)
	}
	return record.TelemetryDB(ctx)
}

// Related artifacts share a cloud session and its module call cache.
func (srv *Server) SharedCloudArtifactClient(ctx context.Context, scope string) (*engineclient.Client, error) {
	parent, err := srv.nonModuleParentClient(ctx)
	if err != nil {
		return nil, err
	}
	client, _, err := parent.cloudArtifactConnect.Do(ctx, scope, func(ctx context.Context) (*engineclient.Client, error) {
		parent.cloudArtifactMu.Lock()
		cached, closed := parent.cloudArtifactClients[scope], parent.cloudArtifactClosed
		var llmState *cloudLLMConfigState
		if cached != nil && !closed {
			if parent.cloudArtifactLLMConfigs == nil {
				parent.cloudArtifactLLMConfigs = make(map[string]*cloudLLMConfigState)
			}
			llmState = parent.cloudArtifactLLMConfigs[scope]
			if llmState == nil {
				llmState = &cloudLLMConfigState{}
				parent.cloudArtifactLLMConfigs[scope] = llmState
			}
		}
		parent.cloudArtifactMu.Unlock()
		if closed {
			return nil, fmt.Errorf("cloud artifact clients are closed")
		}
		if cached != nil {
			if err := llmState.sync(ctx, parent.daggerSession, parent.clientRecord, cached); err != nil {
				return nil, fmt.Errorf("refresh cloud LLM configuration: %w", err)
			}
			return cached, nil
		}
		// Setup can outlive its first caller. Retain the parent until it ends.
		clientScope, err := parent.daggerSession.acquireRootClientScope(parent, engine.ClientLeaseSharedWork, "cloud-artifacts/"+scope)
		if err != nil {
			return nil, err
		}
		defer clientScope.Lease().Release()
		ctx, err = engine.ContextWithClientScope(ctx, clientScope)
		if err != nil {
			return nil, err
		}
		llmState = &cloudLLMConfigState{}
		client, remote, err := srv.cloudEngineClient(ctx, "", "checks", nil, llmState)
		if err != nil {
			return nil, err
		}
		if !remote {
			return nil, fmt.Errorf("cloud execution is unavailable")
		}
		parent.cloudArtifactMu.Lock()
		cached, closed = parent.cloudArtifactClients[scope], parent.cloudArtifactClosed
		if !closed && cached == nil {
			if parent.cloudArtifactClients == nil {
				parent.cloudArtifactClients = make(map[string]*engineclient.Client)
			}
			parent.cloudArtifactClients[scope] = client
			if parent.cloudArtifactLLMConfigs == nil {
				parent.cloudArtifactLLMConfigs = make(map[string]*cloudLLMConfigState)
			}
			parent.cloudArtifactLLMConfigs[scope] = llmState
		}
		parent.cloudArtifactMu.Unlock()
		if closed || cached != nil {
			closeErr := client.Close()
			if closed {
				return nil, errors.Join(fmt.Errorf("cloud artifact clients are closed"), closeErr)
			}
			return cached, closeErr
		}
		return client, nil
	})
	return client, err
}

// Return a cloud client whose session attachables proxy to the calling client.
func (srv *Server) CloudEngineClient(
	ctx context.Context,
	module string,
	function string,
	execCmd []string,
) (*engineclient.Client, bool, error) {
	return srv.cloudEngineClient(ctx, module, function, execCmd, &cloudLLMConfigState{})
}

func (srv *Server) cloudEngineClient(
	ctx context.Context,
	module string,
	function string,
	execCmd []string,
	llmState *cloudLLMConfigState,
) (*engineclient.Client, bool, error) {
	parentClient, err := srv.nonModuleParentClient(ctx)
	if err != nil {
		return nil, false, err
	}
	parentCallerCtx := engine.ContextWithClientMetadata(ctx, parentClient.clientMetadata)
	parentSession, err := parentClient.daggerSession.engineUtilClient.GetSessionCaller(parentCallerCtx)
	if err != nil {
		return nil, false, err
	}

	// TODO: cloud support for "run on yourself", return (nil, false, nil) in that case

	runnerHost := engine.DefaultCloudRunnerHost
	// Integration tests connect two copies of the dev engine.
	if testHost := os.Getenv("_DAGGER_TESTS_CLOUD_RUNNER_HOST"); testHost != "" {
		runnerHost = testHost
	}

	llmConfig := llmState.bootstrap(parentClient.daggerSession, parentClient.clientRecord)
	params := engineclient.Params{
		RunnerHost:     runnerHost,
		Workspace:      parentClient.clientMetadata.Workspace,
		WorkspaceEnv:   parentClient.clientMetadata.WorkspaceEnv,
		UserConfigPath: parentClient.clientMetadata.UserConfigPath,
		LLMConfig:      llmConfig,
		ExtraModules:   parentClient.clientMetadata.ExtraModules,
		// Artifact queries load their own selected modules.
		SkipWorkspaceModules: true,

		Module:   module,
		Function: function,
		ExecCmd:  execCmd,

		CloudAuth: parentClient.clientMetadata.CloudAuth,

		// FIXME: for now, disable recursive scale out to prevent any
		// surprise "fork-bomb" scenarios. Eventually this should be
		// permitted.
		EnableCloudScaleOut: false,
	}
	parentClient.daggerSession.scaleOutTelemetryParams(parentClient, &params)

	engineClient, err := engineclient.ConnectEngineToEngine(ctx, engineclient.EngineToEngineParams{
		Params:            params,
		CallerSessionConn: parentSession.Conn(),
		Labels:            enginetel.NewLabels(parentClient.clientMetadata.Labels, nil, nil),
		StableClientID:    parentClient.clientMetadata.ClientStableID,
	})
	if err != nil {
		return nil, false, err
	}

	return engineClient, true, nil
}

// A mount namespace guaranteed to not have any mounts created by engine operations.
// Should be used when creating goroutines/processes that unshare a mount namespace,
// otherwise those unshared mnt namespaces may inherit mounts from engine operations
// and leak them.
func (srv *Server) CleanMountNS() *os.File {
	return srv.cleanMntNS
}

// GitConfiner runs Git commands on a client's directory in a view of the
// directory only.
func (srv *Server) GitConfiner() gitutil.Confiner {
	return srv.gitLauncher
}

func (srv *Server) EngineVolumeState() core.EngineVolumeState {
	return core.EngineVolumeState{
		RootDir:                    srv.rootDir,
		RecursiveReadOnlySupported: srv.recursiveReadOnlyMounts,
	}
}

type httpError struct {
	error
	code int
}

func httpErr(err error, code int) httpError {
	return httpError{err, code}
}

func (e httpError) WriteTo(w http.ResponseWriter) {
	http.Error(w, e.Error(), e.code)
}

// hijackedError is an error returned by a handler after it hijacked the
// connection, which can no longer carry an HTTP error response.
type hijackedError struct {
	error
}

func (e hijackedError) Unwrap() error { return e.error }

type gqlError struct {
	error
	httpCode int
}

func gqlErr(err error, httpCode int) gqlError {
	return gqlError{err, httpCode}
}

func (e gqlError) WriteTo(w http.ResponseWriter) {
	gqlerr := &gqlerror.Error{
		Err:     e.error,
		Message: e.Error(),
	}
	res := graphql.Response{
		Errors: gqlerror.List{gqlerr},
	}
	bytes, err := json.Marshal(res)
	if err != nil {
		panic(err)
	}
	// Not http.Error, which labels the body text/plain: GraphQL clients
	// such as graphql-request only parse a body labelled JSON.
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(e.httpCode)
	w.Write(bytes)
}

// httpHandlerFunc lets you write an http handler that just returns an error, which will be
// turned into a 500 http response if non-nil, or a specific code if the error is of type httpError.
// It also accepts a generic extra argument that will be passed to the handler function to support
// providing any extra already initialized state.
func httpHandlerFunc[T any](fn func(http.ResponseWriter, *http.Request, T) error, t T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := fn(w, r, t)
		if err == nil {
			return
		}

		bklog.G(r.Context()).
			WithField("method", r.Method).
			WithField("path", r.URL.Path).
			WithError(err).Error("failed to serve request")

		// A hijacked connection can't carry an HTTP error response. Don't probe
		// for one with w.Write(nil): that commits a 200 status, so the error
		// below would go out as a 200 instead of its status code.
		var hijacked hijackedError
		var httpErr httpError
		var gqlErr gqlError
		switch {
		case errors.As(err, &hijacked):
			return
		case errors.As(err, &httpErr):
			httpErr.WriteTo(w)
		case errors.As(err, &gqlErr):
			gqlErr.WriteTo(w)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}
