package dagql

import (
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
