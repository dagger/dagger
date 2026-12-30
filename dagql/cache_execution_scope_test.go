package dagql

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

type cacheTestWorldKey struct{}

// newCacheTestWorlds is a fixture whose calls run in the world their context
// names.
func newCacheTestWorlds(t *testing.T, name string) *cacheTestShare {
	t.Helper()
	return newCacheTestShare(t, name, WithExecutionWorld(func(ctx context.Context) string {
		world, _ := ctx.Value(cacheTestWorldKey{}).(string)
		return world
	}))
}

// world is the context of a call that the session makes in the world.
func (f *cacheTestShare) world(session, world string) context.Context {
	return context.WithValue(f.ctx(session), cacheTestWorldKey{}, world)
}

// checkRequest is a request with the policy of Check.__run: the call stays with
// its session.
func (f *cacheTestShare) checkRequest(session string) *CallRequest {
	req := f.request(session)
	req.CrossSessionJoin = false
	return req
}

// awaitWaiters waits until n callers wait on the run of the session's call that
// was started in the world of ctx, its own caller included.
func (f *cacheTestShare) awaitWaiters(ctx context.Context, session string, n int) {
	f.t.Helper()
	scope := f.cache.scopeOfCall(ctx, session)
	require.Eventually(f.t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for _, oc := range f.cache.ongoingCalls {
			if oc.scope() == scope && oc.waiters == n {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "the run in %+v did not have %d waiters", scope, n)
}

// observing is a callback that reads something of its world once the test lets it
// go on past the first gate, and answers the request with v, or fails with err,
// past the second.
func (f *cacheTestShare) observing(before, after *cacheTestGate, req *CallRequest, v int, err error) func(context.Context) (AnyResult, error) {
	return func(ctx context.Context) (AnyResult, error) {
		before.once.Do(func() { close(before.started) })
		<-before.proceed
		MarkExternalRead(ctx)
		return f.gated(after, req, v, err)(ctx)
	}
}

// Calls of one session in different worlds share a run that reads nothing of its
// world, and what it came to, whether that is a result or a failure: it would
// have come to the same in each.
func TestCacheWorldsShareARunThatReadsNothingOfThem(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{"passes": nil, "fails": errors.New("the check failed")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-pure")
			gate := newCacheTestGate(t)
			first, second := f.checkRequest("a"), f.checkRequest("a")
			firstDone := f.call(f.world("a", "one"), "a", first, f.gated(gate, first, 7, failure))
			gate.awaitStarted(t)
			secondDone := f.call(f.world("a", "two"), "a", second, f.mustNotRun)
			f.awaitWaiters(f.world("a", "one"), "a", 2)
			gate.release()

			for _, done := range []<-chan cacheTestCallOutcome{firstDone, secondDone} {
				got := f.receive(done, "a call of either world")
				if failure != nil {
					assert.ErrorIs(t, got.err, failure)
					continue
				}
				assert.NilError(t, got.err)
				assert.Equal(t, 7, cacheTestShareInt(t, got.res))
				assert.Assert(t, !got.res.HitCache())
			}
			assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
			assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins, "the counts are of joins across sessions")

			// A call that a third world makes later has the result too. A failure is
			// no result, so it runs.
			third := f.checkRequest("a")
			later := f.receive(f.call(f.world("a", "three"), "a", third, f.immediate(third, 8)), "the later call")
			assert.NilError(t, later.err)
			assert.Equal(t, failure == nil, later.res.HitCache())
			f.releaseSessions("a")
		})
	}
}

// A run that reads something of its world releases the callers of other worlds
// and sessions at once, and each makes the call itself while the run goes on. A
// caller of its own world keeps waiting, and has what the run comes to.
func TestCacheRunThatReadsItsWorldReleasesTheCallersOfOthers(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{"passes": nil, "fails": errors.New("the check failed")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-observing")
			before, after := newCacheTestGate(t), newCacheTestGate(t)
			req, same, other, foreign := f.request("a"), f.request("a"), f.request("a"), f.request("b")
			runDone := f.call(f.world("a", "one"), "a", req, f.observing(before, after, req, 1, failure))
			before.awaitStarted(t)
			sameDone := f.call(f.world("a", "one"), "a", same, f.mustNotRun)
			otherDone := f.call(f.world("a", "two"), "a", other, f.immediate(other, 2))
			// The names of the worlds of two sessions say nothing of each other.
			foreignDone := f.call(f.world("b", "one"), "b", foreign, f.immediate(foreign, 2))
			f.awaitWaiters(f.world("a", "one"), "a", 4)
			before.release()
			after.awaitStarted(t)

			for _, done := range []<-chan cacheTestCallOutcome{otherDone, foreignDone} {
				got := f.receive(done, "a call that was released while the run goes on")
				assert.NilError(t, got.err)
				assert.Equal(t, 2, cacheTestShareInt(t, got.res))
			}
			notDone(t, runDone, "the run's own call")
			notDone(t, sameDone, "the call of the run's world")
			assert.Equal(t, uint64(1), f.cache.SharedCallStats().Releases[sharedReleaseObserved], "the release of the other session's call is counted")
			assert.Equal(t, 0, f.cache.SharedCallStats().Running, "the run takes no call of another session")
			after.release()

			for _, done := range []<-chan cacheTestCallOutcome{runDone, sameDone} {
				got := f.receive(done, "a call of the run's world")
				if failure != nil {
					assert.ErrorIs(t, got.err, failure)
				} else {
					assert.NilError(t, got.err)
				}
			}
			f.releaseSessions("a", "b")
		})
	}
}

// Once a run has read something of its world, a call of another world that
// arrives runs itself, beside the run and not in its place: later calls of each
// world join the run of their own, and those of other sessions join neither. The
// engine's name for a world tells two apart, and so does the cache scope that the
// context has, as work that refreshes the workspace's lock does.
func TestCacheCallsThatArriveAfterTheReadJoinTheRunOfTheirWorld(t *testing.T) {
	t.Parallel()

	for name, in := range map[string]func(f *cacheTestShare, world string) context.Context{
		"worlds": func(f *cacheTestShare, world string) context.Context { return f.world("a", world) },
		"cache scopes": func(f *cacheTestShare, world string) context.Context {
			return WithNamedPerClientCacheScope(f.ctx("a"), world)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-late")
			one, two := in(f, "one"), in(f, "two")
			before, inOne, inTwo := newCacheTestGate(t), newCacheTestGate(t), newCacheTestGate(t)
			before.release()

			oneReq, twoReq, foreign := f.request("a"), f.request("a"), f.request("b")
			done := []<-chan cacheTestCallOutcome{f.call(one, "a", oneReq, f.observing(before, inOne, oneReq, 1, nil))}
			inOne.awaitStarted(t)
			done = append(done, f.call(two, "a", twoReq, f.gated(inTwo, twoReq, 2, nil)))
			inTwo.awaitStarted(t)
			keys, selves := f.sharedRuns()
			assert.Equal(t, 0, keys+selves, "neither run takes a call of another session")
			done = append(done, f.call(one, "a", f.request("a"), f.mustNotRun), f.call(two, "a", f.request("a"), f.mustNotRun))
			f.awaitWaiters(one, "a", 2)
			f.awaitWaiters(two, "a", 2)
			assert.NilError(t, f.receive(f.call(f.ctx("b"), "b", foreign, f.immediate(foreign, 3)), "the call of another session").err)

			inOne.release()
			inTwo.release()
			for _, out := range done {
				assert.NilError(t, f.receive(out, "a call of either world").err)
			}
			assert.Equal(t, int32(3), f.callbacks.Load(), "each world ran the call once, and so did the other session")
			f.cache.callsMu.Lock()
			assert.Equal(t, 0, len(f.cache.ongoingCalls), "no run left its keys behind")
			f.cache.callsMu.Unlock()
			f.releaseSessions("a", "b")
		})
	}
}

// What a call would read can change while it runs, as the files of a workspace do
// when it is exported: the world then has another name, and a call that arrives
// joins no run that read the old one.
func TestCacheCallThatArrivesAfterItsWorldChangedRunsItself(t *testing.T) {
	t.Parallel()

	var exported atomic.Bool
	f := newCacheTestShare(t, "worlds-changed", WithExecutionWorld(func(context.Context) string {
		if exported.Load() {
			return "exported"
		}
		return ""
	}))
	before, after := newCacheTestGate(t), newCacheTestGate(t)
	req, joiner, late := f.checkRequest("a"), f.checkRequest("a"), f.checkRequest("a")
	runDone := f.call(f.ctx("a"), "a", req, f.observing(before, after, req, 1, nil))
	before.awaitStarted(t)
	joinerDone := f.call(f.ctx("a"), "a", joiner, f.mustNotRun)
	f.awaitWaiters(f.ctx("a"), "a", 2)
	before.release()
	after.awaitStarted(t)
	exported.Store(true)

	got := f.receive(f.call(f.ctx("a"), "a", late, f.immediate(late, 2)), "the call made after the export, which must not wait for the run")
	assert.NilError(t, got.err)
	assert.Equal(t, 2, cacheTestShareInt(t, got.res))
	// A caller that joined before the export asked for what the run read.
	notDone(t, joinerDone, "the call made before the export")
	after.release()
	assert.NilError(t, f.receive(runDone, "the run's own call").err)
	assert.NilError(t, f.receive(joinerDone, "the call made before the export").err)
	assert.Equal(t, int32(2), f.callbacks.Load())
	f.releaseSessions("a")
}

// A call with a TTL has a result for every world and session until it expires,
// whatever its resolver read: the run keeps its callers and takes more.
func TestCacheRunWithATTLKeepsTheCallersOfOtherWorlds(t *testing.T) {
	t.Parallel()

	f := newCacheTestWorlds(t, "worlds-ttl")
	before, after := newCacheTestGate(t), newCacheTestGate(t)
	request := func(session string) *CallRequest {
		req := f.request(session)
		req.TTL = 3600
		return req
	}
	req := request("a")
	done := []<-chan cacheTestCallOutcome{f.call(f.world("a", "one"), "a", req, f.observing(before, after, req, 7, nil))}
	before.awaitStarted(t)
	done = append(done, f.call(f.world("a", "two"), "a", request("a"), f.mustNotRun))
	f.awaitWaiters(f.world("a", "one"), "a", 2)
	before.release()
	after.awaitStarted(t)
	done = append(done,
		f.call(f.world("a", "three"), "a", request("a"), f.mustNotRun),
		f.call(f.world("b", "one"), "b", request("b"), f.mustNotRun))
	f.awaitWaiters(f.world("a", "one"), "a", 4)
	after.release()
	for _, out := range done {
		got := f.receive(out, "a call of any world")
		assert.NilError(t, got.err)
		assert.Equal(t, 7, cacheTestShareInt(t, got.res))
	}
	assert.Equal(t, int32(1), f.callbacks.Load())
	f.releaseSessions("a", "b")
}

// A TTL says how long a result stands, and a failure is none. The callers of other
// worlds that a run with a TTL kept while it read its own are released when it
// fails, and each makes the call in its world. Those of its own world fail with it.
func TestCacheFailedRunWithATTLIsForItsOwnWorldOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		observe func(context.Context)
	}{
		{"what it read", MarkExternalRead},
		{"what it read and left out of its result", func(ctx context.Context) { MarkExternalRead(WithoutWorldReads(ctx)) }},
		{"what its workspace's lock pins", MarkWorkspaceLockRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-ttl-fails-"+tc.name)
			gate := newCacheTestGate(t)
			failure := errors.New("no such file")
			request := func(session string) *CallRequest {
				req := f.request(session)
				req.TTL = 3600
				return req
			}
			req := request("a")
			runDone := f.call(f.world("a", "one"), "a", req, func(ctx context.Context) (AnyResult, error) {
				tc.observe(ctx)
				return f.gated(gate, req, 0, failure)(ctx)
			})
			gate.awaitStarted(t)
			sameDone := f.call(f.world("a", "one"), "a", request("a"), f.mustNotRun)
			other, session := request("a"), request("b")
			otherDone := f.call(f.world("a", "two"), "a", other, f.immediate(other, 2))
			sessionDone := f.call(f.world("b", "one"), "b", session, f.immediate(session, 2))
			f.awaitWaiters(f.world("a", "one"), "a", 4)
			gate.release()

			assert.ErrorIs(t, f.receive(runDone, "the run's own call").err, failure)
			assert.ErrorIs(t, f.receive(sameDone, "a call of the run's world").err, failure)
			for what, done := range map[string]<-chan cacheTestCallOutcome{"the call of another world": otherDone, "the call of another session": sessionDone} {
				got := f.receive(done, what)
				assert.NilError(t, got.err, what)
				assert.Equal(t, 2, cacheTestShareInt(t, got.res), what)
			}
			f.releaseSessions("a", "b")
		})
	}
}

// A caller that the run released runs its call itself even if the run ended before
// the caller woke: what the run came to is not for its world.
func TestCacheCallerReleasedAsTheRunEndsRunsItsCallItself(t *testing.T) {
	t.Parallel()

	f := newCacheTestWorlds(t, "worlds-both")
	closed := make(chan struct{})
	close(closed)
	// Both ends are there when the caller looks, and it wakes on either.
	for range 32 {
		oc := &ongoingCall{
			producerSession: "a",
			producerWorld:   "one",
			waitCh:          closed,
			reuseDeclinedCh: make(chan struct{}),
			err:             errors.New("the check failed in its world"),
			waiters:         2,
		}
		fw := &foreignWaiter{sessionID: "a", excluded: closed, excludedBy: sharedReleaseObserved}
		_, err := f.cache.wait(f.world("a", "two"), "a", noopTypeResolver{}, oc, f.checkRequest("a"), true, fw, &callReads{})
		assert.Equal(t, errRunOwnCall, err)
		assert.Equal(t, 1, oc.waiters)
	}
}

// A caller that the run released can be the last to leave it, after the run has
// published a value that nobody took. The release of that value is the producer's,
// and so is its failure: the caller still runs its call.
func TestCacheReleasedCallerIsNotGivenTheProducersReleaseError(t *testing.T) {
	t.Parallel()

	f := newCacheTestWorlds(t, "worlds-relerr")
	releaseErr := errors.New("the producer's value failed to release")
	var released atomic.Int32
	producerCtx, cancelProducer := context.WithCancelCause(f.world("a", "one"))
	defer cancelProducer(nil)
	before, after := newCacheTestGate(t), newCacheTestGate(t)
	req, other := f.request("a"), f.request("a")
	runDone := f.call(producerCtx, "a", req, func(ctx context.Context) (AnyResult, error) {
		before.once.Do(func() { close(before.started) })
		<-before.proceed
		// what it reads now is for this call alone, so its session keeps nothing
		runFactsFrom(ctx).observe(readExternal | readPerCall)
		<-after.proceed
		return cacheTestIntResultWithOnRelease(req.ResultCall, 1, func(context.Context) error {
			released.Add(1)
			return releaseErr
		}), nil
	})
	before.awaitStarted(t)
	run := f.run("a")
	// The caller that is released wakes only once the run is over.
	f.cache.testAfterWaitSelect = func(completed bool) {
		assert.Check(t, !completed)
		after.release()
		select {
		case <-run.waitCh:
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for the run to end")
		}
	}
	otherDone := f.call(f.world("a", "two"), "a", other, f.immediate(other, 2))
	f.awaitWaiters(f.world("a", "one"), "a", 2)
	cancelProducer(errors.New("the producer's caller left"))
	assert.ErrorContains(t, f.receive(runDone, "the producer's call").err, "the producer's caller left")
	before.release()

	got := f.receive(otherDone, "the call of the other world")
	assert.NilError(t, got.err, "the producer's release error is not the caller's")
	assert.Equal(t, 2, cacheTestShareInt(t, got.res))
	assert.Equal(t, int32(1), released.Load())
	assert.ErrorIs(t, f.cache.releaseCleanupError(), releaseErr, "the error is kept with the producer's")
	f.releaseSessions("a")
}

// Two worlds of a session can call each other where neither recurses. x in world
// one calls y, and joins the run of y in world two, whose work calls x. That call
// would wait on itself through the run of x in world one, so it is refused, and
// runs x in its own world, once: it is not sent back to the run that refused it.
// Whether that run has read its world by then changes nothing.
func TestCacheWorldsThatCallEachOtherEachRunTheirOwn(t *testing.T) {
	t.Parallel()

	for name, observes := range map[string]bool{"x has read its world": true, "x has read nothing": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-cycle")
			x1, x2, y1, y2 := f.callNamed("a", "x"), f.callNamed("a", "x"), f.callNamed("a", "y"), f.callNamed("a", "y")
			yGate := newCacheTestGate(t)
			nested := func(runCtx context.Context, world string, req *CallRequest, fn func(context.Context) (AnyResult, error)) error {
				ctx := ContextWithRunContext(f.world("a", world), CurrentRunContext(runCtx))
				_, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, req, fn)
				return err
			}
			yDone := f.call(f.world("a", "two"), "a", y2, func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				close(yGate.started)
				<-yGate.proceed
				if err := nested(ctx, "two", x2, f.immediate(x2, 1)); err != nil {
					return nil, err
				}
				return f.value(y2, 2), nil
			})
			yGate.awaitStarted(t)
			xDone := f.call(f.world("a", "one"), "a", x1, func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				if observes {
					runFactsFrom(ctx).observe(readExternal)
				}
				if err := nested(ctx, "one", y1, f.mustNotRun); err != nil {
					return nil, err
				}
				return f.value(x1, 3), nil
			})
			f.awaitWaiters(f.world("a", "two"), "a", 2)
			yGate.release()

			assert.NilError(t, f.receive(yDone, "the call of y in world two").err)
			assert.NilError(t, f.receive(xDone, "the call of x in world one").err)
			assert.Equal(t, int32(3), f.callbacks.Load(), "x ran in each world, and y once")
			f.releaseSessions("a")
		})
	}
}

// Worlds hide no recursion: a call that reaches itself in its own world fails, as
// it does without them.
func TestCacheRecursionWithinAWorldFails(t *testing.T) {
	t.Parallel()

	f := newCacheTestWorlds(t, "worlds-recursion")
	x, y, again := f.callNamed("a", "x"), f.callNamed("a", "y"), f.callNamed("a", "x")
	nested := func(runCtx context.Context, req *CallRequest, fn func(context.Context) (AnyResult, error)) (AnyResult, error) {
		return f.cache.GetOrInitCall(ContextWithRunContext(f.world("a", "one"), CurrentRunContext(runCtx)), "a", noopTypeResolver{}, req, fn)
	}
	done := f.call(f.world("a", "one"), "a", x, func(ctx context.Context) (AnyResult, error) {
		runFactsFrom(ctx).observe(readExternal)
		return nested(ctx, y, func(ctx context.Context) (AnyResult, error) {
			return nested(ctx, again, f.mustNotRun)
		})
	})
	assert.ErrorIs(t, f.receive(done, "the call that recurses").err, ErrCacheRecursiveCall)
	f.releaseSessions("a")
}

// Nor does a world of its own hide one: the process in an exec is a client of its own, so
// a function whose exec calls the function again makes that call in another world. It fails,
// whatever the function has read by then, and whichever other runs of the function there
// are, and the function isn't run in a world after a world.
func TestCacheRecursionThroughAnotherWorldFails(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		reads worldReads
		// beside is whether a run of the function in a third world, which read that world
		// too, was there first.
		beside bool
	}{
		"x has read nothing":                               {},
		"x has read its world":                             {reads: readExternal},
		"x has read what is another for each call":         {reads: readPerCall},
		"x has read its world beside another run of x":     {reads: readExternal, beside: true},
		"x has read nothing beside another run of x":       {beside: true},
		"x has read for its call alone beside another run": {reads: readPerCall, beside: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "worlds-nested-recursion")
			other := newCacheTestGate(t)
			if tc.beside {
				req := f.callNamed("a", "x")
				done := f.call(f.world("a", "third"), "a", req, func(ctx context.Context) (AnyResult, error) {
					runFactsFrom(ctx).observe(readExternal)
					return f.gated(other, req, 3, nil)(ctx)
				})
				other.awaitStarted(t)
				defer func() {
					notDone(t, done, "the run beside it")
					other.release()
					assert.NilError(t, f.receive(done, "the run beside it").err)
					f.releaseSessions("a")
				}()
			} else {
				defer f.releaseSessions("a")
			}
			nested := func(runCtx context.Context, world, name string, fn func(*CallRequest) func(context.Context) (AnyResult, error)) (AnyResult, error) {
				req := f.callNamed("a", name)
				return f.cache.GetOrInitCall(ContextWithRunContext(f.world("a", world), CurrentRunContext(runCtx)), "a", noopTypeResolver{}, req, fn(req))
			}
			x := f.callNamed("a", "x")
			done := f.call(f.world("a", "function"), "a", x, func(ctx context.Context) (AnyResult, error) {
				runFactsFrom(ctx).observe(tc.reads)
				var recursion error
				_, err := nested(ctx, "function", "exec", func(exec *CallRequest) func(context.Context) (AnyResult, error) {
					return func(ctx context.Context) (AnyResult, error) {
						// The process gets the failure, and ends.
						_, recursion = nested(ctx, "process", "x", func(*CallRequest) func(context.Context) (AnyResult, error) { return f.mustNotRun })
						return f.value(exec, 1), nil
					}
				})
				assert.Check(t, err)
				assert.Check(t, errors.Is(recursion, ErrCacheRecursiveCall), "the process's call: %v", recursion)
				return f.value(x, 2), nil
			})
			assert.NilError(t, f.receive(done, "the call of the function").err)
		})
	}
}

// A join of another world of the run's session is one the engine can end to break
// a cycle, as one of another session is.
func TestWaitGraphBreaksACycleAtAJoinOfAnotherWorld(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y := g.run("a"), g.run("a")
	x.producerWorld, y.producerWorld = "one", "two"
	fw, err := g.joinIn(x, y, x.scope())
	assert.NilError(t, err)
	assert.Assert(t, fw != nil && !fw.otherSession)

	// y's work calls x in world two: refused, as the cycle can be avoided.
	_, err = g.joinIn(y, x, y.scope())
	assert.ErrorIs(t, err, errRunOwnCall)
	assert.Equal(t, "", fw.excludedBy)
	// It calls x in world one, whose own calls share its run: the cycle is broken.
	own, err := g.joinIn(y, x, x.scope())
	assert.NilError(t, err)
	assert.Assert(t, own == nil)
	assert.Equal(t, sharedReleaseCycle, fw.excludedBy)
	assert.Equal(t, uint64(0), g.cache.SharedCallStats().CycleRefusals, "the count is of joins across sessions")
}

// A call that reads what has another answer for each call answers no call that was
// made beside it: one that waited for its result makes the call itself as soon as the
// read is made, and so does one that comes later. A TTL is its author's word that they
// may share it.
func TestCacheLiveReadIsForItsOwnCallAlone(t *testing.T) {
	t.Parallel()
	for name, ttl := range map[string]int64{"no TTL": 0, "a TTL": 3600} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCacheTestShare(t, "xlive")
			request := func() *CallRequest {
				req := f.request("a")
				req.TTL = ttl
				return req
			}
			beside := func(v int) <-chan cacheTestCallOutcome {
				req := request()
				if ttl != 0 {
					return f.call(f.ctx("a"), "a", req, f.mustNotRun)
				}
				return f.call(f.ctx("a"), "a", req, func(ctx context.Context) (AnyResult, error) {
					MarkLiveRead(ctx)
					return f.value(req, v), nil
				})
			}
			before, after := newCacheTestGate(t), newCacheTestGate(t)
			req := request()
			first := f.call(f.ctx("a"), "a", req, func(ctx context.Context) (AnyResult, error) {
				before.once.Do(func() { close(before.started) })
				<-before.proceed
				MarkLiveRead(ctx)
				after.once.Do(func() { close(after.started) })
				<-after.proceed
				return f.value(req, 1), nil
			})
			before.awaitStarted(t)
			joined := beside(2)
			require.Eventually(t, func() bool { return f.waitersOf("a") == 2 }, 5*time.Second, time.Millisecond, "the second call joined the first")
			before.release()
			after.awaitStarted(t)
			later := beside(3)

			want := []int{1, 1, 1}
			if ttl == 0 {
				want = []int{1, 2, 3}
			} else {
				require.Eventually(t, func() bool { return f.waitersOf("a") == 3 }, 5*time.Second, time.Millisecond, "the third call joined the first")
				after.release()
			}
			// With no TTL the first is still at its gate as the others end.
			for i, done := range []<-chan cacheTestCallOutcome{joined, later} {
				got := f.receive(done, "a call beside the first")
				require.NoError(t, got.err)
				require.Equal(t, want[i+1], cacheTestShareInt(t, got.res))
			}
			after.release()
			got := f.receive(first, "the first call")
			require.NoError(t, got.err)
			require.Equal(t, want[0], cacheTestShareInt(t, got.res))
			f.releaseSessions("a")
		})
	}
}
