//go:build linux

package core

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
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

func TestCachedMacActionFailureReport(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "one", ClientID: "test"})
	srv, err := dagql.NewServer(ctx, &Query{})
	require.NoError(t, err)
	ctx = dagql.ContextWithServer(ctx, srv)
	srv.Around(AroundFunc)
	dagql.Fields[*Directory]{}.Install(srv)
	dagql.Fields[*Query]{
		dagql.FuncWithDynamicInputs("__macAction", RunCachedMacAction, ValidateMacActionInput).IsPersistable().PassthroughTelemetry(),
	}.Install(srv)

	db := dagui.NewDB()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(db))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	tracer := provider.Tracer("test")
	ctx, root := tracer.Start(ctx, "dagger check")
	ctx, check := tracer.Start(ctx, "mac-check", trace.WithAttributes(attribute.String(telemetry.CheckNameAttr, "mac-check")))
	state := &resolvedMacState{lease: &mac.LeaseRequest{PrivateMachine: true}}
	_, err = selectMacAction(ctx, dagql.ObjectResult[*Directory]{}, nil, state, MacActionSpec{
		Action:         macexec.Action{Args: []string{"private-recipe-value"}},
		PrivateMachine: true,
	})
	const cause = "cached Mac action requires the matching workspace contents"
	require.ErrorContains(t, err, cause)
	telemetry.EndWithCause(check, &err)
	telemetry.EndWithCause(root, &err)
	db.SetPrimarySpan(dagui.SpanID{SpanID: root.SpanContext().SpanID()})

	for _, display := range []struct {
		name   string
		render func(*bytes.Buffer) error
	}{
		{"plain report", func(out *bytes.Buffer) error {
			return idtui.NewReportSession(db).Render(out, idtui.ReportRenderOpts{})
		}},
		{"terminal report", func(out *bytes.Buffer) error {
			return idtui.NewWithDB(io.Discard, db).FinalRender(out)
		}},
	} {
		t.Run(display.name, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, display.render(&out))
			require.Contains(t, out.String(), "MacContainer.withExec")
			require.Contains(t, out.String(), cause)
			require.NotContains(t, out.String(), "private-recipe-value")
			require.NotContains(t, out.String(), "__macAction")
		})
	}
}
