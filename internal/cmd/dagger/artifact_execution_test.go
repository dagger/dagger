package daggercmd

import (
	"context"
	"strings"
	"testing"

	"github.com/dagger/dagger/core/dagaddress"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestArtifactFailureOutputUsesCurrentExecution(t *testing.T) {
	recorder := new(sessionTitleLogRecorder)
	logger := sdklog.NewLoggerProvider(sdklog.WithProcessor(recorder))
	tracer := sdktrace.NewTracerProvider()
	t.Cleanup(func() { require.NoError(t, logger.Shutdown(context.Background())) })
	t.Cleanup(func() { require.NoError(t, tracer.Shutdown(context.Background())) })
	failure := &artifactExecutionError{Message: "exit code: 3", Values: []struct{ Name, Value string }{
		{"stderr", `"boom\n"`},
		{"stdout", `"before failure\n"`},
	}}
	// A cached failure must report its output again on the new execution span.
	for range 2 {
		ctx, span := tracer.Tracer("test").Start(t.Context(), "generator")
		ctx = telemetry.WithLoggerProvider(ctx, logger)
		before := len(recorder.records)
		reportArtifactFailureOutput(ctx, failure)
		span.End()
		var output strings.Builder
		for _, record := range recorder.records[before:] {
			require.Equal(t, span.SpanContext().SpanID(), record.SpanID())
			output.WriteString(record.Body().AsString())
		}
		require.Contains(t, output.String(), "boom")
		require.Contains(t, output.String(), "before failure")
	}
}

func TestSharedArtifactFiltersKeepAbsenceSeparate(t *testing.T) {
	first, err := dagaddress.Parse("dag://?row=top&row=bottom&!cell&cell=left")
	require.NoError(t, err)
	second, err := dagaddress.Parse("dag://?cell=left&!cell&row=bottom&row=top")
	require.NoError(t, err)
	shared, err := sharedArtifactFilters([]*dagaddress.Address{first, second})
	require.NoError(t, err)
	require.Equal(t, first.Query, shared.Query)
	third, err := dagaddress.Parse("dag://?row=top&row=bottom&cell&cell=left")
	require.NoError(t, err)
	_, err = sharedArtifactFilters([]*dagaddress.Address{first, third})
	require.Error(t, err)
}

func TestMultipleMatrixFilters(t *testing.T) {
	addresses, err := parseArtifactAddresses([]string{"dag://#Project.lint&suite=go", "dag://#Project.test&suite=go"})
	require.NoError(t, err)
	require.Equal(t, []string{"dag://#Project.lint", "dag://#Project.test"}, artifactPaths(addresses))
	shared, err := sharedArtifactFilters(addresses)
	require.NoError(t, err)
	require.Empty(t, shared.Matrix)
	require.Equal(t, addresses[0].Query, shared.Query)
	addresses[1].Query[0].Key = "js"
	_, err = sharedArtifactFilters(addresses)
	require.Error(t, err)
}
