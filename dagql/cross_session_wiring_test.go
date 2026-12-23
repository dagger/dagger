package dagql_test

// These tests cover how a field's call reaches the cache's shared runs through
// Select: a call keyed to its session joins a run of another session, and a
// call the field keeps apart does not.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// crossSessionWiring runs a field from two sessions at once and reports how
// many times its resolver ran.
type crossSessionWiring struct {
	t     *testing.T
	srv   *dagql.Server
	cache *dagql.Cache
	runs  atomic.Int64
	// first is closed when the first resolver run is in flight, second when a
	// second one starts, and release lets the first run return.
	first, second, release chan struct{}
	releaseOnce            sync.Once
}

// open lets the first run return, once.
func (w *crossSessionWiring) open() {
	w.releaseOnce.Do(func() { close(w.release) })
}

func newCrossSessionWiring(t *testing.T, install func(field func(context.Context, dagql.ObjectResult[Query], struct{}) (int, error)) dagql.Fields[Query]) *crossSessionWiring {
	w := &crossSessionWiring{
		t:       t,
		srv:     newExternalDagqlServerForTest(t, Query{}),
		cache:   newCache(t),
		first:   make(chan struct{}),
		second:  make(chan struct{}),
		release: make(chan struct{}),
	}
	install(func(ctx context.Context, _ dagql.ObjectResult[Query], _ struct{}) (int, error) {
		switch n := w.runs.Add(1); n {
		case 1:
			close(w.first)
			// The first run waits for the barrier, or for a second run to start.
			select {
			case <-w.release:
			case <-w.second:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		case 2:
			close(w.second)
		}
		return 1, nil
	}).Install(w.srv)
	return w
}

func (w *crossSessionWiring) call(session string) (int, error) {
	ctx := engine.ContextWithClientMetadata(w.t.Context(), &engine.ClientMetadata{
		ClientID:  session + "-client",
		SessionID: session,
	})
	ctx = dagql.ContextWithCache(ctx, w.cache)
	var res int
	err := w.srv.Select(ctx, w.srv.Root(), &res, dagql.Selector{Field: "slow"})
	return res, err
}

// both starts a call from each of two sessions, the second once the first
// one's run is in flight, and returns what the sessions got when the first
// run ends. It opens the barrier once until reached, which tells the two
// sessions apart: the second is waiting on the first's run, or running itself.
func (w *crossSessionWiring) both(until func() bool) (results [2]int, errs [2]error) {
	// However the test ends, the first run returns and no call stays parked.
	w.t.Cleanup(w.open)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = w.call("session-1")
	}()
	select {
	case <-w.first:
	case <-time.After(30 * time.Second):
		w.t.Fatal("the first call never started")
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[1], errs[1] = w.call("session-2")
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !until() {
		require.True(w.t, time.Now().Before(deadline), "the second call neither joined the run nor ran")
		time.Sleep(10 * time.Millisecond)
	}
	w.open()
	wg.Wait()
	return results, errs
}

func TestSelectJoinsARunOfAnotherSession(t *testing.T) {
	w := newCrossSessionWiring(t, func(field func(context.Context, dagql.ObjectResult[Query], struct{}) (int, error)) dagql.Fields[Query] {
		return dagql.Fields[Query]{dagql.NodeFunc("slow", field)}
	})
	results, errs := w.both(func() bool { return w.cache.SharedCallStats().Joins == 1 })
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, [2]int{1, 1}, results)
	require.EqualValues(t, 1, w.runs.Load(), "the second session waited for the first's run, so the resolver ran once")
}

func TestSelectKeepsApartACallThatTheFieldAsksToStayWithItsSession(t *testing.T) {
	for name, hook := range map[string]dagql.DynamicInputFunc[Query, struct{}]{
		"clears the field": func(_ context.Context, _ dagql.ObjectResult[Query], _ struct{}, req *dagql.CallRequest) error {
			req.CrossSessionJoin = false
			return nil
		},
		// A key a hook extended beyond the session ID, as the key of a module
		// function called on an agent's behalf is, joins only calls with that
		// key.
		"extends the concurrency key": func(_ context.Context, _ dagql.ObjectResult[Query], _ struct{}, req *dagql.CallRequest) error {
			req.ConcurrencyKey += "\x00agent:worker"
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCrossSessionWiring(t, func(field func(context.Context, dagql.ObjectResult[Query], struct{}) (int, error)) dagql.Fields[Query] {
				return dagql.Fields[Query]{dagql.NodeFuncWithDynamicInputs("slow", field, hook)}
			})
			results, errs := w.both(func() bool {
				select {
				case <-w.second:
					return true
				default:
					return false
				}
			})
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			require.Equal(t, [2]int{1, 1}, results)
			require.EqualValues(t, 2, w.runs.Load(), "each session ran the call itself")
			require.Zero(t, w.cache.SharedCallStats().Joins)
		})
	}
}

func TestSelectKeepsApartACallThatIsNotCached(t *testing.T) {
	w := newCrossSessionWiring(t, func(field func(context.Context, dagql.ObjectResult[Query], struct{}) (int, error)) dagql.Fields[Query] {
		return dagql.Fields[Query]{dagql.NodeFunc("slow", field).DoNotCache("the test runs it every time")}
	})
	results, errs := w.both(func() bool {
		select {
		case <-w.second:
			return true
		default:
			return false
		}
	})
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, [2]int{1, 1}, results)
	require.EqualValues(t, 2, w.runs.Load(), "an uncached call runs whenever it is called")
	require.Zero(t, w.cache.SharedCallStats().Joins)
}
