package dagql

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// serveCallOutcome is how a call made apart from the test's goroutine ended.
type serveCallOutcome struct {
	res AnyResult
	err error
}

// callAsync is callWith made on a goroutine of its own, in the session of ctx.
// The commit is made first, on the test's goroutine, which a failure of it needs.
func (w *serveWorld) callAsync(ctx context.Context, commit int, field, tag string) <-chan serveCallOutcome {
	w.t.Helper()
	obj := w.commitIn(ctx, commit)
	out := make(chan serveCallOutcome, 1)
	go func() {
		res, err := obj.Select(ctx, w.srv, Selector{Field: field, Args: []NamedInput{{Name: "tag", Value: NewString(tag)}}})
		out <- serveCallOutcome{res: res, err: err}
	}()
	return out
}

func (w *serveWorld) receiveCall(out <-chan serveCallOutcome, what string) serveCallOutcome {
	w.t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(20 * time.Second):
		w.t.Fatalf("timed out waiting for %s", what)
		return serveCallOutcome{}
	}
}

// parkFirst parks the first call of the field that holds (serveWorld.hold) until
// release is called, and says when it is parked. A test that ends before then
// lets it go.
func (w *serveWorld) parkFirst(field string) (parked <-chan struct{}, release func()) {
	w.t.Helper()
	var (
		started = make(chan struct{})
		let     = make(chan struct{})
		taken   atomic.Bool
	)
	w.holdHook = func(held string) {
		if held == field && taken.CompareAndSwap(false, true) {
			close(started)
			<-let
		}
	}
	release = sync.OnceFunc(func() { close(let) })
	w.t.Cleanup(release)
	return started, release
}

// runOf is the run that the session started of the field, if it is going.
func (w *serveWorld) runOf(session, field string) *ongoingCall {
	w.c.callsMu.Lock()
	defer w.c.callsMu.Unlock()
	for _, oc := range w.c.ongoingCalls {
		if oc.producerSession == session && oc.producerReq != nil && oc.producerReq.Field == field {
			return oc
		}
	}
	return nil
}

// awaitForeignOn waits until a caller of another session waits on the run that
// the session started of the field.
func (w *serveWorld) awaitForeignOn(session, field string) {
	w.t.Helper()
	require.Eventually(w.t, func() bool {
		oc := w.runOf(session, field)
		return oc != nil && oc.foreignActive.Load() >= 1
	}, 10*time.Second, time.Millisecond, "no caller of another session joined the run of %s in %s", field, session)
}

// A call of another session that waited for a run that a record of a call at
// another commit answered is answered by the record too, as a caller of the
// run's own session is: nothing ran for either, so neither waited for a run's
// result, and each reports the record that answered the call, which its entry,
// the one the function returned at the other commit, does not carry.
func TestAForeignWaiterOfARunThatARecordAnsweredIsAnsweredByTheRecordToo(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	sa, sb := w.session("a", false), w.session("b", false)

	// The function ran at the first commit and left its record.
	made, err := w.callWith(sa, 1, "fnForeign", "t")
	require.NoError(t, err)
	require.EqualValues(t, 1, w.fns.Load())

	// A's call at the second commit is answered by the record, and is held
	// while it makes the plan's step again, with B's call at the same commit
	// waiting on its run.
	evA, evB := NewCacheDecision(), NewCacheDecision()
	w.sessionEvidence.Store("a", evA)
	w.sessionEvidence.Store("b", evB)
	parked, release := w.parkFirst("dir")
	aDone := w.callAsync(sa, 2, "fnForeign", "t")
	awaitReached(t, parked, "the run to make the step of the plan again")
	bDone := w.callAsync(sb, 2, "fnForeign", "t")
	w.awaitForeignOn("a", "fnForeign")
	release()

	a, b := w.receiveCall(aDone, "the call of the run's session"), w.receiveCall(bDone, "the call of the other session")
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run at the second commit")
	require.Equal(t, resultID(made), resultID(a.res), "the entry the function returned at the first commit")
	require.Equal(t, resultID(made), resultID(b.res))
	require.True(t, a.res.HitCache(), "the call of the run's session was answered, not run")
	require.True(t, b.res.HitCache(), "the call of the other session was answered too: nothing ran for it")

	require.Equal(t, CacheOutcomeHit, evA.Outcome)
	require.Equal(t, CacheHitRouteReadRecord, evA.HitRoute)
	require.Equal(t, 1, evA.ReadPlansChecked, "the work of the run is the call's that ran it")
	require.NotEmpty(t, evA.CallReads)

	require.Equal(t, CacheOutcomeHit, evB.Outcome, "a record answered the run: the waiter did not wait for an execution")
	require.Equal(t, CacheHitRouteReadRecord, evB.HitRoute)
	require.Equal(t, evA.HitRemote, evB.HitRemote, "its target came from where the run's did")
	require.Equal(t, evA.CallReads, evB.CallReads, "the record that answered the call is the waiter's to report too")
	require.Zero(t, evB.ReadPlansChecked, "what the work cost is counted once")
	require.Zero(t, evB.ReadStepsChecked)
	require.Empty(t, evB.ReadUnrecorded)
}

// A call of another session that waited for a run that executed is told what
// the call came to of what its function read, as a caller of the run's own
// session is: the record that the run made of the function, which the entry
// that the function returned does not carry. It joined the run, and what the
// run cost is the cost of the call that ran it.
func TestAForeignWaiterOfARunThatExecutedIsGivenTheRecordItMade(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})
	sa, sb := w.session("a", false), w.session("b", false)

	// The function ran at the first commit and left a record, which does not
	// answer the call at the third commit, where it reads another value.
	_, err := w.callWith(sa, 1, "fnForeign", "t")
	require.NoError(t, err)
	require.EqualValues(t, 1, w.fns.Load())

	evA, evB := NewCacheDecision(), NewCacheDecision()
	w.sessionEvidence.Store("a", evA)
	w.sessionEvidence.Store("b", evB)
	parked, release := w.parkFirst("dir")
	aDone := w.callAsync(sa, 3, "fnForeign", "t")
	awaitReached(t, parked, "the run to check the plan")
	bDone := w.callAsync(sb, 3, "fnForeign", "t")
	w.awaitForeignOn("a", "fnForeign")
	release()

	a, b := w.receiveCall(aDone, "the call of the run's session"), w.receiveCall(bDone, "the call of the other session")
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.EqualValues(t, 2, w.fns.Load(), "the function ran at the third commit, once")
	require.Equal(t, resultID(a.res), resultID(b.res), "both sessions hold the run's result")
	require.False(t, a.res.HitCache())
	require.False(t, b.res.HitCache(), "the waiter waited for the run: its result is not a hit")

	require.Equal(t, CacheOutcomeExecuted, evA.Outcome)
	require.Equal(t, 1, evA.ReadPlansChecked, "the run made the plan of the first commit again")
	require.NotEmpty(t, evA.CallReads, "the call that ran reports its record")

	require.Equal(t, CacheOutcomeJoined, evB.Outcome)
	require.NotEqual(t, CacheHitRouteReadRecord, evB.HitRoute, "the waiter was answered by no record")
	require.Equal(t, evA.CallReads, evB.CallReads, "the waiter reports the record the run made")
	require.Zero(t, evB.ReadPlansChecked, "what the work cost is counted once, at the call that ran it")
	require.Zero(t, evB.ReadStepsChecked)
	require.Empty(t, evB.ReadUnrecorded)
}
