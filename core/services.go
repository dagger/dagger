package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	gwpb "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/network"
	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

const (
	// DetachGracePeriod is an arbitrary amount of time between when a service is
	// no longer actively used and before it is detached. This is to avoid repeated
	// stopping and re-starting of the same service in rapid succession.
	DetachGracePeriod = 10 * time.Second

	// TerminateGracePeriod is an arbitrary amount of time between when a service is
	// sent a graceful stop (SIGTERM) and when it is sent an immediate stop (SIGKILL).
	TerminateGracePeriod = 10 * time.Second

	// MaxExitedServicesPerSession bounds the exited-service tombstones retained
	// per session; beyond it the oldest tombstones are dropped.
	MaxExitedServicesPerSession = 100
)

// Services manages the lifecycle of services, ensuring the same service only
// runs once per client.
type Services struct {
	starting map[ServiceKey]*startingService
	running  map[ServiceKey]*RunningService
	bindings map[ServiceKey]int
	// exited retains tombstones for services that ran and have since exited,
	// keyed by session ID. They keep a session's exited services listable
	// (e.g. by the ListServices builtin) so their telemetry handles stay
	// usable after a crash; entries are dropped when the session's services
	// are stopped, and capped at MaxExitedServicesPerSession.
	exited map[string][]*ExitedService
	l      sync.Mutex
}

type startingService struct {
	running *RunningService

	ctx    context.Context
	cancel context.CancelCauseFunc

	done chan struct{}
	err  error

	// profOpID is the wcprof op for this service start, when profiling is
	// enabled. Waiters record wait events against it.
	profOpID uint64

	// otelStartSpanCtx is the OTel service.start span for this start — the OTel
	// analog of profOpID. Minted under ss.l before this startingService is
	// published to ss.starting (target-before-primitive) so every installer that
	// blocks on the start has a valid wait target. Zero when OTel telemetry was not
	// active at start time; a recording joiner then emits a gate-observable
	// targetless wait (the cross-session case, where a recording caller joins a
	// start begun by an untraced session), exactly
	// as for call_exec/lazy. No per-attempt reset is needed (unlike lazy): each
	// start gets a fresh startingService, deleted from ss.starting when it
	// completes, so a joiner never reads a stale target.
	otelStartSpanCtx trace.SpanContext
}

// RunningService represents a service that is actively running.
type RunningService struct {
	moduleSocket *Socket

	// Key is the unique identifier for the service.
	Key ServiceKey

	// Host is the hostname used to reach the service.
	Host string

	// Endpoint name to the registered DNS name of its separate IP-level backend.
	endpointFQDNs map[string]string

	// Ports lists the ports bound by the service.
	//
	// For a Container service, this is simply the list of exposed ports.
	//
	// For a TunnelService, this lists the configured port forwards with any
	// empty or 0 frontend ports resolved to their randomly selected host port.
	//
	// For a HostService, this lists the configured port forwards with any empty
	// or 0 frontend ports set to the same as the backend port.
	Ports []Port

	// Stop attempts to stop the service. It is normally called after all clients
	// have detached, but may also be called manually by the user. It may be
	// invoked concurrently, including with force=true to escalate an in-flight
	// graceful stop.
	Stop func(ctx context.Context, force bool) error

	// Wait blocks until the service has exited or the provided context is canceled.
	Wait func(ctx context.Context) error

	// Exec runs a command in the service. It is only supported for services
	// with a backing container.
	Exec func(ctx context.Context, cmd []string, env []string, io *ServiceIO) error

	// The runc container ID, if any
	ContainerID string

	// EndpointAddrs is the address of each endpoint of a host tunnel, by
	// endpoint name.
	EndpointAddrs map[string]string

	refsMu                sync.Mutex
	refs                  []bkcache.Ref
	resourceSnapshotCache bkcache.SnapshotManager
	resourceLeaseID       string
	clientScopeLease      *engine.ClientLifecycleLease

	workspaceMu sync.Mutex

	dependencyExitPropagationMu         sync.Mutex
	dependencyExitPropagationSuppressed int
	dependencyExitPropagationChanged    chan struct{}

	// originSpanContexts are the API spans that returned/own this service in the
	// current session, recorded as install spans by the dagql cache. They are
	// merged as the already-running service is reused so its service exec span
	// can link back to every installing API span, not just the first starter.
	originMu           sync.Mutex
	originSpanContexts []trace.SpanContext
	serviceSpan        trace.Span
	serviceSpanLinked  map[string]struct{}
	// errorOrigin is the deterministic primary origin used as a fallback for
	// service-exit errors when a more specific binding origin is unavailable.
	errorOrigin trace.SpanContext

	manager *Services

	// stoppers counts the stops in flight that own stopping this service: a
	// Detach's graceful stop and each explicit stop. A graceful stop that joins
	// one already in flight is not counted. Guarded by manager.l.
	stoppers int

	releaseOnce sync.Once
}

// ServiceKey is a unique identifier for a service.
type ServiceRuntimeKind string

const (
	ServiceRuntimeShared      ServiceRuntimeKind = "shared"
	ServiceRuntimeInteractive ServiceRuntimeKind = "interactive"
)

type ServiceKey struct {
	Digest     digest.Digest
	SessionID  string
	ClientID   string
	Kind       ServiceRuntimeKind
	InstanceID string
}

// NewServices returns a new Services.
func NewServices() *Services {
	return &Services{
		starting: map[ServiceKey]*startingService{},
		running:  map[ServiceKey]*RunningService{},
		bindings: map[ServiceKey]int{},
		exited:   map[string][]*ExitedService{},
	}
}

// ExitedService is a tombstone for a service that ran and has since exited.
// It snapshots the listing-relevant state of the RunningService at the moment
// the registry observed its exit — hostname, ports, and telemetry span
// contexts — so the service stays discoverable and its logs stay reachable
// after a crash, when they matter most.
type ExitedService struct {
	// Key is the unique identifier the service ran under.
	Key ServiceKey

	// Host is the hostname the service was reachable at.
	Host string

	// Ports lists the ports the service had bound while running.
	Ports []Port

	// ExitedAt records when the registry observed the exit.
	ExitedAt time.Time

	// ExitErr is the error the service's Wait returned, if any. Nil means
	// the runtime reported a clean exit.
	ExitErr error

	// ExitCode is the exit code carried by ExitErr when one was cheaply
	// available, or -1 when unknown.
	ExitCode int

	serviceSpanCtx  trace.SpanContext
	installSpanCtxs []trace.SpanContext
}

// ServiceSpanContext returns the span context the service's long-lived exec
// span had at exit time, mirroring RunningService.ServiceSpanContext.
func (svc *ExitedService) ServiceSpanContext() trace.SpanContext {
	if svc == nil {
		return trace.SpanContext{}
	}
	return svc.serviceSpanCtx
}

// InstallSpanContexts returns the span contexts of the API spans that
// returned/owned this service, mirroring RunningService.InstallSpanContexts.
func (svc *ExitedService) InstallSpanContexts() []trace.SpanContext {
	if svc == nil {
		return nil
	}
	return slices.Clone(svc.installSpanCtxs)
}

// exitTombstone snapshots svc for the exited-services listing, capturing
// whatever exit information waitErr cheaply carries.
func (svc *RunningService) exitTombstone(waitErr error) *ExitedService {
	exited := &ExitedService{
		Key:             svc.Key,
		Host:            svc.Host,
		Ports:           slices.Clone(svc.Ports),
		ExitedAt:        time.Now(),
		ExitErr:         waitErr,
		ExitCode:        -1,
		serviceSpanCtx:  svc.ServiceSpanContext(),
		installSpanCtxs: svc.originSpanContextsSnapshot(),
	}
	var execErr *ExecError
	var gwErr *gwpb.ExitError
	switch {
	case stderrors.As(waitErr, &execErr):
		exited.ExitCode = execErr.ExitCode
	case stderrors.As(waitErr, &gwErr):
		exited.ExitCode = int(gwErr.ExitCode)
	}
	return exited
}

func compareSpanContexts(a, b trace.SpanContext) int {
	aTraceID := a.TraceID()
	bTraceID := b.TraceID()
	if cmp := bytes.Compare(aTraceID[:], bTraceID[:]); cmp != 0 {
		return cmp
	}
	aSpanID := a.SpanID()
	bSpanID := b.SpanID()
	return bytes.Compare(aSpanID[:], bSpanID[:])
}

func spanContextKey(ctx trace.SpanContext) string {
	return ctx.TraceID().String() + "/" + ctx.SpanID().String()
}

func normalizeSpanContexts(spans []trace.SpanContext) []trace.SpanContext {
	if len(spans) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(spans))
	out := make([]trace.SpanContext, 0, len(spans))
	for _, spanCtx := range spans {
		if !spanCtx.IsValid() {
			continue
		}
		key := spanContextKey(spanCtx)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, spanCtx)
	}
	slices.SortFunc(out, compareSpanContexts)
	return out
}

func serviceOriginLink(originCtx trace.SpanContext) trace.Link {
	return trace.Link{
		SpanContext: originCtx,
		Attributes: []attribute.KeyValue{
			attribute.String(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause),
		},
	}
}

// beginOTelServiceStart mints the OTel service.start span — the
// self-time-bearing op for a service start + health check, the OTel analog of
// native's OpKindServiceStart op. It scopes the *start* window only; the
// long-lived `exec <args>` service span (service.go) stays a passthrough
// availability marker whose own self-time is just the modest setup gap (its
// child exec.run absorbs the daemon's idle run), so the idle daemon does not
// rank. Marked ui.passthrough so dagui keeps showing that service span, not this
// internal one. Gated only on telemetry being active, independent of wcprof, so
// the OTel source is reconstructable from a Cloud trace alone.
func beginOTelServiceStart(ctx context.Context, ident string) (context.Context, trace.Span) {
	prev := trace.SpanContextFromContext(ctx)
	startCtx, span := Tracer(ctx).Start(ctx, "service.start",
		telemetry.Passthrough(),
		trace.WithAttributes(
			attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindServiceStart.String()),
			attribute.String(telemetry.DagDigestAttr, ident),
		),
	)
	return dagql.MarkProfilingSpan(startCtx, prev), span
}

// endOTelServiceStart ends the service.start span (nil-safe), charging any start
// error as its status — mirroring native's profOp.End at each start exit. Via
// dagql.EndProfSpan, never telemetry.EndWithCause: stamping this unrendered
// passthrough span as the error's origin would preempt the install spans'
// origin tracking (trackServiceOrigin) with a span no frontend shows.
func endOTelServiceStart(span trace.Span, errPtr *error) {
	dagql.EndProfSpan(span, errPtr)
}

func (svc *RunningService) addOriginSpanContexts(origins []trace.SpanContext) {
	if svc == nil || len(origins) == 0 {
		return
	}
	origins = normalizeSpanContexts(origins)
	if len(origins) == 0 {
		return
	}

	var linkNow []trace.SpanContext
	svc.originMu.Lock()
	known := make(map[string]struct{}, len(svc.originSpanContexts))
	for _, originCtx := range svc.originSpanContexts {
		known[spanContextKey(originCtx)] = struct{}{}
	}
	for _, originCtx := range origins {
		key := spanContextKey(originCtx)
		if _, ok := known[key]; ok {
			continue
		}
		known[key] = struct{}{}
		svc.originSpanContexts = append(svc.originSpanContexts, originCtx)
		if svc.serviceSpan != nil {
			if svc.serviceSpanLinked == nil {
				svc.serviceSpanLinked = make(map[string]struct{})
			}
			if _, linked := svc.serviceSpanLinked[key]; !linked {
				svc.serviceSpanLinked[key] = struct{}{}
				linkNow = append(linkNow, originCtx)
			}
		}
	}
	slices.SortFunc(svc.originSpanContexts, compareSpanContexts)
	if originCtx := firstValidSpanContext(svc.originSpanContexts); originCtx.IsValid() {
		svc.errorOrigin = originCtx
	}
	span := svc.serviceSpan
	svc.originMu.Unlock()

	if span == nil {
		return
	}
	for _, originCtx := range linkNow {
		span.AddLink(serviceOriginLink(originCtx))
	}
}

func (svc *RunningService) originSpanContextsSnapshot() []trace.SpanContext {
	if svc == nil {
		return nil
	}
	svc.originMu.Lock()
	defer svc.originMu.Unlock()
	return slices.Clone(svc.originSpanContexts)
}

// ServiceSpanContext returns the span context of the service's long-lived
// exec span — the span whose subtree carries the service's stdout/stderr —
// or an invalid SpanContext when the runtime did not record one (e.g.
// tunnels, or a start that predates telemetry).
func (svc *RunningService) ServiceSpanContext() trace.SpanContext {
	if svc == nil {
		return trace.SpanContext{}
	}
	svc.originMu.Lock()
	defer svc.originMu.Unlock()
	if svc.serviceSpan == nil {
		return trace.SpanContext{}
	}
	return svc.serviceSpan.SpanContext()
}

// InstallSpanContexts returns the span contexts of the API spans that
// returned/own this service in the current session (e.g. Container.asService)
// — the spans a UI attributes the service to, and valid roots for reading the
// service's logs beneath.
func (svc *RunningService) InstallSpanContexts() []trace.SpanContext {
	return svc.originSpanContextsSnapshot()
}

// RunningServices returns a snapshot of the currently running services for
// the given session, or for every session when sessionID is empty. The
// listing is ordered by hostname, then by the rest of the service key, so
// repeated calls are deterministic — including across sessions, where the
// same service (same hostname and digest) can run once per session.
func (ss *Services) RunningServices(sessionID string) []*RunningService {
	ss.l.Lock()
	defer ss.l.Unlock()
	var out []*RunningService
	for key, svc := range ss.running {
		if sessionID != "" && key.SessionID != sessionID {
			continue
		}
		out = append(out, svc)
	}
	slices.SortFunc(out, func(a, b *RunningService) int {
		return cmp.Or(
			cmp.Compare(a.Host, b.Host),
			cmp.Compare(a.Key.Digest, b.Key.Digest),
			cmp.Compare(a.Key.SessionID, b.Key.SessionID),
			cmp.Compare(a.Key.ClientID, b.Key.ClientID),
			cmp.Compare(a.Key.Kind, b.Key.Kind),
			cmp.Compare(a.Key.InstanceID, b.Key.InstanceID),
		)
	})
	return out
}

// ExitedServices returns a snapshot of the exited-service tombstones recorded
// for the given session, or for every session when sessionID is empty. The
// listing is ordered by exit time (oldest first), breaking ties with the
// hostname and the rest of the service key so repeated calls are
// deterministic.
func (ss *Services) ExitedServices(sessionID string) []*ExitedService {
	ss.l.Lock()
	defer ss.l.Unlock()
	var out []*ExitedService
	for exitedSessionID, svcs := range ss.exited {
		if sessionID != "" && exitedSessionID != sessionID {
			continue
		}
		out = append(out, svcs...)
	}
	slices.SortFunc(out, func(a, b *ExitedService) int {
		return cmp.Or(
			a.ExitedAt.Compare(b.ExitedAt),
			cmp.Compare(a.Host, b.Host),
			cmp.Compare(a.Key.Digest, b.Key.Digest),
			cmp.Compare(a.Key.SessionID, b.Key.SessionID),
			cmp.Compare(a.Key.ClientID, b.Key.ClientID),
			cmp.Compare(a.Key.Kind, b.Key.Kind),
			cmp.Compare(a.Key.InstanceID, b.Key.InstanceID),
		)
	})
	return out
}

func (svc *RunningService) setServiceSpan(span trace.Span, alreadyLinked []trace.SpanContext) {
	if svc == nil || span == nil {
		return
	}
	alreadyLinked = normalizeSpanContexts(alreadyLinked)

	var linkNow []trace.SpanContext
	svc.originMu.Lock()
	svc.serviceSpan = span
	if svc.serviceSpanLinked == nil {
		svc.serviceSpanLinked = make(map[string]struct{}, len(alreadyLinked))
	}
	for _, originCtx := range alreadyLinked {
		svc.serviceSpanLinked[spanContextKey(originCtx)] = struct{}{}
	}
	for _, originCtx := range svc.originSpanContexts {
		key := spanContextKey(originCtx)
		if _, linked := svc.serviceSpanLinked[key]; linked {
			continue
		}
		svc.serviceSpanLinked[key] = struct{}{}
		linkNow = append(linkNow, originCtx)
	}
	svc.originMu.Unlock()

	for _, originCtx := range linkNow {
		span.AddLink(serviceOriginLink(originCtx))
	}
}

func (svc *RunningService) setErrorOrigin(origin trace.SpanContext) {
	if svc == nil || !origin.IsValid() {
		return
	}
	svc.originMu.Lock()
	if originCtx := firstValidSpanContext(svc.originSpanContexts); originCtx.IsValid() {
		svc.errorOrigin = originCtx
	} else {
		svc.errorOrigin = origin
	}
	svc.originMu.Unlock()
}

func (svc *RunningService) errorOriginSpanContext() trace.SpanContext {
	if svc == nil {
		return trace.SpanContext{}
	}
	svc.originMu.Lock()
	defer svc.originMu.Unlock()
	return svc.errorOrigin
}

// Get returns the running service for the given service. If the service is
// starting, it waits for it and either returns the running service or an error
// if it failed to start. If the service is not running or starting, an error
// is returned.
func (ss *Services) Get(ctx context.Context, dig digest.Digest, clientSpecific bool) (*RunningService, error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if dig == "" {
		return nil, fmt.Errorf("service digest is empty")
	}

	key := ServiceKey{
		Digest:    dig,
		SessionID: clientMetadata.SessionID,
		Kind:      ServiceRuntimeShared,
	}
	if clientSpecific {
		key.ClientID = clientMetadata.ClientID
	}

	notRunningErr := fmt.Errorf("service %s is not running", network.HostHash(dig))

	for {
		ss.l.Lock()
		starting, isStarting := ss.starting[key]
		running, isRunning := ss.running[key]
		ss.l.Unlock()

		switch {
		case isRunning:
			return running, nil
		case isStarting:
			profWait := wcprof.BeginWait(ctx, starting.profOpID, wcprof.WaitReasonService)
			// OTel installer wait edge: a Get caller that blocks on the
			// in-flight start credits its blocked interval to the service.start span,
			// the analog of native's BeginWait above (mirrors startWithKey's isStarting
			// branch). dagql.EmitOTelWait self-gates on a recording waiter and emits a
			// gate-observable targetless wait if the start ran untraced (the
			// cross-session case) rather than dropping the edge.
			otelWaitStartNS := time.Now().UnixNano()
			select {
			case <-ctx.Done():
				profWait.End()
				dagql.EmitOTelWait(ctx, starting.otelStartSpanCtx, wcprof.WaitReasonService, otelWaitStartNS, time.Now().UnixNano())
				return nil, context.Cause(ctx)
			case <-starting.done:
				profWait.End()
				dagql.EmitOTelWait(ctx, starting.otelStartSpanCtx, wcprof.WaitReasonService, otelWaitStartNS, time.Now().UnixNano())
			}
		default:
			return nil, notRunningErr
		}
	}
}

type Startable interface {
	Start(
		ctx context.Context,
		running *RunningService,
		digest digest.Digest,
		opts ServiceStartOpts,
	) error
}

type ServiceStartOpts struct {
	// Caller cancellation applies while acquiring dependencies or waiting
	// for a socket listener. A running service has its own lifetime.
	startupDone <-chan struct{}

	ClientSpecific bool
	IO             *ServiceIO

	// OriginSpanContexts are the install-span contexts of the API calls that
	// returned/own the Service value. When the service exits with an error,
	// these are linked as causal origins so the UI attributes the failure
	// back to the API span that created the service. The first valid one
	// also routes the service's stdio logs to its row.
	OriginSpanContexts []trace.SpanContext
}

// Restore caller cancellation while starting or waiting for a dependency.
// Release this context as soon as the dependency has started.
func (opts ServiceStartOpts) backendStartupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if opts.startupDone != nil {
		go func() {
			select {
			case <-opts.startupDone:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

// Start starts the given service, returning the running service. If the
// service is already running, it is returned immediately. If the service is
// already starting, it waits for it to finish and returns the running service.
// If the service failed to start, it tries again.
func (ss *Services) Start(ctx context.Context, dig digest.Digest, svc Startable, clientSpecific bool) (*RunningService, error) {
	return ss.StartWithOpts(ctx, dig, svc, ServiceStartOpts{
		ClientSpecific: clientSpecific,
	})
}

func (ss *Services) StartResult(ctx context.Context, svc dagql.ObjectResult[*Service], clientSpecific bool) (*RunningService, error) {
	return ss.StartResultWithOpts(ctx, svc, ServiceStartOpts{
		ClientSpecific: clientSpecific,
	})
}

func (ss *Services) StartWithIO(
	ctx context.Context,
	dig digest.Digest,
	svc Startable,
	clientSpecific bool,
	sio *ServiceIO,
) (*RunningService, error) {
	return ss.StartWithOpts(ctx, dig, svc, ServiceStartOpts{
		ClientSpecific: clientSpecific,
		IO:             sio,
	})
}

func (ss *Services) StartWithOpts(
	ctx context.Context,
	dig digest.Digest,
	svc Startable,
	opts ServiceStartOpts,
) (*RunningService, error) {
	running, _, err := ss.startWithOpts(ctx, dig, svc, opts, false)
	return running, err
}

func (ss *Services) startWithOpts(
	ctx context.Context,
	dig digest.Digest,
	svc Startable,
	opts ServiceStartOpts,
	suppressDependencyExitPropagation bool,
) (_ *RunningService, release func(), _ error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	if dig == "" {
		return nil, nil, fmt.Errorf("service digest is empty")
	}
	key := ServiceKey{
		Digest:    dig,
		SessionID: clientMetadata.SessionID,
		Kind:      ServiceRuntimeShared,
	}
	if opts.ClientSpecific {
		key.ClientID = clientMetadata.ClientID
	}

	return ss.startWithKey(ctx, key, svc, opts, suppressDependencyExitPropagation)
}

func (ss *Services) StartResultWithIO(
	ctx context.Context,
	svc dagql.ObjectResult[*Service],
	clientSpecific bool,
	sio *ServiceIO,
) (*RunningService, error) {
	return ss.StartResultWithOpts(ctx, svc, ServiceStartOpts{
		ClientSpecific: clientSpecific,
		IO:             sio,
	})
}

func (ss *Services) StartResultWithOpts(
	ctx context.Context,
	svc dagql.ObjectResult[*Service],
	opts ServiceStartOpts,
) (*RunningService, error) {
	running, _, err := ss.startResultWithOpts(ctx, svc, opts, false)
	return running, err
}

// StartResultWithDependencyExitPropagationSuppressed starts a shared service while
// deferring dependency-exit propagation until the returned release is called.
func (ss *Services) StartResultWithDependencyExitPropagationSuppressed(
	ctx context.Context,
	svc dagql.ObjectResult[*Service],
) (_ *RunningService, release func(), _ error) {
	return ss.startResultWithOpts(ctx, svc, ServiceStartOpts{}, true)
}

func (ss *Services) startResultWithOpts(
	ctx context.Context,
	svc dagql.ObjectResult[*Service],
	opts ServiceStartOpts,
	suppressDependencyExitPropagation bool,
) (_ *RunningService, release func(), _ error) {
	if svc.Self() == nil {
		return nil, nil, fmt.Errorf("service result is nil")
	}
	serviceDig, err := svc.ContentPreferredDigest(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("service digest: %w", err)
	}
	if len(opts.OriginSpanContexts) == 0 {
		opts.OriginSpanContexts = lookupServiceOriginSpanContexts(ctx, svc)
	}
	return ss.startWithOpts(ctx, serviceDig, svc.Self(), opts, suppressDependencyExitPropagation)
}

// lookupServiceOriginSpanContexts returns the dagql install-span contexts for
// the given Service result in the current session. These are the API spans
// that returned/own the value; the service's exit error is attributed back to
// them so a failing bound service points the UI at "Container.asService" (or
// whichever call produced the service) rather than a hidden runtime span.
func lookupServiceOriginSpanContexts(ctx context.Context, svc dagql.ObjectResult[*Service]) []trace.SpanContext {
	cache, err := dagql.EngineCache(ctx)
	if err != nil || cache == nil {
		return nil
	}
	clientMD, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || clientMD.SessionID == "" {
		return nil
	}
	return cache.ResultInstallSpans(ctx, clientMD.SessionID, svc)
}

func (ss *Services) StartInteractive(
	ctx context.Context,
	dig digest.Digest,
	svc Startable,
	sio *ServiceIO,
) (_ *RunningService, release func(), err error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	if dig == "" {
		return nil, nil, fmt.Errorf("service digest is empty")
	}
	key := ServiceKey{
		Digest:     dig,
		SessionID:  clientMetadata.SessionID,
		ClientID:   clientMetadata.ClientID,
		Kind:       ServiceRuntimeInteractive,
		InstanceID: rand.Text(),
	}
	return ss.startWithKey(ctx, key, svc, ServiceStartOpts{
		ClientSpecific: true,
		IO:             sio,
	}, false)
}

// StartBindings starts each of the bound services in parallel and returns a
// function that will detach from all of them after 10 seconds.
func (ss *Services) StartBindings(ctx context.Context, bindings ServiceBindings) (_ func(), _ []*RunningService, err error) {
	running := make([]*RunningService, len(bindings))
	detachOnce := sync.Once{}
	detach := func() {
		detachOnce.Do(func() {
			go func() {
				<-time.After(DetachGracePeriod)
				for _, svc := range running {
					if svc != nil {
						ss.Detach(ctx, svc)
					}
				}
			}()
		})
	}

	// NB: don't use errgroup.WithCancel; we don't want to cancel on Wait
	eg := new(errgroup.Group)
	for i, bnd := range bindings {
		eg.Go(func() error {
			runningSvc, err := ss.StartResult(ctx, bnd.Service, false)
			if err != nil {
				return fmt.Errorf("start %s (%s): %w", bnd.Hostname, bnd.Aliases, err)
			}
			running[i] = runningSvc
			return nil
		})
	}

	startErr := eg.Wait()
	if startErr != nil {
		detach()
		return nil, nil, startErr
	}

	return detach, running, nil
}

// Stop stops the given service. If the service is not running, it is a no-op.
func (ss *Services) Stop(ctx context.Context, dig digest.Digest, kill bool, clientSpecific bool) error {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return err
	}
	if dig == "" {
		return fmt.Errorf("service digest is empty")
	}
	key := ServiceKey{
		Digest:    dig,
		SessionID: clientMetadata.SessionID,
		Kind:      ServiceRuntimeShared,
	}
	if clientSpecific {
		key.ClientID = clientMetadata.ClientID
	}

	ss.l.Lock()
	starting, isStarting := ss.starting[key]
	running, isRunning := ss.running[key]
	ss.l.Unlock()

	switch {
	case isRunning:
		// running; stop it
		return ss.StopRunning(ctx, running, kill)
	case isStarting:
		// starting; wait for the attempt to finish and then stop it
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-starting.done:
		}

		ss.l.Lock()
		running, isRunning := ss.running[key]
		ss.l.Unlock()

		if isRunning {
			// starting succeeded as normal; now stop it
			return ss.StopRunning(ctx, running, kill)
		}

		// starting didn't work; nothing to do
		return nil
	default:
		// not starting or running; nothing to do
		return nil
	}
}

// StopSessionServices stops all of the services being run by the given server.
// It is called when a server is closing.
func (ss *Services) StopSessionServices(ctx context.Context, sessionID string) error {
	ss.l.Lock()
	var starts []*startingService
	var svcs []*RunningService
	for _, start := range ss.starting {
		if start.running != nil && start.running.Key.SessionID == sessionID {
			starts = append(starts, start)
		}
	}
	for _, svc := range ss.running {
		if svc.Key.SessionID == sessionID {
			svcs = append(svcs, svc)
		}
	}
	ss.l.Unlock()

	for _, start := range starts {
		start.cancel(stderrors.New("session closed during service start"))
	}

	eg := new(errgroup.Group)
	for _, start := range starts {
		start := start
		eg.Go(func() error {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-start.done:
				return nil
			}
		})
	}
	for _, svc := range svcs {
		eg.Go(func() error {
			bklog.G(ctx).Debugf("shutting down service %s", svc.Host)
			// force kill the service, users should manually shutdown services if they're
			// concerned about graceful termination
			if err := ss.StopRunning(ctx, svc, true); err != nil {
				return fmt.Errorf("stop %s: %w", svc.Host, err)
			}
			return nil
		})
	}

	err := eg.Wait()

	// The session is closing: nothing can list its exited-service tombstones
	// anymore, so drop them rather than accrete an entry per session for the
	// life of the engine. An exit observed after this leaves at most a capped
	// remnant.
	ss.l.Lock()
	delete(ss.exited, sessionID)
	ss.l.Unlock()

	return err
}

// StopSessionServicesGracefully stops the services being run by the given
// session with SIGTERM, and sends SIGKILL to any still running at deadline or
// once force is closed. It returns when every service has exited.
func (ss *Services) StopSessionServicesGracefully(ctx context.Context, sessionID string, deadline time.Time, force <-chan struct{}) error {
	ss.l.Lock()
	var svcs []*RunningService
	for _, svc := range ss.running {
		if svc.Key.SessionID == sessionID {
			svcs = append(svcs, svc)
		}
	}
	ss.l.Unlock()

	eg := new(errgroup.Group)
	for _, svc := range svcs {
		eg.Go(func() error {
			bklog.G(ctx).Debugf("stopping service %s gracefully", svc.Host)
			termCtx, cancel := context.WithDeadlineCause(ctx, deadline, stderrors.New("service did not terminate"))
			defer cancel()
			go func() {
				select {
				case <-force:
					cancel()
				case <-termCtx.Done():
				}
			}()
			err := ss.StopRunning(termCtx, svc, false)
			if termCtx.Err() != nil && ctx.Err() == nil {
				// the service didn't terminate before the deadline or force
				err = ss.StopRunning(ctx, svc, true)
			}
			if err != nil {
				return fmt.Errorf("stop %s: %w", svc.Host, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

// StopClientServices stops the session's client-specific services, such as
// tunnels and terminals, that belong to any of the given clients. It is called
// when those clients have left, since nobody else can stop them.
func (ss *Services) StopClientServices(ctx context.Context, sessionID string, clientIDs map[string]struct{}) error {
	ss.l.Lock()
	var svcs []*RunningService
	for key, svc := range ss.running {
		if key.SessionID != sessionID || key.ClientID == "" {
			continue
		}
		if _, ok := clientIDs[key.ClientID]; ok {
			svcs = append(svcs, svc)
		}
	}
	ss.l.Unlock()

	eg := new(errgroup.Group)
	for _, svc := range svcs {
		eg.Go(func() error {
			bklog.G(ctx).Debugf("stopping service %s of departed client %s", svc.Host, svc.Key.ClientID)
			if err := ss.StopRunning(ctx, svc, true); err != nil {
				return fmt.Errorf("stop %s: %w", svc.Host, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

// Detach detaches from the given service. If the service is not running, or a
// later instance has replaced it, it is a no-op. If the service is running, it is stopped if there are no other
// clients using it.
func (ss *Services) Detach(ctx context.Context, svc *RunningService) {
	ss.l.Lock()

	slog := slog.With("service", svc.Host)

	running, found := ss.running[svc.Key]
	if !found {
		ss.l.Unlock()
		slog.Trace("detach: service not running")
		// not even running; ignore
		return
	}
	if running != svc {
		ss.l.Unlock()
		slog.Debug("detach: service replaced")
		// a later instance under the same key has its own bindings
		return
	}

	if ss.bindings[svc.Key] == 0 {
		ss.l.Unlock()
		slog.Debug("detach: service already stopping")
		// the stop in flight owns stopping it
		return
	}

	ss.bindings[svc.Key]--

	// Log with the decremented value
	slog = slog.With("bindings", ss.bindings[svc.Key])

	if ss.bindings[svc.Key] > 0 {
		ss.l.Unlock()
		slog.Debug("detach: service still has binders")
		// detached, but other instances still active
		return
	}

	running.stoppers++
	ss.l.Unlock()

	slog.Debug("detach: stopping")

	// we should avoid blocking, and return immediately
	go ss.stopDetached(context.WithoutCancel(ctx), running)
}

func (svc *RunningService) suppressDependencyExitPropagation() func() {
	if svc == nil {
		return func() {}
	}

	svc.dependencyExitPropagationMu.Lock()
	svc.dependencyExitPropagationSuppressed++
	if svc.dependencyExitPropagationChanged == nil {
		svc.dependencyExitPropagationChanged = make(chan struct{})
	}
	svc.dependencyExitPropagationMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			svc.dependencyExitPropagationMu.Lock()
			defer svc.dependencyExitPropagationMu.Unlock()
			if svc.dependencyExitPropagationSuppressed > 0 {
				svc.dependencyExitPropagationSuppressed--
			}
			if svc.dependencyExitPropagationChanged == nil {
				svc.dependencyExitPropagationChanged = make(chan struct{})
			}
			close(svc.dependencyExitPropagationChanged)
			svc.dependencyExitPropagationChanged = make(chan struct{})
		})
	}
}

func (svc *RunningService) isDependencyExitPropagationSuppressed() bool {
	if svc == nil {
		return false
	}

	svc.dependencyExitPropagationMu.Lock()
	defer svc.dependencyExitPropagationMu.Unlock()
	return svc.dependencyExitPropagationSuppressed > 0
}

func (svc *RunningService) waitDependencyExitPropagationUnsuppressed(ctx context.Context) error {
	if svc == nil {
		return nil
	}

	for {
		svc.dependencyExitPropagationMu.Lock()
		suppressed := svc.dependencyExitPropagationSuppressed > 0
		if svc.dependencyExitPropagationChanged == nil {
			svc.dependencyExitPropagationChanged = make(chan struct{})
		}
		changed := svc.dependencyExitPropagationChanged
		svc.dependencyExitPropagationMu.Unlock()

		if !suppressed {
			return nil
		}

		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-changed:
		}
	}
}

func (svc *RunningService) setResourceLease(snapshotManager bkcache.SnapshotManager, leaseID string) {
	svc.refsMu.Lock()
	defer svc.refsMu.Unlock()
	svc.resourceSnapshotCache = snapshotManager
	svc.resourceLeaseID = leaseID
}

func (svc *RunningService) ProtectRef(ctx context.Context, ref bkcache.Ref) error {
	if ref == nil {
		return nil
	}

	svc.refsMu.Lock()
	snapshotManager := svc.resourceSnapshotCache
	leaseID := svc.resourceLeaseID
	svc.refsMu.Unlock()

	if snapshotManager == nil || leaseID == "" {
		return fmt.Errorf("service resource lease not initialized")
	}

	return snapshotManager.AttachLease(context.WithoutCancel(ctx), leaseID, ref.SnapshotID())
}

func (svc *RunningService) TrackRef(ctx context.Context, ref bkcache.Ref) error {
	if ref == nil {
		return nil
	}
	if err := svc.ProtectRef(ctx, ref); err != nil {
		return err
	}
	svc.refsMu.Lock()
	defer svc.refsMu.Unlock()
	svc.refs = append(svc.refs, ref)
	return nil
}

func (svc *RunningService) ReleaseTrackedRefs(ctx context.Context) error {
	svc.refsMu.Lock()
	refs := svc.refs
	svc.refs = nil
	snapshotManager := svc.resourceSnapshotCache
	svc.resourceSnapshotCache = nil
	leaseID := svc.resourceLeaseID
	svc.resourceLeaseID = ""
	clientScopeLease := svc.clientScopeLease
	svc.clientScopeLease = nil
	svc.refsMu.Unlock()

	var errs error
	for _, ref := range refs {
		errs = stderrors.Join(errs, ref.Release(context.WithoutCancel(ctx)))
	}
	if snapshotManager != nil && leaseID != "" {
		errs = stderrors.Join(errs, snapshotManager.RemoveLease(context.WithoutCancel(ctx), leaseID))
	}
	// Keep executable ownership through resource cleanup: releasing the service
	// lease is the terminal transition and may immediately reclaim a closed
	// client runtime.
	clientScopeLease.Release()
	return errs
}

func (svc *RunningService) releaseTrackedRefsOnce(ctx context.Context) error {
	var rerr error
	svc.releaseOnce.Do(func() {
		rerr = svc.ReleaseTrackedRefs(context.WithoutCancel(ctx))
	})
	return rerr
}

func (svc *RunningService) stopFromManager(ctx context.Context, force bool) error {
	var rerr error
	if svc.Stop != nil {
		rerr = stderrors.Join(rerr, svc.Stop(ctx, force))
	}
	if rerr != nil {
		return rerr
	}
	return svc.releaseTrackedRefsOnce(ctx)
}

func (svc *RunningService) releaseAfterExit(ctx context.Context) error {
	return svc.releaseTrackedRefsOnce(ctx)
}

func (ss *Services) stop(ctx context.Context, running *RunningService, force bool) error {
	ss.l.Lock()
	current, found := ss.running[running.Key]
	if !found || current != running {
		ss.l.Unlock()
		if err := running.stopFromManager(ctx, force); err != nil {
			return fmt.Errorf("stop: %w", err)
		}
		return nil
	}
	ss.bindings[running.Key] = 0
	if !force && running.stoppers > 0 {
		ss.l.Unlock()
		// join the stop in flight rather than sending another SIGTERM
		if running.Wait != nil {
			_ = running.Wait(ctx)
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		// the service has exited, so this only collects its stop result, e.g.
		// a cleanup failure
		if err := running.stopFromManager(ctx, false); err != nil {
			return fmt.Errorf("stop: %w", err)
		}
		return nil
	}
	running.stoppers++
	ss.l.Unlock()

	err := running.stopFromManager(ctx, force)

	ss.l.Lock()
	running.stoppers--
	current, found = ss.running[running.Key]
	abandoned := err != nil && found && current == running && running.stoppers == 0
	if abandoned {
		running.stoppers++
	}
	ss.l.Unlock()

	if abandoned {
		// the service is still running with no binders and nothing left to stop
		// it, so fall back to stopping it as if it were detached
		slog.Debug("stop: abandoned; stopping as detached", "service", running.Host, "err", err)
		go ss.stopDetached(context.WithoutCancel(ctx), running)
	}
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}

func (ss *Services) StopRunning(ctx context.Context, running *RunningService, force bool) error {
	return ss.stop(ctx, running, force)
}

// stopDetached stops a service with no binders left. The caller must have
// counted it in running.stoppers.
func (ss *Services) stopDetached(ctx context.Context, running *RunningService) {
	_ = ss.stopGraceful(ctx, running, TerminateGracePeriod)
	ss.l.Lock()
	running.stoppers--
	ss.l.Unlock()
}

func (ss *Services) stopGraceful(ctx context.Context, running *RunningService, timeout time.Duration) error {
	// attempt to gentle stop within a timeout
	cause := stderrors.New("service did not terminate")
	ctx2, cancel := context.WithTimeoutCause(ctx, timeout, cause)
	defer cancel()
	err := running.stopFromManager(ctx2, false)
	if context.Cause(ctx2) == cause {
		// service didn't terminate within timeout, so force it to stop
		err = running.stopFromManager(ctx, true)
	}
	return err
}

func (ss *Services) handleExit(running *RunningService, waitErr error) {
	if running == nil {
		return
	}

	exited := running.exitTombstone(waitErr)

	ss.l.Lock()
	current, found := ss.running[running.Key]
	if found && current == running {
		delete(ss.running, running.Key)
		delete(ss.bindings, running.Key)
	}
	// Record the tombstone even for a replaced entry: the service ran in the
	// session either way, and its logs remain worth finding.
	sessionID := running.Key.SessionID
	tombstones := ss.exited[sessionID]
	tombstones = append(tombstones, exited)
	if len(tombstones) > MaxExitedServicesPerSession {
		tombstones = tombstones[len(tombstones)-MaxExitedServicesPerSession:]
	}
	ss.exited[sessionID] = tombstones
	ss.l.Unlock()

	_ = running.releaseAfterExit(context.Background())
}

func (ss *Services) startWithKey(
	ctx context.Context,
	key ServiceKey,
	svc Startable,
	opts ServiceStartOpts,
	suppressDependencyExitPropagation bool,
) (_ *RunningService, release func(), err error) {
	opts.OriginSpanContexts = normalizeSpanContexts(opts.OriginSpanContexts)

	var suppressedRunning *RunningService
	resumeDependencyExitPropagation := func() {}
	suppress := func(running *RunningService) {
		if !suppressDependencyExitPropagation || running == nil || suppressedRunning == running {
			return
		}
		resumeDependencyExitPropagation()
		suppressedRunning = running
		resumeDependencyExitPropagation = running.suppressDependencyExitPropagation()
	}
	releaseSuppression := func() {
		resumeDependencyExitPropagation()
		resumeDependencyExitPropagation = func() {}
		suppressedRunning = nil
	}

	for {
		ss.l.Lock()
		starting, isStarting := ss.starting[key]
		running, isRunning := ss.running[key]
		isStopping := ss.bindings[key] == 0
		switch {
		case isRunning && isStopping:
			ss.l.Unlock()
			if suppressedRunning == running {
				releaseSuppression()
			}
			if running.Wait != nil {
				_ = running.Wait(ctx)
			}
		case isRunning:
			ss.bindings[key]++
			suppress(running)
			ss.l.Unlock()
			running.addOriginSpanContexts(opts.OriginSpanContexts)
			return running, func() {
				releaseSuppression()
				ss.Detach(ctx, running)
			}, nil
		case isStarting:
			suppress(starting.running)
			ss.l.Unlock()
			starting.running.addOriginSpanContexts(opts.OriginSpanContexts)
			profWait := wcprof.BeginWait(ctx, starting.profOpID, wcprof.WaitReasonService)
			// OTel installer wait edge: this installer blocks on the
			// in-flight service start, so credit its blocked interval to the
			// service.start span (the analog of native's BeginWait above).
			// dagql.EmitOTelWait self-gates on a recording waiter and emits a
			// gate-observable targetless wait if the start ran
			// untraced (the cross-session case) rather than dropping the edge.
			otelWaitStartNS := time.Now().UnixNano()
			select {
			case <-ctx.Done():
				profWait.End()
				dagql.EmitOTelWait(ctx, starting.otelStartSpanCtx, wcprof.WaitReasonService, otelWaitStartNS, time.Now().UnixNano())
				releaseSuppression()
				return nil, nil, context.Cause(ctx)
			case <-starting.done:
				profWait.End()
				dagql.EmitOTelWait(ctx, starting.otelStartSpanCtx, wcprof.WaitReasonService, otelWaitStartNS, time.Now().UnixNano())
			}
		default:
			running := &RunningService{
				Key:     key,
				manager: ss,
			}
			running.addOriginSpanContexts(opts.OriginSpanContexts)
			suppress(running)
			svcBase, clientScopeLease, scopeErr := engine.DetachClientScope(
				ctx,
				engine.ClientLeaseService,
				fmt.Sprintf("%s/%s/%s", key.Digest, key.Kind, key.InstanceID),
			)
			if scopeErr != nil {
				ss.l.Unlock()
				releaseSuppression()
				return nil, nil, fmt.Errorf("acquire service client scope: %w", scopeErr)
			}
			running.clientScopeLease = clientScopeLease
			svcCtx, cancel := context.WithCancelCause(svcBase)
			var profOp *wcprof.Op
			if wcprof.Enabled(svcCtx) {
				svcCtx, profOp = wcprof.BeginOp(svcCtx, wcprof.OpKindServiceStart, "service.start", wcprof.OpOpts{
					Ident: key.Digest.String(),
				})
			}
			// OTel service.start span: minted here, under ss.l and
			// before the ss.starting publish below (target-before-primitive), so every
			// installer that joins this start has a valid wait target. svc.Start runs
			// synchronously under svcCtx, so the span brackets the start + health
			// check; ended at each start exit below mirroring profOp.End.
			var startSpan trace.Span
			if dagql.OTelProfActive(svcCtx) {
				svcCtx, startSpan = beginOTelServiceStart(svcCtx, key.Digest.String())
				dagql.RecordOpSpan(profOp, startSpan)
			}
			start := &startingService{
				running:  running,
				ctx:      svcCtx,
				cancel:   cancel,
				done:     make(chan struct{}),
				profOpID: profOp.ID(),
			}
			if startSpan != nil {
				start.otelStartSpanCtx = startSpan.SpanContext()
			}
			ss.starting[key] = start
			ss.l.Unlock()

			defer close(start.done)

			opts.startupDone = ctx.Done()
			if err := svc.Start(svcCtx, running, key.Digest, opts); err != nil {
				start.err = err
				profOp.End(wcprof.OutcomeError)
				endOTelServiceStart(startSpan, &err)
				releaseSuppression()
				_ = running.releaseTrackedRefsOnce(context.WithoutCancel(ctx))
				ss.l.Lock()
				delete(ss.starting, key)
				ss.l.Unlock()
				cancel(err)
				return nil, nil, err
			}
			if running.Wait == nil {
				err := fmt.Errorf("service %s started without Wait callback", network.HostHash(key.Digest))
				start.err = err
				profOp.End(wcprof.OutcomeError)
				endOTelServiceStart(startSpan, &err)
				releaseSuppression()
				_ = running.stopFromManager(context.WithoutCancel(ctx), true)
				ss.l.Lock()
				delete(ss.starting, key)
				ss.l.Unlock()
				cancel(err)
				return nil, nil, err
			}

			ss.l.Lock()
			delete(ss.starting, key)
			if context.Cause(svcCtx) != nil {
				ss.l.Unlock()
				profOp.End(wcprof.OutcomeCanceled)
				cause := context.Cause(svcCtx)
				endOTelServiceStart(startSpan, &cause)
				releaseSuppression()
				_ = running.stopFromManager(context.WithoutCancel(ctx), true)
				return nil, nil, context.Cause(svcCtx)
			}
			ss.running[key] = running
			ss.bindings[key] = 1
			ss.l.Unlock()
			profOp.End(wcprof.OutcomeOK)
			endOTelServiceStart(startSpan, nil)

			go func() {
				if running.Wait == nil {
					ss.handleExit(running, nil)
					return
				}
				ss.handleExit(running, running.Wait(context.Background()))
			}()

			return running, func() {
				releaseSuppression()
				ss.Detach(ctx, running)
			}, nil
		}
	}
}
