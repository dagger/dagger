package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A result this engine holds only as a stored envelope has nothing decoded to
// report on: what it stores can be an operation that has not run. It is pending
// unless a snapshot is known to be attached to it.
func TestResultViewStoredOnlyResultIsPending(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	res := persistedListTestResult(t, ctx, c, srv, "stored", &transferTestValue{Text: "kept"})
	id := uint64(res.cacheSharedResult().id)

	view, ok := c.ResultView(id)
	require.True(t, ok)
	require.False(t, view.Pending, "a decoded value with nothing deferred")

	partEncodedReceiver(t, ctx, c, res)
	view, ok = c.ResultView(id)
	require.True(t, ok)
	require.True(t, view.Pending, "a stored envelope that is not decoded")

	res.cacheSharedResult().storeSnapshotOwnerLinks([]PersistedSnapshotRefLink{{Role: "snapshot", RefKey: "attached"}})
	view, ok = c.ResultView(id)
	require.True(t, ok)
	require.False(t, view.Pending, "a snapshot attached to it says what it stores has run")
}
