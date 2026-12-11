package flightcontrol

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func heapAfterCollections() uint64 {
	for range 3 {
		runtime.GC()
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// A Group that has run its calls holds no more than a Group that has run none.
// Every ref of the snapshot manager has one, and most run a single call, so a
// map left behind by the last call is held for the life of the ref.
func TestGroupHoldsNothingOnceItsCallsEnd(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const groups = 2000
	idle := make([]Group[int], groups)
	goroutines := runtime.NumGoroutine()
	base := heapAfterCollections()

	// The calls run one at a time, each ended before the next starts. The
	// runtime keeps a 480-byte record for the life of the process of each
	// goroutine that was alive at once, which would count in the heap read
	// below if the calls of all the groups overlapped.
	for i := range idle {
		got, err := idle[i].Do(context.Background(), "size", func(context.Context) (int, error) { return i, nil })
		require.NoError(t, err)
		require.Equal(t, i, got)
		// Do returns with the call's result, and a goroutine then removes the
		// call's key.
		for deadline := time.Now().Add(30 * time.Second); ; runtime.Gosched() {
			idle[i].mu.Lock()
			calls := len(idle[i].m)
			idle[i].mu.Unlock()
			if calls == 0 {
				break
			}
			require.True(t, time.Now().Before(deadline), "the call of group %d did not end", i)
		}
	}
	// The goroutines of the calls end after their results, and a call that
	// has one left still holds its memory. The wait of this test runs a few
	// goroutines of its own.
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= goroutines+5 }, 30*time.Second, 10*time.Millisecond)

	held := int64(heapAfterCollections()) - int64(base)
	perGroup := held / groups
	t.Logf("%d groups ran one call each and hold %d bytes in all, %d a group", groups, held, perGroup)
	// A map that has held a key is 48 bytes of header and a 208-byte table.
	require.Less(t, perGroup, int64(100), "a Group holds memory after its call ended")
	runtime.KeepAlive(idle)
}

// Dropping the map after the last call does not change what callers see: a
// Group runs a key again once its call ended, and callers of a key that is
// running share its call.
func TestGroupSharesRunningCallsAndRunsKeysAgain(t *testing.T) {
	t.Parallel()
	var group Group[int]

	var (
		mu      sync.Mutex
		runs    int
		started = make(chan struct{})
		release = make(chan struct{})
	)
	fn := func(context.Context) (int, error) {
		mu.Lock()
		runs++
		first := runs == 1
		mu.Unlock()
		if first {
			close(started)
			<-release
		}
		return 7, nil
	}

	var wg sync.WaitGroup
	results := make([]int, 2)
	errs := make([]error, 2)
	caller := func(i int) {
		defer wg.Done()
		results[i], errs[i] = group.Do(context.Background(), "key", fn)
	}
	wg.Add(1)
	go caller(0)
	<-started
	wg.Add(1)
	go caller(1)
	// The second caller joins the running call rather than starting one.
	require.Eventually(t, func() bool {
		group.mu.Lock()
		defer group.mu.Unlock()
		for _, call := range group.m {
			call.mu.Lock()
			joined := len(call.ctxs)
			call.mu.Unlock()
			return joined == 2
		}
		return false
	}, 10*time.Second, 5*time.Millisecond)
	close(release)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, []int{7, 7}, results)
	mu.Lock()
	require.Equal(t, 1, runs, "callers of a running key share its call")
	mu.Unlock()

	require.Eventually(t, func() bool {
		group.mu.Lock()
		defer group.mu.Unlock()
		return len(group.m) == 0
	}, 10*time.Second, 5*time.Millisecond)

	v, err := group.Do(context.Background(), "key", fn)
	require.NoError(t, err)
	require.Equal(t, 7, v)
	mu.Lock()
	require.Equal(t, 2, runs, "a key whose call ended runs again")
	mu.Unlock()
}
