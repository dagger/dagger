package macexec

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

func TestSimulatorProcessAccounting(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("Perl is required to test the worker sampler")
	}
	wrapper := `
		require $ARGV[0];
		my $baseline = DaggerMacSimulator::parse_sample(
			"9 1 100 0:01.20 Fri Dec 4 05:20:09 2026 /some app/launchd_sim",
			"10 9 200 0:02.20 Fri Dec 4 05:20:09 2026 /some app/test-app"
		);
		my $s = DaggerMacSimulator::new_sampler($baseline);
		DaggerMacSimulator::update($s, DaggerMacSimulator::parse_sample(
			"9 1 100 0:01.32 Fri Dec 4 05:20:09 2026 /some app/launchd_sim",
			"10 9 200 0:02.24 Fri Dec 4 05:20:09 2026 /some app/test-app",
			"11 20 900 0:01.00 Fri Dec 4 05:20:10 2026 /command/launchd_sim",
			"12 11 900 0:20.00 Fri Dec 4 05:20:10 2026 /command/test"
		), 20);
		DaggerMacSimulator::update($s, DaggerMacSimulator::parse_sample(
			"9 1 101 0:01.40 Fri Dec 4 05:20:09 2026 /some app/launchd_sim",
			"13 9 280 0:00.10 Fri Dec 4 05:20:11 2026 /new test",
			"11 1 900 0:10.00 Fri Dec 4 05:20:10 2026 /command/launchd_sim",
			"12 11 900 0:30.00 Fri Dec 4 05:20:10 2026 /command/test"
		), 20);
		print join(" ", $s->{cpu}, $s->{peak_rss}, $s->{samples}), "\n";
	`
	path, err := filepath.Abs("simulator.pl")
	require.NoError(t, err)
	out, err := exec.CommandContext(t.Context(), perl, "-e", wrapper, path).CombinedOutput()
	require.NoError(t, err, string(out))
	got := parseSimulatorUsage(string(out))
	require.Equal(t, &simulatorUsage{cpuUS: 340000, peakRSS: 381 * 1024, samples: 2}, got)
	require.Nil(t, parseSimulatorUsage("0 -5 1"))
	require.Nil(t, parseSimulatorUsage("0 5 0"))
	require.Nil(t, parseSimulatorUsage("0 5 1 extra"))
}

func TestSimulatorUsesDistinctWorkloadMetrics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *command.Result
		want   map[string]int64
	}{
		{"executed", command.NewResultFromExitCode(0), map[string]int64{
			telemetryattrs.MacSimulatorCPUSampled:        1230,
			telemetryattrs.MacSimulatorPeakSumRSSSampled: 1234,
		}},
		{"cached", &command.Result{Status: command.CacheHitResultStatus}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			traces := sdktrace.NewTracerProvider()
			defer traces.Shutdown(context.WithoutCancel(t.Context()))
			ctx, span := traces.Tracer("test").Start(t.Context(), "Mac action")
			defer span.End()
			readings := enginetel.NewWorkloadReadings(time.Second)
			ctx = enginetel.WithWorkloadReadings(ctx, readings)
			md := &command.Metadata{EventTimes: map[string]*command.TimeInterval{
				command.EventExecuteRemotely:       {From: now, To: now.Add(time.Second)},
				command.EventServerWorkerExecution: {From: now, To: now.Add(time.Second)},
			}}
			recordActionMetadata(ctx, md, tc.result, false, &simulatorUsage{cpuUS: 1230, peakRSS: 1234, samples: 2}, nil, command.TimeInterval{})
			metrics, err := readings.Produce(ctx)
			require.NoError(t, err)
			if tc.want == nil {
				require.Empty(t, metrics)
				return
			}
			got := make(map[string]int64)
			for _, scope := range metrics {
				for _, m := range scope.Metrics {
					data := m.Data.(metricdata.Gauge[int64]).DataPoints
					require.Len(t, data, 1)
					got[m.Name] = data[0].Value
				}
			}
			require.Equal(t, tc.want, got)
			verifySimulatorOTLP(t, metrics, tc.want)
		})
	}
}

func verifySimulatorOTLP(t *testing.T, metrics []metricdata.ScopeMetrics, want map[string]int64) {
	t.Helper()
	received := make(chan map[string]int64, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		req := &colmetricspb.ExportMetricsServiceRequest{}
		if err != nil || proto.Unmarshal(data, req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got := make(map[string]int64)
		for _, rm := range req.GetResourceMetrics() {
			for _, scope := range rm.GetScopeMetrics() {
				for _, m := range scope.GetMetrics() {
					for _, point := range m.GetGauge().GetDataPoints() {
						got[m.GetName()] = point.GetAsInt()
					}
				}
			}
		}
		received <- got
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", server.URL+"/v1/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_COMPRESSION", "none")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	exporter, err := enginetel.NewWorkloadExport(ctx, "mac-test")
	require.NoError(t, err)
	defer exporter.Shutdown(ctx)
	require.NoError(t, exporter.MetricExporter().Export(ctx, &metricdata.ResourceMetrics{
		Resource:     exporter.SessionResource("test"),
		ScopeMetrics: metrics,
	}))
	select {
	case got := <-received:
		require.Equal(t, want, got)
	case <-ctx.Done():
		t.Fatal("no OTLP simulator metrics received")
	}
}

func TestBuildbarnSimulatorTelemetry(t *testing.T) {
	addr := os.Getenv("DAGGER_TEST_MAC_LOCAL_REAPI")
	if addr == "" || runtime.GOOS != "darwin" {
		t.Skip("set DAGGER_TEST_MAC_LOCAL_REAPI to a Buildbarn socket on this Mac")
	}
	conn, err := grpc.NewClient("unix:"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	// A disposable process stands in for an external simulator. It is a
	// sibling of the Buildbarn command, not part of that command's tree.
	sleeper, err := os.Executable()
	require.NoError(t, err)
	from, err := os.Open(sleeper)
	require.NoError(t, err)
	defer from.Close()
	service := filepath.Join(t.TempDir(), "launchd_sim")
	to, err := os.OpenFile(service, os.O_CREATE|os.O_WRONLY, 0700)
	require.NoError(t, err)
	_, copyErr := io.Copy(to, from)
	require.NoError(t, to.Close())
	require.NoError(t, copyErr)
	p := exec.CommandContext(t.Context(), service, "-test.run", "^TestSimulatorFixtureProcess$")
	p.Env = append(os.Environ(), "DAGGER_MAC_SIMULATOR_FIXTURE=1")
	require.NoError(t, p.Start())
	defer func() { _ = p.Process.Kill(); _ = p.Wait() }()

	for _, tc := range []struct {
		mode actionMode
		fail bool
	}{{actionBatch, false}, {actionMeasured, false}, {actionMeasured, true}, {actionPrivate, false}, {actionPrivate, true}} {
		traceRecorder := tracetest.NewSpanRecorder()
		traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(traceRecorder))
		t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.WithoutCancel(t.Context()))) })
		ctx, span := traces.Tracer("test").Start(t.Context(), "DagQL call")
		defer span.End()
		reader := sdkmetric.NewManualReader()
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { require.NoError(t, meters.Shutdown(context.WithoutCancel(t.Context()))) })
		ctx = telemetry.WithMeterProvider(ctx, meters)
		input, err := PrepareWorkspace(ctx, t.TempDir())
		require.NoError(t, err)
		defer input.Close()
		action := Action{Args: []string{"/bin/sleep", "1"}, Workdir: ".", SkipCache: true}
		if tc.fail {
			action.Args = []string{"/bin/sh", "-c", "/bin/sleep 1; exit 7"}
		}
		err = execute(ctx, conn, action, "test", nil, "", input, t.TempDir(), tc.mode)
		if tc.fail {
			require.ErrorContains(t, err, "exited 7")
		} else {
			require.NoError(t, err)
		}
		var metrics metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &metrics))
		got := make(map[string]int64)
		for _, scope := range metrics.ScopeMetrics {
			for _, m := range scope.Metrics {
				points := m.Data.(metricdata.Gauge[int64]).DataPoints
				require.Len(t, points, 1)
				got[m.Name] = points[0].Value
			}
		}
		if tc.mode != actionBatch {
			require.Contains(t, got, telemetryattrs.MacSimulatorCPUSampled)
			require.Positive(t, got[telemetryattrs.MacSimulatorPeakSumRSSSampled])
		} else {
			require.NotContains(t, got, telemetryattrs.MacSimulatorCPUSampled)
			require.NotContains(t, got, telemetryattrs.MacSimulatorPeakSumRSSSampled)
		}
	}
}

func TestSimulatorFixtureProcess(t *testing.T) {
	if os.Getenv("DAGGER_MAC_SIMULATOR_FIXTURE") != "1" {
		return
	}
	time.Sleep(15 * time.Second)
}
