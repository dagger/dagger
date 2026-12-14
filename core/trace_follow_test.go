package core

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/dagger/dagger/internal/cloud/otlpstream"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/proto"
)

const (
	followTraceID = "000102030405060708090a0b0c0d0e0f"
	followRootID  = "0000000000000001"
)

type followTestServer struct {
	*logCaptureTestServer
	session context.Context
}

func (s *followTestServer) SessionScopedContext(context.Context) (context.Context, error) {
	return s.session, nil
}

// Keep all three streams alive with heartbeats until the test supplies a
// payload, a terminal (closed channel), or a Cloud error (nil payload).
type followCloud struct {
	traces, logs, metrics chan proto.Message
	requests, active      atomic.Int32
	stopSession           context.CancelFunc
	ctx                   context.Context
	live                  *clientdb.DB
	tools                 *LLMToolSet
}

func newFollowCloud(t *testing.T) *followCloud {
	t.Helper()
	f := &followCloud{traces: make(chan proto.Message, 4), logs: make(chan proto.Message, 4), metrics: make(chan proto.Message, 4)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.active.Add(1)
		defer f.active.Add(-1)
		var frames chan proto.Message
		switch r.URL.Path {
		case "/v1/traces/" + followTraceID:
			frames = f.traces
		case "/v1/logs/" + followTraceID:
			frames = f.logs
		case "/v1/metrics/" + followTraceID:
			frames = f.metrics
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", otlpstream.ContentType)
		fw := otlpstream.NewFrameWriter(w)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if fw.WriteHeartbeat() != nil {
					return
				}
			case msg, ok := <-frames:
				if !ok {
					_ = fw.WriteTerminal()
					return
				}
				if msg == nil {
					_ = fw.WriteError("private Cloud response")
					return
				}
				data, err := proto.Marshal(msg)
				if err != nil {
					t.Error(err)
					return
				}
				if fw.WriteData(data) != nil {
					return
				}
			}
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DAGGER_CLOUD_URL", server.URL)
	dbs := clientdb.NewDBs(t.TempDir())
	live, err := dbs.Open(t.Context(), "capture-test")
	require.NoError(t, err)
	f.live = live
	t.Cleanup(func() { require.NoError(t, live.Close()) })
	session, stop := context.WithCancel(t.Context())
	f.stopSession = stop
	t.Cleanup(stop)
	meta := &engine.ClientMetadata{CloudAuth: &auth.Cloud{Token: &oauth2.Token{AccessToken: "test"}}}
	f.ctx = ContextWithQuery(t.Context(), &Query{Server: &followTestServer{
		logCaptureTestServer: &logCaptureTestServer{mockServer: &mockServer{clientMetadata: meta}, dbs: dbs},
		session:              session,
	}})
	f.tools = NewLLMToolSet()
	newMCP().loadBuiltins(&dagql.Server{}, f.tools)
	return f
}

func (f *followCloud) call(ctx context.Context, name string, args map[string]any) (string, error) {
	tool, err := newMCP().LookupTool(name, f.tools.Order)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := tool.Call(ctx, args)
	return fmt.Sprint(result), err
}

func (f *followCloud) invoke(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	result, err := f.call(f.ctx, name, args)
	require.NoError(t, err, name)
	return result
}

func followRoot(end uint64) *coltracepb.ExportTraceServiceRequest {
	tid, _ := hex.DecodeString(followTraceID)
	sid, _ := hex.DecodeString(followRootID)
	root := &tracepb.Span{TraceId: tid, SpanId: sid, Name: "remote work", StartTimeUnixNano: 100, EndTimeUnixNano: end}
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{root}}}}}}
}

func TestLoadTraceFollowsCloud(t *testing.T) {
	f := newFollowCloud(t)
	load := map[string]any{"trace": followTraceID}
	inspect := map[string]any{"span": followRootID, "view": "inspect"}
	f.traces <- followRoot(0)
	first := f.invoke(t, "LoadTrace", load)
	require.Contains(t, first, "still running")
	require.Contains(t, first, "1 span so far")
	require.Contains(t, first, followRootID)
	require.Contains(t, first, "may change")
	require.Contains(t, first, "LoadTrace again")
	require.Contains(t, f.invoke(t, "ReadTrace", inspect), "still running")

	// The original call's context is now canceled. Race readers and status
	// requests with later spans and call payloads on the same connection.
	const callID = "0000000000000002"
	fixture, _, _ := callInspectStore(t, callInspectRecipe(t))
	rows, err := fixture.SelectSpansLatest(t.Context(), map[string]struct{}{callID: {}})
	require.NoError(t, err)
	rows[0].StartTime = 120
	_, err = fixture.AppendLogs([]clientdb.Log{persistedCaptureLog(t, followTraceID, callID, "stdout", stringLogBody("new output\n"))})
	require.NoError(t, err)
	logs, err := fixture.SelectLogsSince(t.Context(), clientdb.SelectLogsSinceParams{Limit: 100})
	require.NoError(t, err)
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			status, err := f.call(f.ctx, "LoadTrace", load)
			if err == nil && !strings.Contains(status, "still running") {
				err = fmt.Errorf("unexpected status: %s", status)
			}
			if err == nil {
				_, err = f.call(f.ctx, "FindSpans", map[string]any{})
			}
			results <- err
		}()
	}
	f.traces <- &coltracepb.ExportTraceServiceRequest{ResourceSpans: telemetry.SpansToPB([]sdktrace.ReadOnlySpan{rows[0].ReadOnly()})}
	f.logs <- &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(logs)}
	for range cap(results) {
		require.NoError(t, <-results)
	}
	require.Eventually(t, func() bool {
		result, err := f.call(f.ctx, "ReadLogs", map[string]any{"span": followRootID})
		return err == nil && strings.Contains(result, "new output")
	}, 3*time.Second, 10*time.Millisecond)
	require.Contains(t, f.invoke(t, "FindSpans", map[string]any{}), callID)
	require.Contains(t, f.invoke(t, "FindCalls", map[string]any{"query": "example.com/repo"}), "git(")
	require.Contains(t, f.invoke(t, "InspectCall", map[string]any{"span": callID, "view": "tree"}), "https://example.com/repo")
	require.Contains(t, f.invoke(t, "LoadTrace", load), "2 spans so far")
	require.Empty(t, f.live.SpanIDs())
	exported, err := f.live.SelectLogsSince(f.ctx, clientdb.SelectLogsSinceParams{Limit: 100})
	require.NoError(t, err)
	require.Empty(t, exported)

	f.traces <- followRoot(200)
	close(f.traces)
	close(f.logs)
	require.Eventually(t, func() bool {
		status, err := f.call(f.ctx, "LoadTrace", load)
		return err == nil && strings.Contains(status, "Still loading")
	}, 3*time.Second, 10*time.Millisecond)
	child := map[string]any{"span": callID, "view": "inspect"}
	require.Contains(t, f.invoke(t, "ReadTrace", child), "still running", "metrics have not reached terminal yet")
	close(f.metrics)
	require.Eventually(t, func() bool {
		status, err := f.call(f.ctx, "LoadTrace", load)
		return err == nil && strings.Contains(status, "Loaded trace")
	}, 3*time.Second, 10*time.Millisecond)
	require.Contains(t, f.invoke(t, "LoadTrace", load), "2 spans)")
	require.Contains(t, f.invoke(t, "ReadTrace", child), "completion unrecorded")
	require.Contains(t, f.invoke(t, "ReadTrace", inspect), "duration: 100ns")
	require.Equal(t, int32(3), f.requests.Load())
}

func TestLoadTraceHeartbeatsAndSessionCancellation(t *testing.T) {
	f := newFollowCloud(t)
	load := map[string]any{"trace": followTraceID}
	first := f.invoke(t, "LoadTrace", load)
	require.Contains(t, first, "Still loading")
	require.Contains(t, first, "0 spans so far")
	require.NotContains(t, first, "still running")
	f.traces <- followRoot(0)
	require.Eventually(t, func() bool {
		status, err := f.call(f.ctx, "LoadTrace", load)
		return err == nil && strings.Contains(status, "still running")
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(3), f.active.Load())
	f.stopSession()
	require.Eventually(t, func() bool { return f.active.Load() == 0 && !f.live.HasImports() }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(3), f.requests.Load())
}

func TestLoadTraceCanceledWaiter(t *testing.T) {
	f := newFollowCloud(t)
	load := map[string]any{"trace": followTraceID}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.call(ctx, "LoadTrace", load)
		done <- err
	}()
	require.Eventually(t, func() bool { return f.active.Load() == 3 }, 2*time.Second, 10*time.Millisecond)
	// A concurrent call should not itself wait for a root or the fallback.
	poll, stop := context.WithTimeout(f.ctx, time.Second)
	defer stop()
	status, err := f.call(poll, "LoadTrace", load)
	require.NoError(t, err)
	require.Contains(t, status, "Still loading")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	f.traces <- followRoot(200)
	close(f.traces)
	close(f.logs)
	close(f.metrics)
	require.Eventually(t, func() bool {
		status, err := f.call(f.ctx, "LoadTrace", load)
		return err == nil && strings.Contains(status, "Loaded trace")
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(3), f.requests.Load())
}

func TestLoadTraceBackgroundFailure(t *testing.T) {
	f := newFollowCloud(t)
	load := map[string]any{"trace": followTraceID}
	f.traces <- followRoot(0)
	require.Contains(t, f.invoke(t, "LoadTrace", load), "still running")
	f.logs <- nil
	require.Eventually(t, func() bool { return f.active.Load() == 0 && !f.live.HasImports() }, 2*time.Second, 10*time.Millisecond)
	_, err := f.call(f.ctx, "LoadTrace", load)
	require.ErrorContains(t, err, "partial data was discarded")
	require.ErrorContains(t, err, "retry")
	require.NotContains(t, err.Error(), "private Cloud response")
	require.Equal(t, int32(3), f.requests.Load())
	f.traces <- followRoot(200)
	close(f.traces)
	close(f.logs)
	close(f.metrics)
	require.Contains(t, f.invoke(t, "LoadTrace", load), "Loaded trace")
	require.Equal(t, int32(6), f.requests.Load())
}
