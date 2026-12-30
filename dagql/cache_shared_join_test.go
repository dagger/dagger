package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

	// sessions are the sessions that the test made calls from.
	sessions sync.Map
}

func newCacheTestShare(t *testing.T, name string, opts ...CacheOption) *cacheTestShare {
	t.Helper()
	cache, err := NewCache(t.Context(), "", nil, nil, opts...)
	assert.NilError(t, err)
	f := &cacheTestShare{t: t, cache: cache, frame: cacheTestIntCall(name)}
	// However the test ends, no run it started is left behind: a callback that
	// ran after the test completed would fail it from another goroutine, which
	// kills the package's whole test binary instead of failing the test.
	t.Cleanup(f.settle)
	return f
}

func (f *cacheTestShare) ctx(session string) context.Context {
	f.sessions.Store(session, struct{}{})
	return ContextWithCache(cacheTestSessionContext(f.t.Context(), session), f.cache)
}

// settle releases the sessions the test made calls from and waits for each
// release, which waits for the runs the session started.
func (f *cacheTestShare) settle() {
	f.sessions.Range(func(key, _ any) bool {
		session := key.(string)
		ctx := ContextWithCache(cacheTestSessionContext(context.Background(), session), f.cache)
		assert.Check(f.t, f.cache.ReleaseSession(ctx, session))
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.Check(f.t, f.cache.WaitSessionRelease(waitCtx, session), "the release of session %q did not finish", session)
		return true
	})
}

// request is the request of the shared call from the session.
func (f *cacheTestShare) request(session string) *CallRequest {
	return &CallRequest{ResultCall: f.frame.clone(), ConcurrencyKey: session, CrossSessionJoin: true}
}

// call makes the shared call from the session and reports its end.
func (f *cacheTestShare) call(ctx context.Context, session string, req *CallRequest, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
	return f.callResolving(ctx, session, noopTypeResolver{}, req, fn)
}

// callResolving is call with the session's own type resolver.
func (f *cacheTestShare) callResolving(ctx context.Context, session string, resolver TypeResolver, req *CallRequest, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
	out := make(chan cacheTestCallOutcome, 1)
	go func() {
		res, err := f.cache.GetOrInitCall(ctx, session, resolver, req, fn)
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

// checkStarted is awaitStarted for a hook, which runs off the test's goroutine
// and so fails the test without stopping it.
func (g *cacheTestGate) checkStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(10 * time.Second):
		t.Error("timed out waiting for a callback to start")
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
		if keys.concurrencyKey == session && keys.scope == (executionScope{}) && oc.producerSession == session {
			return oc
		}
	}
	return nil
}

// waitersOf is how many callers wait on the run that the session started, or -1
// if none is going. The run and the count are read under one hold of callsMu.
func (f *cacheTestShare) waitersOf(session string) int {
	f.cache.callsMu.Lock()
	defer f.cache.callsMu.Unlock()
	for keys, oc := range f.cache.ongoingCalls {
		if keys.concurrencyKey == session && keys.scope == (executionScope{}) && oc.producerSession == session {
			return oc.waiters
		}
	}
	return -1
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

// sharedRuns is how many runs are findable by their key, and how many by their
// self digest.
func (f *cacheTestShare) sharedRuns() (keys, selves int) {
	f.cache.callsMu.Lock()
	defer f.cache.callsMu.Unlock()
	for _, runs := range f.cache.sharedRunsBySelf {
		selves += len(runs)
	}
	return len(f.cache.sharedRunsByKey), selves
}

// termOf is the term of the request's call as the classes of its inputs stand
// now.
func (f *cacheTestShare) termOf(req *CallRequest) string {
	f.t.Helper()
	id := requestIdentityOf(f.t, f.cache, req)
	return f.termDigest(id.self, id.inputs)
}

// termOfRun is the term of the run's call as the classes of its inputs stand
// now.
func (f *cacheTestShare) termOfRun(oc *ongoingCall) string {
	f.t.Helper()
	return f.termDigest(oc.termSelf, oc.termInputs)
}

func (f *cacheTestShare) termDigest(self digest.Digest, inputs []digest.Digest) string {
	f.t.Helper()
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	classes, missing := f.cache.termInputClassesLocked(inputs)
	assert.Equal(f.t, -1, missing, "every input has a class")
	return calcEgraphTermDigest(self, classes)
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
	keys, _ := f.sharedRuns()
	assert.Equal(t, 1, keys, "the run takes joins while it runs")
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestShareInt(t, a.res))
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Assert(t, !b.res.HitCache(), "the joiner waited for the run: its result is not a hit")
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult(), "both sessions hold the one result")

	keys, selves := f.sharedRuns()
	assert.Equal(t, 0, keys+selves, "a run that ended takes no joins")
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
	return f.receiverNamed(session, session, content, extras...)
}

// receiverNamed is receiverOf for a result that has a name of its own, so that a
// session can publish several.
func (f *cacheTestShare) receiverNamed(session, name, content string, extras ...call.ExtraDigest) AnyResult {
	f.t.Helper()
	extras = append(extras, call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString(content)})
	res, err := f.cache.GetOrInitCall(f.ctx(session), session, noopTypeResolver{},
		&CallRequest{ResultCall: cacheTestIntCall(f.frame.Field + "-receiver-request-" + name)},
		ValueFunc(cacheTestIntResult(cacheTestIntCall(f.frame.Field+"-receiver-response-"+name, extras...), 1)))
	assert.NilError(f.t, err)
	return res
}

// cacheTestAwaitClosed waits, within a bound, for a channel to close.
func cacheTestAwaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// holds reports whether the session holds a claim on the result.
func (f *cacheTestShare) holds(session string, res AnyResult) bool {
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	f.cache.sessionMu.Lock()
	defer f.cache.sessionMu.Unlock()
	_, held := f.cache.sessionResultIDsBySession[session][res.cacheSharedResult().id]
	return held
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
	// B's own digests find no entry, so only its term can lead it to the run: a
	// lookup of B's call would find A's result by term once A has published.
	_, found, err := f.cache.lookupCacheForDigests(f.ctx("b"), "b", noopTypeResolver{}, bRecipe, bReq.ExtraDigests)
	assert.NilError(t, err)
	assert.Assert(t, !found, "B's own digests find no entry")

	gate := newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	_, selves := f.sharedRuns()
	assert.Equal(t, 1, selves, "the run is findable by its self digest")
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
	assert.Equal(t, 7, cacheTestShareInt(t, b.res))
	assert.Equal(t, a.res.cacheSharedResult(), b.res.cacheSharedResult())
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	// B's recipe now finds the result it joined: publication taught it, as a
	// cache hit by term does.
	resolved, found, err := f.cache.lookupCacheForDigests(f.ctx("b"), "b", noopTypeResolver{}, bRecipe, bReq.ExtraDigests)
	assert.NilError(t, err)
	assert.Assert(t, found, "B's own digests find the result after the join")
	assert.Equal(t, b.res.cacheSharedResult().id, resolved.cacheSharedResult().id)
	f.releaseSessions("a", "b")
}

// Two clients that each load a module ask for a function of it with one key and
// two recipes. A client of another session joins the run. One of the same session
// runs the call itself, because nothing would show it what the run printed. They all
// end with one value.
func TestCacheCallJoinsARunOfItsSessionOnlyIfAskedAlike(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xalike")
	through := func(session, loaded string) *CallRequest {
		req := f.request(session)
		mod := f.receiverNamed(session, loaded, "xalike-implementation")
		req.ResultCall.Module = &ResultCallModule{Name: "mod", ResultRef: &ResultCallRef{ResultID: uint64(mod.cacheSharedResult().id)}}
		return req
	}
	first, second, foreign := through("a", "first"), through("a", "second"), through("b", "foreign")
	alike := &CallRequest{ResultCall: first.ResultCall.clone(), ConcurrencyKey: "a", CrossSessionJoin: true}
	key, recipes := requestIdentityOf(t, f.cache, first).key, map[digest.Digest]bool{}
	for _, req := range []*CallRequest{first, second, foreign} {
		assert.Equal(t, key, requestIdentityOf(t, f.cache, req).key)
		recipe, err := req.deriveRecipeDigest(f.cache)
		assert.NilError(t, err)
		recipes[recipe] = true
	}
	assert.Equal(t, 3, len(recipes), "each client loaded the module itself")

	gate := newCacheTestGate(t)
	firstDone := f.call(f.ctx("a"), "a", first, f.gated(gate, first, 1, nil))
	gate.awaitStarted(t)
	alikeDone := f.call(f.ctx("a"), "a", alike, f.mustNotRun)
	foreignDone := f.call(f.ctx("b"), "b", foreign, f.mustNotRun)
	require.Eventually(t, func() bool { return f.waitersOf("a") == 3 }, 5*time.Second, time.Millisecond, "both calls joined the run")

	secondDone := f.call(f.ctx("a"), "a", second, f.immediate(second, 2))
	own := f.receive(secondDone, "the session's second call, which must not wait for the parked run")
	assert.NilError(t, own.err)
	gate.release()
	for what, done := range map[string]<-chan cacheTestCallOutcome{"the first call": firstDone, "the call alike": alikeDone, "the other session's call": foreignDone} {
		got := f.receive(done, what)
		assert.NilError(t, got.err, what)
		assert.Equal(t, 2, cacheTestShareInt(t, got.res), what)
		assert.Equal(t, own.res.cacheSharedResult(), got.res.cacheSharedResult(), what)
	}
	assert.Equal(t, int32(2), f.callbacks.Load())
	f.releaseSessions("a", "b")
}

// classOf is the equivalence class of the call's first input, as the call's term
// takes it.
func (f *cacheTestShare) classOf(req *CallRequest) eqClassID {
	f.t.Helper()
	id := requestIdentityOf(f.t, f.cache, req)
	assert.Assert(f.t, len(id.inputs) > 0)
	f.cache.egraphMu.Lock()
	defer f.cache.egraphMu.Unlock()
	return f.cache.classOfDigestLocked(id.inputs[0].String())
}

// A call joins a run by the term the run has as its inputs stand when the call
// looks, not by the term it had when it started. The cache reuses the number of
// a freed equivalence class for a new one, so the term a run started with can
// later stand for other inputs: here the class of run A's input is joined into
// another and freed, and the input of B takes its number, so B's term is the one
// A started with, though A's own term is another now. B does not join A and runs
// its call, and C, whose recipe is a third and whose term is B's, joins B and not
// A.
func TestCacheCrossSessionCallDoesNotJoinARunByAReusedClassNumber(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xslot")
	c := f.cache
	heavy := f.receiverOf("z", "xslot-heavy")
	heavyClass := f.classOf(f.requestOn("z", heavy))

	aReq := f.requestOn("a", f.receiverOf("a", "xslot-content-a"))
	aClass := f.classOf(aReq)
	assert.Assert(t, aClass != heavyClass)
	producer, second := newCacheTestGate(t), newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(producer, aReq, 1, nil))
	producer.awaitStarted(t)
	aRun := f.run("a")
	assert.Assert(t, aRun != nil)
	startTerm := f.termOfRun(aRun)

	// Join A's class into the other, which frees its number.
	c.egraphMu.Lock()
	c.joinForTest(heavyClass, aClass)
	c.egraphMu.Unlock()
	assert.Assert(t, f.termOfRun(aRun) != startTerm, "A's own term is no longer the one it started with")

	// B's input takes the freed number.
	var bReq *CallRequest
	var bContent string
	for i := 0; bReq == nil; i++ {
		assert.Assert(t, i < 8, "no input of B took the number of the freed class")
		content := fmt.Sprintf("xslot-content-b-%d", i)
		req := f.requestOn("b", f.receiverNamed("b", fmt.Sprintf("b-%d", i), content))
		if f.classOf(req) == aClass {
			bReq, bContent = req, content
		}
	}
	// The class of B's input has more use than any joined into it, so that C's
	// input, which joins it by content below, doesn't give it another number.
	c.egraphMu.Lock()
	c.graph.PinClasses(slices.Repeat([]eqClassID{aClass}, 64))
	c.egraphMu.Unlock()
	bIdentity := requestIdentityOf(t, c, bReq)
	assert.Equal(t, startTerm, f.termOf(bReq), "B's term is the one A started with")
	_, ok, err := c.lookupCacheForDigests(f.ctx("b"), "b", noopTypeResolver{}, bIdentity.key, bReq.ExtraDigests)
	assert.NilError(t, err)
	assert.Assert(t, !ok, "B's own digests find no entry, A's included")

	bDone := f.call(f.ctx("b"), "b", bReq, f.gated(second, bReq, 2, nil))
	second.awaitStarted(t)
	assert.Equal(t, uint64(0), c.SharedCallStats().Joins, "B did not join A's run")
	_, selves := f.sharedRuns()
	assert.Equal(t, 2, selves, "A's run and B's run are both findable by their self digest")

	// C joins B, not A.
	cReq := f.requestOn("c", f.receiverNamed("c", "c", bContent))
	assert.Equal(t, aClass, f.classOf(cReq))
	cDone := f.call(f.ctx("c"), "c", cReq, f.mustNotRun)
	f.awaitForeign("b", 1)
	assert.Equal(t, int32(0), aRun.foreignActive.Load(), "no call joined A's run")

	producer.release()
	second.release()
	assert.NilError(t, f.receive(aDone, "A's call").err)
	b, cRes := f.receive(bDone, "B's call"), f.receive(cDone, "C's call")
	assert.NilError(t, b.err)
	assert.NilError(t, cRes.err)
	assert.Equal(t, 2, cacheTestShareInt(t, cRes.res), "C has the result of B's run")
	assert.Equal(t, int32(2), f.callbacks.Load(), "A's run and B's run")
	assert.Equal(t, uint64(1), c.SharedCallStats().Joins)
	keys, selves := f.sharedRuns()
	assert.Equal(t, 0, keys+selves, "both indexes drain")
	f.releaseSessions("a", "b", "c", "z")
}

// A run whose input's class was joined into another after the run started is
// still the run of the same call. A call of another session whose term is the
// run's term as both stand now joins it, whichever class the union kept. A
// union joins the classes of an input whenever a call of another session hits
// by its term and teaches its recipe to the result it hit, and the class that
// more use survives: the join must not depend on it.
func TestCacheCrossSessionCallJoinsARunWhoseInputClassWasUnioned(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// runClassSurvives is whether the union keeps the class of the run's input,
		// or the class of the input of the call that joins.
		runClassSurvives bool
	}{
		{name: "the class of the run's input survives", runClassSurvives: true},
		{name: "the class of the run's input is joined away", runClassSurvives: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xunion")
			c := f.cache
			aReq := f.requestOn("a", f.receiverOf("a", "xunion-content-a"))
			bReq := f.requestOn("b", f.receiverOf("b", "xunion-content-b"))
			aClass, bClass := f.classOf(aReq), f.classOf(bReq)
			assert.Assert(t, aClass != bClass)

			gate := newCacheTestGate(t)
			aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
			gate.awaitStarted(t)

			first, second := aClass, bClass
			if !tc.runClassSurvives {
				first, second = bClass, aClass
			}
			c.egraphMu.Lock()
			c.joinForTest(first, second)
			c.egraphMu.Unlock()
			assert.Equal(t, first, f.classOf(aReq), "A's input is in the surviving class")
			assert.Equal(t, first, f.classOf(bReq), "B's input is in the surviving class")

			bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 8))
			f.awaitForeign("a", 1)
			gate.release()

			a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
			assert.NilError(t, a.err)
			assert.NilError(t, b.err)
			assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
			assert.Equal(t, 7, cacheTestShareInt(t, b.res))
			assert.Equal(t, uint64(1), c.SharedCallStats().Joins)
			f.releaseSessions("a", "b")
		})
	}
}

// A run that a call may not join does not hide the runs behind it: the call
// joins the next run of its self digest that it may. Run A's input needs a
// session resource handle that sessions B and D lack, so D, whose term is A's,
// runs its call, and B, whose term is A's and D's, joins D's run.
func TestCacheCrossSessionCallJoinsTheNextRunWhenItCannotUseTheFirst(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xnext")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_NEXT")
	aCtx := f.ctx("a")
	assert.NilError(t, f.cache.BindSessionResource(aCtx, "a", "a-client", handle, "a"))
	leaf, err := cacheTestSessionResourceLeaf(aCtx, handle)
	assert.NilError(t, err)
	dep, err := f.cache.AttachResult(aCtx, "a", srv, leaf)
	assert.NilError(t, err)
	aIn := f.receiverOf("a", "xnext-content")
	assert.NilError(t, f.cache.AddExplicitDependency(aCtx, aIn, dep, "the input needs the handle"))
	aReq := f.requestOn("a", aIn)
	aGate, dGate := newCacheTestGate(t), newCacheTestGate(t)
	aDone := f.call(aCtx, "a", aReq, f.gated(aGate, aReq, 1, nil))
	aGate.awaitStarted(t)
	aRun := f.run("a")
	assert.Assert(t, aRun != nil)

	// D lacks the handle, so D runs its call, and A's run goes on beside it.
	dReq := f.requestOn("d", f.receiverOf("d", "xnext-content"))
	bReq := f.requestOn("b", f.receiverOf("b", "xnext-content"))
	assert.Equal(t, f.termOfRun(aRun), f.termOf(dReq), "D's term is A's, so A is a candidate of D's call")
	assert.Equal(t, f.termOfRun(aRun), f.termOf(bReq), "B's term is A's too")
	dDone := f.call(f.ctx("d"), "d", dReq, f.gated(dGate, dReq, 2, nil))
	dGate.awaitStarted(t)
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins, "D could not use A's run")
	f.cache.callsMu.Lock()
	kept := f.cache.sharedRunIndexedLocked(aRun)
	f.cache.callsMu.Unlock()
	assert.Assert(t, kept, "a refusal for a handle does not take A's run out of the indexes")

	// B lacks the handle too: it skips A's run and joins D's.
	bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
	f.awaitForeign("d", 1)
	assert.Equal(t, int32(0), aRun.foreignActive.Load(), "no call joined A's run")
	dGate.release()
	aGate.release()

	assert.NilError(t, f.receive(aDone, "A's call").err)
	assert.NilError(t, f.receive(dDone, "D's call").err)
	b := f.receive(bDone, "B's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res), "B has the result of D's run")
	assert.Equal(t, int32(2), f.callbacks.Load(), "A's run and D's run")
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	f.releaseSessions("a", "b", "d")
}

// Of the runs of one self digest that other sessions have going, a call joins
// the one whose term is its term, wherever it is among them, and no other.
func TestCacheCrossSessionCallJoinsTheRunOfItsTermAmongRunsOfOneSelfDigest(t *testing.T) {
	t.Parallel()

	const runs, target = 5, 2
	f := newCacheTestShare(t, "xmany")
	gates := make([]*cacheTestGate, runs)
	dones := make([]<-chan cacheTestCallOutcome, runs)
	producers := make([]string, runs)
	for i := range runs {
		producers[i] = fmt.Sprintf("p%d", i)
		req := f.requestOn(producers[i], f.receiverOf(producers[i], fmt.Sprintf("xmany-content-%d", i)))
		gates[i] = newCacheTestGate(t)
		dones[i] = f.call(f.ctx(producers[i]), producers[i], req, f.gated(gates[i], req, i, nil))
		gates[i].awaitStarted(t)
	}
	_, selves := f.sharedRuns()
	assert.Equal(t, runs, selves, "every run is findable by the one self digest")

	jReq := f.requestOn("j", f.receiverOf("j", fmt.Sprintf("xmany-content-%d", target)))
	jDone := f.call(f.ctx("j"), "j", jReq, f.mustNotRun)
	f.awaitForeign(producers[target], 1)
	for i, producer := range producers {
		if i != target {
			assert.Equal(t, int32(0), f.run(producer).foreignActive.Load(), "the call joined the run of %s", producer)
		}
	}
	for _, gate := range gates {
		gate.release()
	}

	for i, done := range dones {
		assert.NilError(t, f.receive(done, producers[i]+"'s call").err)
	}
	j := f.receive(jDone, "the joiner's call")
	assert.NilError(t, j.err)
	assert.Equal(t, target, cacheTestShareInt(t, j.res), "the joiner has the result of the run of its term")
	assert.Equal(t, int32(runs), f.callbacks.Load(), "each run ran, and the joiner's call did not")
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	f.releaseSessions(append(producers, "j")...)
}

// A call that finds no run to join by its self digest takes no lock of the graph
// between its lookup and its run: the lookup is the only look it takes at the
// graph, so that the run of a call of its own session that ends meanwhile is not
// missed (TestCacheCallJoinsRunThatIsWaitingToIndex). The test holds the graph
// lock for writing from the call's lookup to the start of its run.
func TestCacheCrossSessionCallWithNoRunToJoinStartsItsRunWithoutTheGraphLock(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xnolock")
	gate := newCacheTestGate(t)
	missed, proceed := make(chan struct{}), make(chan struct{})
	var missedOnce sync.Once
	releaseCall := sync.OnceFunc(func() { close(proceed) })
	var graphHeld atomic.Bool
	unlockGraph := func() {
		if graphHeld.CompareAndSwap(true, false) {
			f.cache.egraphMu.Unlock()
		}
	}
	f.cache.testAfterLookupMiss = func(*CallRequest) {
		missedOnce.Do(func() { close(missed) })
		<-proceed
	}
	// The cleanups run last in, first out: the graph lock goes first, then the
	// hook, then the gate and the fixture's settle.
	t.Cleanup(releaseCall)
	t.Cleanup(unlockGraph)

	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 1, nil))
	awaitReached(t, missed, "the call's lookup to miss")
	f.cache.egraphMu.Lock()
	graphHeld.Store(true)
	releaseCall()
	gate.awaitStarted(t)
	unlockGraph()
	gate.release()
	assert.NilError(t, f.receive(aDone, "the call").err)
}

// requestIdentityOf derives what a lookup derives from the request.
func requestIdentityOf(t *testing.T, c *Cache, req *CallRequest) requestIdentity {
	t.Helper()
	key, ownKey, err := c.callKeys(req.ResultCall)
	assert.NilError(t, err)
	self, refs, err := req.selfDigestAndInputRefs(c)
	assert.NilError(t, err)
	inputs := make([]digest.Digest, 0, len(refs))
	for _, ref := range refs {
		dig, err := ref.inputValue(c)
		assert.NilError(t, err)
		inputs = append(inputs, dig)
	}
	return requestIdentity{key: key, ownKey: ownKey, self: self, inputs: inputs, inputRefs: refs}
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
// not reach the run's entry either. The entry is live by the cache's clock, which
// is behind wall time, and expired by wall time, so the check reads the cache's.
func TestCacheCrossSessionCallDoesNotJoinByTermWhenItsDigestsHaveAnEntry(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdigest", WithClock(func() time.Time { return time.Now().Add(-10 * time.Hour) }))
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_DIGEST")
	extra := call.ExtraDigest{Label: "xdigest-test", Digest: digest.FromString("xdigest-extra")}

	// Session c holds an entry under the extra digest that requires a handle
	// session b lacks.
	cCtx := f.ctx("c")
	assert.NilError(t, f.cache.BindSessionResource(cCtx, "c", "c-client", handle, "c"))
	_, err := f.cache.GetOrInitCall(cCtx, "c", srv, &CallRequest{ResultCall: cacheTestIntCall("xdigest-c-request"), TTL: 3600},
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
// not join a run that borrowed them already, and is released, as the run
// borrows them, from a run that borrowed them after it joined: the run's result
// is not for it, so it runs its call itself.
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
				cacheTestAwaitClosed(t, borrowed, "the producer's resolver to borrow the handle")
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
				cacheTestAwaitClosed(t, borrowed, "the producer's resolver to borrow the handle")
				// The waiter is released as the resolver borrows, while the run goes on
				// (TestCacheCrossSessionRunThatBorrowsReleasesOnlyTheWaitersThatLackWhatItBorrowed).
				b := f.receive(bDone, "the released call")
				assert.NilError(t, b.err)
				assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the released call ran itself")
				gate.release()
				assert.NilError(t, f.receive(aDone, "the producer's call").err)
				stats := f.cache.SharedCallStats()
				assert.Equal(t, uint64(1), stats.Joins)
				assert.Equal(t, uint64(1), stats.Releases[sharedReleaseBorrowed])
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
	// The waiter's cache evidence is reset when it runs its call itself: nothing
	// the first attempt recorded is a fact about the second.
	bReq.CacheEvidence = NewCacheDecision()
	var tainted atomic.Bool
	f.cache.testAfterCallbackWaiterCheck = func() {
		// Only the failed run's end marks the waiter's carrier: the waiter's own
		// run reaches this hook too.
		if tainted.CompareAndSwap(false, true) {
			bReq.CacheEvidence.HitRoute = CacheHitRouteRecipe
		}
	}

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
	assert.Equal(t, CacheOutcomeExecuted, bReq.CacheEvidence.Outcome)
	assert.Equal(t, CacheHitRoute(""), bReq.CacheEvidence.HitRoute, "the first attempt's facts did not carry over")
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
	var keysAtFailure atomic.Int32
	f.cache.testAfterCallbackWaiterCheck = func() {
		// Every run reaches this hook; the third session's own reaches it too.
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		// The callback has failed, and its waiters have not yet left.
		keys, _ := f.sharedRuns()
		keysAtFailure.Store(int32(keys))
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
	assert.Equal(t, int32(0), keysAtFailure.Load(), "a failed run takes no more joins")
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
	keys, selves := f.sharedRuns()
	assert.Equal(t, 0, keys+selves)

	// Another call of the waiter's session joins its own run.
	b2Done := f.call(f.ctx("b"), "b", b2Req, f.mustNotRun)
	require.Eventually(t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		for keys, oc := range f.cache.ongoingCalls {
			if keys.scope.session == "b" {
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

// activeOperations is how many operations of the session are running.
func (f *cacheTestShare) activeOperations(session string) uint64 {
	return f.cache.sessionLifecycle(session).lifecycle.Load() &^ cacheSessionReleasedBit
}

// The run decides for a foreign waiter inside an operation of the waiter's
// session, so that releasing the session waits for the decision: a waiter that
// leaves while its decision runs does not see its session's release finish
// first, and the decision never changes the graph for a session that is gone.
func TestCacheCrossSessionDecisionRunsInAnOperationOfTheWaitersSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xbarrier")
	gate := newCacheTestGate(t)
	bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
	defer cancelB(nil)
	atDecision, goOn := make(chan struct{}), make(chan struct{})
	var goOnce sync.Once
	letGo := func() { goOnce.Do(func() { close(goOn) }) }
	// However the test ends, the decision is let go, so that it never fails the
	// test after it has completed.
	t.Cleanup(letGo)
	f.cache.testBeforeForeignDecision = func(session string) {
		if session != "b" {
			return
		}
		close(atDecision)
		<-goOn
	}
	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(bCtx, "b", f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()
	cacheTestAwaitClosed(t, atDecision, "the run to decide for the waiter")

	// The waiter's caller leaves and its session is released while the decision
	// is under way.
	cancelB(errors.New("the caller left"))
	assert.ErrorContains(t, f.receive(bDone, "the call that left").err, "the caller left")
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("b"), "b"))
	assert.Equal(t, uint64(1), f.activeOperations("b"), "the decision's operation is the one left")
	waited := make(chan error, 1)
	go func() { waited <- f.cache.WaitSessionRelease(t.Context(), "b") }()
	select {
	case err := <-waited:
		t.Fatalf("the session's release finished while the decision ran: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	letGo()
	select {
	case err := <-waited:
		assert.NilError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the session's release did not finish after the decision")
	}
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	f.releaseSessions("a")
}

// The operation that the run begins for a foreign waiter whose session is live
// ends with the decision, before the waiter wakes. A waiter that returns and
// releases its session at once then finds nothing of the run on it, and its own
// release cleans the session up, as it does when only its own calls ran.
func TestCacheCrossSessionDecisionOperationEndsBeforeALiveWaiterWakes(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xlive")
	gate := newCacheTestGate(t)
	var active atomic.Uint64
	f.cache.testAfterForeignDecisions = func(*ongoingCall) { active.Store(f.activeOperations("b")) }
	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()

	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(bDone, "the waiter's call").err)
	assert.Equal(t, uint64(1), active.Load(), "when the run is about to wake the waiter, only the waiter's own call holds its session")
	f.releaseSessions("a", "b")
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

// A run's input can come to need a session resource while the run goes, through
// a dependency added to it. A call of a session without the resource that
// arrives after that does not join: it would only learn at publication that it
// cannot use the result.
func TestCacheCrossSessionCallDoesNotJoinARunWhoseInputCameToNeedAHandle(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xgrew")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_GREW")
	aCtx, cCtx := f.ctx("a"), f.ctx("c")
	assert.NilError(t, f.cache.BindSessionResource(aCtx, "a", "a-client", handle, "a"))
	assert.NilError(t, f.cache.BindSessionResource(cCtx, "c", "c-client", handle, "c"))
	input := f.receiverOf("a", "xgrew-content")
	_, err := f.cache.AttachResult(cCtx, "c", srv, input)
	assert.NilError(t, err)

	aReq, bReq, cReq := f.requestOn("a", input), f.requestOn("b", input), f.requestOn("c", input)
	gate := newCacheTestGate(t)
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 1, nil))
	gate.awaitStarted(t)

	// The input gains a dependency that needs the handle, after A started.
	leaf, err := cacheTestSessionResourceLeaf(aCtx, handle)
	assert.NilError(t, err)
	dep, err := f.cache.AttachResult(aCtx, "a", srv, leaf)
	assert.NilError(t, err)
	assert.NilError(t, f.cache.AddExplicitDependency(aCtx, input, dep, "the input comes to need the handle"))

	// Session c holds it too, so it joins.
	cDone := f.call(cCtx, "c", cReq, f.mustNotRun)
	f.awaitForeign("a", 1)

	// Session b lacks the handle: it runs at once, and does not wait for A.
	b := f.receive(f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2)), "B's call, which must not wait for the parked run")
	assert.NilError(t, b.err)
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins, "only session c joined")

	gate.release()
	assert.NilError(t, f.receive(aDone, "A's call").err)
	assert.NilError(t, f.receive(cDone, "C's call").err)
	f.releaseSessions("a", "b", "c")
}

// A run can publish an entry that another session's call of the recipe made
// first, which its publication adopts in place of its own value. If that entry
// needs a resource that a waiter's session lacks, the waiter has nothing: it
// runs its call itself.
func TestCacheCrossSessionCallRunsItsOwnWhenTheRunAdoptsAnEntryItCannotUse(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xadopt")
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("XJOIN_ADOPT")
	for _, session := range []string{"a", "x"} {
		assert.NilError(t, f.cache.BindSessionResource(f.ctx(session), session, session+"-client", handle, session))
	}
	producer := newCacheTestGate(t)
	aReq, bReq := f.request("a"), f.request("b")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(producer, aReq, 1, nil))
	producer.awaitStarted(t)
	bDone := f.call(f.ctx("b"), "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)

	// Session x makes the same call without sharing it, and its entry needs the
	// handle that session b lacks.
	xReq := &CallRequest{ResultCall: f.frame.clone(), ConcurrencyKey: "x"}
	x := f.receive(f.call(f.ctx("x"), "x", xReq, func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
		if err != nil {
			return nil, err
		}
		attached, err := f.cache.AttachResult(ctx, "x", srv, leaf)
		if err != nil {
			return nil, err
		}
		if err := RequireSessionResourcesOf(ctx, attached); err != nil {
			return nil, err
		}
		return f.value(xReq, 9), nil
	}), "the call of the session that makes its own")
	assert.NilError(t, x.err)

	// A's publication adopts x's entry, which B cannot use.
	producer.release()
	a := f.receive(aDone, "A's call")
	assert.NilError(t, a.err)
	assert.Equal(t, 9, cacheTestShareInt(t, a.res), "A has the entry that was there first")
	b := f.receive(bDone, "B's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 2, cacheTestShareInt(t, b.res), "B ran its call itself")
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Releases[sharedReleaseNotUsable])
	f.releaseSessions("a", "b", "x")
}

// What releasing the producer's value returns is the producer's. A foreign
// waiter that can't use the run's result is the last to leave it, drops the
// hold that keeps the value, and gets the value's release error for it, but the
// waiter's outcome is its own: the result of its own call when it ran one, and
// its own error when it left as the run completed.
func TestCacheCrossSessionForeignWaiterIsNotGivenTheProducersReleaseError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		leaves bool
	}{
		{name: "the waiter runs its own call"},
		{name: "the waiter leaves as the run completes", leaves: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xrelerr")
			handle := cacheTestVolatileSessionResourceHandle("XJOIN_RELERR")
			aCtx, cancelA := context.WithCancelCause(f.ctx("a"))
			defer cancelA(nil)
			bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
			defer cancelB(nil)
			if tc.leaves {
				f.cache.testAfterWaitSelect = func(completed bool) {
					if completed {
						cancelB(errors.New("the waiter left"))
					}
				}
			}
			assert.NilError(t, f.cache.BindSessionResource(f.ctx("a"), "a", "a-client", handle, "a"))
			releaseErr := errors.New("the producer's value failed to release")
			var released atomic.Int32
			aReq, bReq := f.request("a"), f.request("b")
			gate := newCacheTestGate(t)
			produce := func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				gate.once.Do(func() { close(gate.started) })
				<-gate.proceed
				// The value requires the handle, which the run learns only as it
				// publishes the value: nothing tells a waiter that lacks it before the
				// run's end (a run that borrows it releases the waiter as it does).
				return cacheTestDetachedResult(aReq.ResultCall, cacheTestAttachingInt{
					Int: NewInt(1),
					attach: func(ctx context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
						leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
						if err != nil {
							return nil, err
						}
						attached, err := attach(leaf)
						if err != nil {
							return nil, err
						}
						return []AnyResult{attached}, nil
					},
					onRelease: func(context.Context) error {
						released.Add(1)
						return releaseErr
					},
				}), nil
			}
			aDone := f.call(aCtx, "a", aReq, produce)
			gate.awaitStarted(t)
			bFn := f.immediate(bReq, 2)
			if tc.leaves {
				bFn = f.mustNotRun
			}
			bDone := f.call(bCtx, "b", bReq, bFn)
			f.awaitForeign("a", 1)

			// The producer's caller leaves, so no session claims the run's result.
			cancelA(errors.New("the producer's caller left"))
			assert.ErrorContains(t, f.receive(aDone, "the producer's call").err, "the producer's caller left")
			gate.release()

			b := f.receive(bDone, "the foreign waiter's call")
			if tc.leaves {
				assert.ErrorContains(t, b.err, "the waiter left")
				assert.Assert(t, !errors.Is(b.err, releaseErr), "the producer's release error is not the waiter's: %v", b.err)
				assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases), "a waiter that left is not a release")
			} else {
				assert.NilError(t, b.err, "the producer's release error is not the waiter's")
				assert.Equal(t, 2, cacheTestShareInt(t, b.res))
				assert.Equal(t, uint64(1), f.cache.SharedCallStats().Releases[sharedReleaseNotUsable])
			}
			require.Eventually(t, func() bool { return released.Load() == 1 }, 5*time.Second, time.Millisecond, "the producer's value is released")
			f.cache.releaseCleanupErrMu.Lock()
			recorded := f.cache.releaseCleanupErr
			f.cache.releaseCleanupErrMu.Unlock()
			assert.Assert(t, errors.Is(recorded, releaseErr), "the error is recorded with the cache's release errors: %v", recorded)
			assert.Equal(t, int32(1), released.Load(), "the value is released once")
		})
	}
}

// A waiter that left before its turn in the run's decisions gets no decision:
// its session takes no claim on the result, and its request changes nothing of
// it.
func TestCacheCrossSessionWaiterThatLeftBeforeItsTurnGetsNoDecision(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xturn")
	gate := newCacheTestGate(t)
	bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
	defer cancelB(nil)
	atC, bGone := make(chan struct{}), make(chan struct{})
	var goneOnce sync.Once
	// However the test ends, C's decision goes on, so that it never fails the test
	// after it has completed.
	t.Cleanup(func() { goneOnce.Do(func() { close(bGone) }) })
	f.cache.testBeforeForeignDecision = func(session string) {
		// The decisions go in the order of the joins: C's is first, and takes as
		// long as B needs to leave.
		if session == "c" {
			close(atC)
			<-bGone
		}
	}
	aReq, bReq, cReq := f.request("a"), f.request("b"), f.request("c")
	bReq.TTL = 3600
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	cDone := f.call(f.ctx("c"), "c", cReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 2)
	gate.release()

	// B leaves once the run is deciding for C, so the run's snapshot of its
	// waiters has B in it.
	cacheTestAwaitClosed(t, atC, "the run to decide for the first waiter")
	cancelB(errors.New("the caller left"))
	assert.ErrorContains(t, f.receive(bDone, "the call that left").err, "the caller left")
	goneOnce.Do(func() { close(bGone) })
	a, c := f.receive(aDone, "the producer's call"), f.receive(cDone, "the call that stayed")
	assert.NilError(t, a.err)
	assert.NilError(t, c.err)
	assert.Equal(t, 7, cacheTestShareInt(t, c.res))
	assert.Assert(t, f.holds("c", c.res))
	assert.Assert(t, !f.holds("b", c.res), "the session of the waiter that left holds nothing")
	f.cache.egraphMu.RLock()
	expires := c.res.cacheSharedResult().expiresAtUnix
	f.cache.egraphMu.RUnlock()
	assert.Equal(t, int64(0), expires, "the waiter that left did not shorten the expiry")
	f.releaseSessions("a", "b", "c")
}

// When a waiter's caller is cancelled or its session released at the moment the
// run completes, the waiter leaves, whichever the select picks: it never
// returns a result to a caller that is gone.
func TestCacheCrossSessionWaiterThatLeavesAsTheRunCompletesLeaves(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		leave func(f *cacheTestShare, cancel context.CancelCauseFunc)
		check func(t *testing.T, err error)
	}{
		{
			name:  "caller cancelled",
			leave: func(_ *cacheTestShare, cancel context.CancelCauseFunc) { cancel(errors.New("the caller left")) },
			check: func(t *testing.T, err error) { assert.ErrorContains(t, err, "the caller left") },
		},
		{
			name: "session released",
			leave: func(f *cacheTestShare, _ context.CancelCauseFunc) {
				assert.Check(f.t, f.cache.ReleaseSession(f.ctx("b"), "b"))
			},
			check: func(t *testing.T, err error) {
				assert.Assert(t, errors.Is(err, ErrCacheSessionReleased), "got %v", err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xwake")
			gate := newCacheTestGate(t)
			bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
			defer cancelB(nil)
			f.cache.testAfterWaitSelect = func(completed bool) {
				if completed {
					tc.leave(f, cancelB)
				}
			}
			aReq := f.request("a")
			aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
			gate.awaitStarted(t)
			// B asks for persistence: a hit that B finished after it left would
			// install an edge that keeps the result when both sessions are gone.
			bReq := f.request("b")
			bReq.IsPersistable = true
			bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
			f.awaitForeign("a", 1)
			gate.release()

			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			b := f.receive(bDone, "the waiter that left")
			assert.Assert(t, b.res == nil, "a caller that is gone got a result")
			tc.check(t, b.err)
			assert.Equal(t, int32(1), f.callbacks.Load())
			f.releaseSessions("a", "b")
		})
	}
}

// cacheTestLoadFailResolver is a session's type resolver whose object types
// fail to make an object of the session's own: what a cache hit does when it
// loads a result for the session.
type cacheTestLoadFailResolver struct {
	TypeResolver
	err error
}

func (r cacheTestLoadFailResolver) ObjectType(name string) (ObjectType, bool) {
	class, ok := r.TypeResolver.ObjectType(name)
	if !ok {
		return nil, false
	}
	return cacheTestLoadFailClass{ObjectType: class, err: r.err}, true
}

type cacheTestLoadFailClass struct {
	ObjectType
	err error
}

func (c cacheTestLoadFailClass) New(AnyResult) (AnyObjectResult, error) { return nil, c.err }

// A foreign waiter whose own load of the run's result fails ends with that
// error. The failure is the waiter's own, so it is not a release and the waiter
// does not run its call again: the run's result loads under the waiter's
// resolver, whose error is the waiter's.
func TestCacheCrossSessionForeignWaiterEndsWithItsOwnLoadError(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xload")
	f.frame = &ResultCall{
		Kind:  ResultCallKindField,
		Field: "xload-object",
		Type:  NewResultCallType((&cacheTestObject{}).Type()),
	}
	srv := cacheTestObjectResolverServer(t, 1)
	loadErr := errors.New("the waiter's session can't make the object")
	gate := newCacheTestGate(t)
	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, func(context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		gate.once.Do(func() { close(gate.started) })
		<-gate.proceed
		return cacheTestObjectResult(t, srv, aReq.ResultCall, 1, nil), nil
	})
	gate.awaitStarted(t)
	bDone := f.callResolving(f.ctx("b"), "b", cacheTestLoadFailResolver{TypeResolver: srv, err: loadErr}, f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	gate.release()

	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	b := f.receive(bDone, "the foreign waiter's call")
	assert.Assert(t, errors.Is(b.err, loadErr), "got %v", b.err)
	assert.Equal(t, int32(1), f.callbacks.Load(), "the waiter did not run its call")
	assert.Equal(t, 0, len(f.cache.SharedCallStats().Releases), "a load error is not a release")
	f.releaseSessions("a", "b")
}

// A waiter whose caller is cancelled or whose session is released between its
// run's failure and its retry makes no call and joins no run: nothing is left to
// run it for, so it ends with its own error at once, even if a run of its own
// session is going that it could have joined.
func TestCacheCrossSessionWaiterThatIsGoneBeforeItsRetryRunsNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// parked starts a run of the waiter's session, which the waiter's retry
		// could join if it did not check.
		parked bool
		leave  func(f *cacheTestShare, cancel context.CancelCauseFunc)
		check  func(t *testing.T, err error)
	}{
		{
			name:   "session released",
			parked: true,
			leave: func(f *cacheTestShare, _ context.CancelCauseFunc) {
				assert.Check(f.t, f.cache.ReleaseSession(f.ctx("b"), "b"))
			},
			check: func(t *testing.T, err error) {
				assert.Assert(t, errors.Is(err, ErrCacheSessionReleased), "got %v", err)
			},
		},
		{
			name:  "caller cancelled",
			leave: func(_ *cacheTestShare, cancel context.CancelCauseFunc) { cancel(errors.New("the caller left")) },
			check: func(t *testing.T, err error) { assert.ErrorContains(t, err, "the caller left") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xretry")
			producer, second := newCacheTestGate(t), newCacheTestGate(t)
			failure := errors.New("the producer's run failed")
			bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
			defer cancelB(nil)
			var started, gone atomic.Bool
			var b2Done <-chan cacheTestCallOutcome
			if tc.parked {
				f.cache.testAfterCallbackWaiterCheck = func() {
					// The session's second call starts a run while the failed run's
					// waiter is not woken yet.
					if !started.CompareAndSwap(false, true) {
						return
					}
					b2Req := f.request("b")
					b2Done = f.call(f.ctx("b"), "b", b2Req, f.gated(second, b2Req, 5, nil))
					second.checkStarted(t)
				}
			}
			f.cache.testBeforeOwnRunRetry = func(string) {
				if gone.CompareAndSwap(false, true) {
					tc.leave(f, cancelB)
				}
			}
			aReq := f.request("a")
			aDone := f.call(f.ctx("a"), "a", aReq, f.gated(producer, aReq, 0, failure))
			producer.awaitStarted(t)
			b1Done := f.call(bCtx, "b", f.request("b"), f.mustNotRun)
			f.awaitForeign("a", 1)
			producer.release()

			assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)
			b1 := f.receive(b1Done, "the waiter that is gone, which must not wait for its session's parked run")
			assert.Assert(t, b1.res == nil, "a caller that is gone got a result")
			tc.check(t, b1.err)
			want := int32(1)
			if tc.parked {
				want = 2
			}
			assert.Equal(t, want, f.callbacks.Load(), "the failed run, and the session's second call if there is one")
			if tc.parked {
				second.release()
				f.receive(b2Done, "the session's second call")
			}
			f.releaseSessions("a", "b")
			// A run that the waiter started would hold an operation of its session,
			// so no callback of one outlives the test.
			cacheTestWaitSessionRelease(t, f.cache, "b")
		})
	}
}

// Two calls of one session that wait on a failed run of another session share
// one run of their own: the call released first finds, on its retry, the run
// that the session's other call started meanwhile, and joins it.
func TestCacheCrossSessionOwnRetryJoinsARunOfItsSessionThatStartedMeanwhile(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xsame")
	producer, second := newCacheTestGate(t), newCacheTestGate(t)
	failure := errors.New("the producer's run failed")
	var started atomic.Bool
	var b2Done <-chan cacheTestCallOutcome
	f.cache.testAfterCallbackWaiterCheck = func() {
		// The failed run's callback has returned and its waiters are not woken
		// yet: the session's second call arrives and starts a run.
		if !started.CompareAndSwap(false, true) {
			return
		}
		b2Req := f.request("b")
		b2Done = f.call(f.ctx("b"), "b", b2Req, f.gated(second, b2Req, 5, nil))
		second.checkStarted(t)
	}
	aReq := f.request("a")
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(producer, aReq, 0, failure))
	producer.awaitStarted(t)
	b1Done := f.call(f.ctx("b"), "b", f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	producer.release()
	assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)

	// The waiter that was released joins the run the session's second call made.
	require.Eventually(t, func() bool {
		return f.waitersOf("b") == 2
	}, 5*time.Second, time.Millisecond, "the released call joined the session's run")
	second.release()
	b1, b2 := f.receive(b1Done, "the released call"), f.receive(b2Done, "the session's second call")
	assert.NilError(t, b1.err)
	assert.NilError(t, b2.err)
	assert.Equal(t, 5, cacheTestShareInt(t, b1.res))
	assert.Equal(t, b1.res.cacheSharedResult(), b2.res.cacheSharedResult())
	assert.Equal(t, int32(2), f.callbacks.Load(), "the failed run, and one run of the session")
	f.releaseSessions("a", "b")
}

// A call over another run of its input is another call, though both have one
// recipe: it joins no run of a call over this one, of its session or of another.
func TestACallJoinsNoRunOfACallOverAnotherRunOfItsInput(t *testing.T) {
	t.Parallel()

	for name, sessions := range map[string][]string{
		"two sessions": {"session-1", "session-2"},
		"one session":  {"session-1", "session-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testCallsOverTwoRunsStayApart(t, sessions)
		})
	}
}

// testCallsOverTwoRunsStayApart has each session run a step, and then use what its
// run gave while the one before does.
func testCallsOverTwoRunsStayApart(t *testing.T, sessionIDs []string) {
	t.Helper()

	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	srv := cacheTestServer(t)
	var steps, uses atomic.Int32
	using, finish := make(chan struct{}), make(chan struct{})
	Fields[cacheTestQuery]{
		NodeFunc("step", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return NewObjectResultForCurrentCall(ctx, srv, &cacheTestObject{Value: int(steps.Add(1))})
		}),
	}.Install(srv)
	Fields[*cacheTestObject]{
		// The first use is still running when the second is called.
		NodeFunc("use", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			if uses.Add(1) == 1 {
				close(using)
				<-finish
			}
			return NewInt(self.Self().Value), nil
		}),
	}.Install(srv)

	sessions := make([]context.Context, len(sessionIDs))
	for i, id := range sessionIDs {
		sessions[i] = ContextWithCache(cacheTestSessionContext(baseCtx, id), c)
	}
	// Each holds a run of the step of its own: the first's result has expired by
	// the time the second runs it.
	stepped := make([]ObjectResult[*cacheTestObject], len(sessions))
	for i, ctx := range sessions {
		assert.NilError(t, srv.Select(ctx, srv.Root(), &stepped[i], Selector{Field: "step"}))
		stepped[i].cacheSharedResult().expiresAtUnix = time.Now().Add(-time.Hour).Unix()
	}
	assert.Equal(t, int32(2), steps.Load())

	use := func(i int) (int, error) {
		var got Int
		err := srv.Select(sessions[i], stepped[i], &got, Selector{Field: "use"})
		return int(got), err
	}
	type outcome struct {
		value int
		err   error
	}
	first := make(chan outcome, 1)
	go func() {
		value, err := use(0)
		first <- outcome{value, err}
	}()
	<-using
	second := make(chan outcome, 1)
	go func() {
		value, err := use(1)
		second <- outcome{value, err}
	}()
	// A second use that joined the first's run would end only with it.
	var got outcome
	select {
	case got = <-second:
	case <-time.After(30 * time.Second):
		close(finish)
		t.Fatal("the second use waits for the first's run")
	}
	close(finish)
	assert.NilError(t, got.err)
	assert.Equal(t, stepped[1].Self().Value, got.value)
	out := <-first
	assert.NilError(t, out.err)
	assert.Equal(t, stepped[0].Self().Value, out.value)
}

// A caller that waited on another session's run is told how long its own claim on the
// result stands, and not how long the run's does: its call can have a shorter TTL.
func TestCacheCrossSessionJoinerKeepsItsOwnDeadline(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "xdeadline")
	aReq := f.requestOn("a", f.receiverOf("a", "xdeadline-content"))
	bReq := f.requestOn("b", f.receiverOf("b", "xdeadline-content"))
	aReq.TTL, bReq.TTL = 3600, 60
	over := &CallRequest{ResultCall: cacheTestIntCall("xdeadline-over")}

	gate := newCacheTestGate(t)
	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	overDone := f.call(f.ctx("b"), "b", over, func(ctx context.Context) (AnyResult, error) {
		if _, err := f.cache.GetOrInitCall(ctx, "b", noopTypeResolver{}, bReq, f.mustNotRun); err != nil {
			return nil, err
		}
		return f.value(over, 1), nil
	})
	f.awaitForeign("a", 1)
	gate.release()

	a, b := f.receive(aDone, "the producer's call"), f.receive(overDone, "the call above the joiner")
	assert.NilError(t, a.err)
	assert.NilError(t, b.err)
	assert.Equal(t, uint64(1), f.cache.SharedCallStats().Joins)
	left := func(res AnyResult) int64 {
		f.cache.egraphMu.RLock()
		defer f.cache.egraphMu.RUnlock()
		return res.cacheSharedResult().expiresAtUnix - time.Now().Unix()
	}
	assert.Assert(t, left(b.res) > 0 && left(b.res) <= 60, "what was made from the joiner's result stands as long as that does: %d", left(b.res))
	assert.Assert(t, left(a.res) > 3000, "and the entry is as good as it was: %d", left(a.res))
	f.releaseSessions("a", "b")
}
