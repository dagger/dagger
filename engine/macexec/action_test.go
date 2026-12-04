package macexec

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestDeclaredOutputs(t *testing.T) {
	for _, out := range [][]string{{"../escape"}, {"a", "a/b"}, {"x", "x"}, {"."}, {"/tmp/file"}} {
		require.Error(t, (Action{Args: []string{"true"}, Workdir: ".", Outputs: out}).Validate())
	}
	require.NoError(t, (Action{Args: []string{"true"}, Workdir: "[src]", Outputs: []string{"file*"}}).Validate())
	require.Error(t, (Action{Args: []string{"true", "a\u0000b"}, Workdir: "."}).Validate())
}

func TestBuildbarn(t *testing.T) {
	addr := os.Getenv("DAGGER_TEST_MAC_REAPI")
	if addr == "" {
		t.Skip("set DAGGER_TEST_MAC_REAPI to a private Buildbarn socket with state test")
	}
	conn, err := grpc.NewClient("unix:"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer traces.Shutdown(t.Context())
	ctx, parent := traces.Tracer("test").Start(t.Context(), "DagQL call")
	defer parent.End()
	ctx = WithCallDigest(ctx, "test-action")
	src := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "src"), 0755))
	input := "arm build " + rand.Text() + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(src, "src", "input"), []byte(input), 0644))
	a := Action{Args: []string{"/bin/sh", "-ec", `mkdir -p bundle/empty; cat input > bundle/tool; chmod +x bundle/tool; ln -s tool bundle/link; uname -s`}, Workdir: "src", Outputs: []string{"bundle"}, Env: map[string]string{"PATH": "/usr/bin:/bin"}}
	for attempt := range 2 {
		reader := sdkmetric.NewManualReader()
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		ctx := telemetry.WithMeterProvider(ctx, meters)
		start := len(recorder.Ended())
		dest := t.TempDir()
		require.NoError(t, execute(ctx, conn, a, "test", nil, src, dest))
		stdout, err := os.ReadFile(filepath.Join(dest, "stdout"))
		require.NoError(t, err)
		require.Equal(t, "Darwin\n", string(stdout))
		root := filepath.Join(dest, "outputs", "src", "bundle")
		link, err := os.Readlink(filepath.Join(root, "link"))
		require.NoError(t, err)
		require.Equal(t, "tool", link)
		b, err := os.ReadFile(filepath.Join(root, "tool"))
		require.NoError(t, err)
		require.Equal(t, input, string(b))
		st, err := os.Stat(filepath.Join(root, "tool"))
		require.NoError(t, err)
		require.NotZero(t, st.Mode()&0111)
		require.DirExists(t, filepath.Join(root, "empty"))
		spans := make(map[string]sdktrace.ReadOnlySpan)
		for _, span := range recorder.Ended()[start:] {
			spans[span.Name()] = span
		}
		require.Contains(t, spans, "Hash Mac inputs")
		require.Contains(t, spans, "Check Mac action cache")
		require.Contains(t, spans, "Download Mac outputs")
		require.Contains(t, spans, "Mac action")
		actionAttrs := attribute.NewSet(spans["Mac action"].Attributes()...)
		cached, ok := actionAttrs.Value("dagger.io/mac.reapi.cache_hit")
		require.True(t, ok)
		require.Equal(t, attempt == 1, cached.AsBool())
		var metrics metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &metrics))
		require.NoError(t, meters.Shutdown(ctx))
		if attempt == 1 {
			require.NotContains(t, spans, "exec.run")
			require.NotContains(t, spans, "Mac command execution")
			require.Empty(t, metrics.ScopeMetrics)
			continue
		}
		require.Contains(t, spans, "Upload Mac inputs")
		require.Contains(t, spans, "exec.run")
		require.Contains(t, spans, "Mac command execution")
		values := map[string]int64{}
		for _, scope := range metrics.ScopeMetrics {
			for _, m := range scope.Metrics {
				points := m.Data.(metricdata.Gauge[int64]).DataPoints
				require.Len(t, points, 1)
				point := points[0]
				spanID, ok := point.Attributes.Value(telemetry.MetricsSpanIDAttr)
				require.True(t, ok)
				require.Equal(t, spans["exec.run"].SpanContext().SpanID().String(), spanID.AsString())
				digest, ok := point.Attributes.Value(telemetry.DagDigestAttr)
				require.True(t, ok)
				require.Equal(t, "test-action", digest.AsString())
				values[m.Name] = point.Value
			}
		}
		require.Greater(t, values[telemetry.CPUStatUsage], int64(0))
		require.Equal(t, values[telemetry.CPUStatUser]+values[telemetry.CPUStatSystem], values[telemetry.CPUStatUsage])
		require.Greater(t, values[telemetry.MemoryPeakBytes], int64(0))
		t.Logf("Buildbarn CPU time %d µs, max RSS %d bytes", values[telemetry.CPUStatUsage], values[telemetry.MemoryPeakBytes])
	}
}
