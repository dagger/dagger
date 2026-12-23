package telemetry

import (
	"encoding/hex"
	"testing"

	otel "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/engine/telemetryattrs"
)

var (
	cpRunTrace    = []byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}
	cpWaiterTrace = []byte{2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2}
	cpRunCall     = []byte{0xa, 0, 0, 0, 0, 0, 0, 1}
	cpWaiterCall  = []byte{0xb, 0, 0, 0, 0, 0, 0, 1}
)

func cpSpanID(n byte) []byte { return []byte{0xc, 0, 0, 0, 0, 0, 0, n} }

var (
	cpRunAttribution    = []byte{0xd, 0, 0, 0, 0, 0, 0, 1}
	cpWaiterAttribution = []byte{0xe, 0, 0, 0, 0, 0, 0, 1}
)

// cpAttributedTarget is a target whose copy follows the run's attribution span
// as well, and puts what hangs on it on the waiter's.
func cpAttributedTarget() CopyTarget {
	target := cpTarget()
	target.SourceAttributionSpanID, target.AttributionSpanID = cpRunAttribution, cpWaiterAttribution
	return target
}

func cpAttrs(kvs ...*commonpb.KeyValue) []*commonpb.KeyValue { return kvs }

func cpTarget() CopyTarget {
	return CopyTarget{
		TraceID:          cpWaiterTrace,
		CallSpanID:       cpWaiterCall,
		SourceCallSpanID: cpRunCall,
		Resource: &resourcepb.Resource{Attributes: cpAttrs(
			stringAttr(telemetryattrs.EngineSessionAttr, "waiter-session"),
		)},
	}
}

// runResource is the resource of the run's session, which nothing of may reach
// the copies.
func cpRunResource() *resourcepb.Resource {
	return &resourcepb.Resource{Attributes: cpAttrs(
		stringAttr(telemetryattrs.EngineSessionAttr, "run-session"),
		stringAttr("host.name", "run-host"),
	)}
}

func cpSpan(id, parent []byte, name string, attrs ...*commonpb.KeyValue) *tracepb.Span {
	return &tracepb.Span{
		TraceId:           cpRunTrace,
		SpanId:            id,
		ParentSpanId:      parent,
		Name:              name,
		StartTimeUnixNano: 10,
		EndTimeUnixNano:   20,
		Attributes:        attrs,
		Links:             []*tracepb.Span_Link{{TraceId: cpRunTrace, SpanId: cpSpanID(9)}},
		Events:            []*tracepb.Span_Event{{Name: "exception"}},
		Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "it failed"},
	}
}

func cpSpans(spans ...*tracepb.Span) []*tracepb.ResourceSpans {
	return []*tracepb.ResourceSpans{{
		Resource: cpRunResource(),
		ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: "dagger.io/core", Attributes: cpAttrs(stringAttr("scope.host", "run-host"))},
			Spans: spans,
		}},
	}}
}

func cpAttr(span *tracepb.Span, key string) *commonpb.AnyValue {
	for _, kv := range span.GetAttributes() {
		if kv.GetKey() == key {
			return kv.GetValue()
		}
	}
	return nil
}

func cpKeys(attrs []*commonpb.KeyValue) []string {
	keys := make([]string, len(attrs))
	for i, kv := range attrs {
		keys[i] = kv.GetKey()
	}
	return keys
}

// The spans beneath the run's call are copied beneath the waiter's call: the
// run's call is not copied, its children take the waiter's call as parent, and
// deeper spans keep their copied parents. Every copy is in the waiter's trace.
func TestCopySpansRootsTheCopiesOnTheWaitersCall(t *testing.T) {
	child, grandchild := cpSpanID(1), cpSpanID(2)
	in := cpSpans(
		cpSpan(cpRunCall, nil, "Project.build"),
		cpSpan(child, cpRunCall, "Container.from"),
		cpSpan(grandchild, child, "exec"),
	)

	out := CopySpans(in, cpTarget())

	require.Len(t, out, 1)
	spans := out[0].ScopeSpans[0].Spans
	require.Len(t, spans, 2, "the run's own call is not copied")
	byName := map[string]*tracepb.Span{}
	for _, s := range spans {
		byName[s.Name] = s
		require.Equal(t, cpWaiterTrace, s.TraceId)
	}
	require.Equal(t, cpWaiterCall, byName["Container.from"].ParentSpanId)
	require.Equal(t, CopySpanID(child, cpWaiterCall), byName["Container.from"].SpanId)
	require.Equal(t, byName["Container.from"].SpanId, byName["exec"].ParentSpanId)
	require.Equal(t, CopySpanID(grandchild, cpWaiterCall), byName["exec"].SpanId)
	require.EqualValues(t, 10, byName["exec"].StartTimeUnixNano, "a copy keeps its own times")
	require.EqualValues(t, 20, byName["exec"].EndTimeUnixNano)
}

// A session that waits on a run that a waiter copied copies the waiter's copies
// as it copies any span, and a copy has no status of its own and ends where it
// was cut off. So the copy of a copy keeps the marks that say why the output
// stopped: the first copy's cut and its text of the run's error.
func TestCopySpansOfCopiesKeepWhyTheirOutputStopped(t *testing.T) {
	copyOf := func(id byte, name string, attrs ...*commonpb.KeyValue) *tracepb.Span {
		span := cpSpan(cpSpanID(id), cpRunCall, name, append(cpAttrs(trueAttr(telemetryattrs.TelemetryCopyAttr)), attrs...)...)
		span.Status = nil
		return span
	}
	in := cpSpans(
		copyOf(1, "cut", trueAttr(telemetryattrs.TelemetryCopyCutAttr)),
		copyOf(2, "failed", stringAttr(telemetryattrs.TelemetryCopyErrorAttr, "it failed")),
		copyOf(3, "plain"),
		copyOf(4, "failed with no message", stringAttr(telemetryattrs.TelemetryCopyErrorAttr, "")),
	)

	out := CopySpans(in, cpTarget())

	require.Len(t, out, 1)
	byName := map[string]*tracepb.Span{}
	for _, s := range out[0].ScopeSpans[0].Spans {
		byName[s.Name] = s
		var marks int
		for _, key := range cpKeys(s.Attributes) {
			if key == telemetryattrs.TelemetryCopyAttr {
				marks++
			}
		}
		require.Equal(t, 1, marks, "%s is marked as a copy once", s.Name)
		require.Equal(t, tracepb.Status_STATUS_CODE_UNSET, s.GetStatus().GetCode())
	}
	require.True(t, cpAttr(byName["cut"], telemetryattrs.TelemetryCopyCutAttr).GetBoolValue())
	require.Equal(t, "it failed", cpAttr(byName["failed"], telemetryattrs.TelemetryCopyErrorAttr).GetStringValue())
	require.Nil(t, cpAttr(byName["plain"], telemetryattrs.TelemetryCopyCutAttr))
	require.Nil(t, cpAttr(byName["plain"], telemetryattrs.TelemetryCopyErrorAttr))
	require.Nil(t, cpAttr(byName["cut"], telemetryattrs.TelemetryCopyErrorAttr))
	// An empty message is still the mark of a failure.
	require.NotNil(t, cpAttr(byName["failed with no message"], telemetryattrs.TelemetryCopyErrorAttr))
	require.Empty(t, cpAttr(byName["failed with no message"], telemetryattrs.TelemetryCopyErrorAttr).GetStringValue())
}

// A copy's ID follows the call that holds it: the same span copied under two
// calls has two IDs, and neither is the original's.
func TestCopySpanIDFollowsTheCallThatHoldsTheCopy(t *testing.T) {
	orig := cpSpanID(1)
	a := CopySpanID(orig, cpWaiterCall)
	b := CopySpanID(orig, []byte{0xb, 0, 0, 0, 0, 0, 0, 2})
	require.Len(t, a, 8)
	require.NotEqual(t, orig, a)
	require.NotEqual(t, a, b)
	require.Equal(t, a, CopySpanID(orig, cpWaiterCall), "a copy has the same ID each time it is made")
}

// A copy keeps what a viewer draws a row from, and nothing that the engine
// reads as evidence: not the cache decision, not the profile's marks, not the
// checks, not the module it ran in, and not the origin that routes it.
func TestCopySpansKeepOnlyWhatAViewerDrawsFrom(t *testing.T) {
	kept := []string{
		otel.DagCallAttr, otel.DagDigestAttr, otel.UIInternalAttr, otel.UIRevealAttr,
		telemetryattrs.UIFunctionPlumbingAttr, telemetryattrs.WaitSessionAttr, "rpc.service",
	}
	dropped := []string{
		telemetryattrs.CacheOutcomeAttr,
		otel.CachedAttr,
		otel.DagInputsAttr,
		otel.DagOutputAttr,
		telemetryattrs.WcprofOpKindAttr,
		otel.CheckNameAttr,
		otel.CheckPassedAttr,
		otel.ModuleRefAttr,
		otel.EngineIDAttr,
		telemetryattrs.TelemetryOriginClientIDAttr,
		telemetryattrs.QueryRequestSpanAttr,
		telemetryattrs.ServiceAttr,
		telemetryattrs.AgentAttr,
		otel.LLMRoleAttr,
		telemetryattrs.UIResumeOutputAttr,
		"unlisted.attribute",
	}
	var attrs []*commonpb.KeyValue
	for _, key := range append(append([]string{}, kept...), dropped...) {
		attrs = append(attrs, stringAttr(key, "v"))
	}
	in := cpSpans(cpSpan(cpSpanID(1), cpRunCall, "Container.from", attrs...))

	out := CopySpans(in, cpTarget())

	span := out[0].ScopeSpans[0].Spans[0]
	got := cpKeys(span.Attributes)
	for _, key := range kept {
		require.Contains(t, got, key)
	}
	for _, key := range dropped {
		require.NotContains(t, got, key)
	}
	require.True(t, cpAttr(span, telemetryattrs.TelemetryCopyAttr).GetBoolValue())
	require.Equal(t, hex.EncodeToString(cpSpanID(1)), cpAttr(span, telemetryattrs.TelemetryCopyOfAttr).GetStringValue())
}

// The run's failure is not passed to the call that waited on it: a copy has no
// status, no events and no links, which name the run's own spans. The failure's
// text stays an attribute.
func TestCopySpansPassNoFailureAndNoLinks(t *testing.T) {
	in := cpSpans(cpSpan(cpSpanID(1), cpRunCall, "exec"))

	out := CopySpans(in, cpTarget())

	span := out[0].ScopeSpans[0].Spans[0]
	require.Nil(t, span.Status)
	require.Empty(t, span.Events)
	require.Empty(t, span.Links)
	require.Equal(t, "it failed", cpAttr(span, telemetryattrs.TelemetryCopyErrorAttr).GetStringValue())
}

// A span that failed is marked as failed whatever its status says of why: the
// attribute is the mark, so a failure with no message is one too. A span that
// did not fail is not marked.
func TestCopySpansMarkEveryFailure(t *testing.T) {
	withStatus := func(id byte, name string, code tracepb.Status_StatusCode, message string) *tracepb.Span {
		span := cpSpan(cpSpanID(id), cpRunCall, name)
		span.Status = &tracepb.Status{Code: code, Message: message}
		return span
	}
	in := cpSpans(
		withStatus(1, "failed", tracepb.Status_STATUS_CODE_ERROR, "it failed"),
		withStatus(2, "failed with no message", tracepb.Status_STATUS_CODE_ERROR, ""),
		withStatus(3, "ok", tracepb.Status_STATUS_CODE_OK, ""),
		withStatus(4, "unset", tracepb.Status_STATUS_CODE_UNSET, ""),
	)

	out := CopySpans(in, cpTarget())

	byName := map[string]*tracepb.Span{}
	for _, s := range out[0].ScopeSpans[0].Spans {
		byName[s.Name] = s
		require.Nil(t, s.Status, "%s: the failure itself is not passed", s.Name)
	}
	require.Equal(t, "it failed", cpAttr(byName["failed"], telemetryattrs.TelemetryCopyErrorAttr).GetStringValue())
	require.NotNil(t, cpAttr(byName["failed with no message"], telemetryattrs.TelemetryCopyErrorAttr))
	require.Empty(t, cpAttr(byName["failed with no message"], telemetryattrs.TelemetryCopyErrorAttr).GetStringValue())
	require.Nil(t, cpAttr(byName["ok"], telemetryattrs.TelemetryCopyErrorAttr))
	require.Nil(t, cpAttr(byName["unset"], telemetryattrs.TelemetryCopyErrorAttr))
}

// Nothing of the run's session, client or host reaches the waiter's trace:
// the copies carry the target's resource, and their scope has no attributes.
func TestCopySpansCarryNothingOfTheRunsIdentity(t *testing.T) {
	in := cpSpans(cpSpan(cpSpanID(1), cpRunCall, "exec", stringAttr(telemetryattrs.TelemetryOriginClientIDAttr, "run-client")))

	out := CopySpans(in, cpTarget())

	b, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: out})
	require.NoError(t, err)
	for _, secret := range []string{"run-session", "run-host", "run-client"} {
		require.NotContains(t, string(b), secret)
	}
	require.True(t, proto.Equal(cpTarget().Resource, out[0].Resource))
	require.Equal(t, "dagger.io/core", out[0].ScopeSpans[0].Scope.Name)
	require.Empty(t, out[0].ScopeSpans[0].Scope.Attributes)
}

// The input is a store's rows, shared with the next reader, so it is never
// changed.
func TestCopySpansLeaveTheirInputAlone(t *testing.T) {
	in := cpSpans(cpSpan(cpSpanID(1), cpRunCall, "exec", stringAttr(telemetryattrs.CacheOutcomeAttr, "hit")))
	before, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: in})
	require.NoError(t, err)

	CopySpans(in, cpTarget())

	after, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: in})
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func cpLog(span []byte, body string, attrs ...*commonpb.KeyValue) *logspb.LogRecord {
	return &logspb.LogRecord{
		TraceId:    cpRunTrace,
		SpanId:     span,
		Body:       &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}},
		Attributes: attrs,
	}
}

func cpLogs(records ...*logspb.LogRecord) []*logspb.ResourceLogs {
	return []*logspb.ResourceLogs{{
		Resource:  cpRunResource(),
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: records}},
	}}
}

// A log record follows its span: one of the run's own call goes to the waiter's
// call, and one of a span beneath it goes to that span's copy. It keeps its
// body and the stream it is of, and drops its digest, which would route it to
// whatever span of the waiter's trace created the digest.
func TestCopyLogsFollowTheirSpans(t *testing.T) {
	in := cpLogs(
		cpLog(cpRunCall, "on the call", stringAttr(otel.DagDigestAttr, "sha256:x")),
		cpLog(cpSpanID(1), "on a child", stringAttr(otel.StdioStreamAttr, "stdout"), stringAttr(telemetryattrs.TelemetryOriginClientIDAttr, "run-client")),
		cpLog(nil, "on no span"),
	)

	out := CopyLogs(in, cpTarget())

	require.Len(t, out, 1)
	records := out[0].ScopeLogs[0].LogRecords
	require.Len(t, records, 2, "a record of no span is dropped")
	require.Equal(t, cpWaiterCall, records[0].SpanId)
	require.Equal(t, CopySpanID(cpSpanID(1), cpWaiterCall), records[1].SpanId)
	for _, rec := range records {
		require.Equal(t, cpWaiterTrace, rec.TraceId)
	}
	require.Equal(t, "on a child", records[1].Body.GetStringValue())
	require.ElementsMatch(t, []string{otel.StdioStreamAttr, telemetryattrs.TelemetryCopyAttr}, cpKeys(records[1].Attributes))
	require.ElementsMatch(t, []string{telemetryattrs.TelemetryCopyAttr}, cpKeys(records[0].Attributes))
	require.True(t, proto.Equal(cpTarget().Resource, out[0].Resource))
}

// A call payload record is copied for the frame it carries: it keeps its body
// and what names it, and takes the waiter's trace and resource, so the waiter's
// session delivers it as it does a frame its own client emitted. It belongs to
// the waiter's call, since a store's log row needs a span of its trace.
func TestCopyCallPayloadsKeepTheFrameAndNothingOfTheRun(t *testing.T) {
	rec := &logspb.LogRecord{
		TraceId: cpRunTrace,
		SpanId:  cpSpanID(1),
		Body:    &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte{1, 2, 3}}},
		Attributes: cpAttrs(
			stringAttr(otel.ContentTypeAttr, telemetryattrs.CallPayloadContentType),
			stringAttr(telemetryattrs.CallPayloadDigestAttr, "sha256:abc"),
			stringAttr(telemetryattrs.TelemetryOriginClientIDAttr, "run-client"),
		),
	}

	out := CopyCallPayloads(cpLogs(rec), cpTarget())

	require.Len(t, out, 1)
	got := out[0].ScopeLogs[0].LogRecords[0]
	require.Equal(t, []byte{1, 2, 3}, got.Body.GetBytesValue())
	require.Equal(t, cpWaiterTrace, got.TraceId)
	require.Equal(t, cpWaiterCall, got.SpanId)
	require.ElementsMatch(t, []string{otel.ContentTypeAttr, telemetryattrs.CallPayloadDigestAttr}, cpKeys(got.Attributes))
	require.True(t, proto.Equal(cpTarget().Resource, out[0].Resource))
}

// A copy that stops ends the spans it holds open where it stopped, and marks
// them cut off when the span it copies did not end there.
func TestEndCopyEndsAnOpenSnapshotWhereTheCopyStopped(t *testing.T) {
	open := cpSpan(cpSpanID(1), cpRunCall, "exec")
	open.EndTimeUnixNano = uint64(1<<64 - 1) // a live snapshot's unset end reads as a time before its start
	require.True(t, SpanOpen(open))
	require.False(t, SpanOpen(cpSpan(cpSpanID(2), cpRunCall, "ended")))

	plain := EndCopy(open, 50, false)
	cut := EndCopy(open, 50, true)

	require.False(t, SpanOpen(plain))
	require.EqualValues(t, 50, plain.EndTimeUnixNano)
	require.Nil(t, cpAttr(plain, telemetryattrs.TelemetryCopyCutAttr))
	require.True(t, cpAttr(cut, telemetryattrs.TelemetryCopyCutAttr).GetBoolValue())
	require.True(t, SpanOpen(open), "the snapshot it ends is not changed")
}

// A copy ends where it stops by the wall clock of the engine, which can read
// earlier than the start of a span it follows if the clock stepped back. A
// snapshot that ends before it starts reads as open, so the copy would stay
// open in every view: it ends no earlier than it started.
func TestEndCopyNeverEndsBeforeItStarted(t *testing.T) {
	open := cpSpan(cpSpanID(1), cpRunCall, "exec")
	open.StartTimeUnixNano = 100
	open.EndTimeUnixNano = uint64(1<<64 - 1)
	require.True(t, SpanOpen(open))

	for _, cut := range []bool{false, true} {
		ended := EndCopy(open, 40, cut)

		require.False(t, SpanOpen(ended), "ending at a time before the span's start leaves it open (cut %v)", cut)
		require.EqualValues(t, 100, ended.EndTimeUnixNano)
	}
}

func TestCopyLimitSpanHangsBeneathTheWaitersCall(t *testing.T) {
	span := CopyLimitSpan(cpTarget(), 70)

	require.Equal(t, cpWaiterCall, span.ParentSpanId)
	require.Equal(t, cpWaiterTrace, span.TraceId)
	require.True(t, cpAttr(span, telemetryattrs.TelemetryCopyAttr).GetBoolValue())
	require.True(t, cpAttr(span, telemetryattrs.TelemetryCopyCutAttr).GetBoolValue())
	require.False(t, SpanOpen(span))
}

// What hangs directly on the run's attribution span hangs on the waiter's own,
// as real children, and what hangs deeper keeps its copied parents. The
// attribution span is not copied, since the waiter's stands for it. A target
// that follows no attribution span copies a span of the run's like any other.
func TestCopySpansHangWhatIsOnTheAttributionSpanOnTheWaitersOwn(t *testing.T) {
	request, exec, call := cpSpanID(1), cpSpanID(2), cpSpanID(3)
	in := cpSpans(
		cpSpan(cpRunAttribution, nil, "HelloWithChecks.slowCheck"),
		cpSpan(request, cpRunAttribution, "POST /query"),
		cpSpan(exec, request, "Container.withExec"),
		cpSpan(call, cpRunCall, "Container.from"),
	)

	out := CopySpans(in, cpAttributedTarget())

	require.Len(t, out, 1)
	byName := map[string]*tracepb.Span{}
	for _, s := range out[0].ScopeSpans[0].Spans {
		byName[s.Name] = s
	}
	require.NotContains(t, byName, "HelloWithChecks.slowCheck", "the waiter's own attribution span stands for it")
	require.Len(t, byName, 3)
	require.Equal(t, cpWaiterAttribution, byName["POST /query"].ParentSpanId, "a real parent, not the copy of a span")
	require.Equal(t, CopySpanID(request, cpWaiterCall), byName["POST /query"].SpanId)
	require.Equal(t, byName["POST /query"].SpanId, byName["Container.withExec"].ParentSpanId)
	require.Equal(t, cpWaiterCall, byName["Container.from"].ParentSpanId, "the call's own children still hang on the waiter's call")

	plain := CopySpans(in, cpTarget())
	copied := map[string]*tracepb.Span{}
	for _, s := range plain[0].ScopeSpans[0].Spans {
		copied[s.Name] = s
	}
	require.Contains(t, copied, "HelloWithChecks.slowCheck", "without an attribution span, it is a span like another")
	require.Equal(t, CopySpanID(cpRunAttribution, cpWaiterCall), copied["POST /query"].ParentSpanId)
}

// A record of the attribution span goes to the waiter's own, except the end of
// a stream: the waiter's span has streams of its own, which it ends itself. The
// end of a stream of any other span is copied with that span.
func TestCopyLogsOfTheAttributionSpanGoToTheWaitersOwnAndNeverEndItsStreams(t *testing.T) {
	in := cpLogs(
		cpLog(cpRunAttribution, "the function's output", stringAttr(otel.StdioStreamAttr, "stdout")),
		cpLog(cpRunAttribution, "", trueAttr(otel.StdioEOFAttr)),
		cpLog(cpSpanID(1), "", trueAttr(otel.StdioEOFAttr)),
		cpLog(cpRunCall, "", trueAttr(otel.StdioEOFAttr)),
	)

	out := CopyLogs(in, cpAttributedTarget())

	require.Len(t, out, 1)
	records := out[0].ScopeLogs[0].LogRecords
	require.Len(t, records, 3)
	require.Equal(t, cpWaiterAttribution, records[0].SpanId)
	require.Equal(t, "the function's output", records[0].Body.GetStringValue())
	require.Equal(t, CopySpanID(cpSpanID(1), cpWaiterCall), records[1].SpanId, "a child's stream ends with the child")
	require.Equal(t, cpWaiterCall, records[2].SpanId, "the call's stream ends with the call")

	plain := CopyLogs(in, cpTarget())
	require.Len(t, plain[0].ScopeLogs[0].LogRecords, 4, "without an attribution span, a record is a record of a span")
}
