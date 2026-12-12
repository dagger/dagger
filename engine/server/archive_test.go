package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/clientdb"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	logapi "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	otlpmetricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	otlpresourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

const archiveTestTrace = "01000000000000000000000000000000"

func archiveAgent() agentcontrol.Agent {
	return agentcontrol.Agent{Key: agentcontrol.Key{Namespace: agentcontrol.Namespace{Session: "session", Trace: archiveTestTrace, Incarnation: "incarnation"}, Handle: "worker"}, Revision: 7, Name: "worker", State: "IDLE", Digest: "pending", Activity: time.Unix(10, 0)}
}
func controlTestRecord(t *testing.T, rec logapi.Record) sdklog.Record {
	t.Helper()
	capture := new(callPayloadRecordCapture)
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}}))
	provider.Logger("dagger.io/agent").Emit(ctx, rec)
	require.NoError(t, provider.Shutdown(t.Context()))
	require.Len(t, capture.records, 1)
	return capture.records[0]
}
func archiveFixture(t *testing.T) (*Server, *daggerSession, *clientdb.DB, agentcontrol.Expectation) {
	return archiveFixtureWithContinuation(t, "")
}

// archiveFixtureWithContinuation is archiveFixture for a main client that
// presents an archive continuation token.
func archiveFixtureWithContinuation(t *testing.T, continuationToken string) (*Server, *daggerSession, *clientdb.DB, agentcontrol.Expectation) {
	t.Helper()
	root := t.TempDir()
	dbs := clientdb.NewDBs(filepath.Join(root, "stores"))
	manager, err := archive.NewManager(archive.Config{Root: filepath.Join(root, "archives"), RemoveStore: dbs.Remove, StoreSize: dbs.StoreSize})
	require.NoError(t, err)
	srv := &Server{clientDBs: dbs, archives: manager}
	sess := &daggerSession{sessionID: "session", mainClientCallerID: "main", clientRecords: map[string]*clientRecord{}}
	sess.telemetryPubSub = NewPubSub(srv)
	sess.clientRecords["main"] = &clientRecord{daggerSession: sess, clientID: "main", clientMetadata: &engine.ClientMetadata{ClientSecretToken: "secret", ArchiveContinuationToken: continuationToken}}
	require.NoError(t, sess.ensureArchive(archiveTestTrace))
	db, err := dbs.Open(t.Context(), "main")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	id := call.New().Append(&ast.Type{NamedType: "LLM", NonNull: true}, "llm")
	a := archiveAgent()
	a.Digest = id.Digest().String()
	data, err := proto.Marshal(id.Call())
	require.NoError(t, err)
	payload := scopedLogRecord(t, "test", attribute.ByteSliceValue(data), attribute.String(telemetry.ContentTypeAttr, telemetryattrs.CallPayloadContentType))
	for _, rec := range []sdklog.Record{controlTestRecord(t, a.Record()), payload} {
		row, err := logRecordRow(&rec)
		require.NoError(t, err)
		_, err = db.AppendLogs([]clientdb.Log{row})
		require.NoError(t, err)
	}
	want := agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{a.Key: a.Revision}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
	sess.archiveExpected = want
	return srv, sess, db, want
}
func TestArchiveFinalWitnessAndClosure(t *testing.T) {
	for _, failure := range []string{"none", "whole agent", "final revision", "subscription", "capture", "payload", "drain"} {
		t.Run(failure, func(t *testing.T) {
			srv, sess, db, want := archiveFixture(t)
			a := archiveAgent()
			switch failure {
			case "whole agent":
				key := a.Key
				key.Handle = "missing"
				want.Agents[key] = 1
			case "final revision":
				want.Agents[a.Key]++
			case "subscription":
				want.Subscriptions[agentcontrol.EdgeKey{Namespace: a.Namespace, Watched: "worker", Subscriber: "missing"}] = 1
			case "capture":
				a.Revision++
				a.Digest = ""
				a.CaptureError = "latest capture failed"
				want.Agents[a.Key] = a.Revision
				rec := controlTestRecord(t, a.Record())
				row, err := logRecordRow(&rec)
				require.NoError(t, err)
				_, err = db.AppendLogs([]clientdb.Log{row})
				require.NoError(t, err)
			case "payload":
				a.Revision++
				a.Digest = "xxh3:missing"
				want.Agents[a.Key] = a.Revision
				rec := controlTestRecord(t, a.Record())
				row, err := logRecordRow(&rec)
				require.NoError(t, err)
				_, err = db.AppendLogs([]clientdb.Log{row})
				require.NoError(t, err)
			}
			var drain error
			if failure == "drain" {
				drain = errors.New("export exhausted")
			}
			err := srv.finalizeSessionArchive(t.Context(), sess, drain)
			m, merr := srv.archives.Manifest(archiveTestTrace)
			require.NoError(t, merr)
			// A recorded capture failure is a witnessed final revision with no
			// closure root: it seals, and restore reports the agent instead.
			if failure != "none" && failure != "capture" {
				require.Error(t, err)
				require.Equal(t, archive.StateIncomplete, m.State)
				// An unsealed store still counts toward the archive quota.
				require.Positive(t, m.SizeBytes)
				return
			}
			require.NoError(t, err)
			require.Equal(t, archive.StateClosed, m.State)
			data, err := os.ReadFile(srv.archives.BootstrapPath(archiveTestTrace))
			require.NoError(t, err)
			header, terminal, err := archive.DecodeBootstrap(bytes.NewReader(data), nil, nil)
			require.NoError(t, err)
			require.Len(t, header.Completion.Agents, 1)
			require.Equal(t, want.Agents[a.Key], header.Completion.Agents[0].Revision)
			if failure == "capture" {
				require.EqualValues(t, 1, terminal.LogRecords, "the superseded revision's payload is outside the closure")
			}
		})
	}
}

func TestArchiveBootstrapSplitsLargeRecipeClosure(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprintf("oversized=%t", oversized), func(t *testing.T) {
			_, sess, db, want := archiveFixture(t)
			id := call.New().Append(&ast.Type{NamedType: "LLM", NonNull: true}, "llm")
			// Scale the frame limit down to exercise a large committed conversation
			// without allocating a 64 MiB recipe closure in every test run.
			const maxPayloadSize = 64 << 10
			result := strings.Repeat("x", 1<<10)
			count := 65
			if oversized {
				result = strings.Repeat("x", maxPayloadSize)
				count = 1
			}
			for range count {
				id = id.Append(&ast.Type{NamedType: "LLM", NonNull: true}, "withToolResult",
					call.WithArgs(call.NewArgument("result", call.NewLiteralString(result), false)))
				data, err := proto.Marshal(id.Call())
				require.NoError(t, err)
				rec := scopedLogRecord(t, "test", attribute.ByteSliceValue(data), attribute.String(telemetry.ContentTypeAttr, telemetryattrs.CallPayloadContentType))
				row, err := logRecordRow(&rec)
				require.NoError(t, err)
				_, err = db.AppendLogs([]clientdb.Log{row})
				require.NoError(t, err)
			}
			a := archiveAgent()
			a.Revision++
			a.Digest = id.Digest().String()
			want.Agents[a.Key] = a.Revision
			rec := controlTestRecord(t, a.Record())
			row, err := logRecordRow(&rec)
			require.NoError(t, err)
			_, err = db.AppendLogs([]clientdb.Log{row})
			require.NoError(t, err)
			cut, err := db.Checkpoint(t.Context())
			require.NoError(t, err)

			data, records, err := buildArchiveBootstrapWithPayloadLimit(t.Context(), db, *sess.archiveManifest, sess.sessionID, cut, want, time.Now(), maxPayloadSize)
			if oversized {
				require.ErrorContains(t, err, "bootstrap log row 3")
				require.Nil(t, data, "a single oversized recipe must not produce a partial bootstrap")
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(count+2), records)
			var frames int
			_, terminal, err := archive.DecodeBootstrap(bytes.NewReader(data), nil, func(payload []byte) error {
				require.LessOrEqual(t, len(payload), maxPayloadSize)
				var logs collogspb.ExportLogsServiceRequest
				require.NoError(t, proto.Unmarshal(payload, &logs))
				frames++
				return nil
			})
			require.NoError(t, err)
			require.Greater(t, frames, 1)
			require.Equal(t, records, terminal.LogRecords)
		})
	}
}

// A committed leaf whose frame rode its call span — the only carrier for a
// spanned call — must satisfy closure verification and reach the bootstrap
// as an ordinary call payload record.
func TestArchiveBootstrapPacksSpanCarriedFrames(t *testing.T) {
	_, sess, db, want := archiveFixture(t)
	id := call.New().Append(&ast.Type{NamedType: "LLM", NonNull: true}, "llm").
		Append(&ast.Type{NamedType: "LLM", NonNull: true}, "withResponse")
	frame := id.Call()
	encoded, err := frame.Encode()
	require.NoError(t, err)
	now := time.Now()
	span := tracetest.SpanStub{
		Name: "LLM.withResponse",
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1},
			SpanID:  trace.SpanID{9},
		}),
		StartTime: now,
		EndTime:   now.Add(time.Millisecond),
		Attributes: []attribute.KeyValue{
			attribute.String(telemetry.DagDigestAttr, id.Digest().String()),
			attribute.String(telemetry.DagCallAttr, encoded),
		},
	}.Snapshot()
	require.NoError(t, appendTestSpans(t.Context(), sess.telemetryPubSub, "main", []sdktrace.ReadOnlySpan{span}))

	a := archiveAgent()
	a.Revision++
	a.Digest = id.Digest().String()
	want.Agents[a.Key] = a.Revision
	rec := controlTestRecord(t, a.Record())
	row, err := logRecordRow(&rec)
	require.NoError(t, err)
	_, err = db.AppendLogs([]clientdb.Log{row})
	require.NoError(t, err)
	cut, err := db.Checkpoint(t.Context())
	require.NoError(t, err)

	data, records, err := buildArchiveBootstrap(t.Context(), db, *sess.archiveManifest, sess.sessionID, cut, want, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 3, records, "the control row and both closure frames")
	payloads := map[string]string{}
	_, _, err = archive.DecodeBootstrap(bytes.NewReader(data), nil, func(payload []byte) error {
		var logs collogspb.ExportLogsServiceRequest
		require.NoError(t, proto.Unmarshal(payload, &logs))
		for _, rl := range logs.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, lr := range sl.GetLogRecords() {
					var digest, contentType string
					for _, kv := range lr.GetAttributes() {
						switch kv.GetKey() {
						case telemetry.ContentTypeAttr:
							contentType = kv.GetValue().GetStringValue()
						case telemetryattrs.CallPayloadDigestAttr:
							digest = kv.GetValue().GetStringValue()
						}
					}
					if contentType != telemetryattrs.CallPayloadContentType {
						continue
					}
					var decoded callpbv1.Call
					require.NoError(t, proto.Unmarshal(lr.GetBody().GetBytesValue(), &decoded))
					payloads[decoded.GetDigest()] = decoded.GetField()
					if digest != "" {
						require.Equal(t, decoded.GetDigest(), digest)
					}
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "withResponse", payloads[id.Digest().String()], "the span-carried frame is packed as a payload record")
	require.Equal(t, "llm", payloads[id.Receiver().Digest().String()])
}

// A call closure read serves every frame of the named calls' recipes the
// store holds, whichever carrier delivered it, each once, and leaves out what
// it does not hold rather than failing.
func TestArchiveCallClosure(t *testing.T) {
	srv, sess, db, _ := archiveFixture(t)
	llm := call.New().Append(&ast.Type{NamedType: "LLM", NonNull: true}, "llm")
	prompt := llm.Append(&ast.Type{NamedType: "LLM", NonNull: true}, "withPrompt",
		call.WithArgs(call.NewArgument("prompt", call.NewLiteralString("hi"), false)))
	response := prompt.Append(&ast.Type{NamedType: "LLM", NonNull: true}, "withResponse")
	data, err := proto.Marshal(prompt.Call())
	require.NoError(t, err)
	rec := scopedLogRecord(t, "test", attribute.ByteSliceValue(data), attribute.String(telemetry.ContentTypeAttr, telemetryattrs.CallPayloadContentType))
	row, err := logRecordRow(&rec)
	require.NoError(t, err)
	_, err = db.AppendLogs([]clientdb.Log{row})
	require.NoError(t, err)
	encoded, err := response.Call().Encode()
	require.NoError(t, err)
	now := time.Now()
	span := tracetest.SpanStub{
		Name:        "LLM.withResponse",
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{9}}),
		StartTime:   now,
		EndTime:     now.Add(time.Millisecond),
		Attributes: []attribute.KeyValue{
			attribute.String(telemetry.DagDigestAttr, response.Digest().String()),
			attribute.String(telemetry.DagCallAttr, encoded),
		},
	}.Snapshot()
	require.NoError(t, appendTestSpans(t.Context(), sess.telemetryPubSub, "main", []sdktrace.ReadOnlySpan{span}))
	cut, err := db.Checkpoint(t.Context())
	require.NoError(t, err)

	read := func(q archive.CallClosureQuery) map[string]string {
		t.Helper()
		body, err := json.Marshal(q)
		require.NoError(t, err)
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		require.NoError(t, srv.serveArchiveCallClosure(resp, req, *sess.archiveManifest, archive.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, enginetel.MaxLivePayloadSize))
		fields := map[string]string{}
		var frames int64
		for {
			kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
			require.NoError(t, err)
			if kind == enginetel.LiveFrameTerminal {
				require.Equal(t, frames, cursor)
				return fields
			}
			frames++
			require.Equal(t, frames, cursor, "frames count from 1")
			var logs collogspb.ExportLogsServiceRequest
			require.NoError(t, proto.Unmarshal(payload, &logs))
			for _, rl := range logs.GetResourceLogs() {
				for _, sl := range rl.GetScopeLogs() {
					for _, lr := range sl.GetLogRecords() {
						var decoded callpbv1.Call
						require.NoError(t, proto.Unmarshal(lr.GetBody().GetBytesValue(), &decoded))
						_, dup := fields[decoded.GetDigest()]
						require.False(t, dup, "each frame once")
						fields[decoded.GetDigest()] = decoded.GetField()
					}
				}
			}
		}
	}
	require.Equal(t, map[string]string{
		llm.Digest().String():      "llm",
		prompt.Digest().String():   "withPrompt",
		response.Digest().String(): "withResponse",
	}, read(archive.CallClosureQuery{Digests: []string{response.Digest().String(), prompt.Digest().String(), "xxh3:missing"}}))
	require.Equal(t, map[string]string{
		response.Digest().String(): "withResponse",
	}, read(archive.CallClosureQuery{Digests: []string{response.Digest().String()}, Known: []string{prompt.Digest().String()}}),
		"a known call's closure is neither sent nor walked")
}

func TestArchiveHistorySplitsLargeBatches(t *testing.T) {
	for _, signal := range []string{"traces", "logs", "metrics"} {
		t.Run(signal, func(t *testing.T) {
			srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
			db, err := srv.clientDBs.Open(t.Context(), "main")
			require.NoError(t, err)
			defer db.Close()
			manifest := archive.Manifest{TraceID: archiveTestTrace, MainClientID: "main", HighWater: archive.HighWater{Spans: 8, Logs: 8, Metrics: 8}}
			var expected []string
			for i := 1; i <= 9; i++ {
				value := fmt.Sprintf("%d-%s", i, strings.Repeat("x", 512))
				traceID := archiveTestTrace
				if i == 3 || i == 7 {
					traceID = "02000000000000000000000000000000"
				}
				appendArchiveSignalRow(t, db, signal, i, traceID, value)
				if i <= 8 && (signal == "metrics" || traceID == archiveTestTrace) {
					expected = append(expected, value)
				}
			}
			const maxPayloadSize = 1400
			read := func(after int64) ([]string, int64, int) {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.Header.Set(enginetel.LiveCursorHeader, strconv.FormatInt(after, 10))
				resp := httptest.NewRecorder()
				require.NoError(t, srv.serveArchiveSignalWithPayloadLimit(resp, req, manifest, manifest.HighWater, false, signal, maxPayloadSize))
				var values []string
				var firstCursor int64
				var firstCount int
				frames := 0
				for {
					kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
					require.NoError(t, err)
					if kind == enginetel.LiveFrameTerminal {
						require.Equal(t, int64(8), cursor)
						require.Empty(t, resp.Body.Bytes())
						break
					}
					require.Equal(t, enginetel.LiveFrameData, kind)
					require.Greater(t, cursor, after)
					require.LessOrEqual(t, len(payload), maxPayloadSize)
					values = append(values, archiveSignalValues(t, signal, payload)...)
					if frames == 0 {
						firstCursor, firstCount = cursor, len(values)
					}
					frames++
					after = cursor
				}
				if firstCursor < 8 {
					require.Greater(t, frames, 1)
				}
				return values, firstCursor, firstCount
			}
			values, firstCursor, firstCount := read(0)
			require.Equal(t, expected, values, "split frames must retain every in-trace record through the cut")
			require.Less(t, firstCursor, int64(8), "the first batch must have been split")
			resumed, _, _ := read(firstCursor)
			require.Equal(t, expected[firstCount:], resumed, "resume must neither duplicate nor skip records")
		})
	}
}

// A metric selection streams only the named metrics, still advancing the
// cursor over every row, and says it applied the selection: a client refuses
// a selected read without that, since an older engine would stream them all.
func TestArchiveHistorySelectsMetricsByName(t *testing.T) {
	srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
	db, err := srv.clientDBs.Open(t.Context(), "main")
	require.NoError(t, err)
	defer db.Close()
	for i, name := range []string{"dagger.io/exec.cpu", "llm.input_tokens", "dagger.io/exec.memory", "llm.output_tokens"} {
		appendArchiveSignalRow(t, db, "metrics", i+1, archiveTestTrace, name)
	}
	manifest := archive.Manifest{TraceID: archiveTestTrace, MainClientID: "main", HighWater: archive.HighWater{Metrics: 4}}
	read := func(query string) ([]string, http.Header) {
		resp := httptest.NewRecorder()
		require.NoError(t, srv.serveArchiveSignal(resp, httptest.NewRequest(http.MethodGet, "/?"+query, nil), manifest, manifest.HighWater, false, "metrics"))
		var values []string
		for {
			kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
			require.NoError(t, err)
			if kind == enginetel.LiveFrameTerminal {
				require.Equal(t, int64(4), cursor)
				return values, resp.Header()
			}
			values = append(values, archiveSignalValues(t, "metrics", payload)...)
		}
	}
	values, header := read("metric=llm.input_tokens&metric=llm.output_tokens")
	require.Equal(t, []string{"llm.input_tokens", "llm.output_tokens"}, values)
	require.Equal(t, archive.SelectionMetrics, header.Get(archive.SelectionHeader))
	values, header = read("")
	require.Len(t, values, 4, "no selection streams every metric")
	require.Empty(t, header.Get(archive.SelectionHeader))
}

// A row too large for any frame on its own must not make the whole history
// unreadable: it is skipped with an empty frame that still advances the
// cursor, and the rows after it are served.
func TestArchiveHistorySkipsSingleOversizedRow(t *testing.T) {
	for _, signal := range []string{"traces", "logs", "metrics"} {
		t.Run(signal, func(t *testing.T) {
			srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
			db, err := srv.clientDBs.Open(t.Context(), "main")
			require.NoError(t, err)
			defer db.Close()
			for i, value := range []string{"small", strings.Repeat("x", 2048), "after oversized"} {
				appendArchiveSignalRow(t, db, signal, i+1, archiveTestTrace, value)
			}
			manifest := archive.Manifest{TraceID: archiveTestTrace, MainClientID: "main", HighWater: archive.HighWater{Spans: 3, Logs: 3, Metrics: 3}}
			resp := httptest.NewRecorder()
			require.NoError(t, srv.serveArchiveSignalWithPayloadLimit(resp, httptest.NewRequest(http.MethodGet, "/", nil), manifest, manifest.HighWater, false, signal, 1024))
			for i, want := range [][]string{{"small"}, nil, {"after oversized"}} {
				kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
				require.NoError(t, err)
				require.Equal(t, enginetel.LiveFrameData, kind)
				require.Equal(t, int64(i+1), cursor, "every row advances the cursor, the skipped one included")
				require.Equal(t, want, archiveSignalValues(t, signal, payload))
			}
			kind, cursor, _, err := enginetel.ReadLiveFrame(resp.Body)
			require.NoError(t, err)
			require.Equal(t, enginetel.LiveFrameTerminal, kind)
			require.Equal(t, int64(3), cursor)
		})
	}
}

// An oversized span keeps its identity and small attributes, losing only the
// largest values (typically its dagger.io/dag.call frame) until it fits.
func TestArchiveHistoryStripsOversizedSpanAttributes(t *testing.T) {
	srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
	db, err := srv.clientDBs.Open(t.Context(), "main")
	require.NoError(t, err)
	defer db.Close()
	str := func(k, v string) *otlpcommonv1.KeyValue {
		return &otlpcommonv1.KeyValue{Key: k, Value: &otlpcommonv1.AnyValue{Value: &otlpcommonv1.AnyValue_StringValue{StringValue: v}}}
	}
	attrs, err := clientdb.MarshalProtoList([]*otlpcommonv1.KeyValue{
		str(telemetry.DagDigestAttr, "xxh3:aaaa"),
		str(telemetry.DagCallAttr, strings.Repeat("A", 4096)),
		str("big", strings.Repeat("b", 600)),
	})
	require.NoError(t, err)
	_, err = db.AppendSpans([]clientdb.Span{{
		TraceID: archiveTestTrace, SpanID: fmt.Sprintf("%016x", 1), Name: "huge call",
		Attributes: attrs,
	}})
	require.NoError(t, err)
	manifest := archive.Manifest{TraceID: archiveTestTrace, MainClientID: "main", HighWater: archive.HighWater{Spans: 1}}
	resp := httptest.NewRecorder()
	require.NoError(t, srv.serveArchiveSignalWithPayloadLimit(resp, httptest.NewRequest(http.MethodGet, "/", nil), manifest, manifest.HighWater, false, "traces", 1024))
	kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
	require.NoError(t, err)
	require.Equal(t, enginetel.LiveFrameData, kind)
	require.Equal(t, int64(1), cursor)
	require.LessOrEqual(t, len(payload), 1024)
	var batch coltracepb.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(payload, &batch))
	var names, keys []string
	for _, rs := range batch.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				names = append(names, span.GetName())
				for _, kv := range span.GetAttributes() {
					keys = append(keys, kv.GetKey())
				}
			}
		}
	}
	require.Equal(t, []string{"huge call"}, names)
	require.Equal(t, []string{telemetry.DagDigestAttr, "big"}, keys, "only the largest attribute needed dropping")
	kind, _, _, err = enginetel.ReadLiveFrame(resp.Body)
	require.NoError(t, err)
	require.Equal(t, enginetel.LiveFrameTerminal, kind)
}

// Dropping an agent control record would silently misstate an agent's
// lifecycle, so an oversized one still fails the read.
func TestArchiveHistoryRejectsOversizedControlRecord(t *testing.T) {
	srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
	db, err := srv.clientDBs.Open(t.Context(), "main")
	require.NoError(t, err)
	defer db.Close()
	appendArchiveSignalRow(t, db, "logs", 1, archiveTestTrace, "small")
	a := archiveAgent()
	a.Name = strings.Repeat("x", 2048)
	rec := controlTestRecord(t, a.Record())
	row, err := logRecordRow(&rec)
	require.NoError(t, err)
	_, err = db.AppendLogs([]clientdb.Log{row})
	require.NoError(t, err)
	manifest := archive.Manifest{TraceID: archiveTestTrace, MainClientID: "main", HighWater: archive.HighWater{Logs: 2}}
	resp := httptest.NewRecorder()
	err = srv.serveArchiveSignalWithPayloadLimit(resp, httptest.NewRequest(http.MethodGet, "/", nil), manifest, manifest.HighWater, true, "logs", 1024)
	require.ErrorContains(t, err, "archive logs row 2 is an agent control record")
	kind, cursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
	require.NoError(t, err)
	require.Equal(t, enginetel.LiveFrameData, kind)
	require.Equal(t, int64(1), cursor)
	require.Equal(t, []string{"small"}, archiveSignalValues(t, "logs", payload))
	_, cursor, _, err = enginetel.ReadLiveFrame(resp.Body)
	require.ErrorIs(t, err, enginetel.ErrLiveStream)
	require.Equal(t, int64(1), cursor, "failure must not advance past the control record")
	require.Empty(t, resp.Body.Bytes(), "an incomplete history must not have a terminal frame")
}

func appendArchiveSignalRow(t *testing.T, db *clientdb.DB, signal string, index int, traceID, value string) {
	t.Helper()
	switch signal {
	case "traces":
		_, err := db.AppendSpans([]clientdb.Span{{
			TraceID: traceID, SpanID: fmt.Sprintf("%016x", index), Name: value,
		}})
		require.NoError(t, err)
	case "logs":
		rec := scopedLogRecord(t, "test", attribute.StringValue(value))
		row, err := logRecordRow(&rec)
		require.NoError(t, err)
		row.TraceID.String = traceID
		_, err = db.AppendLogs([]clientdb.Log{row})
		require.NoError(t, err)
	case "metrics":
		data, err := proto.Marshal(&otlpmetricsv1.ResourceMetrics{
			Resource: &otlpresourcev1.Resource{},
			ScopeMetrics: []*otlpmetricsv1.ScopeMetrics{{
				Scope: &otlpcommonv1.InstrumentationScope{}, Metrics: []*otlpmetricsv1.Metric{{Name: value}},
			}},
		})
		require.NoError(t, err)
		_, err = db.AppendMetrics([]clientdb.Metric{{Data: data}})
		require.NoError(t, err)
	}
}

func archiveSignalValues(t *testing.T, signal string, payload []byte) []string {
	t.Helper()
	var values []string
	switch signal {
	case "traces":
		var batch coltracepb.ExportTraceServiceRequest
		require.NoError(t, proto.Unmarshal(payload, &batch))
		for _, resource := range batch.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					values = append(values, span.Name)
				}
			}
		}
	case "logs":
		var batch collogspb.ExportLogsServiceRequest
		require.NoError(t, proto.Unmarshal(payload, &batch))
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, log := range scope.LogRecords {
					values = append(values, log.Body.GetStringValue())
				}
			}
		}
	case "metrics":
		var batch colmetricspb.ExportMetricsServiceRequest
		require.NoError(t, proto.Unmarshal(payload, &batch))
		for _, resource := range batch.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					values = append(values, metric.Name)
				}
			}
		}
	}
	return values
}

func TestArchiveReopensWithPersistedProjection(t *testing.T) {
	srv, sess, db, want := archiveFixture(t)
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), sess, nil))
	root := filepath.Dir(srv.archives.BootstrapPath(archiveTestTrace))
	require.NoError(t, db.Close())
	require.NoError(t, srv.clientDBs.Close())
	// Reconstruct both registries: no session object or in-memory index remains.
	dbs := clientdb.NewDBs(srv.clientDBs.Root)
	manager, err := archive.NewManager(archive.Config{Root: root, RemoveStore: dbs.Remove})
	require.NoError(t, err)
	manifest, err := manager.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, manifest.State)
	reopened, err := dbs.Open(t.Context(), manifest.MainClientID)
	require.NoError(t, err)
	defer reopened.Close()
	rows, err := reopened.ControlRows(t.Context(), archiveTestTrace, sess.sessionID, manifest.HighWater.Logs, want)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	data, _, err := buildArchiveBootstrap(t.Context(), reopened, manifest, sess.sessionID, clientdb.HighWater{Spans: manifest.HighWater.Spans, Logs: manifest.HighWater.Logs, Metrics: manifest.HighWater.Metrics}, want, time.Now())
	require.NoError(t, err)
	require.NotEmpty(t, data)
}

func TestControlPersistenceRetriesOnlyFailedTargets(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "parent.logs.log"), 0700))
	srv := &Server{clientDBs: clientdb.NewDBs(root)}
	sess := &daggerSession{sessionID: "session", clientRecords: map[string]*clientRecord{}}
	sess.telemetryPubSub = NewPubSub(srv)
	sess.clientRecords["parent"] = &clientRecord{daggerSession: sess, clientID: "parent"}
	sess.clientRecords["child"] = &clientRecord{daggerSession: sess, clientID: "child", parentClientIDs: []string{"parent"}}
	exp := sessionLogExporter{sess: sess, ps: sess.telemetryPubSub}
	a := archiveAgent()
	rec := controlTestRecord(t, a.Record())
	rec.AddAttributes(attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, "child"))
	require.Error(t, exp.Export(t.Context(), []sdklog.Record{rec}))
	require.NoError(t, os.Remove(filepath.Join(root, "parent.logs.log")))
	require.NoError(t, exp.Export(t.Context(), []sdklog.Record{rec}))
	for _, target := range []string{"parent", "child"} {
		db, err := srv.clientDBs.Open(t.Context(), target)
		require.NoError(t, err)
		rows, err := db.SelectLogsSince(t.Context(), clientdb.SelectLogsSinceParams{Limit: 10})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NoError(t, db.Close())
	}
	// A forwarded malformed control record is dropped on its own; it neither
	// fails the batch nor persists.
	foreign := rec.Clone()
	foreign.SetAttributes(attribute.String(agentcontrol.VersionAttr, "unsupported"))
	require.NoError(t, originLogExporter{origin: "child", next: exp}.Export(t.Context(), []sdklog.Record{foreign}))
	db, err := srv.clientDBs.Open(t.Context(), "child")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.SelectLogsSince(t.Context(), clientdb.SelectLogsSinceParams{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// TestForwardedBatchWithControlRecordKeepsLogs: telemetry forwarded without an
// emission context (cloud scale-out streams, nested CLI re-posts) goes through
// originLogExporter. A control record in such a batch must not cost the
// ordinary log lines batched with it.
func TestForwardedBatchWithControlRecordKeepsLogs(t *testing.T) {
	srv := &Server{clientDBs: clientdb.NewDBs(t.TempDir())}
	sess := &daggerSession{sessionID: "session", mainClientCallerID: "main", clientRecords: map[string]*clientRecord{}}
	sess.telemetryPubSub = NewPubSub(srv)
	sess.clientRecords["main"] = &clientRecord{daggerSession: sess, clientID: "main"}
	exp := sessionLogExporter{sess: sess, ps: sess.telemetryPubSub}

	batch := []sdklog.Record{
		scopedLogRecord(t, "test", attribute.StringValue("build output"), attribute.String(telemetryattrs.LogRoleAttr, "stdout")),
		controlTestRecord(t, archiveAgent().Record()),
	}
	require.NoError(t, (originLogExporter{origin: "main", next: exp}).Export(t.Context(), batch))

	db, err := srv.clientDBs.Open(t.Context(), "main")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.SelectLogsSince(t.Context(), clientdb.SelectLogsSinceParams{Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, rows, "the ordinary log record forwarded alongside a control record was dropped")
}

// TestArchiveSharedTraceBelongsToFirstSession: an archive is keyed by trace ID
// alone. A later session sharing the trace (e.g. a nested session that
// inherited TRACEPARENT) cannot register its own archive, and the first
// session's archive is unaffected.
func TestArchiveSharedTraceBelongsToFirstSession(t *testing.T) {
	srv, first, _, _ := archiveFixture(t)
	second := &daggerSession{sessionID: "second", mainClientCallerID: "second-main", clientRecords: map[string]*clientRecord{}}
	second.telemetryPubSub = NewPubSub(srv)
	require.Error(t, second.ensureArchive(archiveTestTrace))
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
	m, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, m.State)
	require.Equal(t, first.mainClientCallerID, m.MainClientID)
}

// TestArchiveContinuationByTheSameCLI: a later session whose main client
// presents the same archive continuation token as the session that registered
// a trace's archive (the same CLI process, reconnecting under its trace)
// continues that archive, in its store, once it has been finalized. A session
// without the token, as a nested session that inherited TRACEPARENT has,
// still cannot, and neither can the same CLI before the first session's
// archive has ended, or from a store other than the archive's.
func TestArchiveContinuationByTheSameCLI(t *testing.T) {
	const token = "cli-process-token"
	newSession := func(srv *Server, id, token string) *daggerSession {
		sess := &daggerSession{sessionID: id, mainClientCallerID: id + "-main", clientRecords: map[string]*clientRecord{}}
		sess.telemetryPubSub = NewPubSub(srv)
		sess.clientRecords[sess.mainClientCallerID] = &clientRecord{daggerSession: sess, clientID: sess.mainClientCallerID, clientMetadata: &engine.ClientMetadata{
			ClientSecretToken: "secret", ArchiveContinuationToken: token,
		}}
		return sess
	}
	srv, first, _, _ := archiveFixtureWithContinuation(t, token)
	require.NotEmpty(t, first.archiveManifest.ContinuationHash)
	require.NotContains(t, first.archiveManifest.ContinuationHash, token, "only the token's hash is recorded")
	require.NoError(t, srv.archives.SetTitle(archiveTestTrace, "parked agent"))

	early := newSession(srv, "early", token)
	require.ErrorContains(t, early.ensureArchive(archiveTestTrace), "already registered", "the first session still owns its archive")

	require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
	sealed, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, sealed.State)

	nested := newSession(srv, "nested", "")
	require.ErrorContains(t, nested.ensureArchive(archiveTestTrace), "already registered")
	other := newSession(srv, "other", "another-cli-token")
	require.ErrorContains(t, other.ensureArchive(archiveTestTrace), "already registered")

	// The hash stays between the engine and the CLI: archive readers never
	// see it.
	reader := newSession(srv, "reader", "").clientRecords["reader-main"]
	for _, path := range []string{"/v1/telemetry/archives", "/v1/telemetry/archives/" + archiveTestTrace} {
		rec := httptest.NewRecorder()
		require.NoError(t, srv.serveArchiveHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil), reader))
		require.Equal(t, http.StatusOK, rec.Code, path)
		require.Contains(t, rec.Body.String(), archiveTestTrace, path)
		require.NotContains(t, rec.Body.String(), "continuationHash", path)
	}

	// The same CLI recording into a store of its own (it did not continue
	// the archive's store when it connected) can't take the archive over:
	// that would leave the archive's store to store GC.
	ownStore := newSession(srv, "own-store", token)
	require.ErrorIs(t, ownStore.ensureArchive(archiveTestTrace), archive.ErrContinuationStoreMismatch)
	m, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, sealed, m, "a refused continuation leaves the archive as it was")
	require.True(t, srv.archives.KeepSet()[first.mainClientCallerID])

	rejoined, _ := continuingSession(t, srv, token)
	require.Equal(t, first.mainClientCallerID, rejoined.mainStore.id)
	require.NoError(t, rejoined.ensureArchive(archiveTestTrace))
	m, err = srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateActive, m.State)
	require.Equal(t, first.mainClientCallerID, m.MainClientID, "the archive keeps its store")
	require.True(t, m.StartedAt.Equal(sealed.StartedAt), "the continued archive keeps the session's start")
	require.Equal(t, "parked agent", m.Title)
	keep := srv.archives.KeepSet()
	require.True(t, keep[first.mainClientCallerID])
	require.False(t, keep[rejoined.mainClientCallerID])

	// The continuing session seals the archive as its own.
	rejoined.archiveExpected = agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), rejoined, nil))
	m, err = srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, m.State, "failure: %s", m.Failure)
	require.Equal(t, first.mainClientCallerID, m.MainClientID)
}

// TestArchiveInitFailureIsNotFatal: an unusable archive directory disables
// archives instead of keeping the engine from starting.
func TestArchiveInitFailureIsNotFatal(t *testing.T) {
	root := t.TempDir()
	// A file where the telemetry directory belongs: unusable even as root.
	require.NoError(t, os.WriteFile(filepath.Join(root, "telemetry"), nil, 0o600))
	srv := &Server{rootDir: root}
	require.NoError(t, srv.initArchives())
	require.Nil(t, srv.archives)
	require.NotNil(t, srv.clientDBs, "live telemetry stores do not depend on archives")
}

type failingCloseTracker struct{}

func (failingCloseTracker) Capture(context.Context, string, map[string]string) {}
func (failingCloseTracker) Close() error {
	return errors.New("analytics close failed")
}

// TestArchiveSealsDespiteUnrelatedTeardownError: only teardown errors that
// affect the recorded telemetry may leave an archive unsealed.
func TestArchiveSealsDespiteUnrelatedTeardownError(t *testing.T) {
	srv := newTeardownTestServer(t)
	root := t.TempDir()
	srv.clientDBs = clientdb.NewDBs(filepath.Join(root, "stores"))
	manager, err := archive.NewManager(archive.Config{Root: filepath.Join(root, "archives"), RemoveStore: srv.clientDBs.Remove, StoreSize: srv.clientDBs.StoreSize})
	require.NoError(t, err)
	srv.archives = manager
	srv.telemetryPubSub = NewPubSub(srv)

	md := &engine.ClientMetadata{SessionID: "session", ClientID: "main"}
	client := &clientRuntime{clientRecord: &clientRecord{clientID: "main", clientMetadata: md, shutdownCh: make(chan struct{})}}
	sess := &daggerSession{
		sessionID:          md.SessionID,
		mainClientCallerID: md.ClientID,
		clientRuntimes:     map[string]*clientRuntime{client.clientID: client},
		services:           core.NewServices(),
		analytics:          failingCloseTracker{},
		shutdownCh:         make(chan struct{}),
		telemetryPubSub:    srv.telemetryPubSub,
	}
	client.daggerSession = sess
	installTestClientRecords(sess)
	require.NoError(t, client.retainTelemetryDB(t.Context()))
	sess.dagqlCond = sync.NewCond(&sess.dagqlMu)
	sess.closingCtx, sess.cancelClosing = context.WithCancelCause(context.Background())
	srv.initializeSessionTelemetry(sess, nil)
	require.NoError(t, sess.ensureArchive(archiveTestTrace))
	sess.archiveExpected = agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}

	require.ErrorContains(t, srv.removeDaggerSession(t.Context(), sess), "analytics close failed")
	m, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, m.State, "failure: %s", m.Failure)
}

// TestSessionEndRetiresStoresArchivesDontKeep: once a session's final
// telemetry is written, nothing but an archive can read its stores, so the
// rest are deleted and can't be recreated by a late writer.
func TestSessionEndRetiresStoresArchivesDontKeep(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("archived=%v", archived), func(t *testing.T) {
			srv := newTeardownTestServer(t)
			root := t.TempDir()
			srv.clientDBs = clientdb.NewDBs(filepath.Join(root, "stores"))
			manager, err := archive.NewManager(archive.Config{Root: filepath.Join(root, "archives"), RemoveStore: srv.clientDBs.Remove, StoreSize: srv.clientDBs.StoreSize})
			require.NoError(t, err)
			srv.archives = manager
			srv.telemetryPubSub = NewPubSub(srv)

			md := &engine.ClientMetadata{SessionID: "session", ClientID: "main"}
			client := &clientRuntime{clientRecord: &clientRecord{clientID: "main", clientMetadata: md, shutdownCh: make(chan struct{})}}
			sess := &daggerSession{
				sessionID:          md.SessionID,
				mainClientCallerID: md.ClientID,
				clientRuntimes:     map[string]*clientRuntime{client.clientID: client},
				services:           core.NewServices(),
				analytics:          failingCloseTracker{},
				shutdownCh:         make(chan struct{}),
				telemetryPubSub:    srv.telemetryPubSub,
			}
			client.daggerSession = sess
			installTestClientRecords(sess)
			require.NoError(t, client.retainTelemetryDB(t.Context()))
			sess.dagqlCond = sync.NewCond(&sess.dagqlMu)
			sess.closingCtx, sess.cancelClosing = context.WithCancelCause(context.Background())
			srv.initializeSessionTelemetry(sess, nil)
			if archived {
				require.NoError(t, sess.ensureArchive(archiveTestTrace))
				sess.archiveExpected = agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
			}
			require.NoError(t, client.closeTelemetryDB())

			require.ErrorContains(t, srv.removeDaggerSession(t.Context(), sess), "analytics close failed")
			_, err = os.Stat(filepath.Join(srv.clientDBs.Root, "main.spans.log"))
			if archived {
				require.NoError(t, err, "an archive keeps its session's store")
				return
			}
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = srv.clientDBs.OpenForAppend(t.Context(), "main")
			require.Error(t, err, "a late writer must not recreate the store")
		})
	}
}

// TestArchiveCollectedIsCleanMiss: an archive GC has collected is a plain
// not-found, so a restore may fall back to another source.
func TestArchiveCollectedIsCleanMiss(t *testing.T) {
	srv, sess, db, _ := archiveFixture(t)
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), sess, nil))
	manifest, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	root := filepath.Dir(srv.archives.BootstrapPath(archiveTestTrace))
	require.NoError(t, db.Close())
	expired := manifest.ExpiresAt.Add(time.Hour)
	srv.archives, err = archive.NewManager(archive.Config{Root: root, Now: func() time.Time { return expired }, RemoveStore: srv.clientDBs.Remove})
	require.NoError(t, err)
	_, err = srv.archives.GC()
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := srv.serveArchiveHTTP(w, r, sess.clientRecords["main"]); err != nil {
			t.Errorf("archive HTTP: %v", err)
		}
	}))
	defer server.Close()
	client, err := archive.NewClientWithURL(server.Client(), server.URL)
	require.NoError(t, err)
	_, err = client.Bootstrap(t.Context(), archiveTestTrace, nil)
	require.True(t, archive.IsCleanMiss(err), "error = %v", err)
}

func TestArchiveHTTPBootstrapBeforeHistoryAndAuthentication(t *testing.T) {
	srv, sess, db, _ := archiveFixture(t)
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), sess, nil))
	srv.daggerSessions = map[string]*daggerSession{"session": sess}
	sess.state.Store(sessionStateInitialized)
	_, err := srv.archiveRequestRecord("main", "session", "bad")
	require.Error(t, err)
	record, err := srv.archiveRequestRecord("main", "session", "secret")
	require.NoError(t, err)
	// A nested client, e.g. a `dagger` CLI run from a container, can read
	// archives with its own token.
	sess.clientRecords["nested"] = &clientRecord{daggerSession: sess, clientID: "nested", parentClientIDs: []string{"main"}, clientMetadata: &engine.ClientMetadata{ClientSecretToken: "nested-secret"}}
	_, err = srv.archiveRequestRecord("nested", "session", "secret")
	require.Error(t, err)
	_, err = srv.archiveRequestRecord("nested", "session", "nested-secret")
	require.NoError(t, err)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { require.NoError(t, srv.serveArchiveHTTP(w, r, record)) }))
	defer httpServer.Close()
	c, err := archive.NewClientWithURL(httpServer.Client(), httpServer.URL)
	require.NoError(t, err)
	applied := 0
	result, err := c.Bootstrap(t.Context(), archiveTestTrace, func(_ archive.BootstrapHeader, b archive.BootstrapBatch) error {
		require.NotNil(t, b.Logs)
		applied++
		return nil
	})
	require.NoError(t, err)
	require.Positive(t, applied)
	// Replay after the session released its last store handle. Full history
	// must remain readable without rebuilding the store indexes.
	require.NoError(t, db.Close())
	// History re-delivers the bootstrap's call payload, which the frontend
	// ignores by digest, but never its control record.
	opts := archive.StreamOptions{HighWater: result.Header.HighWater.Logs}
	control, payloads := 0, 0
	cursor, err := c.Logs(t.Context(), archiveTestTrace, opts, countArchiveLogKinds(&control, &payloads))
	require.NoError(t, err)
	require.Equal(t, opts.HighWater, cursor)
	require.Zero(t, control, "sealed history must not redefine the bootstrap's control cut")
	require.Equal(t, 1, payloads)
}

func countArchiveLogKinds(control, payloads *int) func(int64, *collogspb.ExportLogsServiceRequest) error {
	return func(_ int64, batch *collogspb.ExportLogsServiceRequest) error {
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, rec := range scope.LogRecords {
					for _, kv := range rec.Attributes {
						switch {
						case kv.Key == agentcontrol.VersionAttr:
							*control++
						case kv.Key == telemetry.ContentTypeAttr && kv.Value.GetStringValue() == telemetryattrs.CallPayloadContentType:
							*payloads++
						}
					}
				}
			}
		}
		return nil
	}
}

// TestArchiveHTTPUnsealedStreamsRecordedControl: an archive whose engine
// stopped before sealing it (reopened as interrupted) refuses the ordinary
// bootstrap, but an unsealed read streams everything it recorded, control
// records included, at a stable cut.
func TestArchiveHTTPUnsealedStreamsRecordedControl(t *testing.T) {
	srv, sess, db, _ := archiveFixture(t)
	require.NoError(t, db.Close())
	// Restart: the manager reopens the still-active manifest as interrupted.
	manager, err := archive.NewManager(archive.Config{Root: filepath.Join(filepath.Dir(srv.clientDBs.Root), "archives"), RemoveStore: srv.clientDBs.Remove})
	require.NoError(t, err)
	srv.archives = manager
	reopened, err := manager.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateInterrupted, reopened.State)

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := srv.serveArchiveHTTP(w, r, sess.clientRecords["main"]); err != nil {
			t.Errorf("archive HTTP: %v", err)
		}
	}))
	defer httpServer.Close()
	c, err := archive.NewClientWithURL(httpServer.Client(), httpServer.URL)
	require.NoError(t, err)

	_, err = c.Bootstrap(t.Context(), archiveTestTrace, nil)
	require.ErrorIs(t, err, archive.ErrState, "an unsealed archive never serves an agent bootstrap")
	var requestErr *archive.RequestError
	require.ErrorAs(t, err, &requestErr)
	require.Equal(t, archive.StateInterrupted, requestErr.State)

	unsealed, err := c.Unsealed(t.Context(), archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, int64(2), unsealed.Cut.Logs, "control record and payload")

	var control, payloads int
	cursor, err := c.Logs(t.Context(), archiveTestTrace, archive.StreamOptions{HighWater: unsealed.Cut.Logs, Unsealed: true}, countArchiveLogKinds(&control, &payloads))
	require.NoError(t, err)
	require.Equal(t, unsealed.Cut.Logs, cursor)
	require.Equal(t, 1, control, "unsealed log streams carry the control records a bootstrap would have")
	require.Equal(t, 1, payloads)
}

// TestSetSessionTitle: Query.setSessionTitle names the calling session's
// archive, persisting the title while the archive is active (so listings and
// crash recovery see it); the sealed manifest inherits it. Only the session's
// main client may set it.
func TestSetSessionTitle(t *testing.T) {
	// callerCtx is a resolver context for clientID in sess, on traceID.
	callerCtx := func(t *testing.T, srv *Server, sess *daggerSession, clientID string, traceID trace.TraceID) context.Context {
		t.Helper()
		if srv.daggerSessions == nil {
			srv.daggerSessions = map[string]*daggerSession{}
		}
		srv.daggerSessions[sess.sessionID] = sess
		sess.state.Store(sessionStateInitialized)
		ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: sess.sessionID, ClientID: clientID})
		return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: trace.SpanID{1}}))
	}
	setTitle := func(t *testing.T, srv *Server, sess *daggerSession, title string, traceID trace.TraceID) error {
		t.Helper()
		return srv.SetSessionTitle(callerCtx(t, srv, sess, sess.mainClientCallerID, traceID), title)
	}
	listTitles := func(t *testing.T, srv *Server) map[archive.State]string {
		t.Helper()
		// List as another session's client, so this session's archive is not
		// excluded as the caller's own.
		other := &daggerSession{sessionID: "other", mainClientCallerID: "other", clientRecords: map[string]*clientRecord{}}
		other.clientRecords["other"] = &clientRecord{daggerSession: other, clientID: "other"}
		resp := httptest.NewRecorder()
		require.NoError(t, srv.serveArchiveHTTP(resp, httptest.NewRequest(http.MethodGet, "/v1/telemetry/archives", nil), other.clientRecords["other"]))
		require.Equal(t, http.StatusOK, resp.Code)
		var page archive.Page
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&page))
		titles := map[archive.State]string{}
		for _, m := range page.Archives {
			titles[m.State] = m.Title
		}
		return titles
	}

	t.Run("active and sealed", func(t *testing.T) {
		srv, sess, _, _ := archiveFixture(t)
		require.True(t, strings.HasPrefix(listTitles(t, srv)[archive.StateActive], "Agent session "), "untitled archives fall back to their start time")

		require.NoError(t, setTitle(t, srv, sess, "Investigate cache misses", trace.TraceID{1}))
		require.Equal(t, "Investigate cache misses", listTitles(t, srv)[archive.StateActive])

		// A title on another trace never renames this archive.
		require.NoError(t, setTitle(t, srv, sess, "Foreign", trace.TraceID{2}))
		require.Equal(t, "Investigate cache misses", listTitles(t, srv)[archive.StateActive])

		// A nested client (a module, or a dagger CLI run in a container) shares
		// the trace but cannot name the session.
		sess.clientRecords["nested"] = &clientRecord{daggerSession: sess, clientID: "nested", parentClientIDs: []string{"main"}}
		require.Error(t, srv.SetSessionTitle(callerCtx(t, srv, sess, "nested", trace.TraceID{1}), "Nested agent session"))
		require.Equal(t, "Investigate cache misses", listTitles(t, srv)[archive.StateActive])

		// Empty titles are refused.
		require.Error(t, setTitle(t, srv, sess, " \n ", trace.TraceID{1}))

		// A reset regenerates the title; the latest wins and is sanitized.
		require.NoError(t, setTitle(t, srv, sess, "Fix\x1b[2J the\nbuild", trace.TraceID{1}))
		require.Equal(t, "Fix [2J the build", listTitles(t, srv)[archive.StateActive])

		require.NoError(t, srv.finalizeSessionArchive(t.Context(), sess, nil))
		m, err := srv.archives.Manifest(archiveTestTrace)
		require.NoError(t, err)
		require.Equal(t, archive.StateClosed, m.State)
		require.Equal(t, "Fix [2J the build", m.Title)
	})

	t.Run("recorded before registration", func(t *testing.T) {
		root := t.TempDir()
		dbs := clientdb.NewDBs(filepath.Join(root, "stores"))
		manager, err := archive.NewManager(archive.Config{Root: filepath.Join(root, "archives"), RemoveStore: dbs.Remove})
		require.NoError(t, err)
		srv := &Server{clientDBs: dbs, archives: manager}
		sess := &daggerSession{sessionID: "session", mainClientCallerID: "main", clientRecords: map[string]*clientRecord{}}
		sess.telemetryPubSub = NewPubSub(srv)
		sess.clientRecords["main"] = &clientRecord{daggerSession: sess, clientID: "main"}
		require.NoError(t, setTitle(t, srv, sess, "Early title", trace.TraceID{1}))
		require.NoError(t, sess.ensureArchive(archiveTestTrace))
		m, err := manager.Manifest(archiveTestTrace)
		require.NoError(t, err)
		require.Equal(t, "Early title", m.Title)
	})

	t.Run("interrupted", func(t *testing.T) {
		srv, sess, db, _ := archiveFixture(t)
		require.NoError(t, setTitle(t, srv, sess, "Crashed mid-session", trace.TraceID{1}))
		require.NoError(t, db.Close())
		// Restart: the manager reopens the still-active manifest as interrupted.
		manager, err := archive.NewManager(archive.Config{Root: filepath.Join(filepath.Dir(srv.clientDBs.Root), "archives"), RemoveStore: srv.clientDBs.Remove})
		require.NoError(t, err)
		srv.archives = manager
		require.Equal(t, "Crashed mid-session", listTitles(t, srv)[archive.StateInterrupted])
	})

	t.Run("published on the primary span", func(t *testing.T) {
		srv, sess, _, _ := archiveFixture(t)
		capture := new(callPayloadRecordCapture)
		sess.loggerProvider = sdklog.NewLoggerProvider(
			sdklog.WithProcessor(telemetryOriginLogProcessor{sessionID: sess.sessionID}),
			sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)),
		)
		primary := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{7}})
		main := sess.clientRecords["main"]
		main.clientMetadata.SessionID = sess.sessionID
		main.clientMetadata.ClientID = main.clientID
		main.clientMetadata.PrimaryTraceID = primary.TraceID().String()
		main.clientMetadata.PrimarySpanID = primary.SpanID().String()

		// Called from any span (here the resolver's), the rename lands on the
		// declared primary span, from the main client's origin.
		require.NoError(t, setTitle(t, srv, sess, "Deploy the docs", trace.TraceID{1}))
		require.Len(t, capture.records, 1)
		rec := capture.records[0]
		require.Equal(t, "Deploy the docs", rec.Body().AsString())
		require.Equal(t, primary.TraceID(), rec.TraceID())
		require.Equal(t, primary.SpanID(), rec.SpanID())
		attrs := map[string]string{}
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			attrs[string(kv.Key)] = kv.Value.AsString()
			return true
		})
		require.Equal(t, telemetryattrs.LogRoleSpanName, attrs[telemetryattrs.LogRoleAttr])
		require.Equal(t, "main", attrs[telemetryattrs.TelemetryOriginClientIDAttr])

		// Without a declared primary span, only the archive is titled.
		main.clientMetadata.PrimarySpanID = ""
		require.NoError(t, setTitle(t, srv, sess, "Archive only", trace.TraceID{1}))
		require.Len(t, capture.records, 1)
		require.Equal(t, "Archive only", listTitles(t, srv)[archive.StateActive])
	})
}

// TestArchiveHTTPUnsealedRefusesSealedAndActive: the unsealed read is only
// for archives whose session ended without a seal.
func TestArchiveHTTPUnsealedRefusesSealedAndActive(t *testing.T) {
	srv, sess, _, _ := archiveFixture(t)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := srv.serveArchiveHTTP(w, r, sess.clientRecords["main"]); err != nil {
			t.Errorf("archive HTTP: %v", err)
		}
	}))
	defer httpServer.Close()
	c, err := archive.NewClientWithURL(httpServer.Client(), httpServer.URL)
	require.NoError(t, err)
	_, err = c.Unsealed(t.Context(), archiveTestTrace)
	require.ErrorIs(t, err, archive.ErrState, "a still-active session is not unsealed")
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), sess, nil))
	_, err = c.Unsealed(t.Context(), archiveTestTrace)
	require.ErrorIs(t, err, archive.ErrState, "a sealed archive uses its bootstrap")
}

// TestArchiveLookupFindsItsSessionsPendingRegistration: a session's archive is
// registered when its first agent control record reaches the session
// exporter, after the protected control lane's coalescing delay. A lookup the
// session makes before then (the CLI's exit-time resume check, right after a
// short session) must still find the archive.
func TestArchiveLookupFindsItsSessionsPendingRegistration(t *testing.T) {
	srv := newTeardownTestServer(t)
	root := t.TempDir()
	srv.clientDBs = clientdb.NewDBs(filepath.Join(root, "stores"))
	manager, err := archive.NewManager(archive.Config{Root: filepath.Join(root, "archives")})
	require.NoError(t, err)
	srv.archives = manager
	srv.telemetryPubSub = NewPubSub(srv)

	md := &engine.ClientMetadata{SessionID: "session", ClientID: "main", ClientSecretToken: "secret"}
	client := &clientRuntime{clientRecord: &clientRecord{clientID: "main", clientMetadata: md, shutdownCh: make(chan struct{})}}
	sess := &daggerSession{
		sessionID:          md.SessionID,
		mainClientCallerID: md.ClientID,
		clientRuntimes:     map[string]*clientRuntime{client.clientID: client},
		telemetryPubSub:    srv.telemetryPubSub,
	}
	client.daggerSession = sess
	installTestClientRecords(sess)
	require.NoError(t, client.retainTelemetryDB(t.Context()))
	srv.initializeSessionTelemetry(sess, nil)
	t.Cleanup(func() {
		require.NoError(t, sess.loggerProvider.Shutdown(context.Background()))
		require.NoError(t, sess.tracerProvider.Shutdown(context.Background()))
		require.NoError(t, client.closeTelemetryDB())
	})

	ctx := engine.ContextWithClientMetadata(t.Context(), md)
	ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}}))
	sess.loggerProvider.Logger("dagger.io/agent").Emit(ctx, archiveAgent().Record())

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := srv.serveArchiveHTTP(w, r, sess.clientRecords["main"]); err != nil {
			t.Errorf("archive HTTP: %v", err)
		}
	}))
	defer httpServer.Close()
	c, err := archive.NewClientWithURL(httpServer.Client(), httpServer.URL)
	require.NoError(t, err)
	_, err = c.Unsealed(t.Context(), archiveTestTrace)
	require.ErrorIs(t, err, archive.ErrState, "the session's own active archive must be found")
}
