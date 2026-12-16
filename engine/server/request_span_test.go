package server

import (
	"context"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/engine"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

// A query's request span is the parent of the checks the query runs, and a
// check whose parents don't lead to the command is left out of the report. So
// the request span takes the protected lane, which the bounded queue's
// overflow can't reach. Other passthrough spans, far more numerous, stay in the
// bounded queue.
func TestQueryRequestSpanTakesTheProtectedLane(t *testing.T) {
	t.Parallel()
	exported := tracetest.NewInMemoryExporter()
	protected := enginetel.NewProtectedSpanProcessor(exported)
	ordinary := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(protected),
		sdktrace.WithSpanProcessor(enginetel.WithoutProtectedSpans(ordinary)),
	)
	t.Cleanup(func() { require.NoError(t, protected.Shutdown(context.Background())) })

	tracer := tp.Tracer("test")
	_, request := tracer.Start(t.Context(), "POST /query",
		trace.WithAttributes(queryRequestSpanAttrs(t.Context(), &engine.ClientMetadata{})...))
	request.End()
	_, publish := tracer.Start(t.Context(), "dagql.publishResult",
		trace.WithAttributes(attribute.Bool(telemetry.UIPassthroughAttr, true)))
	publish.End()
	require.NoError(t, protected.ForceFlush(t.Context()))

	spans := exported.GetSpans()
	require.NotEmpty(t, spans)
	for _, span := range spans {
		require.Equal(t, "POST /query", span.Name)
	}
	require.Len(t, ordinary.Ended(), 1)
	require.Equal(t, "dagql.publishResult", ordinary.Ended()[0].Name())
}
