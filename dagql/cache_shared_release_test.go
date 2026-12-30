package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

// readKeyedToSession makes, from the resolver that ctx belongs to, a call that
// is keyed to the session: a later session makes it again, so what stands for it
// is bound to its session (StandForCalls).
func (f *cacheTestShare) readKeyedToSession(ctx context.Context, session string) error {
	frame := cacheTestIntCall(f.frame.Field + "-keyed-" + session)
	arg, err := resultCallArgFromInput(ctx, PerSessionInput.Name, NewString(session), false)
	if err != nil {
		return err
	}
	frame.ImplicitInputs = []*ResultCallArg{arg}
	_, err = f.cache.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame},
		func(context.Context) (AnyResult, error) { return cacheTestIntResult(frame, 1), nil })
	return err
}

// notDone fails the test if the call has ended.
func notDone(t *testing.T, out <-chan cacheTestCallOutcome, what string) {
	t.Helper()
	select {
	case <-out:
		t.Fatalf("%s ended, but the run it is about goes on", what)
	default:
	}
}

// A run that learns it is bound to its producer's session releases the callers
// of other sessions that joined it at once, not when it ends, and takes no more
// joins: no other session is served its result. The run learns it when its
// resolver binds the call (BindToSession), and as early as a resolver whose
// result stands for the calls it makes (StandForCalls) reads one that is keyed
// to its session.
func TestCacheCrossSessionRunBoundToItsSessionReleasesItsForeignWaiters(t *testing.T) {
	t.Parallel()

	for _, how := range []string{"a call keyed to the session", "BindToSession"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xbound")
			aReq, bReq := f.request("a"), f.request("b")
			first, second := newCacheTestGate(t), newCacheTestGate(t)
			produce := func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				first.once.Do(func() { close(first.started) })
				<-first.proceed
				if how == "BindToSession" {
					BindToSession(ctx)
				} else {
					StandForCalls(ctx)
					if err := f.readKeyedToSession(ctx, "a"); err != nil {
						return nil, err
					}
				}
				second.once.Do(func() { close(second.started) })
				<-second.proceed
				return f.value(aReq, 1), nil
			}
			aDone := f.call(f.ctx("a"), "a", aReq, produce)
			first.awaitStarted(t)
			bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
			f.awaitForeign("a", 1)
			assert.Equal(t, 1, f.cache.SharedCallStats().Running, "the run takes joins until it binds")
			first.release()
			second.awaitStarted(t)

			// The producer's run is parked, and the waiter is released: it runs its
			// own call.
			b := f.receive(bDone, "the waiter released while the run goes on")
			assert.NilError(t, b.err)
			assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released waiter ran its call itself")
			notDone(t, aDone, "the producer's call")
			stats := f.cache.SharedCallStats()
			assert.Equal(t, uint64(1), stats.Joins)
			assert.Equal(t, uint64(1), stats.Releases[sharedReleaseSessionBound])
			assert.Equal(t, 1, len(stats.Releases), "no other reason")
			assert.Equal(t, 0, stats.Running, "a bound run takes no joins")
			recipes, selves := f.sharedRuns()
			assert.Equal(t, 0, recipes+selves, "a bound run is in neither index")

			second.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			assert.Equal(t, int32(2), f.callbacks.Load(), "the producer's call and the waiter's own")
			f.releaseSessions("a", "b")
		})
	}
}

// A run whose resolver borrows session resources releases the callers of other
// sessions that joined it and whose sessions lack what its result then
// requires, as the resolver borrows, and no others: a session that holds the
// handle keeps waiting for a result it can use.
func TestCacheCrossSessionRunThatBorrowsReleasesOnlyTheWaitersThatLackWhatItBorrowed(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xborrowmid")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_BORROW_MID")
	aCtx, cCtx := f.ctx("a"), f.ctx("c")
	assert.NilError(t, f.cache.BindSessionResource(aCtx, "a", "a-client", handle, "a"))
	assert.NilError(t, f.cache.BindSessionResource(cCtx, "c", "c-client", handle, "c"))
	aReq, bReq, cReq := f.request("a"), f.request("b"), f.request("c")
	gate := newCacheTestGate(t)
	borrowNow, borrowed := make(chan struct{}), make(chan struct{})
	produce := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		gate.once.Do(func() { close(gate.started) })
		<-borrowNow
		leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
		if err != nil {
			return nil, err
		}
		attached, err := f.cache.AttachResult(ctx, "a", srv, leaf)
		if err != nil {
			return nil, err
		}
		if err := RequireSessionResourcesOf(ctx, attached); err != nil {
			return nil, err
		}
		// What the run borrowed is told again at its end, as a resolver does, and
		// adds nothing.
		if err := RequireSessionResourcesOf(ctx, attached); err != nil {
			return nil, err
		}
		close(borrowed)
		<-gate.proceed
		return f.value(aReq, 1), nil
	}
	aDone := f.call(aCtx, "a", aReq, produce)
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	cDone := f.call(cCtx, "c", cReq, f.mustNotRun)
	f.awaitForeign("a", 2)
	close(borrowNow)
	cacheTestAwaitClosed(t, borrowed, "the producer's resolver to borrow the handle")

	// B's session lacks the handle: B runs its call while the run goes on.
	b := f.receive(bDone, "the waiter that lacks the handle")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released waiter ran its call itself")
	notDone(t, cDone, "the call of the session that holds the handle")
	notDone(t, aDone, "the producer's call")
	assert.Equal(t, 1, int(f.run("a").foreignActive.Load()), "the waiter that holds the handle still waits")
	assert.Equal(t, 1, len(f.run("a").borrowed.load()), "the same result is borrowed through once")

	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(cDone, "the call that held the handle").err)
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(2), stats.Joins)
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseBorrowed])
	assert.Equal(t, 1, len(stats.Releases), "the waiter that holds the handle was not released")
	assert.Equal(t, int32(2), f.callbacks.Load(), "the producer's call and the released waiter's own")
	f.releaseSessions("a", "b", "c")
}

// A run whose resolver declines reuse of its result releases the callers of
// other sessions that joined it at once, as it releases those of its own
// session, and the cache counts them. So does a run that stands for the calls its
// resolver makes, as soon as one of them has declined reuse.
func TestCacheCrossSessionRunThatDeclinesReuseReleasesItsForeignWaiters(t *testing.T) {
	t.Parallel()

	for _, how := range []string{"DeclineReuse", "a call that declined reuse"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xdecline")
			aReq, bReq := f.request("a"), f.request("b")
			first, second := newCacheTestGate(t), newCacheTestGate(t)
			produce := func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				first.once.Do(func() { close(first.started) })
				<-first.proceed
				if how == "DeclineReuse" {
					DeclineReuse(ctx)
				} else {
					StandForCalls(ctx)
					frame := cacheTestIntCall("xdecline-asks")
					if _, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(ctx context.Context) (AnyResult, error) {
						DeclineReuse(ctx)
						return cacheTestIntResult(frame, 1), nil
					}); err != nil {
						return nil, err
					}
				}
				second.once.Do(func() { close(second.started) })
				<-second.proceed
				return f.value(aReq, 1), nil
			}
			aDone := f.call(f.ctx("a"), "a", aReq, produce)
			first.awaitStarted(t)
			bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
			f.awaitForeign("a", 1)
			first.release()
			second.awaitStarted(t)

			b := f.receive(bDone, "the waiter released while the run goes on")
			assert.NilError(t, b.err)
			assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released waiter ran its call itself")
			notDone(t, aDone, "the producer's call")
			stats := f.cache.SharedCallStats()
			assert.Equal(t, uint64(1), stats.Joins)
			assert.Equal(t, uint64(1), stats.Releases[sharedReleaseReuseDeclined])
			assert.Equal(t, 1, len(stats.Releases), "no other reason")

			second.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			assert.Equal(t, int32(2), f.callbacks.Load())
			f.releaseSessions("a", "b")
		})
	}
}

// A waiter that the run excluded before it decides gets no decision, whichever
// of its two ends its wait takes: the run does not claim a result for a session
// that it knows cannot use it, and the waiter is counted as released for the
// reason the run gave. The test marks the waiter excluded without closing its
// channel, so that only the end of the run can wake it.
func TestCacheCrossSessionRunDecidesNothingForAnExcludedWaiter(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xexcluded")
	aReq, bReq := f.request("a"), f.request("b")
	gate := newCacheTestGate(t)
	var decided []string
	f.cache.testBeforeForeignDecision = func(session string) { decided = append(decided, session) }
	var marked atomic.Bool
	var run *ongoingCall
	f.cache.testAfterCallbackWaiterCheck = func() {
		// Only the producer's run reaches this hook with a waiter to mark: the
		// waiter's own run comes after.
		if !marked.CompareAndSwap(false, true) {
			return
		}
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for _, fw := range run.foreign {
			fw.excludedBy = sharedReleaseBorrowed
		}
	}
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	run = f.run("a")
	gate.release()

	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(bDone, "the excluded waiter's call").err)
	assert.Equal(t, 0, len(decided), "no decision was made for the excluded waiter")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseBorrowed], "the run's reason, not not_usable")
	assert.Equal(t, 1, len(stats.Releases))
	f.releaseSessions("a", "b")
}

// A waiter that the run has begun to decide for is not excluded any more: the
// decision is the cache's own, and the waiter takes it as its outcome, so a
// result the cache chose for it is never dropped after the run claimed it.
func TestCacheCrossSessionRunDoesNotExcludeAWaiterItDecidesFor(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdeciding")
	aReq, bReq := f.request("a"), f.request("b")
	gate := newCacheTestGate(t)
	var excluded atomic.Bool
	var run *ongoingCall
	f.cache.testBeforeForeignDecision = func(session string) {
		if session != "b" || !excluded.CompareAndSwap(false, true) {
			return
		}
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for _, fw := range run.foreign {
			excludeForeignLocked(fw, sharedReleaseBorrowed)
			assert.Check(t, fw.excludedBy == "", "the waiter the run decides for is not excluded")
		}
	}
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	run = f.run("a")
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the waiter's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Assert(t, excluded.Load(), "the run decided for the waiter")
	assert.Equal(t, 1, cacheTestShareInt(t, b.res))
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult())
	assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases))
	f.releaseSessions("a", "b")
}

// A run that declined reuse has released every joiner, so when it publishes it
// decides for none of them: a claim for a waiter that is about to discard its
// decision would take an entry for a session that never uses it, and would
// teach it that session's request. The waiter is held at its wake until the
// run has been through its decisions, so that it is still among the run's
// waiters when they are taken.
func TestCacheCrossSessionRunThatDeclinedReuseDecidesForNoOne(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdeclined")
	aReq, bReq := f.request("a"), f.request("b")
	gate := newCacheTestGate(t)
	decisionsOver := make(chan struct{})
	var over sync.Once
	t.Cleanup(func() { over.Do(func() { close(decisionsOver) }) })
	var decided []string
	var mu sync.Mutex
	f.cache.testBeforeForeignDecision = func(session string) {
		mu.Lock()
		defer mu.Unlock()
		decided = append(decided, session)
	}
	f.cache.testAfterForeignDecisions = func(*ongoingCall) { over.Do(func() { close(decisionsOver) }) }
	f.cache.testAfterWaitSelect = func(bool) {
		select {
		case <-decisionsOver:
		case <-time.After(10 * time.Second):
			t.Error("the run's decisions did not end")
		}
	}
	produce := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		gate.once.Do(func() { close(gate.started) })
		<-gate.proceed
		DeclineReuse(ctx)
		return f.value(aReq, 1), nil
	}
	aDone := f.call(f.ctx("a"), "a", aReq, produce)
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	gate.release()

	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	b := f.receive(bDone, "the released waiter's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released waiter ran its call itself")
	mu.Lock()
	assert.Equal(t, 0, len(decided), "a run that declined reuse decides for no one")
	mu.Unlock()
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Releases[sharedReleaseReuseDeclined])
	f.releaseSessions("a", "b")
}

// A waiter whose caller was cancelled, or whose session was released, as the run
// released it leaves with its own error, and is no release: the call it would
// have run is never made, and the cache counts only the calls that were. The
// test cancels the waiter as it wakes, so that the release and the departure
// are both ready whichever the select picks.
func TestCacheCrossSessionWaiterGoneAsTheRunReleasesItLeavesWithItsOwnError(t *testing.T) {
	t.Parallel()

	for _, release := range []string{"it binds to its session", "it declines reuse"} {
		for _, gone := range []string{"caller cancelled", "session released"} {
			t.Run(release+", "+gone, func(t *testing.T) {
				t.Parallel()

				f := newCacheTestShare(t, "xgone")
				aReq, bReq := f.request("a"), f.request("b")
				first, second := newCacheTestGate(t), newCacheTestGate(t)
				bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
				defer cancelB(nil)
				f.cache.testAfterWaitSelect = func(completed bool) {
					if completed {
						return
					}
					if gone == "caller cancelled" {
						cancelB(errors.New("the caller left"))
					} else {
						assert.Check(t, f.cache.ReleaseSession(f.ctx("b"), "b"))
					}
				}
				produce := func(ctx context.Context) (AnyResult, error) {
					f.callbacks.Add(1)
					first.once.Do(func() { close(first.started) })
					<-first.proceed
					if release == "it declines reuse" {
						DeclineReuse(ctx)
					} else {
						BindToSession(ctx)
					}
					second.once.Do(func() { close(second.started) })
					<-second.proceed
					return f.value(aReq, 1), nil
				}
				aDone := f.call(f.ctx("a"), "a", aReq, produce)
				first.awaitStarted(t)
				bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
				f.awaitForeign("a", 1)
				first.release()
				second.awaitStarted(t)

				b := f.receive(bDone, "the waiter that left as it was released")
				assert.Assert(t, b.res == nil, "a caller that is gone got a result")
				if gone == "caller cancelled" {
					assert.ErrorContains(t, b.err, "the caller left")
				} else {
					assert.Assert(t, errors.Is(b.err, ErrCacheSessionReleased), "got %v", b.err)
				}
				assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases), "a waiter that left is not a release")
				second.release()
				assert.NilError(t, f.receive(aDone, "the producer's call").err)
				assert.Equal(t, int32(1), f.callbacks.Load())
				f.releaseSessions("a", "b")
			})
		}
	}
}
