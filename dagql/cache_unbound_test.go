package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
)

// testRowName is res's name as a row of its state carries it.
func testRowName(t *testing.T, ctx context.Context, c *Cache, res *sharedResult) RowName {
	t.Helper()
	state, ok := c.resultState(ctx, res, nil)
	require.True(t, ok)
	return state.Name
}

// A row says an entry is unbound until a run of it is named, and names it by O:
// its call hashed with each bound input's V and each unbound input's O. A step
// that follows from an unbound entry is unbound too.
func TestCacheRowNamesAnUnboundEntry(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	name := func(res AnyResult) RowName { return testRowName(t, w.ctx, w.c, res.cacheSharedResult()) }
	x := w.sel(nil, "x")
	lazy := w.sel(x, "lazy")
	over := w.sel(lazy, "lazy")
	follows := w.sel(lazy, "pure")

	// x has run, so it goes by its V, and lazy's O is its call over that.
	require.False(t, name(x).Unbound)
	require.NotEmpty(t, name(x).Value)
	frame, err := lazy.ResultCall()
	require.NoError(t, err)
	key, err := w.c.callKey(frame)
	require.NoError(t, err)
	require.Equal(t, RowName{Unbound: true, UnboundCall: key}, name(lazy))

	// Over lazy, which hasn't run, O goes by lazy's O.
	before := name(over)
	require.True(t, before.Unbound)
	require.NotEmpty(t, before.UnboundCall)
	require.NotEqual(t, key, before.UnboundCall)
	require.True(t, name(follows).Unbound)
	require.Empty(t, name(follows).Value)

	// A miss of the step over lazy is asked by the same O, with lazy named by
	// its own and marked.
	missed := func(res AnyResult) RemoteMiss {
		t.Helper()
		frame, err := res.ResultCall()
		require.NoError(t, err)
		return namedMiss(t, w.c, frame)
	}
	require.Equal(t, before.UnboundCall, missed(over).Asked())
	require.Equal(t, []LookupInput{{Digests: []digest.Digest{key}, Unbound: true}}, missed(over).Named)
	require.Equal(t, key, missed(lazy).Asked())
	require.Equal(t, []LookupInput{{Digests: []digest.Digest{name(x).Value}}}, missed(lazy).Named)

	// Once lazy has run, what follows from it is bound, and the step over it
	// is named over lazy's V.
	w.evaluate(lazy)
	require.False(t, name(lazy).Unbound)
	require.NotEmpty(t, name(lazy).Value)
	require.False(t, name(follows).Unbound)
	require.NotEmpty(t, name(follows).Value)
	after := name(over)
	require.True(t, after.Unbound)
	require.NotEqual(t, before.UnboundCall, after.UnboundCall)
}

// An entry that takes a run is named on the row of the call or evaluation that
// caused it, since it may never be evaluated, and have no row of its own.
func TestCacheRowNamesTheEntriesThatTookARun(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	w.evaluate(a)
	// x and y are found equal while a call runs, so u takes a's run then.
	content := digest.FromString("the same input")
	require.NoError(t, w.c.TeachContentDigest(w.ctx, w.sel(nil, "x"), content))
	y := w.sel(nil, "y")
	frame := cacheTestIntCall("row-adoptions")
	req := cacheTestArmedRequest(frame)
	made, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
		if err := w.c.TeachContentDigest(ctx, y, content); err != nil {
			return nil, err
		}
		return cacheTestIntResult(frame, 1), nil
	})
	require.NoError(t, err)

	took := testRowName(t, w.ctx, w.c, u.cacheSharedResult())
	require.False(t, took.Unbound)
	require.Equal(t, testRowName(t, w.ctx, w.c, a.cacheSharedResult()).Value, took.Value)
	// u's row and its adoption also name the V it was made with.
	require.NotEmpty(t, took.Was)
	require.NotEqual(t, took.Value, took.Was)
	// And the run it took.
	run := w.c.ownRunName(a.cacheSharedResult())
	require.Equal(t, &run, took.Run)
	// So does a row read while u was unbound and completed after.
	since := RowName{Unbound: true}
	w.c.nameUnbound(w.ctx, u.cacheSharedResult(), &since)
	require.Equal(t, took, since)
	require.Equal(t, []Adoption{{Number: uint64(w.id(u)), Value: took.Value, Was: took.Was, Run: &run}}, req.CacheEvidence.TakeRunAdoptions(made))
}

// A call that hits teaches the entry what it was asked by, which can find two
// calls equal: its row names the entries that took a run then.
func TestCacheHitRowNamesTheEntriesThatTookARun(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	w.evaluate(a)
	w.equate("x")
	y := w.sel(nil, "y")
	frame := y.cacheSharedResult().loadResultCall().clone()
	frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString("the same input")})
	req := cacheTestArmedRequest(frame)
	found, err := w.c.GetOrInitCall(w.ctx, "s", w.srv, req, func(context.Context) (AnyResult, error) {
		return nil, errors.New("the call hits")
	})
	require.NoError(t, err)
	require.Equal(t, CacheOutcomeHit, req.CacheEvidence.Outcome)

	took := testRowName(t, w.ctx, w.c, u.cacheSharedResult())
	require.False(t, took.Unbound)
	require.NotEmpty(t, took.Was)
	run := w.c.ownRunName(a.cacheSharedResult())
	require.Equal(t, []Adoption{{Number: uint64(w.id(u)), Value: took.Value, Was: took.Was, Run: &run}}, req.CacheEvidence.TakeRunAdoptions(found))
}

// nextRow is the row of a call that touches no entry of the test: it names the
// entries that took runs that no row before it did.
func (w *adoptTest) nextRow(field string) []Adoption {
	w.t.Helper()
	frame := cacheTestIntCall(field)
	req := cacheTestArmedRequest(frame)
	res, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, req, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(frame, 1), nil
	})
	require.NoError(w.t, err)
	return req.CacheEvidence.TakeRunAdoptions(res)
}

// What a row would have named waits for one the service reads: a call whose
// decision no span reports, one that failed, and what takes a run under no call
// at all, leave it to the next row.
func TestCacheAdoptionsWaitForARowThatIsWritten(t *testing.T) {
	t.Parallel()

	for name, unwritten := range map[string]func(*adoptTest, func(context.Context) error){
		"a call whose decision is not written": func(w *adoptTest, equate func(context.Context) error) {
			frame := cacheTestIntCall("unwritten")
			_, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, cacheTestArmedRequest(frame), func(ctx context.Context) (AnyResult, error) {
				return cacheTestIntResult(frame, 1), equate(ctx)
			})
			require.NoError(w.t, err)
		},
		"a call that failed": func(w *adoptTest, equate func(context.Context) error) {
			frame := cacheTestIntCall("failed")
			req := cacheTestArmedRequest(frame)
			failed := errors.New("failed")
			res, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
				if err := equate(ctx); err != nil {
					return nil, err
				}
				return nil, failed
			})
			require.ErrorIs(w.t, err, failed)
			require.Equal(w.t, CacheOutcomeExecuted, req.CacheEvidence.Outcome, "its row is written")
			require.Empty(w.t, req.CacheEvidence.TakeRunAdoptions(res))
		},
		"no call": func(w *adoptTest, equate func(context.Context) error) {
			require.NoError(w.t, equate(w.ctx))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.evaluate(a)
			w.equate("x")
			y := w.sel(nil, "y")
			unwritten(w, func(ctx context.Context) error {
				return w.c.TeachContentDigest(ctx, y, digest.FromString("the same input"))
			})

			row := w.nextRow("written")
			require.Len(t, row, 1)
			require.Equal(t, uint64(w.id(u)), row[0].Number)
			require.Empty(t, w.nextRow("after"), "a row takes what it names")
		})
	}
}

// A step over two steps that haven't run is renamed as each takes a run. Rows
// name every rename with the V the step gave up, marked where it still stands
// on an unrun step, so that the service finds what was asked over any of them.
func TestCacheRowsNameEachRenameOfAStepOverUnrunSteps(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	ranX, ranBase := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "base"), "lazy")
	overY, overZ := w.sel(w.sel(nil, "y"), "lazy"), w.sel(w.sel(nil, "z"), "lazy")
	other, err := overZ.ID()
	require.NoError(t, err)
	res, err := overY.(AnyObjectResult).Select(w.ctx, w.srv, Selector{Field: "both", Args: []NamedInput{{Name: "other", Value: NewID[*adoptTestValue](other)}}})
	require.NoError(t, err)
	both := res.cacheSharedResult()
	w.evaluate(ranX)
	w.evaluate(ranBase)
	first := namedValueDigest(both)

	w.equate("x", "y")
	earlier := w.nextRow("after the first")
	between := namedValueDigest(both)
	require.NotEqual(t, first, between)
	require.Contains(t, earlier, Adoption{Number: uint64(both.id), Value: between, Was: first, Unbound: true})
	require.Contains(t, AdoptionAttrs(earlier)[0].Value.AsStringSlice(),
		fmt.Sprintf("%d/%d/%s/%s/unbound", both.id, both.replacements, between, first))

	for _, field := range []string{"base", "z"} {
		require.NoError(t, w.c.TeachContentDigest(w.ctx, w.sel(nil, field), digest.FromString("another input")))
	}
	later := w.nextRow("after the second")
	last := namedValueDigest(both)
	require.NotEqual(t, between, last)
	require.Contains(t, later, Adoption{Number: uint64(both.id), Value: last, Was: between})
}

// A step above two steps is named again as the second takes a run, while it is
// being named for the first. What it held in between, over the V that a step
// below it was about to give up, isn't named as that of a bound entry.
func TestCacheRowsNameAStepRenamedTwiceAtOnce(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	w.evaluate(w.made(w.ctx, "x"))
	w.evaluate(w.made(w.ctx, "base"))
	overY, overZ := w.made(w.ctx, "y"), w.made(w.ctx, "z")
	pure := w.sel(overZ, "pure")
	other, err := pure.ID()
	require.NoError(t, err)
	both, err := overY.(AnyObjectResult).Select(w.ctx, w.srv, Selector{Field: "both", Args: []NamedInput{{Name: "other", Value: NewID[*adoptTestValue](other)}}})
	require.NoError(t, err)
	z, another := w.sel(nil, "z"), digest.FromString("another input")
	require.NoError(t, w.c.TeachContentDigest(w.ctx, w.sel(nil, "base"), another))
	first, pureFirst := heldRowTestV(t, w.c, both), heldRowTestV(t, w.c, pure)

	var listed [][]sharedResultID
	w.c.testRenamesListed = func(steps []*sharedResult) {
		var ids []sharedResultID
		for _, step := range steps {
			ids = append(ids, step.id)
		}
		if listed = append(listed, ids); len(listed) == 1 {
			require.NoError(t, w.c.TeachContentDigest(w.ctx, z, another))
		}
	}
	w.equate("x", "y")
	adoptions := slices.DeleteFunc(w.nextRow("after both"), func(a Adoption) bool { return a.Run != nil })
	require.Equal(t, [][]sharedResultID{{w.id(both)}, {w.id(pure), w.id(both)}}, listed)

	last := heldRowTestV(t, w.c, both)
	require.Len(t, adoptions, 3)
	between := adoptions[0].Value
	require.NotContains(t, []digest.Digest{first, last}, between)
	require.Equal(t, []Adoption{
		{Number: uint64(w.id(both)), Value: between, Was: first, Unbound: true},
		{Number: uint64(w.id(pure)), Value: heldRowTestV(t, w.c, pure), Was: pureFirst},
		{Number: uint64(w.id(both)), Value: last, Was: between},
	}, adoptions)
}

// One row names no more than maxRowAdoptions, oldest first, and an engine that
// writes no row for long drops the older half of a full list.
func TestCacheAdoptionsWaitingForARowAreBounded(t *testing.T) {
	t.Parallel()

	var waiting unreportedAdoptions
	for i := range maxUnreportedAdoptions + 1 {
		waiting.add(Adoption{Number: uint64(i)})
	}
	row := waiting.take()
	require.Len(t, row, maxRowAdoptions)
	require.Equal(t, uint64(maxUnreportedAdoptions/2), row[0].Number)
	require.Equal(t, uint64(maxUnreportedAdoptions/2+maxRowAdoptions), waiting.take()[0].Number)
	noted, dropped, left := waiting.counts()
	require.Equal(t, maxUnreportedAdoptions+1, noted)
	require.Equal(t, maxUnreportedAdoptions/2, dropped)
	require.Equal(t, noted-dropped-2*maxRowAdoptions, left)
}

// A merge's reply names every target with its V also where the commit had an
// entry take a run: a target that isn't above that entry at once, and one that
// is once it has been renamed over the run.
func TestMergeReplyNamesTheStepsItsCommitRenames(t *testing.T) {
	t.Parallel()

	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	// b has a's x and y, a run of its own of the step over x, and has run
	// neither the step over y nor the one over that.
	x, y := a.sel(nil, "x"), a.sel(nil, "y")
	landingTestMerge(t, b.ctx, b.c, exportTestBundle(t, a.ctx, a.c, x, y))
	overX := b.sel(b.sel(nil, "x"), "lazy")
	b.evaluate(overX)
	overY := b.sel(b.sel(nil, "y"), "lazy")
	aboveY := b.sel(overY, "pure")

	// a has run the step over y, and not the one over x. The offer of that
	// run's part lets b's entry take it.
	ranY := a.sel(y, "lazy")
	a.evaluate(ranY)
	unrunX := a.sel(x, "lazy")
	bundle := exportTestBundle(t, a.ctx, a.c, a.sel(ranY, "pure"), a.sel(unrunX, "pure"))
	was := namedValueDigest(aboveY.cacheSharedResult())
	reply, err := b.c.MergeValues(b.ctx, CloudCacheID, protocoltest.Download(landingTestFromCloud(t, bundle, ranY, true)))
	require.NoError(t, err)
	// The reply names the adopter, and so does the next row. That row alone names
	// the step above it, which holds another V than it was made with and gets no
	// row of its own.
	require.Len(t, reply.Adopted, 1)
	require.Equal(t, uint64(b.id(overY)), reply.Adopted[0].Number)
	require.Equal(t, []Adoption{
		reply.Adopted[0],
		{Number: uint64(b.id(aboveY)), Value: namedValueDigest(aboveY.cacheSharedResult()), Was: was},
	}, b.nextRow("after the merge"))
	require.Empty(t, b.nextRow("later"))

	// A target above an entry that took a run is named once it is renamed.
	// None of the reply's is: a record lands over the run, not on the entry.
	require.False(t, b.c.renamesPending.Load())
	above := aboveY.cacheSharedResult()
	named := MergeReply{Adopted: reply.Adopted[:1], Values: []MergedValue{{Number: uint64(above.id), Replacements: above.replacements}}}
	b.c.nameAdopted(b.ctx, &named)
	require.NotEmpty(t, named.Values[0].Name.Value)
	require.Equal(t, testRowName(t, b.ctx, b.c, above), named.Values[0].Name)
	overRun := slices.IndexFunc(reply.Values, func(value MergedValue) bool { return value.Name.Value == named.Values[0].Name.Value })
	require.GreaterOrEqual(t, overRun, 0, "it goes by the V of the record of that step over the run")

	for _, value := range reply.Values {
		b.c.egraphMu.RLock()
		entry := b.c.resultsByID[sharedResultID(value.Number)]
		b.c.egraphMu.RUnlock()
		require.NotNil(t, entry)
		name := testRowName(t, b.ctx, b.c, entry)
		name.UnboundCall = ""
		require.Equal(t, name, value.Name, "entry %d", value.Number)
	}
}

// doubledTestChain is n following steps over a step that hasn't run, each
// taking the one below twice, so that the paths down double at every step.
func doubledTestChain(w *adoptTest, n int) AnyResult {
	w.t.Helper()
	top := w.sel(w.sel(nil, "x"), "lazy")
	for i := range n {
		below := &ResultCallRef{ResultID: uint64(w.id(top))}
		frame := cacheTestIntCall(fmt.Sprintf("doubled-%d", i))
		frame.Receiver = below
		frame.Args = []*ResultCallArg{{Name: "again", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: below}}}
		res, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(frame, i), nil
		})
		require.NoError(w.t, err)
		top = res
	}
	return top
}

// A naming derives an unbound entry once, however many paths reach it, also
// while other steps run and keep clearing the Os that were kept.
func TestCacheNamesAnUnboundEntryOnceANaming(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	top := doubledTestChain(w, 40)
	defer keepChanging(w.c)()
	require.True(t, testRowName(t, w.ctx, w.c, top.cacheSharedResult()).Unbound)
}

// keepChanging has c see a change, as a step that runs makes one, again and
// again until the returned func is called.
func keepChanging(c *Cache) func() {
	stop := make(chan struct{})
	var done sync.WaitGroup
	done.Add(1)
	go func() {
		defer done.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.open.changes.Add(1)
			}
		}
	}()
	return func() {
		close(stop)
		done.Wait()
	}
}

// One naming keeps the first answer it had of each entry, one kept from an
// earlier naming included: what it derives after the entry has run still takes
// it by its O, as what it derived before did.
func TestOneNamingKeepsAnEntrysOpenName(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	unrun := w.sel(w.sel(nil, "x"), "lazy")
	frame := w.sel(unrun, "pure").cacheSharedResult().loadResultCall()
	// The entry's O is kept for later namings.
	require.True(t, testRowName(t, w.ctx, w.c, unrun.cacheSharedResult()).Unbound)
	walk := w.c.newOpenWalk()
	input := func() (digest.Digest, bool) {
		t.Helper()
		derivation := &keyDerivation{c: w.c, open: true, walk: walk}
		name, err := derivation.ofRef(frame.Receiver)
		require.NoError(t, err)
		return name, derivation.unbound
	}
	name, unbound := input()
	require.True(t, unbound)
	w.evaluate(unrun)
	again, unbound := input()
	require.True(t, unbound)
	require.Equal(t, name, again)
}

// A miss is named once the steps above an entry that took a run are named
// again: until then their Vs are ones only this engine derives, and a miss
// would ask by a key and by inputs that no other engine has.
func TestAMissIsNamedOverRenamedInputs(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	u := w.sel(w.sel(nil, "y"), "lazy")
	p := w.sel(u, "pure")
	frame := w.sel(p, "pure").cacheSharedResult().loadResultCall()
	_, refs, err := frame.selfDigestAndInputRefs(w.c)
	require.NoError(t, err)
	value := func() digest.Digest {
		w.c.egraphMu.RLock()
		defer w.c.egraphMu.RUnlock()
		return p.cacheSharedResult().storedValue()
	}
	w.evaluate(a)
	w.equate()
	require.True(t, w.c.renamesPending.Load())
	before := value()

	var miss RemoteMiss
	require.NoError(t, w.c.nameRemoteMiss(w.ctx, frame, refs, nil, &miss))
	require.NotEqual(t, before, value(), "p is named again")
	require.Len(t, miss.Named, 1)
	require.Equal(t, value(), miss.Named[0].Digests[0])
}

// A naming during which an entry takes a run starts again, whole.
func TestANamingRunsAgainWhenAnEntryTakesARunMeanwhile(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	p := w.sel(w.sel(w.sel(nil, "y"), "lazy"), "pure")
	w.evaluate(a)
	var named []digest.Digest
	require.NoError(t, w.c.whileRenamed(w.ctx, func() error {
		w.c.egraphMu.RLock()
		named = append(named, p.cacheSharedResult().storedValue())
		w.c.egraphMu.RUnlock()
		if len(named) == 1 {
			w.equate()
		}
		return nil
	}))
	require.Len(t, named, 2)
	require.NotEqual(t, named[0], named[1])
}

// Memoized unbound checks stay current across unrelated publishes and
// invalidate when an unrun dependency runs, is replaced, or is attached later.
func TestUnboundMemoTracksTransitionsWithoutThrashing(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	root := w.sel(nil, "x")
	lazy := w.sel(root, "lazy")

	// Build a deep chain of following steps above lazy.
	cur := lazy
	for range 64 {
		cur = w.sel(cur, "pure")
	}
	top := cur.cacheSharedResult()

	// Publishing unrelated non-differing entries (including lazy following
	// steps whose value returns entryUnrun from runOfNewValue) must not
	// advance open.changes.
	before := w.c.open.changes.Load()
	other := w.sel(nil, "y")
	for range 16 {
		other = w.sel(other, "pure")
	}
	otherLazy := w.sel(other, "proj")
	for range 4 {
		otherLazy = w.sel(otherLazy, "proj")
	}
	require.Equal(t, before, w.c.open.changes.Load(), "publishing fresh non-differing entries should not invalidate open names")

	// Top is unbound before lazy runs; repeated queries stay consistent and
	// openName stays cached across unrelated publishes.
	require.True(t, testRowName(t, w.ctx, w.c, top).Unbound)
	openBefore, err := w.c.openName(top, nil)
	require.NoError(t, err)
	require.NotEmpty(t, openBefore)
	_ = w.sel(other, "pure")
	_ = w.sel(otherLazy, "proj")
	require.Equal(t, before, w.c.open.changes.Load())
	cached, ok := w.c.open.get(top.id, before)
	require.True(t, ok)
	require.Equal(t, openBefore, cached)

	// Once lazy runs, open.changes advances and top becomes bound.
	w.evaluate(lazy)
	require.Greater(t, w.c.open.changes.Load(), before)
	require.False(t, testRowName(t, w.ctx, w.c, top).Unbound)

	// A chain above an already-ran entry stays bound and caches cleanly.
	aboveRan := w.sel(cur, "pure").cacheSharedResult()
	w.c.egraphMu.RLock()
	require.False(t, w.c.unboundLocked(aboveRan))
	w.c.egraphMu.RUnlock()

	// Attaching a fresh unrun dependency to an already-bound following entry
	// invalidates the memo so the entry and its ancestors report unbound.
	unrunDep := w.sel(w.sel(nil, "z"), "lazy").cacheSharedResult()
	w.c.egraphMu.Lock()
	_, err = w.c.addExplicitDependenciesLocked(w.ctx, top, []*sharedResult{unrunDep}, "test-late-unbound-dep")
	require.NoError(t, err)
	require.True(t, w.c.unboundLocked(top))
	require.True(t, w.c.unboundLocked(aboveRan))
	w.c.egraphMu.Unlock()
}

// A walk that started before an input ran keeps its pre-run local names (even
// for following steps above that input), and must not publish a result derived
// over them into the post-run shared cache.
func TestOpenWalkDoesNotPublishUnderLaterGeneration(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	lazy := w.sel(w.sel(nil, "x"), "lazy")
	over := w.sel(lazy, "lazy")
	pureOver := w.sel(lazy, "pure")
	lazyRes := lazy.cacheSharedResult()
	overRes := over.cacheSharedResult()
	pureOverRes := pureOver.cacheSharedResult()

	walk := w.c.newOpenWalk()
	preLazy, err := w.c.openName(lazyRes, walk)
	require.NoError(t, err)
	require.NotEmpty(t, preLazy)

	w.evaluate(lazy)

	// An unrun step above lazy derives with walk's saved pre-run O, without
	// polluting the post-run shared cache.
	staleOver, err := w.c.openName(overRes, walk)
	require.NoError(t, err)
	require.NotEmpty(t, staleOver)

	freshOver, err := w.c.openName(overRes, nil)
	require.NoError(t, err)
	wantOver, err := w.c.callKey(overRes.loadResultCall())
	require.NoError(t, err)
	require.Equal(t, wantOver, freshOver)
	require.NotEqual(t, staleOver, freshOver)

	// A following step above lazy still derives over walk's saved pre-run O
	// within the same walk, while a fresh lookup sees it bound.
	stalePure, err := w.c.openName(pureOverRes, walk)
	require.NoError(t, err)
	require.NotEmpty(t, stalePure)

	freshPure, err := w.c.openName(pureOverRes, nil)
	require.NoError(t, err)
	require.Empty(t, freshPure)
}

// A node that reaches an unrun step through a shared cyclic ancestor must not
// be memoized as bound when another branch hits that ancestor mid-walk.
func TestUnboundMemoCycleDoesNotCacheFalseBound(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	x := w.sel(nil, "x")
	a := w.sel(x, "pure")
	b := w.sel(a, "pure")
	c := w.sel(b, "pure")
	d := w.sel(w.sel(x, "lazy"), "pure")
	for _, dep := range []AnyResult{b, c, d} {
		require.NoError(t, w.c.AddExplicitDependency(w.ctx, a, dep, "test"))
	}
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	require.Equal(t, "unbound", w.c.heldRowStaleWhyLocked(a.cacheSharedResult(), 0, 1))
	require.Equal(t, "unbound", w.c.heldRowStaleWhyLocked(c.cacheSharedResult(), 0, 1))
}

func BenchmarkUnboundLockedDeepChain(b *testing.B) {
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}

	// Build a chain of 80 following steps above a completed differing step,
	// matching a container/directory derivation chain over a ran withExec.
	ranFrame := &ResultCall{Field: "withExec"}
	ran := &sharedResult{
		id:         1,
		resultCall: ranFrame,
		runState:   entryRan,
	}
	ran.setValue(digest.FromString("ran-v"))
	c.resultsByID[ran.id] = ran
	prev := ran
	for i := 2; i <= 81; i++ {
		frame := &ResultCall{Field: "withEnv", FollowsFromInputs: true}
		cur := &sharedResult{
			id:         sharedResultID(i),
			resultCall: frame,
			deps:       resultIDSet{prev.id},
		}
		cur.setValue(digest.FromString(fmt.Sprintf("step-%d", i)))
		c.resultsByID[cur.id] = cur
		prev = cur
	}

	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	if c.unboundLocked(prev) {
		b.Fatal("expected bound chain")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if c.unboundLocked(prev) {
			b.Fatal("expected bound chain")
		}
	}
}
