package dagql

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"

	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
)

// tracedCtx is the context of a call of the session, made under a span of its
// own below the root of the recording: what a call of the engine runs under.
func (f *cacheTestShare) tracedCtx(session string, rootCtx context.Context, name string) (context.Context, trace.Span) {
	_, span := Tracer(rootCtx).Start(rootCtx, name)
	return trace.ContextWithSpan(f.ctx(session), span), span
}

func sessionWaitSpans[S sdktrace.ReadOnlySpan](spans []S) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.Name() == sessionWaitSpanName {
			out = append(out, s)
		}
	}
	return out
}

// awaitSessionWaitSpan waits until a call has started its span that says it
// waits on another session, and returns it.
func awaitSessionWaitSpan(t *testing.T, sr *tracetest.SpanRecorder) sdktrace.ReadOnlySpan {
	t.Helper()
	var got sdktrace.ReadOnlySpan
	require.Eventually(t, func() bool {
		started := sessionWaitSpans(sr.Started())
		if len(started) != 1 {
			return false
		}
		got = started[0]
		return true
	}, 5*time.Second, time.Millisecond, "no call started a span that says it waits on another session")
	return got
}

// recordedWait is a wait edge a span carries as a link.
type recordedWait struct {
	target     trace.SpanContext
	reason     string
	start, end int64
}

func recordedWaits(s sdktrace.ReadOnlySpan) []recordedWait {
	var out []recordedWait
	for _, link := range s.Links() {
		var purpose, reason, start, end string
		for _, kv := range link.Attributes {
			switch string(kv.Key) {
			case telemetry.LinkPurposeAttr:
				purpose = kv.Value.AsString()
			case telemetryattrs.WcprofWaitReasonAttr:
				reason = kv.Value.AsString()
			case telemetryattrs.WcprofWaitStartUnixNanoAttr:
				start = kv.Value.AsString()
			case telemetryattrs.WcprofWaitEndUnixNanoAttr:
				end = kv.Value.AsString()
			}
		}
		if purpose != telemetryattrs.LinkPurposeWait {
			continue
		}
		startNS, err := strconv.ParseInt(start, 10, 64)
		if err != nil {
			panic(err)
		}
		endNS, err := strconv.ParseInt(end, 10, 64)
		if err != nil {
			panic(err)
		}
		out = append(out, recordedWait{target: link.SpanContext, reason: reason, start: startNS, end: endNS})
	}
	return out
}

// A call that waits on a run of another session says so in its trace while it
// waits: a child span of the call's, which starts when the call joins the run
// and ends when the wait does. The call's wait edge to the run exists only
// when the wait ends, so a view of the trace as it runs reads the span instead.
// The span names no producer: its one fact is that the run is another session's.
func TestCacheForeignWaiterHasASpanWhileItWaitsOnAnotherSession(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "swspan")
	sr, rootCtx, root := newRecordingRoot("session-wait")
	gate := newCacheTestGate(t)
	aReq, bReq := f.request("a"), f.request("b")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bCtx, bSpan := f.tracedCtx("b", rootCtx, "Query.shared")
	bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
	f.awaitForeign("a", 1)

	wait := awaitSessionWaitSpan(t, sr)
	assert.Equal(t, bSpan.SpanContext().SpanID(), wait.Parent().SpanID(), "the span is a child of the call's")
	on, ok := attrBool(wait, telemetryattrs.WaitSessionAttr)
	assert.Assert(t, ok && on)
	for _, kv := range wait.Attributes() {
		assert.Assert(t, string(kv.Key) == telemetryattrs.WaitSessionAttr || string(kv.Key) == telemetry.UIInternalAttr,
			"the span carries no attribute that names the producer or its session: %s", kv.Key)
	}
	assert.Equal(t, 0, len(sessionWaitSpans(sr.Ended())), "the span runs as long as the wait does")

	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(bDone, "the waiter's call").err)
	bSpan.End()
	root.End()

	ended := sessionWaitSpans(sr.Ended())
	require.Len(t, ended, 1)
	assert.Equal(t, wait.SpanContext().SpanID(), ended[0].SpanContext().SpanID())
	assert.Assert(t, ended[0].EndTime().After(ended[0].StartTime()))
	assert.Equal(t, 1, len(recordedWaits(spanBySpanID(t, sr.Ended(), bSpan.SpanContext().SpanID()))),
		"the call's wait edge to the run is emitted once, as it was")
	f.releaseSessions("a", "b")
}

// A call that waits on a run of its own session has no such span: the run is
// not another session's.
func TestCacheJoinerOfARunOfItsOwnSessionHasNoSessionWaitSpan(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "swsame")
	sr, rootCtx, root := newRecordingRoot("session-wait")
	gate := newCacheTestGate(t)
	aReq, a2Req := f.request("a"), f.request("a")

	aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	a2Ctx, a2Span := f.tracedCtx("a", rootCtx, "Query.shared")
	a2Done := f.call(a2Ctx, "a", a2Req, f.mustNotRun)
	require.Eventually(t, func() bool { return f.waitersOf("a") == 2 }, 5*time.Second, time.Millisecond,
		"the second call of the session did not join its run")
	assert.Equal(t, 0, len(sessionWaitSpans(sr.Started())), "no span while the call waits")

	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	assert.NilError(t, f.receive(a2Done, "the joiner's call").err)
	a2Span.End()
	root.End()

	assert.Equal(t, 0, len(sessionWaitSpans(sr.Started())))
	assert.Equal(t, 1, len(recordedWaits(spanBySpanID(t, sr.Ended(), a2Span.SpanContext().SpanID()))),
		"the call still waits on the run, as it did")
	assert.Equal(t, uint64(0), f.cache.SharedCallStats().Joins, "no join across sessions")
	f.releaseSessions("a")
}

// The span ends whenever the wait does, not only when the run finishes: a
// waiter whose caller leaves, whose session is released, or that the run
// releases while it goes on is waiting no longer, and the view of the trace
// must stop saying it is.
func TestCacheForeignWaiterSpanEndsWhenItsWaitDoes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, f *cacheTestShare, cancelB context.CancelCauseFunc)
	}{
		{
			name: "the caller leaves",
			leave: func(_ *testing.T, _ *cacheTestShare, cancelB context.CancelCauseFunc) {
				cancelB(errors.New("the caller left"))
			},
		},
		{
			name: "the session is released",
			leave: func(t *testing.T, f *cacheTestShare, cancelB context.CancelCauseFunc) {
				assert.NilError(t, f.cache.ReleaseSession(f.ctx("b"), "b"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "swleave")
			sr, rootCtx, root := newRecordingRoot("session-wait")
			gate := newCacheTestGate(t)
			aReq := f.request("a")

			aDone := f.call(f.ctx("a"), "a", aReq, f.gated(gate, aReq, 7, nil))
			gate.awaitStarted(t)
			bBase, bSpan := f.tracedCtx("b", rootCtx, "Query.shared")
			bCtx, cancelB := context.WithCancelCause(bBase)
			defer cancelB(nil)
			bDone := f.call(bCtx, "b", f.request("b"), f.mustNotRun)
			f.awaitForeign("a", 1)
			awaitSessionWaitSpan(t, sr)

			tc.leave(t, f, cancelB)
			assert.Assert(t, f.receive(bDone, "the waiter that left").err != nil)
			notDone(t, aDone, "the producer's call")
			require.Eventually(t, func() bool { return len(sessionWaitSpans(sr.Ended())) == 1 }, 5*time.Second, time.Millisecond,
				"the span goes on after the wait ended, while the run it waited on goes on")

			gate.release()
			assert.NilError(t, f.receive(aDone, "the producer's call").err)
			bSpan.End()
			root.End()
			f.releaseSessions("a")
		})
	}
}

// A waiter that the run releases while it goes on, because the run's result is
// not for it, stops waiting at once and runs its call itself: its span ends
// then, not when the run does.
func TestCacheForeignWaiterSpanEndsWhenTheRunReleasesIt(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "swdecline")
	sr, rootCtx, root := newRecordingRoot("session-wait")
	aReq, bReq := f.request("a"), f.request("b")
	first, second := newCacheTestGate(t), newCacheTestGate(t)
	produce := func(ctx context.Context) (AnyResult, error) {
		f.callbacks.Add(1)
		first.once.Do(func() { close(first.started) })
		<-first.proceed
		DeclineReuse(ctx)
		second.once.Do(func() { close(second.started) })
		<-second.proceed
		return f.value(aReq, 1), nil
	}
	aDone := f.call(f.ctx("a"), "a", aReq, produce)
	first.awaitStarted(t)
	bCtx, bSpan := f.tracedCtx("b", rootCtx, "Query.shared")
	bDone := f.call(bCtx, "b", bReq, f.immediate(bReq, 2))
	f.awaitForeign("a", 1)
	awaitSessionWaitSpan(t, sr)
	assert.Equal(t, 0, len(sessionWaitSpans(sr.Ended())))

	first.release()
	second.awaitStarted(t)
	assert.NilError(t, f.receive(bDone, "the waiter the run released").err)
	notDone(t, aDone, "the producer's call")
	assert.Equal(t, 1, len(sessionWaitSpans(sr.Ended())), "the span ended with the wait, while the run goes on")

	second.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	bSpan.End()
	root.End()
	f.releaseSessions("a", "b")
}

// A call that waits on a run goes on waiting through the run's publication,
// and the run's execution and its publication are two things to wait on: the
// publication has its own span and op, and goes on after the execution ended. So
// the call's wait is recorded as two, in the trace and in the profile. The first
// is a wait on the execution, which ends where the publication began. The second
// is a wait on the publication, which begins there, or where the wait began if
// the call joined during the publication. It makes no difference whether the
// call is one of the run's session or of another: so a call of the run's own
// session splits as a call of another does. The call that runs the call does
// not split: it waits on its own execution, in its own row, where the
// publication is part of its work.
func TestCacheWaitOnARunSplitsWhereItsPublicationBegins(t *testing.T) {
	t.Parallel()

	wcprof.EnsureRecorder()
	f := newCacheTestShare(t, "swsplit")
	sr, rootCtx, root := newRecordingRoot("session-wait")
	gate := newCacheTestGate(t)
	pubReached, pubProceed := make(chan struct{}), make(chan struct{})
	var reached, let sync.Once
	letPublish := func() { let.Do(func() { close(pubProceed) }) }
	t.Cleanup(letPublish)
	f.cache.testBeforePublicationIndex = func(*ongoingCall) {
		reached.Do(func() { close(pubReached) })
		<-pubProceed
	}
	// A call that records into the profile as well as the trace, under the span
	// the server's telemetry started for it, which the profile maps its op to.
	traced := func(session, name string, req *CallRequest) (context.Context, trace.Span) {
		ctx, span := f.tracedCtx(session, rootCtx, name)
		return withOwnCallSpan(wcprof.ContextWithProfiling(ctx), req.ResultCall, span), span
	}
	aReq := f.request("a")
	aCtx, aSpan := traced("a", "Query.producer", aReq)

	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bReq, siblingReq := f.request("b"), f.request("a")
	bCtx, bSpan := traced("b", "Query.foreign", bReq)
	bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
	siblingCtx, siblingSpan := traced("a", "Query.sibling", siblingReq)
	siblingDone := f.call(siblingCtx, "a", siblingReq, f.mustNotRun)
	f.awaitForeign("a", 1)
	require.Eventually(t, func() bool { return f.waitersOf("a") == 3 }, 5*time.Second, time.Millisecond,
		"the three calls did not wait on the one run")

	gate.release()
	select {
	case <-pubReached:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not begin its publication")
	}
	// A call that joins while the run publishes.
	lateReq := f.request("c")
	lateCtx, lateSpan := traced("c", "Query.late", lateReq)
	lateDone := f.call(lateCtx, "c", lateReq, f.mustNotRun)
	f.awaitForeign("a", 2)
	letPublish()

	for what, done := range map[string]<-chan cacheTestCallOutcome{
		"the producer's call": aDone, "the foreign call": bDone, "the sibling call": siblingDone, "the late call": lateDone,
	} {
		assert.NilError(t, f.receive(done, what).err)
	}
	for _, span := range []trace.Span{aSpan, bSpan, siblingSpan, lateSpan} {
		span.End()
	}
	root.End()

	ended := sr.Ended()
	exec := spanByKind(t, ended, wcprof.OpKindCallExec.String())
	var pub sdktrace.ReadOnlySpan
	for _, s := range ended {
		if s.Name() == "dagql.publishResult" {
			pub = s
		}
	}
	require.NotNil(t, pub, "the run's publication has a span")

	t.Run("in the trace", func(t *testing.T) {
		for name, span := range map[string]trace.Span{"the foreign call": bSpan, "the sibling call": siblingSpan} {
			waits := recordedWaits(spanBySpanID(t, ended, span.SpanContext().SpanID()))
			require.Len(t, waits, 2, name)
			onExec, onPub := waits[0], waits[1]
			assert.Equal(t, exec.SpanContext().SpanID(), onExec.target.SpanID(), "%s: the first wait is on the execution", name)
			assert.Equal(t, pub.SpanContext().SpanID(), onPub.target.SpanID(), "%s: the second wait is on the publication", name)
			assert.Equal(t, wcprof.WaitReasonSingleflight.String(), onExec.reason, name)
			assert.Equal(t, wcprof.WaitReasonSingleflight.String(), onPub.reason, name)
			assert.Assert(t, onExec.start < onExec.end, "%s: the wait on the execution has a duration", name)
			assert.Equal(t, onExec.end, onPub.start, "%s: the wait on the publication begins where the one on the execution ended", name)
			assert.Assert(t, onPub.end >= pub.EndTime().UnixNano(), "%s: the wait on the publication ends no earlier than the publication", name)
			assert.Assert(t, onExec.end <= pub.StartTime().UnixNano(), "%s: the execution's wait ended before the publication's span began", name)
		}
		late := recordedWaits(spanBySpanID(t, ended, lateSpan.SpanContext().SpanID()))
		require.Len(t, late, 1, "a call that joined during the publication waits on it alone")
		assert.Equal(t, pub.SpanContext().SpanID(), late[0].target.SpanID())
		assert.Assert(t, late[0].start >= pub.StartTime().UnixNano(), "its wait begins where the call joined")
		producer := recordedWaits(spanBySpanID(t, ended, aSpan.SpanContext().SpanID()))
		require.Len(t, producer, 1, "the call that runs the call waits on its execution alone")
		assert.Equal(t, exec.SpanContext().SpanID(), producer[0].target.SpanID())
		assert.Equal(t, wcprof.WaitReasonCallExec.String(), producer[0].reason)
	})

	t.Run("in the profile", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, wcprof.Active().WriteDump(&buf, false))
		_, events, err := wcprof.ReadDump(&buf)
		require.NoError(t, err)
		opOf := func(span trace.Span) uint64 {
			for _, ev := range events {
				if ev.Type == "span" && ev.SpanID == span.SpanContext().SpanID().String() {
					return ev.OpID
				}
			}
			t.Fatalf("no op recorded for the span %s", span.SpanContext().SpanID())
			return 0
		}
		waitsOf := func(span trace.Span, reason wcprof.WaitReason) []wcprof.DumpEvent {
			op := opOf(span)
			var out []wcprof.DumpEvent
			for _, ev := range events {
				if ev.Type == "wait" && ev.ParentID == op && ev.Reason == reason.String() {
					out = append(out, ev)
				}
			}
			slices.SortFunc(out, func(x, y wcprof.DumpEvent) int { return int(x.StartNS - y.StartNS) })
			return out
		}
		opEvent := func(id uint64) wcprof.DumpEvent {
			for _, ev := range events {
				if ev.Type == "op" && ev.OpID == id {
					return ev
				}
			}
			t.Fatalf("no op %d recorded", id)
			return wcprof.DumpEvent{}
		}
		for name, span := range map[string]trace.Span{"the foreign call": bSpan, "the sibling call": siblingSpan} {
			waits := waitsOf(span, wcprof.WaitReasonSingleflight)
			require.Len(t, waits, 2, name)
			onExec, onPub := waits[0], waits[1]
			assert.Equal(t, wcprof.OpKindCallExec.String(), opEvent(onExec.TargetID).OpKind, "%s: the first wait is on the execution", name)
			pubOp := opEvent(onPub.TargetID)
			assert.Equal(t, onExec.TargetID, pubOp.ParentID, "%s: the second wait is on the publication of that execution", name)
			assert.Equal(t, onExec.EndNS, onPub.StartNS, "%s: the wait on the publication begins where the one on the execution ended", name)
			assert.Assert(t, onExec.StartNS < onExec.EndNS && onPub.StartNS < onPub.EndNS, name)
		}
		late := waitsOf(lateSpan, wcprof.WaitReasonSingleflight)
		require.Len(t, late, 1, "a call that joined during the publication waits on it alone")
		assert.Equal(t, waitsOf(bSpan, wcprof.WaitReasonSingleflight)[1].TargetID, late[0].TargetID)
		producer := waitsOf(aSpan, wcprof.WaitReasonCallExec)
		require.Len(t, producer, 1, "the call that runs the call waits on its execution alone")
		assert.Equal(t, wcprof.OpKindCallExec.String(), opEvent(producer[0].TargetID).OpKind)
	})
	f.releaseSessions("a", "b", "c")
}

// A wait that ends before the run begins to publish is the one wait it always
// was, on the execution: there is no publication to wait on.
func TestCacheWaitThatEndsBeforeThePublicationIsOneWait(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "swearly")
	sr, rootCtx, root := newRecordingRoot("session-wait")
	gate := newCacheTestGate(t)
	aCtx, aSpan := f.tracedCtx("a", rootCtx, "Query.producer")
	aReq := f.request("a")

	aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
	gate.awaitStarted(t)
	bBase, bSpan := f.tracedCtx("b", rootCtx, "Query.foreign")
	bCtx, cancelB := context.WithCancelCause(bBase)
	defer cancelB(nil)
	bDone := f.call(bCtx, "b", f.request("b"), f.mustNotRun)
	f.awaitForeign("a", 1)
	cancelB(errors.New("the caller left"))
	assert.Assert(t, f.receive(bDone, "the waiter that left").err != nil)

	gate.release()
	assert.NilError(t, f.receive(aDone, "the producer's call").err)
	aSpan.End()
	bSpan.End()
	root.End()

	ended := sr.Ended()
	exec := spanByKind(t, ended, wcprof.OpKindCallExec.String())
	waits := recordedWaits(spanBySpanID(t, ended, bSpan.SpanContext().SpanID()))
	require.Len(t, waits, 1)
	assert.Equal(t, exec.SpanContext().SpanID(), waits[0].target.SpanID())
	f.releaseSessions("a", "b")
}
