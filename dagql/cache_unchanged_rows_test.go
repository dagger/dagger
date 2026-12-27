package dagql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// unchangedRowsTestLand lands bundle on an engine cache as a set file's part
// is restored, and returns the reply, its hold released.
func unchangedRowsTestLand(t *testing.T, ctx context.Context, engine *Cache, bundle ValueBundle) MergeReply {
	t.Helper()
	checked, err := engine.CheckRestoreValues(bundle)
	require.NoError(t, err)
	reply, err := engine.RestoreCheckedValues(ctx, checked, nil, "test")
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Empty(t, reply.Stale)
	if reply.Release != nil {
		require.NoError(t, reply.Release(ctx))
	}
	return reply
}

// When an engine lands a record of the Cloud's that it merged already, from
// the same start of the Cloud's store at the same stamp, and with nothing
// changing its entry since, it doesn't teach the record again: the merge
// counts it unchanged. A record the Cloud changed since, one from another
// cache or another start of it, or one whose entry the engine replaced, is
// taught as before.
func TestAnEngineDoesNotTeachAgainARecordItMergedUnchanged(t *testing.T) {
	t.Parallel()
	store, r, _ := storeTestPair(t, "unchanged")
	engineCtx, engine, _ := transferTestCache(t)
	bundle := store.bundle(r)

	first := unchangedRowsTestLand(t, engineCtx, engine, bundle)
	require.Equal(t, 2, first.Rows.Created)
	require.Zero(t, first.Rows.Unchanged, "nothing was merged before")

	again := unchangedRowsTestLand(t, engineCtx, engine, bundle)
	require.Equal(t, 2, again.Rows.Kept)
	require.Equal(t, 2, again.Rows.Unchanged, "the same records at the same stamps teach nothing again")

	other := bundle
	other.SenderCache = bundle.SenderCache + "1"
	restarted := unchangedRowsTestLand(t, engineCtx, engine, other)
	require.Equal(t, 2, restarted.Rows.Kept)
	require.Zero(t, restarted.Rows.Unchanged, "another store's stamps compare with none of these")
	// That merge noted the other store's stamps: the first one's are taught
	// again, and noted once more.
	unchangedRowsTestLand(t, engineCtx, engine, bundle)
	nameless := bundle
	nameless.SenderCache = ""
	require.Zero(t, unchangedRowsTestLand(t, engineCtx, engine, nameless).Rows.Unchanged, "stamps of a store with no name compare with none")
	require.Zero(t, unchangedRowsTestLand(t, engineCtx, engine, bundle).Rows.Unchanged, "nor are they noted")

	store.setPart(r, testLiveOffer())
	changed := unchangedRowsTestLand(t, engineCtx, engine, store.bundle(r))
	require.Equal(t, 2, changed.Rows.Kept)
	require.Equal(t, 1, changed.Rows.Unchanged, "the root's stamp moved; its dependency's didn't")

	var rEngine uint64
	for _, value := range changed.Values {
		for _, sent := range bundle.Values {
			if sent.Ordinal == value.Ordinal && sent.SenderNumber == r {
				rEngine = value.Number
			}
		}
	}
	require.NotZero(t, rEngine)
	mergeTestExpire(engine, entryForTest(engine, rEngine))
	replaced := unchangedRowsTestLand(t, engineCtx, engine, store.bundle(r))
	require.Equal(t, 1, replaced.Rows.Unchanged, "the root's expired value is replaced; only its dependency is unchanged")
}

// Two sets' files can carry one Cloud entry at one stamp with different
// calls: each sends the calls its own check's runs made. An engine that lands
// both keeps the entry's record from the first, and from the second still
// learns the call only the second carried: each call hits afterwards.
func TestAnUnchangedRecordStillTeachesTheCallsItComesWith(t *testing.T) {
	t.Parallel()
	a := newCallRecordTestOf(t, callRecordTestFrame("outer-a"))
	b := newCallRecordTestOf(t, callRecordTestFrame("outer-b"))
	a.store.observe(a.span(t, true, 0))
	a.store.observe(b.span(t, true, 0))
	fileA, fileB := a.store.bundle(a.number), a.store.bundle(a.number)
	require.Len(t, fileA.Calls, 2, "both calls return the one entry")
	fileA.Calls, fileB.Calls = fileA.Calls[:1], fileB.Calls[1:]
	require.Len(t, fileA.Values, 1)

	engineCtx, engine, srv := transferTestCache(t)
	unchangedRowsTestLand(t, engineCtx, engine, fileA)
	second := unchangedRowsTestLand(t, engineCtx, engine, fileB)
	require.Equal(t, 1, second.Rows.Unchanged, "the second file's record is the one the engine merged")
	for _, frame := range []*ResultCall{a.frame, b.frame} {
		ran := false
		_, err := engine.GetOrInitCall(engineCtx, "test-session", srv,
			&CallRequest{ResultCall: frame.clone(), IsPersistable: true},
			func(context.Context) (AnyResult, error) {
				ran = true
				return NewResultForCall(&transferTestValue{Text: "ran again"}, frame)
			})
		require.NoError(t, err)
		require.False(t, ran, "%s hits", frame.Field)
	}
}

// An engine's reply to a landing is the same whether or not it teaches an
// unchanged record again, row by row: the service reads from it what the
// engine holds, and a record taught nothing again changes none of it.
func TestAnUnchangedRecordsReplyIsTheSame(t *testing.T) {
	t.Parallel()
	store, r, _ := storeTestPair(t, "replies")
	skipCtx, skip, _ := transferTestCache(t)
	allCtx, all, _ := transferTestCache(t)
	all.testNoUnchangedRows = true
	land := func(bundle ValueBundle) {
		t.Helper()
		a := unchangedRowsTestLand(t, skipCtx, skip, bundle)
		b := unchangedRowsTestLand(t, allCtx, all, bundle)
		require.Zero(t, b.Rows.Unchanged)
		a.Rows.Unchanged = 0
		require.Equal(t, b.Rows, a.Rows)
		require.Equal(t, b.Roots, a.Roots)
		require.Equal(t, b.Values, a.Values, "row by row")
	}
	first := store.bundle(r)
	land(first)
	land(first)
	store.setPart(r, testLiveOffer())
	changed := store.bundle(r)
	land(changed)
	land(changed)
	reply := unchangedRowsTestLand(t, skipCtx, skip, changed)
	require.Equal(t, 2, reply.Rows.Unchanged, "the engine that skips did skip")
}
