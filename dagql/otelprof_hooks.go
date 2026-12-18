package dagql

import (
	"context"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	telemetry "github.com/dagger/otel-go"
)

// OTel emission for the wcprof × OTel profiling source. These
// mirror, on the engine's ordinary OTel spans, the shared-execution op and the
// per-caller wait edges the native wcprof recorder records inline
// (wcprof_hooks.go) — so the offline analyzer can compile a
// Dagger Cloud trace into the same wcprof IR and the unchanged simulation can rank
// wall-clock bottlenecks.
//
// Unlike the native hooks, these are enabled only when telemetry is active, NOT
// on wcprof.Enabled: the OTel source must be reconstructable from a Cloud trace
// alone, with no native recorder running, so the call_exec span / wait links /
// publishResult span are part of the engine's normal telemetry whenever a
// recording span is present. The cost is bounded to executed calls (cache
// misses) — two extra passthrough spans plus one tiny link per caller that
// blocked; cache hits emit nothing new.

const publishResultSpanName = "dagql.publishResult"

// OTelProfActive reports whether OTel profiling spans should be emitted for work
// under ctx: true exactly when ctx carries a live recording span (the engine's
// telemetry is on). Mirrors how core.AroundFunc only emits under an active
// tracer and keeps the telemetry-off path allocation-free.
//
// Exported so the choke points that live outside this package can check the
// same condition: the executor exec-split (engine/engineutil) and
// service start (core). One definition keeps "is the OTel source
// recording here?" answered identically everywhere.
func OTelProfActive(ctx context.Context) bool {
	return trace.SpanFromContext(ctx).IsRecording()
}

// RecordOpSpan records span as the OTel span a native op owns, emitted for
// the same work (wcprof.Op.SetSpan), so the dump names it. A nil op or span
// records nothing.
func RecordOpSpan(op *wcprof.Op, span trace.Span) {
	if op == nil || span == nil {
		return
	}
	sc := span.SpanContext()
	op.SetSpan(sc.TraceID(), sc.SpanID())
}

type ownCallSpanKey struct{}

// ownCallSpanValue is the span the server's telemetry started for one call's
// invocation, its start when the span tells it, and that call's frame.
type ownCallSpanValue struct {
	call  *ResultCall
	sc    trace.SpanContext
	start time.Time
}

// withOwnCallSpan records the span the server's telemetry started for call
// (ownCallSpan): for its native call op, while wcprof records, and so the
// cache can tell a result obtained under the call's own span from one
// obtained under whatever span the call runs beneath.
func withOwnCallSpan(ctx context.Context, call *ResultCall, span trace.Span) context.Context {
	v := ownCallSpanValue{call: call, sc: span.SpanContext()}
	if s, ok := span.(interface{ StartTime() time.Time }); ok {
		v.start = s.StartTime()
	}
	return context.WithValue(ctx, ownCallSpanKey{}, v)
}

// ownCallSpan is the span the server's telemetry started for call and its
// start (zero when the span doesn't tell it), or an invalid span when it
// started none. The value is keyed to the call's frame, so a call nested
// under it, or made internally without the server, isn't given the span of
// the call it runs under.
func ownCallSpan(ctx context.Context, call *ResultCall) (trace.SpanContext, time.Time) {
	if v, ok := ctx.Value(ownCallSpanKey{}).(ownCallSpanValue); ok && v.call == call {
		return v.sc, v.start
	}
	return trace.SpanContext{}, time.Time{}
}

type callOpEndKey struct{}

// callOpEnd is a call's native op end, handed from the cache to the server
// so the op ends after the server's telemetry completes the call.
type callOpEnd struct {
	call     *ResultCall
	op       *wcprof.Op
	outcome  wcprof.Outcome
	resultID uint64
}

// withCallOpEnd makes the server the one to end call's native op (end),
// after its telemetry's completion. The value is keyed to the call's frame,
// so a call nested under it ends its own op as before.
func withCallOpEnd(ctx context.Context, call *ResultCall) (context.Context, *callOpEnd) {
	e := &callOpEnd{call: call}
	return context.WithValue(ctx, callOpEndKey{}, e), e
}

// handOverCallOpEnd hands call's native op end to the server when it asked
// for it (withCallOpEnd), reporting whether it did.
func handOverCallOpEnd(ctx context.Context, call *ResultCall, op *wcprof.Op, outcome wcprof.Outcome, resultID uint64) bool {
	e, ok := ctx.Value(callOpEndKey{}).(*callOpEnd)
	if !ok || e.call != call || e.op != nil || op == nil {
		return false
	}
	e.op, e.outcome, e.resultID = op, outcome, resultID
	return true
}

// end ends the handed-over op; nothing when none was handed over.
func (e *callOpEnd) end() {
	if e.op != nil {
		e.op.EndWithResult(e.outcome, e.resultID)
	}
}

type otelHostExecKey struct{}

// OTelHostExec is the exec hosting a nested client, as its spans see it.
type OTelHostExec struct {
	// ExecRun is the exec's exec.run span.
	ExecRun trace.SpanContext
	// Propagated is the span the exec's container got as its traceparent: the
	// call that made the exec, beside exec.run.
	Propagated trace.SpanContext
}

// ContextWithOTelHostExec marks ctx as serving a nested client hosted by
// host. A request span of the client's whose parent is host.Propagated names
// host.ExecRun as its causal parent (wcprof.parent), which would otherwise
// leave the client's work beside the exec rather than in it.
func ContextWithOTelHostExec(ctx context.Context, host OTelHostExec) context.Context {
	return context.WithValue(ctx, otelHostExecKey{}, host)
}

// OTelHostExecFromContext returns the exec hosting the nested client ctx
// serves, if any.
func OTelHostExecFromContext(ctx context.Context) OTelHostExec {
	host, _ := ctx.Value(otelHostExecKey{}).(OTelHostExec)
	return host
}

// beginOTelCallExec starts the call_exec span for a resolver execution on the
// call's detached context, mirroring native's execOp (cache.go getOrInitCall).
// The returned context carries the span, so the resolver's sub-call spans nest
// under it regardless of whether AroundFunc emitted (or suppressed) a caller
// span — so a suppressed caller can never mis-parent the resolver's children. The span is marked
// ui.passthrough so dagui keeps showing the caller span, not this internal one;
// its name is the call class (native's execOp class) so the cross-source
// oracle's per-class table lines up. The caller ends the returned span when the
// resolver finishes.
//
// Target-before-primitive ordering: the caller mints this span under callsMu,
// before publishing the ongoingCall, and stashes its SpanContext there — so every
// joiner that observes the ongoingCall has a valid wait target.
func beginOTelCallExec(callCtx context.Context, callKey, class string) (context.Context, trace.Span) {
	prev := trace.SpanContextFromContext(callCtx)
	ctx, span := Tracer(callCtx).Start(callCtx, class,
		telemetry.Passthrough(),
		trace.WithAttributes(
			attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindCallExec.String()),
			attribute.String(telemetry.DagDigestAttr, callKey),
		),
	)
	return MarkProfilingSpan(ctx, prev), span
}

// beginOTelPublishResult starts the dagql.publishResult span as a child of the
// call_exec span carried by ctx. It is a native-parity diagnostic,
// not a counterfactual-attribution fix: publication runs after call_exec and the
// caller wait both close, so the simulation charges it to the caller class — but
// native emits the same row, so the OTel per-class table must too. The caller
// passes a context derived from the shared-work context (which carries the
// already-ended call_exec span) and ends the returned span when publication
// finishes.
func beginOTelPublishResult(ctx context.Context) trace.Span {
	_, span := Tracer(ctx).Start(ctx, publishResultSpanName,
		// Internal and Passthrough preserve publishResult's UI and loader
		// semantics as profiling bookkeeping rather than a user-visible row.
		// Live start emission is uniform for all spans, including internal ones.
		telemetry.Passthrough(),
		telemetry.Internal(),
		trace.WithAttributes(
			attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindInternal.String()),
		),
	)
	return span
}

// sessionWaitSpanName names the span of a call that waits on the run of
// another session.
const sessionWaitSpanName = "waiting on another session"

// beginOTelSessionWait starts the span that says the call whose span ctx
// carries is waiting on a run of another session, as a child of that span, or
// returns nil when there is no span that records. The caller ends it when the
// wait ends. A live view reads it as the call's waiting: the call's wait edge
// (EmitOTelWait) exists only once the wait is over. It is internal, so it never
// becomes a row; the time it covers shows as a segment of the call's own row.
func beginOTelSessionWait(ctx context.Context) trace.Span {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return nil
	}
	_, span := Tracer(ctx).Start(ctx, sessionWaitSpanName,
		telemetry.Internal(),
		trace.WithAttributes(attribute.Bool(telemetryattrs.WaitSessionAttr, true)),
	)
	return span
}

// User-facing attribution across profiling spans.
//
// A profiling span (the call_exec twin, exec.run, service.start, a lazy op)
// becomes the CURRENT span on the context user work runs under, but no
// frontend renders it as a row. Attribution surfaces that read "the current
// span" from that context — the module-function error-origin fallback
// (core/exec_error.go) and the traceparent injected into a container's env
// (engineutil executor_spec.go), which parents everything the container's
// nested SDK client emits, logs included — must not attribute to an
// unrendered span: an error origin nobody rendered defeats the CLI's
// already-shown-error suppression, and logs parented to a hidden span vanish
// from the row that should show them. These helpers keep the last
// user-facing (non-profiling) span reachable from the context so those
// surfaces attribute exactly as they did before the profiling emission
// existed.
//
// A call span whose field sets FieldSpec.CallerAttributedTelemetry (a check's
// hidden __check_<fn> run field) follows the same rule: core.AroundFunc marks
// it with MarkProfilingSpan and ends it with EndProfSpan, so the caller's span
// is the one these surfaces name.

type userFacingSpan struct {
	// sc is the last non-profiling span that was current on this context
	// chain before a profiling span took over.
	sc trace.SpanContext
	// lastProfiling identifies the profiling span that was current when sc
	// was recorded; it lets MarkProfilingSpan distinguish "starting under
	// another profiling span" (keep sc) from "a real span became current in
	// between" (adopt it).
	lastProfiling trace.SpanID
}

type userFacingSpanKey struct{}

// MarkProfilingSpan records, on a context whose current span was just set to
// a profiling span, which span user-facing attribution should use instead:
// prev (the span that was current before the profiling span started) — unless
// prev is itself the previously marked profiling span, in which case the
// earlier user-facing record is kept. Exported for the profiling-span begin
// sites outside this package (engineutil exec.run, core service.start) and
// for call spans whose attribution goes to their caller
// (FieldSpec.CallerAttributedTelemetry).
func MarkProfilingSpan(ctx context.Context, prev trace.SpanContext) context.Context {
	uf, _ := ctx.Value(userFacingSpanKey{}).(userFacingSpan)
	if !uf.sc.IsValid() || !uf.lastProfiling.IsValid() || prev.SpanID() != uf.lastProfiling {
		uf.sc = prev
	}
	uf.lastProfiling = trace.SpanFromContext(ctx).SpanContext().SpanID()
	return context.WithValue(ctx, userFacingSpanKey{}, uf)
}

// UserFacingSpanContext returns the span context user-facing attribution
// (error origins, container traceparent injection) should use for ctx: the
// current span, unless the current span is a marked profiling span, in which
// case the last user-facing span recorded by MarkProfilingSpan.
func UserFacingSpanContext(ctx context.Context) trace.SpanContext {
	cur := trace.SpanContextFromContext(ctx)
	if uf, ok := ctx.Value(userFacingSpanKey{}).(userFacingSpan); ok &&
		uf.sc.IsValid() && cur.SpanID() == uf.lastProfiling {
		return uf.sc
	}
	return cur
}

// EndProfSpan ends a profiling span (exec.run, service.start, call_exec,
// publishResult, non-resume lazy ops), charging err as its status so the
// loader records the op's outcome. Unlike telemetry.EndWithCause it NEVER
// stamps the span into the error's tracked origins: profiling spans are
// passthrough/support spans no frontend renders as rows, and error-origin
// tracking drives user-facing attribution — an error whose first origin is an
// unrendered span defeats the CLI's already-shown-error suppression (a
// redundant trailing Error: block) and renders internal spans in the origin
// sections (e.g. "✘ exec.run"). Origin-stamping stays with the user-visible
// spans (core.AroundFunc's EndWithCause, except for a caller-attributed call
// span, which ends here; see FieldSpec.CallerAttributedTelemetry); origins
// already tracked in the error are still linked here, exactly as EndWithCause
// links them, for clean OTel data. Nil-safe.
func EndProfSpan(span trace.Span, errPtr *error) {
	if span == nil {
		return
	}
	if errPtr == nil || *errPtr == nil {
		span.SetStatus(codes.Ok, "")
		span.End()
		return
	}
	err := *errPtr
	for _, origin := range telemetry.ParseErrorOrigins(err.Error()) {
		if origin.IsValid() && origin.SpanID() != span.SpanContext().SpanID() {
			span.AddLink(trace.Link{
				SpanContext: origin,
				Attributes: []attribute.KeyValue{
					attribute.String(telemetry.LinkPurposeAttr, telemetry.LinkPurposeErrorOrigin),
				},
			})
		}
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, telemetry.ErrorOriginRegex.ReplaceAllString(err.Error(), ""))
	span.End()
}

// EmitOTelWait records, as a span link on the waiter's current span, that the
// waiter blocked on a target op over [startNS,endNS] — the OTel
// analog of native's wcprof.BeginWait. It is shared by every choke point that
// blocks on shared work: the cache singleflight (reason "call_exec"/"singleflight"),
// lazy evaluation (reason "lazy") and service start (reason "service" — emitted
// from core, hence exported). The waiter is the current
// span in ctx: the caller's own span, or — if that caller was telemetry-suppressed —
// the ancestor span that actually blocked, which is the correct place for the
// time to land. Attaching to the waiter (never fanning links onto the target) is
// what keeps a high-fan-in target under the link cap. One
// implementation so every source's wait edge is byte-identical on the wire and
// the loader and validator read them uniformly.
//
// Timestamps are absolute Unix nanoseconds as decimal strings: the engine only
// knows wall-clock at emit time (the trace epoch is unknowable until ingest, so
// the loader rebases), and decimal strings round-trip exactly through Cloud's
// map[string]any JSON decode where a number would lose precision above 2^53.
func EmitOTelWait(ctx context.Context, target trace.SpanContext, reason wcprof.WaitReason, startNS, endNS int64) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		// No recording waiter to attach the edge to: this caller has no op in the
		// loaded graph, so there is no self-time to over-credit and nothing to
		// under-serialize. Telemetry-off path; allocation-free.
		return
	}
	// Attach the wait edge even when target is invalid. In the always-on model
	// the work owner and every waiter record uniformly, so a recording waiter's
	// target (oc.execSpanCtx for call_exec, the attempt span target for lazy) is
	// always valid (the target was minted before the shared primitive). The only way it is invalid here is a non-uniform
	// / mixed-recording trace — e.g. a recording waiter joining shared work started
	// by an *untraced* session (ongoingCalls / lazy state are shared across
	// sessions, not session-keyed). We must not drop the edge silently: a
	// never-emitted wait is the under-serialization the offline structural validation
	// exists to catch. Emitting it with a zero target still carries
	// attributes, so the SDK retains the link (recordingSpan.AddLink keeps any
	// attributed link), the loader resolves no target and counts an unresolved
	// wait, and the structural validation fails loud — exactly mirroring native, whose
	// targetless wcprof.BeginWait validation also sees as unresolved. Such a trace
	// mixes recorded and unrecorded in-flight work and cannot be faithfully
	// analyzed anyway, so failing loud is the correct outcome.
	span.AddLink(trace.Link{
		SpanContext: target,
		Attributes: []attribute.KeyValue{
			attribute.String(telemetry.LinkPurposeAttr, telemetryattrs.LinkPurposeWait),
			attribute.String(telemetryattrs.WcprofWaitReasonAttr, reason.String()),
			attribute.String(telemetryattrs.WcprofWaitStartUnixNanoAttr, strconv.FormatInt(startNS, 10)),
			attribute.String(telemetryattrs.WcprofWaitEndUnixNanoAttr, strconv.FormatInt(endNS, 10)),
		},
	})
}
