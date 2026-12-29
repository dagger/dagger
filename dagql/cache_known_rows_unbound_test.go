package dagql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/snapshots/config"
)

// unboundTestStep is a step of w's that can differ and hasn't run.
func unboundTestStep(w *adoptTest) AnyResult { return w.sel(w.sel(nil, "base"), "lazy") }

// unboundTestRun is the run that store's record of res, of w's cache, names.
func unboundTestRun(store *testStore, w *adoptTest, res AnyResult) *RunName {
	return store.entry(store.numberOf(w.c, res)).run
}

// sentOverUnrunTest reports whether known has entry number as last sent over
// an unrun step.
func sentOverUnrunTest(known *KnownRows, number sharedResultID) bool {
	known.mu.Lock()
	defer known.mu.Unlock()
	_, ok := known.overUnrun[uint64(number)]
	return ok
}

// unboundTestExport exports root against known, records alone or with
// output's snapshot part selected.
func unboundTestExport(t *testing.T, ctx context.Context, c *Cache, known *KnownRows, parts bool, root, output AnyResult) (ValueBundle, ExportedRows) {
	t.Helper()
	if parts {
		values := linkTestCapture(t, ctx, c, known, output, root)
		return values.Bundle, values.Rows
	}
	bundle, rows, _ := recordsOnlyCapture(t, ctx, c, known, root)
	return bundle, rows
}

// d exports f, a step that follows, over x before x runs, and once x has run
// exports a step over f: one the first export carried too (again), or a new
// one. The second export walks through f, which the store last got unbound, to
// x: the store learns of x's run and doesn't send x as unrun, which an engine
// with a run of its own would answer with d's values over d's. It carries f
// too, bound, so that a later export ends its walk there.
//
// d may merge the store's record of f back in between (download), which is of
// f before x ran, and says nothing of the run.
func TestAnExportWalksThroughARowSentUnbound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ parts, again, download bool }{
		{}, {again: true}, {download: true}, {parts: true}, {parts: true, again: true}, {parts: true, download: true},
	} {
		t.Run(fmt.Sprintf("parts=%v/again=%v/download=%v", c.parts, c.again, c.download), func(t *testing.T) {
			t.Parallel()
			a, d := landingTestEngine(t, "a"), landingTestEngine(t, "d")
			a.steps.name, d.steps.name = "a", "d"
			store := newTestStore(t)
			known := NewKnownRows()

			xd := unboundTestStep(d)
			fd := d.sel(xd, "proj")
			// The selected part is of a row that has nothing to do with x, so
			// that only parts being selected differs between the two cases.
			output := persistedListTestResult(t, d.ctx, d.c, d.srv, "beside", &transferTestValue{Text: "pending"})
			transferTestDependency(d.c, d.ctx, fd, output)
			firstRoot := fd
			if c.again {
				firstRoot = d.sel(fd, "pure")
			}
			first, rows := unboundTestExport(t, d.ctx, d.c, known, c.parts, firstRoot, output)
			store.mergeFrom(CacheID(d.c.Identity().ID), first)
			known.Merged(rows)
			require.Nil(t, unboundTestRun(store, d, xd))
			require.True(t, sentOverUnrunTest(known, d.id(fd)))

			d.evaluate(xd)
			if c.download {
				bundle := store.bundle(store.numberOf(d.c, fd))
				reply, err := d.c.MergeValues(d.ctx, CloudCacheID, bundle)
				require.NoError(t, err)
				require.True(t, reply.Committed)
				store.checkReply(d.c, bundle, reply)
				known.Received(reply)
			}
			sd := d.sel(fd, "pure")
			second, rows := unboundTestExport(t, d.ctx, d.c, known, c.parts, sd, output)
			store.mergeFrom(CacheID(d.c.Identity().ID), second)
			known.Merged(rows)
			require.False(t, sentOverUnrunTest(known, d.id(fd)), "a later walk ends at f again")
			run := landingTestRunOf(d, xd)
			require.Equal(t, &run, unboundTestRun(store, d, xd))

			xa := unboundTestStep(a)
			a.evaluate(xa)
			onS := store.numberOf(d.c, sd)
			landed := unboundTestDownload(t, a, store.bundle(onS))[onS]
			require.NotEqual(t, a.id(a.sel(a.sel(xa, "proj"), "pure")), landed, "a doesn't answer over its own x with d's value")
		})
	}
}

// unboundTestDownload has w merge a store's bundle, and returns the entry that each row
// landed on, by the store's number.
func unboundTestDownload(t *testing.T, w *adoptTest, bundle ValueBundle) map[uint64]sharedResultID {
	t.Helper()
	reply, err := w.c.MergeValues(w.ctx, CloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	numbers := transferSenders(bundle)
	landed := map[uint64]sharedResultID{}
	for _, value := range reply.Values {
		landed[numbers[uint64(value.Ordinal)]] = sharedResultID(value.Number)
	}
	return landed
}

// d uploads g, over f, over x, steps that follow, before x runs, and then runs
// x. It downloads f, whose record is of before x ran, and then g, which the
// store sends over f held, as d's f is a copy of its own now. Neither says the
// store has heard of x's run: d's next upload still walks through g and f to x.
// So it does on a connection after that upload's, which knows none of what it
// sent.
func TestADownloadThroughAHeldRowHidesNoRun(t *testing.T) {
	t.Parallel()
	for _, reconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("reconnected=%v", reconnected), func(t *testing.T) {
			t.Parallel()
			a, d := landingTestEngine(t, "a"), landingTestEngine(t, "d")
			a.steps.name, d.steps.name = "a", "d"
			store := newTestStore(t)
			known := NewKnownRows()
			// download has d merge a bundle of the store's.
			download := func(bundle ValueBundle) {
				reply, err := d.c.MergeValues(d.ctx, CloudCacheID, bundle)
				require.NoError(t, err)
				require.True(t, reply.Committed)
				store.checkReply(d.c, bundle, reply)
				held := map[TransferOrdinal]bool{}
				for _, row := range bundle.Rows {
					held[row.Ordinal] = row.Held != nil
				}
				for _, value := range reply.Values {
					require.Equal(t, held[value.Ordinal], value.Held, "the reply names the bundle's held rows")
				}
				known.Received(reply)
			}

			xd := unboundTestStep(d)
			fd := d.sel(xd, "proj")
			gd := d.sel(fd, "pure")
			first, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, gd)
			store.mergeFrom(CacheID(d.c.Identity().ID), first)
			known.Merged(rows)
			if reconnected {
				known = NewKnownRows()
			}

			d.evaluate(xd)
			onF, onG := store.numberOf(d.c, fd), store.numberOf(d.c, gd)
			download(store.bundle(onF))
			download(store.bundleFor([]uint64{onF}, onG))

			sd := d.sel(gd, "proj")
			second, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, sd)
			store.mergeFrom(CacheID(d.c.Identity().ID), second)
			known.Merged(rows)
			run := landingTestRunOf(d, xd)
			require.Equal(t, &run, unboundTestRun(store, d, xd), "the store has heard of x's run")

			xa := unboundTestStep(a)
			a.evaluate(xa)
			onS := store.numberOf(d.c, sd)
			landed := unboundTestDownload(t, a, store.bundle(onS))[onS]
			require.NotEqual(t, a.id(a.sel(a.sel(a.sel(xa, "proj"), "pure"), "proj")), landed, "a doesn't answer over its own x with d's value")
		})
	}
}

// A record a download carries is known only where all below it is shown to the
// recipient: by records the download carried too, or by a held row of an entry
// this cache knows and last sent over no unrun step.
func TestADownloadShowsOnlyWhatItsRecordsStandOn(t *testing.T) {
	t.Parallel()
	rev := RowRevision{Replacements: 1}
	known := NewKnownRows()
	known.Merged(ExportedRows{
		Full:      map[uint64]RowRevision{1: rev, 2: rev, 3: rev},
		OverUnrun: map[uint64]bool{2: true},
	})
	value := func(number uint64, deps ...uint64) MergedValue {
		return MergedValue{Number: number, Revision: rev, Deps: deps}
	}
	held := func(number uint64, revision RowRevision) MergedValue {
		return MergedValue{Number: number, Revision: revision, Held: true}
	}
	other, unbound := value(16, 1), value(17, 1)
	other.Other = true
	unbound.Name.Unbound = true

	known.Received(MergeReply{Values: []MergedValue{
		held(1, rev), held(2, rev), held(3, RowRevision{Replacements: 2}), held(4, rev),
		value(10), value(11, 1, 10),
		value(12, 2), value(13, 3), value(14, 4), value(15, 1, 14),
		other, value(18, 16), unbound, value(19, 17),
	}})

	for number, shown := range map[uint64]bool{
		10: true, 11: true,
		12: false, 13: false, 14: false, 15: false,
		16: false, 17: false, 18: false, 19: false,
	} {
		knows, _ := known.lookup(number, rev)
		require.Equal(t, shown, knows, "entry %d", number)
	}
}

// A step that follows two, of which only one runs, stays unbound. The export
// after that run walks through it to the one that ran, and once the store has
// that one as bound, the walk ends there again.
func TestAnExportWalksToTheOneInputThatRan(t *testing.T) {
	t.Parallel()
	d := landingTestEngine(t, "d")
	d.steps.name = "d"
	store := newTestStore(t)
	known := NewKnownRows()
	xd := unboundTestStep(d)
	yd := d.sel(d.sel(nil, "y"), "lazy")
	fd := d.sel(xd, "proj")
	transferTestDependency(d.c, d.ctx, fd, yd)
	// export has the store merge an export of fd, and reports which of xd and yd it named.
	export := func() (x, y bool) {
		bundle, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, fd)
		store.mergeFrom(CacheID(d.c.Identity().ID), bundle)
		known.Merged(rows)
		held, full := heldNumbers(bundle)
		named := func(res AnyResult) bool { return held[uint64(d.id(res))] || full[uint64(d.id(res))] }
		return named(xd), named(yd)
	}

	export()
	require.Nil(t, unboundTestRun(store, d, xd))

	d.evaluate(xd)
	x, y := export()
	require.True(t, x)
	require.False(t, y, "nothing is new of the one that didn't run")
	require.NotNil(t, unboundTestRun(store, d, xd))

	x, _ = export()
	require.False(t, x)
}

// An export counts the rows its recipient knew that it walked all the same, for
// a step below them that hadn't run when they were sent.
func TestAnExportCountsTheRowsItWalksAgain(t *testing.T) {
	t.Parallel()

	d := landingTestEngine(t, "d")
	known := NewKnownRows()
	xd := unboundTestStep(d)
	fd := d.sel(xd, "proj")
	// Records alone: with parts selected the walk goes through every row.
	walkedAgain := func() (walked int) {
		selection := ValueSelection{Roots: []AnyResult{fd}, Known: known}
		require.NoError(t, d.c.WithExportedValues(d.ctx, selection, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
			walked = values.WalkedAgain
			known.Merged(values.Rows)
			return nil
		}))
		return walked
	}

	require.Zero(t, walkedAgain(), "nothing is known yet")
	require.Equal(t, 2, walkedAgain(), "x, unrun, and the step that follows it")
	d.evaluate(xd)
	require.Equal(t, 1, walkedAgain(), "the step that follows, to find that x ran")
	require.Zero(t, walkedAgain())
}
