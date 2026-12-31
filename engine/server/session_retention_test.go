package server

import (
	"context"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/analytics"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/engineutil"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

// retentionCase is something of a session's that can outlive it: work and
// cache entries that live as long as the engine keep contexts, spans and the
// Query of the client that made them.
type retentionCase struct {
	name string
	hold func(ctx context.Context, srv *Server, client *clientRuntime, scope engine.ClientScope) any
}

var retentionCases = []retentionCase{
	{"nothing", func(context.Context, *Server, *clientRuntime, engine.ClientScope) any { return nil }},
	{"client scope", func(_ context.Context, _ *Server, _ *clientRuntime, scope engine.ClientScope) any { return scope }},
	{"query root", func(_ context.Context, _ *Server, client *clientRuntime, _ engine.ClientScope) any {
		return client.dagqlRoot
	}},
	{"logger provider", func(_ context.Context, _ *Server, client *clientRuntime, _ engine.ClientScope) any {
		return client.daggerSession.loggerProvider
	}},
	{"meter provider", func(_ context.Context, _ *Server, client *clientRuntime, _ engine.ClientScope) any {
		return client.meterProvider
	}},
	{"tracer provider", func(_ context.Context, _ *Server, client *clientRuntime, _ engine.ClientScope) any {
		return client.daggerSession.tracerProvider
	}},
	// Everything serveQuery puts in the context of a client's calls.
	{"request context", func(ctx context.Context, srv *Server, client *clientRuntime, _ engine.ClientScope) any {
		ctx, span := client.daggerSession.tracerProvider.Tracer("test").Start(ctx, "request")
		defer span.End()
		return context.WithoutCancel(srv.clientRequestContext(ctx, client))
	}},
	// Whoever serves a nested client may keep its transport once it is closed.
	{"closed nested transport", func(ctx context.Context, srv *Server, client *clientRuntime, _ engine.ClientScope) any {
		transport := registerHeldTransport(ctx, srv, client)
		transport.Close()
		return transport
	}},
	// Teardown closes a transport that is still open.
	{"nested transport closed by teardown", func(ctx context.Context, srv *Server, client *clientRuntime, _ engine.ClientScope) any {
		return registerHeldTransport(ctx, srv, client)
	}},
}

func registerHeldTransport(ctx context.Context, srv *Server, client *clientRuntime) *engine.NestedClientTransport {
	transport, err := srv.RegisterNestedClientTransport(ctx, nestedTransportTestMetadata("child"), client.clientID)
	if err != nil {
		panic(err)
	}
	return transport
}

// A session that has ended, and its closed telemetry store, are garbage,
// whatever of the session is still held.
func TestRetiredSessionIsCollected(t *testing.T) {
	keepTimerHeapsFull(t)
	for _, teardown := range []struct {
		name    string
		expired bool
	}{
		{name: "clean teardown"},
		// The deadline has passed before the telemetry shuts down, so
		// OpenTelemetry's providers give up on their processors.
		{name: "teardown out of time", expired: true},
	} {
		t.Run(teardown.name, func(t *testing.T) {
			for _, tc := range retentionCases {
				t.Run(tc.name, func(t *testing.T) {
					srv := newTeardownTestServer(t)
					srv.clientDBs = clientdb.NewDBs(t.TempDir())
					srv.telemetryPubSub = NewPubSub(srv)

					held, sess, db := retireHeldSession(t, srv, tc, teardown.expired)
					require.Empty(t, srv.daggerSessions)
					// A processor that ran out of time is still finishing.
					require.Eventually(t, func() bool { return srv.clientDBs.OpenStats().Stores == 0 }, 10*time.Second, time.Millisecond)
					requireCollected(t, sess, "session")
					requireCollected(t, db, "telemetry store")
					runtime.KeepAlive(held)
					runtime.KeepAlive(srv)
				})
			}
		})
	}
}

func requireCollected[T any](t *testing.T, ptr weak.Pointer[T], what string) {
	t.Helper()
	require.Eventually(t, func() bool {
		runtime.GC()
		return ptr.Value() == nil
	}, 10*time.Second, 10*time.Millisecond, "the retired %s is still reachable", what)
}

// keepTimerHeapsFull gives the runtime enough pending timers to put off
// dropping stopped ones, as a busy engine's do: a stopped timer then keeps what
// its function reaches.
func keepTimerHeapsFull(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	var timers []*time.Timer
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for range 64 {
				timer := time.AfterFunc(time.Hour, func() {})
				mu.Lock()
				timers = append(timers, timer)
				mu.Unlock()
				runtime.Gosched()
			}
		})
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, timer := range timers {
			timer.Stop()
		}
	})
}

// retireHeldSession runs a session that publishes to Cloud from its start to
// its removal, as the engine does, and returns what tc holds of it. It is a
// function of its own so that its frame keeps nothing else alive.
func retireHeldSession(t *testing.T, srv *Server, tc retentionCase, expired bool) (any, weak.Pointer[daggerSession], weak.Pointer[clientdb.DB]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = dagql.ContextWithCache(ctx, srv.engineCache)

	receiver := newCloudReceiver(t, false)
	md := &engine.ClientMetadata{
		SessionID:               "session",
		ClientID:                "main",
		ClientVersion:           engine.Version,
		CloudAuth:               basicCloudAuth("dummy"),
		CloudURL:                receiver.URL,
		CloudTelemetryPublisher: engine.CloudTelemetryPublisherEngine,
	}
	client := &clientRuntime{
		clientRecord: &clientRecord{
			clientID:       md.ClientID,
			clientVersion:  md.ClientVersion,
			clientMetadata: md,
			metadataSealed: true,
			accepting:      true,
			shutdownCh:     make(chan struct{}),
		},
		lifecycleLeases: make(map[uint64]clientLifecycleLeaseRecord),
	}

	srv.daggerSessionsMu.Lock()
	sess, created, err := srv.getOrCreateSessionLocked(md.SessionID, md.ClientID)
	srv.daggerSessionsMu.Unlock()
	require.NoError(t, err)
	require.True(t, created)
	sess.clientRuntimes[client.clientID] = client
	sess.services = core.NewServices()
	sess.analytics = analytics.New(analytics.Config{DoNotTrack: true})
	sess.shutdownCh = make(chan struct{})
	sess.telemetryPubSub = srv.telemetryPubSub
	sess.engineUtilClient = new(engineutil.Client)
	client.daggerSession = sess
	installTestClientRecords(sess)
	sess.dagqlCond = sync.NewCond(&sess.dagqlMu)
	sess.closingCtx, sess.cancelClosing = context.WithCancelCause(context.Background())
	sess.state.Store(sessionStateInitialized)
	srv.initializeSessionTelemetry(sess, md)
	require.NotNil(t, sess.cloudForwarder)

	scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "test")
	require.NoError(t, err)
	ctx = engine.ContextWithClientMetadata(ctx, md)
	ctx, err = engine.ContextWithClientScope(ctx, scope)
	require.NoError(t, err)
	client.stateMu.Lock()
	err = srv.initializeClientRuntime(ctx, client, &ClientInitOpts{ClientMetadata: md})
	client.stateMu.Unlock()
	require.NoError(t, err)

	emitCloudTestTelemetry(t, sess, client)
	store := &callPayloadDeliveryStore{session: sess, targets: []string{"main"}}
	store.ClaimCallPayloadRoot("digest")
	store.CoverCallPayloadClosures([]string{"digest"}, 0)
	sess.LoadOrStoreTelemetrySeenKey("digest")

	held := tc.hold(ctx, srv, client, scope)
	db := weak.Make(sess.cloudForwarder.db)

	scope.Lease().Release()
	teardownCtx := context.Background()
	if expired {
		var cancel context.CancelFunc
		teardownCtx, cancel = context.WithDeadline(teardownCtx, time.Now().Add(-time.Second))
		defer cancel()
	}
	err = srv.removeDaggerSession(teardownCtx, sess)
	sess.lifecycleMu.Unlock()
	if !expired {
		require.NoError(t, err)
	}
	srv.retireSession(sess)
	require.NoError(t, sess.cloudForwarder.waitReleased(ctx))
	require.NoError(t, sess.cloudMetrics.waitReleased(ctx))
	return held, weak.Make(sess), db
}

// A session whose teardown ran out of time before its telemetry shut down
// still publishes the protected spans it had queued to Cloud.
func TestTeardownPastDeadlinePublishesProtectedSpans(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	receiver := newCloudReceiver(t, false)
	sess, root := newCloudTestSession(t, &Server{}, &engine.ClientMetadata{
		CloudAuth:               basicCloudAuth("dummy"),
		CloudURL:                receiver.URL,
		CloudTelemetryPublisher: engine.CloudTelemetryPublisherEngine,
	})
	spanCtx := engine.ContextWithClientMetadata(ctx, root.clientMetadata)
	tracer := sess.tracerProvider.Tracer("test")
	const checks = 20000
	for i := range checks {
		_, span := tracer.Start(spanCtx, "running", trace.WithAttributes(attribute.String(telemetry.CheckNameAttr, "check")))
		// Only the span's end has this name.
		span.SetName("ended " + strconv.Itoa(i))
		span.End()
	}

	expired, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	require.ErrorIs(t, sess.shutdownTelemetry(expired, ctx), context.DeadlineExceeded)
	require.NoError(t, sess.cloudForwarder.waitReleased(ctx))

	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	ended := map[string]struct{}{}
	for _, name := range receiver.spanNames {
		if name != "running" {
			ended[name] = struct{}{}
		}
	}
	require.Equal(t, checks, len(ended))
}

// testSpanExporter exports spans with a function.
type testSpanExporter func(context.Context, []sdktrace.ReadOnlySpan) error

func (e testSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	return e(ctx, spans)
}
func (testSpanExporter) Shutdown(context.Context) error { return nil }

// queueProtectedSpans has a new session of srv's send its spans to exporter,
// queues protected ones, and returns the session.
func queueProtectedSpans(t *testing.T, srv *Server, sessionID string, exporter sdktrace.SpanExporter, spans int) *daggerSession {
	t.Helper()
	sess, scope := newStrandedTeardownSession(t, srv, sessionID)
	scope.Lease().Release()
	if exporter != nil {
		require.NoError(t, sess.tracerProvider.Shutdown(t.Context()))
		sess.protectedSpans = enginetel.NewProtectedSpanProcessor(exporter)
		sess.spanProcessors = []sdktrace.SpanProcessor{enginetel.ReleaseSpanProcessor(sess.protectedSpans)}
		sess.tracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sess.spanProcessors[0]))
	}
	md := &engine.ClientMetadata{SessionID: sessionID, ClientID: sess.mainClientCallerID}
	ctx := engine.ContextWithClientMetadata(t.Context(), md)
	for range spans {
		_, span := sess.tracerProvider.Tracer("test").Start(ctx, "queued", trace.WithAttributes(attribute.String(telemetry.CheckNameAttr, "check")))
		span.End()
	}
	return sess
}

// An engine stop that is already out of time removes its sessions one at a
// time, and none of them holds it up to export the spans it has queued. The
// sessions' processors are still let go of.
func TestGracefulStopPastDeadlineDoesntWaitForSpanExports(t *testing.T) {
	const sessions = 3
	stop := func(t *testing.T, srv *Server, exporter sdktrace.SpanExporter, ready func() bool) (providers []*sdktrace.TracerProvider, processors []weak.Pointer[enginetel.ProtectedSpanProcessor]) {
		srv.wcprofSpanCount = newWcprofSpanCounter()
		srv.daggerSessions = map[string]*daggerSession{}
		srv.releasedSessionIDs = map[string]struct{}{}
		srv.clientDBs = clientdb.NewDBs(t.TempDir())
		srv.telemetryPubSub = NewPubSub(srv)
		if exporter == nil {
			// No store opens any more, so every write fails.
			require.NoError(t, srv.clientDBs.Close())
		}
		for i := range sessions {
			sess := queueProtectedSpans(t, srv, strconv.Itoa(i), exporter, 100)
			srv.daggerSessions[sess.sessionID] = sess
			providers = append(providers, sess.tracerProvider)
			processors = append(processors, weak.Make(sess.protectedSpans))
		}
		require.Eventually(t, ready, 10*time.Second, time.Millisecond)

		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		start := time.Now()
		require.ErrorIs(t, srv.GracefulStop(ctx), context.DeadlineExceeded)
		require.Less(t, time.Since(start), 2*time.Second, "the stop waited for its sessions' span exports")
		require.Empty(t, srv.daggerSessions)
		return providers, processors
	}
	requireLetGo := func(t *testing.T, providers []*sdktrace.TracerProvider, processors []weak.Pointer[enginetel.ProtectedSpanProcessor]) {
		require.Len(t, processors, sessions)
		for _, processor := range processors {
			requireCollected(t, processor, "session's span processor")
		}
		runtime.KeepAlive(providers)
	}

	t.Run("writes fail", func(t *testing.T) {
		srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
		providers, processors := stop(t, srv, nil, func() bool { return true })
		requireLetGo(t, providers, processors)
	})
	t.Run("exporter ignores its context", func(t *testing.T) {
		srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
		release := make(chan struct{})
		releaseExports := sync.OnceFunc(func() { close(release) })
		defer releaseExports()
		var exporting atomic.Int32
		providers, processors := stop(t, srv, testSpanExporter(func(context.Context, []sdktrace.ReadOnlySpan) error {
			exporting.Add(1)
			<-release
			return nil
		}), func() bool { return exporting.Load() == sessions })
		releaseExports()
		requireLetGo(t, providers, processors)
	})
}

// A session that is reaped, with no engine deadline, may overrun its own
// limit on the telemetry shutdown to deliver the protected spans it queued.
func TestReapPastTelemetryLimitDeliversProtectedSpans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newTeardownTestServer(t)
		srv.clientDBs = clientdb.NewDBs(t.TempDir())
		srv.telemetryPubSub = NewPubSub(srv)
		// The store hangs for a second longer than that limit.
		const hang = 61 * time.Second
		recovered := make(chan struct{})
		time.AfterFunc(hang, func() { close(recovered) })
		var exported atomic.Int64
		sess := queueProtectedSpans(t, srv, "session", testSpanExporter(func(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
			select {
			case <-recovered:
			case <-ctx.Done():
				return ctx.Err()
			}
			exported.Add(int64(len(spans)))
			return nil
		}), 100)
		start := time.Now()
		require.ErrorIs(t, srv.removeDaggerSession(t.Context(), sess), context.DeadlineExceeded)
		require.Equal(t, hang, time.Since(start))
		require.Zero(t, sess.protectedSpans.Held())
		require.GreaterOrEqual(t, exported.Load(), int64(100))
	})
}

// What a session kept to deliver call payloads is dropped with it, and
// callers that outlive it can't start it over, not even while it is dropped.
func TestRetiredSessionKeepsNoDeliveryState(t *testing.T) {
	sess := &daggerSession{}
	store := &callPayloadDeliveryStore{session: sess, targets: []string{"main", "nested"}}
	use := func(digest string) {
		sess.LoadOrStoreTelemetrySeenKey("seen:" + digest)
		sess.StoreTelemetrySeenKey("stored:" + digest)
		store.ClaimCallPayloadRoot(digest)
		store.ClaimCallPayload("frame:" + digest)
		store.CoverCallPayloadClosures([]string{digest}, store.CallPayloadReleaseEpoch())
		// The frame is lost, and then claimed for repair.
		sess.settleCallPayload("frame:"+digest, sess.takeCallPayloadForWrite("frame:"+digest, store.targets), false, true)
		store.ClaimCallPayloadRoot(digest)
		store.ClaimCallPayloadForRepair("frame:" + digest)
	}
	use("before")
	require.NotEmpty(t, sess.callPayloadTargets)
	require.NotEmpty(t, sess.callPayloadLost)
	require.True(t, sess.LoadOrStoreTelemetrySeenKey("seen:before"))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				use(strconv.Itoa(worker) + ":" + strconv.Itoa(i))
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	time.Sleep(10 * time.Millisecond)
	sess.retireDeliveryState()
	time.Sleep(10 * time.Millisecond)
	close(stop)
	wg.Wait()

	require.Empty(t, sess.callPayloadTargets)
	require.Empty(t, sess.callPayloadCovered)
	require.Empty(t, sess.callPayloadLost)
	require.Empty(t, sess.callPayloadLostTargets)
	require.Empty(t, sess.callPayloadRepaired)
	require.Zero(t, sess.callPayloadLostCount)
	sess.seenKeys.Range(func(key, _ any) bool {
		t.Errorf("%v is still kept as seen", key)
		return true
	})

	// Late work finds nothing to emit, so it walks no recipe.
	require.True(t, sess.LoadOrStoreTelemetrySeenKey("late"))
	claimed, repair := store.ClaimCallPayloadRoot("late")
	require.False(t, claimed)
	require.False(t, repair)
	require.True(t, store.CallPayloadClosureCovered("late"))
	require.True(t, store.CoverCallPayloadClosures([]string{"late"}, 0), "a walk under way doesn't start over")
}

// A provider that a context keeps past its session still serves late callers.
func TestRetiredSessionProvidersStayUsable(t *testing.T) {
	srv := newTeardownTestServer(t)
	sess, client := newCloudTestSession(t, srv, &engine.ClientMetadata{})
	ctx := engine.ContextWithClientMetadata(t.Context(), client.clientMetadata)
	ctx = telemetry.WithLoggerProvider(ctx, sess.loggerProvider)
	meter := client.meterProvider.Meter("test")
	logger := sess.loggerProvider.Logger("test")
	tracer := sess.tracerProvider.Tracer("test")
	_, open := tracer.Start(ctx, "open")
	require.NoError(t, sess.shutdownTelemetry(ctx, ctx))

	require.NotPanics(t, func() {
		open.End()
		_, late := tracer.Start(trace.ContextWithSpan(ctx, open), "late")
		late.End()
		var record otellog.Record
		record.SetBody(attribute.StringValue("late"))
		logger.Emit(ctx, record)
		telemetry.Logger(ctx, "other").Emit(ctx, record)
		gauge, err := meter.Int64Gauge("late")
		require.NoError(t, err)
		gauge.Record(ctx, 1)
		counter, err := meter.Int64Counter("late.count")
		require.NoError(t, err)
		counter.Add(ctx, 1)
	})
}
