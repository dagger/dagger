package dagql

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

// After a restart, a result that borrows a dependency's snapshot gets no lease
// of its own, and the snapshot stays for as long as the two results do.
func TestCacheRestartLeavesBorrowedSnapshotToItsDependency(t *testing.T) {
	t.Parallel()
	// A restart before borrowed links were marked attached a lease for each.
	for name, leftover := range map[string]bool{"clean": false, "lease an earlier restart attached": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testCacheRestartBorrowedSnapshot(t, leftover)
		})
	}
}

func testCacheRestartBorrowedSnapshot(t *testing.T, leftover bool) {
	store := testutil.NewStore(t)
	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	cache, err := NewCache(ctx, dbPath, store.Manager, nil)
	require.NoError(t, err)

	ref, refOwner := store.Build(t, nil, "file", "borrowed content")
	snapshotID := ref.SnapshotID()
	publish := func(field string, persistable bool) AnyResult {
		res, err := cache.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
			ResultCall: &ResultCall{
				Kind:  ResultCallKindField,
				Type:  NewResultCallType((&persistSnapshotValue{}).Type()),
				Field: field,
			},
			IsPersistable: persistable,
		}, func(context.Context) (AnyResult, error) {
			return cacheTestPlainResult(&persistSnapshotValue{Name: field, SnapshotID: snapshotID}), nil
		})
		require.NoError(t, err)
		return res
	}
	// Only the borrower is retained, and it retains its lender.
	lender := publish("restart-lender", false)
	borrower := publish("restart-borrower", true)
	require.NoError(t, cache.AddExplicitDependency(ctx, borrower, lender, "test"))
	require.NoError(t, cache.SyncResultSnapshotOwnerLeases(ctx, lender))
	require.NoError(t, cache.SyncResultSnapshotOwnerLeases(ctx, borrower))
	borrowerID := borrower.cacheSharedResult().id
	lenderLease := resultSnapshotLeaseID(lender.cacheSharedResult().id, "snapshot")
	borrowerLease := resultSnapshotLeaseID(borrowerID, "snapshot")

	resultLeases := func() []string {
		list, err := store.Leases.List(context.Background())
		require.NoError(t, err)
		var ids []string
		for _, lease := range list {
			if strings.HasPrefix(lease.ID, "dagql/result/") {
				ids = append(ids, lease.ID)
			}
		}
		return ids
	}
	held := func(leaseID string) bool { return slices.Contains(resultLeases(), leaseID) }
	require.True(t, held(lenderLease))
	require.False(t, held(borrowerLease))

	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))
	require.NoError(t, ref.Release(ctx))
	require.NoError(t, store.Manager.RemoveLease(ctx, refOwner))
	if leftover {
		require.NoError(t, store.Manager.AttachLease(ctx, borrowerLease, snapshotID))
	}

	store.Reload(t)
	var commits atomic.Int64
	store.DB.RegisterMutationCallback(func(bool) { commits.Add(1) })
	cache, err = NewCache(ctx, dbPath, store.Manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	require.Equal(t, CachePersistenceResetNone, cache.PersistenceResetReason())
	if leftover {
		require.EqualValues(t, 1, commits.Load(), "the removal of the leftover lease")
	} else {
		require.Zero(t, commits.Load())
	}
	require.True(t, held(lenderLease))
	require.False(t, held(borrowerLease))

	// The mark is what the sync would set, so the sync changes nothing and
	// the next save has nothing to write for the row.
	res := cache.resultsByID[borrowerID]
	links := res.loadSnapshotOwnerLinks()
	require.Len(t, links, 1)
	require.True(t, links[0].Borrowed)
	revision := res.loadPayloadState().payloadRevision
	restored := commits.Load()
	require.NoError(t, cache.syncResultSnapshotLeases(ctx, res))
	require.Equal(t, revision, res.loadPayloadState().payloadRevision)
	require.Equal(t, restored, commits.Load())

	present := func() bool {
		store.GC(t)
		_, err := store.Snapshots.Stat(context.Background(), snapshotID)
		if cerrdefs.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	require.True(t, present())
	opened, err := store.Manager.GetBySnapshotID(ctx, snapshotID, bkcache.NoUpdateLastUsed)
	require.NoError(t, err)
	require.NoError(t, opened.Release(ctx))

	_, err = cache.Prune(ctx, []CachePrunePolicy{{All: true}})
	require.NoError(t, err)
	require.Zero(t, cache.Size())
	require.False(t, held(lenderLease))
	require.False(t, present())
	require.Empty(t, resultLeases())
}

// A link that a restart marks borrowed gets its lease when the result later
// has to own the snapshot.
//
// It does not run in parallel: it shares persistRetryDecodeSnapshotID, which
// names the snapshot of every persistRetryDecodeObj, with the decode tests.
func TestCacheRestartBorrowedSnapshotLinkBecomesOwned(t *testing.T) {
	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	const snapshotID = "restart-shared-snapshot"
	persistRetryDecodeSnapshotID.Store(snapshotID)

	cacheA, err := NewCache(ctx, dbPath, &fakeSnapshotManager{}, nil)
	require.NoError(t, err)
	srvA := newPersistRetryDecodeTestServer()
	rootCtx := ContextWithCall(ctx, &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType((&persistCodecRoot{}).Type()),
		Field: "restart-borrowed-root",
	})
	rootCtx = srvToContext(ContextWithCache(rootCtx, cacheA), srvA)
	var borrower ObjectResult[*persistRetryDecodeObj]
	require.NoError(t, srvA.Select(rootCtx, srvA.root, &borrower, Selector{Field: "objRetryDecode"}))
	lender, err := cacheA.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
		ResultCall: &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType((&persistSnapshotValue{}).Type()),
			Field: "restart-borrowed-lender",
		},
	}, func(context.Context) (AnyResult, error) {
		return cacheTestPlainResult(&persistSnapshotValue{Name: "lender", SnapshotID: snapshotID}), nil
	})
	require.NoError(t, err)
	require.NoError(t, cacheA.AddExplicitDependency(ctx, borrower, lender, "test"))
	require.NoError(t, cacheA.SyncResultSnapshotOwnerLeases(ctx, lender))
	require.NoError(t, cacheA.SyncResultSnapshotOwnerLeases(ctx, borrower))
	borrowerID, lenderID := borrower.cacheSharedResult().id, lender.cacheSharedResult().id
	cacheTestReleaseSession(t, cacheA, rootCtx)
	require.NoError(t, cacheA.Close(ctx))

	manager := &fakeSnapshotManager{}
	cache, err := NewCache(ctx, dbPath, manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	require.Equal(t, []bkcache.OwnerLease{{LeaseID: resultSnapshotLeaseID(lenderID, "snapshot"), SnapshotID: snapshotID}}, manager.restoredOwners)

	// The lender no longer holds the snapshot, so the borrower's next lease
	// sync, at its decode, must attach a lease of its own.
	cache.resultsByID[lenderID].storeSnapshotOwnerLinks(nil)
	manager.attachCalls = nil
	srv := newPersistRetryDecodeTestServer()
	loadCtx := srvToContext(ContextWithCache(ctx, cache), srv)
	_, err = cache.LoadResultByResultID(loadCtx, "test-session", srv, uint64(borrowerID))
	require.NoError(t, err)
	require.Len(t, manager.attachCalls, 1)
	require.Equal(t, resultSnapshotLeaseID(borrowerID, "snapshot"), manager.attachCalls[0].LeaseID)
	require.Equal(t, snapshotID, manager.attachCalls[0].SnapshotID)
	require.NoError(t, cache.ReleaseSession(loadCtx, "test-session"))
}
