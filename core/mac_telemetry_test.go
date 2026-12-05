//go:build linux

package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestMacActionOriginIsTraceAndSessionScoped(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "one", ClientID: "test"})
	srv, err := dagql.NewServer(ctx, &Query{})
	require.NoError(t, err)
	dagql.Fields[*Directory]{}.Install(srv)
	actionFrame := &dagql.ResultCall{
		Field: "__macContainerAction",
		Type:  &dagql.ResultCallType{NamedType: "Directory"},
	}
	action, err := dagql.NewObjectResultForCall(&Directory{}, srv, actionFrame)
	require.NoError(t, err)
	publicFrame := &dagql.ResultCall{
		Field: "withExec",
		Type:  &dagql.ResultCallType{NamedType: "MacContainer"},
	}
	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = provider.Shutdown(t.Context()) })
	tracer := provider.Tracer("test")
	first, public := tracer.Start(ctx, "withExec")
	digest, err := publicFrame.RecipeDigest(ctx)
	require.NoError(t, err)
	recordMacActionTelemetry(first, action, digest.String(), public.SpanContext())
	evaluation, hidden := tracer.Start(first, "__macContainerAction")
	got := withMacActionTelemetry(dagql.ContextWithCall(evaluation, actionFrame))
	require.Equal(t, public.SpanContext(), macexec.PublicCallSpan(got))

	// A module may construct withExec on its own client, while the main
	// caller evaluates its returned result through a separate client.
	evaluation = engine.ContextWithClientMetadata(evaluation, &engine.ClientMetadata{SessionID: "one", ClientID: "outside-module"})
	got = withMacActionTelemetry(dagql.ContextWithCall(evaluation, actionFrame))
	require.Equal(t, public.SpanContext(), macexec.PublicCallSpan(got))
	hidden.End()
	public.End()

	second, anotherPublic := tracer.Start(ctx, "another invocation")
	got = withMacActionTelemetry(dagql.ContextWithCall(second, actionFrame))
	require.False(t, macexec.PublicCallSpan(got).IsValid())
	recordMacActionTelemetry(second, action, digest.String(), anotherPublic.SpanContext())
	got = withMacActionTelemetry(dagql.ContextWithCall(second, actionFrame))
	require.Equal(t, anotherPublic.SpanContext(), macexec.PublicCallSpan(got))
	anotherPublic.End()

	third := engine.ContextWithClientMetadata(first, &engine.ClientMetadata{SessionID: "other", ClientID: "test"})
	got = withMacActionTelemetry(dagql.ContextWithCall(third, actionFrame))
	require.False(t, macexec.PublicCallSpan(got).IsValid())
}
