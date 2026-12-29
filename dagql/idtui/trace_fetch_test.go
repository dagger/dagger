package idtui

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/dagui"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/cloud"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/dagger/dagger/internal/cloud/otlpstream"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// The fetch (hack/designs/resume-from-trace.md §5.1, build order slice 5):
// `dagger agent -r <trace-id>` streaming a past session's whole trace out of
// Dagger Cloud and into the live frontend's DB.
//
// The fake server below is built to the wire shape Cloud actually deploys —
// GET /v1/{traces,logs,metrics}/{trace-id}, each a binary OTLP stream in the
// otlpstream framing (dagger.io#5226), authenticated with a Basic
// Authorization header. §5.1 and the reference implementation
// (cmd/dagger/trace.go at 1492469b) described the earlier SSE-of-protojson
// protocol, which Cloud replaced before this client shipped; the framing
// constants live in internal/cloud/otlpstream, mirrored from the server's
// api/otlpstream package.
//
// The payload is the canned capture trace_import_test.go already drives slice
// 4 with, served over the wire instead of handed to the importer directly: the
// same crashed session, with its never-ended spans and its attribute-only,
// empty-bodied control records.

// fetchTraceIDHex is the source trace's ID as it appears in the URL — derived
// from the capture rather than spelled out, so the two cannot drift.
var fetchTraceIDHex = hex.EncodeToString(cannedTraceID(foreignTraceIDByte))

// cannedTokenMetrics is the metric half of the capture: an LLM token gauge
// attributed to the imported agent's loop span. Imported metrics COUNT (§12)
// — cost and token totals accumulate across a resume rather than restarting
// at zero — so the fetch has to carry this stream too, not just spans and
// logs.
//
// It carries NO Resource, which is legal OTLP and one of the two shapes the
// shared re-export path dereferences blindly (§13.4's stopgap guards, upstream
// as dagger/otel-go#17). A gauge, not a sum: otel-go's metricFromPB only
// converts gauges today.
func cannedTokenMetrics(spanID byte) *colmetricspb.ExportMetricsServiceRequest {
	point := &metricspb.NumberDataPoint{
		TimeUnixNano: uint64(time.Unix(foreignTurnEnd, 0).UnixNano()),
		Value:        &metricspb.NumberDataPoint_AsInt{AsInt: 4200},
		Attributes: []*commonpb.KeyValue{
			cannedStringAttr("model", "canned"),
			cannedStringAttr(telemetry.MetricsSpanIDAttr, prettyTestSpanID(spanID).String()),
		},
	}
	return &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			ScopeMetrics: []*metricspb.ScopeMetrics{{
				Metrics: []*metricspb.Metric{{
					Name: telemetry.LLMInputTokens,
					Data: &metricspb.Metric_Gauge{
						Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{point}},
					},
				}},
			}},
		}},
	}
}

// fakeCloud serves the §5.1 endpoints for one trace ID.
type fakeCloud struct {
	traceID string

	traces  []*coltracepb.ExportTraceServiceRequest
	logs    []*collogspb.ExportLogsServiceRequest
	metrics []*colmetricspb.ExportMetricsServiceRequest

	// status, when set, is returned instead of a stream for the named kind.
	status map[string]int
	// garbage, when set for a kind, serves one data frame whose payload is
	// not a decodable OTLP export request.
	garbage map[string]bool
	// truncate, when set for a kind, ends the connection after the payloads
	// WITHOUT the terminal frame — the shape a dropped connection leaves.
	truncate map[string]bool

	mu       sync.Mutex
	requests []string // "<method> <path>", in arrival order
	authz    []string // the Authorization header of each request
}

func (f *fakeCloud) start(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("DAGGER_CLOUD_URL", srv.URL)
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.authz = append(f.authz, r.Header.Get("Authorization"))
	f.mu.Unlock()

	kind, traceID, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if !ok || traceID != f.traceID {
		http.Error(w, "no such trace", http.StatusNotFound)
		return
	}
	if status := f.status[kind]; status != 0 {
		http.Error(w, "cloud is having a moment", status)
		return
	}

	var payloads []proto.Message
	switch kind {
	case "traces":
		for _, req := range f.traces {
			payloads = append(payloads, req)
		}
	case "logs":
		for _, req := range f.logs {
			payloads = append(payloads, req)
		}
	case "metrics":
		for _, req := range f.metrics {
			payloads = append(payloads, req)
		}
	default:
		http.Error(w, "no such stream", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", otlpstream.ContentType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	fw := otlpstream.NewFrameWriter(w)

	// The real endpoints keep quiet connections alive with heartbeat frames —
	// data frames with an EMPTY payload. Opening with one keeps the client's
	// "an empty data frame is not a payload" path under test everywhere: a
	// client that handed it to the sink would fail the per-stream call-count
	// assertion in TestFetchSealsOnceAfterAllStreams.
	_ = fw.WriteHeartbeat()
	flush()

	if f.garbage[kind] {
		_ = fw.WriteData([]byte("\xff\xff\xff\xff this is not an OTLP export request"))
		_ = fw.WriteTerminal()
		return
	}

	for _, payload := range payloads {
		data, err := proto.Marshal(payload)
		if err != nil {
			panic(err)
		}
		if err := fw.WriteData(data); err != nil {
			return
		}
		flush()
	}
	if f.truncate[kind] {
		// no terminal frame: the connection just ends
		return
	}
	_ = fw.WriteTerminal()
}

func (f *fakeCloud) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeCloud) authHeaders() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.authz...)
}

// cannedCloud serves the capture slice 4 drives the importer with: the crashed
// session's spans, its agent control records, and its token metrics.
func cannedCloud(withWorker bool) *fakeCloud {
	return &fakeCloud{
		traceID: fetchTraceIDHex,
		traces:  []*coltracepb.ExportTraceServiceRequest{foreignSessionTrace(withWorker)},
		logs:    []*collogspb.ExportLogsServiceRequest{foreignAgentControlLogs(withWorker, "RUNNING")},
		metrics: []*colmetricspb.ExportMetricsServiceRequest{cannedTokenMetrics(foreignLoopSpanID)},
	}
}

// The importer slice 4 landed is the sink the fetch is written for; the
// interface exists so internal/cloud can stay transport-only.
var _ cloud.TraceImportSink = (*enginetel.TraceImporter)(nil)

// recordingSink wraps the real importer and records the call sequence, so the
// fact that Seal happens once, after every stream, is asserted rather than
// assumed. FetchTrace serializes sink callbacks even though it overlaps the
// three streams, so the slice needs no lock of its own.
type recordingSink struct {
	inner cloud.TraceImportSink
	calls []string
}

func (s *recordingSink) ImportSpans(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	s.calls = append(s.calls, "spans")
	return s.inner.ImportSpans(ctx, req)
}

func (s *recordingSink) ImportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	s.calls = append(s.calls, "logs")
	return s.inner.ImportLogs(ctx, req)
}

func (s *recordingSink) ImportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	s.calls = append(s.calls, "metrics")
	return s.inner.ImportMetrics(ctx, req)
}

func (s *recordingSink) Seal(ctx context.Context) error {
	s.calls = append(s.calls, "seal")
	return s.inner.Seal(ctx)
}

// fetchToken is the DAGGER_CLOUD_TOKEN the tests authenticate with.
const fetchToken = "canned-cloud-token"

func fetchClient(t *testing.T) *cloud.OTLPClient {
	t.Helper()
	t.Setenv("DAGGER_CLOUD_TOKEN", fetchToken)
	cloudAuth, err := auth.GetCloudAuth(t.Context())
	require.NoError(t, err)
	client, err := cloud.NewOTLPClient(t.Context(), cloudAuth)
	require.NoError(t, err)
	return client
}

// fetchIntoDB is the whole slice, end to end: a live session already
// publishing into its own DB, a fake Cloud serving the source trace, and a
// real fetch folding the second into the first through the slice-4 importer.
func fetchIntoDB(t *testing.T, srv *fakeCloud) (*dagui.DB, *recordingSink) {
	t.Helper()
	db, sink := fetchTargets(t)
	srv.start(t)
	require.NoError(t, fetchClient(t).FetchTrace(t.Context(), srv.traceID, sink))
	return db, sink
}

func fetchTargets(t *testing.T) (*dagui.DB, *recordingSink) {
	t.Helper()
	db := dagui.NewDB()
	// The live session is already publishing by the time the fetch runs: its
	// root is the DB's root and its primary span.
	require.NoError(t, db.ExportSpans(context.Background(),
		telemetry.SpansFromPB(liveSessionTrace().GetResourceSpans())))
	return db, &recordingSink{inner: enginetel.NewTraceImporter(enginetel.TraceImportSinks{
		Spans:   db,
		Logs:    db.LogExporter(),
		Metrics: db.MetricExporter(),
	})}
}

// TestFetchStreamsTheWholeTraceIntoTheLiveDB is §5.1's promise on the wire:
// all three streams, unfiltered, into the DB the live session is already
// using — which is what makes the restored session the old session's TUI plus
// a live prompt rather than a private reconstruction of its conversation.
func TestFetchStreamsTheWholeTraceIntoTheLiveDB(t *testing.T) {
	srv := cannedCloud(true)
	db, _ := fetchIntoDB(t, srv)

	// The three streams are fetched concurrently, so the requests may land
	// in any order.
	require.ElementsMatch(t, []string{
		"GET /v1/traces/" + fetchTraceIDHex,
		"GET /v1/logs/" + fetchTraceIDHex,
		"GET /v1/metrics/" + fetchTraceIDHex,
	}, srv.paths(), "the fetch must pull all three streams of the trace")

	// Spans: the source session's tree, beside the live one.
	turn := db.Spans.Map[prettyTestSpanID(foreignTurnSpanID)]
	require.NotNil(t, turn, "the imported turn never reached the DB")
	require.Equal(t, "imported turn", turn.Name)
	require.NotNil(t, db.Spans.Map[prettyTestSpanID(liveTurnSpanID)],
		"the fetch disturbed the live session's spans")

	// Logs: the agent control records are attribute-only, and one of them
	// arrives with no body at all — the shape §12 flags as unverified and
	// §13.4's stopgap guards keep from panicking.
	scout := importedAgent(t, db, "scout")
	require.Equal(t, "RUNNING", scout.State, "the control records did not survive the fetch")

	// Metrics: attributed to the imported loop span, so the resumed session's
	// token totals continue rather than restarting at zero.
	points := db.MetricsBySpan[prettyTestSpanID(foreignLoopSpanID)][telemetry.LLMInputTokens]
	require.Len(t, points, 1, "the imported token metrics never reached the DB")
	require.Equal(t, int64(4200), points[0].Value)
}

type discardsMetricsSink struct{ *recordingSink }

func (discardsMetricsSink) DiscardsMetrics() bool { return true }

// A sink that has no use for metrics doesn't have them fetched.
func TestFetchSkipsDiscardedMetrics(t *testing.T) {
	srv := cannedCloud(true)
	_, sink := fetchTargets(t)
	srv.start(t)
	require.NoError(t, fetchClient(t).FetchTrace(t.Context(), srv.traceID, discardsMetricsSink{sink}))
	require.ElementsMatch(t, []string{
		"GET /v1/traces/" + fetchTraceIDHex,
		"GET /v1/logs/" + fetchTraceIDHex,
	}, srv.paths())
	require.Equal(t, "seal", sink.calls[len(sink.calls)-1])
}

// TestFetchSealsOnceAfterAllStreams pins the seal's place: the three streams
// overlap, so their payloads may reach the sink in any order, but Seal happens
// exactly once, after the last of them.
//
// Sealing early — or letting a span arrive after it — leaves the span with a
// stale end time, because the seal's fallback bound is "the newest timestamp
// seen", which only holds for one bounded fetch.
func TestFetchSealsOnceAfterAllStreams(t *testing.T) {
	srv := cannedCloud(true)
	db, sink := fetchIntoDB(t, srv)

	require.NotEmpty(t, sink.calls)
	require.Equal(t, "seal", sink.calls[len(sink.calls)-1],
		"the fetch must seal after every stream has been drained")
	require.ElementsMatch(t, []string{"spans", "logs", "metrics"}, sink.calls[:len(sink.calls)-1],
		"each stream delivers one payload, and the fetch seals exactly once")

	// The seal's effect, stated where a user would see it: the crashed
	// session's never-ended spans stop rendering as live work.
	sealedAt := time.Unix(foreignSealedAt, 0)
	for _, id := range []byte{foreignRootSpanID, foreignLoopSpanID, foreignWorkerSpanID} {
		span := db.Spans.Map[prettyTestSpanID(id)]
		require.NotNil(t, span, "span %d missing from the DB", id)
		require.False(t, span.IsRunning(), "%q still renders as live work", span.Name)
		require.True(t, span.Canceled, "%q was not sealed Canceled", span.Name)
		require.True(t, span.LeftRunning, "%q was not sealed LeftRunning", span.Name)
		require.True(t, span.EndTime.Equal(sealedAt),
			"%q sealed at %v, want the newest timestamp the capture carries (%v)",
			span.Name, span.EndTime, sealedAt)
	}
	require.False(t, importedAgent(t, db, "scout").Live(),
		"an agent whose session died must not report as live")

	// ...and the live session, which the fetch never touched, keeps running.
	require.True(t, db.Spans.Map[prettyTestSpanID(liveRootSpanID)].IsRunning(),
		"the fetch sealed the live trace too")
	require.Equal(t, prettyTestSpanID(liveRootSpanID), db.PrimarySpan,
		"the fetch repointed the primary span")
}

// TestFetchRestoresTheAgentsScrollback is what the fetch is FOR, asserted
// through the frontend rather than the DB: one roster entry spanning both of
// the agent's lives, and a transcript that opens with the turns the old
// session spoke.
func TestFetchRestoresTheAgentsScrollback(t *testing.T) {
	db, _ := fetchIntoDB(t, cannedCloud(false))

	require.Len(t, db.Agents(), 1, "the restored agent's two lives split the roster")

	handler := &focusShellHandler{target: importChiefAgentID}
	fe := focusTestFrontend(t, db, handler)
	fe.recalculateViewLocked()

	require.Equal(t, map[string]bool{"imported turn": true, "live turn": true},
		revealedNames(t, fe),
		"the fetched transcript must span both of the agent's lives")
}

// TestFetchSendsTheCloudAuthHeader covers the auth path end to end:
// auth.GetCloudAuth reads DAGGER_CLOUD_TOKEN into a Basic credential, and
// auth.GetDaggerCloudAuth renders the header Cloud expects, on every one of
// the three requests.
func TestFetchSendsTheCloudAuthHeader(t *testing.T) {
	srv := cannedCloud(false)
	fetchIntoDB(t, srv)

	want, err := auth.GetDaggerCloudAuth(t.Context(), fetchToken)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(want, "Basic "), "fixture: %q", want)

	headers := srv.authHeaders()
	require.Len(t, headers, 3)
	for i, got := range headers {
		require.Equal(t, want, got, "request %d went out unauthenticated", i)
	}
}

// TestFetchFailsOnATruncatedStream pins the protocol's biggest upgrade over
// the SSE era, where end-of-connection WAS end-of-trace and a dropped
// connection restored half a session silently. The terminal frame is the only
// end of trace; a stream that merely closes is a hole, and §12 settled that a
// hole fails the restore.
func TestFetchFailsOnATruncatedStream(t *testing.T) {
	srv := cannedCloud(false)
	srv.truncate = map[string]bool{"logs": true}
	_, sink := fetchTargets(t)
	srv.start(t)

	err := fetchClient(t).FetchTrace(t.Context(), srv.traceID, sink)
	require.ErrorContains(t, err, "truncated")
	requireSealedLast(t, sink, "a hole in one stream must still bound whatever the others imported")
}

// TestFetchFailsOnAnUndecodablePayload: a payload this client cannot decode is
// a lost fact — an agent's control record, a call payload, a whole subtree —
// and §12 settled that a trace which cannot be rebuilt fails the restore
// rather than degrading. The reference client warns and carries on, which is
// right for a view and wrong for a restore.
func TestFetchFailsOnAnUndecodablePayload(t *testing.T) {
	srv := cannedCloud(false)
	srv.garbage = map[string]bool{"logs": true}
	_, sink := fetchTargets(t)
	srv.start(t)

	err := fetchClient(t).FetchTrace(t.Context(), srv.traceID, sink)
	require.ErrorContains(t, err, "unmarshal logs")
	requireSealedLast(t, sink, "a payload this client cannot decode must still bound whatever the others imported")
}

// TestFetchFailsOnAnErrorResponse: an endpoint that is down, or a trace that
// is not there, must fail the command with what the server said — not import
// an empty trace and restore nothing.
//
// The other two streams overlap the failed one and may or may not have
// delivered by the time it is refused, so the assertion is on what the user
// would see: no span of the trace reached the DB.
func TestFetchFailsOnAnErrorResponse(t *testing.T) {
	srv := cannedCloud(false)
	srv.status = map[string]int{"traces": http.StatusServiceUnavailable}
	db, sink := fetchTargets(t)
	srv.start(t)

	err := fetchClient(t).FetchTrace(t.Context(), srv.traceID, sink)
	require.ErrorContains(t, err, "503")
	require.ErrorContains(t, err, "cloud is having a moment")
	require.NotContains(t, sink.calls, "spans", "the refused span stream reached the sink")
	requireNoImportedSpans(t, db)
}

// TestFetchFailsOnAnUnknownTrace: a trace ID Cloud does not have is a 404, and
// the restore says so rather than opening an empty session.
func TestFetchFailsOnAnUnknownTrace(t *testing.T) {
	srv := cannedCloud(false)
	db, sink := fetchTargets(t)
	srv.start(t)

	err := fetchClient(t).FetchTrace(t.Context(), "0123456789abcdef0123456789abcdef", sink)
	require.ErrorContains(t, err, "404")
	require.NotContains(t, sink.calls, "spans", "an unknown trace delivered spans")
	requireNoImportedSpans(t, db)
}

// requireSealedLast asserts that a fetch which failed partway still sealed,
// once, after its last import: the streams overlap, so a stream that failed
// cannot promise the others never delivered, but whatever they delivered must
// end up bounded rather than rendering as live work forever.
func requireSealedLast(t *testing.T, sink *recordingSink, msg string) {
	t.Helper()
	require.NotEmpty(t, sink.calls, msg)
	require.Equal(t, "seal", sink.calls[len(sink.calls)-1], msg)
	require.NotContains(t, sink.calls[:len(sink.calls)-1], "seal", "the fetch sealed more than once")
}

// requireNoImportedSpans asserts no span of the foreign trace was received by
// db. A log or metric stream that outran the refused span stream may have
// minted a stub for the span it is attributed to, which is not a received span
// and renders as nothing.
func requireNoImportedSpans(t *testing.T, db *dagui.DB) {
	t.Helper()
	for _, id := range []byte{foreignRootSpanID, foreignLoopSpanID, foreignWorkerSpanID, foreignTurnSpanID} {
		span := db.Spans.Map[prettyTestSpanID(id)]
		require.False(t, span != nil && span.Received, "span %d of the refused trace reached the DB", id)
	}
}

// TestFetchRequiresAuth: no credential is a clear instruction, not a 401 from
// three round trips later.
func TestFetchRequiresAuth(t *testing.T) {
	_, err := cloud.NewOTLPClient(t.Context(), nil)
	require.ErrorContains(t, err, "not authenticated")
}
