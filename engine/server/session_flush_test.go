package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// A Dang call ends by flushing the session's traces and logs. The flush must
// not reach into every live client runtime's metrics: with thousands of calls
// in flight, each call's flush would start one goroutine per runtime and
// collect each runtime's metrics, which multiplies with the calls. Nothing
// reads a client's metrics when a call ends, because each client's own reader
// and its shutdown export them.
func TestFlushSessionTracesAndLogsLeavesClientMetricsAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	spans := &flushCountingSpanExporter{}
	logs := &flushCountingLogExporter{}
	spanProcessor := sdktrace.NewBatchSpanProcessor(spans, sdktrace.WithBatchTimeout(time.Hour))
	logProcessor := sdklog.NewBatchProcessor(logs, sdklog.WithExportInterval(time.Hour))
	sess := &daggerSession{
		sessionID:      "session",
		clientRuntimes: map[string]*clientRuntime{},
		tracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanProcessor)),
		loggerProvider: sdklog.NewLoggerProvider(sdklog.WithProcessor(logProcessor)),
	}
	t.Cleanup(func() {
		_ = sess.tracerProvider.Shutdown(context.Background())
		_ = sess.loggerProvider.Shutdown(context.Background())
	})

	// The caller and two clients beside it, each holding a recorded metric
	// that only a flush of its own meter provider would export.
	metrics := map[string]*flushCountingMetricExporter{}
	for _, id := range []string{"caller", "sibling-a", "sibling-b"} {
		exporter := &flushCountingMetricExporter{}
		runtime := &clientRuntime{clientRecord: &clientRecord{
			clientID:       id,
			clientMetadata: &engine.ClientMetadata{SessionID: "session", ClientID: id},
		}}
		runtime.meterProvider = sdkmetric.NewMeterProvider(sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithInterval(time.Hour))))
		t.Cleanup(func() { _ = runtime.meterProvider.Shutdown(context.Background()) })
		gauge, err := runtime.meterProvider.Meter("test").Int64Gauge("test.gauge")
		require.NoError(t, err)
		gauge.Record(ctx, 1)
		sess.clientRuntimes[id] = runtime
		metrics[id] = exporter
	}
	installTestClientRecords(sess)
	sess.state.Store(sessionStateInitialized)
	srv := &Server{daggerSessions: map[string]*daggerSession{"session": sess}}

	// A span that ended and a log record that was emitted, both still queued
	// in their batch processors.
	_, span := sess.tracerProvider.Tracer("test").Start(ctx, "call")
	span.End()
	var record otellog.Record
	record.SetBody(attribute.StringValue("output"))
	sess.loggerProvider.Logger("test").Emit(ctx, record)
	require.Zero(t, spans.count.Load(), "the span waits for a flush")
	require.Zero(t, logs.count.Load(), "the log record waits for a flush")

	callerCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "session", ClientID: "caller"})
	require.NoError(t, srv.FlushSessionTracesAndLogs(callerCtx))

	require.EqualValues(t, 1, spans.count.Load(), "the call's span is stored")
	require.EqualValues(t, 1, logs.count.Load(), "the call's log record is stored")
	for id, exporter := range metrics {
		require.Zero(t, exporter.count.Load(), "the metrics of client %q are not flushed", id)
	}

	// The session-wide flush, which the CLI's end barrier, the archive lookup
	// and client shutdown still use, collects every runtime's metrics.
	require.NoError(t, sess.FlushTelemetry(ctx, "test"))
	for id, exporter := range metrics {
		require.EqualValues(t, 1, exporter.count.Load(), "the session-wide flush exports the metrics of client %q", id)
	}
}

type flushCountingSpanExporter struct{ count atomic.Int64 }

func (e *flushCountingSpanExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.count.Add(int64(len(spans)))
	return nil
}

func (*flushCountingSpanExporter) Shutdown(context.Context) error { return nil }

type flushCountingLogExporter struct{ count atomic.Int64 }

func (e *flushCountingLogExporter) Export(_ context.Context, records []sdklog.Record) error {
	e.count.Add(int64(len(records)))
	return nil
}

func (*flushCountingLogExporter) ForceFlush(context.Context) error { return nil }
func (*flushCountingLogExporter) Shutdown(context.Context) error   { return nil }

type flushCountingMetricExporter struct{ count atomic.Int64 }

func (e *flushCountingMetricExporter) Export(context.Context, *metricdata.ResourceMetrics) error {
	e.count.Add(1)
	return nil
}

func (*flushCountingMetricExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.DeltaTemporality
}

func (*flushCountingMetricExporter) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}

func (*flushCountingMetricExporter) ForceFlush(context.Context) error { return nil }
func (*flushCountingMetricExporter) Shutdown(context.Context) error   { return nil }
