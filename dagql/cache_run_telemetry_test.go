package dagql

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/engine/wcprof"
)

// fakeRunTelemetry records what the cache tells the run telemetry hook.
type fakeRunTelemetry struct {
	// cache is the cache whose calls the fake sees, to tell whether the cache
	// holds callsMu when it calls the hook.
	cache   *Cache
	mu      sync.Mutex
	begun   []RunSpans
	sources []*fakeRunSource
	// onStop, if set, runs where each copy is stopped, before it records the
	// stop, and the stop waits for it.
	onStop func()
}

func (f *fakeRunTelemetry) BeginRun(_ context.Context, spans RunSpans) RunTelemetrySource {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begun = append(f.begun, spans)
	src := &fakeRunSource{run: spans.Call, cache: f.cache, onStop: f.onStop}
	f.sources = append(f.sources, src)
	return src
}

func (f *fakeRunTelemetry) source(i int) *fakeRunSource {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sources[i]
}

func (f *fakeRunTelemetry) begins() []RunSpans {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.begun)
}

type fakeRunSource struct {
	run    trace.SpanContext
	cache  *Cache
	onStop func()

	mu     sync.Mutex
	copies []*fakeRunCopy
	// heldAtFollow records, for each call of Follow, whether callsMu was held.
	heldAtFollow []bool
}

func (s *fakeRunSource) Follow(_ context.Context, spans RunSpans) RunTelemetryCopy {
	held := false
	if s.cache != nil {
		// Held by someone: the caller of Follow, when the cache does what it
		// promises, though a TryLock cannot say whose.
		if held = !s.cache.callsMu.TryLock(); !held {
			s.cache.callsMu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldAtFollow = append(s.heldAtFollow, held)
	cp := &fakeRunCopy{waiter: spans.Call, spans: spans, onStop: s.onStop}
	s.copies = append(s.copies, cp)
	return cp
}

func (s *fakeRunSource) followedUnderLock() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.heldAtFollow)
}

func (s *fakeRunSource) followed() []*fakeRunCopy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.copies)
}

type fakeRunCopy struct {
	waiter trace.SpanContext
	// spans are the spans the waiter's call was given.
	spans  RunSpans
	onStop func()
	cuts   atomic.Int32

	mu    sync.Mutex
	stops []bool
	// cutsAtStop is how many times the copy was cut when each stop came.
	cutsAtStop []int32
}

func (c *fakeRunCopy) Cut() { c.cuts.Add(1) }

func (c *fakeRunCopy) Stop(_ context.Context, drain bool) {
	if c.onStop != nil {
		c.onStop()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stops = append(c.stops, drain)
	c.cutsAtStop = append(c.cutsAtStop, c.cuts.Load())
}

func (c *fakeRunCopy) stopped() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.stops)
}

// ownCtx is the context of a call of the session, made under a span of its own,
// which the server's telemetry records as the call's own span.
func (f *cacheTestShare) ownCtx(session string, rootCtx context.Context, name string, req *CallRequest) (context.Context, trace.Span) {
	ctx, span := f.tracedCtx(session, rootCtx, name)
	return withOwnCallSpan(ctx, req.ResultCall, span), span
}

// attributedCtx is ownCtx for a call whose telemetry is attributed to its
// caller: the call's span is a profiling span, and attribution is the span its
// output is attributed to. internal says whether the engine made the call on its
// own behalf.
func (f *cacheTestShare) attributedCtx(session string, rootCtx context.Context, name string, req *CallRequest, attribution trace.SpanContext, internal bool) (context.Context, trace.Span) {
	req.CallerAttributedTelemetry = true
	ctx, span := f.ownCtx(session, rootCtx, name, req)
	ctx = MarkProfilingSpan(ctx, attribution)
	if internal {
		ctx = withInternal(ctx)
	}
	return ctx, span
}

// A call whose telemetry is attributed to its caller, which the engine made on
// its own behalf, as a check makes its function's call, has its output on the
// caller's span, which the engine opened for the check alone. The leader's
// call and each waiter's are told of that span. A call made on behalf of a
// module function is attributed to the span of that function, which holds that
// function's other calls as well, so a call of it, and a call that is not
// attributed to its caller, are told of none. Nor is a call whose span nothing
// attributed elsewhere: its output hangs beneath it.
func TestCacheRunTelemetryIsToldTheSpanThatACheckBodysOutputHangsOn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                  string
		attributed, internal  bool
		marked                bool
		wantsAttributionSpans bool
	}{
		{"an internal call attributed to its caller", true, true, true, true},
		{"a call made for a module function", true, false, true, false},
		{"a call that is not attributed to its caller", false, true, true, false},
		{"a call whose span nothing attributed elsewhere", true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := &fakeRunTelemetry{}
			f := newCacheTestShare(t, "rtattr", WithRunTelemetry(rt))
			rt.cache = f.cache
			_, rootCtx, root := newRecordingRoot("run-telemetry")
			_, checkSpan := Tracer(rootCtx).Start(rootCtx, "check")
			gate := newCacheTestGate(t)
			callCtx := func(session, name string) (context.Context, trace.Span, *CallRequest) {
				req := f.request(session)
				switch {
				case !tc.attributed:
					// The span of the call is attributed to the check's span, and the engine
					// made the call on its own behalf, as in the first case, so only the
					// field's own setting tells this call from that one.
					ctx, span := f.attributedCtx(session, rootCtx, name, req, checkSpan.SpanContext(), true)
					req.CallerAttributedTelemetry = false
					return ctx, span, req
				case !tc.marked:
					req.CallerAttributedTelemetry = true
					ctx, span := f.ownCtx(session, rootCtx, name, req)
					return withInternal(ctx), span, req
				}
				ctx, span := f.attributedCtx(session, rootCtx, name, req, checkSpan.SpanContext(), tc.internal)
				return ctx, span, req
			}
			aCtx, aSpan, aReq := callCtx("a", "Query.producer")
			aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
			gate.awaitStarted(t)
			bCtx, bSpan, bReq := callCtx("b", "Query.foreign")
			bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
			f.awaitForeign("a", 1)
			require.Eventually(t, func() bool {
				return len(rt.begins()) == 1 && len(rt.source(0).followed()) == 1
			}, 5*time.Second, time.Millisecond, "the foreign call did not follow the run")

			want := trace.SpanContext{}
			if tc.wantsAttributionSpans {
				want = checkSpan.SpanContext()
			}
			assert.Equal(t, aSpan.SpanContext().SpanID(), rt.begins()[0].Call.SpanID())
			assert.Equal(t, want.SpanID(), rt.begins()[0].Attribution.SpanID(), "the leader's call")
			cp := rt.source(0).followed()[0]
			assert.Equal(t, bSpan.SpanContext().SpanID(), cp.spans.Call.SpanID())
			assert.Equal(t, want.SpanID(), cp.spans.Attribution.SpanID(), "the waiter's call")

			gate.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			assert.NilError(t, f.receive(bDone, "the foreign call").err)
			aSpan.End()
			bSpan.End()
			checkSpan.End()
			root.End()
			f.releaseSessions("a", "b")
		})
	}
}

// A caller of another session that joins a run follows the run's telemetry from
// the call's own span to the run's, and the copy is stopped, to the run's end,
// before the call returns. The run's own caller and a caller of the run's own
// session follow nothing: only a caller of another session shows the run's
// spans in its trace.
func TestCacheRunTelemetryIsFollowedByAForeignWaiterToTheRunsEnd(t *testing.T) {
	t.Parallel()

	rt := &fakeRunTelemetry{}
	f := newCacheTestShare(t, "rtfollow", WithRunTelemetry(rt))
	rt.cache = f.cache
	_, rootCtx, root := newRecordingRoot("run-telemetry")
	gate := newCacheTestGate(t)
	aReq := f.request("a")
	aCtx, aSpan := f.ownCtx("a", rootCtx, "Query.producer", aReq)
	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)

	sameReq := f.request("a")
	sameCtx, sameSpan := f.ownCtx("a", rootCtx, "Query.sibling", sameReq)
	sameDone := f.call(sameCtx, "a", sameReq, f.mustNotRun)
	bReq := f.request("b")
	bCtx, bSpan := f.ownCtx("b", rootCtx, "Query.foreign", bReq)
	bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	require.Eventually(t, func() bool {
		return f.waitersOf("a") == 3 && len(rt.source(0).followed()) == 1
	}, 5*time.Second, time.Millisecond, "the foreign call did not follow the run")

	assert.Equal(t, 1, len(rt.begins()), "the run began once")
	assert.Equal(t, aSpan.SpanContext().SpanID(), rt.begins()[0].Call.SpanID(), "with the span of the run's own call")
	copies := rt.source(0).followed()
	assert.Equal(t, 1, len(copies), "only the caller of another session follows the run")
	assert.Equal(t, bSpan.SpanContext().SpanID(), copies[0].waiter.SpanID(), "from its own call's span")
	assert.Equal(t, 0, len(copies[0].stopped()), "its wait goes on")
	// The check that the run has not left the waiter and the start of the copy
	// are one hold of the lock the run holds where it leaves a waiter.
	assert.DeepEqual(t, []bool{true}, rt.source(0).followedUnderLock())

	gate.release()
	for what, done := range map[string]<-chan cacheTestCallOutcome{
		"the producer's call": aDone, "the call of its session": sameDone, "the foreign call": bDone,
	} {
		assert.NilError(t, f.receive(done, what).err)
	}
	assert.DeepEqual(t, []bool{true}, copies[0].stopped())
	assert.Equal(t, int32(0), copies[0].cuts.Load(), "the run ended: nothing cut the copy")
	assert.Equal(t, 1, len(rt.source(0).followed()))
	for _, span := range []trace.Span{aSpan, sameSpan, bSpan} {
		span.End()
	}
	root.End()
	f.releaseSessions("a", "b")
}

// A run with no span of its own, or a waiter with none, has nothing to copy or
// nowhere to copy it to.
func TestCacheRunTelemetryNeedsTheCallsOwnSpans(t *testing.T) {
	t.Parallel()

	t.Run("a run without its own call span", func(t *testing.T) {
		t.Parallel()
		rt := &fakeRunTelemetry{}
		f := newCacheTestShare(t, "rtnorun", WithRunTelemetry(rt))
		_, rootCtx, root := newRecordingRoot("run-telemetry")
		gate := newCacheTestGate(t)
		aReq := f.request("a")
		aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
		gate.awaitStarted(t)
		bReq := f.request("b")
		bCtx, bSpan := f.ownCtx("b", rootCtx, "Query.foreign", bReq)
		bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
		f.awaitForeign("a", 1)
		gate.release()
		assert.NilError(t, f.receive(aDone, "the producer's call").err)
		assert.NilError(t, f.receive(bDone, "the foreign call").err)
		assert.Equal(t, 0, len(rt.begins()), "the run has no call span to copy beneath")
		bSpan.End()
		root.End()
		f.releaseSessions("a", "b")
	})

	t.Run("a waiter without its own call span", func(t *testing.T) {
		t.Parallel()
		rt := &fakeRunTelemetry{}
		f := newCacheTestShare(t, "rtnowaiter", WithRunTelemetry(rt))
		_, rootCtx, root := newRecordingRoot("run-telemetry")
		gate := newCacheTestGate(t)
		aReq := f.request("a")
		aCtx, aSpan := f.ownCtx("a", rootCtx, "Query.producer", aReq)
		aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
		gate.awaitStarted(t)
		bReq := f.request("b")
		bDone := f.call(f.ctx("b"), "b", bReq, f.mustNotRun)
		f.awaitForeign("a", 1)
		gate.release()
		assert.NilError(t, f.receive(aDone, "the producer's call").err)
		assert.NilError(t, f.receive(bDone, "the foreign call").err)
		assert.Equal(t, 1, len(rt.begins()))
		assert.Equal(t, 0, len(rt.source(0).followed()), "a waiter with no span of its own has nowhere to hold a copy")
		aSpan.End()
		root.End()
		f.releaseSessions("a", "b")
	})
}

// The run cuts a waiter's copy where it excludes the waiter, in the run's own
// goroutine and before it goes on, not when the waiter wakes: what the run does
// after it learns that its result is not for the waiter's session may be what
// the waiter's session must not see. The waiter's copy is then stopped without
// the run's end.
func TestCacheRunTelemetryIsCutWhereTheRunReleasesItsWaiter(t *testing.T) {
	t.Parallel()

	for _, how := range []string{"BindToSession", "DeclineReuse"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			rt := &fakeRunTelemetry{}
			f := newCacheTestShare(t, "rtcut", WithRunTelemetry(rt))
			_, rootCtx, root := newRecordingRoot("run-telemetry")
			aReq, bReq := f.request("a"), f.request("b")
			first, second := newCacheTestGate(t), newCacheTestGate(t)
			var cutsWhenTheRunWentOn atomic.Int32
			produce := func(ctx context.Context) (AnyResult, error) {
				f.callbacks.Add(1)
				first.once.Do(func() { close(first.started) })
				<-first.proceed
				if how == "BindToSession" {
					BindToSession(ctx)
				} else {
					DeclineReuse(ctx)
				}
				// What the run does from here is not for the waiter.
				if cps := rt.source(0).followed(); len(cps) == 1 {
					cutsWhenTheRunWentOn.Store(cps[0].cuts.Load())
				}
				second.once.Do(func() { close(second.started) })
				<-second.proceed
				return f.value(aReq, 1), nil
			}
			aCtx, aSpan := f.ownCtx("a", rootCtx, "Query.producer", aReq)
			aDone := f.call(aCtx, "a", aReq, produce)
			first.awaitStarted(t)
			bCtx, bSpan := f.ownCtx("b", rootCtx, "Query.foreign", bReq)
			bDone := f.call(bCtx, "b", bReq, f.immediate(bReq, 2))
			f.awaitForeign("a", 1)
			// The waiter follows the run at the start of its wait.
			var cp *fakeRunCopy
			require.Eventually(t, func() bool {
				cps := rt.source(0).followed()
				if len(cps) != 1 {
					return false
				}
				cp = cps[0]
				return true
			}, 5*time.Second, time.Millisecond, "the waiter did not follow the run")

			first.release()
			second.awaitStarted(t)
			assert.Equal(t, int32(1), cutsWhenTheRunWentOn.Load(),
				"the copy was cut before the run went on, whatever the waiter was doing")

			assert.NilError(t, f.receive(bDone, "the waiter the run released").err)
			assert.DeepEqual(t, []bool{false}, cp.stopped())
			assert.DeepEqual(t, []int32{1}, cp.cutsAtStop)

			second.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			aSpan.End()
			bSpan.End()
			root.End()
			f.releaseSessions("a", "b")
		})
	}
}

// A waiter that the run excludes stops waiting on the run where it wakes, and
// then stops its copy of the run's telemetry, which can take a while. What it
// waited on is the run's execution: the span that says it waits on another
// session ends, and the wait is recorded, before the copy stops. A run that goes
// on to its publication meanwhile is not what the waiter waited on, so the wait
// does not name it.
func TestCacheExcludedWaiterEndsItsWaitBeforeItStopsItsCopy(t *testing.T) {
	t.Parallel()

	wcprof.EnsureRecorder()
	rt := &fakeRunTelemetry{}
	f := newCacheTestShare(t, "rtwaitend", WithRunTelemetry(rt))
	rt.cache = f.cache
	sr, rootCtx, root := newRecordingRoot("run-telemetry")
	aReq, bReq := f.request("a"), f.request("b")
	first, second := newCacheTestGate(t), newCacheTestGate(t)
	produce := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		first.once.Do(func() { close(first.started) })
		<-first.proceed
		BindToSession(ctx)
		second.once.Do(func() { close(second.started) })
		<-second.proceed
		return f.value(aReq, 1), nil
	}
	// The waiter's copy stops when the test lets it. What the waiter's span says
	// of its wait when the copy begins to stop is what is read.
	stopping, letStop := make(chan struct{}), make(chan struct{})
	var releaseStop sync.Once
	t.Cleanup(func() { releaseStop.Do(func() { close(letStop) }) })
	var waitEndedWhenStopping atomic.Bool
	var stoppedAt atomic.Int64
	rt.onStop = func() {
		stoppedAt.Store(time.Now().UnixNano())
		waitEndedWhenStopping.Store(len(sessionWaitSpans(sr.Ended())) == 1)
		close(stopping)
		<-letStop
	}
	// A call that records into the profile as well as the trace, under the span
	// the server's telemetry started for it, as the publication's span needs.
	traced := func(session, name string, req *CallRequest) (context.Context, trace.Span) {
		ctx, span := f.tracedCtx(session, rootCtx, name)
		return withOwnCallSpan(wcprof.ContextWithProfiling(ctx), req.ResultCall, span), span
	}
	aCtx, aSpan := traced("a", "Query.producer", aReq)
	aDone := f.call(aCtx, "a", aReq, produce)
	first.awaitStarted(t)
	bCtx, bSpan := traced("b", "Query.foreign", bReq)
	bDone := f.call(bCtx, "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	require.Eventually(t, func() bool { return len(rt.source(0).followed()) == 1 }, 5*time.Second, time.Millisecond,
		"the foreign call did not follow the run")

	first.release()
	select {
	case <-stopping:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not exclude the waiter")
	}
	assert.Assert(t, waitEndedWhenStopping.Load(), "the span of the wait was still running when the waiter began to stop its copy")

	// The run goes on to its publication while the copy is still stopping.
	second.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	releaseStop.Do(func() { close(letStop) })
	assert.NilError(t, f.receive(bDone, "the waiter the run excluded").err)
	aSpan.End()
	bSpan.End()
	root.End()

	ended := sr.Ended()
	// The waiter's own call that follows the run's exclusion waits on its own
	// execution too, under another reason, and is not the wait read here.
	var waits []recordedWait
	for _, w := range recordedWaits(spanBySpanID(t, ended, bSpan.SpanContext().SpanID())) {
		if w.reason == wcprof.WaitReasonSingleflight.String() {
			waits = append(waits, w)
		}
	}
	require.Len(t, waits, 1, "the waiter waited on the run's execution, and on nothing more")
	for _, s := range ended {
		if s.Name() == publishResultSpanName {
			assert.Assert(t, waits[0].target.SpanID() != s.SpanContext().SpanID(), "the wait names the run's publication, which began after the wait ended")
		}
	}
	assert.Assert(t, waits[0].end <= stoppedAt.Load(), "the wait was recorded as going on while the waiter stopped its copy")
	f.releaseSessions("a", "b")
}

// A waiter that the run excluded, or whose run declined reuse, before the
// waiter followed it gets no copy: the run may have gone on to what the waiter's
// session must not see, and the waiter runs its call itself. The copy of any
// other waiter starts, and is not cut.
func TestCacheRunTelemetryIsNotFollowedByAWaiterThatTheRunLeftAlready(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		setup    func(*ongoingCall, *foreignWaiter)
		followed bool
	}{
		{"excluded", func(_ *ongoingCall, fw *foreignWaiter) { fw.excludedBy = "borrowed" }, false},
		{"reuse declined", func(oc *ongoingCall, _ *foreignWaiter) { oc.persistDecline.reuseDeclined.Store(true) }, false},
		{"neither", func(*ongoingCall, *foreignWaiter) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := &fakeRunTelemetry{}
			f := newCacheTestShare(t, "rtlate", WithRunTelemetry(rt))
			_, rootCtx, root := newRecordingRoot("run-telemetry")
			req := f.request("b")
			ctx, span := f.ownCtx("b", rootCtx, "Query.foreign", req)
			oc := &ongoingCall{runTelemetry: rt.BeginRun(ctx, RunSpans{Call: span.SpanContext()}), persistDecline: &persistDecline{}}
			fw := &foreignWaiter{}
			tc.setup(oc, fw)

			cp := f.cache.followRun(ctx, oc, fw, req)

			f.cache.callsMu.Lock()
			held := fw.runCopy
			f.cache.callsMu.Unlock()
			if !tc.followed {
				assert.Assert(t, cp == nil, "the waiter the run left has no copy")
				assert.Assert(t, held == nil)
				assert.Equal(t, 0, len(rt.source(0).followed()), "the run's telemetry was not followed")
			} else {
				require.NotNil(t, cp)
				assert.Equal(t, cp, held, "the run finds the copy on the waiter, to cut it")
				copies := rt.source(0).followed()
				assert.Equal(t, 1, len(copies))
				assert.Equal(t, int32(0), copies[0].cuts.Load())
			}
			span.End()
			root.End()
		})
	}
}

// A waiter's copy reaches the run's end only when the waiter takes the run's own
// result. A waiter that does not, because the run failed or its result is one
// the waiter's session cannot use, runs its call itself: its copy stops as one
// of a waiter that left does, and nothing is drained for it.
func TestCacheRunTelemetryIsNotDrainedForAWaiterThatTakesNothingOfTheRun(t *testing.T) {
	t.Parallel()

	t.Run("the run fails", func(t *testing.T) {
		t.Parallel()

		rt := &fakeRunTelemetry{}
		f := newCacheTestShare(t, "rtdrainfail", WithRunTelemetry(rt))
		_, rootCtx, root := newRecordingRoot("run-telemetry")
		gate := newCacheTestGate(t)
		failure := errors.New("the producer's run failed")
		aReq, bReq := f.request("a"), f.request("b")
		aCtx, aSpan := f.ownCtx("a", rootCtx, "Query.producer", aReq)
		aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 0, failure))
		gate.awaitStarted(t)
		bCtx, bSpan := f.ownCtx("b", rootCtx, "Query.foreign", bReq)
		bDone := f.call(bCtx, "b", bReq, f.immediate(bReq, 2))
		f.awaitForeign("a", 1)
		require.Eventually(t, func() bool { return len(rt.source(0).followed()) == 1 },
			5*time.Second, time.Millisecond, "the waiter did not follow the run")
		cp := rt.source(0).followed()[0]
		gate.release()

		assert.ErrorIs(t, f.receive(aDone, "the producer's call").err, failure)
		b := f.receive(bDone, "the waiter's call")
		assert.NilError(t, b.err)
		assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the waiter ran its call itself")
		assert.DeepEqual(t, []bool{false}, cp.stopped())
		aSpan.End()
		bSpan.End()
		root.End()
		f.releaseSessions("a", "b")
	})

	t.Run("the run's result is one the waiter cannot use", func(t *testing.T) {
		t.Parallel()

		rt := &fakeRunTelemetry{}
		f := newCacheTestShare(t, "rtdrainadopt", WithRunTelemetry(rt))
		_, rootCtx, root := newRecordingRoot("run-telemetry")
		srv := cacheTestServer(t)
		handle := cacheTestVolatileSessionResourceHandle("RT_DRAIN_ADOPT")
		for _, session := range []string{"a", "x"} {
			assert.NilError(t, f.cache.BindSessionResource(f.ctx(session), session, session+"-client", handle, session))
		}
		producer := newCacheTestGate(t)
		aReq, bReq := f.request("a"), f.request("b")
		aCtx, aSpan := f.ownCtx("a", rootCtx, "Query.producer", aReq)
		aDone := f.call(aCtx, "a", aReq, f.gated(producer, aReq, 1, nil))
		producer.awaitStarted(t)
		bCtx, bSpan := f.ownCtx("b", rootCtx, "Query.foreign", bReq)
		bDone := f.call(bCtx, "b", bReq, f.immediate(bReq, 2))
		f.awaitForeign("a", 1)
		require.Eventually(t, func() bool { return len(rt.source(0).followed()) == 1 },
			5*time.Second, time.Millisecond, "the waiter did not follow the run")
		cp := rt.source(0).followed()[0]

		// Session x makes the same call first, and its entry needs the handle that
		// session b lacks. The run's publication adopts it.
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

		producer.release()
		assert.NilError(t, f.receive(aDone, "the producer's call").err)
		b := f.receive(bDone, "the waiter's call")
		assert.NilError(t, b.err)
		assert.Equal(t, 2, cacheTestShareInt(t, b.res), "the waiter ran its call itself")
		assert.Equal(t, uint64(1), f.cache.SharedCallStats().Releases[sharedReleaseNotUsable])
		assert.DeepEqual(t, []bool{false}, cp.stopped())
		aSpan.End()
		bSpan.End()
		root.End()
		f.releaseSessions("a", "b", "x")
	})
}
