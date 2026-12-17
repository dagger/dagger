package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	"github.com/dagger/dagger/internal/buildkit/util/network"
)

func TestGracefulStopReturnsEarlierShutdownErrors(t *testing.T) {
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	// GracefulStop used to collect this close error and then drop it.
	srv.engineUtilOpts = &engineutil.Opts{NetworkProviders: map[pb.NetMode]network.Provider{pb.NetMode_UNSET: failingNetworkProvider{}}}
	err := srv.GracefulStop(boundedContext(t))
	require.ErrorIs(t, err, errNetworkProviderClose)
}

func TestGracefulStopWithDiscardedStateSkipsStateWork(t *testing.T) {
	// with state.discarded, the stop does no work on the state directory,
	// which goes with the engine: it doesn't wait for a garbage collection
	// that's running, save the cache, close the metadata DBs or release the
	// network namespaces
	path := filepath.Join(t.TempDir(), "cache.db")
	srv := newGracefulStopServer(t, path)
	srv.stateDiscarded = true
	provider := &closeCountingNetworkProvider{}
	srv.engineUtilOpts = &engineutil.Opts{NetworkProviders: map[pb.NetMode]network.Provider{pb.NetMode_UNSET: provider}}
	// a scheduled collection is running, and won't finish before the stop
	srv.gcmu.Lock()
	var unlockOnce sync.Once
	unlockGC := func() { unlockOnce.Do(srv.gcmu.Unlock) }
	t.Cleanup(unlockGC)

	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.GracefulStop(stopCtx) }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		// let the stop finish before the test's directories go
		unlockGC()
		<-stopped
		t.Fatal("the stop waited for the running garbage collection")
	}

	require.Zero(t, provider.closes.Load(), "the stop released the network namespaces")
	require.NoError(t, srv.containerdMetaBoltDB.Update(func(*bolt.Tx) error { return nil }), "the stop closed the metadata DBs")
	reopened, err := dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.CloseDiscardingPersistence()) }()
	require.Equal(t, dagql.CachePersistenceResetUncleanShutdown, reopened.PersistenceResetReason(), "the stop saved the cache")
}

func TestGracefulStopWithDiscardedStateKeepsWhatOutlivesTheEngine(t *testing.T) {
	// with state.discarded, what outlives the engine still happens within
	// a CI-sized stop budget: the export in progress lands, the engine's
	// stop reaches its event export, and the cache volume directory is
	// collected within its capacity and given up for the next engine
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	srv.stateDiscarded = true
	srv.localCacheGCEnabled = true
	exporter := &engineEventTestExporter{}
	export := &engineEventTestExport{provider: sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exporter)))}
	srv.engineEvents = newEngineEventEmitter(export.Logger())
	srv.engineEventExport = export
	srv.engineEventShutdownBudget = engineEventShutdownTimeout

	// three volumes of 1 MiB, the oldest first, in a directory provisioned
	// for 3 MiB: its collection keeps them within 80% of that
	const mib = 1 << 20
	dir := filepath.Join(t.TempDir(), "cache-volumes")
	var clock atomic.Int64
	store, err := cachevolumedir.Open(dir, cachevolumedir.Options{EngineVersion: "test", Now: func() time.Time {
		return time.Unix(clock.Add(60), 0)
	}})
	require.NoError(t, err)
	srv.cacheVolumeDir = store
	srv.cacheVolumesCfg.CapacityBytes = 3 * mib
	for _, key := range []string{"old", "mid", "new"} {
		pin, err := store.Acquire(t.Context(), cachevolumedir.Identity{Key: key}, true, func(context.Context, string) error { return nil })
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(pin.Path(), "f"), make([]byte, mib), 0o644))
		pin.Release()
	}

	release := make(chan struct{})
	exported := slowExport(t, srv, release)
	// CI's stop budget is 50s; this one is shorter than the 30s that the
	// later phases of a stop on kept state reserve for themselves
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv.BeginGracefulStop()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.GracefulStop(ctx) }()
	select {
	case err := <-exported:
		t.Fatalf("the export ended when the stop began: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-exported, "the export didn't land")
	require.NoError(t, <-stopped)

	var stops []telemetryattrs.EngineStopEvent
	for _, event := range exporter.events(t) {
		if event.kind == telemetryattrs.EngineEventStop {
			stops = append(stops, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, event))
		}
	}
	require.Len(t, stops, 1)
	require.False(t, stops[0].Clean, "the stop reports that it saved nothing")
	require.Zero(t, stops[0].SavedEntries, "the stop reports that it saved nothing")

	require.True(t, store.Closed(), "the directory wasn't given up")
	next, err := cachevolumedir.Open(dir, cachevolumedir.Options{EngineVersion: "test"})
	require.NoError(t, err)
	defer func() { require.NoError(t, next.Close()) }()
	entries, _, err := next.Usage(t.Context())
	require.NoError(t, err)
	var keys []string
	for _, e := range entries {
		keys = append(keys, e.Identity.Key)
	}
	require.ElementsMatch(t, []string{"mid", "new"}, keys, "the next engine doesn't get the volumes within their capacity")
}

func TestStopDoesntWaitForCacheVolumeDeletions(t *testing.T) {
	// the stop collects the cache volume directory within its capacity,
	// whether it keeps its state or not, but doesn't wait for the deletions it
	// starts: the directory's next owner finishes them in the background
	for _, discarded := range []bool{true, false} {
		t.Run(fmt.Sprintf("discarded=%t", discarded), func(t *testing.T) {
			srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
			srv.stateDiscarded = discarded
			srv.localCacheGCEnabled = true

			const mib = 1 << 20
			dir := filepath.Join(t.TempDir(), "cache-volumes")
			held := make(chan struct{})
			t.Cleanup(func() { close(held) })
			var clock atomic.Int64
			store, err := cachevolumedir.Open(dir, cachevolumedir.Options{
				EngineVersion: "test",
				Now:           func() time.Time { return time.Unix(clock.Add(60), 0) },
				RemoveAll: func(path string) error {
					<-held
					return os.RemoveAll(path)
				},
			})
			require.NoError(t, err)
			srv.cacheVolumeDir = store
			srv.cacheVolumesCfg.CapacityBytes = 3 * mib
			for _, key := range []string{"old", "mid", "new"} {
				pin, err := store.Acquire(t.Context(), cachevolumedir.Identity{Key: key}, true, func(context.Context, string) error { return nil })
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(pin.Path(), "f"), make([]byte, mib), 0o644))
				pin.Release()
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			srv.BeginGracefulStop()
			start := time.Now()
			require.NoError(t, srv.GracefulStop(ctx))
			require.Less(t, time.Since(start), 5*time.Second, "the stop waited for the deletion it started")
			require.True(t, store.Closed(), "the directory wasn't given up")

			next, err := cachevolumedir.Open(dir, cachevolumedir.Options{EngineVersion: "test"})
			require.NoError(t, err)
			defer func() { require.NoError(t, next.Close()) }()
			entries, _, err := next.Usage(t.Context())
			require.NoError(t, err)
			var keys []string
			for _, e := range entries {
				keys = append(keys, e.Identity.Key)
			}
			require.ElementsMatch(t, []string{"mid", "new"}, keys, "the stop didn't collect the directory within its capacity")
			require.NoError(t, next.WaitRemovals(t.Context()))
			trash, err := os.ReadDir(filepath.Join(dir, "v1", "trash"))
			require.NoError(t, err)
			require.Empty(t, trash, "the next owner didn't finish the deletion")
		})
	}
}

// A stop that keeps its state neither prunes the dagql cache nor collects
// snapshot garbage: either can take longer than the stop's whole budget (the
// prune sizes what the sessions wrote first), and a stop out of time saves
// nothing. The next engine's first pass does both.
func TestGracefulStopWithKeptStateDoesntPruneOrCollectGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	srv := newGracefulStopServer(t, path)
	srv.localCacheGCEnabled = true
	// the disk policy prunes everything released, and the dagql cache is over
	// its maximum
	srv.workerGCPolicies = []dagqlCachePrunePolicy{{All: true}}
	srv.dagqlCacheMaxEstimatedBytes = 2
	srv.dagqlCacheTargetEstimatedBytes = 1
	// a prune sizes this result for as long as its context allows
	walk := &blockingSize{Int: dagql.NewInt(1), started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { walk.releaseOnce.Do(func() { close(walk.release) }) })
	for i, value := range []dagql.Typed{walk, dagql.NewInt(2)} {
		session := fmt.Sprintf("released-%d", i)
		ctx := addGCTestPersistable(t, srv.engineCache, session, fmt.Sprintf("releasedRoot%d", i), value)
		require.NoError(t, srv.engineCache.ReleaseSession(ctx, session))
	}
	retained := srv.engineCache.EntryStats().RetainedCalls

	store := testutil.NewStore(t)
	garbage := newSnapshotGarbage(store.DB, store.Manager)
	require.NoError(t, garbage.CollectIfPending(t.Context()))
	released, owner := store.Build(t, nil, "released", "released data")
	releasedID := released.SnapshotID()
	require.NoError(t, released.Release(t.Context()))
	require.NoError(t, store.Manager.RemoveLease(t.Context(), owner))
	require.True(t, garbage.pending.Load())
	srv.snapshotGarbage = garbage

	start := time.Now()
	require.NoError(t, srv.GracefulStop(boundedContext(t)))
	require.Less(t, time.Since(start), 5*time.Second, "the stop took as long as a prune")

	select {
	case <-walk.started:
		t.Fatal("the stop sized what a prune would remove")
	default:
	}
	require.True(t, garbage.pending.Load(), "the stop collected snapshot garbage")
	requireSnapshotExists(t, store, releasedID)

	// what the stop saved holds everything the cache retained, so the next
	// engine reads it
	require.GreaterOrEqual(t, srv.engineCache.PersistedResults(), retained, "the stop pruned the cache")
	reopened, err := dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.CloseDiscardingPersistence()) }()
	require.Equal(t, dagql.CachePersistenceResetNone, reopened.PersistenceResetReason())
}

func TestGracefulStopEndsTheRunningGC(t *testing.T) {
	// a stop abandons a garbage collection that's running, whether the state
	// is kept or discarded: a pass sizing what a session wrote ends when the
	// stop begins, publishing nothing
	for _, discarded := range []bool{false, true} {
		t.Run(fmt.Sprintf("discarded=%t", discarded), func(t *testing.T) {
			srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
			srv.stateDiscarded = discarded
			srv.workerGCPolicies = []dagqlCachePrunePolicy{{All: true}}
			walk := &blockingSize{Int: dagql.NewInt(1), started: make(chan struct{}), release: make(chan struct{})}
			sessionCtx := addGCTestPersistable(t, srv.engineCache, "walk", "walkedRoot", walk)
			require.NoError(t, srv.engineCache.ReleaseSession(sessionCtx, "walk"))
			retained := srv.engineCache.EntryStats().RetainedCalls

			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.gc()
			}()
			t.Cleanup(func() {
				walk.releaseOnce.Do(func() { close(walk.release) })
				<-done
			})
			select {
			case <-walk.started:
			case <-time.After(10 * time.Second):
				t.Fatal("the pass sized nothing")
			}
			srv.BeginGracefulStop()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the pass goes on after the stop began")
			}
			require.Equal(t, retained, srv.engineCache.EntryStats().RetainedCalls, "the abandoned pass pruned")
		})
	}
}

// A pass the stop abandons after it removed results leaves their memory for
// the engine's exit: the return copies databases and runs FreeOSMemory while
// the pass holds gcmu, which the stop waits for.
func TestGracefulStopSkipsTheMemoryReturnOfAnAbandonedPass(t *testing.T) {
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	srv.localCacheGCEnabled = true
	returns := countMemoryReturns(srv)
	// the stop begins while the pass releases the first result it removes
	for i := range 2 {
		session := fmt.Sprintf("abandoned-%d", i)
		ctx := addGCTestPersistable(t, srv.engineCache, session, fmt.Sprintf("abandoned%d", i),
			&stopOnRelease{Int: dagql.NewInt(i + 1), stop: srv.BeginGracefulStop})
		require.NoError(t, srv.engineCache.ReleaseSession(ctx, session))
	}
	// the two released results weigh more than the maximum
	srv.dagqlCacheMaxEstimatedBytes = 2
	srv.dagqlCacheTargetEstimatedBytes = 1
	retained := srv.engineCache.EntryStats().RetainedCalls

	srv.gc()

	require.True(t, srv.isShuttingDown())
	require.Less(t, srv.engineCache.EntryStats().RetainedCalls, retained, "the pass removed nothing")
	require.NotZero(t, srv.engineCache.EntryStats().RetainedCalls, "the pass went on after the stop began")
	require.Zero(t, returns.Load(), "the abandoned pass returned memory")
}

// stopOnRelease is a cached value that begins the engine's stop when the cache
// releases it.
type stopOnRelease struct {
	dagql.Int
	stop func()
}

func (v *stopOnRelease) OnRelease(context.Context) error {
	v.stop()
	return nil
}

// blockingSize is a cached value whose sizing, like the walk of a large
// directory on a busy disk, ends only when its context does.
type blockingSize struct {
	dagql.Int
	started     chan struct{}
	startedOnce sync.Once
	release     chan struct{}
	releaseOnce sync.Once
}

func (*blockingSize) CacheUsageIdentities() []string { return []string{"walked-snapshot"} }

func (v *blockingSize) CacheUsageSize(ctx context.Context, _ dagql.CacheUsageSizeProvider, _ string) (int64, bool, error) {
	v.startedOnce.Do(func() { close(v.started) })
	select {
	case <-ctx.Done():
		return 0, false, ctx.Err()
	case <-v.release:
		return 1, true, nil
	}
}

var errNetworkProviderClose = errors.New("network provider close failed")

type failingNetworkProvider struct{}

func (failingNetworkProvider) New(context.Context, string) (network.Namespace, error) {
	return nil, errors.New("unused")
}
func (failingNetworkProvider) Close() error { return errNetworkProviderClose }

// closeCountingNetworkProvider counts its closes.
type closeCountingNetworkProvider struct {
	closes atomic.Int64
}

func (*closeCountingNetworkProvider) New(context.Context, string) (network.Namespace, error) {
	return nil, errors.New("unused")
}

func (p *closeCountingNetworkProvider) Close() error {
	p.closes.Add(1)
	return nil
}
