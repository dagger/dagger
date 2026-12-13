package daggercmd

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// runGated runs one job per rank, launched in a random order. The first
// limit jobs to take a slot hold it until limit hold one at once, so that the
// slots fill however slowly the host starts them, then a moment longer, so
// that a job beyond the limit would show. It returns the ranks in the order
// they took a slot, and the most that held one at once.
func runGated(t *testing.T, ctx context.Context, gate *startGate, ranks, limit int) ([]int, int) {
	t.Helper()
	var mu sync.Mutex
	var started []int
	running, peak := 0, 0
	full := make(chan struct{})
	filled := false
	var wg sync.WaitGroup
	for _, rank := range rand.Perm(ranks) {
		wg.Go(func() {
			if err := gate.acquire(ctx, rank); err != nil {
				return
			}
			defer gate.release()
			mu.Lock()
			started = append(started, rank)
			first := len(started) <= limit
			running++
			peak = max(peak, running)
			if running == limit && !filled {
				filled = true
				close(full)
			}
			mu.Unlock()
			if first {
				select {
				case <-full:
				case <-time.After(30 * time.Second):
					t.Errorf("%d jobs never held a slot at once", limit)
				}
				time.Sleep(20 * time.Millisecond)
			}
			mu.Lock()
			running--
			mu.Unlock()
		})
	}
	wg.Wait()
	return started, peak
}

func TestStartGateStartsInRankOrder(t *testing.T) {
	started, peak := runGated(t, t.Context(), newStartGate(1, 20), 20, 1)
	want := make([]int, 20)
	for i := range want {
		want[i] = i
	}
	require.Equal(t, want, started)
	require.Equal(t, 1, peak)
}

func TestStartGateBoundsConcurrency(t *testing.T) {
	started, peak := runGated(t, t.Context(), newStartGate(4, 16), 16, 4)
	require.Len(t, started, 16)
	require.Equal(t, 4, peak)
	// Slots go to ranks in order, so each of the first four starts before
	// any later rank.
	require.ElementsMatch(t, []int{0, 1, 2, 3}, started[:4])
}

func TestStartGateSkippedRanks(t *testing.T) {
	// A job that never takes a slot, such as one whose context was done
	// before it started, gives up its turn: later ranks don't wait for it.
	gate := newStartGate(1, 3)
	gate.skip(0)
	require.NoError(t, gate.acquire(t.Context(), 1))
	gate.release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Already cancelled: gives up its turn, and an earlier rank's turn being
	// over doesn't matter.
	require.ErrorIs(t, gate.acquire(ctx, 2), context.Canceled)
	require.Equal(t, 3, gate.next)
}

func TestStartGateCancelledWhileWaiting(t *testing.T) {
	// Rank 1 waits for rank 0's slot and is cancelled: it gives up its turn,
	// so rank 2 takes the slot once rank 0 releases it.
	gate := newStartGate(1, 3)
	require.NoError(t, gate.acquire(t.Context(), 0))
	ctx, cancel := context.WithCancel(t.Context())
	waiting := make(chan error)
	go func() { waiting <- gate.acquire(ctx, 1) }()
	acquired := make(chan error)
	go func() { acquired <- gate.acquire(t.Context(), 2) }()
	cancel()
	require.ErrorIs(t, <-waiting, context.Canceled)
	select {
	case <-acquired:
		t.Fatal("rank 2 took a slot while rank 0 held the only one")
	case <-time.After(50 * time.Millisecond):
	}
	gate.release()
	require.NoError(t, <-acquired)
}

func TestStartGateFailFast(t *testing.T) {
	// Fail-fast cancels the run's shared context while jobs wait, some of
	// them never called at all: every called job still returns.
	gate := newStartGate(2, 50)
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, gate.acquire(ctx, 0))
	require.NoError(t, gate.acquire(ctx, 1))
	var wg sync.WaitGroup
	errs := make([]error, 50)
	// Ranks 2-9 are never called, as a cancelled parallel run may not call
	// queued jobs.
	for rank := 10; rank < 50; rank++ {
		wg.Go(func() { errs[rank] = gate.acquire(ctx, rank) })
	}
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waiting jobs didn't return after cancellation")
	}
	for rank := 10; rank < 50; rank++ {
		require.ErrorIs(t, errs[rank], context.Canceled)
	}
}

func TestArtifactStartOrder(t *testing.T) {
	check := func(module, uri string, path []string, keys ...string) artifactExecutionItem {
		item := artifactExecutionItem{ModuleName: module, URI: uri, Path: path}
		for i, key := range keys {
			dimension := []string{"Packages", "Tests"}[i]
			item.Coordinates = append(item.Coordinates, struct{ Dimension, Key string }{dimension, key})
		}
		return item
	}
	tests := []string{"packages", "tests", "check"}
	items := []artifactExecutionItem{
		check("app", "dag://#Test.check&package=a&test=1", tests, "a", "1"),
		check("app", "dag://#Test.check&package=a&test=2", tests, "a", "2"),
		check("app", "dag://#Test.check&package=b&test=1", tests, "b", "1"),
		check("app", "dag://#Test.check&package=b&test=2", tests, "b", "2"),
		check("app", "dag://#App.lint", []string{"lint"}),
		check("dep", "dag://#Dependency.lint", []string{"dep", "lint"}),
		check("broken", "dag://broken&check=/broken", []string{"broken"}),
	}
	require.Equal(t, []int{0, 5, 6, 4, 2, 1, 3}, artifactStartOrder(items))
	require.Empty(t, artifactStartOrder(nil))
}

func TestArtifactStartRanks(t *testing.T) {
	// Remote (--scale-out) items never take a local slot, so they get no
	// rank, and local items' ranks follow the start order with no gaps.
	remote := map[int]bool{1: true, 3: true}
	ranks, n := artifactStartRanks([]int{3, 0, 4, 1, 2}, func(i int) bool { return !remote[i] })
	require.Equal(t, 3, n)
	require.Equal(t, []int{0, -1, 2, -1, 1}, ranks)
}

func TestParallelDefaults(t *testing.T) {
	// dagger check and dagger generate run every item at once by default.
	require.Equal(t, "0", checksCmd.Flags().Lookup("parallel").DefValue)
	require.Equal(t, "0", generateCmd.Flags().Lookup("parallel").DefValue)
}
