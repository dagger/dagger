package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// cacheTestAttachingInt is a value whose publication runs the hook it carries
// to attach what the hook chooses, and that counts its own release.
type cacheTestAttachingInt struct {
	Int
	attach    func(ctx context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error)
	onRelease func(context.Context) error
}

func (v cacheTestAttachingInt) AttachDependencyResults(
	ctx context.Context,
	_ AnyResult,
	attach func(AnyResult) (AnyResult, error),
) ([]AnyResult, error) {
	if v.attach == nil {
		return nil, nil
	}
	return v.attach(ctx, attach)
}

func (v cacheTestAttachingInt) OnRelease(ctx context.Context) error {
	if v.onRelease == nil {
		return nil
	}
	return v.onRelease(ctx)
}

type cacheTestCallOutcome struct {
	res AnyResult
	err error
}

// cacheTestJoinedPublication drives sessions that share one call through a
// custom concurrency key. The call's callback returns when the test lets it,
// and the value's publication parks in its attachment hook until the test lets
// that go on, so the test can end a session, or a caller, while the run
// publishes.
type cacheTestJoinedPublication struct {
	t     *testing.T
	cache *Cache
	frame *ResultCall
	key   string

	proceed       chan struct{}
	attachStarted chan struct{}
	attachRelease chan struct{}
	startedOnce   sync.Once
	started       chan struct{}
	attachOnce    sync.Once

	// afterRelease is what the hook does once it is let go on, in place of
	// attaching nothing.
	afterRelease func(ctx context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error)

	callbacks atomic.Int32
	released  atomic.Int32
}

func newCacheTestJoinedPublication(t *testing.T, slot string) *cacheTestJoinedPublication {
	t.Helper()
	cache, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	f := &cacheTestJoinedPublication{
		t:             t,
		cache:         cache,
		frame:         cacheTestIntCall(slot + "-shared"),
		key:           slot + "-key",
		proceed:       make(chan struct{}),
		started:       make(chan struct{}),
		attachStarted: make(chan struct{}),
		attachRelease: make(chan struct{}),
	}
	t.Cleanup(func() {
		// A test that ended early must not leave the callback or the hook
		// parked.
		f.letCallbackReturn()
		f.letHookGoOn()
	})
	return f
}

func (f *cacheTestJoinedPublication) ctx(session string) context.Context {
	return ContextWithCache(cacheTestSessionContext(f.t.Context(), session), f.cache)
}

func (f *cacheTestJoinedPublication) letCallbackReturn() {
	select {
	case <-f.proceed:
	default:
		close(f.proceed)
	}
}

func (f *cacheTestJoinedPublication) letHookGoOn() {
	select {
	case <-f.attachRelease:
	default:
		close(f.attachRelease)
	}
}

// produce is the callback of the call: it returns a value whose publication
// runs the parked hook.
func (f *cacheTestJoinedPublication) produce(context.Context) (AnyResult, error) {
	f.callbacks.Add(1)
	f.startedOnce.Do(func() { close(f.started) })
	<-f.proceed
	return cacheTestDetachedResult(f.frame, cacheTestAttachingInt{
		Int: NewInt(7),
		attach: func(ctx context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
			f.attachOnce.Do(func() { close(f.attachStarted) })
			<-f.attachRelease
			if f.afterRelease == nil {
				return nil, nil
			}
			return f.afterRelease(ctx, attach)
		},
		onRelease: func(context.Context) error {
			f.released.Add(1)
			return nil
		},
	}), nil
}

func (f *cacheTestJoinedPublication) joinerMustNotRun(context.Context) (AnyResult, error) {
	f.t.Error("a joiner's callback must not run")
	return nil, errors.New("joiner's callback ran")
}

// call makes the shared call from the session, with ctx, and reports its end.
func (f *cacheTestJoinedPublication) call(ctx context.Context, session string, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
	out := make(chan cacheTestCallOutcome, 1)
	go func() {
		res, err := f.cache.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{
			ResultCall:     f.frame.clone(),
			ConcurrencyKey: f.key,
		}, fn)
		out <- cacheTestCallOutcome{res: res, err: err}
	}()
	return out
}

// awaitStarted waits for the callback of the call to start, and fails the test
// if it does not, for instance because the call ended before it ran.
func (f *cacheTestJoinedPublication) awaitStarted() {
	f.t.Helper()
	select {
	case <-f.started:
	case <-time.After(10 * time.Second):
		f.t.Fatal("timed out waiting for the callback to start")
	}
}

// awaitAttachStarted waits for the publication to park in the value's hook,
// and fails the test if it does not.
func (f *cacheTestJoinedPublication) awaitAttachStarted() {
	f.t.Helper()
	select {
	case <-f.attachStarted:
	case <-time.After(10 * time.Second):
		f.t.Fatal("timed out waiting for the publication to reach the value's hook")
	}
}

func (f *cacheTestJoinedPublication) awaitWaiters(n int) {
	f.t.Helper()
	keys := callConcurrencyKeys{callKey: cacheTestCallDigest(f.frame).String(), concurrencyKey: f.key}
	require.Eventually(f.t, func() bool {
		f.cache.callsMu.Lock()
		defer f.cache.callsMu.Unlock()
		oc := f.cache.ongoingCalls[keys]
		return oc != nil && oc.waiters >= n
	}, 5*time.Second, time.Millisecond, "the call's waiters did not reach %d", n)
}

func (f *cacheTestJoinedPublication) receive(out <-chan cacheTestCallOutcome, what string) cacheTestCallOutcome {
	f.t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(10 * time.Second):
		f.t.Fatalf("timed out waiting for %s", what)
		return cacheTestCallOutcome{}
	}
}

// parentDeps returns the ids of the results the published result depends on.
func (f *cacheTestJoinedPublication) parentDeps(res AnyResult) []sharedResultID {
	f.t.Helper()
	shared := res.cacheSharedResult()
	require.NotNil(f.t, shared)
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	deps := make([]sharedResultID, 0, len(shared.deps))
	for _, id := range shared.deps {
		require.NotNil(f.t, f.cache.resultsByID[id], "dependency %d of the published result is not registered", id)
		deps = append(deps, id)
	}
	return deps
}

func (f *cacheTestJoinedPublication) entries() int {
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	return len(f.cache.resultsByID)
}

func (f *cacheTestJoinedPublication) awaitEntries(n int, what string) {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return f.entries() == n }, 5*time.Second, time.Millisecond,
		"%s: %d entries remain, want %d", what, f.entries(), n)
}

func cacheTestAttachingIntValue(t *testing.T, res AnyResult) int {
	t.Helper()
	val, ok := res.Unwrap().(cacheTestAttachingInt)
	require.True(t, ok, "result is a %T", res.Unwrap())
	return int(val.Int)
}

// A shared call's producer session is released while the run publishes its
// result, and the result's hook attaches a child only then. A caller of
// another session that joined the call through its concurrency key still gets
// the value: the child's claim for the released session goes to the run's
// temporary hold, which the publication drops when it ends.
func TestCacheSharedCallPublishesLateChildAfterProducerRelease(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// child returns what the hook attaches, given the entry session b
		// published before the call began, if the case wants one.
		child func(t *testing.T, f *cacheTestJoinedPublication, published AnyResult, childReleased *atomic.Int32) AnyResult
	}{
		{
			// The hook attaches a result that is already in the cache.
			name: "cache-backed child",
			child: func(_ *testing.T, _ *cacheTestJoinedPublication, published AnyResult, _ *atomic.Int32) AnyResult {
				return published
			},
		},
		{
			// The hook attaches a fresh result whose recipe is already cached: the
			// attachment finds that entry.
			name: "unattached child that hits an entry",
			child: func(_ *testing.T, _ *cacheTestJoinedPublication, published AnyResult, _ *atomic.Int32) AnyResult {
				return cacheTestIntResult(published.cacheSharedResult().loadResultCall().clone(), 5)
			},
		},
		{
			// The hook attaches a result no entry stands for: the attachment
			// publishes it.
			name: "unattached child that is published",
			child: func(_ *testing.T, f *cacheTestJoinedPublication, _ AnyResult, childReleased *atomic.Int32) AnyResult {
				return cacheTestIntResultWithOnRelease(cacheTestIntCall("late-new-child"), 6, func(context.Context) error {
					childReleased.Add(1)
					return nil
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestJoinedPublication(t, "latechild")
			aCtx, bCtx := f.ctx("a"), f.ctx("b")

			// Session b already holds an entry the hook may find.
			publishedFrame := cacheTestIntCall("late-published-child")
			published, err := f.cache.GetOrInitCall(bCtx, "b", noopTypeResolver{}, &CallRequest{ResultCall: publishedFrame},
				ValueFunc(cacheTestIntResult(publishedFrame, 5)))
			assert.NilError(t, err)

			var childReleased atomic.Int32
			f.afterRelease = func(_ context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
				attached, err := attach(tc.child(t, f, published, &childReleased))
				if err != nil {
					return nil, err
				}
				return []AnyResult{attached}, nil
			}

			aDone := f.call(aCtx, "a", f.produce)
			f.awaitStarted()
			bDone := f.call(bCtx, "b", f.joinerMustNotRun)
			f.awaitWaiters(2)
			f.letCallbackReturn()
			f.awaitAttachStarted()

			// The producer's session is released while the hook is parked, so its
			// claim on the child can only be refused.
			assert.NilError(t, f.cache.ReleaseSession(aCtx, "a"))
			f.letHookGoOn()

			b := f.receive(bDone, "the joiner's call")
			assert.NilError(t, b.err, "the joiner's session is live: the publication must not fail with the producer's release")
			assert.Equal(t, 7, cacheTestAttachingIntValue(t, b.res))
			assert.Equal(t, int32(1), f.callbacks.Load())
			assert.Equal(t, 1, len(f.parentDeps(b.res)), "the published result owns the child the hook attached")

			a := f.receive(aDone, "the producer's call")
			assert.Assert(t, errors.Is(a.err, ErrCacheSessionReleased), "the producer's own call fails: its session is released; got %v", a.err)

			// The producer's cleanup ends once the run is done with the session.
			cacheTestWaitSessionRelease(t, f.cache, "a")
			assert.NilError(t, f.cache.ReleaseSession(bCtx, "b"))
			f.awaitEntries(0, "after both sessions are released")
			assert.Equal(t, int32(1), f.released.Load(), "the published value is released exactly once")
			if tc.name == "unattached child that is published" {
				assert.Equal(t, int32(1), childReleased.Load(), "the child is released exactly once")
			}
		})
	}
}

// One of two joiners leaves while the run's publication is parked, and the
// producer's session is released after that. The joiner still waiting gets the
// value, and the one that left leaves nothing behind.
func TestCacheSharedCallPublishesWhenOneJoinerLeavesDuringPublication(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "oneleaves")
	aCtx, cCtx := f.ctx("a"), f.ctx("c")
	bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
	defer cancelB(nil)

	childFrame := cacheTestIntCall("oneleaves-child")
	f.afterRelease = func(_ context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
		attached, err := attach(cacheTestIntResult(childFrame, 9))
		if err != nil {
			return nil, err
		}
		return []AnyResult{attached}, nil
	}

	aDone := f.call(aCtx, "a", f.produce)
	f.awaitStarted()
	bDone := f.call(bCtx, "b", f.joinerMustNotRun)
	cDone := f.call(cCtx, "c", f.joinerMustNotRun)
	f.awaitWaiters(3)
	f.letCallbackReturn()
	f.awaitAttachStarted()

	cancelB(errors.New("joiner left"))
	b := f.receive(bDone, "the departing joiner's call")
	assert.ErrorContains(t, b.err, "joiner left")

	assert.NilError(t, f.cache.ReleaseSession(aCtx, "a"))
	f.letHookGoOn()

	c := f.receive(cDone, "the remaining joiner's call")
	assert.NilError(t, c.err)
	assert.Equal(t, 7, cacheTestAttachingIntValue(t, c.res))
	assert.Equal(t, 1, len(f.parentDeps(c.res)))
	assert.Assert(t, errors.Is(f.receive(aDone, "the producer's call").err, ErrCacheSessionReleased))

	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.NilError(t, f.cache.ReleaseSession(cCtx, "c"))
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("b"), "b"))
	f.awaitEntries(0, "after every session is released")
	assert.Equal(t, int32(1), f.released.Load(), "the published value is released exactly once")
}

// Every caller of the call leaves while the run publishes. The run still ends
// its publication, and drops the hold it keeps on the result for them, so the
// result is released once and nothing stays.
func TestCacheSharedCallReleasesPublishedResultWhenEveryWaiterLeavesDuringPublication(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "allleave")
	aCtx, cancelA := context.WithCancelCause(f.ctx("a"))
	defer cancelA(nil)
	bCtx, cancelB := context.WithCancelCause(f.ctx("b"))
	defer cancelB(nil)

	aDone := f.call(aCtx, "a", f.produce)
	f.awaitStarted()
	bDone := f.call(bCtx, "b", f.joinerMustNotRun)
	f.awaitWaiters(2)
	f.letCallbackReturn()
	f.awaitAttachStarted()

	cancelA(errors.New("producer left"))
	cancelB(errors.New("joiner left"))
	assert.ErrorContains(t, f.receive(aDone, "the producer's call").err, "producer left")
	assert.ErrorContains(t, f.receive(bDone, "the joiner's call").err, "joiner left")
	f.letHookGoOn()

	f.awaitEntries(0, "after the run finished publishing for nobody")
	require.Eventually(t, func() bool { return f.released.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the published value must be released once")
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("a"), "a"))
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("b"), "b"))
	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.Equal(t, int32(1), f.released.Load())
}

// The producer's session is released between the callback's return and the
// publication, and a joiner of another session waits for the value. The run
// publishes under the producer's session anyway, because nothing the
// publication does needs that session to be live.
func TestCacheSharedCallPublishesAfterProducerReleaseBeforePublication(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "relbefore")
	aCtx, bCtx := f.ctx("a"), f.ctx("b")

	var releaseOnce sync.Once
	f.cache.testAfterCallbackWaiterCheck = func() {
		// This runs on the run's goroutine, which a fatal check would end before
		// it wakes the waiters.
		releaseOnce.Do(func() { assert.Check(t, f.cache.ReleaseSession(aCtx, "a")) })
	}
	f.letHookGoOn()

	aDone := f.call(aCtx, "a", f.produce)
	f.awaitStarted()
	bDone := f.call(bCtx, "b", f.joinerMustNotRun)
	f.awaitWaiters(2)
	f.letCallbackReturn()

	b := f.receive(bDone, "the joiner's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestAttachingIntValue(t, b.res))
	assert.Assert(t, errors.Is(f.receive(aDone, "the producer's call").err, ErrCacheSessionReleased))

	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.NilError(t, f.cache.ReleaseSession(bCtx, "b"))
	f.awaitEntries(0, "after both sessions are released")
	assert.Equal(t, int32(1), f.released.Load())
}

// The producer's caller leaves and its session is released while the run's
// callback is still working, after the callback loaded a result under that
// session. The session's cleanup waits for the run, so the result is still
// there when the run publishes a value that attaches it, and a joiner of
// another session gets the value.
func TestCacheSharedCallKeepsWhatTheCallbackLoadedUntilItPublishes(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "keeploaded")
	aCtx, cancelA := context.WithCancelCause(f.ctx("a"))
	defer cancelA(nil)
	bCtx := f.ctx("b")

	// The callback loads a result, which only the producer's session claims.
	childFrame := cacheTestIntCall("keeploaded-child")
	var child AnyResult
	f.afterRelease = func(_ context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
		attached, err := attach(child)
		if err != nil {
			return nil, err
		}
		return []AnyResult{attached}, nil
	}
	produce := func(ctx context.Context) (AnyResult, error) {
		res, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, &CallRequest{ResultCall: childFrame},
			ValueFunc(cacheTestIntResult(childFrame, 5)))
		if err != nil {
			// The test fails on this, not by waiting for a callback that never
			// gets to start.
			f.t.Errorf("the callback's own load failed: %v", err)
			f.startedOnce.Do(func() { close(f.started) })
			return nil, err
		}
		child = res
		return f.produce(ctx)
	}

	aDone := f.call(aCtx, "a", produce)
	f.awaitStarted()
	bDone := f.call(bCtx, "b", f.joinerMustNotRun)
	f.awaitWaiters(2)

	// The producer's request ends and its session is released while the
	// callback still works. The run's own operation on the session holds the
	// cleanup back.
	cancelA(errors.New("producer left"))
	assert.ErrorContains(t, f.receive(aDone, "the producer's call").err, "producer left")
	assert.NilError(t, f.cache.ReleaseSession(aCtx, "a"))
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelShort()
	assert.ErrorIs(t, f.cache.WaitSessionRelease(shortCtx, "a"), context.DeadlineExceeded,
		"the session's cleanup must wait for the run")

	f.letCallbackReturn()
	f.awaitAttachStarted()
	f.letHookGoOn()
	b := f.receive(bDone, "the joiner's call")
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestAttachingIntValue(t, b.res))
	assert.Equal(t, 1, len(f.parentDeps(b.res)), "the published result owns the result the callback loaded")

	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.NilError(t, f.cache.ReleaseSession(bCtx, "b"))
	f.awaitEntries(0, "after both sessions are released")
	assert.Equal(t, int32(1), f.released.Load())
}

// A hook that needs the producer's live session fails once the session is
// released: the publication rolls back once, and the value is released once.
// The joiner of another session is not given the failure: it runs the call
// itself.
func TestCacheSharedCallPublicationFailsOnceWhenItsHookNeedsTheReleasedSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "needlive")
	aCtx, bCtx := f.ctx("a"), f.ctx("b")

	var hookRuns, childReleased atomic.Int32
	f.afterRelease = func(ctx context.Context, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
		hookRuns.Add(1)
		// A child attached after the producer's release, which only the run's
		// hold owns until the publication ends: it is pinned before the hook
		// fails, so the failed publication has a pin to release.
		if _, err := attach(cacheTestIntResultWithOnRelease(cacheTestIntCall("needlive-child"), 4, func(context.Context) error {
			childReleased.Add(1)
			return nil
		})); err != nil {
			return nil, err
		}
		// A call under the producer's session, which only a live session can make.
		_, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("needlive-nested")},
			ValueFunc(cacheTestIntResult(cacheTestIntCall("needlive-nested"), 1)))
		return nil, err
	}

	aDone := f.call(aCtx, "a", f.produce)
	f.awaitStarted()
	var ownRuns atomic.Int32
	bDone := f.call(bCtx, "b", func(context.Context) (AnyResult, error) {
		ownRuns.Add(1)
		return cacheTestDetachedResult(f.frame, cacheTestAttachingInt{Int: NewInt(8)}), nil
	})
	f.awaitWaiters(2)
	f.letCallbackReturn()
	f.awaitAttachStarted()
	assert.NilError(t, f.cache.ReleaseSession(aCtx, "a"))
	f.letHookGoOn()

	b := f.receive(bDone, "the joiner's call")
	assert.NilError(t, b.err, "the publication's failure is the producer's, not the joiner's")
	assert.Equal(t, 8, cacheTestAttachingIntValue(t, b.res))
	assert.Equal(t, int32(1), ownRuns.Load(), "the joiner ran the call itself")
	assert.Assert(t, errors.Is(f.receive(aDone, "the producer's call").err, ErrCacheSessionReleased))
	assert.Equal(t, int32(1), hookRuns.Load())
	assert.Equal(t, int32(1), f.callbacks.Load())

	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.NilError(t, f.cache.ReleaseSession(bCtx, "b"))
	f.awaitEntries(0, "after the failed publication and both sessions are released")
	assert.Equal(t, int32(1), f.released.Load(), "the rolled back value is released exactly once")
	assert.Equal(t, int32(1), childReleased.Load(), "the child the hold pinned is released exactly once, when the hold ends")
}

// The producer's session is released before the run publishes a result bound
// to that session. Publication fails without claiming anything for the
// released session, nothing is left behind, and the value the callback made,
// which no entry holds, is released once. The joiner of another session is not
// given the failure: it makes the call itself.
func TestCacheSharedCallBoundResultOfReleasedProducerAbandonsWithoutClaim(t *testing.T) {
	t.Parallel()

	cache, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	frame := cacheTestIntCall("bound-released")
	aCtx := ContextWithCache(cacheTestSessionContext(t.Context(), "a"), cache)
	bCtx := ContextWithCache(cacheTestSessionContext(t.Context(), "b"), cache)

	started := make(chan struct{})
	proceed := make(chan struct{})
	var valueReleased atomic.Int32
	fn := func(ctx context.Context) (AnyResult, error) {
		close(started)
		<-proceed
		BindToSession(ctx)
		return cacheTestIntResultWithOnRelease(frame, 3, func(context.Context) error {
			valueReleased.Add(1)
			return nil
		}), nil
	}
	call := func(ctx context.Context, session string, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
		out := make(chan cacheTestCallOutcome, 1)
		go func() {
			res, err := cache.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame.clone(), ConcurrencyKey: "bound-released"}, fn)
			out <- cacheTestCallOutcome{res: res, err: err}
		}()
		return out
	}
	aDone := call(aCtx, "a", fn)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the callback to start")
	}
	var joinerRuns atomic.Int32
	bDone := call(bCtx, "b", func(context.Context) (AnyResult, error) {
		joinerRuns.Add(1)
		return cacheTestIntResult(frame, 4), nil
	})
	keys := callConcurrencyKeys{callKey: cacheTestCallDigest(frame).String(), concurrencyKey: "bound-released"}
	require.Eventually(t, func() bool {
		cache.callsMu.Lock()
		defer cache.callsMu.Unlock()
		oc := cache.ongoingCalls[keys]
		return oc != nil && oc.waiters >= 2
	}, 5*time.Second, time.Millisecond)
	assert.NilError(t, cache.ReleaseSession(aCtx, "a"))
	close(proceed)

	select {
	case got := <-aDone:
		assert.Assert(t, errors.Is(got.err, ErrCacheSessionReleased), "got %v", got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the producer's call to end")
	}
	// The joiner's session is live: the failed publication is not its outcome, and
	// it makes the call itself.
	select {
	case got := <-bDone:
		assert.NilError(t, got.err)
		assert.Equal(t, 4, cacheTestUnwrapInt(t, got.res))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the joiner's call to end")
	}
	assert.Equal(t, int32(1), joinerRuns.Load())
	cacheTestWaitSessionRelease(t, cache, "a")
	assert.NilError(t, cache.ReleaseSession(bCtx, "b"))
	require.Eventually(t, func() bool {
		cache.egraphMu.RLock()
		defer cache.egraphMu.RUnlock()
		return len(cache.resultsByID) == 0
	}, 5*time.Second, time.Millisecond)
	cache.egraphMu.RLock()
	entries := len(cache.resultsByID)
	cache.egraphMu.RUnlock()
	assert.Equal(t, 0, entries)
	assert.Equal(t, int32(1), valueReleased.Load(), "the value no entry holds is released exactly once")
}

// A caller that arrives after a run's callback failed, while the failed run's
// waiter has not yet left, starts a new run. It does not join the failure.
func TestCacheSharedCallCallerAfterFailedRunStartsFreshRun(t *testing.T) {
	t.Parallel()

	cache, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	frame := cacheTestIntCall("failed-run")
	ctx := ContextWithCache(cacheTestSessionContext(t.Context(), "s"), cache)

	var runs atomic.Int32
	failure := errors.New("the first run failed")
	var late cacheTestCallOutcome
	var hookRan atomic.Bool
	cache.testAfterCallbackWaiterCheck = func() {
		// The late call's own run reaches this hook too, and must not wait on
		// the first run's.
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		// The callback has failed and its waiter is still admitted. If the failed
		// run were still joinable, this call would wait for a run that cannot end
		// before this hook returns, so it is bounded: the test fails on it.
		lateCtx, cancelLate := context.WithTimeout(ctx, 5*time.Second)
		defer cancelLate()
		res, err := cache.GetOrInitCall(lateCtx, "s", noopTypeResolver{}, &CallRequest{ResultCall: frame.clone(), ConcurrencyKey: "failed-run"},
			func(context.Context) (AnyResult, error) {
				runs.Add(1)
				return cacheTestIntResult(frame, 2), nil
			})
		late = cacheTestCallOutcome{res: res, err: err}
	}
	_, err = cache.GetOrInitCall(ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: frame.clone(), ConcurrencyKey: "failed-run"},
		func(context.Context) (AnyResult, error) {
			runs.Add(1)
			return nil, failure
		})
	assert.ErrorIs(t, err, failure)
	assert.NilError(t, late.err)
	assert.Equal(t, 2, cacheTestUnwrapInt(t, late.res))
	assert.Equal(t, int32(2), runs.Load(), "the late caller ran the call itself")
}

// The only waiter of a run leaves after the callback returned a result that the
// cache already holds. The run publishes nothing, and releases nothing that the
// cache owns: the result goes with its own session's release, once.
func TestCacheSharedCallAbandonedRunDoesNotReleaseAResultTheCacheHolds(t *testing.T) {
	t.Parallel()

	cache, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	bCtx := ContextWithCache(cacheTestSessionContext(t.Context(), "b"), cache)

	var heldReleased atomic.Int32
	heldFrame := cacheTestIntCall("abandon-held")
	held, err := cache.GetOrInitCall(bCtx, "b", noopTypeResolver{}, &CallRequest{ResultCall: heldFrame},
		ValueFunc(cacheTestIntResultWithOnRelease(heldFrame, 1, func(context.Context) error {
			heldReleased.Add(1)
			return nil
		})))
	assert.NilError(t, err)

	aCtx, cancelA := context.WithCancelCause(ContextWithCache(cacheTestSessionContext(t.Context(), "a"), cache))
	defer cancelA(nil)
	waiterDone := make(chan struct{})
	cache.testAfterCallbackWaiterCheck = func() {
		cancelA(errors.New("client disconnected"))
		<-waiterDone
	}
	_, err = cache.GetOrInitCall(aCtx, "a", noopTypeResolver{},
		&CallRequest{ResultCall: cacheTestIntCall("abandon-other"), ConcurrencyKey: "abandon-other"},
		func(context.Context) (AnyResult, error) { return held, nil })
	close(waiterDone)
	assert.ErrorContains(t, err, "client disconnected")

	// The session's cleanup waits for the run, so the run is over when it ends.
	assert.NilError(t, cache.ReleaseSession(bCtx, "a"))
	cacheTestWaitSessionRelease(t, cache, "a")
	assert.Equal(t, int32(0), heldReleased.Load(), "the run released a result the cache holds")

	assert.NilError(t, cache.ReleaseSession(bCtx, "b"))
	cacheTestWaitSessionRelease(t, cache, "b")
	require.Eventually(t, func() bool { return heldReleased.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the held result must be released with its session")
}

// The producer's session is released while the run goes on, after the
// producer's own request left, and the session's cleanup, which the run's
// operation held back until the run ends, is slow. A caller of another session
// that joined the run gets its value without waiting for that cleanup, since it
// needs nothing of it. In the engine the run's operation is then the session's
// last, so the cleanup runs when the run lets go of it.
func TestCacheSharedCallWakesForeignWaitersBeforeTheReleasedProducersCleanup(t *testing.T) {
	t.Parallel()

	f := newCacheTestJoinedPublication(t, "wakefirst")
	aCtx, cancelA := context.WithCancelCause(f.ctx("a"))
	defer cancelA(nil)
	bCtx := f.ctx("b")

	cleanupStarted := make(chan struct{})
	cleanupGo := make(chan struct{})
	var cleanupOnce, goOnce sync.Once
	letCleanupGo := func() { goOnce.Do(func() { close(cleanupGo) }) }
	t.Cleanup(letCleanupGo)

	// The callback loads a result that only the producer's session claims, whose
	// release is slow, so the session's cleanup is.
	childFrame := cacheTestIntCall("wakefirst-child")
	produce := func(ctx context.Context) (AnyResult, error) {
		_, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, &CallRequest{ResultCall: childFrame},
			ValueFunc(cacheTestIntResultWithOnRelease(childFrame, 5, func(context.Context) error {
				cleanupOnce.Do(func() { close(cleanupStarted) })
				<-cleanupGo
				return nil
			})))
		if err != nil {
			f.t.Errorf("the callback's own load failed: %v", err)
			f.startedOnce.Do(func() { close(f.started) })
			return nil, err
		}
		return f.produce(ctx)
	}

	aDone := f.call(aCtx, "a", produce)
	f.awaitStarted()
	bDone := f.call(bCtx, "b", f.joinerMustNotRun)
	f.awaitWaiters(2)

	// The producer's request leaves, and its session is released. The run's own
	// operation holds the session's cleanup back until the run ends.
	cancelA(errors.New("producer left"))
	assert.ErrorContains(t, f.receive(aDone, "the producer's call").err, "producer left")
	assert.NilError(t, f.cache.ReleaseSession(f.ctx("a"), "a"))
	f.letCallbackReturn()
	f.letHookGoOn()

	b := f.receive(bDone, "the joiner's call, which must not wait for the producer's cleanup")
	assert.NilError(t, b.err)
	assert.Equal(t, 7, cacheTestAttachingIntValue(t, b.res))

	select {
	case <-cleanupStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the producer's cleanup never ran")
	}
	letCleanupGo()
	cacheTestWaitSessionRelease(t, f.cache, "a")
	assert.NilError(t, f.cache.ReleaseSession(bCtx, "b"))
	f.awaitEntries(0, "after both sessions are released")
}
