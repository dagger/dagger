package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// cacheTestShare drives calls of several sessions that may share one run. Each
// call is keyed to its session and allows cross-session joins, as a call of
// the engine will, so the cache decides who joins whom.
type cacheTestShare struct {
	t     *testing.T
	cache *Cache
	frame *ResultCall

	// callbacks counts the callbacks that ran, and valueReleases the values
	// that the cache released.
	callbacks     atomic.Int32
	valueReleases atomic.Int32
}

func newCacheTestShare(t *testing.T, name string) *cacheTestShare {
	t.Helper()
	cache, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	return &cacheTestShare{t: t, cache: cache, frame: cacheTestIntCall(name)}
}

func (f *cacheTestShare) ctx(session string) context.Context {
	return ContextWithCache(cacheTestSessionContext(f.t.Context(), session), f.cache)
}

// request is the request of the shared call from the session.
func (f *cacheTestShare) request(session string) *CallRequest {
	return &CallRequest{ResultCall: f.frame.clone(), ConcurrencyKey: session, CrossSessionJoin: true}
}

// call makes the shared call from the session and reports its end.
func (f *cacheTestShare) call(ctx context.Context, session string, req *CallRequest, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
	out := make(chan cacheTestCallOutcome, 1)
	go func() {
		res, err := f.cache.GetOrInitCall(ctx, session, noopTypeResolver{}, req, fn)
		out <- cacheTestCallOutcome{res: res, err: err}
	}()
	return out
}

func (f *cacheTestShare) receive(out <-chan cacheTestCallOutcome, what string) cacheTestCallOutcome {
	f.t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(10 * time.Second):
		f.t.Fatalf("timed out waiting for %s", what)
		return cacheTestCallOutcome{}
	}
}

// value returns the value of a call: the result of the request's own call,
// which counts its own release.
func (f *cacheTestShare) value(req *CallRequest, v int) AnyResult {
	return cacheTestIntResultWithOnRelease(req.ResultCall, v, func(context.Context) error {
		f.valueReleases.Add(1)
		return nil
	})
}

// immediate is a callback that answers the request with v at once.
func (f *cacheTestShare) immediate(req *CallRequest, v int) func(context.Context) (AnyResult, error) {
	return func(context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		return f.value(req, v), nil
	}
}

// cacheTestGate is a callback that parks until the test lets it return.
type cacheTestGate struct {
	started chan struct{}
	proceed chan struct{}
	once    sync.Once
	let     sync.Once
}

func newCacheTestGate(t *testing.T) *cacheTestGate {
	g := &cacheTestGate{started: make(chan struct{}), proceed: make(chan struct{})}
	t.Cleanup(g.release)
	return g
}

func (g *cacheTestGate) release() { g.let.Do(func() { close(g.proceed) }) }

func (g *cacheTestGate) awaitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a callback to start")
	}
}

// gated is a callback that parks at the gate and then answers the request with
// v, or fails with err.
func (f *cacheTestShare) gated(g *cacheTestGate, req *CallRequest, v int, err error) func(context.Context) (AnyResult, error) {
	return func(context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		g.once.Do(func() { close(g.started) })
		<-g.proceed
		if err != nil {
			return nil, err
		}
		return f.value(req, v), nil
	}
}

// cacheTestWaitSessionRelease waits for the session's release to finish, and
// fails the test when it does not within a bound, instead of leaving the test to
// the package's timeout when an operation of the session never ends.
func cacheTestWaitSessionRelease(t *testing.T, cache *Cache, session string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	assert.NilError(t, cache.WaitSessionRelease(ctx, session), "the release of session %q did not finish", session)
}

// cacheTestShareInt returns the number a call of the fixture answered with.
func cacheTestShareInt(t *testing.T, res AnyResult) int {
	t.Helper()
	v, ok := UnwrapAs[cacheTestOnReleaseInt](res)
	assert.Assert(t, ok, "expected a result of the fixture's value, got %T", res)
	return int(v.Int)
}

func (f *cacheTestShare) mustNotRun(context.Context) (AnyResult, error) {
	f.t.Error("the callback of a call that joins a run must not run")
	return nil, errors.New("the callback ran")
}

// run is the run that the session started under its own concurrency key, if it
// is still going.
func (f *cacheTestShare) run(session string) *ongoingCall {
	f.cache.callsMu.Lock()
	defer f.cache.callsMu.Unlock()
	for keys, oc := range f.cache.ongoingCalls {
		if keys.concurrencyKey == session && keys.session == "" && oc.producerSession == session {
			return oc
		}
	}
	return nil
}

// awaitForeign waits until n callers of other sessions wait on the run that the
// session started.
func (f *cacheTestShare) awaitForeign(session string, n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		oc := f.run(session)
		return oc != nil && int(oc.foreignActive.Load()) >= n
	}, 5*time.Second, time.Millisecond, "%d foreign waiters did not join %s's run", n, session)
}

func (f *cacheTestShare) sharedRuns() (recipes, terms int) {
	f.cache.callsMu.Lock()
	defer f.cache.callsMu.Unlock()
	return len(f.cache.sharedRunsByRecipe), len(f.cache.sharedRunsByTerm)
}

func (f *cacheTestShare) entries() int {
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	return len(f.cache.resultsByID)
}

func (f *cacheTestShare) releaseSessions(sessions ...string) {
	f.t.Helper()
	for _, session := range sessions {
		assert.NilError(f.t, f.cache.ReleaseSession(f.ctx(session), session))
	}
	require.Eventually(f.t, func() bool { return f.entries() == 0 }, 5*time.Second, time.Millisecond, "entries remain after every session is released")
}

// A call that misses the cache while another session runs the same call waits
// for that run and is served its result. The call runs once, and the result is
// the joiner's as much as the producer's.
func TestCacheCrossSessionCallJoinsARunOfAnotherSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xjoin")
	gate := newCacheTestGate(t)
	aReq, bReq := f.request("a"), f.request("b")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	recipes, _ := f.sharedRuns()
	assert.Equal(t, 1, recipes, "the run takes joins while it runs")
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestShareInt(t, a.res))
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Assert(t, !b.res.HitCache(), "the joiner waited for the run: its result is not a hit")
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult(), "both sessions hold the one result")

	recipes, terms := f.sharedRuns()
	assert.Equal(t, 0, recipes+terms, "a run that ended takes no joins")
	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Joins)
	assert.Equal(t, 0, len(stats.Releases))

	// The joiner's session holds the result without the producer's.
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("a"), "a"))
	cacheTestWaitSessionRelease(t, f.cache, "a")
	again, err := f.cache.GetOrInitCall(f.ctx("b"), "b", noopTypeResolver{}, f.request("b"), f.mustNotRun)
	assert.NilError(t, err)
	assert.Equal(t, 7, cacheTestShareInt(t, again))
	f.releaseSessions("b")
	assert.Equal(t, int32(1), f.valueReleases.Load(), "the result is released once")
}

// A call joins a run only if both calls allow it and are keyed to their own
// session: no other key says that the sessions may share the call.
func TestCacheCrossSessionCallsThatDoNotAllowItStayIsolated(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		producer func(*CallRequest)
		joiner   func(*CallRequest)
	}{
		{
			name:     "the producer does not allow it",
			producer: func(req *CallRequest) { req.CrossSessionJoin = false },
			joiner:   func(*CallRequest) {},
		},
		{
			name:     "the joiner does not allow it",
			producer: func(*CallRequest) {},
			joiner:   func(req *CallRequest) { req.CrossSessionJoin = false },
		},
		{
			name:     "the producer's key is not its session",
			producer: func(req *CallRequest) { req.ConcurrencyKey = "custom-key" },
			joiner:   func(*CallRequest) {},
		},
		{
			name:     "the joiner's key is not its session",
			producer: func(*CallRequest) {},
			joiner:   func(req *CallRequest) { req.ConcurrencyKey = "custom-key" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xisolated")
			gate := newCacheTestGate(t)
			aReq, bReq := f.request("a"), f.request("b")
			tc.producer(aReq)
			tc.joiner(bReq)

			aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
			gate.awaitStarted(t)
			// The call of the other session runs at once, without waiting for the
			// producer's, which is still parked.
			bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
			b := f.receive(bDone, "the call of the other session, which must not wait for the parked run")
			assert.NilError(t, b.err)
			assert.Equal(t, 2, cacheTestShareInt(t, b.res))
			gate.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			assert.Equal(t, int32(2), f.callbacks.Load(), "each session ran the call")
			assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins)
			f.releaseSessions("a", "b")
		})
	}
}

// receiverOf publishes, in the session, a result with the content digest, which
// the calls on it take as an input. Results with the same content digest are in
// one equivalence class, whatever their recipes.
func (f *cacheTestShare) receiverOf(session, content string, extras ...call.ExtraDigest) AnyResult {
	f.t.Helper()
	extras = append(extras, call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString(content)})
	res, err := f.cache.GetOrInitCall(f.ctx(session), session, noopTypeResolver{},
		&CallRequest{ResultCall: cacheTestIntCall(f.frame.Field + "-receiver-request-" + session)},
		ValueFunc(cacheTestIntResult(cacheTestIntCall(f.frame.Field+"-receiver-response-"+session, extras...), 1)))
	assert.NilError(f.t, err)
	return res
}

// requestOn is the request of the shared call from the session, on the receiver.
func (f *cacheTestShare) requestOn(session string, receiver AnyResult, extras ...call.ExtraDigest) *CallRequest {
	frame := cacheTestIntCall(f.frame.Field, extras...)
	frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
	return &CallRequest{ResultCall: frame, ConcurrencyKey: session, CrossSessionJoin: true}
}

// A call whose recipe differs from a run's but whose term is the same joins
// the run: a cache hit finds such a call by its term too.
func TestCacheCrossSessionCallJoinsARunByItsTerm(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xterm")
	aReq := f.requestOn("a", f.receiverOf("a", "xterm-content"))
	bReq := f.requestOn("b", f.receiverOf("b", "xterm-content"))
	aRecipe, err := aReq.deriveRecipeDigest(f.cache)
	assert.NilError(t, err)
	bRecipe, err := bReq.deriveRecipeDigest(f.cache)
	assert.NilError(t, err)
	assert.Assert(t, aRecipe != bRecipe, "the two calls have different recipes")

	gate := newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	_, terms := f.sharedRuns()
	assert.Equal(t, 1, terms, "the run is findable by its term")
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	require.Eventually(t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for _, oc := range f.cache.sharedRunsByTerm {
			return oc.foreignActive.Load() == 1
		}
		return false
	}, 5*time.Second, time.Millisecond, "the second call joined the run by its term")
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult())
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	f.releaseSessions("a", "b")
}

// A run found by a term that no longer stands for its inputs is not joined: the
// cache reuses the number of a freed equivalence class for a new one, so a term
// stored when the run started can later stand for unrelated inputs.
func TestCacheCrossSessionCallDeclinesARunWhoseTermChanged(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xstale")
	// The two calls' inputs are in different classes: no term of the one is the
	// other's.
	aReq := f.requestOn("a", f.receiverOf("a", "xstale-content-a"))
	bReq := f.requestOn("b", f.receiverOf("b", "xstale-content-b"))

	gate := newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)

	// The run's index holds, under the joiner's term, as if the number of a freed
	// class had been taken by the joiner's inputs.
	bProbe := f.cache.probeSharedRun(f.ctx("b"), bReq, requestIdentityOf(t, f.cache, bReq))
	assert.Assert(t, bProbe.term != "")
	f.cache.callsMu.Lock()
	for _, oc := range f.cache.sharedRunsByRecipe {
		f.cache.sharedRunsByTerm[bProbe.term] = oc
	}
	f.cache.callsMu.Unlock()

	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	b := f.receive(bDone, "the call that must not join the run, which is still parked")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins)
	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	f.releaseSessions("a", "b")
}

// requestIdentityOf derives what a lookup derives from the request.
func requestIdentityOf(t *testing.T, c *Cache, req *CallRequest) requestIdentity {
	t.Helper()
	recipe, err := req.deriveRecipeDigest(c)
	assert.NilError(t, err)
	self, refs, err := req.selfDigestAndInputRefs(c)
	assert.NilError(t, err)
	inputs := make([]digest.Digest, 0, len(refs))
	for _, ref := range refs {
		dig, err := ref.inputDigest(c)
		assert.NilError(t, err)
		inputs = append(inputs, dig)
	}
	return requestIdentity{recipe: recipe, self: self, inputs: inputs, inputRefs: refs}
}

// A call whose session lacks a session resource that a run's input needs does
// not join the run: it could not use the run's result, so it runs its call at
// once. A call of a session that holds the resource joins.
func TestCacheCrossSessionCallDoesNotJoinARunWhoseInputItCannotUse(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xhandle")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_INPUT")
	aCtx, cCtx := f.ctx("a"), f.ctx("c")
	assert.NilError(t, f.cache.BindSessionResource(aCtx, "a", "a-client", handle, "a"))
	assert.NilError(t, f.cache.BindSessionResource(cCtx, "c", "c-client", handle, "c"))
	leaf, err := cacheTestSessionResourceLeaf(aCtx, handle)
	assert.NilError(t, err)
	input, err := f.cache.AttachResult(aCtx, "a", srv, leaf)
	assert.NilError(t, err)
	// Session c holds the handle too, so it can use the input.
	_, err = f.cache.AttachResult(cCtx, "c", srv, input)
	assert.NilError(t, err)

	aReq, bReq, cReq := f.requestOn("a", input), f.requestOn("b", input), f.requestOn("c", input)
	gate := newCacheTestGate(t)
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)

	// Session c joins the run.
	cDone := f.call(cCtx, "c", cReq, f.mustNotRun)
	f.awaitForeign("a", 1)

	// Session b holds no such handle: it runs its call at once.
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	b := f.receive(bDone, "the call of the session without the handle, which must not wait for the parked run")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins, "only session c joined")

	gate.release()
	a, c := f.receive(aDone, "the producer's call"), f.receive(cDone, "the call of the session with the handle")
	assert.NilError(t, a.err)
	assert.NilError(t, c.err)
	assert.Equal(t, a.res.cacheSharedResult(), c.res.cacheSharedResult())
	assert.Equal(t, int32(2), f.callbacks.Load())
	f.releaseSessions("a", "b", "c")
}

// A term join is declined when the joiner's own lookup would stop earlier, at
// an entry under one of its extra digests that it cannot use: a cache hit would
// not reach the run's entry either.
func TestCacheCrossSessionCallDoesNotJoinByTermWhenItsDigestsHaveAnEntry(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdigest")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_DIGEST")
	extra := call.ExtraDigest{Label: "xdigest-test", Digest: digest.FromString("xdigest-extra")}

	// Session c holds an entry under the extra digest that requires a handle
	// session b lacks.
	cCtx := f.ctx("c")
	assert.NilError(t, f.cache.BindSessionResource(cCtx, "c", "c-client", handle, "c"))
	_, err := f.cache.GetOrInitCall(cCtx, "c", srv, &CallRequest{ResultCall: cacheTestIntCall("xdigest-c-request")},
		func(ctx context.Context) (AnyResult, error) {
			leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
			if err != nil {
				return nil, err
			}
			attached, err := f.cache.AttachResult(ctx, "c", srv, leaf)
			if err != nil {
				return nil, err
			}
			if err := RequireSessionResourcesOf(ctx, attached); err != nil {
				return nil, err
			}
			return cacheTestIntResult(cacheTestIntCall("xdigest-c-response", extra), 3), nil
		})
	assert.NilError(t, err)

	aReq := f.requestOn("a", f.receiverOf("a", "xdigest-content"))
	bReq := f.requestOn("b", f.receiverOf("b", "xdigest-content"), extra)
	gate := newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	b := f.receive(bDone, "the call that must not join the run by its term")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins)
	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	f.releaseSessions("a", "b", "c")
}

// A run's resolver can borrow session resources that the producer's session
// holds, which its result then requires. A call of a session without them does
// not join a run that borrowed them already, and is released at the run's end
// from a run that borrowed them after it joined: the cache has nothing for it,
// so it runs its call itself.
func TestCacheCrossSessionCallRunsItsOwnWhenTheRunResultNeedsAHandleItLacks(t *testing.T) {
	t.Parallel()

	for _, borrowFirst := range []bool{false, true} {
		name := "learned after the join"
		if borrowFirst {
			name = "learned before the join"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xborrow")
			srv := cacheTestServer(t)
			handle := cacheTestVolatileSessionResourceHandle("XJOIN_BORROW")
			aCtx := f.ctx("a")
			assert.NilError(t, f.cache.BindSessionResource(aCtx, "a", "a-client", handle, "a"))
			aReq, bReq := f.request("a"), f.request("b")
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
				close(borrowed)
				<-gate.proceed
				return f.value(aReq, 1), nil
			}
			aDone := f.call(aCtx, "a", aReq, produce)
			gate.awaitStarted(t)

			if borrowFirst {
				close(borrowNow)
				<-borrowed
				// The producer's resolver already borrowed the handle, which session
				// b lacks: its call runs at once.
				bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
				b := f.receive(bDone, "the call that must not join the run")
				assert.NilError(t, b.err)
				assert.Equal(t, 2, cacheTestShareInt(t, b.res))
				gate.release()
				assert.NilError(t, f.receive(aDone, "the producer's call").err)
				assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins)
			} else {
				bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
				f.awaitForeign("a", 1)
				close(borrowNow)
				<-borrowed
				gate.release()
				b := f.receive(bDone, "the released call")
				assert.NilError(t, b.err)
				assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released call ran itself")
				assert.NilError(t, f.receive(aDone, "the producer's call").err)
				stats := f.cache.SharedCallStats()
				assert.Equal(t, uint64(1), stats.Joins)
				assert.Equal(t, uint64(1), stats.Releases[sharedReleaseNotUsable])
			}
			assert.Equal(t, int32(2), f.callbacks.Load())
			f.releaseSessions("a", "b")
		})
	}
}

// The run's failure is never passed on to a foreign waiter: it runs the call
// itself and returns its own outcome.
func TestCacheCrossSessionRunFailureDoesNotReachAForeignWaiter(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xfail")
	gate := newCacheTestGate(t)
	failure := errors.New("the producer's run failed")
	aReq, bReq := f.request("a"), f.request("b")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 0, failure))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	gate.release()

	a := f.receive(aDone, "the producer's call")
	assert.ErrorIs(t, a.err, failure)
	b := f.receive(bDone, "the foreign waiter's call")
	assert.NilError(t, b.err, "the run's failure is not the waiter's outcome")
	assert.Equal(t, 2, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(2), f.callbacks.Load(), "the producer's, and the waiter's own")

	stats := f.cache.SharedCallStats()
	assert.Equal(t, uint64(1), stats.Releases[sharedReleaseRunFailed])
	assert.Assert(t, stats.ReleaseWait > 0)
	f.releaseSessions("a", "b")
}

// A call of a third session that arrives after a run's callback failed, while
// the failed run's waiters have not yet left, does not join the failed run: it
// makes the call itself, and the foreign waiter then has what it made.
func TestCacheCrossSessionCallAfterAFailedRunDoesNotJoinIt(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xthird")
	gate := newCacheTestGate(t)
	failure := errors.New("the producer's run failed")
	aReq, bReq, cReq := f.request("a"), f.request("b"), f.request("c")

	var hookRan atomic.Bool
	var recipesAtFailure atomic.Int32
	f.cache.testAfterCallbackWaiterCheck = func() {
		// Every run reaches this hook; the third session's own reaches it too.
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		// The callback has failed, and its waiters have not yet left.
		recipes, _ := f.sharedRuns()
		recipesAtFailure.Store(int32(recipes))
		select {
		case got := <-f.call(f.ctx("c"), "c", cReq, f.immediate(cReq, 3)):
			assert.Check(t, got.err)
		case <-time.After(10 * time.Second):
			t.Error("the third session's call waited on the failed run")
		}
	}
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 0, failure))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	gate.release()

	assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)
	b := f.receive(bDone, "the foreign waiter's call")
	assert.NilError(t, b.err)
	assert.Equal(t, int32(0), recipesAtFailure.Load(), "a failed run takes no more joins")
	assert.Equal(t, 3, cacheTestShareInt(t, b.res), "the foreign waiter decides again, and the third session's result is a hit")
	assert.Assert(t, b.res.HitCache())
	assert.Equal(t, int32(2), f.callbacks.Load(), "the producer's, and the third session's")
	f.releaseSessions("a", "b", "c")
}

// A foreign waiter that runs its call itself runs it in a run of its own
// session, which a later caller of that session joins, and which no other
// session does: it is already a second attempt.
func TestCacheCrossSessionOwnRunIsJoinedByItsSessionOnly(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xown")
	producer, own := newCacheTestGate(t), newCacheTestGate(t)
	failure := errors.New("the producer's run failed")
	aReq, bReq, b2Req, cReq := f.request("a"), f.request("b"), f.request("b"), f.request("c")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(producer, aReq, 0, failure))
	producer.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.gated(own, bReq, 2, nil))
	f.awaitForeign("a", 1)
	producer.release()
	assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)
	own.awaitStarted(t)

	// The waiter's own run is not in the indexes that other sessions search.
	recipes, terms := f.sharedRuns()
	assert.Equal(t, 0, recipes+terms)

	// Another call of the waiter's session joins its own run.
	b2Done := f.call(f.ctx("b"), "b", b2Req, f.mustNotRun)
	require.Eventually(t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for keys, oc := range f.cache.ongoingCalls {
			if keys.session == "b" {
				return oc.waiters == 2
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "the waiter's session joined its own run")

	// A call of a third session starts a run of its own.
	cDone := f.call(f.ctx("c"), "c", cReq, f.immediate(cReq, 3))
	c := f.receive(cDone, "the third session's call, which must not join the waiter's own run")
	assert.NilError(t, c.err)
	assert.Equal(t, 3, cacheTestShareInt(t, c.res))

	own.release()
	b, b2 := f.receive(bDone, "the waiter's call"), f.receive(b2Done, "the waiter's later call")
	assert.NilError(t, b.err)
	assert.NilError(t, b2.err)
	assert.Equal(t, b.res.cacheSharedResult(), b2.res.cacheSharedResult(), "both calls of the session have the one result")
	assert.Equal(t, int32(3), f.callbacks.Load(), "the failed run, the waiter's own, and the third session's")
	f.releaseSessions("a", "b", "c")
}

// A foreign waiter that leaves, whether because its caller is cancelled or its
// session is released, ends with its own error and takes nothing from the run:
// the run goes on for the others.
func TestCacheCrossSessionForeignWaiterThatLeavesEndsWithItsOwnError(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xleave")
	gate := newCacheTestGate(t)
	bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
	defer cancelB(nil)
	aReq := f.request("a")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(bCtx, "b", f.request("b"), f.mustNotRun)
	cDone := f.call(f.ctx("c"), "c", f.request("c"), f.mustNotRun)
	f.awaitForeign("a", 2)

	// Session b's caller is cancelled, and session c is released.
	cancelB(errors.New("the caller left"))
	assert.ErrorContains(t, f.receive(bDone, "the cancelled call").err, "the caller left")
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("c"), "c"))
	c := f.receive(cDone, "the call of the released session")
	assert.Assert(t, errors.Is(c.err, ErrCacheSessionReleased), "got %v", c.err)
	require.Eventually(t, func() bool {
		oc := f.run("a")
		return oc != nil && oc.foreignActive.Load() == 0
	}, 5*time.Second, time.Millisecond, "the foreign waiters that left no longer count")

	gate.release()
	a := f.receive(aDone, "the producer's call")
	assert.NilError(t, a.err)
	assert.Equal(t, 7, cacheTestShareInt(t, a.res))
	assert.Equal(t, int32(1), f.callbacks.Load())
	assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases), "a waiter that left is not a release")
	f.releaseSessions("a", "b")
}

// A foreign waiter's request for persistence is its own: it does not make the
// run's result persistable for nobody if the waiter then leaves.
func TestCacheCrossSessionForeignWaiterDoesNotMakeTheRunPersistable(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xpersist")
	gate := newCacheTestGate(t)
	var persistable atomic.Bool
	persistable.Store(true)
	f.cache.testAfterCallbackWaiterCheck = func() {
		if oc := f.run("a"); oc != nil {
			persistable.Store(oc.isPersistable.Load())
		}
	}
	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bReq := f.request("b")
	bReq.IsPersistable = true
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(bDone, "the joiner's call").err)
	assert.Assert(t, !persistable.Load(), "the foreign waiter's persistence request marked the run persistable")

	// The waiter's own claim applied its own request instead: its persisted edge
	// keeps the result after both sessions are gone, as a cache hit's would.
	for _, session := range []string{"a", "b"} {
		assert.NilError(t, f.cache.ReleaseSession(f.ctx(session), session))
		cacheTestWaitSessionRelease(t, f.cache, session)
	}
	assert.Equal(t, 1, f.entries(), "the waiter's persisted edge keeps the result")
}

// The run decides for a foreign waiter before it wakes the waiter, so the time
// the waiter takes to wake can't turn its join into a miss: the result's expiry
// passes between the decision and the wake, and the waiter still has it.
func TestCacheCrossSessionDecisionHoldsWhileTheForeignWaiterWakes(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xexpiry")
	gate := newCacheTestGate(t)
	f.cache.testAfterForeignDecisions = func(oc *ongoingCall) {
		f.cache.egraphMu.Lock()
		oc.res.expiresAtUnix = time.Now().Add(-time.Hour).Unix()
		f.cache.egraphMu.Unlock()
	}
	aReq, bReq := f.request("a"), f.request("b")
	aReq.TTL, bReq.TTL = 60, 60
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()

	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	b := f.receive(bDone, "the joiner's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "the waiter did not run the call again")

	// The premise: the result has expired for a lookup made now, so a call of a
	// third session does not hit it and makes the call itself.
	cReq := f.request("c")
	cReq.TTL = 60
	c := f.receive(f.call(f.ctx("c"), "c", cReq, f.immediate(cReq, 9)), "a call of a third session")
	assert.NilError(t, c.err)
	assert.Equal(t, 9, cacheTestShareInt(t, c.res), "the expired result served a later lookup")
	f.releaseSessions("a", "b", "c")
}
