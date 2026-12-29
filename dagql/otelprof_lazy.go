package dagql

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	telemetry "github.com/dagger/otel-go"
)

// OTel emission for lazy / deferred evaluation — the
// subtlest faithfulness break. A resolver may return a *pending* result and
// defer materialization; later some consumer forces it (Cache.Evaluate ->
// evaluateOne). For UI reasons the engine re-points the deferred work's spans
// under the *producer* call that created the pending value (resumedCallbackSpan),
// even though that producer span has already ended — so feeding parentId to the
// analyzer would invent an impossible "producer waited for work it never could"
// edge (a cycle, or work anchored to a parent that never reached its spawn).
//
// The fix keeps the UI re-point exactly as today (no span moves; dagui renders
// unchanged) and separates *causal* parentage from *UI* parentage: the engine
// stamps an explicit wcprof.parent causal-parent override on the DIRECT
// re-pointed work spans, pointing at a consumer-side `lazy` op. The loader reads
// wcprof.parent ?? parentId, so UI reads parentId and the
// analyzer reads the override. This is emit, never inference: the loader only
// reads the attribute the engine writes here.
//
// Like the other OTel-profiling hooks (otelprof_hooks.go) this is enabled only by
// telemetry being active, not on wcprof.Enabled — the OTel source must be
// reconstructable from a Cloud trace alone, with no native recorder running.

// lazyParentOverride is carried on the lazy-evaluation callback context so the
// stamping processor can re-home the deferred work to the lazy op causally,
// without moving any span.
type lazyParentOverride struct {
	// lazyOpSpanID is the causal parent the loader should use: the consumer-side
	// lazy op. Stamped as wcprof.parent (lower-hex span id, matching the loader's
	// id encoding).
	lazyOpSpanID trace.SpanID
	// producerSpanID is resumedCallbackSpan's producer SpanContext — the span the
	// re-point points work at. Only spans whose recorded parent is exactly this
	// (the callback's *direct* children) are stamped; their descendants have their
	// real parent and fall through unstamped, so the work subtree's internal
	// structure survives. This parent-id test is the discriminator — a
	// naive "stamp everything under the lazy context" would over-stamp descendants
	// (the override value is inherited) and flatten the subtree under the lazy op.
	producerSpanID trace.SpanID
}

type lazyParentOverrideKey struct{}

// withLazyParentOverride attaches the causal-parent override to the lazy callback
// context. Only set in the producer-context case (beginOTelLazyOp), where the
// work is re-pointed under the producer; in the no-producer case the work nests
// under the lazy op by ordinary parentId and no override is needed.
func withLazyParentOverride(ctx context.Context, lazyOpSpanID, producerSpanID trace.SpanID) context.Context {
	return context.WithValue(ctx, lazyParentOverrideKey{}, lazyParentOverride{
		lazyOpSpanID:   lazyOpSpanID,
		producerSpanID: producerSpanID,
	})
}

// wcprofLazyParentProcessor stamps the wcprof.parent causal-parent override on
// the *direct* re-pointed lazy-work spans. OnStart receives the
// span's parent context (the SDK passes the original Start context), which
// carries the override iff the span was created under a lazy callback context.
type wcprofLazyParentProcessor struct{}

// NewWcprofLazyParentProcessor returns the span processor that stamps
// wcprof.parent on lazy re-pointed work spans. It must be
// registered on every per-client tracer provider BEFORE the LiveSpanProcessor(s)
// (engine/server/session.go): listed first, its OnStart sets the attribute on the
// shared span object before any live-start snapshot is taken, so the override
// reaches every per-client export — the client's own DB and every parent export
// processor on the same provider, so no export path can drop the stamp. The
// ended span always carries the attribute regardless of ordering (the loader uses
// the ended copy), so correctness does not depend on order — ordering only buys
// live consumers the attribute too.
func NewWcprofLazyParentProcessor() sdktrace.SpanProcessor {
	return wcprofLazyParentProcessor{}
}

func (wcprofLazyParentProcessor) OnStart(parent context.Context, s sdktrace.ReadWriteSpan) {
	ov, ok := parent.Value(lazyParentOverrideKey{}).(lazyParentOverride)
	if !ok {
		return
	}
	// Stamp only the callback's DIRECT children — those re-pointed under the
	// producer. Descendants (whose recorded parent is some intermediate work
	// span, not the producer) keep nesting via parentId; stamping them would
	// flatten the work subtree under the lazy op.
	if s.Parent().SpanID() != ov.producerSpanID {
		return
	}
	s.SetAttributes(attribute.String(telemetryattrs.WcprofParentAttr, ov.lazyOpSpanID.String()))
}

func (wcprofLazyParentProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (wcprofLazyParentProcessor) Shutdown(context.Context) error   { return nil }
func (wcprofLazyParentProcessor) ForceFlush(context.Context) error { return nil }

// beginOTelLazyOp mints the OTel `lazy` op span for a deferred evaluation. It
// MUST be called under the lazy state's mu, before the attempt pointer is published, so a
// joiner that observes the in-flight eval always has that attempt's valid wait
// target (the target is minted before the waiter-observable primitive). It
// returns the context the callback runs under,
// the lazy op span (whose SpanContext the caller stashes as the joiner wait
// target and which the caller ends when the callback finishes), and isResume —
// whether this is a producer-context re-point (so the caller applies the
// resume-span blocked attribution on end, unchanged UI behavior).
//
// Two existence cases, made explicit (this is where the trace stops being
// byte-for-byte identical, and why it does not matter visually):
//
//   - Producer context captured (common): the `lazy` op IS the "resume <field>"
//     span today's code creates inside the eval goroutine — minted here instead,
//     earlier (under the lock), so its SpanContext is a valid wait target. It keeps
//     the same parent/name/links/passthrough; only its start timestamp shifts
//     marginally earlier. resumedCallbackSpan keeps the deferred work's parentId =
//     producer so dagui renders unchanged, and the callback ctx
//     carries the wcprof.parent override so the stamping processor re-homes the
//     direct work spans causally to the lazy op.
//   - No producer context (suppressed/untraced producer): today no resume span is
//     created and the work nests under the consumer. We mint a new hidden
//     ui.passthrough `lazy` op here so joiners have a target and the work nests
//     under it by ordinary parentId — dagui elides the passthrough node, so the
//     work still renders under the consumer (visible tree unchanged, one extra
//     hidden span). No re-point and no override are used.
//
// The op carries wcprof.op.kind=lazy so the loader classifies it without
// guessing. In the no-producer case it is named by the producing field (matching
// native's lazy-op class) since there is no UI-facing span to preserve; in the
// producer case the name stays "resume <field>" (UI-load-bearing), so the
// loader's class for that op is "resume <field>" rather than native's
// profCallClass — a benign divergence because the lazy op's self-time is ~0 and
// it never ranks in the bottleneck oracle. opts add to the span's start
// options: the cache passes the native lazy op's start.
func (c *Cache) beginOTelLazyOp(evalCtx context.Context, sharedID sharedResultID, group LazyGroupKey, resultCall *ResultCall, storedPart PartKey, opts ...trace.SpanStartOption) (context.Context, trace.Span, bool) {
	if clientMD, err := engine.ClientMetadataFromContext(evalCtx); err == nil && clientMD.SessionID != "" {
		if originalSpanCtx, ok := c.sessionLazySpanContext(evalCtx, clientMD.SessionID, sharedID); ok {
			spanName := "resume lazy evaluation"
			if resultCall != nil && resultCall.Field != "" {
				spanName = "resume " + resultCall.Field
			}
			// Named groups get their own resume spans; the group key in
			// the name distinguishes "resume withExec (metadata)" from
			// "resume withExec (execOutputs)". The whole group keeps
			// today's names byte-for-byte.
			if group != LazyGroupWhole {
				spanName += " (" + string(group) + ")"
			}
			if storedPart != "" {
				spanName = "open stored part (" + string(storedPart) + ")"
			}
			// Lazy failure attribution: link the resume span back to all API spans
			// that installed/own this result in the session (dagui interprets
			// cause-purpose links as "this resume is the cause of those installs
			// failing").
			// The gathering is a step of its own in the profile, with its
			// lock waits under it.
			stepCtx, step := BeginStep(evalCtx, "lazy.installSpans")
			installCtxs := c.sessionResultInstallSpanContexts(stepCtx, clientMD.SessionID, sharedID)
			// Only the result's first evaluation in the session carries these
			// links, as its anchor; later ones link only the anchor, which dagui
			// follows back to the same spans. Part demand runs many evaluations
			// of a result, and links on each grew the trace by evaluations ×
			// installs. An evaluation finding install spans the anchor doesn't
			// link, or another call than the one it links, carries them all and
			// becomes the anchor.
			// The anchor is marked, so a reader that loads only it knows later
			// evaluations link it rather than the call.
			anchorCtx, anchored := c.sessionLazyAnchorFor(stepCtx, clientMD.SessionID, sharedID, originalSpanCtx, installCtxs)
			step.End(nil)
			links := []trace.Link{{SpanContext: anchorCtx}}
			attrs := []attribute.KeyValue{attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindLazy.String())}
			if !anchored {
				links = lazyResumeLinks(originalSpanCtx, installCtxs)
				attrs = append(attrs, attribute.Bool(telemetryattrs.LazyAnchorAttr, true))
			}
			resumeCtx, resumeSpan := Tracer(evalCtx).Start(
				evalCtx,
				spanName,
				append([]trace.SpanStartOption{
					trace.WithLinks(links...),
					telemetry.Passthrough(),
					trace.WithAttributes(attrs...),
				}, opts...)...,
			)
			if !anchored {
				// Under the result's lazy state's mu: no other evaluation of it is
				// choosing its links meanwhile.
				c.recordSessionLazyAnchor(evalCtx, clientMD.SessionID, sharedID, resumeSpan.SpanContext(), originalSpanCtx, installCtxs)
			}
			callbackCtx := trace.ContextWithSpan(resumeCtx, resumedCallbackSpan{
				Span: resumeSpan,
				sc:   originalSpanCtx,
				tp:   resumeSpan.TracerProvider(),
			})
			callbackCtx = withLazyParentOverride(callbackCtx, resumeSpan.SpanContext().SpanID(), originalSpanCtx.SpanID())
			return callbackCtx, resumeSpan, true
		}
	}
	prev := trace.SpanContextFromContext(evalCtx)
	spanName := profCallClass(resultCall)
	if storedPart != "" {
		spanName = "open stored part (" + string(storedPart) + ")"
	}
	callbackCtx, lazySpan := Tracer(evalCtx).Start(
		evalCtx,
		spanName,
		append([]trace.SpanStartOption{
			telemetry.Passthrough(),
			trace.WithAttributes(attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindLazy.String())),
		}, opts...)...,
	)
	return MarkProfilingSpan(callbackCtx, prev), lazySpan, false
}

// lazySpanCacheState is what a lazy op span reports of its entry when the
// attempt ends: its complete parts, its dependencies and its content digest,
// and its replacement count. The attempt's evaluating session holds the
// entry, so no replacement happens during it.
type lazySpanCacheState struct {
	parts []string
	// partSizes are the raw sizes of parts, index-aligned, on an engine with
	// the remote cache.
	partSizes     []int64
	deps          []uint64
	contentDigest digest.Digest
	replacements  uint64
	// remote records that the entry's value came from a Cloud merge, and
	// mergedAt when that merge committed (0 when unknown).
	remote   bool
	mergedAt int64
	// name is what the entry is called outside this engine, and adoptions the
	// entries that took a run while the attempt ran.
	name      RowName
	adoptions []Adoption
}

// lazySpanCacheState reads the state a lazy op span reports for row once its
// attempt has retired. The parts are the entry's complete parts, as a call
// span reads them (completePartKeys): those its record reports locally
// complete, including outputs the evaluation found absent, which no task
// installs. The read takes the graph lock itself, so it runs before the
// dependencies are read under it.
func (c *Cache) lazySpanCacheState(ctx context.Context, row *sharedResult, frame *ResultCall) lazySpanCacheState {
	var state lazySpanCacheState
	state.parts, state.partSizes = c.spanPartKeysAndSizes(ctx, row)
	if frame != nil {
		state.contentDigest = frame.JoinableContentDigest()
	}
	read := c.readRenamed(ctx, c.readGraph)
	state.name = c.nameLocked(row, map[sharedResultID]bool{})
	// The frame that the name is of. frame, read before the hold, may not be
	// it.
	named := row.loadResultCall()
	state.deps = sortedResultIDs(row.deps)
	state.replacements = row.replacements
	state.remote = row.imported
	state.mergedAt = row.merged.mergedAt()
	read.Unlock()
	c.nameUnbound(ctx, row, &state.name)
	// A name leaves out a V that is the recipe digest of the entry's call,
	// which a call's span gives as its output. A lazy span gives no output.
	if !state.name.Unbound && state.name.Value == "" {
		recipe, err := named.deriveRecipeDigest(c)
		if err != nil {
			slog.WarnContext(ctx, "derive the value of a cache entry", "entry", uint64(row.id), "error", err)
		} else {
			state.name.Value = recipe
		}
	}
	return state
}

// endOTelLazyOp ends the lazy op span begun by beginOTelLazyOp, charging err
// as its status. It names the entry the attempt evaluated and stamps the
// cache state the attempt left it in.
//
// Producer-context re-point only (the resume span): if the callback failed
// only because a prerequisite result's evaluation failed, this result's own
// deferred work never ran — mark the resume span blocked so the UI returns
// the owning API spans to pending instead of marking them caused-failed with
// the cascaded error. The failing prerequisite's own resume span carries the
// real failure and its install-span cause links.
//
// The resume span predates the profiling emission and is part of the UI's
// deferred-work vocabulary, so it keeps its error-origin-stamping role
// (EndWithCause); the non-resume lazy op is pure profiling emission and must
// never stamp (EndProfSpan).
//
// attrs are end attributes the caller already collected; they go on the span
// together with the op's own.
func endOTelLazyOp(span trace.Span, attrs []attribute.KeyValue, isResume bool, sharedID sharedResultID, partial, abandoned bool, storedPart PartKey, cacheState lazySpanCacheState, errPtr *error) {
	if sharedID != 0 {
		deps := make([]string, len(cacheState.deps))
		for i, dep := range cacheState.deps {
			deps[i] = strconv.FormatUint(dep, 10)
		}
		attrs = append(attrs,
			attribute.String(telemetryattrs.CacheResultIDAttr, strconv.FormatUint(uint64(sharedID), 10)),
			attribute.StringSlice(telemetryattrs.CacheDepsAttr, deps),
		)
		if len(cacheState.parts) > 0 {
			attrs = append(attrs, attribute.StringSlice(telemetryattrs.CachePartsAttr, cacheState.parts))
			if sizes := partSizeStrings(cacheState.parts, cacheState.partSizes); sizes != nil {
				attrs = append(attrs, attribute.StringSlice(telemetryattrs.CachePartSizesAttr, sizes))
			}
		}
		attrs = append(attrs, cacheState.name.Attrs()...)
		attrs = append(attrs, AdoptionAttrs(cacheState.adoptions)...)
		if cacheState.contentDigest != "" {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheOutputContentDigestAttr, cacheState.contentDigest.String()))
		}
		if cacheState.replacements != 0 {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheReplacementsAttr, strconv.FormatUint(cacheState.replacements, 10)))
		}
		if cacheState.remote {
			span.SetAttributes(attribute.String(telemetryattrs.CacheValueRemoteAttr, "true"))
			if cacheState.mergedAt != 0 {
				span.SetAttributes(attribute.String(telemetryattrs.CacheValueMergedAtAttr, strconv.FormatInt(cacheState.mergedAt, 10)))
			}
		}
	}
	// An attempt that opened a part this engine saved before ran none of the
	// value's step: the span names the part, as an install names its offer's,
	// so that a reader of cache rows doesn't count it as a computation.
	if storedPart != "" && *errPtr == nil {
		attrs = append(attrs, attribute.Bool(telemetry.CachedAttr, true))
		if key, err := partAddressKey(PersistedPartAddress{Part: storedPart}); err == nil {
			attrs = append(attrs, attribute.String(telemetryattrs.CacheStoredPartAttr, key))
		}
	}
	if isResume && partial {
		attrs = append(attrs, attribute.Bool(telemetryattrs.DagPartialAttr, true))
	}
	// An attempt abandoned by its waiters will be retried. Mark its resume
	// span as blocked so the canceled attempt does not read as a call failure.
	if isResume && abandoned {
		attrs = append(attrs, attribute.Bool(telemetryattrs.DagBlockedAttr, true))
	}
	if isResume && *errPtr != nil && blockedOnPrerequisite(*errPtr, sharedID) {
		attrs = append(attrs, attribute.Bool(telemetryattrs.DagBlockedAttr, true))
	}
	// One call: each SetAttributes that outgrows the span's attribute slice
	// copies the whole slice.
	span.SetAttributes(attrs...)
	// A reselect is not a failure of this attempt: part acquisition observed
	// that its sources changed under it and the evaluation loop tries again
	// at once (evaluateOne, EvaluateParts). The span records what was
	// observed as an event and ends without error status, so the trace does
	// not paint a passing operation red; the retried attempt has its own
	// span, and a real failure still ends with its cause.
	if *errPtr != nil && partCanReselect(*errPtr) {
		span.AddEvent(lazyReselectEvent, trace.WithAttributes(attribute.String(lazyReselectReasonAttr, (*errPtr).Error())))
		var none error
		if isResume {
			telemetry.EndWithCause(span, &none)
		} else {
			EndProfSpan(span, &none)
		}
		return
	}
	if isResume {
		telemetry.EndWithCause(span, errPtr)
	} else {
		EndProfSpan(span, errPtr)
	}
}

// lazyReselectEvent is the event a lazy op span records when its attempt
// ended with a part reselect that the evaluation loop retries.
const lazyReselectEvent = "part reselect"

// lazyReselectReasonAttr carries the reselect's message on that event.
const lazyReselectReasonAttr = "dagger.io/lazy.reselect"
