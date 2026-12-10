package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A result no persistable field returned goes with the session that made it.
// RetainResult gives it a retention edge, so it and what it depends on
// outlive that session, a restart included, and a later session's call hits
// it. The edge is an ordinary one: releasing it, as a prune does, collects
// what only it kept.
func TestCacheRetainResultOutlivesItsSession(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	call := func(ctx context.Context, c *Cache, srv *Server, session, field string, ran *int) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			*ran++
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	live := func(c *Cache, id sharedResultID) bool {
		c.egraphMu.RLock()
		defer c.egraphMu.RUnlock()
		_, ok := c.resultsByID[id]
		return ok
	}

	var ran int
	s1 := currentEntryTestSession(ctx, c, "session-1")
	dep := call(s1, c, srv, "session-1", "retain-dep", &ran)
	older := call(s1, c, srv, "session-1", "retain-older", &ran)
	newer := call(s1, c, srv, "session-1", "retain-newer", &ran)
	require.NoError(t, c.AddExplicitDependency(s1, newer, dep, "test"))
	depID, olderID, newerID := dep.cacheSharedResult().id, older.cacheSharedResult().id, newer.cacheSharedResult().id

	// The edge moves from one value to the next: only the newest is kept.
	created, err := c.RetainResult(s1, older)
	require.NoError(t, err)
	require.True(t, created)
	created, err = c.RetainResult(s1, newer)
	require.NoError(t, err)
	require.True(t, created)
	created, err = c.RetainResult(s1, newer)
	require.NoError(t, err)
	require.False(t, created, "a result keeps the edge it has")
	released, err := c.ReleaseRetention(s1, older)
	require.NoError(t, err)
	require.True(t, released)
	require.True(t, live(c, olderID), "its session still holds it")

	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	require.False(t, live(c, olderID), "a value whose edge moved on goes with its session")
	require.True(t, live(c, newerID))
	require.True(t, live(c, depID), "the edge keeps what its result depends on")

	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())

	ran = 0
	s2 := currentEntryTestSession(ctx, c, "session-2")
	hit := call(s2, c, srv, "session-2", "retain-newer", &ran)
	require.True(t, hit.HitCache())
	require.Zero(t, ran, "a later session's call hits the retained result")
	require.Equal(t, String("retain-newer"), hit.Unwrap())
	require.NoError(t, c.ReleaseSession(s2, "session-2"))
	require.NoError(t, c.WaitSessionRelease(s2, "session-2"))
	require.True(t, live(c, newerID))

	// The edge is prunable like any other.
	released, err = c.ReleaseRetention(ctx, hit)
	require.NoError(t, err)
	require.True(t, released)
	require.False(t, live(c, newerID))
	require.False(t, live(c, depID))
}
