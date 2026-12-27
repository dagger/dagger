package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// A cycle that closes through an offer a merge admits on an existing entry is
// refused before the commit, whether the offer's owner is an entry the merge
// creates or one the engine has. An error alone wouldn't show it: the
// commit's own attach refuses the closing offer too, but only after the
// commit has changed the cache.
func TestMergeGraphRefusesACycleThroughANewOffer(t *testing.T) {
	t.Parallel()
	t.Run("owner new", func(t *testing.T) {
		t.Parallel()
		// The engine keeps M -> K. The bundle creates N -> M and admits an
		// offer on K owned by N: K -> N -> M -> K.
		ctx, a, srv := transferTestCache(t)
		k := persistedListTestResult(t, ctx, a, srv, "new-owner-k", &transferTestValue{Text: "pending"})
		m := persistedListTestResult(t, ctx, a, srv, "new-owner-m", String("m"))
		n := persistedListTestResult(t, ctx, a, srv, "new-owner-n", String("n"))
		require.NoError(t, a.AddExplicitDependency(ctx, n, m, "test"))
		mergeTestOfferOn(t, ctx, a, k, "/sent", n)
		bundle := cloudTestBundle(t, ctx, a, k)

		bctx, b, bsrv := transferTestCache(t)
		keptK := persistedListTestResult(t, bctx, b, bsrv, "new-owner-k", &transferTestValue{Text: "pending"})
		keptM := persistedListTestResult(t, bctx, b, bsrv, "new-owner-m", String("m"))
		require.NoError(t, b.AddExplicitDependency(bctx, keptM, keptK, "test"))

		before := mergeGraphTestState(t, b)
		reply, err := b.MergeValues(bctx, cloudCacheID, protocoltest.Download(bundle))
		require.ErrorContains(t, err, "cycle")
		require.False(t, reply.Committed, "refused before the commit")
		require.Equal(t, before, mergeGraphTestState(t, b), "and the engine is unchanged")
	})
	t.Run("owner existing", func(t *testing.T) {
		t.Parallel()
		// The engine keeps Y -> M -> X. The bundle admits an offer on X
		// owned by Y: X -> Y -> M -> X.
		ctx, a, srv := transferTestCache(t)
		x := persistedListTestResult(t, ctx, a, srv, "old-owner-x", &transferTestValue{Text: "pending"})
		y := persistedListTestResult(t, ctx, a, srv, "old-owner-y", String("y"))
		mergeTestOfferOn(t, ctx, a, x, "/sent", y)
		bundle := cloudTestBundle(t, ctx, a, x)

		bctx, b, bsrv := transferTestCache(t)
		keptX := persistedListTestResult(t, bctx, b, bsrv, "old-owner-x", &transferTestValue{Text: "pending"})
		keptM := persistedListTestResult(t, bctx, b, bsrv, "old-owner-m", String("m"))
		keptY := persistedListTestResult(t, bctx, b, bsrv, "old-owner-y", String("y"))
		require.NoError(t, b.AddExplicitDependency(bctx, keptM, keptX, "test"))
		require.NoError(t, b.AddExplicitDependency(bctx, keptY, keptM, "test"))

		before := mergeGraphTestState(t, b)
		reply, err := b.MergeValues(bctx, cloudCacheID, protocoltest.Download(bundle))
		require.ErrorContains(t, err, "cycle")
		require.False(t, reply.Committed, "refused before the commit")
		require.Equal(t, before, mergeGraphTestState(t, b), "and the engine is unchanged")
	})
}

// A merge whose changed entries are all new searches only them: the stored
// closure below them can't lead back to an entry nothing stored points at.
// The engine merged a chain of 50 entries; a second bundle creates two
// entries on top of the chain's head.
func TestMergeGraphOfNewEntriesVisitsOnlyThem(t *testing.T) {
	t.Parallel()
	const length = 50
	chain := func(t *testing.T) (context.Context, *Cache, *Server, AnyResult) {
		ctx, c, srv := transferTestCache(t)
		var head AnyResult
		for i := range length {
			next := persistedListTestResult(t, ctx, c, srv, fmt.Sprintf("chain-%d", i), String(fmt.Sprint(i)))
			if head != nil {
				require.NoError(t, c.AddExplicitDependency(ctx, next, head, "test"))
			}
			head = next
		}
		return ctx, c, srv, head
	}
	ectx, engine := bareTestCache(t)
	ctx, c, _, stored := chain(t)
	_, err := engine.MergeValues(ectx, cloudCacheID, protocoltest.Download(exportTestBundle(t, ctx, c, stored)))
	require.NoError(t, err)

	dctx, d, dsrv, head := chain(t)
	n1 := persistedListTestResult(t, dctx, d, dsrv, "on-top-1", String("1"))
	n2 := persistedListTestResult(t, dctx, d, dsrv, "on-top-2", String("2"))
	require.NoError(t, d.AddExplicitDependency(dctx, n1, head, "test"))
	require.NoError(t, d.AddExplicitDependency(dctx, n2, n1, "test"))
	bundle := exportTestBundle(t, dctx, d, n2)
	require.Len(t, bundle.Rows, length+2)

	var (
		mu      sync.Mutex
		visited []sharedResultID
	)
	engine.testMergeGraphVisited = func(id sharedResultID) {
		mu.Lock()
		defer mu.Unlock()
		visited = append(visited, id)
	}
	reply, err := engine.MergeValues(ectx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	var created []sharedResultID
	for _, value := range reply.Values {
		if value.Stored {
			created = append(created, sharedResultID(value.Number))
		}
	}
	require.Len(t, created, 2)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(visited)
	slices.Sort(created)
	require.Equal(t, created, visited, "the search visits the two new entries and none of the chain")
}

// mergeGraphTestState is what a refused merge must leave as it was: each
// entry's dependencies and offers, by entry.
func mergeGraphTestState(t *testing.T, c *Cache) string {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	type entry struct {
		Deps   []sharedResultID
		Offers []string
		Value  json.RawMessage
	}
	state := map[sharedResultID]entry{}
	for id, res := range c.resultsByID {
		var e entry
		for _, dep := range res.deps {
			e.Deps = append(e.Deps, dep)
		}
		slices.Sort(e.Deps)
		for key, offer := range res.partOffersLocked() {
			e.Offers = append(e.Offers, fmt.Sprintf("%s:%v", key, offer.held.Owner.DependencyIDs))
		}
		slices.Sort(e.Offers)
		if env := res.persistedEnvelope; env != nil {
			data, err := json.Marshal(env)
			require.NoError(t, err)
			e.Value = data
		}
		state[id] = e
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	return string(data)
}
