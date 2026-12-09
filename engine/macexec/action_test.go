package macexec

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	telemetry "github.com/dagger/otel-go"
	"github.com/pkg/xattr"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type leaseTraceClient struct {
	mac.MachinesClient
	parent trace.SpanContext
}

func (c *leaseTraceClient) Lease(ctx context.Context, _ ...grpc.CallOption) (mac.Machines_LeaseClient, error) {
	c.parent = trace.SpanContextFromContext(ctx)
	return nil, errors.New("stop after opening lease")
}

func TestAcquireLeasePropagatesCallerSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() { require.NoError(t, traces.Shutdown(t.Context())) }()
	ctx, caller := traces.Tracer("test").Start(t.Context(), "caller")
	defer caller.End()
	client := &leaseTraceClient{}

	_, _, err := acquireLease(ctx, client, &mac.LeaseRequest{})
	require.ErrorContains(t, err, "stop after opening lease")
	require.Equal(t, caller.SpanContext(), client.parent)
	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, "Acquire Mac worker", spans[0].Name())
	require.Equal(t, caller.SpanContext(), spans[0].Parent())
}

func TestDeclaredOutputs(t *testing.T) {
	for _, out := range [][]string{{"../escape"}, {"a", "a/b"}, {"x", "x"}, {"."}, {"/tmp/file"}} {
		require.Error(t, (Action{Args: []string{"true"}, Workdir: ".", Outputs: out}).Validate())
	}
	require.NoError(t, (Action{Args: []string{"true"}, Workdir: "[src]", Outputs: []string{"file*"}}).Validate())
	require.Error(t, (Action{Args: []string{"true", "a\u0000b"}, Workdir: "."}).Validate())
}

func TestMacCommandTimeout(t *testing.T) {
	addr := os.Getenv("DAGGER_TEST_MAC_REAPI")
	if addr == "" {
		t.Skip("set DAGGER_TEST_MAC_REAPI to a private Buildbarn socket with state test")
	}
	conn, err := grpc.NewClient("unix:"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	input, err := PrepareWorkspace(t.Context(), t.TempDir())
	require.NoError(t, err)
	defer input.Close()
	markers := t.TempDir()
	started := filepath.Join(markers, "started")
	completed := filepath.Join(markers, "completed")
	action := Action{
		Args:    []string{"/bin/sh", "-ec", `/usr/bin/touch "$1"; /bin/sleep 3; /usr/bin/touch "$2"`, "mac", started, completed},
		Workdir: ".", TimeoutSeconds: 1, SkipCache: true,
	}
	err = execute(t.Context(), conn, action, "test", nil, "", input, t.TempDir(), actionBatch)
	require.ErrorContains(t, err, "Timeout")
	require.FileExists(t, started)
	time.Sleep(3 * time.Second)
	require.NoFileExists(t, completed)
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
	inputPath := filepath.Join(src, "src", "input")
	require.NoError(t, os.WriteFile(inputPath, []byte(input), 0640))
	wantTime := time.Unix(978307200, 0)
	require.NoError(t, os.Chtimes(inputPath, wantTime, wantTime))
	require.NoError(t, os.Link(inputPath, filepath.Join(src, "src", "shared")))
	require.NoError(t, os.WriteFile(filepath.Join(src, "src", "omitted"), nil, 0600))
	attr := "com.dagger.test"
	if runtime.GOOS == "linux" {
		attr = "user." + attr
	}
	require.NoError(t, xattr.Set(inputPath, attr, []byte("metadata")))
	a := Action{Args: []string{"/bin/sh", "-ec", `
		test "$(stat -f %Lp input)" = 640
		test "$(stat -f %m input)" = 978307200
		test input -ef shared
		test "$(xattr -p com.dagger.test input)" = metadata
		mkdir -p bundle/empty
		cp -p input bundle/tool
		chmod 0710 bundle/tool
		chmod 0750 bundle
		ln bundle/tool hardlink
		ln -s tool bundle/link
		touch -t 200101010000 bundle
		ln -s nonexistent direct-link
		rm omitted
		uname -s
	`}, Workdir: "src", Outputs: []string{"bundle", "hardlink", "direct-link", "omitted"}, Env: map[string]string{"PATH": "/usr/bin:/bin", "TZ": "UTC"}}
	packed, err := PrepareWorkspace(ctx, src)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, packed.Close()) })
	for attempt := range 2 {
		reader := sdkmetric.NewManualReader()
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		ctx := telemetry.WithMeterProvider(ctx, meters)
		start := len(recorder.Ended())
		dest := t.TempDir()
		require.NoError(t, execute(ctx, conn, a, "test", nil, "", packed, dest, actionBatch))
		stdout, err := os.ReadFile(filepath.Join(dest, "stdout"))
		require.NoError(t, err)
		require.Equal(t, "Darwin\n", string(stdout))
		contents := t.TempDir()
		archive, size, err := openOutputArchive(filepath.Join(dest, outputArchive))
		require.NoError(t, err)
		_, _, err = readWorkspaceOutputs(ctx, archive, size, contents, a.WorkspaceOutputPaths())
		require.NoError(t, err)
		require.NoError(t, archive.Close())
		root := filepath.Join(contents, "src", "bundle")
		link, err := os.Readlink(filepath.Join(root, "link"))
		require.NoError(t, err)
		require.Equal(t, "tool", link)
		b, err := os.ReadFile(filepath.Join(root, "tool"))
		require.NoError(t, err)
		require.Equal(t, input, string(b))
		st, err := os.Stat(filepath.Join(root, "tool"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0710), st.Mode().Perm())
		require.Equal(t, wantTime.Unix(), st.ModTime().Unix())
		bundle, err := os.Stat(root)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0750), bundle.Mode().Perm())
		require.Equal(t, wantTime.Unix(), bundle.ModTime().Unix())
		hardlink, err := os.Stat(filepath.Join(filepath.Dir(root), "hardlink"))
		require.NoError(t, err)
		require.True(t, os.SameFile(st, hardlink))
		gotAttr, err := xattr.Get(filepath.Join(root, "tool"), attr)
		require.NoError(t, err)
		require.Equal(t, "metadata", string(gotAttr))
		directLink, err := os.Readlink(filepath.Join(filepath.Dir(root), "direct-link"))
		require.NoError(t, err)
		require.Equal(t, "nonexistent", directLink)
		_, err = os.Lstat(filepath.Join(filepath.Dir(root), "omitted"))
		require.ErrorIs(t, err, os.ErrNotExist)
		require.DirExists(t, filepath.Join(root, "empty"))
		spans := make(map[string]sdktrace.ReadOnlySpan)
		for _, span := range recorder.Ended()[start:] {
			spans[span.Name()] = span
		}
		require.Contains(t, spans, "Hash Mac inputs")
		require.Contains(t, spans, "Check Mac action cache")
		require.Contains(t, spans, "Download Mac outputs")
		require.Contains(t, spans, "Run on Mac worker")
		actionAttrs := attribute.NewSet(spans["Run on Mac worker"].Attributes()...)
		cached, ok := actionAttrs.Value("dagger.io/mac.reapi.cache_hit")
		require.True(t, ok)
		require.Equal(t, attempt == 1, cached.AsBool())
		var metrics metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &metrics))
		require.NoError(t, meters.Shutdown(ctx))
		if attempt == 1 {
			require.NotContains(t, spans, "exec.run")
			require.NotContains(t, spans, "Run Mac command")
			require.Empty(t, metrics.ScopeMetrics)
			continue
		}
		require.Contains(t, spans, "Upload Mac inputs")
		require.Contains(t, spans, "exec.run")
		require.Contains(t, spans, "Run Mac command")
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
