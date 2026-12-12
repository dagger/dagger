package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/clientdb"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

const (
	segment1Span = "00000000000000d1"
	segment2Span = "00000000000000d2"
)

// continuingSession is a later session of the CLI that registered the
// archive of archiveTestTrace, connecting with the same continuation token:
// a parked `dagger agent` reconnecting. Its main client's live telemetry
// streams have ended, so a subscription drains what is stored and ends.
func continuingSession(t *testing.T, srv *Server, token string) (*daggerSession, *clientRecord) {
	t.Helper()
	return continuingSessionNamed(t, srv, "rejoined", token)
}

func continuingSessionNamed(t *testing.T, srv *Server, id, token string) (*daggerSession, *clientRecord) {
	t.Helper()
	ended := make(chan struct{})
	close(ended)
	sess := &daggerSession{sessionID: id, mainClientCallerID: id + "-main", clientRecords: map[string]*clientRecord{}, telemetryEnded: ended}
	sess.telemetryPubSub = NewPubSub(srv)
	md := &engine.ClientMetadata{ClientSecretToken: "secret", ArchiveContinuationToken: token, PrimaryTraceID: archiveTestTrace}
	shutdown := make(chan struct{})
	close(shutdown)
	record := &clientRecord{daggerSession: sess, clientID: sess.mainClientCallerID, clientMetadata: md, shutdownCh: shutdown}
	sess.clientRecords[record.clientID] = record
	srv.continueArchiveStore(t.Context(), sess, md)
	t.Cleanup(sess.releaseMainTelemetryStore)
	return sess, record
}

// liveRead requests one of a client's live telemetry endpoints and returns
// its frames' span names (traces) or log bodies (logs) with the cursor of its
// hello frame. cursor, when not negative, resumes there. It checks the
// frames' cursors as the engine client does: each data frame's above the
// last, counting from the cursor it asked for (the hello frame's for none),
// and the terminal frame's the last one's.
func liveRead(t *testing.T, handler func(http.ResponseWriter, *http.Request, *clientRecord) error, record *clientRecord, method, path string, body any, cursor int64) (values []string, spans []string, hello int64) {
	values, spans, hello, _ = liveReadWithHeaders(t, handler, record, method, path, body, cursor)
	return values, spans, hello
}

func liveReadWithHeaders(t *testing.T, handler func(http.ResponseWriter, *http.Request, *clientRecord) error, record *clientRecord, method, path string, body any, cursor int64) (values []string, spans []string, hello int64, header http.Header) {
	t.Helper()
	ts := httptest.NewServer(httpHandlerFunc(handler, record))
	t.Cleanup(ts.Close)
	var reqBody []byte
	if body != nil {
		var err error
		reqBody, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, bytes.NewReader(reqBody))
	require.NoError(t, err)
	req.Header.Set("Accept", enginetel.LiveContentType)
	if cursor >= 0 {
		req.Header.Set(enginetel.LiveCursorHeader, strconv.FormatInt(cursor, 10))
	}
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	header = resp.Header
	hello = -1
	clientCursor := max(cursor, 0)
	// Only the pushes' cursors count from the client's: a query's frames
	// carry its own read positions.
	push := method == http.MethodGet
	for {
		kind, frameCursor, payload, err := enginetel.ReadLiveFrame(resp.Body)
		require.NoError(t, err)
		switch kind {
		case enginetel.LiveFrameHello:
			hello = frameCursor
			if cursor < 0 {
				// Named none: the stream starts where it says.
				clientCursor = frameCursor
			} else {
				require.Equal(t, cursor, frameCursor, "hello cursor")
			}
			continue
		case enginetel.LiveFrameTerminal:
			if push {
				require.Equal(t, clientCursor, frameCursor, "terminal cursor")
			}
			return values, spans, hello, header
		}
		if push {
			require.Greater(t, frameCursor, clientCursor, "data frame cursor")
			clientCursor = frameCursor
		}
		var traces coltracepb.ExportTraceServiceRequest
		if path == "/v1/traces" || path == enginetel.LiveSpanQueryPath {
			require.NoError(t, proto.Unmarshal(payload, &traces))
			for _, rs := range traces.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, span := range ss.Spans {
						values = append(values, span.Name)
						spans = append(spans, hex.EncodeToString(span.SpanId))
					}
				}
			}
			continue
		}
		var logs collogspb.ExportLogsServiceRequest
		require.NoError(t, proto.Unmarshal(payload, &logs))
		for _, rl := range logs.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					values = append(values, lr.GetBody().GetStringValue())
					spans = append(spans, hex.EncodeToString(lr.SpanId))
				}
			}
		}
	}
}

// TestArchiveContinuesIntoItsStore: a session that reconnects under its
// trace with the archive's continuation token records into the archive's own
// store, after the earlier session's rows. Its live reads see the earlier
// segment on demand, its live pushes carry only its own, and the archive it
// seals holds both segments with the newest session's agent state.
func TestArchiveContinuesIntoItsStore(t *testing.T) {
	const token = "cli-process-token"
	srv, first, db, _ := archiveFixtureWithContinuation(t, token)
	require.NoError(t, srv.archives.SetTitle(archiveTestTrace, "parked agent"))

	// Segment 1: a span with a line of output, besides the fixture's agent
	// control record and its conversation's call payload.
	_, err := db.AppendSpans([]clientdb.Span{{TraceID: archiveTestTrace, SpanID: segment1Span, Name: "segment 1"}})
	require.NoError(t, err)
	_, err = db.AppendLogs([]clientdb.Log{logQueryRow(t, segment1Span, "segment 1 output")})
	require.NoError(t, err)
	segment1End := db.HighWater()
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
	sealed, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, sealed.State, sealed.Failure)

	// Segment 2 connects: its main client takes over the archive's store.
	rejoined, record := continuingSession(t, srv, token)
	require.Equal(t, "main", rejoined.mainStore.id)
	require.Equal(t, segment1End, rejoined.mainStore.base)
	require.Equal(t, "main", record.telemetryStoreID())

	// Before it records anything, its pushes carry nothing. Their hello
	// frame names its segment's start, which a client that named no cursor
	// counts from, and their terminal frame agrees.
	names, _, hello, header := liveReadWithHeaders(t, rejoined.telemetryPubSub.TracesSubscribeHandler, record, http.MethodGet, "/v1/traces", nil, -1)
	require.Empty(t, names)
	require.Equal(t, segment1End.Spans, hello)
	require.Contains(t, strings.Split(header.Get(enginetel.LiveFeaturesHeader), ","), enginetel.LiveFeatureStoreContinuation)
	base, err := enginetel.ParseLiveStoreBase(header.Get(enginetel.LiveStoreBaseHeader))
	require.NoError(t, err)
	require.Equal(t, enginetel.LiveStoreBase{Spans: segment1End.Spans, Logs: segment1End.Logs, Metrics: segment1End.Metrics}, base)
	bodies, _, hello := liveRead(t, rejoined.telemetryPubSub.LogsSubscribeHandler, record, http.MethodGet, "/v1/logs?display=presence", nil, -1)
	require.Empty(t, bodies)
	require.Equal(t, segment1End.Logs, hello)

	// Its telemetry, routed as usual, lands in that store, and its first
	// agent control record continues the archive into it.
	origin := attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, record.clientID)
	span := tracetest.SpanStub{
		Name:        "segment 2",
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{0, 0, 0, 0, 0, 0, 0, 0xd2}}),
		StartTime:   time.Now(), EndTime: time.Now(),
		Attributes: []attribute.KeyValue{origin},
	}.Snapshot()
	require.NoError(t, sessionSpanExporter{sess: rejoined, ps: rejoined.telemetryPubSub}.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{span}))
	line := scopedLogRecord(t, "test", attribute.StringValue("segment 2 output"), origin)
	agent := archiveAgent()
	agent.Namespace.Session = rejoined.sessionID
	agent.Revision = 1
	// The restored conversation's recipe was recorded by segment 1.
	agent.Digest = call.New().Append(&ast.Type{NamedType: "LLM", NonNull: true}, "llm").Digest().String()
	control := controlTestRecord(t, agent.Record())
	control.AddAttributes(origin)
	require.NoError(t, sessionLogExporter{sess: rejoined, ps: rejoined.telemetryPubSub}.Export(t.Context(), []sdklog.Record{line, control}))

	continued, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateActive, continued.State)
	require.Equal(t, "main", continued.MainClientID, "the archive keeps its store")
	require.Equal(t, 2, continued.SegmentCount())
	require.True(t, continued.StartedAt.Equal(sealed.StartedAt))
	require.Equal(t, "parked agent", continued.Title)
	require.True(t, srv.archives.KeepSet()["main"])
	size, err := srv.clientDBs.StoreSize(record.clientID)
	require.NoError(t, err)
	require.Zero(t, size, "the continuing main client has no store of its own")

	// Live reads see segment 1 on demand, with its row IDs unchanged.
	names, _, _ = liveRead(t, rejoined.telemetryPubSub.SpansQueryHandler, record, http.MethodPost, enginetel.LiveSpanQueryPath,
		clientdb.SpanQuery{Spans: []string{segment1Span}}, -1)
	require.Equal(t, []string{"segment 1"}, names)
	bodies, _, _ = liveRead(t, rejoined.telemetryPubSub.LogsQueryHandler, record, http.MethodPost, "/v1/logs/query",
		archive.LogQuery{Spans: []archive.LogSpan{{SpanID: segment1Span}}}, -1)
	require.Equal(t, []string{"segment 1 output"}, bodies)

	// Live pushes start at segment 2.
	names, _, hello = liveRead(t, rejoined.telemetryPubSub.TracesSubscribeHandler, record, http.MethodGet, "/v1/traces", nil, -1)
	require.Equal(t, segment1End.Spans, hello)
	require.Equal(t, []string{"segment 2"}, names)
	bodies, _, hello = liveRead(t, rejoined.telemetryPubSub.LogsSubscribeHandler, record, http.MethodGet, "/v1/logs", nil, -1)
	require.Equal(t, segment1End.Logs, hello)
	require.Contains(t, bodies, "segment 2 output")
	require.NotContains(t, bodies, "segment 1 output")
	require.Len(t, bodies, 2, "segment 2's output and control record")
	_, presence, hello := liveRead(t, rejoined.telemetryPubSub.LogsSubscribeHandler, record, http.MethodGet, "/v1/logs?display=presence", nil, -1)
	require.Equal(t, segment1End.Logs, hello)
	require.NotEmpty(t, presence)
	require.NotContains(t, presence, segment1Span)
	// A subscription that names a cursor resumes there, even in an earlier
	// segment.
	names, _, hello = liveRead(t, rejoined.telemetryPubSub.TracesSubscribeHandler, record, http.MethodGet, "/v1/traces", nil, 0)
	require.Zero(t, hello)
	require.Equal(t, []string{"segment 1", "segment 2"}, names)

	// Segment 2 seals the archive: its streams hold both segments, and its
	// bootstrap is segment 2's roster.
	rejoined.archiveExpected = agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{agent.Key: agent.Revision}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
	require.NoError(t, srv.finalizeSessionArchive(t.Context(), rejoined, nil))
	resealed, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, resealed.State, resealed.Failure)
	require.Equal(t, "main", resealed.MainClientID)
	require.Equal(t, 2, resealed.SegmentCount())

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, srv.serveArchiveHTTP(w, r, record))
	}))
	t.Cleanup(httpServer.Close)
	client, err := archive.NewClientWithURL(httpServer.Client(), httpServer.URL)
	require.NoError(t, err)
	var archived []string
	_, err = client.Traces(t.Context(), archiveTestTrace, archive.StreamOptions{HighWater: resealed.HighWater.Spans}, func(_ int64, batch *coltracepb.ExportTraceServiceRequest) error {
		for _, rs := range batch.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					archived = append(archived, span.Name)
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"segment 1", "segment 2"}, archived)
	var archivedLogs []string
	_, err = client.Logs(t.Context(), archiveTestTrace, archive.StreamOptions{HighWater: resealed.HighWater.Logs}, func(_ int64, batch *collogspb.ExportLogsServiceRequest) error {
		for _, rl := range batch.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					if body := lr.GetBody().GetStringValue(); body != "" {
						archivedLogs = append(archivedLogs, body)
					}
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"segment 1 output", "segment 2 output"}, archivedLogs)
	result, err := client.Bootstrap(t.Context(), archiveTestTrace, nil)
	require.NoError(t, err)
	require.Equal(t, []archive.AgentRevision{{Key: agent.Key, Revision: 1}}, result.Header.Completion.Agents,
		"the bootstrap is the newest session's roster")
}

// TestArchiveFallbackKeepsTheArchiveStore: a session that connects while the
// session it continues is still archiving, and outwaits the engine's wait,
// falls back to a store of its own. Once the predecessor has sealed, that
// session must not take the archive over: the archive keeps its store, with
// everything recorded before the session connected, and store GC keeps it.
func TestArchiveFallbackKeepsTheArchiveStore(t *testing.T) {
	const token = "cli-process-token"
	srv, first, _, _ := archiveFixtureWithContinuation(t, token)
	require.NoError(t, srv.archives.SetTitle(archiveTestTrace, "parked agent"))

	// The rejoining session connects while the first still archives, with
	// a wait that runs out.
	ended := make(chan struct{})
	close(ended)
	fallback := &daggerSession{sessionID: "fallback", mainClientCallerID: "fallback-main", clientRecords: map[string]*clientRecord{}, telemetryEnded: ended}
	fallback.telemetryPubSub = NewPubSub(srv)
	md := &engine.ClientMetadata{ClientSecretToken: "secret", ArchiveContinuationToken: token, PrimaryTraceID: archiveTestTrace}
	fallback.clientRecords[fallback.mainClientCallerID] = &clientRecord{daggerSession: fallback, clientID: fallback.mainClientCallerID, clientMetadata: md}
	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	srv.continueArchiveStore(waitCtx, fallback, md)
	t.Cleanup(fallback.releaseMainTelemetryStore)
	require.Empty(t, fallback.mainStore.id, "the wait ran out: the session records into its own store")

	require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
	sealed, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, archive.StateClosed, sealed.State, sealed.Failure)

	// Its first agent control record would register the archive.
	require.ErrorIs(t, fallback.ensureArchive(archiveTestTrace), archive.ErrContinuationStoreMismatch)
	m, err := srv.archives.Manifest(archiveTestTrace)
	require.NoError(t, err)
	require.Equal(t, sealed, m, "the archive is as its first session sealed it")
	keep := srv.archives.KeepSet()
	require.True(t, keep[first.mainClientCallerID], "the archive's store is kept from store GC")
	require.False(t, keep[fallback.mainClientCallerID])
}

// TestArchiveContinuationWaitsForItsPredecessor: a session that connects
// while the session it continues is still archiving waits for it to seal,
// and leaves its main client its own store when the wait runs out or the
// token does not match.
func TestArchiveContinuationWaitsForItsPredecessor(t *testing.T) {
	const token = "cli-process-token"
	t.Run("waits", func(t *testing.T) {
		srv, first, _, _ := archiveFixtureWithContinuation(t, token)
		done := make(chan *daggerSession)
		go func() {
			sess, _ := continuingSession(t, srv, token)
			done <- sess
		}()
		select {
		case <-done:
			t.Fatal("continued an archive that is still active")
		case <-time.After(50 * time.Millisecond):
		}
		require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
		rejoined := <-done
		require.Equal(t, "main", rejoined.mainStore.id)
	})
	t.Run("unregistered predecessor", func(t *testing.T) {
		// A continuing session whose rejoin failed before it restored an
		// agent never registers the archive, which stays closed; the next
		// one still waits for it to let go of the store.
		srv, first, _, _ := archiveFixtureWithContinuation(t, token)
		require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
		failed, _ := continuingSessionNamed(t, srv, "failed", token)
		require.Equal(t, "main", failed.mainStore.id)
		done := make(chan *daggerSession)
		go func() {
			sess, _ := continuingSessionNamed(t, srv, "retried", token)
			done <- sess
		}()
		select {
		case <-done:
			t.Fatal("two sessions record into the store at once")
		case <-time.After(50 * time.Millisecond):
		}
		failed.releaseMainTelemetryStore()
		retried := <-done
		require.Equal(t, "main", retried.mainStore.id)
	})
	t.Run("other token", func(t *testing.T) {
		srv, first, _, _ := archiveFixtureWithContinuation(t, token)
		require.NoError(t, srv.finalizeSessionArchive(t.Context(), first, nil))
		other, record := continuingSession(t, srv, "another-cli-token")
		require.Empty(t, other.mainStore.id)
		require.Equal(t, record.clientID, record.telemetryStoreID())
		require.Equal(t, clientdb.HighWater{}, record.liveStreamBase())
		// The engine still lists the feature; the session says it didn't
		// continue a store by leaving out its base.
		_, _, hello, header := liveReadWithHeaders(t, other.telemetryPubSub.TracesSubscribeHandler, record, http.MethodGet, "/v1/traces", nil, -1)
		require.Zero(t, hello)
		require.Contains(t, strings.Split(header.Get(enginetel.LiveFeaturesHeader), ","), enginetel.LiveFeatureStoreContinuation)
		require.Empty(t, header.Get(enginetel.LiveStoreBaseHeader))
	})
}
