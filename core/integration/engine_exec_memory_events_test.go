package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"dagger.io/dagger/core"

	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	colltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// An exec's exec.run span in the workload export says how many processes of
// the exec an OOM killer killed (dagger.io/execution.memory.oom_kill), and how
// many times a cgroup inside the exec went over its own limit
// (dagger.io/execution.memory.oom). A kill from outside the exec raises only
// the first. A kill the exec didn't notice raises it too: an exec that exited
// 0 shows it, though it has no error. And the engine keeps serving after a
// kill.
//
// The kill from outside the exec comes from a memory limit on the cgroup that
// holds the cgroups of all the dev engine's execs (/exec), which sits above
// the exec. That is a stand-in for the machine running out of memory: the
// exec's counts can't tell the limit of a cgroup above it from the machine's
// memory, so the test doesn't cover a global OOM.
func (EngineSuite) TestExecMemoryEventsInWorkloadExport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	sink := newWorkloadSpanSink(t, ctx)
	const otlpPort = 4318
	otlpService := core.NewQuery(c).Host().Service([]core.PortForward{{
		Backend:  sink.port,
		Frontend: otlpPort,
	}})
	_, err := otlpService.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = otlpService.Stop(context.WithoutCancel(ctx)) })

	// The engine exports its workload to the sink. Once it listens, the
	// cgroup of its execs gets a limit of 512 MiB, and the wrapper writes the
	// limit it set, or why it could not, to a volume that the test reads. The
	// exec that goes past the limit holds 1 GiB, so a limit that did not apply
	// would end the test with an exec that exited 0, not with a machine out of
	// memory.
	diag := core.NewQuery(c).CacheVolume("limited-engine-" + rand.Text())
	devEngineSvc := devEngineContainerAsService(devEngineContainer(c,
		engineWithConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg config.Config) config.Config {
			cfg.Telemetry.WorkloadExport = true
			return cfg
		}),
		func(ctr *core.Container) *core.Container {
			return ctr.
				WithServiceBinding("otel", otlpService).
				WithMountedCache("/diag", diag).
				WithEnvVariable("TEST_OTLP_ENDPOINT", fmt.Sprintf("http://otel:%d", otlpPort)).
				WithEntrypoint([]string{"sh", "-c", `
# The outer engine injects a per-client telemetry proxy. Select our standard
# OTLP receiver at startup.
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="$TEST_OTLP_ENDPOINT/v1/traces"
export OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="$TEST_OTLP_ENDPOINT/v1/metrics"
export OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=http/protobuf
/usr/local/bin/dagger-entrypoint.sh "$@" &
engine=$!
trap 'kill -TERM $engine' TERM INT
# Port 1234 (0x04D2) in the listen state (0A). By then the engine's entrypoint
# has made /sys/fs/cgroup the container's own cgroup, and the engine runs in
# its /engine, apart from /exec, where the cgroups of its execs go.
until grep -qE ':04D2 [0-9A-F]+:0000 0A' /proc/net/tcp /proc/net/tcp6; do
	kill -0 $engine || { echo "the engine exited" > /diag/error; exit 1; }
	sleep 0.2
done
mkdir -p /sys/fs/cgroup/exec 2> /diag/error &&
	echo 536870912 > /sys/fs/cgroup/exec/memory.max 2>> /diag/error || exit 1
cat /sys/fs/cgroup/exec/memory.max > /diag/limit
wait $engine
wait $engine
`, "limited-engine"})
		}))
	_, err = devEngineSvc.Start(ctx)
	require.NoError(t, err)
	readDiag := func(name string) string {
		// A new env value each time, or the outer engine would answer from cache.
		out, _ := core.NewQuery(c).Container().From(alpineImage).
			WithMountedCache("/diag", diag).
			WithEnvVariable("NOW", time.Now().String()).
			WithExec([]string{"sh", "-c", "cat /diag/" + name + " 2>&1 || :"}).
			Stdout(ctx)
		return strings.TrimSpace(out)
	}
	require.Eventually(t, func() bool { return readDiag("limit") == "536870912" }, 90*time.Second, 2*time.Second,
		"the memory limit of the execs' cgroup was not set: %s", readDiag("error"))

	// run connects a client to the dev engine, runs one withExec in it, and
	// returns the client's exit code and stderr.
	run := func(script string, insecure bool) (int, string) {
		t.Helper()
		query := fmt.Sprintf(`{container{from(address:%q){withExec(args:["sh","-c",%q],insecureRootCapabilities:%v){sync}}}}`,
			alpineImage, script, insecure)
		client := engineClientContainer(ctx, t, c, devEngineSvc).
			WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
				Stdin:                 query,
				DisableDaggerInDagger: true,
				Expect:                core.ReturnTypeAny,
			})
		code, err := client.ExitCode(ctx)
		require.NoError(t, err)
		stderr, err := client.Stderr(ctx)
		require.NoError(t, err)
		return code, stderr
	}

	// Exec A is killed from outside: it holds more than the limit lets it.
	code, stderr := run(`head -c 1073741824 /dev/zero | tail`, false)
	require.NotZero(t, code, "an exec past the container's limit must fail: %s", stderr)
	require.Contains(t, stderr, "out of memory")
	outside := sink.waitForExecRun(t, ctx, func(r exportedExecRun) bool {
		return r.failed && r.oomKill >= 1 && r.hasOOM && r.oom == 0
	})
	// The kill is also a reading of that exec, which reaches the export without
	// its span. A reading names the exec by its trace and its span.
	require.NotEmpty(t, outside.trace)
	require.NotEmpty(t, outside.span)
	killReading := sink.waitForReading(t, ctx, "dagger.io/metrics.memory.oom_kill", outside.trace, outside.span, 1)
	require.Equal(t, "1", killReading.unit)
	limitReading := sink.waitForReading(t, ctx, "dagger.io/metrics.memory.oom", outside.trace, outside.span, 0)
	require.Equal(t, "1", limitReading.unit)
	require.Zero(t, limitReading.value, "a kill from outside the exec raises no limit hit")

	// The engine keeps serving, and an exec that had no kill says so with
	// zeros: 0 is a reading.
	code, stderr = run(`echo serving`, false)
	require.Zero(t, code, "the engine must serve after a kill: %s", stderr)
	quiet := sink.waitForExecRun(t, ctx, func(r exportedExecRun) bool {
		return !r.failed && r.hasOOMKill && r.oomKill == 0 && r.hasOOM && r.oom == 0
	})
	require.NotEmpty(t, outside.engineInstance)
	require.Equal(t, outside.engineInstance, quiet.engineInstance, "the engine must not have restarted")

	// Exec B is killed by a limit inside it: both counts rise. A cgroup with
	// children can't hold processes, so the exec's own processes move to a
	// sibling first, as TestExecOOMKilled does.
	const limitInside = `
cd /sys/fs/cgroup
mkdir procs oom
for pid in $(cat cgroup.procs); do echo $pid > procs/cgroup.procs 2>/dev/null || :; done
echo +memory > cgroup.subtree_control
echo 16M > oom/memory.max
`
	const killedByItsLimit = `sh -c 'echo $$ > /sys/fs/cgroup/oom/cgroup.procs; head -c 268435456 /dev/zero | tail'`
	code, stderr = run("set -e"+limitInside+killedByItsLimit, true)
	require.NotZero(t, code, "an exec killed by its own limit must fail: %s", stderr)
	require.Contains(t, stderr, "out of memory")
	limited := sink.waitForExecRun(t, ctx, func(r exportedExecRun) bool {
		return r.failed && r.oomKill >= 1 && r.oom >= 1
	})
	sink.waitForReading(t, ctx, "dagger.io/metrics.memory.oom", limited.trace, limited.span, 1)

	// Exec C exits 0 though the kernel killed a process of it. It has no error
	// for the user to read, and its span has the count.
	code, stderr = run(limitInside+killedByItsLimit+" || :\nexit 0\n", true)
	require.Zero(t, code, "an exec that exited 0 must succeed: %s", stderr)
	sink.waitForExecRun(t, ctx, func(r exportedExecRun) bool {
		return !r.failed && r.oomKill >= 1 && r.oom >= 1
	})
}

// exportedExecRun is an exec.run span as the workload export carried it.
type exportedExecRun struct {
	trace, span    string
	failed         bool
	engineInstance string
	hasOOMKill     bool
	oomKill        int64
	hasOOM         bool
	oom            int64
}

// workloadSpanSink is an OTLP receiver that keeps the exec.run spans of the
// workload export.
type workloadSpanSink struct {
	port int

	mu       sync.Mutex
	execRuns []exportedExecRun
	// readings is the highest value of each memory.events reading of an exec.
	readings map[readingKey]exportedReading
	notify   chan struct{}
}

// readingKey names a reading of an exec: the metric, the trace and the span.
type readingKey struct{ name, trace, span string }

type exportedReading struct {
	unit  string
	value int64
}

func newWorkloadSpanSink(t *testctx.T, ctx context.Context) *workloadSpanSink {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sink := &workloadSpanSink{
		port:     listener.Addr().(*net.TCPAddr).Port,
		readings: map[readingKey]exportedReading{},
		notify:   make(chan struct{}, 1),
	}
	server := &http.Server{
		Handler:     sink,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return sink
}

func (sink *workloadSpanSink) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost || (request.URL.Path != "/v1/traces" && request.URL.Path != "/v1/metrics") {
		http.NotFound(response, request)
		return
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(response, err.Error(), http.StatusBadRequest)
		return
	}
	if request.URL.Path == "/v1/metrics" {
		var export colmetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			http.Error(response, err.Error(), http.StatusBadRequest)
			return
		}
		sink.mu.Lock()
		for _, resourceMetrics := range export.ResourceMetrics {
			for _, scope := range resourceMetrics.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "dagger.io/metrics.memory.oom" && metric.Name != "dagger.io/metrics.memory.oom_kill" {
						continue
					}
					for _, point := range metric.GetGauge().GetDataPoints() {
						key := readingKey{name: metric.Name}
						for _, kv := range point.Attributes {
							switch kv.Key {
							case "dagger.io/metrics.trace":
								key.trace = kv.Value.GetStringValue()
							case "dagger.io/metrics.span":
								key.span = kv.Value.GetStringValue()
							}
						}
						reading := sink.readings[key]
						reading.unit = metric.Unit
						reading.value = max(reading.value, point.GetAsInt())
						sink.readings[key] = reading
					}
				}
			}
		}
		sink.mu.Unlock()
		select {
		case sink.notify <- struct{}{}:
		default:
		}
	}
	if request.URL.Path == "/v1/traces" {
		var export colltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			http.Error(response, err.Error(), http.StatusBadRequest)
			return
		}
		sink.mu.Lock()
		for _, resourceSpans := range export.ResourceSpans {
			var instance string
			for _, kv := range resourceSpans.GetResource().GetAttributes() {
				if kv.Key == "service.instance.id" {
					instance = kv.Value.GetStringValue()
				}
			}
			for _, scope := range resourceSpans.ScopeSpans {
				for _, span := range scope.Spans {
					if span.Name == "exec.run" {
						sink.execRuns = append(sink.execRuns, parseExecRun(span, instance))
					}
				}
			}
		}
		sink.mu.Unlock()
		select {
		case sink.notify <- struct{}{}:
		default:
		}
	}
	response.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = response.Write(nil)
}

// parseExecRun reads the exec.run span of the export: its ids as the readings
// name them (hex), whether it failed, and its counts.
func parseExecRun(span *tracepb.Span, engineInstance string) exportedExecRun {
	run := exportedExecRun{
		trace:          hex.EncodeToString(span.TraceId),
		span:           hex.EncodeToString(span.SpanId),
		failed:         span.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR,
		engineInstance: engineInstance,
	}
	for _, kv := range span.Attributes {
		switch kv.Key {
		case "dagger.io/execution.memory.oom_kill":
			run.hasOOMKill, run.oomKill = true, kv.Value.GetIntValue()
		case "dagger.io/execution.memory.oom":
			run.hasOOM, run.oom = true, kv.Value.GetIntValue()
		}
	}
	return run
}

// waitForReading waits for the reading of a metric of the exec with this trace
// and span, with a value of at least min, and returns it.
func (sink *workloadSpanSink) waitForReading(t *testctx.T, ctx context.Context, name, trace, span string, min int64) exportedReading {
	t.Helper()
	key := readingKey{name, trace, span}
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	for {
		sink.mu.Lock()
		reading, ok := sink.readings[key]
		sink.mu.Unlock()
		if ok && reading.value >= min {
			return reading
		}
		select {
		case <-sink.notify:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-timer.C:
			t.Fatalf("timed out waiting for the reading %s of trace %s span %s >= %d; the highest was %+v (found: %v)", name, trace, span, min, reading, ok)
		}
	}
}

// waitForExecRun waits for an exec.run span that match does, and returns it.
func (sink *workloadSpanSink) waitForExecRun(t *testctx.T, ctx context.Context, match func(exportedExecRun) bool) exportedExecRun {
	t.Helper()
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	for {
		sink.mu.Lock()
		for _, run := range sink.execRuns {
			if match(run) {
				sink.mu.Unlock()
				return run
			}
		}
		seen := append([]exportedExecRun(nil), sink.execRuns...)
		sink.mu.Unlock()

		select {
		case <-sink.notify:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-timer.C:
			t.Fatalf("timed out waiting for an exec.run span; the export had %d: %+v", len(seen), seen)
		}
	}
}
