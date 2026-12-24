package dagql

import (
	"context"
	"errors"
	"testing"

	"github.com/dagger/dagger/engine"
	"gotest.tools/v3/assert"
)

// scopedCtx is f.ctx for a caller that runs under a client scope of the
// session's own authority, which the test raises to begin the session's
// closing.
func (f *cacheTestShare) scopedCtx(session string) (context.Context, *engine.ClientScopeAuthority) {
	return sharedCallTakeoverScope(f.t, f.ctx(session), session)
}

// A run whose producer's session is closing takes no more joins: the work that
// needs the session stops, so a call that joined it would wait for a run that
// is likely to fail. A call of another session that arrives then runs its call,
// and that run takes the closing run's recipe digest, so that the calls that
// come after join it: the closing run keeps it from no live one.
func TestCacheCrossSessionRunOfAClosingProducerTakesNoJoins(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xclosing")
	aCtx, authority := f.scopedCtx("a")
	producer, second := newCacheTestGate(t), newCacheTestGate(t)
	aReq, bReq := f.request("a"), f.request("b")
	aDone := f.call(aCtx, "a", aReq, f.gated(producer, aReq, 1, nil))
	producer.awaitStarted(t)
	authority.BeginClosing()
	assert.Equal(t, 0, f.cache.SharedCallStats().Running, "a closing run takes no joins")
	runA := f.run("a")
	f.cache.callsMu.Lock()
	indexed := f.cache.sharedRunIndexedLocked(runA)
	f.cache.callsMu.Unlock()
	assert.Assert(t, !indexed, "a closing run is not one that takes joins, whatever it holds")

	bDone := f.call(f.ctx("b"), "b", bReq, f.gated(second, bReq, 2, nil))
	second.awaitStarted(t)
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins, "B did not join the closing run")
	assert.Equal(t, 1, f.cache.SharedCallStats().Running, "B's run is the one that takes joins")
	// The recipe digest itself: a call joins by it, and would find the closing
	// run under it otherwise.
	runB := f.run("b")
	f.cache.callsMu.Lock()
	recipeHolder, indexed := f.cache.sharedRunsByRecipe[runB.sharedRecipe], f.cache.sharedRunIndexedLocked(runB)
	f.cache.callsMu.Unlock()
	assert.Assert(t, recipeHolder == runB, "B's run took the recipe digest of the closing run")
	assert.Assert(t, indexed, "B's run takes joins")

	// C arrives while both runs go on: it joins B's run, not A's.
	cDone := f.call(f.ctx("c"), "c", f.request("c"), f.mustNotRun)
	f.awaitForeign("b", 1)
	assert.Equal(t, int32(2), f.callbacks.Load(), "A's run and B's run")

	// B's run ends first, so its result is the one C is served.
	second.release()
	b, c := f.receive(bDone, "B's call"), f.receive(cDone, "C's call")
	assert.NilError(t, b.err)
	assert.NilError(t, c.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, b.res.cacheSharedResult(), c.res.cacheSharedResult())
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	producer.release()
	assert.NilError(t, f.receive(aDone, "A's call").err)
	recipes, selves := f.sharedRuns()
	assert.Equal(t, 0, recipes+selves, "both indexes drain")
	f.releaseSessions("a", "b", "c")
}

// A call whose recipe is another's but whose term is the same joins the live run
// of that term and not a closing run of the same self digest and term.
func TestCacheCrossSessionCallJoinsTheLiveRunByTermNotAClosingOne(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xclosingterm")
	aCtx, authority := f.scopedCtx("a")
	producer, second := newCacheTestGate(t), newCacheTestGate(t)
	aReq := f.requestOn("a", f.receiverOf("a", "xclosingterm-content"))
	bReq := f.requestOn("b", f.receiverOf("b", "xclosingterm-content"))
	cReq := f.requestOn("c", f.receiverOf("c", "xclosingterm-content"))
	aDone := f.call(aCtx, "a", aReq, f.gated(producer, aReq, 1, nil))
	producer.awaitStarted(t)
	authority.BeginClosing()

	bDone := f.call(f.ctx("b"), "b", bReq, f.gated(second, bReq, 2, nil))
	second.awaitStarted(t)
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins, "B did not join the closing run by its term")

	// C's recipe is neither A's nor B's: only the term finds a run.
	cDone := f.call(f.ctx("c"), "c", cReq, f.mustNotRun)
	f.awaitForeign("b", 1)

	second.release()
	b, c := f.receive(bDone, "B's call"), f.receive(cDone, "C's call")
	assert.NilError(t, b.err)
	assert.NilError(t, c.err)
	assert.Equal(t, 2, cacheTestShareInt(t, c.res))
	producer.release()
	assert.NilError(t, f.receive(aDone, "A's call").err)
	recipes, selves := f.sharedRuns()
	assert.Equal(t, 0, recipes+selves, "both indexes drain")
	f.releaseSessions("a", "b", "c")
}

// A call that checked a run before its producer's session began closing does
// not join it after: a closing run takes no more joins, whether the call found
// the run by its recipe digest or by its self digest, and whether or not a live
// run has taken its place.
func TestCacheCrossSessionCallDoesNotJoinARunThatBeganClosingAfterItWasChecked(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// byRecipe is whether the call's recipe digest is the run's, and not only
		// its self digest.
		byRecipe bool
	}{
		{name: "found by its recipe digest", byRecipe: true},
		{name: "found by its self digest", byRecipe: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xclosingchecked")
			aCtx, authority := f.scopedCtx("a")
			producer := newCacheTestGate(t)
			aReq := f.requestOn("a", f.receiverOf("a", "xclosingchecked-content"))
			cReq := f.requestOn("c", f.receiverOf("c", "xclosingchecked-content"))
			if tc.byRecipe {
				aReq, cReq = f.request("a"), f.request("c")
			}
			aDone := f.call(aCtx, "a", aReq, f.gated(producer, aReq, 1, nil))
			producer.awaitStarted(t)

			// C looks for a run and checks what it finds, as a call does before it
			// takes callsMu again to join.
			id := requestIdentityOf(t, f.cache, cReq)
			f.cache.callsMu.Lock()
			cands := f.cache.sharedCandidatesLocked("c", id.recipe, id.self)
			f.cache.callsMu.Unlock()
			assert.Equal(t, 1, len(cands))
			assert.Equal(t, !tc.byRecipe, cands[0].bySelf)
			confirmed := f.cache.confirmSharedCandidates(f.ctx("c"), "c", cReq, id, cands)
			assert.Assert(t, confirmed != nil, "C may join A's run while A's session is not closing")
			usable := func() bool {
				f.cache.callsMu.Lock()
				defer f.cache.callsMu.Unlock()
				return f.cache.sharedCandidateUsableLocked("c", confirmed, id.recipe, id.self)
			}
			assert.Assert(t, usable(), "C may still join A's run")

			authority.BeginClosing()
			assert.Assert(t, !usable(), "C may not join A's run once A's session began closing")

			producer.release()
			assert.NilError(t, f.receive(aDone, "A's call").err)
			f.releaseSessions("a", "c")
		})
	}
}

// A caller that joined a run before its producer's session began closing keeps
// waiting, and the run's result is its own when the run succeeds: closing
// stops the work that needs the session, not the work that can finish without
// it.
func TestCacheCrossSessionWaiterOfAClosingProducerKeepsASuccessfulResult(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xclosingok")
	aCtx, authority := f.scopedCtx("a")
	gate := newCacheTestGate(t)
	aReq := f.request("a")
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	authority.BeginClosing()
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the waiter's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult())
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases), "a closing producer is no release when its run succeeds")
	f.releaseSessions("a", "b")
}

// A caller that joined a run before its producer's session began closing runs
// its own call when the run fails, and the cache counts the release as the
// producer's closing, though the session was not removed.
func TestCacheCrossSessionWaiterOfAClosingProducerRunsItsOwnCallWhenTheRunFails(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xclosingfail")
	aCtx, authority := f.scopedCtx("a")
	gate := newCacheTestGate(t)
	failure := errors.New("the producer's work stopped")
	aReq, bReq := f.request("a"), f.request("b")
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 0, failure))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	authority.BeginClosing()
	gate.release()

	assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)
	b := f.receive(bDone, "the waiter's own call")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(2), f.callbacks.Load(), "the producer's run, and the waiter's own")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseProducerClosed])
	assert.Equal(t, uint64(1), stats.Joins)
	f.releaseSessions("a", "b")
}
