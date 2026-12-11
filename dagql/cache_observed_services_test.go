package dagql

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Work overlaps a service that reads for itself when one of its session's ran
// at any point of it, and not otherwise.
func TestCacheServiceReadersOverlap(t *testing.T) {
	c := &Cache{}
	quiet := c.NewServiceReader("session")
	before := c.MarkServiceReaders("session")
	require.False(t, before.Overlapped(), "a service that never read")

	reader := c.NewServiceReader("session")
	reader.Reads()
	reader.Reads()
	require.True(t, before.Overlapped(), "started since")
	during := c.MarkServiceReaders("session")
	require.True(t, during.Overlapped(), "running")
	require.False(t, c.MarkServiceReaders("another").Overlapped(), "another session's")

	reader.Close()
	reader.Close()
	require.True(t, during.Overlapped(), "ran at the start")
	require.True(t, before.Overlapped(), "ran and exited since")
	after := c.MarkServiceReaders("session")
	require.False(t, after.Overlapped(), "exited before")

	quiet.Close()
	quiet.Reads()
	require.False(t, after.Overlapped(), "read after it exited")

	c.releaseServiceReaders("session")
	c.releaseServiceReaders("another")
	require.Empty(t, c.serviceReaders)
}

// No run takes an earlier one's record beside a service that reads for itself,
// which may answer it otherwise.
func TestCacheObservedNotTakenBesideAServiceReader(t *testing.T) {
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
	reader := c.NewServiceReader("session")
	reader.Reads()
	require.False(t, taken())
	reader.Close()
	require.True(t, taken())
}
