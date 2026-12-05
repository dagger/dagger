package core

import (
	"context"
	"sync"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"go.opentelemetry.io/otel/trace"
)

// MacContainer.withExec constructs a lazy Directory through internal fields.
// Keep presentation metadata in the session so it does not affect the result's
// identity or survive a reuse of the lazy recipe in a different trace.
const macActionTelemetryHandle dagql.SessionResourceHandle = "mac-action-telemetry"

type macActionTelemetryKey struct {
	trace  trace.TraceID
	action string
}

type macActionTelemetryOrigin struct {
	span   trace.SpanContext
	digest string
}

var macActionTelemetryBind sync.Mutex

func macActionTelemetry(ctx context.Context, create bool) *sync.Map {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil
	}
	if create {
		macActionTelemetryBind.Lock()
		defer macActionTelemetryBind.Unlock()
	}
	existing, err := cache.ResolveSessionResource(ctx, md.SessionID, md.ClientID, macActionTelemetryHandle)
	if err == nil {
		origins, _ := existing.(*sync.Map)
		return origins
	}
	if !create {
		return nil
	}
	origins := &sync.Map{}
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, macActionTelemetryHandle, origins); err != nil {
		return nil
	}
	return origins
}

func recordMacActionTelemetry(ctx context.Context, action dagql.ObjectResult[*Directory], digest string, span trace.SpanContext) {
	if action.Self() == nil || digest == "" || !span.IsValid() {
		return
	}
	actionDigest, err := action.RecipeDigest(ctx)
	if err != nil {
		return
	}
	if origins := macActionTelemetry(ctx, true); origins != nil {
		origins.Store(macActionTelemetryKey{trace: span.TraceID(), action: actionDigest.String()}, macActionTelemetryOrigin{
			span: span, digest: digest,
		})
	}
}

func withMacActionTelemetry(ctx context.Context) context.Context {
	action := dagql.CurrentCall(ctx)
	traceID := trace.SpanContextFromContext(ctx).TraceID()
	if action == nil || !traceID.IsValid() {
		return ctx
	}
	digest, err := action.RecipeDigest(ctx)
	if err != nil {
		return ctx
	}
	if origins := macActionTelemetry(ctx, false); origins != nil {
		if stored, ok := origins.Load(macActionTelemetryKey{trace: traceID, action: digest.String()}); ok {
			origin := stored.(macActionTelemetryOrigin)
			return macexec.WithPublicCallOrigin(ctx, origin.digest, origin.span)
		}
	}
	return ctx
}
