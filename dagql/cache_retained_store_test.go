package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// retainedStoreTestCache opens an engine's cache at path with crash recovery
// under token.
func retainedStoreTestCache(t *testing.T, path, token string) (context.Context, *Cache, *Server) {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, path, nil, nil, WithCrashRecovery(token))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	return srvToContext(ContextWithCache(ctx, cache), srv), cache, srv
}

// killTestCache leaves the cache's stores as a process that died leaves
// them: nothing saved, nothing marked clean, the files closed.
func killTestCache(t *testing.T, c *Cache) {
	t.Helper()
	c.closeOnce.Do(func() {
		c.closeRetainedStore("", false)
		require.NoError(t, closeCacheDBs(c.sqlDB, c.pdb))
		c.sqlDB, c.pdb = nil, nil
	})
}

func retainedStoreTestCall(t *testing.T, ctx context.Context, c *Cache, srv *Server, session, field string, persistable bool, ran *int) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: persistable}, func(context.Context) (AnyResult, error) {
		*ran++
		return NewResultForCall(String(field), frame)
	})
	require.NoError(t, err)
	return res
}

// An engine's store is saved when it stops, so a process that dies leaves
// one as old as its last clean stop, and the next start discards it. The
// results a caller retained are also saved while the engine runs: a start
// after such a death restores those, with what they own, and nothing else. A
// second death before anything is retained again keeps them too. A store
// saved under another token, another boot of the machine, is discarded as
// every unclean store was.
func TestCacheRetainedResultsSurviveADeadProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")

	var ran int
	s := currentEntryTestSession(ctx, c, "source")
	dep := retainedStoreTestCall(t, s, c, srv, "source", "kept-dep", false, &ran)
	kept := retainedStoreTestCall(t, s, c, srv, "source", "kept", false, &ran)
	retainedStoreTestCall(t, s, c, srv, "source", "stored-root", true, &ran)
	retainedStoreTestCall(t, s, c, srv, "source", "session-only", false, &ran)
	require.NoError(t, c.AddExplicitDependency(s, kept, dep, "test"))
	keptID, depID := kept.cacheSharedResult().id, dep.cacheSharedResult().id
	_, err := c.RetainResult(s, kept)
	require.NoError(t, err)
	require.NoError(t, c.saveRetained(ctx))
	killTestCache(t, c)

	restart := func(token string) (context.Context, *Cache, *Server) {
		t.Helper()
		ctx, c, srv := retainedStoreTestCache(t, path, token)
		return currentEntryTestSession(ctx, c, "resumed"), c, srv
	}
	check := func(c *Cache) {
		t.Helper()
		require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
		require.True(t, c.RecoveredRetained())
		c.egraphMu.RLock()
		_, depLive := c.resultsByID[depID]
		edge := c.persistedEdgesByResult[keptID]
		entries := len(c.resultsByID)
		c.egraphMu.RUnlock()
		require.True(t, depLive, "what the retained result owns is restored with it")
		require.True(t, edge.retained, "the restored result is still one a caller retained")
		require.Equal(t, 2, entries, "nothing but the retained result and what it owns is restored")
	}

	s, c, srv = restart("boot-1")
	check(c)
	ran = 0
	hit := retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran, "the retained result is a hit after the process died")
	require.True(t, hit.HitCache())
	retainedStoreTestCall(t, s, c, srv, "resumed", "stored-root", true, &ran)
	require.Equal(t, 1, ran, "a stored root nobody retained is gone with the unclean store")
	require.NoError(t, c.ReleaseSession(s, "resumed"))
	require.NoError(t, c.WaitSessionRelease(s, "resumed"))

	// The start saved what it restored: dying again at once loses nothing.
	killTestCache(t, c)
	s, c, srv = restart("boot-1")
	check(c)
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran)

	// A clean stop saves everything, and the next start is an ordinary one.
	require.NoError(t, c.ReleaseSession(s, "resumed"))
	require.NoError(t, c.WaitSessionRelease(s, "resumed"))
	require.NoError(t, c.Close(ctx))
	s, c, srv = restart("boot-1")
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
	require.False(t, c.RecoveredRetained())
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran)
	c.egraphMu.RLock()
	require.True(t, c.persistedEdgesByResult[keptID].retained, "a clean restart keeps which roots a caller retained")
	c.egraphMu.RUnlock()

	// The machine restarted since the store was saved: nothing is trusted.
	killTestCache(t, c)
	s, c, srv = restart("boot-2")
	require.Equal(t, CachePersistenceResetUncleanShutdown, c.PersistenceResetReason())
	require.False(t, c.RecoveredRetained())
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Equal(t, 1, ran, "a store saved in another boot is discarded")
}

// A retained result the engine cannot save while it runs, here one whose
// record a start would refuse, is left out with what only it owns, and costs
// the other retained results nothing. Once its retention goes, so does what
// the store held for it.
func TestCacheRetainedStoreLeavesOutWhatItCannotSave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")
	srv.InstallObject(NewClass(srv, ClassOpts[*savedCheckTestObj]{}))

	var ran int
	s := currentEntryTestSession(ctx, c, "source")
	good := retainedStoreTestCall(t, s, c, srv, "source", "good", false, &ran)
	other := retainedStoreTestCall(t, s, c, srv, "source", "other", false, &ran)
	otherID, err := c.PersistedResultID(other)
	require.NoError(t, err)
	// Its record names a row its entry does not depend on.
	badFrame := &ResultCall{Kind: ResultCallKindField, Field: "bad", Type: NewResultCallType((&savedCheckTestObj{}).Type())}
	bad, err := c.GetOrInitCall(s, "source", srv, &CallRequest{ResultCall: badFrame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(&savedCheckTestObj{Child: otherID}, badFrame)
	})
	require.NoError(t, err)
	for _, res := range []AnyResult{good, other, bad} {
		_, err := c.RetainResult(s, res)
		require.NoError(t, err)
	}
	require.NoError(t, c.saveRetained(ctx))
	saved := func() map[int64]bool {
		t.Helper()
		rows, err := c.retained.pdb.ListMirrorResults(ctx)
		require.NoError(t, err)
		out := map[int64]bool{}
		for _, row := range rows {
			out[row.ID] = true
		}
		return out
	}
	goodID, badID := int64(good.cacheSharedResult().id), int64(bad.cacheSharedResult().id)
	rows := saved()
	require.True(t, rows[goodID])
	require.True(t, rows[int64(otherID)])
	require.False(t, rows[badID], "a record a start would refuse is not in the store a start may restore")

	_, err = c.ReleaseRetention(s, good)
	require.NoError(t, err)
	require.NoError(t, c.saveRetained(ctx))
	rows = saved()
	require.False(t, rows[goodID], "what is no longer retained leaves the store")
	require.True(t, rows[int64(otherID)])
}
