package dagql

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// heldTestRow returns the bundle's row sent for the Cloud entry number.
func heldTestRow(t *testing.T, bundle ValueBundle, number uint64) TransferredValue {
	t.Helper()
	for _, value := range bundle.Values {
		if value.SenderNumber == number {
			return value
		}
	}
	require.FailNow(t, "no row for the entry", "entry %d", number)
	return TransferredValue{}
}

// heldTestMerged returns the reply's value for the ordinal.
func heldTestMerged(t *testing.T, reply MergeReply, ordinal TransferOrdinal) MergedValue {
	t.Helper()
	for _, value := range reply.Values {
		if value.Ordinal == ordinal {
			return value
		}
	}
	require.FailNow(t, "no merged value for the ordinal", "ordinal %d", ordinal)
	return MergedValue{}
}

// heldTestEntries counts the engine's entries.
func heldTestEntries(c *Cache) int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return len(c.resultsByID)
}

// heldTestChainedStore is a store that has the export of a root R, whose call takes P as
// its receiver, and the store's numbers for R and P: R's recipe derives from P's.
func heldTestChainedStore(t *testing.T) (store *testStore, r, p uint64) {
	t.Helper()
	ctx, a, srv := transferTestCache(t)
	dep := persistedListTestResult(t, ctx, a, srv, "bundle-dep", &transferTestValue{Text: "dep"})
	frame := &ResultCall{Kind: ResultCallKindField, Field: "held-chained", Type: NewResultCallType((&transferTestValue{}).Type()), Receiver: &ResultCallRef{ResultID: uint64(dep.cacheSharedResult().id)}}
	root, err := a.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(&transferTestValue{Text: "chained"}, frame)
	})
	require.NoError(t, err)
	bundle := exportTestBundle(t, ctx, a, root)
	require.Len(t, bundle.Values, 2, "R and its receiver")
	store = newTestStore(t)
	store.merge(bundle)
	return store, store.numberOf(a, root), store.numberOf(a, dep)
}

// heldTestSessionValue computes the value of P's call in the engine's
// "test-session", not persistable: only the session holds it.
func heldTestSessionValue(t *testing.T, ctx context.Context, c *Cache, srv *Server) uint64 {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: "bundle-dep", Type: NewResultCallType((&transferTestValue{}).Type())}
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(&transferTestValue{Text: "dep"}, frame)
	})
	require.NoError(t, err)
	return uint64(res.cacheSharedResult().id)
}

// heldTestEngineWithP merges the store's P alone into a new engine cache,
// and returns the engine and P's number there.
func heldTestEngineWithP(t *testing.T, store *testStore, p uint64) (context.Context, *Cache, uint64) {
	t.Helper()
	ctx, b, _ := transferTestCache(t)
	reply, err := b.MergeValues(ctx, cloudCacheID, store.bundle(p))
	require.NoError(t, err)
	require.True(t, reply.Committed)
	return ctx, b, reply.Imported()[0].ResultID
}

// A held row lands on the engine's own entry of its recipe, and the record
// whose call takes it as receiver derives the identity the full record would:
// the store's recipe, and merging the full bundle afterwards creates nothing
// and names the same entries.
func TestMergeHeldRowLandsOnTheEnginesEntry(t *testing.T) {
	t.Parallel()
	store, r, p := heldTestChainedStore(t)
	bctx, b, pb := heldTestEngineWithP(t, store, p)
	got := store.bundleFor([]uint64{p}, r)

	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Empty(t, reply.Stale)
	heldOrdinal := heldTestRow(t, got, p).Ordinal
	require.Equal(t, pb, heldTestMerged(t, reply, heldOrdinal).Number, "the held row is the engine's P")
	rMerged := heldTestMerged(t, reply, heldTestRow(t, got, r).Ordinal)
	require.Equal(t, []uint64{pb}, rMerged.Deps, "R depends on the engine's P")
	require.Equal(t, []ImportedValue{{Ordinal: heldTestRow(t, got, r).Ordinal, ResultID: rMerged.Number}}, reply.Imported())
	recipe := store.entry(r).identity.Recipe
	b.egraphMu.RLock()
	require.Equal(t, sharedResultID(rMerged.Number), b.entriesByRecipe[recipe], "R is indexed under the store's recipe")
	b.egraphMu.RUnlock()

	entries := heldTestEntries(b)
	full := store.bundle(r)
	again, err := b.MergeValues(bctx, cloudCacheID, full)
	require.NoError(t, err)
	require.Equal(t, entries, heldTestEntries(b), "the full bundle creates nothing")
	require.Equal(t, rMerged.Number, heldTestMerged(t, again, heldTestRow(t, full, r).Ordinal).Number, "R's identity is the full record's")
	require.Equal(t, pb, heldTestMerged(t, again, heldTestRow(t, full, p).Ordinal).Number)
}

// An engine that doesn't hold a held row's value refuses the whole merge:
// it commits nothing and names every stale held row.
func TestMergeHeldRowStaleWhenTheEngineLacksIt(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	got := store.bundleFor([]uint64{p}, r)

	bctx, b, _ := transferTestCache(t)
	entries := heldTestEntries(b)
	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err, "a stale merge is answered, not failed")
	require.False(t, reply.Committed)
	require.Equal(t, []TransferOrdinal{heldTestRow(t, got, p).Ordinal}, reply.Stale)
	require.Empty(t, reply.Values)
	require.Empty(t, reply.Roots)
	require.Equal(t, entries, heldTestEntries(b), "nothing committed")
}

// A held row whose engine entry has expired, while the row hasn't, is stale:
// a merge of the record would replace that value, and a held row has none.
func TestMergeHeldRowStaleWhenTheEnginesValueExpired(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	bctx, b, pb := heldTestEngineWithP(t, store, p)
	got := store.bundleFor([]uint64{p}, r)
	b.egraphMu.RLock()
	entry := b.resultsByID[sharedResultID(pb)]
	b.egraphMu.RUnlock()
	mergeTestExpire(b, entry)

	entries := heldTestEntries(b)
	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err)
	require.False(t, reply.Committed)
	require.Equal(t, []TransferOrdinal{heldTestRow(t, got, p).Ordinal}, reply.Stale)
	require.Equal(t, entries, heldTestEntries(b), "nothing committed")
}

// A held row can name a value the engine computed in a session, which only
// the session holds: the merged root depends on it, so it outlives the
// session. Without the merge, it goes with the session.
func TestMergeHeldRowKeepsASessionValueAlive(t *testing.T) {
	t.Parallel()
	cctx, control, csrv := transferTestCache(t)
	alone := heldTestSessionValue(t, cctx, control, csrv)
	require.NoError(t, control.ReleaseSession(cctx, "test-session"))
	control.egraphMu.RLock()
	left := control.resultsByID[sharedResultID(alone)]
	control.egraphMu.RUnlock()
	require.Nil(t, left, "only the session held it")

	store, r, p := storeTestPair(t, "root")
	bctx, b, bsrv := transferTestCache(t)
	pb := heldTestSessionValue(t, bctx, b, bsrv)
	got := store.bundleFor([]uint64{p}, r)

	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Empty(t, reply.Stale)
	rMerged := heldTestMerged(t, reply, heldTestRow(t, got, r).Ordinal)
	require.Equal(t, []uint64{pb}, rMerged.Deps)

	require.NoError(t, b.ReleaseSession(bctx, "test-session"))
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	kept := b.resultsByID[sharedResultID(pb)]
	require.NotNil(t, kept, "the session's value outlives it under the merged root")
	require.NotNil(t, b.resultsByID[sharedResultID(rMerged.Number)])
}

// A held root is retained on the engine's entry, with nothing resent.
func TestMergeHeldRootRenewsRetention(t *testing.T) {
	t.Parallel()
	store, _, p := storeTestPair(t, "root")
	bctx, b, pb := heldTestEngineWithP(t, store, p)
	got := store.bundleFor([]uint64{p}, p)
	require.Len(t, got.Values, 1)
	require.NotEmpty(t, got.Values[0].Held)

	entries := heldTestEntries(b)
	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Equal(t, entries, heldTestEntries(b))
	require.Len(t, reply.Roots, 1)
	require.Equal(t, pb, reply.Roots[0].Number)
	require.True(t, reply.Roots[0].Retained)
}

// Held rows of one recipe land on one entry, which has one holding of the
// remote cache's: the number of the row the merge notes last, in the order of the
// bundle's closure, whatever the rows' ordinals. The reply is in that order
// too.
func TestMergeHeldRowsOfOneEntryKeepTheLastRowsNumber(t *testing.T) {
	t.Parallel()
	store, _, p := storeTestPair(t, "root")
	bctx, b, pb := heldTestEngineWithP(t, store, p)
	got := store.bundleFor([]uint64{p}, p)
	bundle := got
	require.Len(t, bundle.Values, 1)
	require.Len(t, bundle.Roots, 1)
	first := bundle.Values[0]
	require.NotEmpty(t, first.Held)
	// A second held row of the recipe, with a number of its own, that the
	// bundle's roots name before the first.
	second := first
	second.Ordinal = first.Ordinal + 1
	second.SenderNumber = first.SenderNumber + 1<<20
	second.Record.ResultID = second.SenderNumber
	bundle.Values = append(slices.Clone(bundle.Values), second)
	firstRoot, secondRoot := bundle.Roots[0], bundle.Roots[0]
	secondRoot.Ordinal = second.Ordinal
	bundle.Roots = []TransferredRoot{secondRoot, firstRoot}

	reply, err := b.MergeValues(bctx, cloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Len(t, reply.Values, 2)
	require.Equal(t, []TransferOrdinal{second.Ordinal, first.Ordinal}, []TransferOrdinal{reply.Values[0].Ordinal, reply.Values[1].Ordinal}, "the reply is in the bundle's order")
	for _, value := range reply.Values {
		require.Equal(t, pb, value.Number, "both rows land on the entry the engine has")
		require.False(t, value.Stored)
	}
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	holding := b.resultsByID[sharedResultID(pb)].cloudHoldingLocked()
	require.NotNil(t, holding)
	require.Equal(t, first.SenderNumber, holding.number, "the entry's holding names the row noted last")
}

// A held row carries no record: a merge refuses one that does.
func TestMergeHeldRowRefusesARecordOfItsOwn(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	got := store.bundleFor([]uint64{p}, r)

	bad := got
	for i := range bad.Values {
		if bad.Values[i].Held != "" {
			bad.Values[i].Record.Envelope = heldTestRow(t, bad, r).Record.Envelope
		}
	}
	bctx, b, _ := transferTestCache(t)
	_, err := b.MergeValues(bctx, cloudCacheID, bad)
	require.ErrorContains(t, err, "held row carries a record")
}

// A bundle that carries a held row and a record of the same recipe is
// malformed, and the merge refuses it, committing nothing: the record could
// replace the entry the held row was checked against.
func TestMergeHeldRowRefusesARecordOfTheSameRecipe(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	bctx, b, _ := heldTestEngineWithP(t, store, p)
	full := store.bundle(r)
	recipe := store.entry(p).identity.Recipe
	ordinal := TransferOrdinal(len(full.Values) + 1)
	bundle := full
	// A number of its own: a sender names each of its entries once.
	number := p + 1<<20
	bundle.Values = append(bundle.Values, TransferredValue{Ordinal: ordinal, SenderNumber: number, Record: PersistedRecord{ResultID: number}, Held: recipe})
	bundle.Roots = append(bundle.Roots, TransferredRoot{Ordinal: ordinal})

	entries := heldTestEntries(b)
	reply, err := b.MergeValues(bctx, cloudCacheID, bundle)
	require.ErrorContains(t, err, "same recipe")
	require.False(t, reply.Committed)
	require.Equal(t, entries, heldTestEntries(b), "nothing committed")
}

// A merge's reply counts a held row as held, apart from the records it
// creates; the full bundle afterwards keeps both. P's record is the one that the
// engine merged first, at the same stamp, so it isn't taught again
// (unchangedCloudRowLocked).
func TestMergeHeldRowCountsAsHeld(t *testing.T) {
	t.Parallel()
	store, r, p := heldTestChainedStore(t)
	bctx, b, _ := heldTestEngineWithP(t, store, p)
	got := store.bundleFor([]uint64{p}, r)
	reply, err := b.MergeValues(bctx, cloudCacheID, got)
	require.NoError(t, err)
	require.Equal(t, MergeRowCounts{Held: 1, Created: 1}, reply.Rows)

	full := store.bundle(r)
	again, err := b.MergeValues(bctx, cloudCacheID, full)
	require.NoError(t, err)
	require.Equal(t, MergeRowCounts{Kept: 2, Unchanged: 2}, again.Rows)
}
