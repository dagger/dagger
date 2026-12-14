package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/dagger/dagger/dagql/dagui"
)

// anthropicUsage is one scripted reply of anthropicUsageServer: a streamed
// reply reporting this usage, or, with overloaded, a retryable error before
// any usage.
type anthropicUsage struct {
	input, output, cacheReads, cacheWrites int64
	overloaded                             bool
}

// anthropicUsageServer answers the Nth request with the Nth scripted reply.
func anthropicUsageServer(t *testing.T, script ...anthropicUsage) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		reply := script[requests]
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(typ string, data any) {
			enc, err := json.Marshal(data)
			if err != nil {
				panic(err)
			}
			_, _ = io.WriteString(w, "event: "+typ+"\ndata: "+string(enc)+"\n\n")
		}
		if reply.overloaded {
			event("error", map[string]any{"type": "error", "error": map[string]any{
				"type": "overloaded_error", "message": "Overloaded",
			}})
			return
		}
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":                reply.input,
				"output_tokens":               1,
				"cache_read_input_tokens":     reply.cacheReads,
				"cache_creation_input_tokens": reply.cacheWrites,
			},
		}})
		event("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "ok"},
		})
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		event("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": reply.output},
		})
		event("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(srv.Close)
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
}

// llmTokenMetricsPipeline records metrics the way the engine does for a
// client (a delta-temporality reader under one span) and exports them into a
// dagui DB, whose LLMTokenMetrics drives the status line's totals.
type llmTokenMetricsPipeline struct {
	ctx    context.Context
	span   dagui.SpanID
	reader *sdkmetric.ManualReader
	db     *dagui.DB
}

func newLLMTokenMetricsPipeline(t *testing.T, ctx context.Context) *llmTokenMetricsPipeline {
	t.Helper()
	reader := sdkmetric.NewManualReader(sdkmetric.WithTemporalitySelector(
		func(sdkmetric.InstrumentKind) metricdata.Temporality { return metricdata.DeltaTemporality }))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })
	// One span for every request, as an agent runtime's loop span is.
	ctx, span := tp.Tracer("test").Start(ctx, "agent")
	t.Cleanup(func() { span.End() })
	return &llmTokenMetricsPipeline{
		ctx:    telemetry.WithMeterProvider(ctx, mp),
		span:   dagui.SpanID{SpanID: span.SpanContext().SpanID()},
		reader: reader,
		db:     dagui.NewDB(),
	}
}

// export collects what was recorded since the last export, as one periodic
// export would, and exports it into the DB.
func (p *llmTokenMetricsPipeline) export(t *testing.T) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, p.reader.Collect(p.ctx, &rm))
	require.NoError(t, dagui.DBMetricExporter{DB: p.db}.Export(p.ctx, &rm))
}

func (p *llmTokenMetricsPipeline) totals(t *testing.T) dagui.LLMModelMetrics {
	t.Helper()
	snapshot := p.db.LLMTokenMetrics.Snapshot()
	require.Len(t, snapshot, 1)
	return snapshot[0]
}

// TestLLMTokenMetricsCountEveryRequest: an agent's requests all run under its
// loop span, so their token gauges share it. Each must still be counted in
// full, whether its usage lands in the same export as the previous request's
// (as consecutive steps of a turn often do) or in a later one.
func TestLLMTokenMetricsCountEveryRequest(t *testing.T) {
	srv, requests := anthropicUsageServer(t,
		anthropicUsage{input: 10, output: 47, cacheWrites: 46998},
		anthropicUsage{input: 10, output: 39, cacheReads: 46998, cacheWrites: 14},
		anthropicUsage{input: 6, output: 5, cacheReads: 47012, cacheWrites: 14},
	)
	client := newAnthropicClient(&LLMEndpoint{Provider: Anthropic, Key: "key", BaseURL: srv.URL, Model: "claude-test"})
	p := newLLMTokenMetricsPipeline(t, t.Context())

	send := func() {
		t.Helper()
		_, err := client.SendQuery(p.ctx, llmTestHistory(), nil, &LLMCallOpts{})
		require.NoError(t, err)
	}
	send()
	send()
	p.export(t) // both requests in one export
	shown := p.db.MetricsBySpan[p.span][telemetry.LLMOutputTokens]
	require.Len(t, shown, 1)
	require.Equal(t, int64(39), shown[0].Value, "the span shows its latest request")
	send()
	p.export(t)
	p.export(t) // nothing new

	require.Equal(t, 3, requests())
	got := p.totals(t)
	require.Equal(t, int64(10+10+6), got.InputTokens)
	require.Equal(t, int64(47+39+5), got.OutputTokens)
	require.Equal(t, int64(46998+47012), got.CachedTokenReads)
	require.Equal(t, int64(46998+14+14), got.CachedTokenWrites)
}

func TestLLMRequestIDsSortByStart(t *testing.T) {
	start := time.Unix(1, 999)
	ids := []string{
		newLLMRequestID(start),
		newLLMRequestID(start.Add(time.Nanosecond)),
		newLLMRequestID(start.Add(time.Second)),
		newLLMRequestID(start.Add(time.Hour * 24 * 365 * 100)),
	}
	require.True(t, slices.IsSorted(ids), "%v", ids)
	require.NotEqual(t, newLLMRequestID(start), newLLMRequestID(start))
}

// TestLLMTokenMetricsCountRetriedRequestOnce: a retry runs under the same span
// as the attempt it replaces. An attempt that failed before reporting usage
// adds nothing, and the attempt that succeeds is counted once.
func TestLLMTokenMetricsCountRetriedRequestOnce(t *testing.T) {
	ctx, _ := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
	require.NoError(t, err)
	endpoint, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	srv, requests := anthropicUsageServer(t,
		anthropicUsage{input: 100, output: 20, cacheWrites: 500},
		anthropicUsage{overloaded: true},
		anthropicUsage{input: 120, output: 30, cacheReads: 500, cacheWrites: 20},
	)
	endpoint.Client = newAnthropicClient(&LLMEndpoint{Provider: Anthropic, Key: "key", BaseURL: srv.URL, Model: "claude-test"})
	p := newLLMTokenMetricsPipeline(t, ctx)

	_, err = llm.sendQueryWithRetry(p.ctx, nil, llmTestHistory(), nil, "", 0)
	require.NoError(t, err)
	_, err = llm.sendQueryWithRetry(p.ctx, nil, llmTestHistory(), nil, "", 0)
	require.NoError(t, err)
	p.export(t)

	require.Equal(t, 3, requests(), "the overloaded attempt was retried")
	got := p.totals(t)
	require.Equal(t, int64(100+120), got.InputTokens)
	require.Equal(t, int64(20+30), got.OutputTokens)
	require.Equal(t, int64(500), got.CachedTokenReads)
	require.Equal(t, int64(500+20), got.CachedTokenWrites)
}
