package dagql

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// A call that is asked to be answered from the cache alone ends in a miss
// where a call that runs does not, and it ends at once. It joins no run of
// another session, which it would wait for, as it joins no run of its own
// session that its concurrency key keeps apart, and the other session's run
// takes nothing of it.
func TestCacheCallAskedForFromTheCacheAloneWaitsOnNoRunOfAnotherSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "verify-waits-on-none")
	gate := newCacheTestGate(t)
	hook := newLoadingHook(f.receiverOf("b", "what the hook loads"))
	aReq, bReq := f.request("a"), f.request("b")
	bReq.ReadVerifyNoExec = true
	bReq.ReadMetadata.PlanHook = hook

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)

	// The second session's call ends in its miss while the first session's run
	// goes on.
	b := f.receive(bDone, "the call asked for from the cache alone")
	require.ErrorIs(t, b.err, ErrReadVerifyMiss)
	run := f.run("a")
	require.NotNil(t, run, "the run of the other session goes on")
	assert.Equal(t, int32(0), run.foreignActive.Load(), "the call joined no run of another session")
	assert.Equal(t, int32(1), hook.asked.Load(), "the call asked its hook in its own run")

	gate.release()
	a := f.receive(aDone, "the call that runs")
	assert.NilError(t, a.err)
	assert.Equal(t, 7, cacheTestShareInt(t, a.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "only the call that runs ran its callback")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(0), stats.Joins)
	assert.Equal(t, 0, len(stats.Releases))
}

// A run of a call that is asked to be answered from the cache alone takes no
// waiter of another session: it ends in a miss, which the waiter would take
// as the end of a run it cannot use and then run its call itself, after it
// waited for the run for nothing. The call of the other session runs its call
// at once.
func TestCacheCallAskedForFromTheCacheAloneTakesNoWaiterOfAnotherSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "verify-takes-none")
	var (
		asked   = make(chan struct{})
		release = make(chan struct{})
		askedAt sync.Once
	)
	releaseHook := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHook)
	hook := newLoadingHook(f.receiverOf("a", "what the hook loads"))
	hook.before = func(*CallRequest) {
		askedAt.Do(func() { close(asked) })
		<-release
	}
	aReq, bReq := f.request("a"), f.request("b")
	aReq.ReadVerifyNoExec = true
	aReq.ReadMetadata.PlanHook = hook

	// The run of the first session's call is held in its hook, which is asked
	// once the run has started.
	aDone := f.call(f.ctx("a"), "a", aReq, f.mustNotRun)
	awaitReached(t, asked, "the run to ask its hook")
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 9))

	b := f.receive(bDone, "the call that runs")
	assert.NilError(t, b.err)
	assert.Equal(t, 9, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call of the other session ran its callback itself")

	releaseHook()
	a := f.receive(aDone, "the call asked for from the cache alone")
	require.ErrorIs(t, a.err, ErrReadVerifyMiss)
	assert.Assert(t, !errors.Is(a.err, errRunOwnCall))
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(0), stats.Joins, "no call joined the run asked for from the cache alone")
	assert.Equal(t, 0, len(stats.Releases))
}
