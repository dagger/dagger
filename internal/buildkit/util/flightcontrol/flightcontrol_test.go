package flightcontrol

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
