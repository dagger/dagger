package server

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

var (
	rcRunTrace    = trace.TraceID{1}
	rcWaiterTrace = trace.TraceID{2}
	rcRunCall     = trace.SpanID{0xc1}
	rcWaiterCall  = trace.SpanID{0xb1}
	rcRunResource = resource.NewSchemaless(
		attribute.String(telemetryattrs.EngineSessionAttr, "run-session"),
		attribute.String("host.name", "run-host"),
	)
)

// rcLimitSpan is the name of the span that says a copy reached its limit.
const rcLimitSpan = "the rest of the run is not shown here"

// runCopyEnv is one engine's sessions of a run and of a waiter that follows it,
// each with a client and a store of its own.
type runCopyEnv struct {
	t       *testing.T
	srv     *Server
	run     *daggerSession
	runCtx  context.Context
	waitCtx context.Context
}

func newRunCopyEnv(t *testing.T) *runCopyEnv {
	t.Helper()
	srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
	srv.telemetryPubSub = NewPubSub(srv)
	srv.daggerSessions = map[string]*daggerSession{}
	for _, c := range []struct{ session, client string }{{"run", "rclient"}, {"waiter", "wclient"}} {
		sess := &daggerSession{sessionID: c.session, clientRecords: map[string]*clientRecord{}}
		sess.telemetryPubSub = srv.telemetryPubSub
		sess.clientRecords[c.client] = &clientRecord{daggerSession: sess, clientID: c.client}
		sess.spanExporter = sessionSpanExporter{sess: sess, ps: srv.telemetryPubSub}
		sess.logExporter = sessionLogExporter{sess: sess, ps: srv.telemetryPubSub}
		sess.state.Store(sessionStateInitialized)
		srv.daggerSessions[c.session] = sess
	}
	return &runCopyEnv{
		t:       t,
		srv:     srv,
		run:     srv.daggerSessions["run"],
		runCtx:  engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: "run", ClientID: "rclient"}),
		waitCtx: engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: "waiter", ClientID: "wclient"}),
	}
}

type rcSpan struct {
	id, parent trace.SpanID
	name       string
	ended      bool
	failed     bool
	attrs      []attribute.KeyValue
}

// emit has the run's client export spans, as it does while the run goes on.
func (e *runCopyEnv) emit(spans ...rcSpan) {
	e.t.Helper()
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		stub := tracetest.SpanStub{
			Name:                 s.name,
			SpanContext:          trace.NewSpanContext(trace.SpanContextConfig{TraceID: rcRunTrace, SpanID: s.id, TraceFlags: trace.FlagsSampled}),
			StartTime:            time.Unix(100, 0),
			Attributes:           s.attrs,
			Resource:             rcRunResource,
			InstrumentationScope: instrumentation.Scope{Name: "dagger.io/core"},
		}
		if s.parent.IsValid() {
			stub.Parent = trace.NewSpanContext(trace.SpanContextConfig{TraceID: rcRunTrace, SpanID: s.parent, TraceFlags: trace.FlagsSampled})
		}
		if s.ended {
			stub.EndTime = time.Unix(200, 0)
		}
		if s.failed {
			stub.Status = sdktrace.Status{Code: codes.Error, Description: "it failed"}
		}
		out = append(out, stub.Snapshot())
	}
	require.NoError(e.t, e.run.postedSpanExporter("rclient").ExportSpans(e.runCtx, out))
}

// rcLogRecord is a log record of a span, with the body and attributes given.
func rcLogRecord(t *testing.T, span trace.SpanID, body attribute.Value, attrs ...attribute.KeyValue) sdklog.Record {
	t.Helper()
	capture := new(callPayloadRecordCapture)
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
	record := otellog.Record{}
	record.SetTimestamp(time.Now())
	record.SetBody(body)
	record.AddAttributes(attrs...)
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: rcRunTrace, SpanID: span}))
	provider.Logger("test.core").Emit(ctx, record)
	require.NoError(t, provider.Shutdown(context.Background()))
	require.Len(t, capture.records, 1)
	return capture.records[0]
}

// log has the run's client export a line of a span's output.
func (e *runCopyEnv) log(span trace.SpanID, line string) {
	e.t.Helper()
	rec := rcLogRecord(e.t, span, attribute.StringValue(line), attribute.Int(telemetry.StdioStreamAttr, 1))
	require.NoError(e.t, e.run.postedLogExporter("rclient").Export(e.runCtx, []sdklog.Record{rec}))
}

// payload has the run's client export the frame of a call as a payload log.
func (e *runCopyEnv) payload(body []byte, callDigest string) {
	e.t.Helper()
	rec := rcLogRecord(e.t, rcRunCall, attribute.ByteSliceValue(body),
		attribute.String(telemetry.ContentTypeAttr, telemetryattrs.CallPayloadContentType),
		attribute.String(telemetryattrs.CallPayloadDigestAttr, callDigest))
	require.NoError(e.t, e.run.postedLogExporter("rclient").Export(e.runCtx, []sdklog.Record{rec}))
}

// follow begins the run, at the span of its call, and has the waiter follow it,
// at the span of the waiter's own call.
func (e *runCopyEnv) follow() dagql.RunTelemetryCopy {
	e.t.Helper()
	return e.followAttributed(trace.SpanID{}, trace.SpanID{})
}

// followAttributed is follow for a call whose output hangs on a span of its
// own, which is runAttribution in the run's trace and waiterAttribution in the
// waiter's. A zero span ID says the call has none.
func (e *runCopyEnv) followAttributed(runAttribution, waiterAttribution trace.SpanID) dagql.RunTelemetryCopy {
	e.t.Helper()
	spans := func(traceID trace.TraceID, call, attribution trace.SpanID) dagql.RunSpans {
		out := dagql.RunSpans{Call: trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: call, TraceFlags: trace.FlagsSampled})}
		if attribution.IsValid() {
			out.Attribution = trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: attribution, TraceFlags: trace.FlagsSampled})
		}
		return out
	}
	src := runTelemetry{srv: e.srv}.BeginRun(e.runCtx, spans(rcRunTrace, rcRunCall, runAttribution))
	require.NotNil(e.t, src)
	cp := src.Follow(e.waitCtx, spans(rcWaiterTrace, rcWaiterCall, waiterAttribution))
	require.NotNil(e.t, cp)
	return cp
}

// waiterRows is what the waiter's client's store holds, or an error, which a
// caller that polls may keep polling through.
func (e *runCopyEnv) waiterRows() ([]clientdb.Span, []clientdb.Log, error) {
	db, err := e.srv.clientDBs.Open(e.t.Context(), "wclient")
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	spans, err := db.Read().SelectSpansSince(e.t.Context(), clientdb.SelectSpansSinceParams{Limit: 100_000})
	if err != nil {
		return nil, nil, err
	}
	logs, err := db.Read().SelectLogsSince(e.t.Context(), clientdb.SelectLogsSinceParams{Limit: 100_000})
	return spans, logs, err
}

// never fails the test if the condition is true at any of its polls, which
// begin at once and then follow each other tick apart until d has passed. It
// polls on the test's own goroutine, so that no poll is still reading the
// waiter's store when it returns. require.Never cannot promise that: it returns
// at its deadline while the poll it started last goes on, and a poll that runs
// late can open the store again as the cleanup of t.TempDir removes the store's
// files, which makes that cleanup fail.
func (e *runCopyEnv) never(d, tick time.Duration, condition func() bool, msg string) {
	e.t.Helper()
	deadline := time.Now().Add(d)
	for {
		require.False(e.t, condition(), msg)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		time.Sleep(min(tick, remaining))
	}
}

// awaitCopied waits until the waiter's store holds a span of each name.
func (e *runCopyEnv) awaitCopied(names ...string) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		spans, _, err := e.waiterRows()
		if err != nil {
			return false
		}
		have := map[string]bool{}
		for _, s := range spans {
			have[s.Name] = true
		}
		for _, name := range names {
			if !have[name] {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the waiter's store did not receive %v", names)
}

// newest is the latest snapshot in the waiter's store of each span, by name.
func (e *runCopyEnv) newest() map[string]clientdb.Span {
	e.t.Helper()
	spans, _, err := e.waiterRows()
	require.NoError(e.t, err)
	newest := map[string]clientdb.Span{}
	for _, s := range spans {
		newest[s.Name] = s
	}
	return newest
}

// deliveredFrames are the digests of the call frames that reached the waiter's
// store as payload logs, in the waiter's trace and beneath the waiter's call,
// which a reader needs.
func (e *runCopyEnv) deliveredFrames() []string {
	e.t.Helper()
	_, logs, err := e.waiterRows()
	require.NoError(e.t, err)
	var delivered []string
	for _, l := range logs {
		rec := clientdb.LogsToPB([]clientdb.Log{l})[0].GetScopeLogs()[0].GetLogRecords()[0]
		var contentType, frame string
		for _, kv := range rec.GetAttributes() {
			switch kv.GetKey() {
			case telemetry.ContentTypeAttr:
				contentType = kv.GetValue().GetStringValue()
			case telemetryattrs.CallPayloadDigestAttr:
				frame = kv.GetValue().GetStringValue()
			}
		}
		if contentType != telemetryattrs.CallPayloadContentType {
			continue
		}
		require.Equal(e.t, rcWaiterTrace.String(), l.TraceID.String)
		require.Equal(e.t, rcWaiterCall.String(), l.SpanID.String, "a frame's record belongs to the waiter's call, which a reader needs")
		delivered = append(delivered, frame)
	}
	return delivered
}

// copier is the state of a copy of the run's subtree into the waiter's store,
// without the goroutine that drives it, to step it by hand.
func (e *runCopyEnv) copier() *runCopier {
	e.t.Helper()
	db, err := e.srv.clientDBs.Open(e.t.Context(), "rclient")
	require.NoError(e.t, err)
	e.t.Cleanup(func() { _ = db.Close() })
	waiter := e.srv.daggerSessions["waiter"]
	return &runCopier{
		c:     &runCopy{},
		db:    db,
		trace: rcRunTrace.String(),
		target: enginetel.CopyTarget{
			TraceID:          rcWaiterTrace[:],
			CallSpanID:       rcWaiterCall[:],
			SourceCallSpanID: rcRunCall[:],
			Resource:         telemetry.ResourcePtrToPB(rcRunResource),
		},
		spans:        waiter.postedSpanExporter("wclient"),
		logs:         waiter.postedLogExporter("wclient"),
		waiterStores: &callPayloadDeliveryStore{session: waiter, targets: []string{"wclient"}},
		open:         map[string]openCopy{},
		pending:      map[string]struct{}{},
		delivered:    map[string]struct{}{},
	}
}

func rcPB(t *testing.T, row clientdb.Span) *tracepb.Span {
	t.Helper()
	rss := clientdb.SpansToPB([]clientdb.Span{row})
	require.Len(t, rss, 1)
	require.Len(t, rss[0].GetScopeSpans(), 1)
	require.Len(t, rss[0].GetScopeSpans()[0].GetSpans(), 1)
	return rss[0].GetScopeSpans()[0].GetSpans()[0]
}

func rcAttrs(t *testing.T, row clientdb.Span) map[string]*otlpcommonv1.AnyValue {
	t.Helper()
	attrs := map[string]*otlpcommonv1.AnyValue{}
	for _, kv := range rcPB(t, row).GetAttributes() {
		attrs[kv.GetKey()] = kv.GetValue()
	}
	return attrs
}

func rcCopyID(orig trace.SpanID) string {
	return trace.SpanID(enginetel.CopySpanID(orig[:], rcWaiterCall[:])).String()
}

// A waiter's store holds the spans and logs beneath the run's call as the run
// emits them, in the waiter's trace and beneath the waiter's call, and holds
// nothing of the run's call, of what else the run's client emitted, or of the
// run's session. What was still open when the run ended ends with the copy.
func TestRunCopyHoldsTheRunsSubtreeInTheWaitersTrace(t *testing.T) {
	e := newRunCopyEnv(t)
	child, grandchild, unrelated := trace.SpanID{0xe1}, trace.SpanID{0xf1}, trace.SpanID{0xd1}
	e.emit(
		rcSpan{id: rcRunCall, name: "Project.build"},
		rcSpan{id: child, parent: rcRunCall, name: "Container.from", ended: true, failed: true, attrs: []attribute.KeyValue{
			attribute.String(telemetryattrs.CacheOutcomeAttr, "hit"),
			attribute.Bool(telemetry.UIInternalAttr, true),
			attribute.String(telemetryattrs.WcprofProducerAttr, "a producer"),
		}},
		rcSpan{id: unrelated, parent: trace.SpanID{0xaa}, name: "Elsewhere"},
	)
	cp := e.follow()
	e.awaitCopied("Container.from") // while the run goes on, before anything stops

	e.emit(rcSpan{id: grandchild, parent: child, name: "exec"})
	e.log(grandchild, "hello")
	e.log(unrelated, "not the run's")
	cp.Stop(t.Context(), true)

	newest := e.newest()
	require.NotContains(t, newest, "Project.build", "the run's own call is the waiter's call")
	require.NotContains(t, newest, "Elsewhere")
	from, exec := newest["Container.from"], newest["exec"]
	require.Equal(t, rcWaiterTrace.String(), from.TraceID)
	require.Equal(t, rcWaiterCall.String(), from.ParentSpanID.String, "a child of the run's call hangs beneath the waiter's call")
	require.Equal(t, rcCopyID(child), from.SpanID)
	require.Equal(t, rcCopyID(child), exec.ParentSpanID.String, "deeper spans keep their copied parents")
	require.Equal(t, tracepb.Status_STATUS_CODE_UNSET, rcPB(t, from).GetStatus().GetCode(), "the run's failure is not passed to the waiter")
	require.False(t, enginetel.SpanOpen(rcPB(t, exec)), "what the run left open ends with the copy")
	require.NotContains(t, rcAttrs(t, exec), telemetryattrs.TelemetryCopyCutAttr, "the run's end was reached")
	fromAttrs := rcAttrs(t, from)
	require.True(t, fromAttrs[telemetryattrs.TelemetryCopyAttr].GetBoolValue())
	require.Contains(t, fromAttrs, telemetry.UIInternalAttr)
	require.NotContains(t, fromAttrs, telemetryattrs.CacheOutcomeAttr)
	require.False(t, reportsToWcprof(from.ReadOnly()), "a copy is not what a program reported to wcprof")
	require.NotContains(t, string(from.Resource), "run-session")
	require.NotContains(t, string(from.Resource), "run-host")
	require.Contains(t, string(from.Resource), "waiter")

	_, logs, err := e.waiterRows()
	require.NoError(t, err)
	require.Len(t, logs, 1, "the log of a span beneath the run's call only")
	require.Equal(t, rcWaiterTrace.String(), logs[0].TraceID.String)
	require.Equal(t, rcCopyID(grandchild), logs[0].SpanID.String)
}

// The run cuts the copy where it excludes the waiter, and what the run emits
// after that never reaches the waiter's store, whenever the copy reads it. What
// was open ends cut off.
func TestRunCopyCutDropsWhatTheRunEmitsAfter(t *testing.T) {
	e := newRunCopyEnv(t)
	first, later := trace.SpanID{0xe1}, trace.SpanID{0xe2}
	e.emit(rcSpan{id: first, parent: rcRunCall, name: "before"})
	cp := e.follow()
	e.awaitCopied("before")

	cp.Cut()
	e.emit(rcSpan{id: later, parent: rcRunCall, name: "after"})
	e.log(first, "after the cut")
	// The copy polls the run's store every NearlyImmediate: it reads what the
	// run emitted after the cut, and posts none of it, before its waiter stops
	// it.
	e.never(500*time.Millisecond, 10*time.Millisecond, func() bool {
		spans, logs, err := e.waiterRows()
		require.NoError(t, err)
		for _, s := range spans {
			if s.Name == "after" {
				return true
			}
		}
		return len(logs) > 0
	}, "the copy posted what the run emitted after it was cut")
	cp.Stop(t.Context(), false)

	newest := e.newest()
	require.NotContains(t, newest, "after")
	before := newest["before"]
	require.False(t, enginetel.SpanOpen(rcPB(t, before)))
	require.True(t, rcAttrs(t, before)[telemetryattrs.TelemetryCopyCutAttr].GetBoolValue(), "the copy ended where the run went on")
	_, logs, err := e.waiterRows()
	require.NoError(t, err)
	require.Empty(t, logs)
}

// A waiter that leaves before the run ends takes what was copied, and no more.
func TestRunCopyOfAWaiterThatLeavesStopsWhereItIs(t *testing.T) {
	e := newRunCopyEnv(t)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "before"})
	cp := e.follow()
	e.awaitCopied("before")

	cp.Stop(t.Context(), false)
	e.emit(rcSpan{id: trace.SpanID{0xe2}, parent: rcRunCall, name: "after"})

	e.never(200*time.Millisecond, 10*time.Millisecond, func() bool {
		_, ok := e.newest()["after"]
		return ok
	}, "a copy that was stopped went on")
	require.True(t, rcAttrs(t, e.newest()["before"])[telemetryattrs.TelemetryCopyCutAttr].GetBoolValue())
}

// A copy that reaches its limit says so, copies no more, and ends what it holds
// open as cut off.
func TestRunCopyStopsAtItsLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		spans int
		bytes int64
		more  func(e *runCopyEnv)
	}{
		"spans": {spans: 3, bytes: 1 << 20, more: func(e *runCopyEnv) {
			e.emit(rcSpan{id: trace.SpanID{0xe3}, parent: rcRunCall, name: "two"}, rcSpan{id: trace.SpanID{0xe4}, parent: rcRunCall, name: "three"})
		}},
		"log bytes": {spans: 1000, bytes: 16, more: func(e *runCopyEnv) {
			e.log(trace.SpanID{0xe1}, "a line of output that is longer than the limit")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// The limits are package variables: no test that sets them runs in parallel.
			spans, bytes := runCopyMaxSpans, runCopyMaxLogBytes
			runCopyMaxSpans, runCopyMaxLogBytes = tc.spans, tc.bytes
			t.Cleanup(func() { runCopyMaxSpans, runCopyMaxLogBytes = spans, bytes })

			e := newRunCopyEnv(t)
			e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "one"}, rcSpan{id: trace.SpanID{0xe2}, parent: rcRunCall, name: "ended", ended: true})
			cp := e.follow()
			e.awaitCopied("one")
			tc.more(e)
			e.awaitCopied(rcLimitSpan)
			e.emit(rcSpan{id: trace.SpanID{0xe5}, parent: rcRunCall, name: "past the limit"})
			cp.Stop(t.Context(), true)

			newest := e.newest()
			require.NotContains(t, newest, "past the limit")
			limit := newest[rcLimitSpan]
			require.Equal(t, rcWaiterCall.String(), limit.ParentSpanID.String)
			require.True(t, rcAttrs(t, limit)[telemetryattrs.TelemetryCopyCutAttr].GetBoolValue())
			one := newest["one"]
			require.False(t, enginetel.SpanOpen(rcPB(t, one)), "the open copy ended with the limit")
			require.True(t, rcAttrs(t, one)[telemetryattrs.TelemetryCopyCutAttr].GetBoolValue())
			require.NotContains(t, rcAttrs(t, newest["ended"]), telemetryattrs.TelemetryCopyCutAttr, "a span that ended is not cut off")
		})
	}
}

// The frame of a copied call, and the frames it references, reach the waiter's
// store as payload logs in the waiter's trace, so the waiter can draw the copy
// with its arguments, though its session never saw them.
func TestRunCopyDeliversTheFramesOfTheCopiedCalls(t *testing.T) {
	e := newRunCopyEnv(t)
	receiverBody, receiverDigest := serverCallPayload(t, "root", "receiver")
	call := &callpbv1.Call{Field: "from", Type: &callpbv1.Type{NamedType: "Container"}, ReceiverDigest: receiverDigest}
	call.Digest = digest.FromString(call.String()).String()
	callBody, err := proto.Marshal(call)
	require.NoError(t, err)

	e.payload(receiverBody, receiverDigest)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagCallAttr, base64.StdEncoding.EncodeToString(callBody)),
		attribute.String(telemetry.DagDigestAttr, call.Digest),
	}})
	cp := e.follow()
	e.awaitCopied("Container.from")
	cp.Stop(t.Context(), true)

	delivered := e.deliveredFrames()
	require.Equal(t, []string{receiverDigest}, delivered,
		"the frame the copied call references, which the waiter never saw: the call's own frame rides its span")
	require.Contains(t, rcAttrs(t, e.newest()["Container.from"]), telemetry.DagCallAttr, "the copy carries its own frame")
}

// A run whose session is gone leaves nothing to copy, and the waiter is not
// held for it.
func TestRunCopyOfARunWhoseSessionIsGoneEndsAtOnce(t *testing.T) {
	e := newRunCopyEnv(t)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "before"})
	e.srv.daggerSessionsMu.Lock()
	delete(e.srv.daggerSessions, "run")
	e.srv.daggerSessionsMu.Unlock()
	cp := e.follow()

	done := make(chan struct{})
	go func() {
		cp.Stop(t.Context(), true)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a copy of a run with no session held its waiter")
	}
	spans, _, err := e.waiterRows()
	require.NoError(t, err)
	require.Empty(t, spans)
}

// A copy carries the frame of a call that its session never made, so the
// remote cache must not read it as the session's own cache decision. A span
// that merely names the marker, or carries another attribute that starts with
// the marker's key, is no copy.
func TestCacheSpanRowIsNoneOfACopy(t *testing.T) {
	t.Parallel()
	boolAttr := func(key string, v bool) *otlpcommonv1.KeyValue {
		return &otlpcommonv1.KeyValue{Key: key, Value: &otlpcommonv1.AnyValue{Value: &otlpcommonv1.AnyValue_BoolValue{BoolValue: v}}}
	}
	row := func(kvs ...*otlpcommonv1.KeyValue) *clientdb.Span {
		b, err := clientdb.MarshalProtoList(kvs)
		require.NoError(t, err)
		return &clientdb.Span{Attributes: b}
	}
	frame := stringAttr(telemetry.DagCallAttr, "a frame")
	require.True(t, cacheSpanRow(row(frame)), "a call's own span is read")
	require.False(t, cacheSpanRow(row(frame, boolAttr(telemetryattrs.TelemetryCopyAttr, true))), "a copy of a call is not")
	require.True(t, cacheSpanRow(row(frame, boolAttr(telemetryattrs.TelemetryCopyAttr, false))), "a span that says it is no copy is read")
	require.True(t, cacheSpanRow(row(frame, stringAttr("note", telemetryattrs.TelemetryCopyAttr))), "the key named in a value is not the marker")
	require.True(t, cacheSpanRow(row(frame, boolAttr(telemetryattrs.TelemetryCopyCutAttr, true))), "a key that starts with the marker's is not the marker")
	require.False(t, cacheSpanRow(row(boolAttr(telemetryattrs.TelemetryCopyAttr, true))), "a copy with no frame is none either")
}

// rcFrame is a call whose frame references another, the receiver's, and the
// frames of both.
func rcFrame(t *testing.T) (call *callpbv1.Call, callBody, receiverBody []byte, receiverDigest string) {
	t.Helper()
	receiverBody, receiverDigest = serverCallPayload(t, "root", "receiver")
	call = &callpbv1.Call{Field: "from", Type: &callpbv1.Type{NamedType: "Container"}, ReceiverDigest: receiverDigest}
	call.Digest = digest.FromString(call.String()).String()
	callBody, err := proto.Marshal(call)
	require.NoError(t, err)
	return call, callBody, receiverBody, receiverDigest
}

// A call whose frame is too large for its span carries only its digest, and the
// frame travels as a payload log (core.maxSpanCallPayloadBytes). The copy still
// delivers that frame, and the frames it references.
func TestRunCopyDeliversTheFramesOfACallThatCarriesOnlyItsDigest(t *testing.T) {
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)

	e.payload(receiverBody, receiverDigest)
	e.payload(callBody, call.Digest)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagDigestAttr, call.Digest),
	}})
	cp := e.follow()
	e.awaitCopied("Container.from")
	cp.Stop(t.Context(), true)

	require.ElementsMatch(t, []string{call.Digest, receiverDigest}, e.deliveredFrames(),
		"the span carries no frame, so the call's own frame is delivered with the one it references")
}

// A frame that the run's store never holds does not keep the copy from ending
// when the waiter received the run's end.
func TestRunCopyOfACallWhoseFrameNeverArrivesEnds(t *testing.T) {
	e := newRunCopyEnv(t)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagDigestAttr, "xxh3:000000000000feed"),
	}})
	cp := e.follow()
	e.awaitCopied("Container.from")

	done := make(chan struct{})
	go func() {
		cp.Stop(t.Context(), true)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a copy of a call whose frame never arrives did not end")
	}
	require.Empty(t, e.deliveredFrames())
}

// A call's frame can arrive after the span that names it, and a frame it
// references after the call's: the copy asks again for the frames it lacks, but
// only once the store has changed or a frame was newly wanted, whatever it
// delivered meanwhile.
func TestRunCopyDeliversAFrameThatReachesTheStoreAfterTheCallThatReferencesIt(t *testing.T) {
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	otherBody, otherDigest := serverCallPayload(t, "other", "frame")

	// the call's own frame rides its span, which references the receiver's frame
	// that the run's session has not emitted yet
	e.payload(otherBody, otherDigest)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagCallAttr, base64.StdEncoding.EncodeToString(callBody)),
		attribute.String(telemetry.DagDigestAttr, call.Digest),
	}})
	cp := e.copier()
	cp.pending[call.Digest] = struct{}{}
	cp.pendingAdded = true

	require.NoError(t, cp.postFrames(t.Context()))
	require.NotContains(t, e.deliveredFrames(), receiverDigest)
	require.Contains(t, cp.pending, receiverDigest, "the frame the call references is asked for again")
	require.NotContains(t, cp.pending, call.Digest)

	// a frame wanted without a change in the store or a newly wanted frame is
	// not read: nothing could have changed what the store holds of it
	cp.pending[otherDigest] = struct{}{}
	require.NoError(t, cp.postFrames(t.Context()))
	require.NotContains(t, e.deliveredFrames(), otherDigest, "the store was read again though it had not changed")
	cp.pendingAdded = true
	require.NoError(t, cp.postFrames(t.Context()))
	require.Contains(t, e.deliveredFrames(), otherDigest)

	e.payload(receiverBody, receiverDigest)
	require.NoError(t, cp.postFrames(t.Context()))
	require.Contains(t, e.deliveredFrames(), receiverDigest, "the receiver's frame reached the store after the call that references it")
	require.Empty(t, cp.pending)
}

// A frame that reaches the run's store after the run cut the copy is not posted:
// the run emitted it after it excluded the waiter, which may be what the waiter's
// session must not see. step reads the cut after it reads the spans and the logs,
// and the frames are read afterwards, from a newer mark of the store, so they are
// read for the cut too.
func TestRunCopyPostsNoFrameThatReachesTheStoreAfterTheCut(t *testing.T) {
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagCallAttr, base64.StdEncoding.EncodeToString(callBody)),
		attribute.String(telemetry.DagDigestAttr, call.Digest),
	}})
	cp := e.copier()
	cp.pending[call.Digest] = struct{}{}
	cp.pendingAdded = true

	// The call's frame is posted before the cut. The receiver's has not been
	// emitted yet.
	require.NoError(t, cp.postFrames(t.Context()))
	require.Contains(t, e.deliveredFrames(), call.Digest)
	require.NotContains(t, e.deliveredFrames(), receiverDigest)
	require.Contains(t, cp.pending, receiverDigest)

	// The run excludes the waiter, and then emits the receiver's frame.
	cp.c.Cut()
	e.payload(receiverBody, receiverDigest)
	require.ErrorIs(t, cp.postFrames(t.Context()), errRunCopyCut)
	require.NotContains(t, e.deliveredFrames(), receiverDigest, "the frame the run emitted after the cut is not posted")
	require.Contains(t, cp.pending, receiverDigest, "and it stays unposted")
}

// A frame the store cannot serve is asked for again only when the rows that
// could carry it change, not at each step for as long as it is missing: a frame
// that is absent, and one whose span carries a frame that does not decode, would
// otherwise be read again by each step of a run that goes on.
func TestRunCopyAsksForAMissingFrameAgainOnlyWhenItsRowsChange(t *testing.T) {
	e := newRunCopyEnv(t)
	cp := e.copier()
	garbled := func(spanID trace.SpanID) {
		e.emit(rcSpan{id: spanID, parent: rcRunCall, name: "garbled", ended: true, attrs: []attribute.KeyValue{
			attribute.String(telemetry.DagCallAttr, "not a frame"),
			attribute.String(telemetry.DagDigestAttr, "xxh3:garbled"),
		}})
	}
	want := func(digests ...string) {
		for _, digest := range digests {
			cp.pending[digest] = struct{}{}
		}
		cp.pendingAdded = true
		require.NoError(t, cp.postFrames(t.Context()))
	}

	garbled(trace.SpanID{0xe1})
	want("xxh3:absent", "xxh3:garbled")
	require.Equal(t, 2, cp.framesAsked, "both are asked for the first time")

	want("xxh3:another")
	require.Equal(t, 3, cp.framesAsked, "only the frame wanted since is asked for, though the others are still missing")

	e.emit(rcSpan{id: trace.SpanID{0xe2}, parent: rcRunCall, name: "unrelated", ended: true})
	want()
	require.Equal(t, 3, cp.framesAsked, "a store that gained rows that carry none of them changes none of the answers")

	garbled(trace.SpanID{0xe1})
	want()
	require.Equal(t, 4, cp.framesAsked, "a newer snapshot of the span that carries a frame is asked for again")

	body, digest := serverCallPayload(t, "absent", "now")
	e.payload(body, digest)
	cp.pending[digest] = struct{}{}
	cp.asked[digest] = [2]int64{}
	want()
	require.Equal(t, 5, cp.framesAsked, "a frame whose payload reached the store is asked for again, and delivered")
	require.Contains(t, e.deliveredFrames(), digest)
}

// rcPosts records the frames a copy posts to its waiter's session, which are
// those it read from the run's store, and runs after once they are posted.
type rcPosts struct {
	sdklog.Exporter
	t      *testing.T
	frames []string
	after  func()
}

func (p *rcPosts) Export(ctx context.Context, records []sdklog.Record) error {
	for _, rec := range records {
		frame, payload, err := classifyCallPayloadRecord(rec)
		require.NoError(p.t, err)
		if payload {
			p.frames = append(p.frames, frame)
		}
	}
	err := p.Exporter.Export(ctx, records)
	if p.after != nil {
		p.after()
	}
	return err
}

// rcWant has a copy post the frames of calls, as it does for the calls that its
// copied spans name.
func rcWant(t *testing.T, cp *runCopier, digests ...string) {
	t.Helper()
	for _, digest := range digests {
		cp.pending[digest] = struct{}{}
	}
	cp.pendingAdded = true
	require.NoError(t, cp.postFrames(t.Context()))
}

// Copies into one session read each frame of a run once: a later one reads none
// that an earlier one delivered with all that it references, and reads a new
// call's frame without walking into them.
func TestRunCopiesIntoOneSessionReadEachFrameOnce(t *testing.T) {
	t.Parallel()
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	next := &callpbv1.Call{Field: "withExec", Type: call.Type, ReceiverDigest: call.Digest}
	next.Digest = digest.FromString(next.String()).String()
	nextBody, err := proto.Marshal(next)
	require.NoError(t, err)
	e.payload(receiverBody, receiverDigest)
	e.payload(callBody, call.Digest)
	e.payload(nextBody, next.Digest)

	posted := func(want string) []string {
		cp := e.copier()
		posts := &rcPosts{Exporter: cp.logs, t: t}
		cp.logs = posts
		rcWant(t, cp, want)
		require.Empty(t, cp.pending)
		return posts.frames
	}
	require.ElementsMatch(t, []string{call.Digest, receiverDigest}, posted(call.Digest))
	require.Empty(t, posted(call.Digest), "the session holds the call's frame and all that it references")
	require.Equal(t, []string{next.Digest}, posted(next.Digest), "the walk stops at what the session holds")
	require.ElementsMatch(t, []string{call.Digest, receiverDigest, next.Digest}, e.deliveredFrames())
}

// A copy that was cut records nothing as covered. One cut before a frame that a
// delivered frame references arrived leaves the next copy to walk the delivered
// frame and deliver the other, and one cut as it posts records nothing though it
// has nothing pending.
func TestRunCopyThatWasCutCoversNothing(t *testing.T) {
	t.Parallel()
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	e.payload(callBody, call.Digest)

	first := e.copier()
	rcWant(t, first, call.Digest)
	first.c.Cut()
	e.payload(receiverBody, receiverDigest)
	require.ErrorIs(t, first.postFrames(t.Context()), errRunCopyCut)

	rcWant(t, e.copier(), call.Digest)
	require.ElementsMatch(t, []string{call.Digest, receiverDigest}, e.deliveredFrames(),
		"the cut copy had not delivered what the call references")

	otherBody, otherDigest := serverCallPayload(t, "other", "frame")
	e.payload(otherBody, otherDigest)
	last := e.copier()
	last.logs = &rcPosts{Exporter: last.logs, t: t, after: last.c.Cut}
	rcWant(t, last, otherDigest)
	require.Empty(t, last.pending)
	require.False(t, last.waiterStores.CallPayloadClosureCovered(otherDigest))
}

// A frame that another export of the waiter's session is writing is not
// delivered yet: the copy keeps it pending and records nothing as covered, and
// posts it once that write has failed.
func TestRunCopyPostsAFrameWhoseOtherWriteFailed(t *testing.T) {
	t.Parallel()
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	e.payload(receiverBody, receiverDigest)
	e.payload(callBody, call.Digest)
	waiter, targets := e.srv.daggerSessions["waiter"], []string{"wclient"}
	require.Equal(t, targets, waiter.takeCallPayloadForWrite(receiverDigest, targets))

	cp := e.copier()
	rcWant(t, cp, call.Digest)
	require.Equal(t, []string{call.Digest}, e.deliveredFrames())
	require.Contains(t, cp.pending, receiverDigest)
	require.False(t, cp.waiterStores.CallPayloadClosureCovered(call.Digest))

	waiter.settleCallPayload(receiverDigest, targets, false, false)
	require.NoError(t, cp.postFrames(t.Context()))
	require.ElementsMatch(t, []string{call.Digest, receiverDigest}, e.deliveredFrames())
	require.Empty(t, cp.pending)
	require.True(t, cp.waiterStores.CallPayloadClosureCovered(call.Digest))
}

// A frame that the waiter's own session delivers and covers while the run's
// store is idle is no longer pending, and the copy then covers what references
// it, without reading the run's store again.
func TestRunCopyTakesOffPendingWhatTheWaiterCameToHold(t *testing.T) {
	t.Parallel()
	e := newRunCopyEnv(t)
	call, callBody, _, receiverDigest := rcFrame(t)
	e.payload(callBody, call.Digest)
	cp := e.copier()
	rcWant(t, cp, call.Digest)
	require.Contains(t, cp.pending, receiverDigest)
	asked := cp.framesAsked

	// the waiter's session emits the receiver's frame itself
	waiter, targets := e.srv.daggerSessions["waiter"], []string{"wclient"}
	require.Equal(t, targets, waiter.takeCallPayloadForWrite(receiverDigest, targets))
	waiter.settleCallPayload(receiverDigest, targets, true, false)
	require.True(t, cp.waiterStores.CoverCallPayloadClosures([]string{receiverDigest}, cp.waiterStores.CallPayloadReleaseEpoch()))

	require.NoError(t, cp.postFrames(t.Context()))
	require.Empty(t, cp.pending)
	require.Equal(t, asked, cp.framesAsked, "the run's store was not asked again")
	require.True(t, cp.waiterStores.CallPayloadClosureCovered(call.Digest))
}

// Stopping a copy waits, within the drain's bound, for a frame that another
// export of the waiter's session is writing, so that the copy can post it if
// that write fails.
func TestRunCopyStopWaitsForAFrameBeingWritten(t *testing.T) {
	t.Parallel()
	e := newRunCopyEnv(t)
	call, callBody, receiverBody, receiverDigest := rcFrame(t)
	e.payload(receiverBody, receiverDigest)
	waiter, targets := e.srv.daggerSessions["waiter"], []string{"wclient"}
	require.Equal(t, targets, waiter.takeCallPayloadForWrite(receiverDigest, targets))
	e.emit(rcSpan{id: trace.SpanID{0xe1}, parent: rcRunCall, name: "Container.from", ended: true, attrs: []attribute.KeyValue{
		attribute.String(telemetry.DagCallAttr, base64.StdEncoding.EncodeToString(callBody)),
		attribute.String(telemetry.DagDigestAttr, call.Digest),
	}})
	cp := e.follow()
	e.awaitCopied("Container.from")

	failed := make(chan struct{})
	go func() {
		defer close(failed)
		time.Sleep(500 * time.Millisecond)
		waiter.settleCallPayload(receiverDigest, targets, false, false)
	}()
	cp.Stop(t.Context(), true)
	<-failed
	require.Contains(t, e.deliveredFrames(), receiverDigest)
}

// The copy asks for the frames of the calls that its copied spans name, which is
// what they carry as dagger.io/dag.digest, and for nothing else: not the frame
// of the run's own call, which is not copied, and not the profile's operation
// IDs, which spans of the profile carry under the same key.
func TestRunCopyWantsTheFramesOfTheCallsItCopiesOnly(t *testing.T) {
	e := newRunCopyEnv(t)
	cp := e.copier()
	span := func(id trace.SpanID, attrs ...attribute.KeyValue) *tracepb.Span {
		kvs := make([]*otlpcommonv1.KeyValue, 0, len(attrs))
		for _, a := range attrs {
			kvs = append(kvs, &otlpcommonv1.KeyValue{Key: string(a.Key), Value: &otlpcommonv1.AnyValue{Value: &otlpcommonv1.AnyValue_StringValue{StringValue: a.Value.AsString()}}})
		}
		return &tracepb.Span{SpanId: id[:], Attributes: kvs}
	}

	cp.want([]*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		span(rcRunCall, attribute.String(telemetry.DagDigestAttr, "xxh3:run")),
		span(trace.SpanID{0xe1}, attribute.String(telemetry.DagDigestAttr, "xxh3:inline"), attribute.String(telemetry.DagCallAttr, "frame")),
		span(trace.SpanID{0xe2}, attribute.String(telemetry.DagDigestAttr, "xxh3:log-lane")),
		span(trace.SpanID{0xe3}, attribute.String(telemetry.DagDigestAttr, "profile-op-1"), attribute.String(telemetryattrs.WcprofOpKindAttr, "exec")),
		span(trace.SpanID{0xe4}),
	}}}}})

	require.Equal(t, map[string]struct{}{"xxh3:inline": {}, "xxh3:log-lane": {}}, cp.pending)
	require.True(t, cp.pendingAdded)
}

var (
	// rcRunAttribution is the span that the run's output hangs on, in the run's
	// trace: the check's own span. rcWaiterAttribution is the waiter's.
	rcRunAttribution    = trace.SpanID{0xa1}
	rcWaiterAttribution = trace.SpanID{0xb2}
)

// logEOF has the run's client export the end of a span's output.
func (e *runCopyEnv) logEOF(span trace.SpanID) {
	e.t.Helper()
	rec := rcLogRecord(e.t, span, attribute.StringValue(""), attribute.Bool(telemetry.StdioEOFAttr, true))
	require.NoError(e.t, e.run.postedLogExporter("rclient").Export(e.runCtx, []sdklog.Record{rec}))
}

// waiterLogs is the text the waiter's store holds, by the span it hangs on, and
// the number of records that end a stream, by span.
func (e *runCopyEnv) waiterLogs() (text map[string][]string, ends map[string]int) {
	e.t.Helper()
	_, logs, err := e.waiterRows()
	require.NoError(e.t, err)
	text, ends = map[string][]string{}, map[string]int{}
	for _, l := range logs {
		rec := clientdb.LogsToPB([]clientdb.Log{l})[0].GetScopeLogs()[0].GetLogRecords()[0]
		eof := false
		for _, kv := range rec.GetAttributes() {
			if kv.GetKey() == telemetry.StdioEOFAttr {
				eof = kv.GetValue().GetBoolValue()
			}
		}
		if eof {
			ends[l.SpanID.String]++
			continue
		}
		text[l.SpanID.String] = append(text[l.SpanID.String], rec.GetBody().GetStringValue())
	}
	return text, ends
}

// attributedRunIDs are the spans of a check's run in the run's store that the
// tests below name.
var (
	rcReportFirst  = trace.SpanID{0x91}
	rcReportSecond = trace.SpanID{0x92}
	rcRequest      = trace.SpanID{0x93}
	rcExec         = trace.SpanID{0x94}
	rcSetup        = trace.SpanID{0x95}
)

// emitAttributedRun has the run's client export what a check's run leaves in
// its store at first: the check's own span, with beneath it two reports of the
// run's session's own calls of the check's run (the first holds the run's call,
// which holds its setup) and a request that the check's function made of the
// engine.
func (e *runCopyEnv) emitAttributedRun() {
	e.t.Helper()
	e.emit(
		rcSpan{id: rcRunAttribution, name: "HelloWithChecks.slowCheck"},
		rcSpan{id: rcReportFirst, parent: rcRunAttribution, name: core.CheckRunSpanName, ended: true},
		rcSpan{id: rcReportSecond, parent: rcRunAttribution, name: core.CheckRunSpanName, ended: true},
		rcSpan{id: rcRunCall, parent: rcReportFirst, name: "HelloWithChecks.__check_slowCheck"},
		rcSpan{id: rcSetup, parent: rcRunCall, name: "load sdk runtime", ended: true},
		rcSpan{id: rcRequest, parent: rcRunAttribution, name: "POST /query"},
	)
}

// A check function's output hangs beneath the check's own span, not beneath
// its call. When the run's call and the waiter's both have such a span, the
// waiter's store holds what hangs directly on the run's, directly on the
// waiter's own, as real children, with what is beneath it and the output on the
// span, and nothing else of the span: not the span itself, and not the reports
// of the run's own calls of the check's run, which the waiter's session makes
// for itself, wherever the run's call lies beneath them. The end of the output
// is the waiter's span's own to say.
func TestRunCopyHangsWhatIsOnTheAttributionSpanOnTheWaitersOwn(t *testing.T) {
	e := newRunCopyEnv(t)
	e.emitAttributedRun()
	cp := e.followAttributed(rcRunAttribution, rcWaiterAttribution)
	e.awaitCopied("POST /query", "load sdk runtime") // while the run goes on

	e.emit(rcSpan{id: rcExec, parent: rcRequest, name: "Container.withExec"})
	e.log(rcExec, "what the exec printed")
	e.log(rcRunAttribution, "what the function printed")
	e.logEOF(rcRunAttribution)
	e.log(rcReportFirst, "what a report holds")
	e.log(rcSetup, "what the setup printed")
	cp.Stop(t.Context(), true)

	newest := e.newest()
	require.NotContains(t, newest, "HelloWithChecks.slowCheck", "the waiter's own span stands for the check's")
	require.NotContains(t, newest, core.CheckRunSpanName, "the reports belong to the run's session")
	require.NotContains(t, newest, "HelloWithChecks.__check_slowCheck", "the run's call is the waiter's call")
	require.Equal(t, rcWaiterAttribution.String(), newest["POST /query"].ParentSpanID.String, "a real child of the waiter's span, not of a copy")
	require.Equal(t, rcCopyID(rcRequest), newest["POST /query"].SpanID)
	require.Equal(t, rcCopyID(rcRequest), newest["Container.withExec"].ParentSpanID.String)
	require.Equal(t, rcWaiterCall.String(), newest["load sdk runtime"].ParentSpanID.String, "what is beneath the call is as it was")

	text, ends := e.waiterLogs()
	require.Equal(t, map[string][]string{
		rcWaiterAttribution.String(): {"what the function printed"},
		rcCopyID(rcExec):             {"what the exec printed"},
		rcCopyID(rcSetup):            {"what the setup printed"},
	}, text, "the output of the span, and not what the reports hold")
	require.Empty(t, ends, "the waiter's span has streams of its own, which it ends itself")
}

// A call whose output hangs on a span of its own is copied as any call is
// unless both the run's call and the waiter's have one: a run with no span of
// its own has none to follow, and a waiter with none has nowhere to put it.
func TestRunCopyFollowsTheAttributionSpanOnlyWhenBothCallsHaveOne(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		runSpan, waiterSpan   trace.SpanID
		followsAttributedSpan bool
	}{
		{"both", rcRunAttribution, rcWaiterAttribution, true},
		{"the run's call alone", rcRunAttribution, trace.SpanID{}, false},
		{"the waiter's call alone", trace.SpanID{}, rcWaiterAttribution, false},
		{"neither", trace.SpanID{}, trace.SpanID{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunCopyEnv(t)
			e.emitAttributedRun()
			cp := e.followAttributed(tc.runSpan, tc.waiterSpan)
			e.awaitCopied("load sdk runtime")
			e.log(rcRunAttribution, "what the function printed")
			cp.Stop(t.Context(), true)

			newest := e.newest()
			require.Contains(t, newest, "load sdk runtime", "the call's own subtree is always copied")
			require.NotContains(t, newest, core.CheckRunSpanName)
			text, _ := e.waiterLogs()
			if tc.followsAttributedSpan {
				require.Contains(t, newest, "POST /query")
				require.Contains(t, text, rcWaiterAttribution.String())
				return
			}
			require.NotContains(t, newest, "POST /query", "what hangs on the attribution span is not the call's")
			require.Empty(t, text)
		})
	}
}
