package dagql

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Work overlaps a service when one of its session's ran at any point of it, and
// not otherwise.
func TestCacheSessionServicesOverlap(t *testing.T) {
	c := &Cache{}
	before := c.MarkServices("session")
	require.False(t, before.Overlapped(), "no service yet")

	exited := c.ServiceStarted("session")
	require.True(t, before.Overlapped(), "started since")
	during := c.MarkServices("session")
	require.True(t, during.Overlapped(), "running")
	require.False(t, c.MarkServices("another").Overlapped(), "another session's")

	other := c.ServiceStarted("session")
	exited()
	exited()
	require.True(t, c.MarkServices("session").Overlapped(), "the other still runs")
	other()
	require.True(t, during.Overlapped(), "ran at the start")
	require.True(t, before.Overlapped(), "ran and exited since")
	require.False(t, c.MarkServices("session").Overlapped(), "exited before")

	c.releaseSessionServices("session")
	c.releaseSessionServices("another")
	require.Empty(t, c.sessionServices)
}

// No run takes an earlier one's record beside a service, which may answer it
// otherwise.
func TestCacheObservedNotTakenBesideAService(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	observedTestRun(t, ctx, c, srv, "session", "first", observedTestRecord("go.mod"))
	taken := func() bool {
		candidates := c.ObservedCandidates(ctx, observedTestKey)
		require.Len(t, candidates, 1)
		_, ok, err := c.LoadObserved(ctx, "session", srv, candidates[0])
		require.NoError(t, err)
		return ok
	}
	require.True(t, taken())
	exited := c.ServiceStarted("session")
	require.False(t, taken())
	exited()
	require.True(t, taken())
}
