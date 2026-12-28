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
	_, err := w.c.GetOrInitCall(w.ctx, "s", noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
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
	require.Equal(t, []Adoption{{Number: uint64(w.id(u)), Value: took.Value, Was: took.Was}}, req.CacheEvidence.RunAdoptions)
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
	_, err := w.c.GetOrInitCall(w.ctx, "s", w.srv, req, func(context.Context) (AnyResult, error) {
		return nil, errors.New("the call hits")
	})
	require.NoError(t, err)
	require.Equal(t, CacheOutcomeHit, req.CacheEvidence.Outcome)

	took := testRowName(t, w.ctx, w.c, u.cacheSharedResult())
	require.False(t, took.Unbound)
	require.NotEmpty(t, took.Was)
	require.Equal(t, []Adoption{{Number: uint64(w.id(u)), Value: took.Value, Was: took.Was}}, req.CacheEvidence.RunAdoptions)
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
	reply, err := b.c.MergeValues(b.ctx, CloudCacheID, protocoltest.Download(landingTestFromCloud(t, bundle, ranY, true)))
	require.NoError(t, err)
	// The step above the adopter holds another V than it was made with, and
	// gets no row of its own, so it is told of with the adoption.
	require.Len(t, reply.Adopted, 2)
	require.Equal(t, uint64(b.id(overY)), reply.Adopted[0].Number)
	require.Equal(t, uint64(b.id(aboveY)), reply.Adopted[1].Number)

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
	walk := openWalk{}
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
