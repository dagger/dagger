package telemetry

import (
	"context"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func requireCollected[T any](t *testing.T, ptr weak.Pointer[T], what string) {
	t.Helper()
	require.Eventually(t, func() bool {
		runtime.GC()
		return ptr.Value() == nil
	}, 10*time.Second, 10*time.Millisecond, "%s is still reachable", what)
}

type recordingLogExporter struct {
	records []sdklog.Record
}

func (e *recordingLogExporter) Export(_ context.Context, records []sdklog.Record) error {
	for _, record := range records {
		e.records = append(e.records, record.Clone())
	}
	return nil
}
func (*recordingLogExporter) ForceFlush(context.Context) error { return nil }
func (*recordingLogExporter) Shutdown(context.Context) error   { return nil }

// A LoggerProvider keeps its processors after its shutdown, but not what
// ReleaseLogProcessor wraps: the SDK's batch processor holds a ring of
// LogQueueSize records however few were logged. The records queued when the
// shutdown began are exported first.
func TestReleaseLogProcessor(t *testing.T) {
	t.Parallel()
	exporter := &recordingLogExporter{}
	shutdown := func() (*sdklog.LoggerProvider, weak.Pointer[sdklog.BatchProcessor]) {
		batch := NewLogBatchProcessor(exporter)
		provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(ReleaseLogProcessor(batch)))
		var record log.Record
		record.SetBody(attribute.StringValue("queued"))
		logger := provider.Logger("test")
		require.True(t, logger.Enabled(t.Context(), log.EnabledParameters{}))
		logger.Emit(t.Context(), record)
		require.NoError(t, provider.Shutdown(t.Context()))
		return provider, weak.Make(batch)
	}
	provider, batch := shutdown()
	requireCollected(t, batch, "the batch processor")
	require.Len(t, exporter.records, 1)
	runtime.KeepAlive(provider)
}

type shutdownCountingLogProcessor struct {
	recordTemplateLogProcessor
	shutdowns int
}

type recordTemplateLogProcessor struct{}

func (recordTemplateLogProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool {
	return true
}
func (recordTemplateLogProcessor) OnEmit(context.Context, *sdklog.Record) error { return nil }
func (recordTemplateLogProcessor) ForceFlush(context.Context) error             { return nil }
func (recordTemplateLogProcessor) Shutdown(context.Context) error               { return nil }

func (p *shutdownCountingLogProcessor) Shutdown(ctx context.Context) error {
	p.shutdowns++
	return ctx.Err()
}

// A released processor is shut down once, returning its error, and afterwards
// does nothing.
func TestReleasedLogProcessorIsInert(t *testing.T) {
	t.Parallel()
	inner := &shutdownCountingLogProcessor{}
	processor := ReleaseLogProcessor(inner)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, processor.Shutdown(ctx), context.Canceled)
	require.NoError(t, processor.Shutdown(ctx))
	require.Equal(t, 1, inner.shutdowns)
	require.False(t, processor.Enabled(t.Context(), sdklog.EnabledParameters{}))
	require.NoError(t, processor.OnEmit(t.Context(), &sdklog.Record{}))
	require.NoError(t, processor.ForceFlush(t.Context()))
}

// slowSpanExporter takes a while over each batch, unless its context ends.
type slowSpanExporter struct {
	spanCapture
	delay time.Duration
}

func (e *slowSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	select {
	case <-time.After(e.delay):
		return e.spanCapture.ExportSpans(ctx, spans)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startProtectedBacklog returns a provider with a protected lane and an
// ordinary one on exporter, which have batches of ended spans queued.
func startProtectedBacklog(exporter sdktrace.SpanExporter, batches int) (*sdktrace.TracerProvider, *ProtectedSpanProcessor, []sdktrace.SpanProcessor) {
	protected := NewProtectedSpanProcessor(exporter)
	processors := []sdktrace.SpanProcessor{
		ReleaseSpanProcessor(protected),
		ReleaseSpanProcessor(WithoutProtectedSpans(NewLargeQueueLiveSpanProcessor(exporter))),
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(processors[0]), sdktrace.WithSpanProcessor(processors[1]))
	for i := range batches * LargeSpanExportBatchSize {
		processors[0].OnEnd(callSpanStub(i).Snapshot())
	}
	return provider, protected, processors
}

// Protected spans queued when the shutdown's context ends, before the
// shutdown or during it, are all exported.
func TestShutdownTracerProviderPastDeadlineExportsProtectedBacklog(t *testing.T) {
	t.Parallel()
	const batches = 8
	const delay = 100 * time.Millisecond
	for name, timeout := range map[string]time.Duration{
		"already ended":              -time.Second,
		"ends during the shutdown":   batches * delay / 2,
		"ends well after the export": time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				exporter := &slowSpanExporter{delay: delay}
				provider, protected, processors := startProtectedBacklog(exporter, batches)
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				start := time.Now()
				err := ShutdownTracerProvider(ctx, provider, processors...)
				if timeout < batches*delay {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, err)
				}
				require.Less(t, time.Since(start), 2*batches*delay, "it waits no longer than the export takes")
				_, spans := exporter.snapshot()
				require.Equal(t, batches*LargeSpanExportBatchSize, len(spans))
				require.Zero(t, protected.Held())
			})
		})
	}
}

// stuckSpanExporter returns from no export until release is closed, or, if it
// heeds its context, until that ends.
type stuckSpanExporter struct {
	release      chan struct{}
	heedsContext bool
}

func (e *stuckSpanExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	var ended <-chan struct{}
	if e.heedsContext {
		ended = ctx.Done()
	}
	select {
	case <-e.release:
		return nil
	case <-ended:
		return ctx.Err()
	}
}

func (*stuckSpanExporter) Shutdown(context.Context) error { return nil }

// An exporter that never returns holds a shutdown past its deadline up for a
// bounded time, whether it heeds its context or not. What it didn't take is
// still counted, and the processors are let go of as soon as it has returned.
func TestShutdownTracerProviderPastDeadlineStuckExporter(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		heedsContext bool
		bound        time.Duration
	}{
		"heeds its context":   {heedsContext: true, bound: tracerShutdownOverrun},
		"ignores its context": {bound: tracerShutdownOverrun + tracerShutdownAbandon},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				exporter := &stuckSpanExporter{release: make(chan struct{}), heedsContext: tc.heedsContext}
				provider, protected, processors := startProtectedBacklog(exporter, 2)
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer cancel()
				start := time.Now()
				require.ErrorIs(t, ShutdownTracerProvider(ctx, provider, processors...), context.DeadlineExceeded)
				require.Equal(t, tc.bound, time.Since(start))
				require.Equal(t, 2*LargeSpanExportBatchSize, protected.Held())

				if !tc.heedsContext {
					close(exporter.release)
				}
				synctest.Wait()
				for _, processor := range processors {
					_, held := processor.(*releasedSpanProcessor).load()
					require.False(t, held, "the processor is still held")
				}
			})
		})
	}
}

// OpenTelemetry's TracerProvider.Shutdown shuts none of its processors down
// once its context has ended, and keeps them. ShutdownTracerProvider shuts
// them down and lets go of them, having exported what was queued.
func TestShutdownTracerProviderPastDeadline(t *testing.T) {
	t.Parallel()
	exporter := tracetest.NewInMemoryExporter()
	exported := make(chan struct{}, 1)
	shutdown := func() (*sdktrace.TracerProvider, weak.Pointer[ProtectedSpanProcessor]) {
		protected := NewProtectedSpanProcessor(shutdownSignalSpanExporter{exporter, exported})
		processors := []sdktrace.SpanProcessor{
			ReleaseSpanProcessor(sdktrace.NewBatchSpanProcessor(shutdownSignalSpanExporter{exporter, exported}, sdktrace.WithBatchTimeout(time.Hour))),
			ReleaseSpanProcessor(protected),
		}
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(processors[0]), sdktrace.WithSpanProcessor(processors[1]))
		_, span := provider.Tracer("test").Start(t.Context(), "queued")
		span.End()
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		require.ErrorIs(t, ShutdownTracerProvider(ctx, provider, processors...), context.DeadlineExceeded)
		return provider, weak.Make(protected)
	}
	provider, protected := shutdown()
	select {
	case <-exported:
	case <-time.After(10 * time.Second):
		t.Fatal("the span queued at the shutdown was not exported")
	}
	requireCollected(t, protected, "the protected processor")
	runtime.KeepAlive(provider)
}

// shutdownSignalSpanExporter signals each batch of spans it exports.
type shutdownSignalSpanExporter struct {
	*tracetest.InMemoryExporter
	exported chan<- struct{}
}

func (e shutdownSignalSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) > 0 {
		select {
		case e.exported <- struct{}{}:
		default:
		}
	}
	return e.InMemoryExporter.ExportSpans(ctx, spans)
}

// A MeterProvider keeps its readers after its shutdown, and a reader its
// exporter, but not what ReleaseMetricExporter wraps. The last collection is
// exported first, and instruments can still be made.
func TestReleaseMetricExporter(t *testing.T) {
	t.Parallel()
	shutdown := func() (*sdkmetric.MeterProvider, weak.Pointer[shutdownCountingMetricExporter]) {
		exporter := &shutdownCountingMetricExporter{}
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(ReleaseMetricExporter(exporter))))
		gauge, err := provider.Meter("test").Int64Gauge("g")
		require.NoError(t, err)
		gauge.Record(t.Context(), 1)
		require.NoError(t, provider.Shutdown(t.Context()))
		require.Equal(t, 1, exporter.exports)
		require.Equal(t, 1, exporter.shutdowns)
		return provider, weak.Make(exporter)
	}
	provider, exporter := shutdown()
	requireCollected(t, exporter, "the exporter")
	counter, err := provider.Meter("late").Int64Counter("c")
	require.NoError(t, err)
	counter.Add(t.Context(), 1)
	runtime.KeepAlive(provider)
}
