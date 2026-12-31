package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/internal/testutil/cachetest"
)

func landingTestEngine(t *testing.T, name string) *adoptTest {
	t.Helper()
	return newAdoptTest(t, filepath.Join(t.TempDir(), name+".db"))
}

// landingTestMerge merges into the cache to what the Cloud sends for a bundle of
// another engine's, and returns the number each of that engine's entries in it
// landed on, by the engine's number.
func landingTestMerge(t *testing.T, ctx context.Context, to *Cache, bundle ValueBundle) map[sharedResultID]sharedResultID {
	t.Helper()
	reply, err := to.MergeValues(ctx, CloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	senders := transferSenders(bundle)
	landed := make(map[sharedResultID]sharedResultID, len(reply.Values))
	for _, value := range reply.Values {
		landed[sharedResultID(senders[uint64(value.Ordinal)])] = sharedResultID(value.Number)
	}
	return landed
}

// landingTestFromCloud is bundle with res's row as the Cloud sends it: its
// record holds no snapshot, and the bundle offers the part where offered.
func landingTestFromCloud(t *testing.T, bundle ValueBundle, res AnyResult, offered bool) ValueBundle {
	t.Helper()
	out := bundle
	out.Rows = slices.Clone(bundle.Rows)
	for i := range out.Rows {
		row := &out.Rows[i]
		if row.Number != uint64(res.cacheSharedResult().id) {
			continue
		}
		var payload partTestEncoded
		require.NoError(t, json.Unmarshal(row.Record.Envelope.ObjectJSON, &payload))
		for part := range payload.Parts {
			payload.Parts[part] = partTestState{}
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		row.Record.Envelope.ObjectJSON, row.Record.SnapshotLinks = raw, nil
		if offered {
			offer := WirePartOffer(testLiveOffer())
			out.Outputs = append(slices.Clone(out.Outputs), TransferredOutput{Ordinal: row.Ordinal, Address: offer.Address, State: "completed", Value: &offer.Value, Chain: &offer.Chain, Owner: &offer.Owner})
		}
		return out
	}
	t.Fatalf("the bundle carries no entry %d", res.cacheSharedResult().id)
	return out
}

type landedEntry struct {
	state entryRun
	run   *RunName
	v     string
}

func landingTestEntry(t *testing.T, c *Cache, id sharedResultID) landedEntry {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	res := c.resultsByID[id]
	require.NotNil(t, res, "entry %d", id)
	return landedEntry{state: res.runState, run: res.run, v: namedValueDigest(res).String()}
}

// landingTestRunOf is the run res's own step made on w.
func landingTestRunOf(w *adoptTest, res AnyResult) RunName {
	return RunName{Cache: CacheID(w.c.ReportedIdentity().ID), Number: uint64(w.id(res))}
}

// Two runs of one call land as two entries, each named by its run, and so do
// the steps that follow from each. The call is answered with the lower
// numbered of the two.
func TestMergeLandsEachRunOnItsOwnEntry(t *testing.T) {
	t.Parallel()
	a, other, b := landingTestEngine(t, "a"), landingTestEngine(t, "other"), landingTestEngine(t, "b")
	// Both run lazy over one run of x.
	x := a.sel(nil, "x")
	landingTestMerge(t, other.ctx, other.c, exportTestBundle(t, a.ctx, a.c, x))
	first := a.sel(x, "lazy")
	a.evaluate(first)
	second := other.sel(other.sel(nil, "x"), "lazy")
	other.evaluate(second)
	require.NotEqual(t, a.id(first), 0)
	firstPure, secondPure := a.sel(first, "pure"), other.sel(second, "pure")

	one := landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, firstPure))
	two := landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, other.ctx, other.c, secondPure))

	lazyOne, lazyTwo := one[a.id(first)], two[other.id(second)]
	require.NotZero(t, lazyOne)
	require.NotZero(t, lazyTwo)
	require.NotEqual(t, lazyOne, lazyTwo)
	require.NotEqual(t, one[a.id(firstPure)], two[other.id(secondPure)])
	for id, run := range map[sharedResultID]RunName{lazyOne: landingTestRunOf(a, first), lazyTwo: landingTestRunOf(other, second)} {
		entry := landingTestEntry(t, b.c, id)
		require.Equal(t, &run, entry.run)
		require.Equal(t, run.Value().String(), entry.v)
	}

	got := b.sel(b.sel(nil, "x"), "lazy")
	require.Equal(t, lazyOne, b.id(got))
	require.Equal(t, one[a.id(firstPure)], b.id(b.sel(got, "pure")))
}

// A record of a run is taken by the unrun entry of its call, and a record of a
// step that hasn't run lands on the current entry of its call, or else is an
// entry that takes a run.
func TestMergeLandsUnrunSteps(t *testing.T) {
	t.Parallel()
	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	x := a.sel(nil, "x")
	xBundle := exportTestBundle(t, a.ctx, a.c, x)

	// d holds a's x and an unrun lazy over it.
	d := landingTestEngine(t, "d")
	landingTestMerge(t, d.ctx, d.c, xBundle)
	unrun := d.sel(d.sel(nil, "x"), "lazy")
	unrunBundle := exportTestBundle(t, d.ctx, d.c, unrun)

	// The record of the unrun step lands on b's unrun entry of the call.
	landingTestMerge(t, b.ctx, b.c, xBundle)
	own := b.sel(b.sel(nil, "x"), "lazy")
	landed := landingTestMerge(t, b.ctx, b.c, unrunBundle)
	require.Equal(t, b.id(own), landed[d.id(unrun)])

	// With no entry of the call it makes one, which the call is answered
	// with.
	e := landingTestEngine(t, "e")
	landingTestMerge(t, e.ctx, e.c, xBundle)
	landed = landingTestMerge(t, e.ctx, e.c, unrunBundle)
	number := landed[d.id(unrun)]
	entry := landingTestEntry(t, e.c, number)
	require.Equal(t, entryUnrun, entry.state)
	require.Nil(t, entry.run)
	require.Equal(t, RunName{Cache: CacheID(e.c.Identity().ID), Number: uint64(number)}.Value().String(), entry.v)
	require.Equal(t, number, e.id(e.sel(e.sel(nil, "x"), "lazy")))

	// The run arrives, with its part to take.
	ran := a.sel(x, "lazy")
	a.evaluate(ran)
	run := landingTestRunOf(a, ran)
	landed = landingTestMerge(t, e.ctx, e.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, true))
	require.NotEqual(t, number, landed[a.id(ran)])
	require.Equal(t, entryRan, landingTestEntry(t, e.c, landed[a.id(ran)]).state)
	adopted := landingTestEntry(t, e.c, number)
	require.Equal(t, entryAdopted, adopted.state)
	require.Equal(t, &run, adopted.run)
	require.Equal(t, run.Value().String(), adopted.v)
}

// A record of a run some of whose parts aren't there to take gives its run to
// no other entry, until another record of the run offers them.
func TestMergeGivesNoRunItCannotBackWithParts(t *testing.T) {
	t.Parallel()
	// The offers come to the entry as it is, decoded by a load before them,
	// or replace its value, expired by then.
	for _, name := range []string{"decoded", "expired"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
			x := a.sel(nil, "x")
			landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x))
			own := b.sel(b.sel(nil, "x"), "lazy")

			ran := a.sel(x, "lazy")
			a.evaluate(ran)
			run := landingTestRunOf(a, ran)
			bundle := exportTestBundle(t, a.ctx, a.c, ran)
			landed := landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, bundle, ran, false))
			number := landed[a.id(ran)]

			require.Equal(t, entryAdopted, landingTestEntry(t, b.c, number).state)
			require.Equal(t, entryUnrun, landingTestEntry(t, b.c, b.id(own)).state)
			if name == "decoded" {
				_, err := b.c.LoadResultByResultID(b.ctx, "test-session", b.srv, uint64(number))
				require.NoError(t, err)
			} else {
				landingTestExpire(b.c, number)
			}

			reply, err := b.c.MergeValues(b.ctx, CloudCacheID, protocoltest.Download(landingTestFromCloud(t, bundle, ran, true)))
			require.NoError(t, err)
			require.Equal(t, entryRan, landingTestEntry(t, b.c, number).state)
			adopted := landingTestEntry(t, b.c, b.id(own))
			require.Equal(t, entryAdopted, adopted.state)
			require.Equal(t, &run, adopted.run)
			// The reply says so, also where the entry took the run only as
			// the replaced value was released.
			was := own.cacheSharedResult().wasName()
			require.NotEmpty(t, was)
			require.Contains(t, reply.Adopted, Adoption{Number: uint64(b.id(own)), Value: run.Value(), Was: was, Run: &run})
		})
	}
}

func landingTestExpire(c *Cache, id sharedResultID) {
	c.egraphMu.RLock()
	res := c.resultsByID[id]
	c.egraphMu.RUnlock()
	mergeTestExpire(c, res)
}

// An entry takes the run of the record that replaced its value only once the
// old value's parts are gone: what it had computed of them backs none of the
// record's.
func TestMergeBacksNoReplacementWithTheOldValuesParts(t *testing.T) {
	t.Parallel()
	a := landingTestEngine(t, "a")
	a.extra = "extra"
	ran := a.sel(a.sel(nil, "x"), "lazy")
	a.evaluate(ran)
	bundle := exportTestBundle(t, a.ctx, a.c, ran)
	number := a.id(ran)
	// The evaluation of ran's step ends its operation on the session after it
	// answers, and a release that finds it active leaves the session's cleanup to
	// it. Wait for the cleanup: while the session records the entry, the entry is
	// in use, and the merge lands the record on a new entry instead of replacing
	// this one.
	cachetest.ReleaseSessionAndWait(t, a.ctx, a.c, cacheTestSessionID(t, a.ctx))
	landingTestExpire(a.c, number)

	// The record of the same run offers one of its two parts.
	landed := landingTestMerge(t, a.ctx, a.c, landingTestFromCloud(t, bundle, ran, true))
	require.Equal(t, number, landed[number])
	require.Equal(t, entryAdopted, landingTestEntry(t, a.c, number).state)
}

// While a replacement releases the old value, the entry still has that value's
// settled parts, and they back nothing of the record's: what was read out of
// the run answers no call in that time either.
func TestAReplacementWithoutItsFilesAnswersNoCallWhileTheOldValueIsReleased(t *testing.T) {
	t.Parallel()
	a := landingTestEngine(t, "a")
	ran := a.sel(a.sel(nil, "x"), "lazy")
	a.evaluate(ran)
	read := a.sel(ran, "made")
	bundle := landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, read), ran, false)
	number, readNumber := a.id(ran), a.id(read)
	frame, err := read.ResultCall()
	require.NoError(t, err)
	// The evaluation of ran's step ends its operation on the session after it
	// answers, and a release that finds it active leaves the session's cleanup to
	// it. Wait for the cleanup: while the session records the entry, the merge
	// retires the entry instead of replacing it in place, and the replacement
	// that the hook below holds open does not happen.
	cachetest.ReleaseSessionAndWait(t, a.ctx, a.c, cacheTestSessionID(t, a.ctx))
	// The record brings what was read out of the run, so nothing on the engine
	// uses the entry it replaces.
	_, removed, err := a.c.removePersistedEdge(a.ctx, readNumber)
	require.NoError(t, err)
	require.True(t, removed)
	landingTestExpire(a.c, number)

	releasing, release := make(chan struct{}), make(chan struct{})
	a.c.egraphMu.Lock()
	a.c.resultsByID[number].onRelease = func(context.Context) error {
		close(releasing)
		<-release
		return nil
	}
	a.c.egraphMu.Unlock()
	merged := make(chan error, 1)
	go func() {
		_, err := a.c.MergeValues(a.ctx, CloudCacheID, protocoltest.Download(bundle))
		merged <- err
	}()
	<-releasing

	ctx, cancel := context.WithTimeout(a.session("meanwhile"), 10*time.Second)
	defer cancel()
	missed := errors.New("the call missed")
	_, err = a.c.GetOrInitCall(ctx, "meanwhile", a.srv, &CallRequest{ResultCall: frame},
		func(context.Context) (AnyResult, error) { return nil, missed })
	close(release)
	require.ErrorIs(t, err, missed)
	require.NoError(t, <-merged)
}

// A record of another run is installed over no run, expired as it may be: in
// whatever order the merge brings what stands on the old one.
func TestMergeInstallsNoRunOverAnother(t *testing.T) {
	t.Parallel()
	for _, roots := range []string{"the new run alone", "the dependent first", "the new run first"} {
		t.Run(roots, func(t *testing.T) {
			t.Parallel()
			a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
			x := a.sel(nil, "x")
			old := a.sel(x, "lazy")
			a.evaluate(old)
			held := landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, old))[a.id(old)]
			parent := a.sel(old, "pure")
			mergeTestExpire(a.c, old.cacheSharedResult())
			landingTestExpire(b.c, held)
			fresh := a.sel(x, "lazy")
			a.evaluate(fresh)
			require.NotEqual(t, a.id(old), a.id(fresh))

			sent := []AnyResult{parent, fresh}
			if roots == "the new run alone" {
				sent = []AnyResult{fresh}
			}
			bundle := exportTestBundle(t, a.ctx, a.c, sent...)
			if roots == "the new run first" {
				slices.Reverse(bundle.Roots)
			}
			landed := landingTestMerge(t, b.ctx, b.c, bundle)
			require.NotEqual(t, held, landed[a.id(fresh)])
			run := landingTestRunOf(a, old)
			require.Equal(t, &run, landingTestEntry(t, b.c, held).run)
			if roots != "the new run alone" {
				require.Equal(t, held, landed[a.id(old)])
				require.Equal(t, []sharedResultID{held}, landingTestDependencies(b.c, landed[a.id(parent)]))
			}
		})
	}
}

// An expired entry of a value that is still in use doesn't stand before the
// live entry of the same value: a record and a held row of the value land on
// the live one.
func TestMergeLandsOnTheLiveEntryOfAValue(t *testing.T) {
	t.Parallel()
	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	x := a.sel(nil, "x")
	landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x))
	ran := a.sel(x, "lazy")
	a.evaluate(ran)
	bundle := landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, true)

	first := landingTestMerge(t, b.ctx, b.c, bundle)[a.id(ran)]
	_, err := b.c.LoadResultByResultID(b.ctx, "test-session", b.srv, uint64(first))
	require.NoError(t, err)
	landingTestExpire(b.c, first)
	second := landingTestMerge(t, b.ctx, b.c, bundle)[a.id(ran)]
	require.NotEqual(t, first, second)
	require.Equal(t, second, landingTestMerge(t, b.ctx, b.c, bundle)[a.id(ran)])

	pure := a.sel(ran, "pure")
	held := landingTestHeld(t, exportTestBundle(t, a.ctx, a.c, pure), ran, HeldRow{V: heldRowTestV(t, a.c, ran)})
	reply, err := b.c.MergeValues(b.ctx, CloudCacheID, protocoltest.Download(held))
	require.NoError(t, err)
	require.Empty(t, reply.Stale)
	require.Equal(t, []sharedResultID{second}, landingTestDependencies(b.c, sharedResultID(reply.Imported()[0].ResultID)))
}

// landingTestHeld is bundle with res's row sent as a held row of held, over
// the same rows.
func landingTestHeld(t *testing.T, bundle ValueBundle, res AnyResult, held HeldRow) ValueBundle {
	t.Helper()
	out := bundle
	out.Rows = append([]TransferredValue(nil), bundle.Rows...)
	for i, row := range out.Rows {
		if row.Number == uint64(res.cacheSharedResult().id) {
			out.Rows[i] = TransferredValue{Ordinal: row.Ordinal, Number: row.Number, Replacements: row.Replacements, Deps: row.Deps, ExpiresAtUnix: row.ExpiresAtUnix, Held: &held}
			return out
		}
	}
	t.Fatalf("the bundle carries no entry %d", res.cacheSharedResult().id)
	return out
}

func landingTestDependencies(c *Cache, id sharedResultID) []sharedResultID {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return slices.Clone([]sharedResultID(c.resultsByID[id].deps))
}

// Of two entries of one call, a held row lands on the one it names, by the
// recipient's number for it or by its value.
func TestMergeHeldRowLandsOnTheEntryItNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"number", "value"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
			x := a.sel(nil, "x")
			landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x))
			own := b.sel(b.sel(nil, "x"), "lazy")
			b.evaluate(own)
			ran := a.sel(x, "lazy")
			a.evaluate(ran)
			other := landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, ran))[a.id(ran)]
			require.NotEqual(t, b.id(own), other)

			pure := a.sel(ran, "pure")
			held := HeldRow{Number: uint64(other)}
			if name == "value" {
				held = HeldRow{V: heldRowTestV(t, a.c, ran)}
			}
			landed := landingTestMerge(t, b.ctx, b.c, landingTestHeld(t, exportTestBundle(t, a.ctx, a.c, pure), ran, held))
			require.Equal(t, other, landed[a.id(ran)])
			require.Equal(t, []sharedResultID{other}, landingTestDependencies(b.c, landed[a.id(pure)]))
			// The record installed over it has the sender's value.
			require.Equal(t, heldRowTestV(t, a.c, pure).String(), landingTestEntry(t, b.c, landed[a.id(pure)]).v)
		})
	}
}

// A held row whose entry was replaced, or hasn't run, is stale: the engine
// stands on no value that hasn't run.
func TestMergeHeldRowRefusesAnEntryItCantStandOn(t *testing.T) {
	t.Parallel()
	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	x := a.sel(nil, "x")
	landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x))
	unrun := b.sel(b.sel(nil, "x"), "lazy")
	unrunPure := b.sel(unrun, "pure")
	ran := a.sel(x, "lazy")
	a.evaluate(ran)
	full := exportTestBundle(t, a.ctx, a.c, a.sel(ran, "pure"))
	refused := func(why string, bundle ValueBundle) {
		reply, err := b.c.MergeValues(b.ctx, CloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		require.False(t, reply.Committed, why)
		require.Equal(t, []string{why}, reply.StaleWhy)
	}

	refused("hasn't run", landingTestHeld(t, full, ran, HeldRow{Number: uint64(b.id(unrun))}))
	refused("no entry", landingTestHeld(t, full, ran, HeldRow{Number: uint64(b.id(unrun)), Replacements: 1}))
	// A step that follows from an entry that hasn't run has no value of its
	// own to run either: nothing stands on it.
	above := a.sel(a.sel(ran, "pure"), "pure")
	refused("unbound", landingTestHeld(t, exportTestBundle(t, a.ctx, a.c, above), a.sel(ran, "pure"), HeldRow{Number: uint64(b.id(unrunPure))}))
}

// landingTestInClass reports whether other is in the entry's class.
func landingTestInClass(c *Cache, entry, other sharedResultID) bool {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return c.sharesClassLocked(entry, other)
}

// A merge says which of an engine's targets may not hold their record's value:
// one that is another run's, as a record of a step that hasn't run finds, what
// follows from it, and what a later merge puts over a held row of it.
func TestMergeReportsTargetsOfAnotherValue(t *testing.T) {
	t.Parallel()
	a, b, d := landingTestEngine(t, "a"), landingTestEngine(t, "b"), landingTestEngine(t, "d")
	xBundle := exportTestBundle(t, a.ctx, a.c, a.sel(nil, "x"))
	landingTestMerge(t, d.ctx, d.c, xBundle)
	landingTestMerge(t, b.ctx, b.c, xBundle)
	// d has not run its step.
	unrun := d.sel(d.sel(nil, "x"), "lazy")
	pure := d.sel(unrun, "pure")
	others := func(w *adoptTest, bundle ValueBundle) (map[uint64]bool, map[uint64]MergedValue) {
		t.Helper()
		reply, err := w.c.MergeValues(w.ctx, CloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		require.True(t, reply.Committed)
		senders := transferSenders(bundle)
		other, values := map[uint64]bool{}, map[uint64]MergedValue{}
		for _, value := range reply.Values {
			sender := senders[uint64(value.Ordinal)]
			other[sender], values[sender] = value.Other, value
		}
		return other, values
	}
	x := uint64(d.id(d.sel(nil, "x")))

	// b ran the step itself, and holds its own run, not the record's.
	own := b.sel(b.sel(nil, "x"), "lazy")
	b.evaluate(own)
	other, values := others(b, exportTestBundle(t, d.ctx, d.c, pure))
	lazyNumber, pureNumber := uint64(d.id(unrun)), uint64(d.id(pure))
	require.Equal(t, map[uint64]bool{x: false, lazyNumber: true, pureNumber: true}, other)
	require.Equal(t, heldRowTestV(t, b.c, own), values[lazyNumber].V)
	require.NotEmpty(t, values[pureNumber].V)

	// A record in a later part of a set file, over such an entry that an earlier
	// part put the held row's record on, is another value too.
	upper := d.sel(pure, "pure")
	later := exportTestBundle(t, d.ctx, d.c, upper)
	later.Rows = slices.Clone(later.Rows)
	for i, row := range later.Rows {
		if row.Number == pureNumber {
			later.Rows[i] = TransferredValue{Ordinal: row.Ordinal, Number: pureNumber, Deps: row.Deps, Held: &HeldRow{V: heldRowTestV(t, d.c, pure)}}
		}
	}
	checked, err := b.c.CheckRestoreValues(protocoltest.Download(later))
	require.NoError(t, err)
	checked.NameHeldRows(func(sender uint64) (PlacedRow, bool) {
		value := values[pureNumber]
		return PlacedRow{Number: value.Number, Replacements: value.Replacements, Other: value.Other}, sender == protocoltest.Number(pureNumber)
	})
	reply, err := b.c.RestoreCheckedValues(b.ctx, checked, nil, "test")
	require.NoError(t, err)
	require.True(t, reply.Committed, reply.StaleWhy)
	if reply.Release != nil {
		defer func() { require.NoError(t, reply.Release(b.ctx)) }()
	}
	other = map[uint64]bool{}
	for _, value := range reply.Values {
		other[transferSenders(later)[uint64(value.Ordinal)]] = value.Other
	}
	require.True(t, other[uint64(d.id(upper))])

	// A record of a run is its value on any engine, one without the step
	// included.
	ran := a.sel(a.sel(nil, "x"), "lazy")
	a.evaluate(ran)
	ranPure := a.sel(ran, "pure")
	other, _ = others(landingTestEngine(t, "e"), exportTestBundle(t, a.ctx, a.c, ranPure))
	require.Len(t, other, 3)
	require.NotContains(t, slices.Collect(maps.Values(other)), true)
}

// An engine names a held row by the V of its entry, and says of one that hasn't
// run that it is unbound: a store that has the entry under another engine's name
// finds it by the row's number.
func TestExportSaysThatAHeldRowIsUnbound(t *testing.T) {
	t.Parallel()
	d := landingTestEngine(t, "d")
	unrun := d.sel(d.sel(nil, "x"), "lazy")
	pure := d.sel(unrun, "pure")
	known := NewKnownRows()
	_, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, pure)
	known.Merged(rows)
	heldAs := func(res AnyResult) HeldRow {
		t.Helper()
		sent, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, d.sel(res, "pure"))
		for _, row := range sent.Rows {
			if row.Number == uint64(d.id(res)) {
				require.NotNil(t, row.Held)
				require.Nil(t, row.Run, "a held row names no run")
				return *row.Held
			}
		}
		t.Fatalf("the bundle doesn't hold entry %d", d.id(res))
		return HeldRow{}
	}
	own := landingTestRunOf(d, unrun)
	require.Equal(t, HeldRow{V: heldRowTestV(t, d.c, pure), Unbound: true}, heldAs(pure))
	// lazy over the entry is held too, by the name that its run will have.
	above := d.sel(unrun, "lazy")
	_, rows, _ = recordsOnlyCapture(t, d.ctx, d.c, known, above)
	known.Merged(rows)
	sent, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, above)
	require.Len(t, sent.Rows, 1)
	aboveRun := landingTestRunOf(d, above)
	require.Equal(t, &HeldRow{V: aboveRun.Value(), Unbound: true}, sent.Rows[0].Held)

	d.evaluate(unrun)
	require.Equal(t, own.Value(), heldRowTestV(t, d.c, unrun))
	require.Equal(t, HeldRow{V: heldRowTestV(t, d.c, pure)}, heldAs(pure), "its V is the same, and a run is behind it")
}

// A row the recipient knows is sent again once what its record names changes:
// the run it holds, or its V.
func TestExportCarriesAKnownRowAgainOnceItsRunChanges(t *testing.T) {
	t.Parallel()
	t.Run("runs its step", func(t *testing.T) {
		t.Parallel()
		d := landingTestEngine(t, "d")
		unrun := d.sel(d.sel(nil, "x"), "lazy")
		known := NewKnownRows()
		_, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, unrun)
		known.Merged(rows)
		again, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, unrun)
		held, _ := heldNumbers(again)
		require.True(t, held[uint64(d.id(unrun))])

		d.evaluate(unrun)
		after, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, unrun)
		_, full := heldNumbers(after)
		require.True(t, full[uint64(d.id(unrun))])
	})
	t.Run("adopts a run", func(t *testing.T) {
		t.Parallel()
		a, d := landingTestEngine(t, "a"), landingTestEngine(t, "d")
		x := a.sel(nil, "x")
		landingTestMerge(t, d.ctx, d.c, exportTestBundle(t, a.ctx, a.c, x))
		unrun := d.sel(d.sel(nil, "x"), "lazy")
		pure := d.sel(unrun, "pure")
		known := NewKnownRows()
		_, rows, _ := recordsOnlyCapture(t, d.ctx, d.c, known, pure)
		known.Merged(rows)
		again, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, pure)
		held, _ := heldNumbers(again)
		require.True(t, held[uint64(d.id(pure))])

		ran := a.sel(x, "lazy")
		a.evaluate(ran)
		landingTestMerge(t, d.ctx, d.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, true))
		require.Equal(t, entryAdopted, landingTestEntry(t, d.c, d.id(unrun)).state)
		after, _, _ := recordsOnlyCapture(t, d.ctx, d.c, known, pure)
		_, full := heldNumbers(after)
		require.True(t, full[uint64(d.id(pure))], "the step above is named again")
		require.True(t, full[uint64(d.id(unrun))], "the entry names another run")
	})
}

// The steps above an entry that took a run are renamed over it before the next
// merge commits, also one that was prepared before the entry took the run.
func TestMergeFindsTheStepsAboveAnAdopterByTheirNewNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"prepared after the adoption", "prepared before it"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
			x := a.sel(nil, "x")
			landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x))
			unrun := b.sel(b.sel(nil, "x"), "lazy")
			pure := b.sel(unrun, "pure")

			ran := a.sel(x, "lazy")
			a.evaluate(ran)
			over := a.sel(ran, "pure")
			bundle := exportTestBundle(t, a.ctx, a.c, over)
			var prepared *PreparedValueMerge
			prepare := func() {
				var err error
				prepared, err = b.c.PrepareValueMerge(b.ctx, CloudCacheID, protocoltest.Download(bundle))
				require.NoError(t, err)
			}
			if name == "prepared before it" {
				prepare()
			}
			landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, true))
			require.Equal(t, entryAdopted, landingTestEntry(t, b.c, b.id(unrun)).state)
			if prepared == nil {
				prepare()
			}

			reply, err := b.c.CommitValueMerge(b.ctx, prepared)
			require.NoError(t, err)
			senders := transferSenders(bundle)
			for _, value := range reply.Values {
				if sharedResultID(senders[uint64(value.Ordinal)]) == a.id(over) {
					require.Equal(t, b.id(pure), sharedResultID(value.Number))
					return
				}
			}
			t.Fatal("the reply carries no entry of the step above")
		})
	}
}

// A row above any record of a value is keyed over the V its entry holds,
// whichever of the records decided it.
func TestMergeKeysAParentOverTheValueItsDependencyLandsOn(t *testing.T) {
	t.Parallel()
	a, d, e := landingTestEngine(t, "a"), landingTestEngine(t, "d"), landingTestEngine(t, "e")
	x := a.sel(nil, "x")
	xBundle := exportTestBundle(t, a.ctx, a.c, x)
	landingTestMerge(t, d.ctx, d.c, xBundle)
	landingTestMerge(t, e.ctx, e.c, xBundle)
	old := d.sel(d.sel(nil, "x"), "lazy")
	parent := d.sel(old, "pure")
	mergeTestExpire(d.c, old.cacheSharedResult())
	fresh := d.sel(d.sel(nil, "x"), "lazy")
	require.NotEqual(t, d.id(old), d.id(fresh))

	landed := landingTestMerge(t, e.ctx, e.c, exportTestBundle(t, d.ctx, d.c, parent, fresh))
	require.Equal(t, landed[d.id(old)], landed[d.id(fresh)])
	e.c.egraphMu.RLock()
	res := e.c.resultsByID[landed[d.id(parent)]]
	v, frame := namedValueDigest(res), res.loadResultCall()
	e.c.egraphMu.RUnlock()
	key, err := e.c.callKey(frame)
	require.NoError(t, err)
	require.Equal(t, key, v)
}

// Of two runs that one merge brings, the call is answered with the lower
// numbered, in whatever order the bundle's roots reach them.
func TestMergeAnswersWithTheLowestNumberedRunOfOneMerge(t *testing.T) {
	t.Parallel()
	a, other := landingTestEngine(t, "a"), landingTestEngine(t, "other")
	x := a.sel(nil, "x")
	landingTestMerge(t, other.ctx, other.c, exportTestBundle(t, a.ctx, a.c, x))
	first := a.sel(x, "lazy")
	a.evaluate(first)
	second := other.sel(other.sel(nil, "x"), "lazy")
	other.evaluate(second)

	// c holds both runs, and sends them together.
	c := landingTestEngine(t, "c")
	firstPure, secondPure := a.sel(first, "pure"), other.sel(second, "pure")
	one := landingTestMerge(t, c.ctx, c.c, exportTestBundle(t, a.ctx, a.c, firstPure))
	two := landingTestMerge(t, c.ctx, c.c, exportTestBundle(t, other.ctx, other.c, secondPure))
	load := func(id sharedResultID) AnyResult {
		res, err := c.c.LoadResultByResultID(c.ctx, "test-session", c.srv, uint64(id))
		require.NoError(t, err)
		return res
	}
	bundle := exportTestBundle(t, c.ctx, c.c, load(one[a.id(firstPure)]), load(two[other.id(secondPure)]))
	require.Len(t, bundle.Roots, 2)
	// The walk from the roots reaches the higher numbers first.
	slices.Reverse(bundle.Roots)

	b := landingTestEngine(t, "b")
	landed := landingTestMerge(t, b.ctx, b.c, bundle)
	lower, higher := landed[one[a.id(first)]], landed[two[other.id(second)]]
	require.Less(t, lower, higher)
	require.Equal(t, lower, b.id(b.sel(b.sel(nil, "x"), "lazy")))
}

// A hit that only a digest that only finds results reaches teaches the engine
// nothing of the call, and its evidence says so, for the Cloud to take nothing of
// the call from it either.
func TestALookupOnlyHitSaysThatItWasFoundOnly(t *testing.T) {
	t.Parallel()
	a := landingTestEngine(t, "a")
	declaration := digest.FromString("declared")
	// declare declares command over no run, found by one digest whatever the
	// command. A request of one that looks it up by that digest carries it.
	declare := func(session, command string, byDeclaration bool) (AnyResult, *ResultCall, *CacheDecision) {
		t.Helper()
		frame := &ResultCall{
			Kind: ResultCallKindField, Field: "declare", Type: NewResultCallType(String("").Type()), FollowsFromInputs: true,
			Args: []*ResultCallArg{{Name: "command", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: command}}},
		}
		if byDeclaration {
			frame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelLookupOnly, Digest: declaration}}
		}
		evidence := &CacheDecision{}
		res, err := a.c.GetOrInitCall(currentEntryTestSession(a.ctx, a.c, session), session, a.srv,
			&CallRequest{ResultCall: frame, CacheEvidence: evidence},
			func(ctx context.Context) (AnyResult, error) {
				res, err := NewResultForCall(String(command), frame)
				if err != nil {
					return nil, err
				}
				return res.WithContentDigest(ctx, declaration, call.ExtraDigestLabelLookupOnly)
			})
		require.NoError(t, err)
		return res, frame, evidence
	}
	first, _, made := declare("declaring-a", "first", false)
	found, asked, hit := declare("declaring-a", "second", true)
	require.Equal(t, a.id(first), a.id(found), "the digest finds the other declaration")
	ran, _, own := declare("declaring-b", "second", false)
	require.NotEqual(t, a.id(first), a.id(ran))
	require.False(t, made.HitFoundOnly)
	require.True(t, hit.HitFoundOnly)
	require.False(t, own.HitFoundOnly)

	request, err := asked.deriveRecipeDigest(a.c)
	require.NoError(t, err)
	require.NotContains(t, a.c.EquivalentEntries(request.String()), uint64(a.id(first)))
	require.False(t, landingTestInClass(a.c, a.id(first), a.id(ran)))
}

// landingTestMergeCall merges into engine a bundle of w's with its call of
// frame, over the input it names, which returned made. It returns the entries
// the input and made landed on.
func landingTestMergeCall(t *testing.T, engine, w *adoptTest, frame *ResultCall, input, made AnyResult) (sharedResultID, sharedResultID) {
	t.Helper()
	bundle := exportTestBundle(t, w.ctx, w.c, made, input)
	ordinals := map[sharedResultID]TransferOrdinal{}
	for _, value := range bundle.Rows {
		ordinals[sharedResultID(value.Number)] = value.Ordinal
	}
	// The Cloud keeps the call under its K and names its inputs by their Vs.
	kept := testStoreCallOf(t, w.c, frame)
	require.Len(t, kept.Inputs, 1)
	bundle.InputDigests = [][]string{{kept.Inputs[0].String()}}
	bundle.Calls = []TransferredCall{{Value: ordinals[w.id(made)], Inputs: []int{1}, Self: kept.Self, Key: kept.Key, Extras: kept.Extras}}
	landed := landingTestMerge(t, engine.ctx, engine.c, bundle)
	return landed[w.id(input)], landed[w.id(made)]
}

// landingTestCallHits makes engine's call of frame, which must be answered
// by the entry answer.
func landingTestCallHits(t *testing.T, engine *adoptTest, frame *ResultCall, answer sharedResultID) {
	t.Helper()
	ran := false
	res, err := engine.c.GetOrInitCall(engine.ctx, "test-session", engine.srv, &CallRequest{ResultCall: frame},
		func(context.Context) (AnyResult, error) {
			ran = true
			return engine.sel(nil, "base"), nil
		})
	require.NoError(t, err)
	require.False(t, ran, "the call is answered")
	require.Equal(t, answer, engine.id(res))
}

// The recipe of an input that is a run, or a step over one, is shared by every
// run. A bundle names the input of a call by its V, so the calls of two engines
// stay apart, and each answers over its own value.
func TestMergedCallsJoinNoRunsByTheirInputs(t *testing.T) {
	t.Parallel()
	build := func(x sharedResultID) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "build", Type: NewResultCallType((&adoptTestValue{}).Type()), Receiver: &ResultCallRef{ResultID: uint64(x)}}
	}
	for _, tc := range []struct {
		name string
		over func(*adoptTest, AnyResult) AnyResult
	}{
		{"a run", func(_ *adoptTest, x AnyResult) AnyResult { return x }},
		{"a step over a run", func(w *adoptTest, x AnyResult) AnyResult { return w.sel(x, "pure") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, b, engine := landingTestEngine(t, "a"), landingTestEngine(t, "b"), landingTestEngine(t, "engine")
			var inputs, answers []sharedResultID
			for _, w := range []*adoptTest{a, b} {
				x := w.sel(w.sel(nil, "x"), "lazy")
				w.evaluate(x)
				input := tc.over(w, x)
				// Each engine's call answered with a value of its own.
				made := w.sel(nil, "base")
				if w == b {
					made = w.sel(made, "pure")
				}
				in, answer := landingTestMergeCall(t, engine, w, build(w.id(input)), input, made)
				inputs, answers = append(inputs, in), append(answers, answer)
			}
			require.NotEqual(t, inputs[0], inputs[1])
			require.NotEqual(t, answers[0], answers[1])
			require.False(t, landingTestInClass(engine.c, inputs[0], inputs[1]))
			require.False(t, landingTestInClass(engine.c, inputs[1], inputs[0]))
			for i, input := range inputs {
				landingTestCallHits(t, engine, build(input), answers[i])
			}
		})
	}
}

// A call that can differ can return a value whose own step follows from its inputs,
// as a module function does that returns a directory holding a text it made up. Two
// engines' calls over one input have one key and one term, and an engine that merges
// both finds either value by them, and keeps the two apart: a step over one answers
// for no step over the other.
func TestMergedCallsJoinNoValuesTheyReturned(t *testing.T) {
	t.Parallel()
	engine := landingTestEngine(t, "engine")
	call := func(x sharedResultID) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "fn", Type: NewResultCallType((&adoptTestValue{}).Type()), Receiver: &ResultCallRef{ResultID: uint64(x)}}
	}
	var input sharedResultID
	var answers, over []sharedResultID
	var key digest.Digest
	for i, name := range []string{"a", "b"} {
		w := landingTestEngine(t, name)
		base := w.sel(nil, "base")
		made := w.sel(base, "pure")
		if i == 1 {
			made = w.sel(made, "pure")
		}
		follows := made.cacheSharedResult().loadResultCall()
		require.False(t, follows.canDiffer(), "the returned value's own step follows from its inputs")
		in, answer := landingTestMergeCall(t, engine, w, call(w.id(base)), base, made)
		if i == 1 {
			require.Equal(t, input, in, "both calls are over one input")
			require.Equal(t, key, testStoreCallOf(t, w.c, call(w.id(base))).Key, "and have one key")
		}
		input, key = in, testStoreCallOf(t, w.c, call(w.id(base))).Key
		answers = append(answers, answer)
	}
	require.NotEqual(t, answers[0], answers[1])
	require.Subset(t, engine.c.foundByForTest(key.String()), answers, "the call finds both")
	require.False(t, landingTestInClass(engine.c, answers[0], answers[1]))
	require.False(t, landingTestInClass(engine.c, answers[1], answers[0]))
	for _, answer := range answers {
		returned, err := engine.c.LoadResultByResultID(engine.ctx, "test-session", engine.srv, uint64(answer))
		require.NoError(t, err)
		over = append(over, engine.id(engine.sel(returned, "step")))
	}
	require.NotEqual(t, over[0], over[1], "a step over one doesn't answer for a step over the other")
	landingTestCallHits(t, engine, call(input), answers[0])
}

// A call of module code takes the module by its implementation digest, or its
// V, which the encoded call doesn't name. So does the process of a module, which
// has the module as an argument. A merged one is taught over it, so
// that a fresh engine answers the call.
func TestMergedCallsOfModuleCodeAreAnswered(t *testing.T) {
	t.Parallel()
	implementation := digest.FromString("a module's implementation")
	fn := func(module sharedResultID) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "fn", Type: NewResultCallType((&adoptTestValue{}).Type()),
			Module: &ResultCallModule{Name: "mod", ResultRef: &ResultCallRef{ResultID: uint64(module)}}}
	}
	process := func(module sharedResultID) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "process", Type: NewResultCallType((&adoptTestValue{}).Type()),
			Args: []*ResultCallArg{{Name: "moduleContext", Code: true, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: uint64(module)}}}}}
	}
	for _, tc := range []struct {
		name     string
		fn       func(sharedResultID) *ResultCall
		declared bool
	}{
		{"a function, implementation digest", fn, true},
		{"a function, no implementation digest", fn, false},
		{"a process, implementation digest", process, true},
		{"a process, no implementation digest", process, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fn, declared := tc.fn, tc.declared
			a, engine := landingTestEngine(t, "a"), landingTestEngine(t, "engine")
			module := a.sel(a.sel(nil, "x"), "lazy")
			a.evaluate(module)
			if declared {
				require.NoError(t, a.c.TeachContentDigest(a.ctx, module, implementation, call.ExtraDigestLabelLookupOnly))
			}
			landed, answer := landingTestMergeCall(t, engine, a, fn(a.id(module)), module, a.sel(nil, "base"))
			landingTestCallHits(t, engine, fn(landed), answer)
		})
	}
}
