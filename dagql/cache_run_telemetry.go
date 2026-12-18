package dagql

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// RunTelemetry copies what a run emits to the calls of other sessions that wait
// on it. A call that joined the run of another session shows the call running
// (Part 7's "waiting on another session"), and with a copy it also shows the
// run's own spans and logs, beneath its call. The cache knows nothing of where
// telemetry is kept: it only tells the hook when a run begins, when a foreign
// waiter follows it, and when the waiter's wait ends or is cut off.
//
// The hook is called with callsMu held, so BeginRun, Follow and Cut must not
// block, wait for another lock of the cache, or touch a store.
type RunTelemetry interface {
	// BeginRun is called once by the leader of a run that other sessions may
	// join, with the leader's context and the span of the leader's own call,
	// before the run starts. It returns the source of the run's telemetry, or
	// nil when the run has none to copy.
	BeginRun(ctx context.Context, span trace.SpanContext) RunTelemetrySource
}

// RunTelemetrySource is the telemetry of one run.
type RunTelemetrySource interface {
	// Follow is called by a caller of another session that joined the run,
	// with its context and the span of its own call, and returns the copy of
	// the run's telemetry that the call holds. It starts the copy and returns
	// at once, or returns nil when there is nothing to copy.
	Follow(ctx context.Context, span trace.SpanContext) RunTelemetryCopy
}

// RunTelemetryCopy is the copy of a run's telemetry that one waiter holds.
type RunTelemetryCopy interface {
	// Cut ends the copy at once: nothing the run emits from now on is copied.
	// The run calls it when it excludes the waiter, which is before the run
	// goes on to use what the waiter's session lacks. It only records the cut,
	// and may be called any number of times, from any goroutine.
	Cut()
	// Stop is called once by the waiter when its wait ends, however it ends.
	// It returns when the copy is complete and holds nothing running. With
	// drain the run's end was reached, and the copy holds the run's telemetry
	// to its end before it returns. Without it, the waiter left before the end
	// and the copy stays as it was.
	Stop(ctx context.Context, drain bool)
}

// WithRunTelemetry makes the cache tell the hook about the runs that other
// sessions may join. See RunTelemetry.
func WithRunTelemetry(rt RunTelemetry) CacheOption {
	return func(c *Cache) { c.runTelemetry = rt }
}

// beginRunTelemetry returns the source of the telemetry of the run that the
// call of req leads, if it has any. callsMu must be held.
func (c *Cache) beginRunTelemetry(ctx context.Context, req *CallRequest) RunTelemetrySource {
	if c.runTelemetry == nil {
		return nil
	}
	span, _ := ownCallSpan(ctx, req.ResultCall)
	if !span.IsValid() {
		return nil
	}
	return c.runTelemetry.BeginRun(ctx, span)
}

// followRun starts the copy of oc's telemetry that the foreign waiter fw holds,
// and records it on fw, where the run finds it to cut it. It checks whether the
// run has left the waiter and starts the copy in one hold of callsMu, which is
// also what the run holds where it excludes the waiter or declines reuse. So
// either the run left the waiter first, and no copy starts, or the copy is on fw
// when the run leaves the waiter, and the run cuts it. A waiter the run has left
// runs its call itself, and the run may already have gone on to what the
// waiter's session must not see.
func (c *Cache) followRun(ctx context.Context, oc *ongoingCall, fw *foreignWaiter, req *CallRequest) RunTelemetryCopy {
	if oc.runTelemetry == nil || req == nil || req.ResultCall == nil {
		return nil
	}
	span, _ := ownCallSpan(ctx, req.ResultCall)
	if !span.IsValid() {
		return nil
	}
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if fw.excludedBy != "" || oc.persistDecline.isReuseDeclined() {
		return nil
	}
	cp := oc.runTelemetry.Follow(ctx, span)
	if cp == nil {
		return nil
	}
	fw.runCopy = cp
	return cp
}

// cutCopyLocked cuts the copy of the foreign waiter fw, if it holds one.
// callsMu must be held.
func cutCopyLocked(fw *foreignWaiter) {
	if fw.runCopy != nil {
		fw.runCopy.Cut()
	}
}
