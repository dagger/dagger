package dagql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// A bundle whose root the recipient holds sends it as a held row with the
// calls the store keeps on it, and an engine that restores it learns the call
// for the entry it already holds: a call the store kept after the engine
// merged the entry, which the engine's copy never carried.
func TestAHeldRootTeachesItsKeptCall(t *testing.T) {
	t.Parallel()
	test := newCallRecordTest(t)

	// The engine restores the entry before the store has the call.
	first := test.store.bundle(test.number)
	require.Empty(t, first.Calls)
	engineCtx, engine, srv := transferTestCache(t)
	reply, err := engine.RestoreValues(engineCtx, first, nil, "first")
	require.NoError(t, err)
	require.NoError(t, reply.Release(engineCtx))

	test.store.observe(test.span(t, true, 0))
	again := test.store.bundleFor([]uint64{test.number}, test.number)
	require.Len(t, again.Values, 1)
	require.NotEmpty(t, again.Values[0].Held, "the root goes as a held row")
	require.Len(t, again.Calls, 1, "with the call kept on it")

	reply, err = engine.RestoreValues(engineCtx, again, []TransferOrdinal{again.Roots[0].Ordinal}, "again")
	require.NoError(t, err)
	require.Empty(t, reply.Stale)
	require.NoError(t, reply.Release(engineCtx))

	ran := false
	_, err = engine.GetOrInitCall(engineCtx, "test-session", srv,
		&CallRequest{ResultCall: test.frame.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, test.frame)
		})
	require.NoError(t, err)
	require.False(t, ran, "the call the held root carried hits")
}

// A held root's retention reads as any root's: left unretained it takes no
// retention edge, so an entry the engine holds only below another root stays
// held only below it; otherwise it takes one. An edge it has already stays
// either way.
func TestAHeldRootIsRetainedOnlyIfNotLeftUnretained(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	engineCtx, engine, _ := transferTestCache(t)
	first := store.bundle(r)
	reply, err := engine.RestoreValues(engineCtx, first, nil, "first")
	require.NoError(t, err)
	require.NoError(t, reply.Release(engineCtx))
	root, dep := heldRootTestEntry(t, engine, first, reply, r), heldRootTestEntry(t, engine, first, reply, p)
	require.True(t, heldRootTestRetained(engine, root))
	require.False(t, heldRootTestRetained(engine, dep), "the dependency is held below the root")

	restore := func(roots []uint64, leave bool) {
		t.Helper()
		b := store.bundleFor([]uint64{r, p}, roots...)
		for _, v := range b.Values {
			require.NotEmpty(t, v.Held)
		}
		var unretained []TransferOrdinal
		if leave {
			for _, root := range b.Roots {
				unretained = append(unretained, root.Ordinal)
			}
		}
		reply, err := engine.RestoreValues(engineCtx, b, unretained, "held")
		require.NoError(t, err)
		require.Empty(t, reply.Stale)
		require.NoError(t, reply.Release(engineCtx))
	}

	restore([]uint64{p}, true)
	require.False(t, heldRootTestRetained(engine, dep), "left unretained, the held root takes no edge")
	require.True(t, heldRootTestLive(engine, dep), "and stays held below the root")
	restore([]uint64{r}, true)
	require.True(t, heldRootTestRetained(engine, root), "an edge it has stays")
	restore([]uint64{p}, false)
	require.True(t, heldRootTestRetained(engine, dep), "not left unretained, it takes one")
}

// heldRootTestEntry is the engine's entry a restore landed the store's entry
// number on.
func heldRootTestEntry(t *testing.T, engine *Cache, bundle ValueBundle, reply MergeReply, number uint64) *sharedResult {
	t.Helper()
	for _, sent := range bundle.Values {
		if sent.SenderNumber != number {
			continue
		}
		for _, v := range reply.Values {
			if v.Ordinal != sent.Ordinal {
				continue
			}
			engine.egraphMu.RLock()
			res := engine.resultsByID[sharedResultID(v.Number)]
			engine.egraphMu.RUnlock()
			require.NotNil(t, res)
			return res
		}
	}
	t.Fatalf("entry %d didn't land", number)
	return nil
}

// heldRootTestLive reports whether the engine still has res.
func heldRootTestLive(engine *Cache, res *sharedResult) bool {
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	return engine.resultsByID[res.id] == res
}

// heldRootTestRetained reports whether the engine has a retention edge on res.
func heldRootTestRetained(engine *Cache, res *sharedResult) bool {
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	_, ok := engine.persistedEdgesByResult[res.id]
	return ok
}
