package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/stretchr/testify/require"
)

// cancelledOpenTestMeta reads one metadata value of the store at path, which
// no cache has open.
func cancelledOpenTestMeta(t *testing.T, path, key string) string {
	t.Helper()
	ctx := t.Context()
	db, q, err := prepareCacheDBs(ctx, path)
	require.NoError(t, err)
	defer func() { require.NoError(t, closeCacheDBs(db, q)) }()
	val, found, err := q.SelectMetaValue(ctx, key)
	require.NoError(t, err)
	require.True(t, found, "the store has no %q", key)
	return val
}

// A cancellation says nothing of the store: an open whose context is
// cancelled partway through the import fails, and leaves the store as the
// last save left it, so the next open restores it. A store the import
// can't read is wiped, but one the caller stopped reading is not.
//
// The open is cancelled while its import attaches the store's owner leases to
// the snapshot manager.
func TestCancelledOpenKeepsTheStore(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	path := filepath.Join(t.TempDir(), "cache.db")
	saver, err := NewCache(ctx, path, &fakeSnapshotManager{}, nil)
	require.NoError(t, err)
	call := &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType((&persistSnapshotValue{}).Type()),
		Field: "cancelled-open-snapshot-owner",
	}
	res, err := saver.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
		ResultCall:    call,
		IsPersistable: true,
	}, func(context.Context) (AnyResult, error) {
		return cacheTestPlainResult(&persistSnapshotValue{Name: "x", SnapshotID: "snapshot-a"}), nil
	})
	require.NoError(t, err)
	resultID := res.cacheSharedResult().id
	cacheTestReleaseSession(t, saver, ctx)
	require.NoError(t, saver.persistCurrentState(ctx))
	saved := saver.Identity()
	require.NoError(t, saver.Close(context.Background()))
	require.Equal(t, "1", cancelledOpenTestMeta(t, path, persistdb.MetaKeyCleanShutdown), "the save closed clean")

	// The snapshot manager holds the first owner lease attach until the
	// context ends, so the context is cancelled with every row installed
	// and the import attaching leases.
	openCtx, cancel := context.WithCancel(cacheTestContext(t.Context()))
	defer cancel()
	manager := &fakeSnapshotManager{attachStarted: make(chan struct{}), allowAttach: make(chan struct{})}
	type opened struct {
		cache *Cache
		err   error
	}
	openedCh := make(chan opened, 1)
	go func() {
		c, err := NewCache(openCtx, path, manager, nil)
		openedCh <- opened{c, err}
	}()
	<-manager.attachStarted
	cancel()
	got := <-openedCh
	if got.cache != nil {
		t.Cleanup(func() { require.NoError(t, got.cache.CloseDiscardingPersistence()) })
	}
	require.Error(t, got.err, "an open cancelled partway fails")
	require.Nil(t, got.cache)
	manager.leaseMu.Lock()
	removed := append([]string(nil), manager.removeCalls...)
	manager.leaseMu.Unlock()
	require.Empty(t, removed, "the cancelled open removed no owner lease: the store's rows still hold them")
	require.Equal(t, "1", cancelledOpenTestMeta(t, path, persistdb.MetaKeyCleanShutdown), "the cancelled open left the store's clean shutdown mark as it was")

	restoredManager := &fakeSnapshotManager{}
	c, err := NewCache(ctx, path, restoredManager, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(context.Background())) }()
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
	require.True(t, c.OpenedExisting())
	c.egraphMu.RLock()
	_, restored := c.resultsByID[resultID]
	entries := len(c.resultsByID)
	c.egraphMu.RUnlock()
	require.True(t, restored, "the saved entry comes back under its number")
	require.Equal(t, 1, entries)
	require.Equal(t, CacheIdentity{ID: saved.ID, Generation: saved.Generation + 1}, c.Identity(), "the cancelled open took no generation of the store")
	require.Len(t, restoredManager.attachCalls, 1, "the next open attaches the entry's owner lease")
	require.Equal(t, resultSnapshotLeaseID(resultID, "snapshot"), restoredManager.attachCalls[0].LeaseID)
}
