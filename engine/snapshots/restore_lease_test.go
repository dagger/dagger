package snapshots_test

import (
	"context"
	"sync/atomic"
	"testing"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

// A lease that a restart finds whole is its snapshot's owner again, though
// nothing was written: a blob recorded for the snapshot afterwards is
// attached to it.
func TestRestoredOwnerLeaseHoldsLaterBlobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	built, _ := buildSnapshot(t, store, nil, "c.txt", "restored owner")
	snapshotID := built.SnapshotID()
	const owner = "dagql/result/restored"
	require.NoError(t, store.Manager.AttachLease(ctx, owner, snapshotID))
	require.NoError(t, built.Release(ctx))

	store.Reload(t)
	var commits atomic.Int64
	store.DB.RegisterMutationCallback(func(bool) { commits.Add(1) })
	unheld, stale, err := store.Manager.RestoreOwnerLeases(ctx, []bkcache.OwnerLease{{LeaseID: owner, SnapshotID: snapshotID}})
	require.NoError(t, err)
	require.Empty(t, unheld)
	require.Empty(t, stale)
	require.Zero(t, commits.Load())

	blob, _ := exportOnce(t, store, snapshotID)
	_, _, contents := leaseResources(t, store, owner)
	require.Equal(t, []string{blob.String()}, contents)
}

// RemoveLeases removes many owner leases in one metadata transaction, and
// their ownership with them.
func TestRemoveLeasesInOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	built, buildOwner := buildSnapshot(t, store, nil, "c.txt", "many owners")
	snapshotID := built.SnapshotID()
	owners := []string{"dagql/result/a", "dagql/result/b", "dagql/result/c"}
	for _, owner := range owners {
		require.NoError(t, store.Manager.AttachLease(ctx, owner, snapshotID))
	}
	require.NoError(t, built.Release(ctx))
	require.NoError(t, store.Manager.RemoveLease(ctx, buildOwner))

	var commits atomic.Int64
	store.DB.RegisterMutationCallback(func(bool) { commits.Add(1) })
	require.NoError(t, store.Manager.RemoveLeases(ctx, append(owners, "dagql/result/absent", owners[0])))
	require.EqualValues(t, 1, commits.Load())

	for _, owner := range owners {
		left, err := store.Leases.List(ctx, "id=="+owner)
		require.NoError(t, err)
		require.Empty(t, left)
	}
	store.GC(t)
	require.False(t, snapshotPresent(t, store, snapshotID))
}
