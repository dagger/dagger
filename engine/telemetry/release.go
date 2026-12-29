package telemetry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// OpenTelemetry's providers keep what they were made with after a shutdown:
// a LoggerProvider its processors, with their queues, and a PeriodicReader
// its exporter. A TracerProvider keeps its processors only when its shutdown
// runs out of time. Contexts and spans keep the providers, so an exporter that
// belongs to a session would keep the whole session for as long as any of them
// is reachable. The wrappers here let go of what they wrap once it has shut
// down, so a provider that outlives its session is only a small shell.

// released holds a value until its one shutdown has returned.
type released[T any] struct {
	held atomic.Pointer[T]
	once sync.Once
}

// load returns the held value, or false once it has shut down.
func (r *released[T]) load() (value T, ok bool) {
	held := r.held.Load()
	if held == nil {
		return value, false
	}
	return *held, true
}

// shutdown shuts the held value down and lets go of it, however that went.
// What a shutdown that ran out of time leaves queued is up to the value: the
// SDK's batch span processor still exports it in the background, while a
// protected lane discards it. Later calls do nothing.
func (r *released[T]) shutdown(op func(T) error) (err error) {
	r.once.Do(func() {
		// Let go only afterwards: a shutdown exports what is still queued.
		defer r.held.Store(nil)
		if value, ok := r.load(); ok {
			err = op(value)
		}
	})
	return err
}

type releasedLogProcessor struct {
	released[sdklog.Processor]
}

// ReleaseLogProcessor wraps a processor of a LoggerProvider that may stay
// reachable after its shutdown.
func ReleaseLogProcessor(processor sdklog.Processor) sdklog.Processor {
	p := &releasedLogProcessor{}
	p.held.Store(&processor)
	return p
}

func (p *releasedLogProcessor) Enabled(ctx context.Context, params sdklog.EnabledParameters) bool {
	next, ok := p.load()
	return ok && next.Enabled(ctx, params)
}

func (p *releasedLogProcessor) OnEmit(ctx context.Context, record *sdklog.Record) error {
	if next, ok := p.load(); ok {
		return next.OnEmit(ctx, record)
	}
	return nil
}

func (p *releasedLogProcessor) ForceFlush(ctx context.Context) error {
	if next, ok := p.load(); ok {
		return next.ForceFlush(ctx)
	}
	return nil
}

func (p *releasedLogProcessor) Shutdown(ctx context.Context) error {
	return p.shutdown(func(next sdklog.Processor) error { return next.Shutdown(ctx) })
}

type releasedSpanProcessor struct {
	released[sdktrace.SpanProcessor]
}

// ReleaseSpanProcessor wraps a processor of a TracerProvider that may stay
// reachable after its shutdown. Shut the provider down with
// ShutdownTracerProvider, so that the processor is let go of even if the
// provider's shutdown runs out of time.
func ReleaseSpanProcessor(processor sdktrace.SpanProcessor) sdktrace.SpanProcessor {
	p := &releasedSpanProcessor{}
	p.held.Store(&processor)
	return p
}

func (p *releasedSpanProcessor) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if next, ok := p.load(); ok {
		next.OnStart(ctx, span)
	}
}

func (p *releasedSpanProcessor) OnEnd(span sdktrace.ReadOnlySpan) {
	if next, ok := p.load(); ok {
		next.OnEnd(span)
	}
}

func (p *releasedSpanProcessor) ForceFlush(ctx context.Context) error {
	if next, ok := p.load(); ok {
		return next.ForceFlush(ctx)
	}
	return nil
}

func (p *releasedSpanProcessor) Shutdown(ctx context.Context) error {
	return p.shutdown(func(next sdktrace.SpanProcessor) error { return next.Shutdown(ctx) })
}

const (
	// tracerShutdownOverrun is how long after its context has ended
	// ShutdownTracerProvider still lets the processors, all together, export
	// the spans they hold. The engine's stop deadline ends it early.
	tracerShutdownOverrun = 4 * time.Second
	// tracerShutdownAbandon is how long after that it waits for an export it
	// has cancelled to return. The engine's stop deadline ends it early.
	tracerShutdownAbandon = time.Second
)

// ShutdownTracerProvider shuts provider and its processors down. It returns
// an error if that took longer than ctx, and whether the processors finished
// exporting what they held, late or not.
//
// ctx is the shutdown's own time limit. stopCtx is the hard limit of what
// waits for the shutdown: the engine's stop deadline, if it has one. ctx must
// end when stopCtx does.
//
// Spans still queued when only ctx has ended are not given up on at once: a
// protected lane discards what it holds when its shutdown runs out of time,
// and OpenTelemetry's TracerProvider.Shutdown shuts no processor down once
// its context has ended. So the processors get tracerShutdownOverrun more.
// Then their exports are cancelled, and have tracerShutdownAbandon to return.
//
// Once stopCtx has ended, nothing is waited for: the exports are cancelled,
// and protected spans still queued are lost.
//
// Whichever limit ended it, the processors that the provider did not get to
// are shut down here, to stop their workers and let go of them. If that is
// still going on when ShutdownTracerProvider returns, it finishes in the
// background, as soon as the exports in flight have returned.
//
// processors are the ones the provider was made with, each from
// ReleaseSpanProcessor, so that one the provider did shut down is not shut
// down twice.
func ShutdownTracerProvider(ctx, stopCtx context.Context, provider *sdktrace.TracerProvider, processors ...sdktrace.SpanProcessor) (drained bool, err error) {
	exportCtx, cancel := context.WithCancel(stopCtx)
	defer cancel()
	type result struct {
		drained bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		err := provider.Shutdown(exportCtx)
		drained := exportCtx.Err() == nil
		if !drained {
			for _, processor := range processors {
				err = errors.Join(err, processor.Shutdown(exportCtx))
			}
		}
		done <- result{drained: drained, err: err}
	}()

	select {
	case res := <-done:
		return res.drained, errors.Join(res.err, ctx.Err())
	case <-ctx.Done():
	}
	select {
	case res := <-done:
		return res.drained, errors.Join(res.err, ctx.Err())
	case <-stopCtx.Done():
		return false, ctx.Err()
	case <-time.After(tracerShutdownOverrun):
	}
	cancel()
	select {
	case res := <-done:
		return res.drained, errors.Join(res.err, ctx.Err())
	case <-stopCtx.Done():
		return false, ctx.Err()
	case <-time.After(tracerShutdownAbandon):
		return false, errors.Join(errors.New("a span exporter did not return when cancelled"), ctx.Err())
	}
}

type releasedMetricExporter struct {
	released[sdkmetric.Exporter]
}

// ReleaseMetricExporter wraps the exporter of a PeriodicReader that may stay
// reachable after its shutdown.
func ReleaseMetricExporter(exporter sdkmetric.Exporter) sdkmetric.Exporter {
	e := &releasedMetricExporter{}
	e.held.Store(&exporter)
	return e
}

func (e *releasedMetricExporter) Temporality(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	if next, ok := e.load(); ok {
		return next.Temporality(kind)
	}
	return sdkmetric.DefaultTemporalitySelector(kind)
}

func (e *releasedMetricExporter) Aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	if next, ok := e.load(); ok {
		return next.Aggregation(kind)
	}
	return sdkmetric.DefaultAggregationSelector(kind)
}

func (e *releasedMetricExporter) Export(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
	if next, ok := e.load(); ok {
		return next.Export(ctx, metrics)
	}
	return nil
}

func (e *releasedMetricExporter) ForceFlush(ctx context.Context) error {
	if next, ok := e.load(); ok {
		return next.ForceFlush(ctx)
	}
	return nil
}

func (e *releasedMetricExporter) Shutdown(ctx context.Context) error {
	return e.shutdown(func(next sdkmetric.Exporter) error { return next.Shutdown(ctx) })
}
