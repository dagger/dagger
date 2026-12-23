package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// loadingHook is the hook of a module function reduced to what the cache
// notices of it: asked about a call, it loads a result of the cache, as the
// hook of a module function loads the receiver and the arguments of the call
// it plans (ResultOfRef), and it plans nothing, so the call leaves no record.
type loadingHook struct {
	// load is the result the hook loads.
	load *ResultCallRef
	// asked is how many calls it was asked about.
	asked atomic.Int32
	// before, when set, is called with each question before the hook answers.
	before func(*CallRequest)
}

func newLoadingHook(res AnyResult) *loadingHook {
	return &loadingHook{load: &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}}
}

func (h *loadingHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	h.asked.Add(1)
	if h.before != nil {
		h.before(req)
	}
	if _, err := ResultOfRef(ctx, nil, h.load); err != nil {
		return nil, err
	}
	return nil, nil
}

func (h *loadingHook) Returned(context.Context, AnyResult, func(AnyResult) bool, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
	return ReadReturn{}, errors.New("the hook returns nothing")
}

func (h *loadingHook) Rebind(context.Context, *ReadPlanCall, ReadReturn, AnyResult, func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
	return nil, errors.New("the hook rebuilds nothing")
}

// A call of a module function that missed the cache finds the run of its
// identical call of the same session if the run has not ended, whatever the run
// holds in the graph, as any call does (TestCacheCallJoinsRunThatIsWaitingToIndex).
// The hook of the field loads a result of the cache, which takes the graph lock
// for reading. If the call asked its hook before it looked for a run to join, it
// would wait for the lock that the indexing of the run holds, and the run would
// have ended when it got through. A call asks the hook only in the run it
// starts, so the call that joins asks nothing.
func TestCacheCallWithAReadHookJoinsRunThatIsWaitingToIndex(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "join-while-indexing-hooked")
	gate := newCacheTestGate(t)
	hook := newLoadingHook(f.receiverOf("a", "what the hook loads"))
	aReq, bReq := f.request("a"), f.request("a")
	aReq.ReadMetadata.PlanHook = hook
	bReq.ReadMetadata.PlanHook = hook

	// The second call stops once its lookup missed, and the run of the first
	// call stops before it indexes.
	var (
		lookups     atomic.Int32
		bMissed     = make(chan struct{})
		bGo         = make(chan struct{})
		indexing    = make(chan struct{})
		indexGo     = make(chan struct{})
		indexingNow sync.Once
		graphHeld   atomic.Bool
	)
	releaseSecond := sync.OnceFunc(func() { close(bGo) })
	releaseIndexing := sync.OnceFunc(func() { close(indexGo) })
	f.cache.testAfterLookupMiss = func(*CallRequest) {
		if lookups.Add(1) == 2 {
			close(bMissed)
			<-bGo
		}
	}
	f.cache.testBeforePublicationIndex = func(*ongoingCall) {
		indexingNow.Do(func() { close(indexing) })
		<-indexGo
	}
	// However the test ends, nothing is left held. The cleanups run last in,
	// first out: the graph lock goes first, then the hooks, then the gate and
	// the fixture's settle, which waits for the runs.
	t.Cleanup(func() { releaseSecond(); releaseIndexing() })
	unlockGraph := func() {
		if graphHeld.CompareAndSwap(true, false) {
			f.cache.egraphMu.Unlock()
		}
	}
	t.Cleanup(unlockGraph)

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("a"), "a", bReq, f.immediate(bReq, 9))
	awaitReached(t, bMissed, "the second call's lookup to miss")

	// The first call's run ends its callback and is about to index. The graph
	// lock is held from here, as the indexing holds it.
	gate.release()
	awaitReached(t, indexing, "the run to reach its publication")
	f.cache.egraphMu.Lock()
	graphHeld.Store(true)
	releaseIndexing()

	// The second call goes on. It has nothing to ask the hook and no graph
	// lock to wait for.
	releaseSecond()
	require.Eventually(t, func() bool { return f.waitersOf("a") == 2 }, 5*time.Second, time.Millisecond,
		"the second call did not join the run while the run waited to index: it waited for the graph lock")
	unlockGraph()

	a, b := f.receive(aDone, "the first call"), f.receive(bDone, "the second call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestShareInt(t, a.res))
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Equal(t, int32(1), hook.asked.Load(), "the hook was asked about the call that ran, and not about the one that joined it")
}
