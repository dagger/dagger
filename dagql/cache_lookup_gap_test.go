package dagql

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// A call that missed the cache finds the run of its identical call of the same
// session if the run has not ended, whatever the run holds in the graph. The
// run of the first call ends by indexing its result, which takes the graph lock
// for writing, and then leaves ongoingCalls. A second call whose lookup missed
// before the indexing waits for no lock that the indexing holds, so it still
// finds the run in ongoingCalls and joins it. If it waited for the graph lock,
// the run would have ended when it got through, and it would run the call
// again. That holds too where its miss is asked of the remote cache, which
// names the miss under the graph lock.
func TestCacheCallJoinsRunThatIsWaitingToIndex(t *testing.T) {
	t.Parallel()
	for name, asked := range map[string]bool{"a miss kept here": false, "a miss asked of the remote cache": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testCacheCallJoinsRunThatIsWaitingToIndex(t, asked)
		})
	}
}

func testCacheCallJoinsRunThatIsWaitingToIndex(t *testing.T, asked bool) {
	f := newCacheTestShare(t, "join-while-indexing")
	gate := newCacheTestGate(t)
	aReq, bReq := f.request("a"), f.request("a")
	var bridge *RemoteCacheBridge
	if asked {
		var err error
		bridge, _, err = f.cache.AttachRemoteCacheBridge()
		require.NoError(t, err)
		bridge.StartRemoteLookups()
		aReq.CacheReported, bReq.CacheReported = true, true
	}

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

	// The second call goes on. It has no graph lock to wait for.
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
	if asked {
		require.Len(t, queuedMisses(t, bridge), 1, "the miss is asked for, once")
	}
}

// awaitReached waits for a test hook to say that it was reached.
func awaitReached(t *testing.T, reached <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}
