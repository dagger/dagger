package server

import (
	"context"
	"errors"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRecordedModuleFailureReportsOnce(t *testing.T) {
	for _, mode := range []core.ModuleLoadMode{core.ModuleLoadBestEffort, core.ModuleLoadRepairing} {
		t.Run(map[core.ModuleLoadMode]string{core.ModuleLoadBestEffort: "check", core.ModuleLoadRepairing: "generate"}[mode], func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })

			ctx, parent := provider.Tracer("test").Start(context.Background(), "command")
			defer parent.End()
			mod := pendingModule{Name: "broken", WorkspaceDir: "modules/broken"}
			loadErr := errors.New("compiler failed")
			client := &clientRuntime{pendingModules: []pendingModule{mod}}
			client.modulesMu.Lock()
			client.recordFailedModule(mod, loadErr)
			client.modulesMu.Unlock()
			require.Empty(t, recorder.Ended())

			// Each load lists the failure, and only the first reports it.
			srv := &Server{}
			for range 2 {
				failures, err := srv.ensureModulesLoadedMode(ctx, client, nil, mode)
				require.NoError(t, err)
				require.Len(t, failures, 1)
				require.Equal(t, "broken", failures[0].Name)
				require.Len(t, recorder.Ended(), 1)
			}
			span := recorder.Ended()[0]
			require.Equal(t, "broken", span.Name())
			require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
			require.Equal(t, codes.Error, span.Status().Code)
			reported := false
			for _, attr := range span.Attributes() {
				if string(attr.Key) == telemetryattrs.GenerateSkippedAttr {
					reported = attr.Value.AsBool()
				}
			}
			require.True(t, reported)
		})
	}
}
