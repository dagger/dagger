package schema

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestMacContainerStdoutAttributesLazyExecFailure(t *testing.T) {
	const resumeName = "resume __macContainerAction"
	for _, field := range []string{"withExec", "withSystemExec"} {
		t.Run(field, func(t *testing.T) {
			env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
			ctx, _, srv := env.open(t)
			installMacSyncTestWorkspace(srv)

			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			ctx, rootSpan := provider.Tracer("test").Start(ctx, "request")
			defer rootSpan.End()

			var base, executed dagql.ObjectResult[*core.MacContainer]
			require.NoError(t, srv.Select(dagql.WithNonInternalTelemetry(ctx), srv.Root(), &base, dagql.Selector{Field: "mac"}))
			require.NoError(t, srv.Select(dagql.WithNonInternalTelemetry(ctx), base, &executed, dagql.Selector{
				Field: field,
				Args:  []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}},
			}))
			require.True(t, dagql.HasPendingLazyEvaluation(executed.Self().LastAction))
			for _, span := range recorder.Started() {
				require.NotEqual(t, resumeName, span.Name())
			}

			var stdout dagql.String
			err := srv.Select(dagql.WithNonInternalTelemetry(ctx), executed, &stdout, dagql.Selector{Field: "stdout"})
			require.ErrorContains(t, err, "Mac VMs require an attached client")

			var producer, consumer trace.SpanID
			var resumes []sdktrace.ReadOnlySpan
			parents := map[trace.SpanID]trace.SpanID{}
			for _, span := range recorder.Ended() {
				id := span.SpanContext().SpanID()
				parents[id] = span.Parent().SpanID()
				attrs := attribute.NewSet(span.Attributes()...)
				switch {
				case span.Name() == resumeName:
					resumes = append(resumes, span)
				case attrs.HasValue(telemetry.DagCallAttr):
					// Profiling spans have the same names as the public calls.
					switch span.Name() {
					case "MacContainer." + field:
						producer = id
					case "MacContainer.stdout":
						consumer = id
					}
				}
			}
			require.True(t, producer.IsValid())
			require.True(t, consumer.IsValid())
			require.Len(t, resumes, 1)
			resume := resumes[0]
			require.Equal(t, codes.Error, resume.Status().Code)

			var ancestors, causes []trace.SpanID
			for id := resume.Parent().SpanID(); id.IsValid(); id = parents[id] {
				ancestors = append(ancestors, id)
			}
			for _, link := range resume.Links() {
				attrs := attribute.NewSet(link.Attributes...)
				if purpose, ok := attrs.Value(telemetry.LinkPurposeAttr); ok && purpose.AsString() == telemetry.LinkPurposeCause {
					causes = append(causes, link.SpanContext.SpanID())
				}
			}
			require.Contains(t, ancestors, consumer, "stdout triggered evaluation")
			require.Contains(t, causes, producer, "the public exec defined the work")
		})
	}
}
