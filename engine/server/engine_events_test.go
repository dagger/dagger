package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

type engineEventTestExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *engineEventTestExporter) Export(_ context.Context, records []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, rec := range records {
		e.records = append(e.records, rec.Clone())
	}
	return nil
}
func (*engineEventTestExporter) Shutdown(context.Context) error   { return nil }
func (*engineEventTestExporter) ForceFlush(context.Context) error { return nil }

// engineEventTestExport is an EngineEventExport over a test logger provider.
type engineEventTestExport struct {
	provider   *sdklog.LoggerProvider
	processors []sdklog.Processor
}

func (e *engineEventTestExport) Logger() log.Logger {
	return e.provider.Logger(telemetryattrs.EngineEventScope)
}
func (e *engineEventTestExport) Shutdown(ctx context.Context) error {
	return enginetel.ShutdownLoggerProvider(ctx, e.provider, e.processors...)
}

// engineEventTestServer is a server with an engine event export whose
// records the exporter keeps.
func engineEventTestServer(cache *dagql.Cache) (*Server, *engineEventTestExporter) {
	exporter := &engineEventTestExporter{}
	export := &engineEventTestExport{provider: sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exporter)))}
	return &Server{
		engineName:                "engine-a",
		engineCache:               cache,
		engineEvents:              newEngineEventEmitter(export.Logger()),
		engineEventExport:         export,
		engineEventShutdownBudget: engineEventShutdownTimeout,
	}, exporter
}

// engineTestEvent is one exported engine event.
type engineTestEvent struct {
	kind  string
	cache string
	at    time.Time
	body  []byte
}

func (e *engineEventTestExporter) events(t *testing.T) []engineTestEvent {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	var events []engineTestEvent
	for _, rec := range e.records {
		require.Equal(t, telemetryattrs.EngineEventScope, rec.InstrumentationScope().Name)
		require.Equal(t, attribute.STRING, rec.Body().Type(), "the body is a JSON string")
		attrs := map[string]string{}
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			attrs[string(kv.Key)] = kv.Value.AsString()
			return true
		})
		require.Len(t, attrs, 2, "the kind and the cache: %v", attrs)
		events = append(events, engineTestEvent{
			kind:  attrs[telemetryattrs.EngineEventAttr],
			cache: attrs[telemetryattrs.EngineCacheAttr],
			at:    rec.Timestamp(),
			body:  []byte(rec.Body().AsString()),
		})
	}
	return events
}

func decodeEngineEvent[T any](t *testing.T, event engineTestEvent) T {
	t.Helper()
	var body T
	require.NoError(t, json.Unmarshal(event.body, &body))
	return body
}

func openEngineEventTestCache(t *testing.T, path string) *dagql.Cache {
	t.Helper()
	cache, err := dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	return cache
}

// Every event carries its kind and the cache's identity and generation, is
// timed when it happened, and has its body as JSON. A prune run that dropped
// no edge sends nothing. A shared part carries its entry's replacement count
// only when it is not 0.
func TestEngineEventsCarryKindCacheAndBody(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	cache := openEngineEventTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	srv, exporter := engineEventTestServer(cache)
	named := fmt.Sprintf("%s/%d", reportedID(cache), cache.Identity().Generation)

	srv.startEngineEvents()
	first, second := time.Unix(100, 1), time.Unix(100, 2)
	srv.emitPruneEvent([]dagql.CacheRetentionDrop{{ResultID: 7, DroppedAt: first}, {ResultID: 9, DroppedAt: second}})
	srv.emitPruneEvent(nil)
	srv.emitPartsEvent([]dagql.OwedPart{
		{ResultID: 12, Part: `{"part":"snapshot"}`, Deps: []uint64{3, 4}},
		{ResultID: 13, Part: `{"part":"snapshot"}`, Deps: []uint64{3}, Replacements: 2},
	})
	srv.emitReadEvent([]dagql.PartRead{{ResultID: 12, Part: "snapshot", Session: "session"}})
	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)

	events := exporter.events(t)
	require.Len(t, events, 5)
	for _, event := range events {
		require.Equal(t, named, event.cache)
	}
	require.Equal(t, telemetryattrs.EngineEventStart, events[0].kind)
	require.Equal(t, telemetryattrs.EngineStartEvent{EngineVersion: engine.Version, EngineName: "engine-a"}, decodeEngineEvent[telemetryattrs.EngineStartEvent](t, events[0]))

	require.Equal(t, telemetryattrs.EngineEventPrune, events[1].kind)
	require.Equal(t, telemetryattrs.EnginePruneEvent{Drops: []telemetryattrs.EngineRetentionDrop{
		{ResultID: 7, DroppedAtUnixNano: first.UnixNano()},
		{ResultID: 9, DroppedAtUnixNano: second.UnixNano()},
	}}, decodeEngineEvent[telemetryattrs.EnginePruneEvent](t, events[1]))
	require.True(t, events[1].at.Equal(second), "timed at the run's last drop")

	require.Equal(t, telemetryattrs.EngineEventParts, events[2].kind)
	require.Equal(t, telemetryattrs.EnginePartsEvent{Parts: []telemetryattrs.EnginePart{
		{ResultID: 12, Part: `{"part":"snapshot"}`, Deps: []uint64{3, 4}},
		{ResultID: 13, Part: `{"part":"snapshot"}`, Deps: []uint64{3}, Replacements: 2},
	}}, decodeEngineEvent[telemetryattrs.EnginePartsEvent](t, events[2]))
	shareParts := decodeEngineEvent[struct {
		Parts []map[string]json.RawMessage `json:"parts"`
	}](t, events[2]).Parts
	require.NotContains(t, shareParts[0], "replacements")
	require.Equal(t, json.RawMessage("2"), shareParts[1]["replacements"])

	require.Equal(t, telemetryattrs.EngineEventRead, events[3].kind)
	require.Equal(t, telemetryattrs.EngineReadEvent{Reads: []telemetryattrs.EngineRead{{ResultID: 12, Part: "snapshot", Session: "session"}}}, decodeEngineEvent[telemetryattrs.EngineReadEvent](t, events[3]))

	require.Equal(t, telemetryattrs.EngineEventStop, events[4].kind)
	require.Equal(t, telemetryattrs.EngineStopEvent{Clean: true}, withoutPeak(t, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, events[4])))
	require.Zero(t, srv.engineEvents.Dropped())
}

// A clean restart keeps the cache's identity at its next generation, and the
// start reports what the restore installed, type definitions aside.
func TestEngineEventsAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	path := filepath.Join(t.TempDir(), "cache.db")

	cache := openEngineEventTestCache(t, path)
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	sessionCtx := addGCTestPersistable(t, cache, "restart", "kept", dagql.NewInt(1))
	typeDef := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "typeDef", Type: dagql.NewResultCallType(dagql.NewInt(0).Type()), ProfileSkip: true}
	_, err := cache.GetOrInitCall(sessionCtx, "restart", gcTestTypeResolver{}, &dagql.CallRequest{ResultCall: typeDef, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(dagql.NewInt(2), typeDef)
	})
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(sessionCtx, "restart"))
	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	require.Len(t, events, 2)
	firstIdentity := events[0].cache
	require.Equal(t, telemetryattrs.EngineStopEvent{Clean: true, SavedEntries: 2}, withoutPeak(t, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, events[1])))

	cache = openEngineEventTestCache(t, path)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	srv, exporter = engineEventTestServer(cache)
	srv.startEngineEvents()
	require.NoError(t, srv.engineEvents.Close(ctx))
	events = exporter.events(t)
	require.Len(t, events, 1)
	require.Equal(t, uint64(2), cache.Identity().Generation)
	require.Equal(t, reportedID(cache)+"/1", firstIdentity, "the same identity as the first process's")
	require.Equal(t, reportedID(cache)+"/2", events[0].cache)
	require.Equal(t, telemetryattrs.EngineStartEvent{EngineVersion: engine.Version, EngineName: "engine-a", Restored: true, RestoredEntries: 1}, decodeEngineEvent[telemetryattrs.EngineStartEvent](t, events[0]))
}

// A start that wipes the previous cache names it: whether the cache's own
// open wiped an unclean database, or the server's local cache reset deleted
// the database file.
func TestEngineStartNamesWipedCache(t *testing.T) {
	t.Parallel()

	// Each subtest bounds its own context once it runs: a parallel subtest
	// can wait for a slot longer than the bound.
	t.Run("unclean", func(t *testing.T) {
		t.Parallel()
		ctx := boundedContext(t)
		path := filepath.Join(t.TempDir(), "cache.db")
		cache := openEngineEventTestCache(t, path)
		wiped := cache.Identity().ID
		require.NoError(t, cache.CloseDiscardingPersistence())

		cache = openEngineEventTestCache(t, path)
		t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
		require.Equal(t, dagql.CachePersistenceResetUncleanShutdown, cache.PersistenceResetReason())
		srv, exporter := engineEventTestServer(cache)
		srv.noteWipedCacheID(cache.WipedCacheID())
		srv.startEngineEvents()
		require.NoError(t, srv.engineEvents.Close(ctx))
		events := exporter.events(t)
		require.Len(t, events, 1)
		require.Equal(t, telemetryattrs.EngineStartEvent{EngineVersion: engine.Version, EngineName: "engine-a", WipedCache: wiped}, decodeEngineEvent[telemetryattrs.EngineStartEvent](t, events[0]))
		require.NotContains(t, events[0].cache, wiped, "under a new identity")
	})

	t.Run("local cache reset", func(t *testing.T) {
		t.Parallel()
		ctx := boundedContext(t)
		root := t.TempDir()
		cache := openEngineEventTestCache(t, filepath.Join(root, "dagql-cache.db"))
		wiped := cache.Identity().ID
		require.NoError(t, cache.Close(context.Background()))

		srv := &Server{rootDir: root, workerRootDir: filepath.Join(root, "worker")}
		require.NoError(t, srv.removeLocalCacheStateOnDisk(ctx))
		require.Equal(t, wiped, srv.wipedCacheID)
		// A later wipe in the same start does not replace the first.
		srv.noteWipedCacheID("later")
		require.Equal(t, wiped, srv.wipedCacheID)
	})
}

// Each prune run the engine makes, explicit or automatic, of disk or of
// metadata, reports the edges it dropped; a run with none sends nothing.
func TestPruneEventsFromGC(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	cache := newGCTestCache(t)
	srv, exporter := engineEventTestServer(cache)
	srv.rootDir = t.TempDir()
	var cold []uint64
	addCold := func(name string) {
		sessionCtx, res := addGCTestPersistableResult(t, cache, name, name, dagql.NewInt(1))
		number, ok := dagql.CacheResultNumber(res)
		require.True(t, ok)
		cold = append(cold, number)
		require.NoError(t, cache.ReleaseSession(sessionCtx, name))
	}
	before := time.Now()

	addCold("explicitDisk")
	_, err := srv.PruneEngineLocalCacheEntries(ctx, core.EngineCachePruneOptions{})
	require.NoError(t, err)
	_, err = srv.PruneEngineLocalCacheEntries(ctx, core.EngineCachePruneOptions{})
	require.NoError(t, err)

	addCold("explicitMetadata")
	maximum, target := cache.MetadataEstimate().EstimatedBytes-1, int64(1)
	_, err = srv.PruneEngineLocalCacheEntries(ctx, core.EngineCachePruneOptions{MaxEstimatedBytes: &maximum, TargetEstimatedBytes: &target})
	require.NoError(t, err)

	addCold("automaticDisk")
	srv.workerGCPolicies = []dagqlCachePrunePolicy{{All: true}}
	require.NoError(t, srv.gcLocked(ctx, localCacheGCScheduled))
	srv.workerGCPolicies = nil

	addCold("automaticMetadata")
	srv.localCacheGCEnabled = true
	// The automatic pass removes only what no session holds, and counts the
	// removable bytes against the maximum. The memo of snapshot chains that the
	// disk passes above kept is in the estimate and in no result's credit, so the
	// maximum is under the removable bytes by one.
	estimate := cache.MetadataEstimate()
	srv.dagqlCacheMaxEstimatedBytes = estimate.EstimatedBytes - estimate.UsageChainBytes - 1
	srv.dagqlCacheTargetEstimatedBytes = 1
	require.NoError(t, srv.gcLocked(ctx, localCacheGCScheduled))
	require.NoError(t, srv.engineEvents.Close(ctx))

	events := exporter.events(t)
	require.Len(t, events, len(cold), "one event per run that dropped an edge")
	for i, event := range events {
		require.Equal(t, telemetryattrs.EngineEventPrune, event.kind)
		prune := decodeEngineEvent[telemetryattrs.EnginePruneEvent](t, event)
		require.Len(t, prune.Drops, 1)
		require.Equal(t, cold[i], prune.Drops[0].ResultID, "run %d drops its own entry's edge", i)
		require.False(t, time.Unix(0, prune.Drops[0].DroppedAtUnixNano).Before(before))
	}
}

type stalledEventExporter struct {
	engineEventTestExporter
	release chan struct{}
	once    sync.Once
}

func (e *stalledEventExporter) Export(ctx context.Context, records []sdklog.Record) error {
	e.once.Do(func() {
		select {
		case <-e.release:
		case <-ctx.Done():
		}
	})
	return e.engineEventTestExporter.Export(ctx, records)
}

// A burst of events far larger than the export processor's queue, against a
// stalled exporter, arrives whole: the processor holds the drain back instead
// of overwriting records, so the emitter's counted queue is the only place an
// event could drop, and none does.
func TestEngineEventBurstThroughBlockingExport(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	exporter := &stalledEventExporter{release: make(chan struct{})}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(enginetel.NewBlockingLogProcessor(exporter, 16, 8, time.Millisecond)))
	e := newEngineEventEmitter(provider.Logger(telemetryattrs.EngineEventScope))

	const burst = 3000
	for i := range burst {
		e.Emit(telemetryattrs.EngineEventPrune, dagql.CacheIdentity{ID: "cache", Generation: 1}, time.Unix(0, int64(i)), telemetryattrs.EnginePruneEvent{})
	}
	close(exporter.release)
	require.NoError(t, e.Close(ctx))
	require.NoError(t, provider.Shutdown(ctx))
	require.Zero(t, e.Dropped())

	exporter.mu.Lock()
	defer exporter.mu.Unlock()
	require.Len(t, exporter.records, burst)
	for i, rec := range exporter.records {
		require.Equal(t, int64(i), rec.Timestamp().UnixNano(), "in order")
	}
}

type unavailableEventExporter struct {
	shutdowns atomic.Int32
}

func (*unavailableEventExporter) Export(context.Context, []sdklog.Record) error {
	return errors.New("cloud unavailable")
}
func (e *unavailableEventExporter) Shutdown(context.Context) error {
	e.shutdowns.Add(1)
	return nil
}
func (*unavailableEventExporter) ForceFlush(context.Context) error { return nil }

// With Cloud unavailable and every queue full, the events' shutdown, the
// emitter's drain and the export's flush together, ends within one budget,
// and the export's processor stops retrying and shuts its exporter down. The
// events left undelivered are counted as dropped by then. An event emitted
// after the shutdown is dropped rather than panicking.
func TestEngineEventsShutdownWithinBudget(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	exporter := &unavailableEventExporter{}
	processor := enginetel.NewBlockingLogProcessor(exporter, 2, 1, 0)
	export := &engineEventTestExport{provider: sdklog.NewLoggerProvider(sdklog.WithProcessor(processor)), processors: []sdklog.Processor{processor}}
	srv := &Server{engineEvents: newEngineEventEmitter(export.Logger()), engineEventExport: export, engineEventShutdownBudget: 300 * time.Millisecond}
	for range 1000 {
		srv.engineEvents.Emit(telemetryattrs.EngineEventPrune, dagql.CacheIdentity{}, time.Now(), telemetryattrs.EnginePruneEvent{})
	}

	start := time.Now()
	srv.stopEngineEvents(ctx, false)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 5*time.Second, "shutdown took %s with a 300ms budget", elapsed)
	require.Greater(t, srv.engineEvents.Dropped(), uint64(900), "the undelivered events are counted by the shutdown's end")
	select {
	case <-srv.engineEvents.done:
	case <-ctx.Done():
		t.Fatal("the emitter's drain did not end after the export shut down")
	}
	require.Eventually(t, func() bool { return exporter.shutdowns.Load() == 1 }, 10*time.Second, time.Millisecond,
		"the export's exporter was not shut down")
	dropped := srv.engineEvents.Dropped()
	srv.engineEvents.Emit(telemetryattrs.EngineEventStop, dagql.CacheIdentity{}, time.Now(), telemetryattrs.EngineStopEvent{})
	require.Equal(t, dropped+1, srv.engineEvents.Dropped(), "an event after the shutdown is dropped")
}

// With the state discarded, the events' shutdown also ends with the stop's
// own deadline: its budget is part of the stop's reserve, which the final
// telemetry flushes need too.
func TestEngineEventsShutdownEndsWithTheStopWhenStateIsDiscarded(t *testing.T) {
	t.Parallel()
	processor := enginetel.NewBlockingLogProcessor(&unavailableEventExporter{}, 2, 1, 0)
	export := &engineEventTestExport{provider: sdklog.NewLoggerProvider(sdklog.WithProcessor(processor)), processors: []sdklog.Processor{processor}}
	srv := &Server{stateDiscarded: true, engineEvents: newEngineEventEmitter(export.Logger()), engineEventExport: export, engineEventShutdownBudget: DiscardedStateStopReserve}
	for range 1000 {
		srv.engineEvents.Emit(telemetryattrs.EngineEventPrune, dagql.CacheIdentity{}, time.Now(), telemetryattrs.EnginePruneEvent{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	srv.stopEngineEvents(ctx, false)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 5*time.Second, "shutdown took %s with 300ms left of the stop", elapsed)
}

// withoutPeak checks a stop event carries the process's peak memory, and
// returns it without, for comparing what is the same on every run.
func withoutPeak(t *testing.T, event telemetryattrs.EngineStopEvent) telemetryattrs.EngineStopEvent {
	t.Helper()
	require.Positive(t, event.PeakResident, "the stop says the engine's peak memory")
	event.PeakResident = 0
	return event
}

// The stop event counts the lookup misses the remote cache dropped before a
// restored part could count them, though the engine's stop has closed the
// integration, and detached the bridge that keeps the count, before it.
func TestEngineStopEventCountsUncountedMisses(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	cache := openEngineEventTestCache(t, "")
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	adapter := newTestRemoteCacheAdapter(t, cache)
	srv.remoteCacheAdapter = adapter
	adapter.StartLookups()
	sessionCtx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "misses", SessionID: "misses"})
	for i := 0; cache.TrimmedRemoteMisses() == 0; i++ {
		require.Less(t, i, 1<<17, "the miss log never filled")
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Type: dagql.NewResultCallType(dagql.NewInt(0).Type()), Field: fmt.Sprint("missed", i)}
		_, err := cache.GetOrInitCall(sessionCtx, "misses", gcTestTypeResolver{}, &dagql.CallRequest{ResultCall: frame, CacheReported: true}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewResultForCall(dagql.NewInt(int64(i)), frame)
		})
		require.NoError(t, err)
		if i%1000 == 999 {
			// Keep the lookup queue from refusing misses, as the connection does.
			_, _, err := adapter.TakeLookupMisses(t.Context(), 1000, 0)
			require.NoError(t, err)
		}
	}
	uncounted := cache.TrimmedRemoteMisses()
	adapter.close(errors.New("stopping"))
	require.Zero(t, cache.TrimmedRemoteMisses(), "the detached bridge's count is gone from the cache")
	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	stop := events[len(events)-1]
	require.Equal(t, telemetryattrs.EngineEventStop, stop.kind)
	require.Equal(t, uncounted, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, stop).UncountedMisses)
}

// The stop event counts the uploads that only a second send got to the blob
// store, by the connection the first send had.
func TestEngineStopEventCountsUploadsKeptByResend(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	for _, tc := range []struct {
		name string
		kept []string
		want map[string]uint64
	}{
		{name: "one on a reused connection and one on a new one", kept: []string{remotecache.UploadConnReused, remotecache.UploadConnNew}, want: map[string]uint64{"reused": 1, "new": 1}},
		{name: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := openEngineEventTestCache(t, "")
			srv, exporter := engineEventTestServer(cache)
			srv.startEngineEvents()
			adapter := newTestRemoteCacheAdapter(t, cache)
			srv.remoteCacheAdapter = adapter
			for _, connection := range tc.kept {
				adapter.UploadKeptByResend(connection)
			}
			require.NoError(t, cache.Close(ctx))
			srv.stopEngineEvents(ctx, true)
			events := exporter.events(t)
			stop := events[len(events)-1]
			require.Equal(t, telemetryattrs.EngineEventStop, stop.kind)
			require.Equal(t, tc.want, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, stop).UploadsKeptByResend)
			if tc.want == nil {
				require.NotContains(t, string(stop.body), "uploadsKeptByResend")
			}
		})
	}
}

// The stop event carries what the cache volume filler was offered and filled:
// the counts of its stop line. Cloud reads them from the event, because an
// engine's log lines do not reach Cloud.
func TestEngineStopEventCarriesTheCacheVolumeFillCounts(t *testing.T) {
	logs := captureLogs(t, nil)
	ctx := boundedContext(t)
	cache := openEngineEventTestCache(t, "")
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	adapter := newTestRemoteCacheAdapter(t, cache)
	srv.remoteCacheAdapter = adapter
	env := newFillerEnv(t)
	adapter.fills = env.filler

	// The volumes the service offers differ in size, the one that a step mounts
	// the smaller, so that the counts say which of the fills they count.
	var copies []protocol.VolumeCopy
	var names []protocol.VolumeName
	random := rand.New(rand.NewPCG(1, 2))
	for _, v := range []struct {
		key  string
		size int
	}{{"go-build", 3_000}, {"go-mod", 5_000}, {"uv-cache", 40_000}, {"cargo-home", 5_000}} {
		name := protocol.VolumeName{Key: v.key, Platform: "linux/amd64"}
		data := make([]byte, v.size)
		for i := range data {
			data[i] = byte(random.Uint64())
		}
		c := savedCopyOf(t, name, "run 7", map[string]string{"data": string(data)})
		names, copies = append(names, name), append(copies, c)
	}
	// cargo-home is on the engine before the service offers it.
	there, err := env.store.Acquire(env.ctx, volumeIdentity(names[3]), true, nil)
	require.NoError(t, err)
	there.Release()
	// The service's store serves each object but go-mod's packs, which fail
	// after its manifest, and the engine counts what it read.
	var read atomic.Int64
	var readOf [4]atomic.Int64
	g := &fileGetter{gate: make(chan struct{})}
	get := func(ctx context.Context, a dagql.BlobAddress, off int64, p []byte) error {
		if slices.ContainsFunc(copies[1].Objects[1:], func(o protocol.VolumeObject) bool { return o.Address.URL == a.URL }) {
			return errors.New("the blob store failed")
		}
		if err := g.get(ctx, a, off, p); err != nil {
			return err
		}
		read.Add(int64(len(p)))
		for i, c := range copies {
			if slices.ContainsFunc(c.Objects, func(o protocol.VolumeObject) bool { return o.Address.URL == a.URL }) {
				readOf[i].Add(int64(len(p)))
			}
		}
		return nil
	}
	env.filler.fill(copies, get)
	// The engine reconnects and the service offers the volumes again, while its
	// fills are reading.
	env.filler.fill(copies, get)
	close(g.gate)
	require.NoError(t, env.filler.wait(env.ctx))
	// go-build, filled, is mounted by a step. uv-cache, filled, is not, and the
	// engine's garbage collection removes both volumes before it stops.
	r := <-env.step(names[0], nil)
	require.NoError(t, r.err)
	r.pin.Release()
	_, err = env.store.Collect(env.ctx, cachevolumedir.Policy{All: true})
	require.NoError(t, err)
	require.NoError(t, env.store.WaitRemovals(env.ctx))
	require.NoError(t, env.filler.stop(env.ctx))
	require.Positive(t, read.Load())

	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	stop := decodeEngineEvent[telemetryattrs.EngineStopEvent](t, events[len(events)-1])
	// go-build was mounted, go-mod failed, and uv-cache is the fill that was of no use.
	require.Positive(t, readOf[0].Load())
	require.Greater(t, readOf[2].Load(), readOf[0].Load()*2, "the unmounted fill is the larger, so that bytes of the wrong fill are told apart")
	require.Positive(t, readOf[1].Load(), "go-mod's manifest was read before its packs failed")
	require.Zero(t, readOf[3].Load(), "cargo-home was on the engine already")
	want := telemetryattrs.EngineVolumeFills{Offered: 4, Started: 3, Unmounted: 1, UnmountedBytes: readOf[2].Load(), DownloadedBytes: read.Load()}
	require.Equal(t, want, stop.VolumeFills, "four volumes offered twice, three of them filled (go-build, go-mod whose packs failed, uv-cache), one of those mounted and one failed, and the unmounted one's removal leaves it counted")
	stops := logs.records(t, "cache volume copies at the engine's stop")
	require.Len(t, stops, 1)
	require.EqualValues(t, want.Offered, stops[0]["offered"])
	require.EqualValues(t, want.Started, stops[0]["started"])
	require.EqualValues(t, want.Unmounted, stops[0]["unmounted"])
	require.EqualValues(t, want.DownloadedBytes, stops[0]["downloadedBytes"])
	require.EqualValues(t, want.UnmountedBytes, stops[0]["unmountedBytes"])
	require.Greater(t, want.DownloadedBytes, want.UnmountedBytes, "the bytes of the other fills are in the total only")
}

// The stop event carries, for each restored file, its parts' own stages
// and its window, and for the engine, its lookups' waits for the graph lock
// and its first uses by path.
func TestEngineStopEventCarriesWhereLandingTimeWent(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	cache := openEngineEventTestCache(t, "")
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	adapter := newTestRemoteCacheAdapter(t, cache)
	srv.remoteCacheAdapter = adapter
	adapter.Restored(remotecache.RestoreReport{
		Check: "test-base", Kind: "whole", Digest: digest.FromString("whole"), Arrived: time.Unix(100, 0), Ended: time.Unix(102, 0),
		Parts: []remotecache.RestoredPartReport{{
			Records: 3, Committed: time.Unix(101, 0),
			Decode: time.Millisecond, Prepare: 2 * time.Millisecond, Commit: 3 * time.Millisecond, PriorityWait: 4 * time.Millisecond,
			PrepareLockWait: 5 * time.Millisecond, PrepareLockWaits: map[string]time.Duration{"part": 5 * time.Millisecond},
			DecodeWait: 6 * time.Millisecond, Precheck: 7 * time.Millisecond,
		}},
		Window: &remotecache.RestoreWindow{
			Wall: time.Second, CPU: 2 * time.Second, GCCPU: 300 * time.Millisecond, GCAssist: 100 * time.Millisecond, GCCycles: 2,
			SchedWaits: 40, SchedWait: 5 * time.Millisecond, RunqWait: 7 * time.Millisecond, RunqWaitKnown: true,
			LookupLockWaits: map[string]dagql.LockWaitStats{"part": {Waits: 2, Total: 6 * time.Millisecond}},
			FirstUses:       map[string]dagql.FirstUsePath{"part": {Prepared: 9, Total: 8 * time.Millisecond}},
		},
	})
	// The head ended first, though its report came in after the whole's.
	adapter.Restored(remotecache.RestoreReport{Check: "test-base", Kind: "head", Digest: digest.FromString("head"), Arrived: time.Unix(100, 0), Ended: time.Unix(101, 0), Window: &remotecache.RestoreWindow{Wall: time.Second}})
	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	stop := decodeEngineEvent[telemetryattrs.EngineStopEvent](t, events[len(events)-1])
	require.Len(t, stop.Restores, 2)
	require.Equal(t, []string{"head", "whole"}, []string{stop.Restores[0].Kind, stop.Restores[1].Kind}, "in the order they ended")
	require.Equal(t, time.Unix(102, 0).UnixNano(), stop.Restores[1].Ended)
	require.Equal(t, []telemetryattrs.EngineRestorePart{{
		Records: 3, Committed: time.Unix(101, 0).UnixNano(),
		Decode: int64(time.Millisecond), Prepare: int64(2 * time.Millisecond), Commit: int64(3 * time.Millisecond), PriorityWait: int64(4 * time.Millisecond),
		PrepareLockWait: int64(5 * time.Millisecond), PrepareLockWaits: map[string]int64{"part": int64(5 * time.Millisecond)},
		DecodeWait: int64(6 * time.Millisecond), Precheck: int64(7 * time.Millisecond),
	}}, stop.Restores[1].Parts)
	runq := int64(7 * time.Millisecond)
	require.Equal(t, &telemetryattrs.EngineRestoreWindow{
		Wall: int64(time.Second), CPU: int64(2 * time.Second), GCCPU: int64(300 * time.Millisecond), GCAssist: int64(100 * time.Millisecond), GCCycles: 2,
		SchedWaits: 40, SchedWait: int64(5 * time.Millisecond), RunqWait: &runq,
		LookupLockWaits: map[string]telemetryattrs.EngineLockWaits{"part": {Waits: 2, Total: int64(6 * time.Millisecond)}},
		FirstUses:       map[string]telemetryattrs.EngineFirstUsePath{"part": {Prepared: 9, Total: int64(8 * time.Millisecond)}},
	}, stop.Restores[1].Window)
	require.Equal(t, &telemetryattrs.EngineRestoreWindow{Wall: int64(time.Second)}, stop.Restores[0].Window, "a run-queue wait that couldn't be read is absent, not 0")

	require.Equal(t, telemetryattrs.EngineLookupLockWaits{
		Landing: map[string]telemetryattrs.EngineLockWaits{"restore": {Waits: 1, Total: 5, Longest: 5}},
	}, engineLookupLockWaits(dagql.LookupLockWaits{Landing: map[string]dagql.LockWaitStats{"restore": {Waits: 1, Total: 5, Longest: 5}}}))
	require.Equal(t, map[string]telemetryattrs.EngineFirstUsePath{"lookup": {Prepared: 2, Total: 9, Longest: 7}},
		engineFirstUsePaths(map[string]dagql.FirstUsePath{"lookup": {Prepared: 2, Total: 9, Longest: 7}}))
}
