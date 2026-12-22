package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"

	otel "github.com/dagger/otel-go"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/engine/telemetryattrs"
)

// Copies of a run's telemetry.
//
// A call that waits on the run of another session shows what the run does,
// under the waiter's own call. The run's spans and logs are copied into the
// waiter's trace as if the waiter's client had emitted them, and these
// functions rewrite them for that.
//
// A copy is for display only. It is never the evidence of anything the engine
// reads from spans: the cache of the run is the producer's, a check the run
// made was the producer's, and the profile the run belongs to is the
// producer's. So a copy keeps only the attributes a viewer draws from (the
// allowlists below) and drops every other, and the engine's readers of
// evidence skip what carries telemetryattrs.TelemetryCopyAttr. A new
// attribute is dropped from copies until it is listed, which a copy that
// fails to draw shows, and not the other way around.

// CopyTarget is where a run's telemetry is copied: the call of a session that
// waits on the run.
type CopyTarget struct {
	// TraceID is the trace of the waiter's call, and CallSpanID the span of
	// the call, which is the parent of the copies.
	TraceID    []byte
	CallSpanID []byte
	// SourceCallSpanID is the span of the run's own call, in the trace of the
	// run. It is not copied: the waiter's call stands for it, and what is
	// beneath it is copied beneath CallSpanID.
	SourceCallSpanID []byte
	// SourceAttributionSpanID and AttributionSpanID are set when the copy also
	// follows the span that the run's output is attributed to (a check's own
	// span, which a check function's output hangs beneath instead of beneath its
	// call). SourceAttributionSpanID is that span in the run's trace, and
	// AttributionSpanID the waiter's own, which stands for it: the spans and
	// logs that hang directly on it are copied directly onto the waiter's, as
	// real children and not beneath a copy. Neither span is copied, and nor is
	// the end of the output stream, which is the waiter's span's own to say.
	SourceAttributionSpanID []byte
	AttributionSpanID       []byte
	// Resource replaces the resource of every copy. The copies carry the
	// waiter's own, never the run's, so nothing of the run's session, client
	// or host reaches the waiter's trace.
	Resource *resourcepb.Resource
}

// isAttribution reports whether id is the attribution span of the run, when the
// copy follows one.
func (t CopyTarget) isAttribution(id []byte) bool {
	return len(t.AttributionSpanID) > 0 && bytes.Equal(id, t.SourceAttributionSpanID)
}

// CopySpanID is the ID of the copy that the call span callSpan holds of the
// span orig. It is derived, so the copies of one waiter never collide with the
// originals, with the copies of another waiter, or with the copies of another
// call of the same waiter, and a copy has the same ID each time it is made.
func CopySpanID(orig, callSpan []byte) []byte {
	h := sha256.New()
	h.Write([]byte(telemetryattrs.TelemetryCopyAttr))
	h.Write(callSpan)
	h.Write(orig)
	return h.Sum(nil)[:8]
}

// copiedSpanAttrs are the attributes of a span that its copy keeps: what a
// viewer draws a row from (its call, its place in the interface and its
// state). The cache decision of the span, the profile's marks, the checks,
// tests and generators it reports, the services, agents and models it shows,
// the module and engine it ran in, and the origin the engine routes it by
// stay with the original.
var copiedSpanAttrs = setOf(
	otel.DagCallAttr,
	otel.DagCallScopeAttr,
	otel.DagDigestAttr,
	otel.CanceledAttr,
	otel.PendingAttr,
	telemetryattrs.DagBlockedAttr,
	telemetryattrs.DagLeftRunningAttr,
	telemetryattrs.DagPartialAttr,
	otel.UIInternalAttr,
	otel.UIRevealAttr,
	otel.UIBoundaryAttr,
	otel.UIActorEmojiAttr,
	otel.UIMessageAttr,
	otel.UIEncapsulateAttr,
	otel.UIEncapsulatedAttr,
	otel.UIPassthroughAttr,
	otel.UIRollUpLogsAttr,
	otel.UIRollUpSpansAttr,
	telemetryattrs.UIFunctionPlumbingAttr,
	telemetryattrs.WaitSessionAttr,
	"rpc.service",
	// Why the output of a copied span stopped, which a copy of a copy keeps: the
	// first copy has no status of its own, and ended where it was cut off, so the
	// second would show neither otherwise.
	telemetryattrs.TelemetryCopyCutAttr,
	telemetryattrs.TelemetryCopyErrorAttr,
)

// copiedLogAttrs are the attributes of a log record that its copy keeps: the
// stream it is of. A record's digest is not kept: dagui routes a record that
// carries one to the span that created the digest in the trace, and the span
// of a copy is where its record belongs.
var copiedLogAttrs = setOf(
	otel.StdioStreamAttr,
	otel.StdioEOFAttr,
	otel.LogsVerboseAttr,
)

func setOf(keys ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

// CopySpans returns the spans of in as the target holds them. The spans of in
// are the run's own call's descendants and the call itself, which is dropped,
// as the target describes, and, when the target follows an attribution span,
// the descendants of that span, and the span, which is dropped as well. in is
// not changed.
//
//nolint:dupl // symmetric with CopyLogs; the two walk different protobuf types, and sharing would hide which rewrites what
func CopySpans(in []*tracepb.ResourceSpans, t CopyTarget) []*tracepb.ResourceSpans {
	var out []*tracepb.ResourceSpans
	for _, rs := range in {
		var scopes []*tracepb.ScopeSpans
		for _, ss := range rs.GetScopeSpans() {
			var spans []*tracepb.Span
			for _, span := range ss.GetSpans() {
				if cp := copySpan(span, t); cp != nil {
					spans = append(spans, cp)
				}
			}
			if len(spans) == 0 {
				continue
			}
			scopes = append(scopes, &tracepb.ScopeSpans{
				Scope:     copyScope(ss.GetScope()),
				Spans:     spans,
				SchemaUrl: ss.GetSchemaUrl(),
			})
		}
		if len(scopes) == 0 {
			continue
		}
		out = append(out, &tracepb.ResourceSpans{
			Resource:   t.Resource,
			ScopeSpans: scopes,
			SchemaUrl:  rs.GetSchemaUrl(),
		})
	}
	return out
}

func copySpan(span *tracepb.Span, t CopyTarget) *tracepb.Span {
	id := span.GetSpanId()
	if len(id) == 0 || bytes.Equal(id, t.SourceCallSpanID) || t.isAttribution(id) {
		return nil
	}
	parent := t.CallSpanID
	if p := span.GetParentSpanId(); len(p) > 0 && !bytes.Equal(p, t.SourceCallSpanID) {
		if t.isAttribution(p) {
			parent = t.AttributionSpanID
		} else {
			parent = CopySpanID(p, t.CallSpanID)
		}
	}
	attrs := make([]*commonpb.KeyValue, 0, len(span.GetAttributes())+3)
	for _, kv := range span.GetAttributes() {
		if _, ok := copiedSpanAttrs[kv.GetKey()]; ok {
			attrs = append(attrs, kv)
		}
	}
	attrs = append(attrs,
		trueAttr(telemetryattrs.TelemetryCopyAttr),
		stringAttr(telemetryattrs.TelemetryCopyOfAttr, hex.EncodeToString(id)),
	)
	// The run's failure is not passed to the calls that waited on it, and a
	// copy with its status would pass it. The text stays for a reader of the
	// copy. The attribute is the mark of the failure, so it is set for every
	// failure, as a span can fail with no message (a workload transfer does).
	if st := span.GetStatus(); st.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		attrs = append(attrs, stringAttr(telemetryattrs.TelemetryCopyErrorAttr, st.GetMessage()))
	}
	return &tracepb.Span{
		TraceId:           t.TraceID,
		SpanId:            CopySpanID(id, t.CallSpanID),
		ParentSpanId:      parent,
		Flags:             span.GetFlags(),
		Name:              span.GetName(),
		Kind:              span.GetKind(),
		StartTimeUnixNano: span.GetStartTimeUnixNano(),
		EndTimeUnixNano:   span.GetEndTimeUnixNano(),
		Attributes:        attrs,
	}
}

// CopyLogs returns the log records of in as the target holds them. A record of
// a span the copy does not hold, or of none, is dropped by the caller's choice
// of what it passes. A record of the run's own call is the target's call's, and
// one of the run's attribution span, when the target follows it, the waiter's
// attribution span's, except for the end of a stream. in is not changed.
//
//nolint:dupl // symmetric with CopySpans; the two walk different protobuf types, and sharing would hide which rewrites what
func CopyLogs(in []*logspb.ResourceLogs, t CopyTarget) []*logspb.ResourceLogs {
	var out []*logspb.ResourceLogs
	for _, rl := range in {
		var scopes []*logspb.ScopeLogs
		for _, sl := range rl.GetScopeLogs() {
			var records []*logspb.LogRecord
			for _, rec := range sl.GetLogRecords() {
				if cp := copyLogRecord(rec, t); cp != nil {
					records = append(records, cp)
				}
			}
			if len(records) == 0 {
				continue
			}
			scopes = append(scopes, &logspb.ScopeLogs{
				Scope:      copyScope(sl.GetScope()),
				LogRecords: records,
				SchemaUrl:  sl.GetSchemaUrl(),
			})
		}
		if len(scopes) == 0 {
			continue
		}
		out = append(out, &logspb.ResourceLogs{
			Resource:  t.Resource,
			ScopeLogs: scopes,
			SchemaUrl: rl.GetSchemaUrl(),
		})
	}
	return out
}

func copyLogRecord(rec *logspb.LogRecord, t CopyTarget) *logspb.LogRecord {
	id := rec.GetSpanId()
	if len(id) == 0 {
		return nil
	}
	span := t.CallSpanID
	switch {
	case bytes.Equal(id, t.SourceCallSpanID):
	case t.isAttribution(id):
		// The run closes the streams of its span. The waiter's span has streams
		// of its own, which it closes itself, so a stream that ended there is
		// not ended here.
		if endsStream(rec) {
			return nil
		}
		span = t.AttributionSpanID
	default:
		span = CopySpanID(id, t.CallSpanID)
	}
	attrs := make([]*commonpb.KeyValue, 0, len(rec.GetAttributes())+1)
	for _, kv := range rec.GetAttributes() {
		if _, ok := copiedLogAttrs[kv.GetKey()]; ok {
			attrs = append(attrs, kv)
		}
	}
	attrs = append(attrs, trueAttr(telemetryattrs.TelemetryCopyAttr))
	return &logspb.LogRecord{
		TimeUnixNano:         rec.GetTimeUnixNano(),
		ObservedTimeUnixNano: rec.GetObservedTimeUnixNano(),
		SeverityNumber:       rec.GetSeverityNumber(),
		SeverityText:         rec.GetSeverityText(),
		Body:                 rec.GetBody(),
		Attributes:           attrs,
		Flags:                rec.GetFlags(),
		TraceId:              t.TraceID,
		SpanId:               span,
	}
}

// endsStream reports whether rec ends a stream of its span, which is the record
// that a span's stdio emits, with no text, when it is closed.
func endsStream(rec *logspb.LogRecord) bool {
	for _, kv := range rec.GetAttributes() {
		if kv.GetKey() == otel.StdioEOFAttr {
			return kv.GetValue().GetBoolValue()
		}
	}
	return false
}

// copyScope is scope without its attributes: the library that made a span,
// and no more.
func copyScope(scope *commonpb.InstrumentationScope) *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: scope.GetName(), Version: scope.GetVersion()}
}

// copiedPayloadAttrs are the attributes of a call payload record that its copy
// keeps: what marks the record as a payload and names it.
var copiedPayloadAttrs = setOf(
	otel.ContentTypeAttr,
	telemetryattrs.CallPayloadDigestAttr,
)

// CopyCallPayloads returns the call payload records of in as the target holds
// them. The target's session claims and delivers a payload as it does one that
// its own client emitted, so a record keeps its body and what names it, and takes
// the target's trace and resource. A record that a store keeps needs a span, as
// a reader that reads it back (clientdb.LogsToPB) drops one without, and none of
// the run's spans is the target's, so it is the target's call's. in is not
// changed.
func CopyCallPayloads(in []*logspb.ResourceLogs, t CopyTarget) []*logspb.ResourceLogs {
	var out []*logspb.ResourceLogs
	for _, rl := range in {
		var scopes []*logspb.ScopeLogs
		for _, sl := range rl.GetScopeLogs() {
			var records []*logspb.LogRecord
			for _, rec := range sl.GetLogRecords() {
				attrs := make([]*commonpb.KeyValue, 0, 2)
				for _, kv := range rec.GetAttributes() {
					if _, ok := copiedPayloadAttrs[kv.GetKey()]; ok {
						attrs = append(attrs, kv)
					}
				}
				records = append(records, &logspb.LogRecord{
					TimeUnixNano:         rec.GetTimeUnixNano(),
					ObservedTimeUnixNano: rec.GetObservedTimeUnixNano(),
					Body:                 rec.GetBody(),
					Attributes:           attrs,
					TraceId:              t.TraceID,
					SpanId:               t.CallSpanID,
				})
			}
			if len(records) > 0 {
				scopes = append(scopes, &logspb.ScopeLogs{Scope: copyScope(sl.GetScope()), LogRecords: records, SchemaUrl: sl.GetSchemaUrl()})
			}
		}
		if len(scopes) > 0 {
			out = append(out, &logspb.ResourceLogs{Resource: t.Resource, ScopeLogs: scopes, SchemaUrl: rl.GetSchemaUrl()})
		}
	}
	return out
}

func trueAttr(key string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}}
}

func stringAttr(key, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// SpanOpen reports whether a snapshot is of a span that has not ended. A live
// snapshot's unset end reads as a time before its start.
func SpanOpen(span *tracepb.Span) bool {
	return int64(span.GetEndTimeUnixNano()) < int64(span.GetStartTimeUnixNano())
}

// EndCopy returns a snapshot of a copied span as it ends at endNano, where its
// copy stops. With cut it is marked as cut off: the span it copies did not end
// there, or has not yet. The span ends no earlier than it started, which the
// clock of the engine can read if it stepped back: a snapshot that ends before
// it starts reads as open (SpanOpen), so the copy would never end.
func EndCopy(span *tracepb.Span, endNano uint64, cut bool) *tracepb.Span {
	ended := proto.Clone(span).(*tracepb.Span)
	if start := span.GetStartTimeUnixNano(); endNano < start {
		endNano = start
	}
	ended.EndTimeUnixNano = endNano
	if cut {
		ended.Attributes = append(ended.Attributes, trueAttr(telemetryattrs.TelemetryCopyCutAttr))
	}
	return ended
}

// limitSpanKey stands for the span that says a copy was limited, in the
// derivation of its ID.
var limitSpanKey = []byte("copy-limit")

// CopyLimitSpan is the span that a copy that reached its size limit ends with,
// beneath the waiter's call: the rest of the run's telemetry is not copied.
func CopyLimitSpan(t CopyTarget, nowNano uint64) *tracepb.Span {
	return &tracepb.Span{
		TraceId:           t.TraceID,
		SpanId:            CopySpanID(limitSpanKey, t.CallSpanID),
		ParentSpanId:      t.CallSpanID,
		Name:              "the rest of the run is not shown here",
		StartTimeUnixNano: nowNano,
		EndTimeUnixNano:   nowNano,
		Attributes: []*commonpb.KeyValue{
			trueAttr(telemetryattrs.TelemetryCopyAttr),
			trueAttr(telemetryattrs.TelemetryCopyCutAttr),
		},
	}
}
