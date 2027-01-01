package core

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
)

// StripErrorOrigins removes [traceparent:...] error-origin markers from a
// message destined for human-readable output — logs, composed summaries —
// where the span-attribution plumbing is noise.
func StripErrorOrigins(msg string) string {
	return strings.TrimSpace(telemetry.ErrorOriginRegex.ReplaceAllString(msg, ""))
}

var _ dagql.AroundFunc = AroundFunc

// AroundFunc reports a call in telemetry and, for a module's call, notes
// its result on the function call whose work made it (noteModuleCallResult).
func AroundFunc(
	ctx context.Context,
	req *dagql.CallRequest,
) (
	context.Context,
	func(res dagql.AnyResult, cached bool, rerr *error),
) {
	telemetryCtx, done := aroundFuncTelemetry(ctx, req)
	if req == nil || req.ResultCall == nil || req.Module == nil {
		return telemetryCtx, done
	}
	return telemetryCtx, func(res dagql.AnyResult, cached bool, rerr *error) {
		done(res, cached, rerr)
		if res != nil && (rerr == nil || *rerr == nil) {
			if err := noteModuleCallResult(ctx, res); err != nil {
				*rerr = err
			}
		}
	}
}

// noteModuleCallResult notes a module's call result, executed or from
// cache, on the function call whose work made the call, which requires
// what the result requires if it tracks borrowing (FunctionCall.NoteWorkResult).
func noteModuleCallResult(ctx context.Context, res dagql.AnyResult) error {
	// Which function call made this one is the engine's bookkeeping, no read
	// of the commit by the function that made it.
	ctx = dagql.WithoutReadState(ctx)
	fnCall, err := enclosingFunctionCall(ctx)
	if err != nil {
		return fmt.Errorf("note module call result: %w", err)
	}
	if !fnCall.TracksBorrowing() {
		return nil
	}
	// Only a result the cache holds carries requirements. A null one can,
	// so the check reads its row, not its value, which it has none of.
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return fmt.Errorf("note module call result: %w", err)
	}
	if _, err := cache.PersistedResultID(res); err != nil {
		return nil //nolint:nilerr // not cache-backed: nothing to require
	}
	fnCall.NoteWorkResult(res)
	return nil
}

// NoteCallOverMixedRun records on the function call whose work made a call
// that the call computed over a mixed run, which makes the function's own
// result its session's (dagql.WithOverMixedRunHook).
func NoteCallOverMixedRun(ctx context.Context) error {
	ctx = dagql.WithoutReadState(ctx)
	fnCall, err := enclosingFunctionCall(ctx)
	if err != nil {
		return fmt.Errorf("note a call over a mixed run: %w", err)
	}
	if fnCall != nil && fnCall.overMixedRun != nil {
		fnCall.overMixedRun.Store(true)
	}
	return nil
}

// enclosingFunctionCall is the function call whose work a call made under ctx
// does, or nil when no function call's does.
func enclosingFunctionCall(ctx context.Context) (*FunctionCall, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil //nolint:nilerr // not a client's call: no function call made it
	}
	fnCall, err := query.Server.EnclosingFunctionCall(ctx)
	if errors.Is(err, ErrNoCurrentFunctionCall) || errors.Is(err, ErrNoCurrentModule) {
		return nil, nil
	}
	return fnCall, err
}

func aroundFuncTelemetry(
	ctx context.Context,
	req *dagql.CallRequest,
) (
	context.Context,
	func(res dagql.AnyResult, cached bool, rerr *error),
) {
	if req == nil || req.ResultCall == nil {
		return ctx, dagql.NoopDone
	}
	// Static, debug-independent profiling-skip classification, SEPARATE from the
	// callChainInfo UI decision below. Stamp it onto the call frame BEFORE the
	// IsSkipped early return so inherited-skip descendants (under a typedef-loading
	// hideCtx) are still classified by their OWN recipe: a reflection-receiver call
	// is skipped, while real shared work (clone / dep-load, whose receiver is NOT a
	// reflection type) stays profiled. The bit homes on the frame so it travels
	// through clone()/fork()/persistence; only cache.go's OTel emission checks read it
	// (native wcprof keeps full detail). ReceiverTypeName was stamped lookup-free at
	// the object call site.
	req.ResultCall.ProfileSkip = profileSkip(req.ReceiverTypeName, req.Field)
	if dagql.IsSkipped(ctx) {
		hiddenCtx, report, done := hiddenCallEvidence(ctx, req)
		return dagql.ContextWithCallReport(hiddenCtx, report), done
	}
	if req.NoTelemetry {
		// A cached call that shows no span of its own is still the cache's:
		// it reports its cache decision on a span no view shows, as a hidden
		// call does. Unlike a hidden call's, that span is a leaf: the calls
		// under this one are made in the caller's context, so they stay
		// where they are in the session's spans, which a span between them and
		// the caller would move (the frontend drops the whole subtree of an
		// internal call that didn't fail).
		_, report, done := hiddenCallEvidence(ctx, req)
		return dagql.ContextWithCallReport(ctx, report), done
	}
	introspection, internalRoot, receiver, returnsError := callChainInfo(ctx, req.ResultCall)
	if introspection {
		return dagql.WithSkip(ctx), dagql.NoopDone
	}
	if isMeta(req.ResultCall, returnsError) {
		// introspection+meta are very uninteresting spans
		// dagops are all self calls, no need to emit additional spans here
		return ctx, dagql.NoopDone
	}

	base := "Unknown"
	if receiver != nil && receiver.Type != nil {
		base = receiver.Type.NamedType
	} else if req.Receiver == nil {
		base = "Query"
	}
	spanName := fmt.Sprintf("%s.%s", base, req.Field)

	callDigest, err := req.RecipeDigest(ctx)
	if err != nil {
		slog.WarnContext(ctx, "failed to derive call digest", "field", spanName, "err", err)
		return ctx, dagql.NoopDone
	}
	// Past the calls telemetry hides above, this is the one rule for whether
	// telemetry reports the call's cache decision: it arms the span's
	// evidence below, and decides whether the call's miss asks the remote
	// cache service, which learns calls only from what telemetry reports.
	// A repeat of a call already reported in this session is reported too:
	// the service knows it from its first span.
	req.CacheReported = !req.ResultCall.ProfileSkip
	var q *Query
	var payloadKeys dagql.CallPayloadSeenKeyStore
	if currentQuery, currentQueryErr := CurrentQuery(ctx); currentQueryErr == nil {
		q = currentQuery
		// Payload delivery is scoped per route, unlike the session-wide span
		// dedupe below. Resolve the route first so a sibling client still receives
		// exact call data even when another client already spent the presentation
		// span for this digest.
		if store, payloadKeysErr := q.CallPayloadSeenKeyStore(ctx); payloadKeysErr == nil {
			payloadKeys = store
		}
		if seenKeys, seenKeysErr := q.TelemetrySeenKeyStore(ctx); seenKeysErr == nil {
			repeat := req.DoNotCache && !req.DeduplicateTelemetry
			seenKey := callDigest.String()
			if req.ReadVerifyNoExec {
				seenKey = readVerifySeenKey(seenKey)
			}
			if !dagql.ShouldEmitTelemetry(ctx, seenKeys, seenKey, repeat) {
				recordCallPayloads(ctx, payloadKeys, callDigest.String(), req.ResultCall)
				return ctx, dagql.NoopDone
			}
		}
	}

	slog.ExtraDebugContext(ctx, "start call",
		"field", spanName,
		"digest", callDigest.String(),
	)

	attrs := []attribute.KeyValue{
		attribute.String(telemetry.DagDigestAttr, callDigest.String()),
	}
	// Carry this frame's payload on the span itself. This is the primary
	// carrier of a spanned call's frame: clients render the call from it the
	// moment the span starts (e.g. --progress=plain prints a span's start line
	// exactly once), and older CLIs read nothing else. The engine exports call
	// spans on a protected lane that never drops them on overflow and retries
	// failed exports, so the span copy is a durable delivery, settled per
	// target like a payload log. Frames too large for a span attribute (see
	// maxSpanCallPayloadBytes) go over the payload log lane instead.
	callAttr, callOnSpan := callPayloadAttr(ctx, spanName, req.ResultCall)
	if callOnSpan {
		attrs = append(attrs, callAttr)
	}

	// if inside a module call, add call trace metadata. this is useful
	// since within a single span, we can correlate the caller's and callee's
	// module and functions calls
	if req.Module != nil && q != nil {
		callerRef, calleeRef := parseCallerCalleeRefs(ctx, q, req.ResultCall)

		if callerRef != nil && calleeRef != nil {
			var callerRefAttr string
			if len(callerRef.ref) > 0 {
				callerRefAttr = fmt.Sprintf("%s@%s", callerRef.ref, callerRef.version)
			}

			callerFn := callerRef.functionName
			calleeFn := calleeRef.functionName

			if callerRef.typeName != "" {
				callerFn = fmt.Sprintf("%s.%s", callerRef.typeName, callerRef.functionName)
			}

			if calleeRef.typeName != "" {
				calleeFn = fmt.Sprintf("%s.%s", calleeRef.typeName, calleeRef.functionName)
			}
			attrs = append(attrs,
				attribute.String(telemetry.ModuleRefAttr, fmt.Sprintf("%s@%s", calleeRef.ref, calleeRef.version)),
				attribute.String(telemetry.ModuleFunctionCallNameAttr, calleeFn),
				attribute.String(telemetry.ModuleCallerRefAttr, callerRefAttr),
				attribute.String(telemetry.ModuleCallerFunctionCallNameAttr, callerFn),
			)
		}
	}

	if callInputs, err := req.ResultCall.Inputs(ctx); err != nil {
		slog.WarnContext(ctx, "failed to compute inputs(call)", "field", spanName, "err", err)
	} else {
		inputs := make([]string, len(callInputs))
		for i, input := range callInputs {
			inputs[i] = input.String()
		}
		attrs = append(attrs, attribute.StringSlice(telemetry.DagInputsAttr, inputs))
	}

	attrs = appendCallUIAttrs(ctx, attrs, req, internalRoot)

	// Claim the root's payload before starting the span: Start hands the
	// span's live snapshot to the export pipeline, whose exporter settles this
	// claim once the frame lands. Claiming afterwards could let that export
	// settle an unclaimed digest first, and the claim's failure would then
	// skip the closure walk below.
	rootClaimed, rootRepair := claimCallPayload(payloadKeys, callDigest.String())

	startCtx := ctx
	if plumbing, ok := moduleProcessPlumbingParent(ctx, spanName, req.Field); ok {
		startCtx = trace.ContextWithSpanContext(ctx, plumbing)
	}
	prev := trace.SpanContextFromContext(startCtx)
	ctx, span := Tracer(ctx).Start(startCtx, spanName, trace.WithAttributes(attrs...))
	// A span whose attribution goes to its caller is, for attribution, a
	// profiling span: the caller's span is the one users see, so the call's
	// error origin, its containers' traceparent (their logs and SDK spans)
	// and its function's output name that span (see dagql.MarkProfilingSpan),
	// and its end never stamps it as an origin (dagql.EndProfSpan).
	end := telemetry.EndWithCause
	if req.CallerAttributedTelemetry {
		ctx = dagql.MarkProfilingSpan(ctx, callerAttributionSpan(ctx, q, prev))
		end = dagql.EndProfSpan
	}
	initCacheEvidence(span, req)
	// The call tells the span whether it declined reuse of its result when it
	// returns (dagql.CallReport).
	report := dagql.NewCallReport()
	ctx = dagql.ContextWithCallReport(ctx, report)

	// Fill any gaps in this call's recipe closure over the payload log lane.
	// A recording span carries its own frame, so its root is not logged; the
	// walk still visits the closure and logs only frames that have not been
	// claimed for this delivery domain. A root claimed elsewhere means that
	// claimant already walked the closure.
	recordCallPayloadsForSpan(ctx, payloadKeys, callDigest.String(), req.ResultCall,
		rootClaimed, rootRepair, callOnSpan && span.IsRecording())

	return ctx, func(res dagql.AnyResult, cached bool, err *error) {
		slog.ExtraDebugContext(ctx, "end call",
			"field", spanName,
			"cached", cached,
			"digest", callDigest.String(),
		)

		defer endCallSpan(ctx, span, spanEndError(err), end)
		span.SetAttributes(callEndAttrs(ctx, span, req, report.ReuseDeclined(), res, shownCached(cached, report))...)
		logResult(ctx, res, req.ResultCall)
	}
}

// EndCallSpan keeps normal socket server shutdown out of error traces.
// Preserve the error for the caller and cache: the call was canceled, so
// it did not produce a result. Unexpected cancellation still fails the span.
func EndCallSpan(ctx context.Context, span trace.Span, err *error) {
	endCallSpan(ctx, span, err, telemetry.EndWithCause)
}

func endCallSpan(ctx context.Context, span trace.Span, err *error, end func(trace.Span, *error)) {
	if err != nil && *err != nil && isSocketServerStop(ctx, *err) {
		span.SetAttributes(attribute.Bool(telemetry.CanceledAttr, true))
		span.End()
		return
	}
	end(span, err)
}

// hiddenCallEvidence reports the cache decision of a call hidden from the
// session's view (dagql.WithSkip), which shows no line for it. The call is
// still the cache's: what it returns is an entry like any other, and the
// remote cache learns calls only from what telemetry reports. So, unless it is
// profile-skipped, the call reports its cache decision as any other call does
// (CacheReported), on a span no view shows but debug's: internal, hidden
// below dagui.ShowInternalVerbosity, and passthrough, never a row of its own
// at any verbosity, which Cloud's trace view, at ShowInternalVerbosity, needs
// too. The span takes no line from the session: it is deduplicated apart from
// the session's shown calls, so a later identical call still shows its own.
// It is no part of the session's rendering either: it carries neither the
// call's frame, whose delivery would stand for its closure's (call payloads),
// nor its output, which would make it the result's creator, but the recipe
// of the entry it returned as telemetryattrs.CacheRecipeAttr.
// A request whose client opted out of telemetry (dagql.IsTelemetrySuppressed)
// reports nothing, as before.
//
// A call that reports gets the report it tells the span by whether it declined
// reuse of its result (dagql.CallReport), which the caller puts in the context
// of the call. A call that reports nothing has no report.
func hiddenCallEvidence(ctx context.Context, req *dagql.CallRequest) (context.Context, *dagql.CallReport, func(dagql.AnyResult, bool, *error)) {
	if req.ResultCall.ProfileSkip || dagql.IsTelemetrySuppressed(ctx) {
		return ctx, nil, dagql.NoopDone
	}
	callDigest, err := req.RecipeDigest(ctx)
	if err != nil {
		return ctx, nil, dagql.NoopDone
	}
	req.CacheReported = true
	if q, err := CurrentQuery(ctx); err == nil {
		if seenKeys, err := q.TelemetrySeenKeyStore(ctx); err == nil {
			repeat := req.DoNotCache && !req.DeduplicateTelemetry
			if !dagql.ShouldEmitTelemetry(ctx, seenKeys, hiddenCallSeenKey(callDigest.String()), repeat) {
				return ctx, nil, dagql.NoopDone
			}
		}
	}
	spanName := req.Field
	if req.ReceiverTypeName != "" {
		spanName = req.ReceiverTypeName + "." + req.Field
	}
	attrs := []attribute.KeyValue{
		attribute.String(telemetry.DagDigestAttr, callDigest.String()),
		attribute.Bool(telemetry.UIInternalAttr, true),
		attribute.Bool(telemetry.UIPassthroughAttr, true),
	}
	// Its inputs, as every call span's, mark it from its start as a span
	// whose cache report the remote cache reads: it takes the protected
	// export lane (enginetel.IsProtectedSpan).
	if callInputs, err := req.ResultCall.Inputs(ctx); err != nil {
		slog.WarnContext(ctx, "failed to compute inputs(call)", "field", spanName, "err", err)
	} else {
		inputs := make([]string, len(callInputs))
		for i, input := range callInputs {
			inputs[i] = input.String()
		}
		attrs = append(attrs, attribute.StringSlice(telemetry.DagInputsAttr, inputs))
	}
	ctx, span := Tracer(ctx).Start(ctx, spanName, trace.WithAttributes(attrs...))
	initCacheEvidence(span, req)
	report := dagql.NewCallReport()
	return ctx, report, func(res dagql.AnyResult, cached bool, err *error) {
		defer EndCallSpan(ctx, span, spanEndError(err))
		end := callEndAttrs(ctx, span, req, report.ReuseDeclined(), res, cached)
		for i, attr := range end {
			if attr.Key == telemetry.DagOutputAttr {
				end[i] = attribute.String(telemetryattrs.CacheRecipeAttr, attr.Value.AsString())
			}
		}
		span.SetAttributes(end...)
	}
}

// hiddenCallSeenKey is the session's deduplication key of a hidden call's
// report, apart from its shown calls' keys (hiddenCallEvidence).
func hiddenCallSeenKey(callDigest string) string {
	return "hidden:" + callDigest
}

func appendCallUIAttrs(ctx context.Context, attrs []attribute.KeyValue, req *dagql.CallRequest, internalRoot bool) []attribute.KeyValue {
	// Passthrough keeps the check body wrapper from becoming a row.
	// UIInternal would also hide its descendants from ReadLogs on the check.
	// Keep dagql.IsInternal for callerAttributionSpan.
	checkBody := req.CallerAttributedTelemetry && req.PassthroughTelemetry
	// A call asked to be answered from the cache alone is the cache's own
	// question, which a function's plan makes to see whether another commit's
	// record answers it. The session's view shows the calls the function
	// makes, not these, so its span is internal, hidden below
	// dagui.ShowInternalVerbosity, and passthrough, never a row of its own at
	// any verbosity.
	if (!checkBody && isUIInternal(ctx, internalRoot)) || req.ReadVerifyNoExec {
		attrs = append(attrs, attribute.Bool(telemetry.UIInternalAttr, true))
	}
	if req.PassthroughTelemetry || req.ReadVerifyNoExec {
		attrs = append(attrs, attribute.Bool(telemetry.UIPassthroughAttr, true))
	}
	return attrs
}

func callerAttributionSpan(ctx context.Context, q *Query, parent trace.SpanContext) trace.SpanContext {
	// Check.runFunction selects the body internally, under the check.
	// A Dang handle selects it directly through GraphQL instead: its
	// caller is the enclosing function, not the POST /query span.
	//
	// So the span of an internal select is the check's alone, and the span of
	// the enclosing function is not: only the first is copied to the sessions
	// that wait on a run of the body (dagql.RunSpans.Attribution, which follows
	// the same rule).
	if !dagql.IsInternal(ctx) && q != nil {
		caller, _ := q.CurrentFunctionCall(ctx)
		if sc := caller.ProcessSpanContext(); sc.IsValid() {
			return sc
		}
	}
	return parent
}

// readVerifySeenKey is the session's deduplication key of the report of a call
// asked to be answered from the cache alone (dagql.CallRequest.ReadVerifyNoExec),
// apart from the keys of the calls that run. Such a call that is not answered
// ran nothing, and the call of the same digest that the function makes next
// does: it must report as any call does, which a key they shared would stop.
func readVerifySeenKey(callDigest string) string {
	return "read-verify:" + callDigest
}

// spanEndError is the error a call's span ends with. A call asked to be
// answered from the cache alone that is not has failed no work, so its span
// does not end with the miss, which would show the call asked for as failed.
func spanEndError(err *error) *error {
	if err != nil && errors.Is(*err, dagql.ErrReadVerifyMiss) {
		var none error
		return &none
	}
	return err
}

// isUIInternal reports whether a call's span is internal machinery rather
// than work to present: an engine-internal select, a getter accessor (a real
// call, so it keeps its trace metadata), or a module's call on its own behalf
// (internalRootFields).
func isUIInternal(ctx context.Context, internalRoot bool) bool {
	return dagql.IsInternal(ctx) || dagql.CurrentFieldIsTrivial(ctx) || internalRoot
}

type moduleProcessRequestKey struct{}

type moduleProcessRequest struct {
	plumbingSpan trace.SpanContext
	requestSpan  trace.SpanID
}

// WithModuleProcessRequest marks a request from a module process whose
// function call keeps its plumbing in plumbingSpan. The current span of ctx
// must be the request's own span: only the request's top-level calls move.
func WithModuleProcessRequest(ctx context.Context, plumbingSpan trace.SpanContext) context.Context {
	return context.WithValue(ctx, moduleProcessRequestKey{}, moduleProcessRequest{
		plumbingSpan: plumbingSpan,
		requestSpan:  trace.SpanContextFromContext(ctx).SpanID(),
	})
}

// moduleProcessPlumbingParent reports where a module process's top-level call
// belongs when it is plumbing rather than function body: serveModule loads a
// dependency, and engine-private calls (such as _implementationScoped when the
// next request installs that dependency) are machinery. Calls nested in a
// body call stay where they are.
func moduleProcessPlumbingParent(ctx context.Context, spanName, field string) (trace.SpanContext, bool) {
	req, ok := ctx.Value(moduleProcessRequestKey{}).(moduleProcessRequest)
	if !ok || trace.SpanContextFromContext(ctx).SpanID() != req.requestSpan {
		return trace.SpanContext{}, false
	}
	if spanName != "Query.serveModule" && !strings.HasPrefix(field, "_") {
		return trace.SpanContext{}, false
	}
	return req.plumbingSpan, true
}

// maxSpanCallPayloadBytes caps the encoded (base64) size of a frame carried on
// its span as dagger.io/dag.call. A span is exported whole, so one oversized
// attribute (e.g. a Query.blob call with an inline multi-MiB literal) can
// push a single span past the 64 MiB OTLP frame limit and fail its export
// batch. Larger frames ride the payload log lane instead, as raw proto bytes
// without base64's 4/3 inflation.
const maxSpanCallPayloadBytes = 1 << 20

// callPayloadAttr encodes frame as the dagger.io/dag.call span attribute. ok is
// false when the frame cannot be built or encoded, or when its encoding exceeds
// maxSpanCallPayloadBytes; the call then has no frame on its span and its
// payload falls back to the log lane.
func callPayloadAttr(ctx context.Context, spanName string, frame *dagql.ResultCall) (attribute.KeyValue, bool) {
	callPB, err := frame.CallPB(ctx)
	if err != nil {
		slog.WarnContext(ctx, "failed to build call payload", "field", spanName, "err", err)
		return attribute.KeyValue{}, false
	}
	encoded, err := callPB.Encode()
	if err != nil {
		slog.WarnContext(ctx, "failed to encode call", "field", spanName, "err", err)
		return attribute.KeyValue{}, false
	}
	if len(encoded) > maxSpanCallPayloadBytes {
		return attribute.KeyValue{}, false
	}
	return attribute.String(telemetry.DagCallAttr, encoded), true
}

// initCacheEvidence arms the request's cache-evidence carrier
// (dagql.CacheDecision) exactly when this call's span records and telemetry
// reports the call's cache decision (CacheReported, set by AroundFunc), so
// suppressed/deduplicated/introspection/profile-skipped calls record nothing
// and dagql needs no filtering logic of its own (nil carrier ⇒ no-op).
func initCacheEvidence(span trace.Span, req *dagql.CallRequest) {
	if span == nil || !span.IsRecording() {
		return
	}
	if req == nil || req.ResultCall == nil || !req.CacheReported {
		return
	}
	req.CacheEvidence = dagql.NewCacheDecision()
}

// appendCacheEvidenceAttrs maps a populated cache-evidence carrier onto the
// call's span attributes as the dagger.io/cache.* contract
// (engine/telemetryattrs). Best-effort like appendStatusAttrs: it stamps only
// facts that were recorded and never fails the call. An empty Outcome means the
// invocation never reached a cache decision (validation/derivation error) —
// nothing is stamped then, so the contract marker never rides a fact-free span.
func appendCacheEvidenceAttrs(ctx context.Context, attrs []attribute.KeyValue, ev *dagql.CacheDecision, res dagql.AnyResult) []attribute.KeyValue {
	if ev == nil || ev.Outcome == "" {
		return attrs
	}
	attrs = append(attrs,
		attribute.String(telemetryattrs.CacheContractAttr, telemetryattrs.CacheContractV1),
		attribute.String(telemetryattrs.CacheOutcomeAttr, string(ev.Outcome)),
	)
	if ev.Outcome == dagql.CacheOutcomeHit {
		attrs = appendHitRouteAttrs(attrs, ev)
	}
	if ev.Outcome == dagql.CacheOutcomeExecuted {
		// Miss facts describe why the executed call's lookup found nothing
		// reusable; emitted as "true"/index only when recorded, absent
		// otherwise. Joined calls deliberately stamp none of these: their
		// pre-join probe is not the decision that held.
		if ev.MissIncompatibleCandidates {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissIncompatibleCandidatesAttr, "true"))
		}
		if ev.MissUnavailableParts {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissUnavailablePartsAttr, "true"))
		}
		if ev.MissSawExpired {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissSawExpiredAttr, "true"))
		}
		if ev.MissUnknownInputIndex >= 0 {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissUnknownInputAttr, strconv.Itoa(ev.MissUnknownInputIndex)))
		}
		if ev.MissProducerReleased {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissProducerReleasedAttr, "true"))
		}
		if ev.MissRequirementsGrew {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissRequirementsGrewAttr, "true"))
		}
		attrs = appendRemoteMissAttrs(attrs, ev)
		if ev.MissRemoteLookup != "" {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheMissRemoteLookupAttr, ev.MissRemoteLookup))
		}
	}
	attrs = appendReadEvidenceAttrs(attrs, ev)
	attrs = appendAdoptionAttrs(attrs, ev)
	attrs = appendPersistedAttr(attrs, ev)
	if ev.LookupAtUnixNano != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheLookupAtAttr, strconv.FormatInt(ev.LookupAtUnixNano, 10)))
	}
	if ev.SelfDigest != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheSelfDigestAttr, ev.SelfDigest.String()))
		// Native string-slice value: order is the contract (the miss
		// unknown-input index points into it), and an EMPTY list is a recorded
		// fact ("this call keys on no structural inputs"), distinct from the
		// attribute being absent (no structural identity stamped at all).
		inputs := make([]string, len(ev.StructuralInputs))
		for i, dig := range ev.StructuralInputs {
			inputs[i] = dig.String()
		}
		attrs = append(attrs, attribute.StringSlice(telemetryattrs.CacheStructuralInputsAttr, inputs))
		if ev.PairingDigest != "" {
			attrs = append(attrs, attribute.String(telemetryattrs.CachePairingDigestAttr, ev.PairingDigest.String()))
		}
	}
	attrs = appendDigestAttr(attrs, telemetryattrs.CacheCallKeyAttr, ev.CallKey)
	attrs = appendDigestAttr(attrs, telemetryattrs.CacheCallerAttr, ev.Caller)
	if resultNumber, ok := dagql.CacheResultNumber(res); ok {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheResultIDAttr, strconv.FormatUint(resultNumber, 10)))
	}
	if res != nil {
		// The recorded output content identity: the authoritative frame's last
		// content-labeled extra digest at completion (never the derived
		// content-preferred digest). A result without a frame just drops the
		// optional facts.
		if contentDig, typeName, ok := dagql.ResultFrameFacts(res); ok {
			if contentDig != "" {
				attrs = append(attrs, attribute.String(telemetryattrs.CacheOutputContentDigestAttr, contentDig.String()))
			}
			if typeName != "" {
				attrs = append(attrs, attribute.String(telemetryattrs.CacheTypeAttr, typeName))
			}
		}
	}
	// The entry's state in the cache, read as the span ends: only logResult
	// runs between this read and the span's end. A canceled call still
	// reports the state its result is in.
	if state, ok := ev.ResultState(context.WithoutCancel(ctx), res); ok {
		attrs = append(attrs, cacheStateAttrs(state)...)
	}
	attrs = append(attrs, dagql.AdoptionAttrs(ev.TakeRunAdoptions(res))...)
	// After the state's read, so that its wait is among the hit's.
	return appendHitAttrs(attrs, ev)
}

// appendHitRouteAttrs stamps how a hit was found, and what installed its value.
func appendHitRouteAttrs(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if ev.HitRoute != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitRouteAttr, string(ev.HitRoute)))
	}
	if ev.HitFoundOnly {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitFoundOnlyAttr, "true"))
	}
	if !ev.HitRemote {
		return attrs
	}
	attrs = append(attrs, attribute.String(telemetryattrs.CacheHitRemoteAttr, "true"))
	if ev.HitMergedAtUnixNano == 0 {
		return attrs
	}
	attrs = append(attrs,
		attribute.String(telemetryattrs.CacheHitMergedAtAttr, strconv.FormatInt(ev.HitMergedAtUnixNano, 10)),
		attribute.String(telemetryattrs.CacheHitMergedRouteAttr, ev.HitMergedRoute.String()))
	if ev.HitMerge != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitMergeAttr, strconv.FormatUint(ev.HitMerge, 10)))
	}
	if ev.HitMergedFile != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitMergedFileAttr, ev.HitMergedFile))
	}
	if ev.HitFirstUse {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitFirstUseAttr, "true"))
	}
	return attrs
}

// appendHitAttrs appends a hit's load attributes (appendHitLoadAttrs), and
// nothing for a call that didn't hit.
func appendHitAttrs(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if ev.Outcome != dagql.CacheOutcomeHit {
		return attrs
	}
	return appendHitLoadAttrs(attrs, ev.HitLoadedAtUnixNano, ev.HitServedAtUnixNano, ev.HitLoad())
}

// appendHitLoadAttrs appends what a hit's own time after its lookup is made
// of: when its value was loaded and when the cache handed it back, each
// unless 0, how many entries its load decoded, and what its work waited for,
// by kind.
func appendHitLoadAttrs(attrs []attribute.KeyValue, loadedAt, servedAt int64, load dagql.HitLoad) []attribute.KeyValue {
	if loadedAt != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitLoadedAtAttr, strconv.FormatInt(loadedAt, 10)))
	}
	if servedAt != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitServedAtAttr, strconv.FormatInt(servedAt, 10)))
	}
	if load.Decoded > 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheHitDecodedAttr, strconv.FormatInt(load.Decoded, 10)))
	}
	if len(load.Waits) > 0 {
		kinds := make([]string, 0, len(load.Waits))
		for kind := range load.Waits {
			kinds = append(kinds, kind)
		}
		slices.Sort(kinds)
		waits := make([]string, len(kinds))
		for i, kind := range kinds {
			waits[i] = kind + "=" + strconv.FormatInt(int64(load.Waits[kind]), 10)
		}
		attrs = append(attrs, attribute.StringSlice(telemetryattrs.CacheHitWaitsAttr, waits))
	}
	return attrs
}

// appendRemoteMissAttrs appends an executed call's miss facts about remote
// values and new inputs: whether the candidate the miss lost to expiry, to the
// session's resources or at serve time was a merged value, and which inputs
// were new to the cache.
func appendRemoteMissAttrs(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if ev.MissSawExpired && ev.MissExpiredRemote {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheMissExpiredRemoteAttr, "true"))
	}
	if ev.MissIncompatibleCandidates && ev.MissIncompatibleRemote {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheMissIncompatibleRemoteAttr, "true"))
	}
	if (ev.MissProducerReleased || ev.MissRequirementsGrew) && ev.HitRemote {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheMissChosenRemoteAttr, "true"))
	}
	if len(ev.MissFreshInputs) > 0 {
		fresh := make([]string, len(ev.MissFreshInputs))
		for i, idx := range ev.MissFreshInputs {
			fresh[i] = strconv.Itoa(idx)
		}
		attrs = append(attrs, attribute.StringSlice(telemetryattrs.CacheMissFreshInputsAttr, fresh))
	}
	return attrs
}

// appendReadEvidenceAttrs stamps what a call read of the commit that the cache
// decided: the plans a call that missed made again, why a call that ran has no
// record, and the record of what a function read that a call of it made or was
// answered by, when the call returned the entry of another call, which the
// remote cache keeps on that entry.
func appendReadEvidenceAttrs(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if ev.ReadPlansChecked > 0 {
		attrs = append(attrs,
			attribute.String(telemetryattrs.CacheReadPlansCheckedAttr, strconv.Itoa(ev.ReadPlansChecked)),
			attribute.String(telemetryattrs.CacheReadStepsCheckedAttr, strconv.Itoa(ev.ReadStepsChecked)))
		if ev.ReadStepsByManifest > 0 {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheReadStepsByManifestAttr, strconv.Itoa(ev.ReadStepsByManifest)))
		}
	}
	if ev.ReadPlansEvicted > 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheReadPlansEvictedAttr, strconv.Itoa(ev.ReadPlansEvicted)))
	}
	if ev.Outcome == dagql.CacheOutcomeExecuted && ev.ReadUnrecorded != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheReadUnrecordedAttr, ev.ReadUnrecorded))
		if ev.ReadUnrecordedCall != "" {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheReadUnrecordedCallAttr, ev.ReadUnrecordedCall))
		}
	}
	if ev.CallReads != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CallReadsAttr, ev.CallReads))
	}
	if ev.CallReadsOmittedBytes > 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheReadOmittedBytesAttr, strconv.Itoa(ev.CallReadsOmittedBytes)))
	}
	return attrs
}

// appendAdoptionAttrs appends the facts of a publication that adopted its
// recipe's live entry.
func appendAdoptionAttrs(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if (ev.Outcome == dagql.CacheOutcomeExecuted || ev.Outcome == dagql.CacheOutcomeJoined) && ev.Adopted {
		// A publication fact, shared by the call that executed and the calls
		// that joined it, so joined calls stamp it too.
		attrs = append(attrs, attribute.String(telemetryattrs.CacheAdoptedAttr, "true"))
		if ev.AdoptedRemote {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheAdoptedRemoteAttr, "true"))
			if ev.AdoptedMergedAtUnixNano != 0 {
				attrs = append(attrs, attribute.String(telemetryattrs.CacheAdoptedMergedAtAttr, strconv.FormatInt(ev.AdoptedMergedAtUnixNano, 10)))
			}
		}
	}
	return attrs
}

// appendPersistedAttr appends that the call itself kept its result past its
// session (CacheDecision.Persisted): the call's own fact, beside the entry's
// retention from any source, which the entry's state reports.
func appendPersistedAttr(attrs []attribute.KeyValue, ev *dagql.CacheDecision) []attribute.KeyValue {
	if !ev.Persisted {
		return attrs
	}
	return append(attrs, attribute.String(telemetryattrs.CachePersistedAttr, "true"))
}

// cacheStateAttrs maps an entry's cache state onto the dagger.io/cache.*
// contract.
func cacheStateAttrs(state dagql.CacheResultState) []attribute.KeyValue {
	deps := make([]string, len(state.Deps))
	for i, dep := range state.Deps {
		deps[i] = strconv.FormatUint(dep, 10)
	}
	attrs := []attribute.KeyValue{attribute.StringSlice(telemetryattrs.CacheDepsAttr, deps)}
	if state.Retained {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheRetainedAttr, "true"))
		if state.RetentionExpiresAtUnix != 0 {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheRetentionExpiresAttr, strconv.FormatInt(state.RetentionExpiresAtUnix, 10)))
		}
	}
	if state.ExpiresAtUnix != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheExpiresAttr, strconv.FormatInt(state.ExpiresAtUnix, 10)))
	}
	if len(state.Parts) > 0 {
		attrs = append(attrs, attribute.StringSlice(telemetryattrs.CachePartsAttr, state.Parts))
		if len(state.PartSizes) == len(state.Parts) {
			sizes := make([]string, len(state.PartSizes))
			for i, size := range state.PartSizes {
				sizes[i] = strconv.FormatInt(size, 10)
			}
			attrs = append(attrs, attribute.StringSlice(telemetryattrs.CachePartSizesAttr, sizes))
		}
	}
	if state.Replacements != 0 {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheReplacementsAttr, strconv.FormatUint(state.Replacements, 10)))
	}
	return append(attrs, state.Name.Attrs()...)
}

type moduleCallRef struct {
	ref          string
	version      string
	functionName string
	typeName     string
}

func parseCallerCalleeRefs(ctx context.Context, q *Query, frame *dagql.ResultCall) (*moduleCallRef, *moduleCallRef) {
	if frame == nil || frame.Module == nil {
		return nil, nil
	}
	// Who made the call is for telemetry, no read of the commit by the
	// function that made it.
	ctx = dagql.WithoutReadState(ctx)
	cm, _ := q.MainClientCallerMetadata(ctx)
	fc, _ := q.CurrentFunctionCall(ctx)
	m, _ := q.CurrentModule(ctx)
	sd, _ := q.CurrentServedDeps(ctx)

	callerRef, calleeRef := &moduleCallRef{}, &moduleCallRef{}
	// there's a caller

	var ms *ModuleSource
	if m.Self() != nil {
		ms = m.Self().GetSource()
	} else if m, ok := sd.Lookup(frame.Module.Name); ok {
		ms = m.GetSource()
	}

	if ms == nil {
		return nil, nil
	}

	if fc != nil {
		callerRef.functionName = fc.Name
		callerRef.typeName = fc.ParentName
		if ms.Git != nil {
			callerRef.ref = GitRefString(ms.Git.CloneRef, ms.SourceRootSubpath, "")
			callerRef.version = ms.Git.VersionQuery
			if callerRef.version == "" {
				callerRef.version = ms.Git.Version
			}
		} else if gremote, ok := cm.Labels["dagger.io/git.remote"]; ok {
			callerRef.ref = path.Join(gremote, ms.SourceRootSubpath)
			if gref, ok := cm.Labels["dagger.io/git.ref"]; ok {
				callerRef.version = gref
			}
		} else {
			// we don't a way to identify the caller ref and version. this could happen
			// when calling local modules outside a git repo for example
			return nil, nil
		}
	}

	callerRef.ref = normalizeRef(callerRef.ref)

	calleeRef.functionName = frame.Field
	calleeRef.version = frame.Module.Pin
	calleeRef.ref = normalizeRef(frame.Module.Ref)

	var voidType Void
	if receiver, err := frame.ReceiverCall(ctx); err == nil && receiver != nil && receiver.Type != nil {
		calleeRef.typeName = receiver.Type.NamedType
	} else if frame.Type != nil && frame.Type.NamedType == voidType.TypeName() {
		// it's a top level module function call so set the ParentName as the callee type
		calleeRef.typeName = callerRef.typeName
	}

	// if it doesn't have a pin, it's a local callee module
	if calleeRef.version == "" {
		if ms.Git != nil {
			subPath := ms.SourceRootSubpath
			calleeRef.ref = path.Join(calleeRef.ref, subPath)
		} else {
			if ms.Local != nil {
				calleeRef.ref = strings.ReplaceAll(calleeRef.ref, ms.Local.ContextDirectoryPath, "")
				if gremote, ok := cm.Labels["dagger.io/git.remote"]; ok {
					calleeRef.ref = path.Join(gremote, calleeRef.ref)
				} else {
					return nil, nil
				}
			} else if gremote, ok := cm.Labels["dagger.io/git.remote"]; ok {
				subPath := ms.SourceRootSubpath
				calleeRef.ref = path.Join(gremote, subPath)
			} else {
				return nil, nil
			}
		}

		// if not within a function and a local call, use the git ref as the version
		if gr, ok := cm.Labels["dagger.io/git.ref"]; fc == nil && ok {
			calleeRef.version = gr
		} else {
			calleeRef.version = callerRef.version
		}
	}
	return callerRef, calleeRef
}

func normalizeRef(ref string) string {
	if strings.HasPrefix(ref, "git@") {
		if strings.Count(ref, "@") > 1 {
			ref = ref[:strings.LastIndex(ref, "@")]
		}
		ref = strings.ReplaceAll(strings.TrimPrefix(ref, "git@"), ":", "/")
	} else {
		ref, _, _ = strings.Cut(ref, "@")
		ref = strings.TrimSuffix(ref, "/.")
	}
	return ref
}

// callEndAttrs collects the attributes a call's span gets as it ends, so they
// go on the span in one call: each SetAttributes that outgrows the span's
// attribute slice copies the whole slice. 16 holds a typical call's status
// and cache evidence.
func callEndAttrs(ctx context.Context, span trace.Span, req *dagql.CallRequest, reuseDeclined bool, res dagql.AnyResult, cached bool) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, 16)
	attrs = appendStatusAttrs(ctx, attrs, res, cached, req.ResultCall)
	// A call that declined reuse of its result says nothing of its content:
	// it would join the request to a result no other call may be answered
	// with.
	if span.IsRecording() && !reuseDeclined {
		attrs = appendCallContentDigestAttr(ctx, attrs, req, res)
	}
	attrs = appendPendingAttrs(attrs, res)
	attrs = appendCacheEvidenceAttrs(ctx, attrs, req.CacheEvidence, res)
	attrs = appendCallExtrasAttr(ctx, attrs, req, reuseDeclined)
	attrs = appendFollowsFromInputsAttr(attrs, req)
	return appendReuseDeclinedAttr(attrs, reuseDeclined)
}

// shownCached is whether a call's span shows it as cached: when the call was a
// cache hit, and when a hit answered it (dagql.AnsweredBy), so that it did no
// work of its own though its result is new.
func shownCached(cached bool, report *dagql.CallReport) bool {
	return cached || report.AnsweredFromCache()
}

// appendCallContentDigestAttr stamps the content-preferred digest of a call's
// span. A withExec on a container with image metadata runs its command as a
// withExec of the container without it, and returns that result with the
// metadata set again (ImageMetadataFromField). Its span takes the digest of the
// withExec that ran the command, which is the one the execution records
// (SetExecutionIdentity), so that a reader can pair a cached call with the
// execution it stands for. The returned result says which call that was, so a
// hit of the whole chain, which runs no resolver, reports it too.
func appendCallContentDigestAttr(ctx context.Context, attrs []attribute.KeyValue, req *dagql.CallRequest, res dagql.AnyResult) []attribute.KeyValue {
	if req.ResultCall != nil && req.ResultCall.Module == nil && req.ReceiverTypeName == "Container" && req.Field == "withExec" {
		if dig, ok := dagql.StoodForContentPreferredDigest(ctx, res, "withExec"); ok {
			return append(attrs, attribute.String(telemetryattrs.DagContentPreferredDigestAttr, dig.String()))
		}
	}
	return dagql.AppendContentPreferredDigestAttr(ctx, attrs, req.ResultCall, res)
}

// appendCallExtrasAttr stamps the extra digests of the call's own request
// (telemetryattrs.CallExtrasAttr) on a call that returned the entry of another
// recipe and that the remote cache may keep on that entry: one that reached a
// cache decision, that another session can match and that didn't decline reuse
// of its result. attrs has the recipe of the returned entry already
// (appendStatusAttrs).
func appendCallExtrasAttr(ctx context.Context, attrs []attribute.KeyValue, req *dagql.CallRequest, reuseDeclined bool) []attribute.KeyValue {
	ev := req.CacheEvidence
	if ev == nil || ev.Outcome == "" || !ev.OtherSessionsMatch || reuseDeclined {
		return attrs
	}
	output := slices.IndexFunc(attrs, func(attr attribute.KeyValue) bool {
		return attr.Key == telemetry.DagOutputAttr
	})
	if output < 0 {
		return attrs
	}
	request, err := req.RecipeDigest(ctx)
	if err != nil || attrs[output].Value.AsString() == request.String() {
		return attrs
	}
	extras, err := protocol.EncodeCallExtras(ev.ExtraDigests)
	if err != nil {
		slog.WarnContext(ctx, "failed to encode the call's extra digests", "field", req.Field, "err", err)
		return attrs
	}
	return append(attrs, attribute.String(telemetryattrs.CallExtrasAttr, extras))
}

// appendDigestAttr appends dig under key, if there is one.
func appendDigestAttr(attrs []attribute.KeyValue, key string, dig digest.Digest) []attribute.KeyValue {
	if dig == "" {
		return attrs
	}
	return append(attrs, attribute.String(key, dig.String()))
}

// appendReuseDeclinedAttr stamps a call's declaration that its result is its
// caller's alone (dagql.DeclineReuse). It doesn't wait for a cache decision:
// the span reports the request's recipe and the output the call returned
// whatever the evidence is, and a reader must never read the one as an
// answer to the other when the call declined reuse.
func appendReuseDeclinedAttr(attrs []attribute.KeyValue, reuseDeclined bool) []attribute.KeyValue {
	if !reuseDeclined {
		return attrs
	}
	return append(attrs, attribute.String(telemetryattrs.CacheReuseDeclinedAttr, "true"))
}

// appendFollowsFromInputsAttr stamps the declaration that the call's result
// follows from its inputs (dagql.FieldSpec.FollowsFromInputs) on a call row
// that reached a cache decision, as its other cache facts are stamped.
func appendFollowsFromInputsAttr(attrs []attribute.KeyValue, req *dagql.CallRequest) []attribute.KeyValue {
	if req.CacheEvidence == nil || req.CacheEvidence.Outcome == "" || req.ResultCall == nil || !req.ResultCall.FollowsFromInputs {
		return attrs
	}
	return append(attrs, attribute.String(telemetryattrs.CacheFollowsFromInputsAttr, "true"))
}

// appendStatusAttrs appends the attributes that record the status of a call
// on its span.
func appendStatusAttrs(ctx context.Context, attrs []attribute.KeyValue, res dagql.AnyResult, cached bool, frame *dagql.ResultCall) []attribute.KeyValue {
	if cached && !dagql.HasPendingLazyComputation(res) {
		attrs = append(attrs, attribute.Bool(telemetry.CachedAttr, true))
	}

	if ctx.Err() != nil {
		// If the request was canceled, reflect it on the span.
		attrs = append(attrs, attribute.Bool(telemetry.CanceledAttr, true))
	}

	// Record an object result as an output of this call.
	//
	// This allows the UI to "simplify" the returned object's ID back to the
	// current call's ID, so we can show the user myMod().unit().stdout()
	// instead of container().from().[...].stdout().
	if obj, ok := dagql.UnwrapAs[dagql.AnyResult](res); ok {
		// Don't consider node(id:) to be a 'creator' as that would only
		// obfuscate the real ID.
		//
		// NB: so long as the simplifying process rejects larger IDs, this
		// shouldn't be necessary, but it seems like a good idea to just never even
		// consider it.
		field := ""
		if frame != nil {
			field = frame.Field
		}
		isLoader := field == "node"
		if !isLoader {
			if objDig, err := obj.RecipeDigest(ctx); err == nil && objDig != "" {
				attrs = append(attrs, attribute.String(telemetry.DagOutputAttr, objDig.String()))
			}
		}
	}
	return attrs
}

func appendPendingAttrs(attrs []attribute.KeyValue, res dagql.AnyResult) []attribute.KeyValue {
	if dagql.HasPendingLazyComputation(res) {
		attrs = append(attrs, attribute.Bool(telemetry.PendingAttr, true))
	}
	return attrs
}

// logResult prints the result of a call to the span's stdout.
func logResult(ctx context.Context, res dagql.AnyResult, frame *dagql.ResultCall) {
	var output string
	if str, ok := dagql.UnwrapAs[dagql.String](res); ok {
		output = string(str)
	} else if _, ok := dagql.UnwrapAs[dagql.IDType](res); ok {
		// Don't print IDs; they can get quite large.
		return
	} else if lit, ok := dagql.UnwrapAs[call.Literate](res); ok {
		output = lit.ToLiteral().Display()
	} else {
		return
	}

	fieldSpec, ok := fieldSpecForCall(ctx, frame)
	if !ok {
		return
	}
	if fieldSpec.Sensitive {
		// Take care not to print any sensitive values.
		return
	}

	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary, attribute.Bool(telemetry.LogsVerboseAttr, true))
	defer stdio.Close()
	fmt.Fprint(stdio.Stdout, loggedResult(output))
}

// maxLoggedResult is how much of a call's result its span logs. The log is for
// a person reading the call, in the TUI or in Cloud: the caller always gets the
// whole value, and a result of megabytes, such as a file's contents a module
// reads to plan its work, would otherwise be telemetry every consumer has to
// carry and hold.
const maxLoggedResult = 64 << 10

// loggedResult is the part of a call's result its span logs: all of it, or the
// first maxLoggedResult bytes, cut where a character begins, and a line saying
// how many bytes are left out.
func loggedResult(output string) string {
	if len(output) <= maxLoggedResult {
		return output
	}
	cut := maxLoggedResult
	for cut > 0 && !utf8.RuneStart(output[cut]) {
		cut--
	}
	head := output[:cut]
	if !strings.HasSuffix(head, "\n") {
		head += "\n"
	}
	return head + fmt.Sprintf("[%d more bytes of the result are not logged]\n", len(output)-cut)
}

func fieldSpecForCall(ctx context.Context, frame *dagql.ResultCall) (dagql.FieldSpec, bool) {
	srv := dagql.CurrentDagqlServer(ctx)
	if srv == nil || frame == nil || frame.Field == "" {
		return dagql.FieldSpec{}, false
	}

	parentTypeName := srv.Root().Type().Name()
	if receiver, err := frame.ReceiverCall(ctx); err == nil && receiver != nil && receiver.Type != nil {
		parentTypeName = receiver.Type.NamedType
	}

	parentType, ok := srv.ObjectType(parentTypeName)
	if !ok {
		return dagql.FieldSpec{}, false
	}
	return parentType.FieldSpec(frame.Field, frame.View)
}

// isIntrospection detects whether an ID is an introspection query.
//
// These queries tend to be very large and are not interesting for users to
// see.
func isIntrospection(ctx context.Context, frame *dagql.ResultCall) bool {
	introspection, _, _, _ := callChainInfo(ctx, frame) //nolint:dogsled // only whether the call is inside an introspection query
	return introspection
}

// introspectionRootFields are the Query-level root fields that begin an
// introspection / schema-reflection query. Extracted to a shared constant so the
// UI suppression decision (callChainInfo) and the profiling decision
// (profileSkip) can never diverge on the root set.
var introspectionRootFields = map[string]struct{}{
	"__schema":            {},
	"__type":              {}, // e.g. the CLI reading an artifact type's fields
	"__schemaJSONFile":    {},
	"__schemaVersion":     {},
	"currentTypeDefs":     {},
	"currentFunctionCall": {},
	"function":            {},
	"typeDef":             {},
	"sourceMap":           {},
	"__loadInputTypeDef":  {},
	"__function":          {},
	"__functionExact":     {},
	"__functionArg":       {},
	"__functionArgExact":  {},
	"__fieldTypeDef":      {},
	"__fieldTypeDefExact": {},
	"__enumMemberTypeDef": {},
	"__enumValueTypeDef":  {},
	"__listTypeDef":       {},
	"__objectTypeDef":     {},
	"__interfaceTypeDef":  {},
	"__inputTypeDef":      {},
	"__scalarTypeDef":     {},
	"__enumTypeDef":       {},
}

// internalRootFields are the Query-level root fields that begin a module's
// calls on its own behalf, such as reading its own source through
// currentModule. Unlike introspection, those calls do real work that later
// calls build on, so the remote cache must learn them from telemetry: they are
// emitted, marked internal, which keeps them out of the UI below verbosity 3.
// Profiling still skips the root call itself (profileSkip).
var internalRootFields = map[string]struct{}{
	"currentModule": {},
}

// reflectionTypeNames are the GraphQL type-system reflection object types. EVERY
// field on these is type-system metadata — accessors (as*/args/typeDef/functions/
// fields/returnType/elementTypeDef/members), builders (with*), and internal (__*)
// — none does container/exec/module-load work (audited against
// core/schema/module.go). The slow part of module *loading* lives on non-reflection
// receivers (Query.moduleSource, ModuleSource.asModule) and stays profiled.
//
// These are SCHEMA type names — what r.class.inner.Type().Name() reports at the
// call site, which is what ReceiverTypeName carries. That matters for the enum
// member type: its Go type is *core.EnumMemberTypeDef, but its schema name is the
// legacy "EnumValueTypeDef" (core/typedef.go EnumMemberTypeDef.Type(): a preserved
// legacy name since types can't be renamed). We list BOTH so the predicate is
// robust to either surfacing; the live schema name is EnumValueTypeDef.
//
// NAME TRAP — deliberately NOT here: FunctionCall (returnValue/returnError are real
// DoNotCache work; profiling it is correct), SourceMap, and FunctionCallArgValue.
// Skipping FunctionCall by name would silently coarsen real work.
var reflectionTypeNames = map[string]struct{}{
	"Function":          {},
	"FunctionArg":       {},
	"TypeDef":           {},
	"ObjectTypeDef":     {},
	"InterfaceTypeDef":  {},
	"InputTypeDef":      {},
	"FieldTypeDef":      {},
	"ListTypeDef":       {},
	"ScalarTypeDef":     {},
	"EnumTypeDef":       {},
	"EnumMemberTypeDef": {}, // Go type name (defensive; not the live schema name)
	"EnumValueTypeDef":  {}, // legacy schema name actually surfaced for enum members
}

// profileSkip reports whether the wcprof OTel second source must skip profiling
// this call. Native wcprof is opt-in / dev-only, off the volume-constrained
// always-on path, and its value is full detail — so it keeps profiling this class
// and is NOT filtered by this predicate. It targets the reflection / schema-walk class
// that normal telemetry already hides and that, when profiled by the OTel source,
// emits a call_exec + publishResult pair per cache miss, dominating OTel volume on
// a module-load workload (the regression that overflows the BatchSpanProcessor and
// drops the parent/target spans the offline analyzer's structural validation hard-fails on).
//
// It is a pure function of the recipe (immediate receiver type name + field, both
// in the call digest), so a call and any caller that singleflights it agree by
// construction — which is what lets ID loading stay UNCHANGED (no inference;
// the engine just emits a smaller, self-consistent graph). The decision is stamped
// onto the call frame (ResultCall.ProfileSkip) and travels with it through
// clone/fork/persistence, so derived (nth-element), adopted, copied and imported
// results carry it without a per-site provenance audit.
//
// It is deliberately:
//   - DEBUG-INDEPENDENT (unlike callChainInfo's debug-dependent receiver-type
//     cases), so the volume amplifier never returns in the very mode used to
//     capture a trace for debugging; and
//   - SEPARATE from callChainInfo (the UI/normal-telemetry decision), which is
//     left untouched. The OTel profiler may therefore skip MORE than the UI
//     suppresses: a directly-called reflection accessor (outside a typedef-loading
//     hideCtx) keeps its normal dag.call UI span — which the OTel loader classifies
//     as a coarse "call" op — while the OTel source skips only its call_exec. That
//     is correct and by design: the profiler ADDS spans and never SUBTRACTS UI
//     spans. Native keeps the full op, so this is NOT source-parity and isn't meant
//     to be — the cross-source oracle compares only the non-reflection classes
//     (native carries reflection detail the OTel source intentionally lacks). In
//     practice these accessors are ~always under a hideCtx (no dag.call op at all),
//     so the divergence is empirically nil.
func profileSkip(receiverTypeName, field string) bool {
	if _, ok := reflectionTypeNames[receiverTypeName]; ok {
		return true
	}
	// Root introspection entry points live on Query (receiverTypeName == "Query");
	// "" defensively covers a receiver-less synthetic root frame.
	if receiverTypeName == "Query" || receiverTypeName == "" {
		if _, ok := introspectionRootFields[field]; ok {
			return true
		}
		if _, ok := internalRootFields[field]; ok {
			return true
		}
	}
	return false
}

// callChainInfo walks frame's receiver chain toward its root once.
// introspection reports a call inside an introspection query, hidden from
// telemetry with everything under it; internalRoot that its root is one of
// internalRootFields, emitted but marked internal; and receiver is frame's
// immediate receiver. returnsError reports that frame or a receiver on its
// chain returns Error, up to the first frame with no type; it is only
// complete when introspection is false, since the walk stops there.
func callChainInfo(ctx context.Context, frame *dagql.ResultCall) (introspection, internalRoot bool, immediateReceiver *dagql.ResultCall, returnsError bool) {
	if frame == nil {
		return false, false, nil, false
	}
	// Each receiver is resolved through the engine cache, and these are the
	// same for the whole chain.
	cache, cacheErr := dagql.EngineCache(ctx)
	debug := slog.IsDebug(ctx)

	typed := true
	cur := frame
	for cur != nil {
		if typed {
			switch {
			case cur.Type == nil:
				typed = false
			case cur.Type.NamedType == "Error":
				returnsError = true
			}
		}
		if cur.Receiver == nil {
			_, introspection = introspectionRootFields[cur.Field]
			_, internalRoot = internalRootFields[cur.Field]
			return introspection, internalRoot, immediateReceiver, returnsError
		}
		if cacheErr != nil {
			return false, false, immediateReceiver, returnsError
		}

		receiver, err := cur.ReceiverCallIn(cache)
		if err != nil || receiver == nil {
			return false, false, immediateReceiver, returnsError
		}
		if cur == frame {
			immediateReceiver = receiver
		}

		// disable these unless debug is set in OTEL baggage
		if !debug && receiver.Type != nil {
			switch receiver.Type.NamedType {
			case "Function":
				switch cur.Field {
				case "withCachePolicy",
					"withArg",
					"withSourceMap",
					"withDescription":
					return true, false, immediateReceiver, returnsError
				}
				if strings.HasPrefix(cur.Field, "__") {
					return true, false, immediateReceiver, returnsError
				}
			case "TypeDef":
				switch cur.Field {
				case "withOptional",
					"withKind",
					"withScalar",
					"withListOf",
					"withObject",
					"withInterface",
					"withObjectField",
					"withFunction",
					"withObjectConstructor",
					"withEnum",
					"withEnumValue",
					"withEnumMember":
					return true, false, immediateReceiver, returnsError
				}
				if strings.HasPrefix(cur.Field, "__") {
					return true, false, immediateReceiver, returnsError
				}
			case "FunctionArg",
				"ObjectTypeDef",
				"InterfaceTypeDef",
				"InputTypeDef",
				"FieldTypeDef",
				"ListTypeDef",
				"EnumTypeDef",
				"EnumMemberTypeDef":
				if strings.HasPrefix(cur.Field, "__") {
					return true, false, immediateReceiver, returnsError
				}
			}
		}

		cur = receiver
	}

	return false, false, immediateReceiver, returnsError
}

// isMeta returns true if any type in the ID is "too meta" to show to the user,
// for example span and error APIs. returnsError is callChainInfo's: whether
// the call or any of its receivers returns Error.
func isMeta(frame *dagql.ResultCall, returnsError bool) bool {
	if frame == nil {
		return false
	}
	if returnsError {
		return true
	}
	switch frame.Field {
	case
		// Seeing node(id:) is only really interesting if it actually
		// resulted in evaluating the ID, so we don't need to give it its own
		// span.
		"node",
		// We also don't care about seeing the id field selection itself,
		// since it's more noisy and confusing than helpful. We'll still show
		// all the spans leading up to it, just not the ID selection.
		"id",
		// We don't care about seeing the sync span itself - all relevant
		// info should show up somewhere more familiar.
		"sync":
		return true
	default:
		return false
	}
}
