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
// is likely to fail. A call of another session that arrives then runs its call.
func TestCacheCrossSessionRunOfAClosingProducerTakesNoJoins(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xclosing")
	aCtx, authority := f.scopedCtx("a")
	gate := newCacheTestGate(t)
	aReq := f.request("a")
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)
	authority.BeginClosing()

	bReq := f.request("b")
	b := f.receive(f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2)), "B's call, which must not wait for the closing run")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins)
	assert.Equal(t, int32(2), f.callbacks.Load(), "both sessions ran the call")

	gate.release()
	assert.NilError(t, f.receive(aDone, "A's call").err)
	f.releaseSessions("a", "b")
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
