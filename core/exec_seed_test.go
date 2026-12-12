package core

import (
	"context"
	"strings"
	"testing"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/stretchr/testify/require"
)

func TestExecSeedStoreLifecycleAndLRU(t *testing.T) {
	ctx := context.Background()
	mgr := &cacheVolumeTestSnapshotManager{
		immutableBySnapshotID: map[string]bkcache.ImmutableRef{},
		snapshotSizes:         map[string]int64{},
	}
	released := map[string]int{}
	newRef := func(snapID string, size int64) *cacheVolumeTestImmutableRef {
		r := &cacheVolumeTestImmutableRef{
			id:         snapID,
			snapshotID: snapID,
			release: func(context.Context) error {
				released[snapID]++
				return nil
			},
		}
		mgr.immutableBySnapshotID[snapID] = r
		mgr.snapshotSizes[snapID] = size
		return r
	}

	store := newExecSeedStore(2, 1000)

	// 1. Put attaches an exec-seed owner lease and releases the passed ref immediately.
	r1 := newRef("snap-1", 100)
	store.Put(ctx, mgr, "k1", r1, 1)
	store.waitAsync()
	require.Equal(t, 1, released["snap-1"], "Put should release ref after AttachLease")
	require.Len(t, mgr.attachCalls, 1)
	require.True(t, strings.HasPrefix(mgr.attachCalls[0].leaseID, bkcache.ExecSeedLeasePrefix))
	require.Equal(t, "snap-1", mgr.attachCalls[0].snapshotID)
	require.Empty(t, mgr.removeCalls)

	got, depth := store.Get(ctx, mgr, "k1")
	require.NotNil(t, got)
	require.Equal(t, "snap-1", got.SnapshotID())
	require.Equal(t, 1, depth)

	// 2. Superseding k1 attaches a new lease and removes the superseded lease.
	r1b := newRef("snap-1b", 120)
	store.Put(ctx, mgr, "k1", r1b, 2)
	store.waitAsync()
	require.Equal(t, 1, released["snap-1b"])
	require.Len(t, mgr.attachCalls, 2)
	require.Equal(t, []string{mgr.attachCalls[0].leaseID}, mgr.removeCalls)

	// 3. Filling past LRU capacity evicts the least-recently-used key and removes its lease.
	r2 := newRef("snap-2", 150)
	store.Put(ctx, mgr, "k2", r2, 0)
	store.waitAsync()
	// Touch k1 so k2 becomes LRU.
	got, depth = store.Get(ctx, mgr, "k1")
	require.Equal(t, "snap-1b", got.SnapshotID())
	require.Equal(t, 2, depth)

	r3 := newRef("snap-3", 200)
	store.Put(ctx, mgr, "k3", r3, 0)
	store.waitAsync()
	require.Len(t, mgr.removeCalls, 2)
	require.Equal(t, mgr.attachCalls[2].leaseID, mgr.removeCalls[1], "evicted k2 lease should be removed")

	// k2 is gone, k1 and k3 remain.
	evicted, _ := store.Get(ctx, mgr, "k2")
	require.Nil(t, evicted)
	stillK1, _ := store.Get(ctx, mgr, "k1")
	require.Equal(t, "snap-1b", stillK1.SnapshotID())

	// 4. Stale snapshot (pruned externally) drops entry and cleans up its lease.
	delete(mgr.immutableBySnapshotID, "snap-3")
	stale, _ := store.Get(ctx, mgr, "k3")
	require.Nil(t, stale)
	require.Len(t, mgr.removeCalls, 3)
	require.Equal(t, mgr.attachCalls[3].leaseID, mgr.removeCalls[2])
}

func TestExecSeedStoreByteBudgetAndPrune(t *testing.T) {
	ctx := context.Background()
	mgr := &cacheVolumeTestSnapshotManager{
		immutableBySnapshotID: map[string]bkcache.ImmutableRef{},
		snapshotSizes:         map[string]int64{},
	}
	newRef := func(snapID string, size int64) *cacheVolumeTestImmutableRef {
		r := &cacheVolumeTestImmutableRef{id: snapID, snapshotID: snapID}
		mgr.immutableBySnapshotID[snapID] = r
		mgr.snapshotSizes[snapID] = size
		return r
	}

	store := newExecSeedStore(10, 500)
	store.Put(ctx, mgr, "a", newRef("s-a", 200), 0)
	store.waitAsync()
	store.Put(ctx, mgr, "b", newRef("s-b", 200), 0)
	store.waitAsync()
	require.Empty(t, mgr.removeCalls)

	// Adding c (200 bytes -> 600 > 500) evicts LRU "a".
	store.Put(ctx, mgr, "c", newRef("s-c", 200), 0)
	store.waitAsync()
	require.Len(t, mgr.removeCalls, 1)
	require.Equal(t, mgr.attachCalls[0].leaseID, mgr.removeCalls[0])
	gotA, _ := store.Get(ctx, mgr, "a")
	require.Nil(t, gotA)

	// Partial prune (target 150 bytes) evicts LRU "b" (200 bytes) and leaves "c".
	reclaimed := store.Prune(ctx, mgr, 150)
	require.Equal(t, int64(200), reclaimed)
	require.Len(t, mgr.removeCalls, 2)
	gotB, _ := store.Get(ctx, mgr, "b")
	require.Nil(t, gotB)
	gotC, _ := store.Get(ctx, mgr, "c")
	require.NotNil(t, gotC)

	// Full prune (target < 0) evicts remaining "c".
	reclaimed = store.Prune(ctx, mgr, -1)
	require.Equal(t, int64(200), reclaimed)
	require.Len(t, mgr.removeCalls, 3)
	gotC, _ = store.Get(ctx, mgr, "c")
	require.Nil(t, gotC)
}
