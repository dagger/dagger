package dagql

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/stretchr/testify/require"
)

// restartLeaseFixture is a saved cache, closed cleanly, with one persisted
// result that owns a chain of two snapshots and their blobs.
type restartLeaseFixture struct {
	store   *testutil.Store
	ctx     context.Context
	dbPath  string
	leaseID string
	parent  string
	child   string
	held    []leases.Resource
}

func newRestartLeaseFixture(t *testing.T) *restartLeaseFixture {
	t.Helper()
	store := testutil.NewStore(t)
	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	cache, err := NewCache(ctx, dbPath, store.Manager, nil)
	require.NoError(t, err)

	parent, parentOwner := store.Build(t, nil, "parent", "parent content")
	child, childOwner := store.Build(t, parent, "child", "child content")
	res, err := cache.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
		ResultCall: &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType((&persistSnapshotValue{}).Type()),
			Field: "restart-lease",
		},
		IsPersistable: true,
	}, func(context.Context) (AnyResult, error) {
		return cacheTestPlainResult(&persistSnapshotValue{Name: "x", SnapshotID: child.SnapshotID()}), nil
	})
	require.NoError(t, err)
	require.NoError(t, cache.SyncResultSnapshotOwnerLeases(ctx, res))
	// The export records the chain's blobs, which the owner lease then holds.
	chain, err := child.ExportChain(ctx, config.RefConfig{Compression: compression.New(compression.Uncompressed)})
	require.NoError(t, err)
	require.NoError(t, chain.Release(ctx))

	f := &restartLeaseFixture{
		store:   store,
		ctx:     ctx,
		dbPath:  dbPath,
		leaseID: resultSnapshotLeaseID(res.cacheSharedResult().id, "snapshot"),
		parent:  parent.SnapshotID(),
		child:   child.SnapshotID(),
	}
	f.held = f.resources(t, f.leaseID)
	require.Len(t, f.held, 4, "two snapshots and their blobs")

	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))
	require.NoError(t, child.Release(ctx))
	require.NoError(t, parent.Release(ctx))
	require.NoError(t, store.Manager.RemoveLease(ctx, childOwner))
	require.NoError(t, store.Manager.RemoveLease(ctx, parentOwner))
	return f
}

// resources returns what the lease holds, or nil when there is no lease.
func (f *restartLeaseFixture) resources(t *testing.T, leaseID string) []leases.Resource {
	t.Helper()
	held, err := f.store.Leases.ListResources(context.Background(), leases.Lease{ID: leaseID})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return held
}

// restart opens the saved cache on a new snapshot manager, and returns it with
// the number of snapshot metadata commits the open made.
func (f *restartLeaseFixture) restart(t *testing.T) (*Cache, int64) {
	t.Helper()
	f.store.Reload(t)
	var commits atomic.Int64
	f.store.DB.RegisterMutationCallback(func(bool) { commits.Add(1) })
	cache, err := NewCache(f.ctx, f.dbPath, f.store.Manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	return cache, commits.Load()
}

// requireRestored checks that the restart kept the store and that the result's
// lease holds what it did when the cache was saved.
func (f *restartLeaseFixture) requireRestored(t *testing.T, cache *Cache) {
	t.Helper()
	require.Equal(t, CachePersistenceResetNone, cache.PersistenceResetReason())
	require.ElementsMatch(t, f.held, f.resources(t, f.leaseID))
	f.store.GC(t)
	for _, snapshotID := range []string{f.parent, f.child} {
		_, err := f.store.Snapshots.Stat(context.Background(), snapshotID)
		require.NoError(t, err)
	}
}

// A restart reads the owner leases a clean stop left and writes none of them.
func TestCacheRestartWritesNoIntactOwnerLease(t *testing.T) {
	t.Parallel()
	f := newRestartLeaseFixture(t)
	cache, commits := f.restart(t)
	require.Zero(t, commits)
	f.requireRestored(t, cache)
}

func TestCacheRestartAttachesMissingOwnerLease(t *testing.T) {
	t.Parallel()
	f := newRestartLeaseFixture(t)
	require.NoError(t, f.store.Leases.Delete(context.Background(), leases.Lease{ID: f.leaseID}))
	cache, _ := f.restart(t)
	f.requireRestored(t, cache)
}

// A lease that lacks an ancestor's snapshot, or a blob, gets it back.
func TestCacheRestartRepairsOwnerLeaseResources(t *testing.T) {
	t.Parallel()
	for name, missing := range map[string]func(*restartLeaseFixture, leases.Resource) bool{
		"ancestor": func(f *restartLeaseFixture, r leases.Resource) bool { return r.ID == f.parent },
		"blob":     func(_ *restartLeaseFixture, r leases.Resource) bool { return r.Type == "content" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartLeaseFixture(t)
			removed := 0
			for _, resource := range f.held {
				if missing(f, resource) {
					require.NoError(t, f.store.Leases.DeleteResource(context.Background(), leases.Lease{ID: f.leaseID}, resource))
					removed++
				}
			}
			require.Positive(t, removed)
			cache, _ := f.restart(t)
			f.requireRestored(t, cache)
		})
	}
}

// A result lease that no restored result owns is removed, and no other lease.
func TestCacheRestartRemovesStaleOwnerLease(t *testing.T) {
	t.Parallel()
	f := newRestartLeaseFixture(t)
	const stale, other = "dagql/result/999999/snapshot", "not-a-result-lease"
	require.NoError(t, f.store.Manager.AttachLease(context.Background(), stale, f.child))
	require.NoError(t, f.store.Manager.AttachLease(context.Background(), other, f.child))
	cache, _ := f.restart(t)
	require.Nil(t, f.resources(t, stale))
	require.NotEmpty(t, f.resources(t, other))
	f.requireRestored(t, cache)
}

// A lease that still names a snapshot that is gone is not taken for whole:
// the import fails.
func TestCacheRestartFailsOnGoneSnapshot(t *testing.T) {
	t.Parallel()
	f := newRestartLeaseFixture(t)
	// The store's own snapshotter refuses removals, which leave it to GC.
	nsCtx := namespaces.WithNamespace(context.Background(), testutil.Namespace)
	snapshotter := f.store.DB.Snapshotter("native")
	var views []string
	require.NoError(t, snapshotter.Walk(nsCtx, func(_ context.Context, info snapshots.Info) error {
		if info.Parent == f.child {
			views = append(views, info.Name)
		}
		return nil
	}))
	for _, key := range append(views, f.child) {
		require.NoError(t, snapshotter.Remove(nsCtx, key))
	}
	cache, _ := f.restart(t)
	require.Equal(t, CachePersistenceResetImportFailure, cache.PersistenceResetReason())
}
