package dagui_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
)

func llmTokenPoint(model, span string, value int64) metricdata.DataPoint[int64] {
	return metricdata.DataPoint[int64]{
		Attributes: attribute.NewSet(
			attribute.String("model", model),
			attribute.String("provider", "test"),
			attribute.String(telemetry.MetricsSpanIDAttr, span),
		),
		Value: value,
	}
}

func TestLLMTokenMetricsAggregatesGaugeLastValues(t *testing.T) {
	metrics := &dagui.LLMTokenMetrics{}

	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-1", 10))
	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-1", 10))
	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-1", 15))
	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-2", 7))

	snapshot := metrics.Snapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, int64(22), snapshot[0].InputTokens)
}

func llmRequestTokenPoint(span, request string, value int64) metricdata.DataPoint[int64] {
	return metricdata.DataPoint[int64]{
		Attributes: attribute.NewSet(
			attribute.String("model", "model-a"),
			attribute.String("provider", "test"),
			attribute.String(telemetry.MetricsSpanIDAttr, span),
			attribute.String(telemetryattrs.LLMRequestIDAttr, request),
		),
		Value: value,
	}
}

// TestLLMTokenMetricsSumsRequestsOfOneSpan: requests made under the same span
// (every step of an agent's turns) are told apart by their request ID, so
// each counts in full, even when it reports no more than the one before.
func TestLLMTokenMetricsSumsRequestsOfOneSpan(t *testing.T) {
	metrics := &dagui.LLMTokenMetrics{}

	metrics.Aggregate(telemetry.LLMInputTokensCacheReads, llmRequestTokenPoint("span-1", "req-1", 46998))
	metrics.Aggregate(telemetry.LLMInputTokensCacheReads, llmRequestTokenPoint("span-1", "req-2", 47012))
	metrics.Aggregate(telemetry.LLMInputTokens, llmRequestTokenPoint("span-1", "req-1", 10))
	metrics.Aggregate(telemetry.LLMInputTokens, llmRequestTokenPoint("span-1", "req-2", 10))

	snapshot := metrics.Snapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, int64(46998+47012), snapshot[0].CachedTokenReads)
	require.Equal(t, int64(20), snapshot[0].InputTokens)
}

// TestLLMTokenMetricsCountsStreamingRequestOnce: a request streaming across
// several exports reports its cumulative usage in each; only the increases
// count, interleaved with another request's exports or not.
func TestLLMTokenMetricsCountsStreamingRequestOnce(t *testing.T) {
	metrics := &dagui.LLMTokenMetrics{}

	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-1", 1))
	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-2", 4))
	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-1", 30))
	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-1", 30))
	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-2", 9))
	metrics.Aggregate(telemetry.LLMOutputTokens, llmRequestTokenPoint("span-1", "req-1", 47))

	snapshot := metrics.Snapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, int64(47+9), snapshot[0].OutputTokens)
}

// TestLLMTokenMetricsSpanShowsLatestRequest: requests sharing a span reach the
// DB together, in no particular order, when they land in one export. The span
// shows the latest request's usage, as when they were one series.
func TestLLMTokenMetricsSpanShowsLatestRequest(t *testing.T) {
	const span = "0000000000000001"
	export := func(db *dagui.DB, points ...metricdata.DataPoint[int64]) {
		t.Helper()
		require.NoError(t, dagui.DBMetricExporter{DB: db}.Export(t.Context(), &metricdata.ResourceMetrics{
			ScopeMetrics: []metricdata.ScopeMetrics{{Metrics: []metricdata.Metrics{{
				Name: telemetry.LLMInputTokens,
				Data: metricdata.Gauge[int64]{DataPoints: points},
			}}}},
		}))
	}
	spanID, err := trace.SpanIDFromHex(span)
	require.NoError(t, err)
	shown := func(db *dagui.DB) int64 {
		points := db.MetricsBySpan[dagui.SpanID{SpanID: spanID}][telemetry.LLMInputTokens]
		require.Len(t, points, 1)
		return points[0].Value
	}

	earlier := llmRequestTokenPoint(span, "0000000000000001-a", 111)
	later := llmRequestTokenPoint(span, "0000000000000002-b", 222)
	for _, order := range [][]metricdata.DataPoint[int64]{{earlier, later}, {later, earlier}} {
		db := dagui.NewDB()
		export(db, order...)
		require.Equal(t, int64(222), shown(db))
		require.Equal(t, int64(333), db.LLMTokenMetrics.Snapshot()[0].InputTokens)
	}

	// Points without request IDs (older engines) keep the last one exported.
	db := dagui.NewDB()
	export(db, llmTokenPoint("model-a", span, 5), llmTokenPoint("model-b", span, 3))
	require.Equal(t, int64(3), shown(db))
}

func TestLLMTokenMetricsTreatsGaugeDropAsFreshBaseline(t *testing.T) {
	metrics := &dagui.LLMTokenMetrics{}

	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-1", 10))
	metrics.Aggregate(telemetry.LLMInputTokens, llmTokenPoint("model-a", "span-1", 3))

	snapshot := metrics.Snapshot()
	require.Len(t, snapshot, 1)
	require.Equal(t, int64(13), snapshot[0].InputTokens)
}
