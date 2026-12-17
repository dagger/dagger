package core

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// A published Container, Directory and File each count the part state of their
// row, as the row's part host reads it (dagql.PartHost.StateBytes), and the
// container's grows with the groups its evaluation runs.
func TestPublishedValuesCountThePartStateOfTheirRow(t *testing.T) {
	ctx, _, cache, srv, _ := executionFixture(t)
	platform := Platform{OS: "linux", Architecture: "amd64"}
	dir := attachTransferObject(t, ctx, cache, srv, "operation-execution", "part-state-directory", &Directory{
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		Platform: platform,
	}).Self()
	file := attachTransferObject(t, ctx, cache, srv, "operation-execution", "part-state-file", &File{
		File:     new(LazyAccessor[string, *File]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
		Platform: platform,
	}).Self()
	imported, _ := importTestContainerOn(t, ctx, cache, srv, "/work", NewContainer(platform))
	ctr := imported.Self()
	published := ctr.partHost.Load().StateBytes()
	require.Greater(t, published, int64(0), "publishing binds the row's host")
	require.NoError(t, cache.Evaluate(ctx, imported))
	require.Greater(t, ctr.partHost.Load().StateBytes(), published, "the groups the evaluation ran are entries of the gate")

	counted := func(name string, host *atomic.Pointer[dagql.PartHost], size func() int64) {
		t.Helper()
		bound := host.Load()
		require.NotNil(t, bound, name)
		with := size()
		host.Store(nil)
		without := size()
		host.Store(bound)
		require.Equal(t, bound.StateBytes(), with-without, "%s counts exactly the part state of its row", name)
	}
	counted("container", &ctr.partHost, ctr.CachePayloadBytes)
	counted("directory", &dir.partHost, dir.CachePayloadBytes)
	counted("file", &file.partHost, file.CachePayloadBytes)
}
