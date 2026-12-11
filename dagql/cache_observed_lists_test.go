package dagql

import (
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// Records that read the same paths hold them once, in memory and in the
// database, and the list goes when the last record that names it does.
func TestCacheObservedListsHeldOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	saved := func() int {
		t.Helper()
		require.NoError(t, c.persistCurrentState(ctx))
		rows, err := c.pdb.ListMirrorObservedLists(ctx)
		require.NoError(t, err)
		return len(rows)
	}
	held := func(candidates []ObservedCandidate) {
		t.Helper()
		require.Len(t, candidates, 2)
		require.Same(t, &candidates[0].Record.Reads[0].Looked[0], &candidates[1].Record.Reads[0].Looked[0])
		require.Equal(t, []string{"go.mod"}, candidates[0].Record.Reads[0].Looked)
	}

	s1 := currentEntryTestSession(ctx, c, "session-1")
	var ids []sharedResultID
	for _, field := range []string{"first", "second"} {
		// Two records that a lookup tells apart, as they were of other content.
		record := observedTestRecord("go.mod")
		record.Reads[0].Digest += digest.Digest(field)
		res := observedTestRun(t, s1, c, srv, "session-1", field, record)
		ids = append(ids, res.cacheSharedResult().id)
	}
	held(c.ObservedCandidates(s1, observedTestKey))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	require.Equal(t, 1, saved())
	require.NoError(t, c.Close(ctx))

	ctx, c, _ = persistedListTestCache(t, path)
	held(c.ObservedCandidates(ctx, observedTestKey))

	for i, left := range []int{1, 0} {
		_, removed, err := c.removePersistedEdge(ctx, ids[i])
		require.NoError(t, err)
		require.True(t, removed)
		require.Equal(t, left, saved(), "after removing %d", i+1)
	}
	require.NoError(t, c.Close(ctx))
}

// A list the database never held leaves nothing to delete when it goes.
func TestCacheObservedListNeverSaved(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	s1 := currentEntryTestSession(ctx, c, "session-1")
	res := observedTestRun(t, s1, c, srv, "session-1", "first", observedTestRecord("go.mod"))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	_, removed, err := c.removePersistedEdge(ctx, res.cacheSharedResult().id)
	require.NoError(t, err)
	require.True(t, removed)
	require.Empty(t, c.observedLists)
	require.Empty(t, c.observedListsDropped)
	require.NoError(t, c.Close(ctx))
}
