package dagql

import (
	"fmt"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// The reset of an empty cache keeps the names that a save still has to delete,
// and the count of the keys deleted from their map with it, as it does for the
// edges: the map still holds the tables it grew to, and a prune rebuilds it when
// that count says so.
func TestResetKeepsTheSlackOfTheListsStillToDelete(t *testing.T) {
	t.Parallel()
	c, err := NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	const names, left = 2000, 10
	name := func(i int) digest.Digest { return digest.FromString(fmt.Sprintf("list-%d", i)) }
	c.egraphMu.Lock()
	for i := range names {
		c.dropObservedListLocked(name(i))
	}
	// A save deleted all but a few.
	for i := left; i < names; i++ {
		deleteCounted(c.observedListsDropped, name(i), &c.graphSlack.observedListsDropped)
	}
	require.Len(t, c.observedListsDropped, left)
	require.True(t, c.graphSlack.observedListsDropped.due(left), "the map holds many tables more than it needs")
	c.maybeResetEgraphLocked()
	c.egraphMu.Unlock()

	graphMap := func() (due bool, removed int) {
		c.egraphMu.RLock()
		defer c.egraphMu.RUnlock()
		for _, m := range c.graphMaps() {
			if m.name == "observedListsDropped" {
				return m.due(), m.removed()
			}
		}
		t.Fatal("no map observedListsDropped in the graph's maps")
		return false, 0
	}
	due, removed := graphMap()
	require.Equal(t, names-left, removed, "the reset keeps the count of the deleted keys")
	require.True(t, due, "a prune rebuilds the map")
}
