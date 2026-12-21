package dagql

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// callNamed is the request of the call called name from the session. Calls of
// one name from different sessions share a recipe, so each can join the other's
// run.
func (f *cacheTestShare) callNamed(session, name string) *CallRequest {
	return &CallRequest{ResultCall: cacheTestIntCall(f.frame.Field + "-" + name), ConcurrencyKey: session, CrossSessionJoin: true}
}

// nested makes a call as the nested client of the work that runCtx runs does: as
// a new request, which carries nothing of runCtx but the node of that work
// (ContextWithWaitNode).
func (f *cacheTestShare) nested(runCtx context.Context, session string, req *CallRequest, fn func(context.Context) (AnyResult, error)) (AnyResult, error) {
	ctx := ContextWithWaitNode(f.ctx(session), CurrentWaitNode(runCtx))
	return f.cache.GetOrInitCall(ctx, session, noopTypeResolver{}, req, fn)
}

// awaitJoins waits until n calls have joined the runs of other sessions in all.
// A join records its wait in the same hold of callsMu that counts it.
func (f *cacheTestShare) awaitJoins(n uint64) {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return f.cache.SharedCallStats().Joins >= n }, 5*time.Second, time.Millisecond,
		"%d calls did not join runs of other sessions", n)
}

// awaitWaitsOf waits until the run that the session started waits on n nodes.
func (f *cacheTestShare) awaitWaitsOf(session string, n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for keys, oc := range f.cache.ongoingCalls {
			if keys.concurrencyKey == session && keys.session == "" && oc.producerSession == session {
				return len(oc.waits.edges) >= n
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "the run of %s did not wait on %d nodes", session, n)
}

// awaitPublishingWaiters waits until a run that is publishing has n waiters.
func (f *cacheTestShare) awaitPublishingWaiters(n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for _, oc := range f.cache.ongoingCalls {
			if oc.publishing && oc.waiters >= n {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "no run that publishes has %d waiters", n)
}

// Sharing can make work wait on itself in a cycle that no session makes alone.
// A's x calls y, B's y calls z, and A's z calls x: x waits on B's run of y and y
// on A's run of z, each as a join across sessions, and z then joins A's own run
// of x, which closes the cycle. The engine breaks it at the newest join across
// sessions, so B's call of z runs z itself, and every run ends.
func TestCacheCrossSessionCycleThroughThreeRunsEndsAtAForeignJoin(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xcycle3")
	ax, ay, az := f.callNamed("a", "x"), f.callNamed("a", "y"), f.callNamed("a", "z")
	by, bz := f.callNamed("b", "y"), f.callNamed("b", "z")
	zGate, yGate := newCacheTestGate(t), newCacheTestGate(t)
	number := func(res AnyResult, err error) (int, error) {
		if err != nil {
			return 0, err
		}
		return cacheTestShareInt(t, res), nil
	}
	zFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		zGate.once.Do(func() { close(zGate.started) })
		<-zGate.proceed
		x, err := number(f.nested(ctx, "a", ax, f.mustNotRun))
		if err != nil {
			return nil, err
		}
		return f.value(az, x+1), nil
	}
	yFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		yGate.once.Do(func() { close(yGate.started) })
		<-yGate.proceed
		z, err := number(f.nested(ctx, "b", bz, f.immediate(bz, 30)))
		if err != nil {
			return nil, err
		}
		return f.value(by, z+1), nil
	}
	xFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		y, err := number(f.nested(ctx, "a", ay, f.mustNotRun))
		if err != nil {
			return nil, err
		}
		return f.value(ax, y+1), nil
	}

	aZ := f.call(f.ctx("a"), "a", az, zFn)
	zGate.awaitStarted(t)
	bY := f.call(f.ctx("b"), "b", by, yFn)
	yGate.awaitStarted(t)
	aX := f.call(f.ctx("a"), "a", ax, xFn)
	f.awaitJoins(1) // A's x waits on B's run of y
	yGate.release()
	f.awaitJoins(2) // B's y waits on A's run of z
	zGate.release() // A's z joins A's x, which closes the cycle

	y, z, x := f.receive(bY, "B's call of y"), f.receive(aZ, "A's call of z"), f.receive(aX, "A's call of x")
	assert.NilError(t, y.err)
	assert.NilError(t, z.err)
	assert.NilError(t, x.err)
	// A's call of z returns the z the cache holds, which B's own run of z
	// published first, so its value says nothing about the cycle.
	assert.Equal(t, 31, cacheTestShareInt(t, y.res), "y ran on B's own z, once B was released from A's run")
	assert.Equal(t, 32, cacheTestShareInt(t, x.res), "x waited on B's run of y")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseCycle], "one waiter was released to break the cycle")
	assert.Equal(t, 1, len(stats.Releases), "and no other release was made")
	assert.Equal(t, uint64(0), stats.CycleRefusals)
	assert.Equal(t, int32(4), f.callbacks.Load(), "x, y and z of the first runs, and B's own z")
	f.releaseSessions("a", "b")
}

// The engine breaks the newest join of the cycle wherever it is on the path. Here
// B's y joins A's run of z first, and A's x joins B's run of y after it, so the
// join of x is the newest, and A's call of y runs y itself instead.
func TestCacheCrossSessionCycleBreaksTheNewestJoinWhereverItIs(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xcyclenewest")
	ax, ay, az := f.callNamed("a", "x"), f.callNamed("a", "y"), f.callNamed("a", "z")
	by, bz := f.callNamed("b", "y"), f.callNamed("b", "z")
	zGate := newCacheTestGate(t)
	number := func(res AnyResult, err error) (int, error) {
		if err != nil {
			return 0, err
		}
		return cacheTestShareInt(t, res), nil
	}
	zFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		zGate.once.Do(func() { close(zGate.started) })
		<-zGate.proceed
		x, err := number(f.nested(ctx, "a", ax, f.mustNotRun))
		if err != nil {
			return nil, err
		}
		return f.value(az, x+1), nil
	}
	yFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		z, err := number(f.nested(ctx, "b", bz, f.mustNotRun))
		if err != nil {
			return nil, err
		}
		return f.value(by, z+1), nil
	}
	xFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		y, err := number(f.nested(ctx, "a", ay, f.immediate(ay, 20)))
		if err != nil {
			return nil, err
		}
		return f.value(ax, y+1), nil
	}

	aZ := f.call(f.ctx("a"), "a", az, zFn)
	zGate.awaitStarted(t)
	bY := f.call(f.ctx("b"), "b", by, yFn)
	f.awaitJoins(1) // B's y waits on A's run of z
	aX := f.call(f.ctx("a"), "a", ax, xFn)
	f.awaitJoins(2) // A's x waits on B's run of y, the newest join
	zGate.release() // A's z joins A's x, which closes the cycle

	y, z, x := f.receive(bY, "B's call of y"), f.receive(aZ, "A's call of z"), f.receive(aX, "A's call of x")
	assert.NilError(t, y.err)
	assert.NilError(t, z.err)
	assert.NilError(t, x.err)
	// The value of y is the cache's, whichever of the two runs of y published
	// first.
	assert.Equal(t, 21, cacheTestShareInt(t, x.res), "x ran on A's own y, once A was released from B's run")
	assert.Equal(t, 22, cacheTestShareInt(t, z.res), "z waited on A's run of x")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseCycle], "one waiter was released to break the cycle")
	assert.Equal(t, 1, len(stats.Releases), "and no other release was made")
	assert.Equal(t, int32(4), f.callbacks.Load(), "x, y and z of the first runs, and A's own y")
	f.releaseSessions("a", "b")
}

// A cycle can also go through a lazy evaluation. B leads the evaluation of an
// object whose callback calls x, and A's x, a run of A's own, waits on that
// evaluation. B's call of x would join A's run, which waits on the evaluation
// the call is part of, so the call is refused the join and runs x itself.
func TestCacheCrossSessionCycleThroughALazyEvaluationRefusesTheForeignJoin(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xcyclelazy")
	srv := cacheTestServer(t)
	ax, bx := f.callNamed("a", "x"), f.callNamed("b", "x")
	gate := newCacheTestGate(t)
	nested := make(chan AnyResult, 1)
	nestedErr := make(chan error, 1)
	lazyCall := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType((&cacheTestObject{}).Type()), Field: "xcyclelazy-object"}
	aCtx, bCtx := f.ctx("a"), f.ctx("b")
	lazy, err := f.cache.GetOrInitCall(bCtx, "b", srv, &CallRequest{ResultCall: lazyCall}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResultWithValue(t, srv, lazyCall, &cacheTestObject{Value: 1, lazyEval: func(ctx context.Context) error {
			gate.once.Do(func() { close(gate.started) })
			<-gate.proceed
			res, err := f.nested(ctx, "b", bx, f.immediate(bx, 5))
			if err != nil {
				nestedErr <- err
				return err
			}
			nested <- res
			return nil
		}}), nil
	})
	assert.NilError(t, err)
	lazyOfA, err := f.cache.AttachResult(aCtx, "a", srv, lazy)
	assert.NilError(t, err)
	finished := make(chan *lazyEvalAttempt, 4)
	f.cache.testAfterLazyEvalFinish = func(a *lazyEvalAttempt) { finished <- a }
	xFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		if err := f.cache.Evaluate(ctx, lazyOfA); err != nil {
			return nil, err
		}
		return f.value(ax, 1), nil
	}

	bEvaluation := make(chan error, 1)
	go func() { bEvaluation <- f.cache.Evaluate(bCtx, lazy) }()
	gate.awaitStarted(t)
	aX := f.call(aCtx, "a", ax, xFn)
	f.awaitWaitsOf("a", 1) // A's x waits on B's evaluation
	gate.release()

	x := f.receive(aX, "A's call of x")
	assert.NilError(t, x.err)
	select {
	case err := <-bEvaluation:
		assert.NilError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("B's lazy evaluation did not end")
	}
	select {
	case res := <-nested:
		assert.Equal(t, 5, cacheTestShareInt(t, res), "B's call of x ran x itself")
	case err := <-nestedErr:
		t.Fatalf("the callback's call of x failed: %v", err)
	default:
		t.Fatal("the callback's call of x gave no result")
	}
	select {
	case attempt := <-finished:
		f.cache.callsMu.Lock()
		ended := attempt.ended
		f.cache.callsMu.Unlock()
		assert.Assert(t, ended, "the evaluation's work is over, so what it left running waits for nothing it depends on")
	default:
		t.Fatal("the evaluation did not finish")
	}
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.CycleRefusals, "B's join was refused, not made")
	assert.Equal(t, uint64(0), stats.Joins)
	assert.Equal(t, 0, len(stats.Releases), "a call that never waited is no release")
	assert.Equal(t, int32(2), f.callbacks.Load(), "A's x and B's own x")
	f.releaseSessions("a", "b")
}

// The leader of a lazy evaluation waits on the attempt as any waiter does, and
// the edge is in the graph before the callback runs, so the callback's own waits
// close a cycle through it from their first instruction.
func TestCacheLeaderOfALazyEvaluationWaitsOnItsAttemptBeforeTheCallbackRuns(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xleader")
	srv := cacheTestServer(t)
	lead := f.callNamed("a", "lead")
	lazyCall := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType((&cacheTestObject{}).Type()), Field: "xleader-object"}
	aCtx := f.ctx("a")
	leader := make(chan WaitNode, 1)
	waits := make(chan bool, 1)
	lazy, err := f.cache.GetOrInitCall(aCtx, "a", srv, &CallRequest{ResultCall: lazyCall}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResultWithValue(t, srv, lazyCall, &cacheTestObject{Value: 1, lazyEval: func(ctx context.Context) error {
			from, attempt := <-leader, CurrentWaitNode(ctx)
			f.cache.callsMu.Lock()
			_, waiting := from.node.waitSet().edges[attempt.node]
			f.cache.callsMu.Unlock()
			waits <- waiting
			return nil
		}}), nil
	})
	assert.NilError(t, err)
	got := f.receive(f.call(aCtx, "a", lead, func(ctx context.Context) (AnyResult, error) {
		leader <- CurrentWaitNode(ctx)
		if err := f.cache.Evaluate(ctx, lazy); err != nil {
			return nil, err
		}
		return f.value(lead, 1), nil
	}), "the call that leads the evaluation")
	assert.NilError(t, got.err)
	select {
	case waiting := <-waits:
		assert.Assert(t, waiting, "the leader's call did not wait on the attempt when the callback started")
	default:
		t.Fatal("the callback did not run")
	}
	f.releaseSessions("a")
}

// A call that waits on itself through a request of its own nested client fails as
// a call that waits on itself through its resolver does. Nothing but the node
// that the request carries says that the request is made under the run it joins,
// and without it the call would wait for itself for ever.
func TestCacheCallThatWaitsOnItselfThroughANestedRequestFails(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xself")
	req := f.callNamed("a", "x")
	got := f.receive(f.call(f.ctx("a"), "a", req, func(ctx context.Context) (AnyResult, error) {
		return f.nested(ctx, "a", req, f.mustNotRun)
	}), "the call")
	assert.Assert(t, errors.Is(got.err, ErrCacheRecursiveCall), "got %v", got.err)
	f.releaseSessions("a")
}

// Two runs of one session that each wait on the other through their nested
// requests are a cycle that no join across sessions can break, so the call that
// closes it fails, as it always did.
func TestCacheCycleThroughTwoRunsOfOneSessionFails(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xsame")
	x, y := f.callNamed("a", "x"), f.callNamed("a", "y")
	got := f.receive(f.call(f.ctx("a"), "a", x, func(ctx context.Context) (AnyResult, error) {
		return f.nested(ctx, "a", y, func(ctx context.Context) (AnyResult, error) {
			return f.nested(ctx, "a", x, f.mustNotRun)
		})
	}), "the call of x")
	assert.Assert(t, errors.Is(got.err, ErrCacheRecursiveCall), "got %v", got.err)
	assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases))
	f.releaseSessions("a")
}

// The node a request carries survives the trip through a context.
func TestWaitNodeRoundTripsThroughAContext(t *testing.T) {
	t.Parallel()

	run := &ongoingCall{}
	ctx := withWaitNode(t.Context(), run)
	node := CurrentWaitNode(ctx)
	assert.Assert(t, !node.IsZero())
	assert.Assert(t, waitNodeOf(ContextWithWaitNode(t.Context(), node)) == waitNode(run), "the context of the request runs the work of the run")
	assert.Assert(t, CurrentWaitNode(t.Context()).IsZero(), "a context that runs no work has no node")
	assert.Assert(t, waitNodeOf(ContextWithWaitNode(ctx, WaitNode{})) == waitNode(run), "no node leaves the context's own as it is")
}

// A node whose work is over, such as the run of a call that started a service,
// records no wait: a request the service makes later, which carries the node,
// holds nothing up that the node's end depended on. A run's work is over when
// its callback returns, whether it succeeded or failed.
func TestCacheRunWhoseWorkEndedRecordsNoWait(t *testing.T) {
	t.Parallel()

	for _, fails := range []bool{false, true} {
		name := "after the call succeeded"
		if fails {
			name = "after the call failed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xended")
			started, later := f.callNamed("a", "started"), f.callNamed("a", "later")
			nodes := make(chan WaitNode, 1)
			got := f.receive(f.call(f.ctx("a"), "a", started, func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				nodes <- CurrentWaitNode(ctx)
				if fails {
					return nil, errors.New("the call failed")
				}
				return f.value(started, 1), nil
			}), "the call that started the service")
			assert.Equal(t, fails, got.err != nil)
			node := <-nodes
			assert.Assert(t, !node.IsZero())

			gate := newCacheTestGate(t)
			request := f.call(ContextWithWaitNode(f.ctx("a"), node), "a", later, f.gated(gate, later, 2, nil))
			gate.awaitStarted(t)
			f.cache.callsMu.Lock()
			recorded := len(node.node.waitSet().edges)
			f.cache.callsMu.Unlock()
			assert.Equal(t, 0, recorded, "the ended run waits on nothing")
			gate.release()
			assert.NilError(t, f.receive(request, "the request of the service").err)
			f.releaseSessions("a")
		})
	}
}

// A run whose callback has returned waits on nothing any more, whatever a
// request it started still waits on, and it is publishing. A request that its
// callback left waiting joins it, as any call does, and gets its result. Here f's
// callback starts a request for g, which is still waiting when f's callback
// returns, and g's callback then calls f, which is publishing.
func TestCacheRunThatEndedItsWorkIsJoinedByARequestItLeftWaiting(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xleft")
	fReq, gReq := f.callNamed("a", "f"), f.callNamed("a", "g")
	gStarted, gGo := make(chan struct{}), newCacheTestGate(t)
	publication := newCacheTestGate(t)
	var holdOnce sync.Once
	f.cache.testBeforePublicationIndex = func(*ongoingCall) {
		holdOnce.Do(func() {
			close(publication.started)
			<-publication.proceed
		})
	}
	gErr := make(chan error, 1)
	gFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		close(gStarted)
		<-gGo.proceed
		res, err := f.nested(ctx, "a", fReq, f.mustNotRun)
		if err != nil {
			return nil, err
		}
		return f.value(gReq, cacheTestShareInt(t, res)+1), nil
	}
	fFn := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		node := CurrentWaitNode(ctx)
		go func() {
			_, err := f.cache.GetOrInitCall(ContextWithWaitNode(f.ctx("a"), node), "a", noopTypeResolver{}, gReq, gFn)
			gErr <- err
		}()
		// The request is made, and waits, before the callback returns.
		<-gStarted
		return f.value(fReq, 1), nil
	}

	aF := f.call(f.ctx("a"), "a", fReq, fFn)
	publication.awaitStarted(t) // f's callback has returned, and f publishes
	gGo.release()               // g's callback calls f
	f.awaitPublishingWaiters(2) // and joins the run, which waits on nothing
	publication.release()

	f1 := f.receive(aF, "f's call")
	assert.NilError(t, f1.err)
	select {
	case err := <-gErr:
		assert.NilError(t, err, "g's call of f failed")
	case <-time.After(10 * time.Second):
		t.Fatal("g's call did not end")
	}
	assert.Equal(t, int32(2), f.callbacks.Load(), "f and g ran once each")
	f.releaseSessions("a")
}

// waitGraphTest builds a wait graph by hand, to test how the engine finds and
// breaks a cycle in it without the timing of real calls.
type waitGraphTest struct {
	t     *testing.T
	cache *Cache
	seq   uint64
}

func newWaitGraphTest(t *testing.T) *waitGraphTest {
	return &waitGraphTest{t: t, cache: &Cache{}}
}

// run is a run that the session started. Its resolver can decline reuse
// (decline), which releases the callers that joined it as the run's own does.
func (g *waitGraphTest) run(session string) *ongoingCall {
	oc := &ongoingCall{producerSession: session, reuseDeclinedCh: make(chan struct{}), persistDecline: &persistDecline{}}
	oc.persistDecline.raise = func() { g.cache.releaseJoinersOfDeclinedReuse(oc) }
	return oc
}

// local makes from wait on to as the call that started the run to does, or as
// work does that waits on a lazy evaluation: a wait that the engine cannot
// release and that nothing else releases.
func (g *waitGraphTest) local(from, to waitNode) {
	from.waitSet().add(to, false, nil)
}

// join is the join of the run target by the work of waiter, as a call of the
// session makes it: checked for a cycle, and recorded if it closes none. It
// returns the waiter if the call is of another session than the run's.
func (g *waitGraphTest) join(waiter waitNode, target *ongoingCall, session string) (*foreignWaiter, error) {
	g.cache.callsMu.Lock()
	defer g.cache.callsMu.Unlock()
	return g.cache.joinRunLocked(withWaitNode(context.Background(), waiter), target, session, &CallRequest{}, requestIdentity{})
}

// decline is the resolver of the run declining reuse, as it does outside
// callsMu.
func (g *waitGraphTest) decline(run *ongoingCall) {
	DeclineReuse(context.WithValue(context.Background(), persistDeclineKey{}, run.persistDecline))
}

// waitsOn is how many nodes the work of from waits on, as the graph records it.
func (g *waitGraphTest) waitsOn(from waitNode) int {
	g.cache.callsMu.Lock()
	defer g.cache.callsMu.Unlock()
	return len(from.waitSet().edges)
}

// foreign makes from wait on to as a call of another session does that joined its
// run, the newest join so far.
func (g *waitGraphTest) foreign(from waitNode, to *ongoingCall) *foreignWaiter {
	g.seq++
	fw := &foreignWaiter{excluded: make(chan struct{}), joinSeq: g.seq}
	from.waitSet().add(to, true, fw)
	to.foreign = append(to.foreign, fw)
	return fw
}

// check is the join of the run target by the work of waiter.
func (g *waitGraphTest) check(waiter waitNode, target *ongoingCall, foreign bool) error {
	g.cache.callsMu.Lock()
	defer g.cache.callsMu.Unlock()
	return g.cache.checkJoinCycleLocked(withWaitNode(context.Background(), waiter), target, foreign)
}

// checkLazy is the wait of the work of waiter on the lazy evaluation attempt.
func (g *waitGraphTest) checkLazy(waiter waitNode, attempt *lazyEvalAttempt) {
	g.cache.callsMu.Lock()
	defer g.cache.callsMu.Unlock()
	g.cache.checkLazyJoinCycleLocked(withWaitNode(context.Background(), waiter), attempt)
}

// The engine breaks a cycle at the newest join across sessions on it, and at no
// other.
func TestWaitGraphBreaksACycleAtTheNewestForeignJoin(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y, z := g.run("a"), g.run("b"), g.run("a")
	older := g.foreign(x, y)
	newer := g.foreign(y, z)
	// z joins x, a run of its own session, which closes the cycle x, y, z.
	assert.NilError(t, g.check(z, x, false))
	assert.Equal(t, "", older.excludedBy, "the older join stays")
	assert.Equal(t, sharedReleaseCycle, newer.excludedBy)
}

// The newest join on the cycle is the one the engine breaks, wherever it is on
// the path.
func TestWaitGraphBreaksTheNewestJoinWhereverItIs(t *testing.T) {
	t.Parallel()

	for newest := range 3 {
		g := newWaitGraphTest(t)
		runs := []*ongoingCall{g.run("a"), g.run("b"), g.run("a"), g.run("b")}
		joins := make([]*foreignWaiter, 3)
		var order []int
		for i := range joins {
			if i != newest {
				order = append(order, i)
			}
		}
		order = append(order, newest)
		for _, i := range order {
			joins[i] = g.foreign(runs[i], runs[i+1])
		}
		// The last run joins the first, which closes the cycle.
		assert.NilError(t, g.check(runs[3], runs[0], false))
		for i, fw := range joins {
			want := ""
			if i == newest {
				want = sharedReleaseCycle
			}
			assert.Equal(t, want, fw.excludedBy, "the newest join is at %d, join %d", newest, i)
		}
	}
}

// An edge holds every wait of one node on another, so breaking it releases every
// foreign waiter on it: through any that stayed, the node would stay blocked on
// the target and the cycle would stay closed.
//
// The join of x on y is newer than the first waiter on y's edge to z, and older
// than the second, so a break that released the newest waiter alone would find
// the join of x the newest one left, and break it too.
func TestWaitGraphBreaksEveryForeignWaiterOnTheEdge(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y, z := g.run("a"), g.run("b"), g.run("a")
	first := g.foreign(y, z)
	outer := g.foreign(x, y)
	second := g.foreign(y, z)
	assert.NilError(t, g.check(z, x, false))
	assert.Equal(t, "", outer.excludedBy)
	assert.Equal(t, sharedReleaseCycle, first.excludedBy)
	assert.Equal(t, sharedReleaseCycle, second.excludedBy)
}

// A join can close several cycles, and the engine breaks every one of them: once
// the join is made, the waiter is reachable from no run that waits.
func TestWaitGraphBreaksEveryCycleAJoinCloses(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y1, y2, z := g.run("a"), g.run("b"), g.run("b"), g.run("a")
	outer1, outer2 := g.foreign(x, y1), g.foreign(x, y2)
	inner1, inner2 := g.foreign(y1, z), g.foreign(y2, z)
	assert.NilError(t, g.check(z, x, false))
	g.cache.callsMu.Lock()
	_, found := waitPathLocked(x, z, (*waitEdge).active)
	g.cache.callsMu.Unlock()
	assert.Assert(t, !found, "a cycle is left")
	assert.Equal(t, "", outer1.excludedBy)
	assert.Equal(t, "", outer2.excludedBy)
	assert.Equal(t, sharedReleaseCycle, inner1.excludedBy)
	assert.Equal(t, sharedReleaseCycle, inner2.excludedBy)
}

// A join that the engine released for a cycle is not on the graph any more, even
// though its waiter has not left yet: another check finds no cycle, so it breaks
// nothing else.
func TestWaitGraphDoesNotBreakABrokenEdgeAgain(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y, z := g.run("a"), g.run("b"), g.run("a")
	outer := g.foreign(x, y)
	inner := g.foreign(y, z)
	assert.NilError(t, g.check(z, x, false))
	assert.Equal(t, sharedReleaseCycle, inner.excludedBy)
	assert.NilError(t, g.check(z, x, false))
	assert.Equal(t, "", outer.excludedBy, "the join that was not on a cycle stays")
}

// A cycle that no join across sessions can end fails the call that closes it,
// and the engine releases nobody for it, though another path from the same run
// has a join across sessions on it.
func TestWaitGraphFailsAnUnbreakableCycleBeforeReleasingAnyone(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, w, y := g.run("a"), g.run("a"), g.run("b")
	// The path that nothing can break is the longer one, so the engine, which
	// searches the shortest path first, would reach a join to break before it
	// saw that the cycle stays.
	mid1, mid2 := g.run("a"), g.run("a")
	g.local(x, mid1)
	g.local(mid1, mid2)
	g.local(mid2, w)
	side1, side2 := g.foreign(x, y), g.foreign(y, w)
	err := g.check(w, x, false)
	assert.Assert(t, errors.Is(err, ErrCacheRecursiveCall), "got %v", err)
	assert.Equal(t, "", side1.excludedBy)
	assert.Equal(t, "", side2.excludedBy)
}

// The work of a run that joins the run itself waits on itself.
func TestWaitGraphFailsAJoinOfTheRunItsWorkIs(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x := g.run("a")
	err := g.check(x, x, false)
	assert.Assert(t, errors.Is(err, ErrCacheRecursiveCall), "got %v", err)
}

// A join across sessions that would close a cycle is refused whole, whatever the
// cycle holds: the caller runs its call itself, and nobody is released.
func TestWaitGraphRefusesAForeignJoinThatClosesACycle(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y, z := g.run("a"), g.run("b"), g.run("a")
	outer := g.foreign(x, y)
	inner := g.foreign(y, z)
	// B's work, in y, joins the run of A's x.
	err := g.check(y, x, true)
	assert.Assert(t, errors.Is(err, errRunOwnCall), "got %v", err)
	assert.Equal(t, uint64(1), g.cache.SharedCallStats().CycleRefusals)
	assert.Equal(t, "", outer.excludedBy)
	assert.Equal(t, "", inner.excludedBy)
	// A join across sessions that closes no cycle goes on.
	assert.NilError(t, g.check(g.run("c"), x, true))
	assert.Equal(t, uint64(1), g.cache.SharedCallStats().CycleRefusals)
}

// A wait on a lazy evaluation is never refused. It breaks the joins across
// sessions of the cycle it closes, and when the cycle has none to break, the wait
// goes on as it always did.
func TestWaitGraphLazyWaitBreaksOnlyWhatCanBeBroken(t *testing.T) {
	t.Parallel()

	t.Run("breaks a join across sessions", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, y, attempt := g.run("a"), g.run("b"), &lazyEvalAttempt{}
		// x waits on the attempt, whose callback joins y, which waits on x.
		g.local(x, attempt)
		fw := g.foreign(attempt, y)
		g.local(y, x)
		g.checkLazy(x, attempt)
		assert.Equal(t, sharedReleaseCycle, fw.excludedBy)
	})

	t.Run("leaves a cycle that nothing breaks", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, y, attempt := g.run("a"), g.run("b"), &lazyEvalAttempt{}
		g.local(x, attempt)
		fw := g.foreign(attempt, y)
		g.local(y, x)
		// The callback waits on x too, in a way that nothing releases, through a
		// longer path than the one with the join across sessions on it.
		mid1, mid2 := g.run("a"), g.run("a")
		g.local(attempt, mid1)
		g.local(mid1, mid2)
		g.local(mid2, x)
		g.checkLazy(x, attempt)
		assert.Equal(t, "", fw.excludedBy)
	})
}

// A node whose work is over records no wait, and a join from it closes no cycle,
// whatever waits on it still: a service that a run started makes its requests
// under the run's node after the run has ended.
func TestWaitGraphIgnoresANodeWhoseWorkIsOver(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	ended, target := g.run("a"), g.run("a")
	g.cache.callsMu.Lock()
	ended.workEnded = true
	addWaitLocked(withWaitNode(context.Background(), ended), target, false, nil)
	recorded := len(ended.waits.edges)
	g.cache.callsMu.Unlock()
	assert.Equal(t, 0, recorded)

	waiter := g.run("a")
	g.local(waiter, ended)
	g.local(target, waiter)
	assert.NilError(t, g.check(ended, target, false))

	// A lazy evaluation that has returned records none either, and neither does
	// the wait of a node on a lazy evaluation after the node's work is over.
	finished := &lazyEvalAttempt{}
	g.cache.callsMu.Lock()
	finished.ended = true
	addWaitLocked(withWaitNode(context.Background(), finished), target, false, nil)
	recorded = len(finished.waits.edges)
	g.cache.callsMu.Unlock()
	assert.Equal(t, 0, recorded)

	endWait := g.cache.beginLazyWait(withWaitNode(context.Background(), ended), &lazyEvalAttempt{})
	g.cache.callsMu.Lock()
	recorded = len(ended.waits.edges)
	g.cache.callsMu.Unlock()
	endWait()
	assert.Equal(t, 0, recorded)
}

// A node whose work is over waits on nothing, so the search for a cycle follows
// none of its edges, though a wait recorded before its end still lasts: a run
// that is publishing is joined by the request it left waiting, and no join is
// refused, released or failed for a cycle through it.
func TestWaitGraphFollowsNoWaitOfANodeWhoseWorkIsOver(t *testing.T) {
	t.Parallel()

	end := func(g *waitGraphTest, nodes ...*ongoingCall) {
		g.cache.callsMu.Lock()
		defer g.cache.callsMu.Unlock()
		for _, node := range nodes {
			node.workEnded = true
		}
	}

	t.Run("a join of the ended run by the request it waits on", func(t *testing.T) {
		g := newWaitGraphTest(t)
		r, req := g.run("a"), g.run("a")
		g.local(r, req)
		end(g, r)
		assert.NilError(t, g.check(req, r, false))
	})

	t.Run("a join across sessions of the ended run", func(t *testing.T) {
		g := newWaitGraphTest(t)
		r, req := g.run("a"), g.run("b")
		fw := g.foreign(r, req)
		end(g, r)
		assert.NilError(t, g.check(req, r, true))
		assert.Equal(t, uint64(0), g.cache.SharedCallStats().CycleRefusals)
		assert.Equal(t, "", fw.excludedBy)
	})

	t.Run("a join through an ended run", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, mid, z := g.run("a"), g.run("b"), g.run("a")
		outer, inner := g.foreign(x, mid), g.foreign(mid, z)
		end(g, mid)
		assert.NilError(t, g.check(z, x, false))
		assert.Equal(t, "", outer.excludedBy)
		assert.Equal(t, "", inner.excludedBy)
	})

	t.Run("a lazy wait on an evaluation that waits on an ended run", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, y, attempt := g.run("a"), g.run("b"), &lazyEvalAttempt{}
		g.local(x, attempt)
		fw := g.foreign(attempt, y)
		g.local(y, x)
		end(g, y)
		g.checkLazy(x, attempt)
		assert.Equal(t, "", fw.excludedBy)
	})

	t.Run("a search that starts at an ended node", func(t *testing.T) {
		g := newWaitGraphTest(t)
		from, to := g.run("a"), g.run("a")
		g.local(from, to)
		end(g, from)
		g.cache.callsMu.Lock()
		_, found := waitPathLocked(from, to, (*waitEdge).active)
		g.cache.callsMu.Unlock()
		assert.Assert(t, !found)
	})
}

// An edge holds one count for every wait on it, and ends with the last.
func TestWaitGraphEdgeEndsWithItsLastWait(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	from, to := g.run("a"), g.run("b")
	ctx := withWaitNode(context.Background(), from)
	g.local(from, to)
	from.waitSet().add(to, true, nil)
	fw := g.foreign(from, to)
	g.local(from, to)
	edges := func() int { return g.waitsOn(from) }
	g.cache.removeWait(ctx, to, false, nil)
	assert.Equal(t, 1, edges())
	g.cache.removeWait(ctx, to, true, fw)
	assert.Equal(t, 1, edges())
	g.cache.removeWait(ctx, to, true, nil)
	assert.Equal(t, 1, edges())
	g.cache.removeWait(ctx, to, false, nil)
	assert.Equal(t, 0, edges())
}

// A run whose resolver declines reuse releases the callers of its own session
// that joined it, so their waits on it count for nothing from then, though each
// stays recorded until its caller has unwound. The run's work can then call what
// the joiner runs, which the engine does not refuse as a cycle: the joiner makes
// its call itself and waits on nothing.
func TestWaitGraphDeclinedRunIgnoresTheWaitsOfTheCallersItReleased(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y := g.run("a"), g.run("a")
	// x's nested request joins the run of y, and y's work calls x's run.
	_, err := g.join(x, y, "a")
	assert.NilError(t, err)
	assert.ErrorIs(t, g.check(y, x, false), ErrCacheRecursiveCall, "the join closes a cycle until y declines")

	g.decline(y)
	assert.Equal(t, 1, g.waitsOn(x), "the wait is recorded until its caller has unwound")
	assert.NilError(t, g.check(y, x, false))
	_, err = g.join(y, x, "a")
	assert.NilError(t, err)

	g.cache.removeWait(withWaitNode(context.Background(), x), y, true, nil)
	assert.Equal(t, 0, g.waitsOn(x), "the wait of the joiner ends with it")
	assert.Equal(t, 1, g.waitsOn(y))
}

// The call that started a run waits on it whatever the run declines: only the
// callers that joined the run are released.
func TestWaitGraphDeclinedRunStillWaitsOnTheCallThatStartedIt(t *testing.T) {
	t.Parallel()

	t.Run("the creator", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, y := g.run("a"), g.run("a")
		g.local(x, y)
		g.decline(y)
		assert.ErrorIs(t, g.check(y, x, false), ErrCacheRecursiveCall)
	})

	t.Run("the creator that joined the run too", func(t *testing.T) {
		g := newWaitGraphTest(t)
		x, y := g.run("a"), g.run("a")
		ctx := withWaitNode(context.Background(), x)
		g.local(x, y)
		_, err := g.join(x, y, "a")
		assert.NilError(t, err)
		g.decline(y)
		assert.ErrorIs(t, g.check(y, x, false), ErrCacheRecursiveCall)

		// The joiner unwinds. The creator still waits, and its wait is the one that
		// ends the edge.
		g.cache.removeWait(ctx, y, true, nil)
		assert.Equal(t, 1, g.waitsOn(x))
		assert.ErrorIs(t, g.check(y, x, false), ErrCacheRecursiveCall)
		g.cache.removeWait(ctx, y, false, nil)
		assert.Equal(t, 0, g.waitsOn(x))
		assert.NilError(t, g.check(y, x, false))
	})
}

// A foreign waiter that the decline released waits on nothing that the run does:
// it refuses no join, no cycle is broken at it, and nothing excludes it, which
// would close its excluded channel beside the one the decline woke it through
// and could change which retry it makes.
func TestWaitGraphDeclinedRunCountsNoForeignWaiterItReleased(t *testing.T) {
	t.Parallel()

	g := newWaitGraphTest(t)
	x, y := g.run("b"), g.run("a")
	// x, of another session, joins the run of y, and y's work then calls x's run.
	fw, err := g.join(x, y, "b")
	assert.NilError(t, err)
	assert.Assert(t, fw != nil)
	assert.ErrorIs(t, g.check(y, x, true), errRunOwnCall, "the join closes a cycle until y declines")
	assert.Equal(t, uint64(1), g.cache.SharedCallStats().CycleRefusals)

	g.decline(y)
	notExcluded := func() {
		t.Helper()
		assert.Equal(t, "", fw.excludedBy)
		select {
		case <-fw.excluded:
			t.Fatal("the released waiter was excluded as well")
		default:
		}
	}
	assert.NilError(t, g.check(y, x, true), "no join is refused for a waiter that is released")
	assert.Equal(t, uint64(1), g.cache.SharedCallStats().CycleRefusals)
	notExcluded()
	assert.NilError(t, g.check(y, x, false), "no cycle is broken at a waiter that is released")
	notExcluded()
	g.cache.callsMu.Lock()
	excludeForeignLocked(fw, sharedReleaseBorrowed)
	g.cache.callsMu.Unlock()
	notExcluded()

	// The run does not decide for it, or claim for it, either.
	assert.Assert(t, !g.cache.foreignWaiterStillWaiting(fw))
	assert.Assert(t, !fw.deciding)

	g.cache.removeWait(withWaitNode(context.Background(), x), y, true, fw)
	assert.Equal(t, 0, g.waitsOn(x))
}

// A call that started a run and ran into its own decline still fails a cycle
// through the run's creator: its creator waits on it as the run's work waits on
// its creator's. The call that started the run is not one that joined it, so the
// decline releases nobody there, and the cycle is one that nothing ends.
func TestCacheDeclinedRunFailsACycleThroughTheCallThatStartedIt(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdeclined")
	x, y := f.callNamed("a", "x"), f.callNamed("a", "y")
	got := f.receive(f.call(f.ctx("a"), "a", x, func(ctx context.Context) (AnyResult, error) {
		return f.nested(ctx, "a", y, func(ctx context.Context) (AnyResult, error) {
			DeclineReuse(ctx)
			return f.nested(ctx, "a", x, f.mustNotRun)
		})
	}), "the call of x")
	assert.Assert(t, errors.Is(got.err, ErrCacheRecursiveCall), "got %v", got.err)
	f.releaseSessions("a")
}

// The wait of a call on a run leaves the graph when it ends, whether the call
// started the run or joined it: the call removes it as the kind it was recorded
// as (wait), so no wait of a call that has returned is left to be counted.
func TestCacheWaitOnARunLeavesTheGraphWhenItEnds(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xleaves")
	gate := newCacheTestGate(t)
	x, y, z := f.callNamed("a", "x"), f.callNamed("a", "y"), f.callNamed("a", "z")
	waitsOf := func(node WaitNode) int {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		return len(node.node.waitSet().edges)
	}
	yDone := f.call(f.ctx("a"), "a", y, f.gated(gate, y, 7, nil))
	gate.awaitStarted(t)

	nodes := make(chan WaitNode, 1)
	var afterJoin, afterStart int
	xDone := f.call(f.ctx("a"), "a", x, func(ctx context.Context) (AnyResult, error) {
		nodes <- CurrentWaitNode(ctx)
		// A nested request that joins the run of y, then one that starts a run of z.
		if _, err := f.nested(ctx, "a", f.callNamed("a", "y"), f.mustNotRun); err != nil {
			return nil, err
		}
		afterJoin = waitsOf(CurrentWaitNode(ctx))
		if _, err := f.nested(ctx, "a", z, f.immediate(z, 1)); err != nil {
			return nil, err
		}
		afterStart = waitsOf(CurrentWaitNode(ctx))
		return f.value(x, 1), nil
	})
	var node WaitNode
	select {
	case node = <-nodes:
	case got := <-xDone:
		t.Fatalf("the call of x ended before its callback ran: %v", got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the callback of x to run")
	}
	require.Eventually(t, func() bool { return waitsOf(node) == 1 }, 5*time.Second, time.Millisecond, "the call of x did not join the run of y")
	gate.release()
	assert.NilError(t, f.receive(xDone, "the call of x").err)
	assert.NilError(t, f.receive(yDone, "the call of y").err)
	assert.Equal(t, 0, afterJoin, "the wait on the run it joined stayed in the graph")
	assert.Equal(t, 0, afterStart, "the wait on the run it started stayed in the graph")
	f.releaseSessions("a")
}
