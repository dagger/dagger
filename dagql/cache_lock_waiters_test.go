package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/engine"
)

// cacheTestLock is what the lock of the workspace of a call's client pins, by lookup. A
// session can pin what its lock didn't.
type cacheTestLock struct {
	mu   sync.Mutex
	pins map[string]string
	// asked is how often a call asked what it pins.
	asked int
}

type cacheTestLockKey struct{}

func (l *cacheTestLock) pinned(name string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	pin, ok := l.pins[name]
	return pin, ok
}

func (l *cacheTestLock) timesAsked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.asked
}

func (l *cacheTestLock) pin(name, value string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pins := map[string]string{name: value}
	for had, value := range l.pins {
		pins[had] = value
	}
	l.pins = pins
}

func lockOf(ctx context.Context) *cacheTestLock {
	lock, _ := ctx.Value(cacheTestLockKey{}).(*cacheTestLock)
	return lock
}

// inLock is the context of a call that is made under ctx in the world, whose client's
// workspace has a lock that pins the lookups.
func inLock(ctx context.Context, world string, pins map[string]string) context.Context {
	return context.WithValue(context.WithValue(ctx, cacheTestWorldKey{}, world), cacheTestLockKey{}, &cacheTestLock{pins: pins})
}

// functionRequest is request for a call of a module function, whose hook tells what the
// lock pins. The lock itself is the same for every client, as it is where each read the
// same file and has pinned more since.
func (f *cacheTestShare) functionRequest(session string) *CallRequest {
	req := f.request(session)
	req.ReadMetadata.PlanHook = lookupHook("function", nil)
	return req
}

// lookupHook is the hook of a function that looks things up, and makes its other calls with
// the server.
func lookupHook(base string, srv *Server) *readHook {
	hook := newReadHook(base)
	hook.prepare = func(*CallRequest) (*ReadPlanCall, error) {
		return &ReadPlanCall{
			BaseSelfDigest: hook.base,
			Server: func(context.Context) (*Server, error) {
				if srv == nil {
					return nil, errors.New("the function makes no other call")
				}
				return srv, nil
			},
			WorkspaceLockIdentity: func(context.Context) (string, error) { return "the file", nil },
			WorkspaceLockPin: func(ctx context.Context, name string) (string, bool, error) {
				pin, ok := lockOf(ctx).pinned(name)
				return pin, ok, nil
			},
		}, nil
	}
	return hook
}

// lookUp makes the call of a function that looks the image up, which is at live where the
// lock pins none.
func (f *cacheTestShare) lookUp(ctx context.Context, session, live string) {
	frame := cacheTestIntCall("image")
	frame.ImplicitInputs = []*ResultCallArg{strArg(PerSessionInput.Name, session)}
	req := &CallRequest{ResultCall: frame}
	req.ReadMetadata.World = WorldNeutral
	_, err := f.cache.GetOrInitCall(ctx, session, noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
		pin, pinned := lockOf(ctx).pinned("image")
		if !pinned {
			pin = live
		}
		MarkWorkspaceLookup(ctx, "image", pin, pinned)
		return cacheTestIntResult(frame, 1), nil
	})
	assert.Check(f.t, err)
}

// looking is a function that looks the image up once the test lets it go on past the first
// gate, does then, and answers the request with v past the second.
func (f *cacheTestShare) looking(before, after *cacheTestGate, session, live string, req *CallRequest, v int, then func(context.Context)) func(context.Context) (AnyResult, error) {
	return func(ctx context.Context) (AnyResult, error) {
		before.once.Do(func() { close(before.started) })
		<-before.proceed
		f.lookUp(ctx, session, live)
		if then != nil {
			then(ctx)
		}
		return f.gated(after, req, v, nil)(ctx)
	}
}

// A run of a function that looks up what the workspace's lock pins keeps the callers of
// other sessions, and of other worlds of its own session, that wait on it. One whose lock
// says the same of the lookup has the run's result as its own, whether it joined before the
// lookup or after it. One whose lock pins another image is released as the function looks
// it up.
func TestCacheRunThatReadsTheLockIsForTheCallersThatHaveTheSame(t *testing.T) {
	t.Parallel()

	type pins = map[string]string
	for _, tc := range []struct {
		name          string
		run, waiter   pins
		waiterSession string
		joins         bool
	}{
		{"another session with the same pin", pins{"image": "1"}, pins{"image": "1"}, "b", true},
		{"another world with the same pin", pins{"image": "1"}, pins{"image": "1"}, "a", true},
		{"another session that pins nothing either", nil, nil, "b", true},
		{"another session that pins more", pins{"image": "1"}, pins{"image": "1", "else": "2"}, "b", true},
		{"another world that pins more", pins{"image": "1"}, pins{"image": "1", "else": "2"}, "a", true},
		{"another session that pins what the run found", nil, pins{"image": "live"}, "b", true},
		{"another session that pins another image", pins{"image": "1"}, pins{"image": "2"}, "b", false},
		{"another world that pins another image", pins{"image": "1"}, pins{"image": "2"}, "a", false},
		{"another session that pins another than the run found", nil, pins{"image": "2"}, "b", false},
		{"another session that pins none", pins{"image": "1"}, nil, "b", false},
	} {
		for when, late := range map[string]bool{"before the lookup": false, "after it": true} {
			t.Run(tc.name+" that joins "+when, func(t *testing.T) {
				t.Parallel()

				w := newLockWaiter(t, tc.waiterSession, tc.run, tc.waiter)
				before, after := newCacheTestGate(t), newCacheTestGate(t)
				done := w.call(w.runCtx, "a", w.run, w.looking(before, after, "a", "live", w.run, 1, nil))
				before.awaitStarted(t)
				if late {
					before.release()
					after.awaitStarted(t)
				}
				waiterDone := w.wait(tc.joins)
				if !late {
					w.awaitWaiters(w.runCtx, "a", 2)
					before.release()
					after.awaitStarted(t)
				}
				if tc.joins {
					w.awaitWaiters(w.runCtx, "a", 2)
					notDone(t, waiterDone, "the call that waits")
				} else {
					w.ranItself(waiterDone)
					notDone(t, done, "the run's own call")
				}
				after.release()
				ran := w.receive(done, "the run's own call")
				assert.NilError(t, ran.err)
				assert.Equal(t, 1, cacheTestShareInt(t, ran.res))
				if tc.joins {
					w.joined(waiterDone, CacheOutcomeJoined)
				}
				w.finish(tc.joins)
			})
		}
	}
}

// What a caller compared as it waited is not all that tells it whether the result of the
// run is its own. Its session can pin what the lock left open after the caller compared it,
// and a run that a record answered made no lookup to compare. So the caller has the result
// only if the run's record answers it when the run ends, whichever function made the
// lookup.
func TestCacheRunThatReadsTheLockIsComparedAsItEnds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// recorded is whether a record of another session's call answers the run.
		recorded bool
		// callee is whether the function that looks the image up is one it calls.
		callee bool
		// null is whether the run returns nothing, as the function of a check does.
		null bool
	}{
		"a run that looks up":                              {},
		"a run whose callee looks up":                      {callee: true},
		"a run that a record answers":                      {recorded: true},
		"a run that a record of a callee's lookup answers": {recorded: true, callee: true},
		"a run that returns nothing":                       {null: true},
		"a run that a record answers with nothing":         {recorded: true, null: true},
	} {
		for pinned, joins := range map[string]bool{"live": true, "another": false} {
			for _, session := range []string{"a", "b"} {
				t.Run(name+", for session "+session+" that pins "+pinned, func(t *testing.T) {
					t.Parallel()

					w := newLockWaiter(t, session, nil, nil)
					if tc.callee {
						w.looks = func(ctx context.Context, _ string) {
							_, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "callee"})
							assert.Check(t, err)
						}
					}
					w.null = tc.null
					gate := newCacheTestGate(t)
					fn := func(ctx context.Context) (AnyResult, error) {
						w.looks(ctx, "a")
						res, err := w.gated(gate, w.run, 1, nil)(ctx)
						if tc.null {
							res = nil
						}
						return res, err
					}
					outcome := CacheOutcomeJoined
					if tc.recorded {
						// The run waits as it asks its hook, before it finds the record.
						outcome, fn = CacheOutcomeHit, w.mustNotRun
						earlier := w.function("earlier")
						got := w.receive(w.call(inLock(w.ctx("earlier"), "one", nil), "earlier", earlier, func(ctx context.Context) (AnyResult, error) {
							w.looks(ctx, "earlier")
							res, err := w.immediate(earlier, 1)(ctx)
							if tc.null {
								res = nil
							}
							return res, err
						}), "the call that makes the record")
						assert.NilError(t, got.err)
						hook := w.run.ReadMetadata.PlanHook.(*readHook)
						prepare := hook.prepare
						hook.prepare = func(req *CallRequest) (*ReadPlanCall, error) {
							gate.once.Do(func() { close(gate.started) })
							<-gate.proceed
							return prepare(req)
						}
					}
					done := w.call(w.runCtx, "a", w.run, fn)
					gate.awaitStarted(t)
					waiterDone := w.wait(joins)
					w.awaitWaiters(w.runCtx, "a", 2)
					if !tc.recorded && !tc.callee {
						// What it pins from here on, only the comparison at the end can see.
						require.Eventually(t, func() bool {
							return lockOf(w.waiterCtx).timesAsked() == 1
						}, 5*time.Second, time.Millisecond, "the caller did not compare the lookup")
					}
					lockOf(w.waiterCtx).pin("image", pinned)
					gate.release()

					ran := w.receive(done, "the run's own call")
					assert.NilError(t, ran.err)
					assert.Equal(t, 1, w.returned(ran.res))
					assert.Equal(t, tc.recorded, ran.res.HitCache())
					if joins {
						w.joined(waiterDone, outcome)
					} else {
						w.ranItself(waiterDone)
					}
					w.finish(joins)
				})
			}
		}
	}
}

// Two callers of one session that wait on a run which returns nothing have both joined it,
// though one can come to what the other's comparison left for their session.
func TestCacheRunThatReadsTheLockIsForEachCallerOfASession(t *testing.T) {
	t.Parallel()

	w := newLockWaiter(t, "b", nil, nil)
	w.null = true
	before, after := newCacheTestGate(t), newCacheTestGate(t)
	run := w.looking(before, after, "a", "live", w.run, 1, nil)
	done := w.call(w.runCtx, "a", w.run, func(ctx context.Context) (AnyResult, error) {
		_, err := run(ctx)
		return nil, err
	})
	before.awaitStarted(t)
	// The other is made at the top of the session.
	other := w.function("b")
	other.CacheEvidence, other.CacheReported = NewCacheDecision(), true
	waiters := []<-chan cacheTestCallOutcome{w.wait(true), w.call(ContextWithCallerRecipe(w.waiterCtx, ""), "b", other, w.mustNotRun)}
	w.awaitWaiters(w.runCtx, "a", 3)
	// The second compares once the first is done.
	first := make(chan struct{})
	var turn atomic.Int32
	w.cache.testAfterWaitSelect = func(completed bool) {
		if completed && turn.Add(1) == 2 {
			select {
			case <-first:
			case <-time.After(10 * time.Second):
				t.Error("timed out waiting for the first caller")
			}
		}
	}
	before.release()
	after.release()
	assert.NilError(t, w.receive(done, "the run's own call").err)
	var got cacheTestCallOutcome
	select {
	case got = <-waiters[0]:
		waiters = waiters[1:]
	case got = <-waiters[1]:
		waiters = waiters[:1]
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a caller")
	}
	close(first)
	for _, got := range []cacheTestCallOutcome{got, w.receive(waiters[0], "the other caller")} {
		assert.NilError(t, got.err)
		assert.Assert(t, !got.res.HitCache())
	}
	assert.Equal(t, int32(1), w.callbacks.Load(), "the function ran once")
	for _, req := range []*CallRequest{w.waiting, other} {
		assert.Equal(t, CacheOutcomeJoined, req.CacheEvidence.Outcome)
		assert.Equal(t, CacheHitRoute(""), req.CacheEvidence.HitRoute)
		assert.Assert(t, req.CacheEvidence.ReuseRecorded)
	}
	assert.Equal(t, w.caller, w.waiting.CacheEvidence.Caller)
	assert.Equal(t, digest.Digest(""), other.CacheEvidence.Caller)
	for _, followed := range w.rt.source(0).followed() {
		assert.DeepEqual(t, []bool{true}, followed.stopped())
	}
	w.releaseSessions("a", "b")
}

// A caller that is gone as the run ends takes nothing of the run: it neither compares what
// the run read nor claims its result.
func TestCacheRunThatReadsTheLockGivesNothingToACallerThatIsGone(t *testing.T) {
	t.Parallel()

	left := errors.New("the caller left")
	for name, tc := range map[string]struct {
		session string
		leave   func(*lockWaiter)
		err     error
	}{
		"a caller of another session that was cancelled": {"b", func(w *lockWaiter) { w.cancel(left) }, left},
		"a caller of another world that was cancelled":   {"a", func(w *lockWaiter) { w.cancel(left) }, left},
		"a caller whose session was released": {"b", func(w *lockWaiter) {
			assert.Check(w.t, w.cache.ReleaseSession(w.ctx("b"), "b"))
		}, ErrCacheSessionReleased},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newLockWaiter(t, tc.session, nil, nil)
			// It would leave an edge that keeps the result when the sessions are gone. A
			// caller of the run's session asks for one as it joins.
			w.waiting.IsPersistable = tc.session != "a"
			var once sync.Once
			before, after := newCacheTestGate(t), newCacheTestGate(t)
			done := w.call(w.runCtx, "a", w.run, w.looking(before, after, "a", "live", w.run, 1, nil))
			before.awaitStarted(t)
			w.cache.testAfterWaitSelect = func(completed bool) {
				if completed {
					once.Do(func() { tc.leave(w) })
				}
			}
			waiterDone := w.wait(true)
			w.awaitWaiters(w.runCtx, "a", 2)
			before.release()
			after.release()

			got := w.receive(waiterDone, "the call of the caller that is gone")
			assert.ErrorIs(t, got.err, tc.err)
			assert.Assert(t, got.res == nil)
			assert.NilError(t, w.receive(done, "the run's own call").err)
			assert.Equal(t, int32(0), w.waiting.ReadMetadata.PlanHook.(*readHook).prepared.Load(), "the caller compared what the run read")
			w.releaseSessions("a", "b")
		})
	}
}

// A TTL says how long a result stands whatever the function read, so a run with one keeps
// its callers whatever their locks pin.
func TestCacheRunWithATTLIsForTheCallersOfOtherLocks(t *testing.T) {
	t.Parallel()

	for _, session := range []string{"a", "b"} {
		t.Run("for session "+session, func(t *testing.T) {
			t.Parallel()

			w := newLockWaiter(t, session, map[string]string{"image": "1"}, map[string]string{"image": "2"})
			w.run.TTL, w.waiting.TTL = 3600, 3600
			before, after := newCacheTestGate(t), newCacheTestGate(t)
			done := w.call(w.runCtx, "a", w.run, w.looking(before, after, "a", "live", w.run, 1, nil))
			before.awaitStarted(t)
			waiterDone := w.wait(true)
			w.awaitWaiters(w.runCtx, "a", 2)
			before.release()
			after.awaitStarted(t)
			w.awaitWaiters(w.runCtx, "a", 2)
			notDone(t, waiterDone, "the call that waits")
			after.release()
			for _, out := range []<-chan cacheTestCallOutcome{done, waiterDone} {
				got := w.receive(out, "a call that the run answers")
				assert.NilError(t, got.err)
				assert.Equal(t, 1, cacheTestShareInt(t, got.res))
			}
			assert.Equal(t, CacheOutcomeJoined, w.waiting.CacheEvidence.Outcome)
			assert.Equal(t, int32(1), w.callbacks.Load(), "the function ran once")
			w.releaseSessions("a", "b")
		})
	}
}

// lockWaiter is a call of a function by session a in world one, whose run another call of
// it waits on, which a session makes in world two.
type lockWaiter struct {
	*cacheTestShare
	rt *fakeRunTelemetry
	// srv has the field callee, a function that looks the image up.
	srv *Server
	// looks is how the function looks the image up in a session.
	looks func(ctx context.Context, session string)
	// null is whether the run returns nothing.
	null         bool
	run, waiting *CallRequest
	session      string
	// caller is the call that the one that waits is made under. The run's is made at the
	// top of its session.
	caller            digest.Digest
	runCtx, waiterCtx context.Context
	cancel            context.CancelCauseFunc
	runReport, report *CallReport
}

func newLockWaiter(t *testing.T, session string, run, waiter map[string]string) *lockWaiter {
	t.Helper()
	w := &lockWaiter{rt: &fakeRunTelemetry{}, session: session, runReport: &CallReport{}, report: &CallReport{}}
	w.cacheTestShare = newCacheTestShare(t, "lock-waiters", WithRunTelemetry(w.rt), WithExecutionWorld(func(ctx context.Context) string {
		world, _ := ctx.Value(cacheTestWorldKey{}).(string)
		return world
	}))
	_, rootCtx, root := newRecordingRoot("lock-waiters")
	w.srv = cacheTestServer(t)
	callee := Func("callee", func(ctx context.Context, _ cacheTestQuery, _ struct{}) (Int, error) {
		md, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return 0, err
		}
		w.lookUp(ctx, md.SessionID, "live")
		return NewInt(1), nil
	})
	callee.Spec.ReadMetadata.PlanHook = lookupHook("callee", w.srv)
	Fields[cacheTestQuery]{callee}.Install(w.srv)
	w.looks = func(ctx context.Context, session string) { w.lookUp(ctx, session, "live") }
	w.run, w.waiting = w.function("a"), w.function(session)
	w.run.CacheEvidence, w.waiting.CacheEvidence = NewCacheDecision(), NewCacheDecision()
	w.run.CacheReported, w.waiting.CacheReported = true, true
	runCtx, span := w.ownCtx("a", rootCtx, "Query.run", w.run)
	waiterCtx, waiterSpan := w.ownCtx(session, rootCtx, "Query.waiter", w.waiting)
	w.runCtx = inLock(ContextWithCallReport(runCtx, w.runReport), "one", run)
	w.caller = digest.FromString("the call that the one that waits is made under")
	waiterCtx = ContextWithCallerRecipe(ContextWithCallReport(waiterCtx, w.report), w.caller)
	w.waiterCtx, w.cancel = context.WithCancelCause(inLock(waiterCtx, "two", waiter))
	t.Cleanup(func() {
		w.cancel(nil)
		waiterSpan.End()
		span.End()
		root.End()
	})
	return w
}

// function is the request of the session for the function.
func (w *lockWaiter) function(session string) *CallRequest {
	req := w.request(session)
	req.ReadMetadata.PlanHook = lookupHook("function", w.srv)
	return req
}

// returned is the number that a call returned, or 1 if it returned nothing as the run does.
func (w *lockWaiter) returned(res AnyResult) int {
	w.t.Helper()
	if _, ok := UnwrapAs[cacheTestOnReleaseInt](res); !ok && w.null {
		return 1
	}
	return cacheTestShareInt(w.t, res)
}

// wait makes the call that waits on the run. It may run its function itself only if it is
// not to have the result of the run.
func (w *lockWaiter) wait(joins bool) <-chan cacheTestCallOutcome {
	own := w.mustNotRun
	if !joins {
		own = func(ctx context.Context) (AnyResult, error) {
			w.looks(ctx, w.session)
			return w.immediate(w.waiting, 2)(ctx)
		}
	}
	return w.call(w.waiterCtx, w.session, w.waiting, own)
}

// joined checks that the call that waited has the result of the run, and says of it what
// the run's own call does.
func (w *lockWaiter) joined(done <-chan cacheTestCallOutcome, outcome CacheOutcome) {
	w.t.Helper()
	got := w.receive(done, "the call that waited")
	assert.NilError(w.t, got.err)
	assert.Equal(w.t, 1, w.returned(got.res))
	assert.Equal(w.t, int32(1), w.callbacks.Load(), "the function ran once")
	ev, own := w.waiting.CacheEvidence, w.run.CacheEvidence
	assert.Equal(w.t, outcome, ev.Outcome)
	assert.Equal(w.t, outcome == CacheOutcomeHit, got.res.HitCache())
	assert.Equal(w.t, own.HitRoute, ev.HitRoute)
	assert.Assert(w.t, ev.ReuseRecorded && own.ReuseRecorded)
	assert.Equal(w.t, own.CallReads, ev.CallReads)
	assert.Equal(w.t, own.SelfDigest, ev.SelfDigest)
	assert.Equal(w.t, w.caller, ev.Caller)
	assert.Equal(w.t, digest.Digest(""), own.Caller)
	assert.Assert(w.t, w.report.ReuseDeclined() && w.runReport.ReuseDeclined(), "its key says nothing of the result")
}

// ranItself checks that the call that waited ran its function itself.
func (w *lockWaiter) ranItself(done <-chan cacheTestCallOutcome) {
	w.t.Helper()
	got := w.receive(done, "the call that was released")
	assert.NilError(w.t, got.err)
	assert.Equal(w.t, 2, cacheTestShareInt(w.t, got.res))
	assert.Equal(w.t, CacheOutcomeExecuted, w.waiting.CacheEvidence.Outcome)
}

// finish checks the telemetry that the call that waited has of the run, and that what it
// came to answers the next call of its scope.
func (w *lockWaiter) finish(joins bool) {
	w.t.Helper()
	if w.session != "a" {
		copies := w.rt.source(0).followed()
		assert.Equal(w.t, 1, len(copies))
		assert.DeepEqual(w.t, []bool{joins}, copies[0].stopped())
	}
	again := w.receive(w.call(w.waiterCtx, w.session, w.function(w.session), w.mustNotRun), "the next call")
	assert.NilError(w.t, again.err)
	assert.Assert(w.t, again.res.HitCache())
	want := 2
	if joins {
		want = 1
	}
	assert.Equal(w.t, want, w.returned(again.res))
	w.releaseSessions("a", "b", "earlier")
}

// A run that reads more of its world than the lock releases the callers of other scopes as
// it does, whatever their locks say, and so does one that has no way to tell the lock.
func TestCacheRunThatReadsMoreThanTheLockReleasesTheCallersOfOthers(t *testing.T) {
	t.Parallel()

	lock := map[string]string{"image": "1"}
	for name, request := range map[string]func(*cacheTestShare, string) *CallRequest{
		"a function": (*cacheTestShare).functionRequest,
		"no hook":    (*cacheTestShare).request,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestWorlds(t, "lock-and-more")
			before, after := newCacheTestGate(t), newCacheTestGate(t)
			req, other, foreign := request(f, "a"), request(f, "a"), request(f, "b")
			done := f.call(inLock(f.ctx("a"), "one", lock), "a", req, f.looking(before, after, "a", "live", req, 1, func(ctx context.Context) {
				if req.ReadMetadata.PlanHook != nil {
					MarkExternalRead(ctx)
				}
			}))
			before.awaitStarted(t)
			otherDone := f.call(inLock(f.ctx("a"), "two", lock), "a", other, f.immediate(other, 2))
			foreignDone := f.call(inLock(f.ctx("b"), "one", lock), "b", foreign, f.immediate(foreign, 2))
			f.awaitWaiters(f.world("a", "one"), "a", 3)
			before.release()
			after.awaitStarted(t)
			for _, released := range []<-chan cacheTestCallOutcome{otherDone, foreignDone} {
				got := f.receive(released, "a call that was released while the run goes on")
				assert.NilError(t, got.err)
				assert.Equal(t, 2, cacheTestShareInt(t, got.res))
			}
			notDone(t, done, "the run's own call")
			after.release()
			assert.NilError(t, f.receive(done, "the run's own call").err)
			f.releaseSessions("a", "b")
		})
	}
}

// The callers that wait on a run compare each lookup it makes as it makes it, and no more
// than once.
func TestRunLookupsAreHandedOutOnce(t *testing.T) {
	t.Parallel()

	var lookups runLookups
	_, steps, next := lookups.after(0)
	require.Empty(t, steps)
	select {
	case <-next:
		t.Fatal("nothing was looked up")
	default:
	}
	told := func(next <-chan struct{}) {
		t.Helper()
		select {
		case <-next:
		case <-time.After(time.Second):
			t.Fatal("the lookup was not told")
		}
	}
	lookups.add(recordedReadStep{answer: "1"})
	told(next)
	_, steps, next = lookups.after(0)
	require.Len(t, steps, 1)
	lookups.add(recordedReadStep{answer: "2"})
	told(next)
	_, steps, _ = lookups.after(1)
	require.Equal(t, []recordedReadStep{{answer: "2"}}, steps)
}
