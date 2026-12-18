package macexec

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/dagger/dagger/engine/session/mac"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestMacLiveCPUUsesOneSpanAndKeepsFinalTotals(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, actionSpan := traces.Tracer("test").Start(t.Context(), "Mac action")
	defer actionSpan.End()
	ctx = WithCallDigest(ctx, "mac-call")
	readings := enginetel.NewWorkloadReadings(time.Second)
	ctx = enginetel.WithWorkloadReadings(ctx, readings)
	var cpuPoints, rssPoints []metricdata.DataPoint[int64]
	ctx = enginetel.WithTimedMetricExporter(ctx, func(_ context.Context, metrics *metricdata.ResourceMetrics) error {
		for _, m := range metrics.ScopeMetrics[0].Metrics {
			switch m.Name {
			case telemetry.CPUStatUsage:
				cpuPoints = append(cpuPoints, m.Data.(metricdata.Gauge[int64]).DataPoints...)
			case telemetry.MemoryCurrentBytes:
				require.Equal(t, "bytes", m.Unit)
				rssPoints = append(rssPoints, m.Data.(metricdata.Gauge[int64]).DataPoints...)
			}
		}
		return nil
	})

	dispatched := time.Now().Round(0).Add(-time.Minute)
	workerStart := dispatched.Add(-time.Hour)
	var cpu macLiveCPU
	workerConnect := workerStart.Add(3 * time.Second)
	require.True(t, cpu.syncClock(fmt.Appendf(nil, `{"clock_unix_nano":%d}`, workerConnect.UnixNano()), workerConnect.Add(time.Hour)))
	sample := func(elapsed time.Duration, user, system int64, optionalFields string) {
		cpu.sample(ctx, dispatched, fmt.Appendf(nil,
			`{"time_unix_nano":%d,"user_us":%d,"system_us":%d%s}`,
			workerStart.Add(elapsed).UnixNano(), user, system, optionalFields))
	}
	sample(0, 0, 0, "")
	sample(time.Second, 700_000, 200_000, `,"rss_bytes":4096`)
	sample(time.Second, 700_000, 200_000, `,"rss_bytes":8192`)   // Duplicate reading.
	sample(2*time.Second, 200_000, 100_000, `,"rss_bytes":8192`) // Regressing counters.
	sample(2*time.Second, 900_000, 250_000, `,"rss_bytes":"invalid"`)
	sample(3*time.Second, 1_500_000, 300_000, `,"rss_bytes":0`)
	require.Len(t, cpuPoints, 4)

	var usage []byte
	for i, elapsed := range []time.Duration{2 * time.Second, 500 * time.Millisecond} {
		value, err := proto.Marshal(durationpb.New(elapsed))
		require.NoError(t, err)
		usage = protowire.AppendTag(usage, protowire.Number(i+1), protowire.BytesType)
		usage = protowire.AppendBytes(usage, value)
	}
	recordActionMetadata(ctx, &command.Metadata{
		EventTimes: map[string]*command.TimeInterval{
			command.EventExecuteRemotely:       {From: dispatched.Add(-time.Second), To: dispatched.Add(5 * time.Second)},
			command.EventServerWorkerExecution: {From: workerStart.Add(-time.Second), To: workerStart.Add(4 * time.Second)},
		},
		AuxiliaryMetadata: []*anypb.Any{{TypeUrl: "type.googleapis.com/buildbarn.resourceusage.POSIXResourceUsage", Value: usage}},
	}, command.NewResultFromExitCode(0), true, nil, &cpu, command.TimeInterval{From: workerStart, To: workerStart.Add(3500 * time.Millisecond)})

	var spanID string
	for _, span := range recorder.Ended() {
		if span.Name() == "exec.run" {
			require.Empty(t, spanID, "a second exec.run span would split the CPU series")
			spanID = span.SpanContext().SpanID().String()
		}
		if span.Name() == "Run Mac command" {
			require.Equal(t, dispatched, span.StartTime())
			require.Equal(t, dispatched.Add(3500*time.Millisecond), span.EndTime())
		}
	}
	require.NotEmpty(t, spanID)
	attrs := attribute.NewSet(
		attribute.String(telemetry.DagDigestAttr, "mac-call"),
		attribute.String(telemetry.MetricsSpanIDAttr, spanID),
		attribute.String(telemetry.MetricsTraceIDAttr, actionSpan.SpanContext().TraceID().String()),
	)
	point := func(elapsed time.Duration, value int64) metricdata.DataPoint[int64] {
		return metricdata.DataPoint[int64]{Time: workerStart.Add(elapsed).Add(time.Hour), Attributes: attrs, Value: value}
	}
	require.Equal(t, []metricdata.DataPoint[int64]{
		point(0, 0), point(time.Second, 900_000), point(2*time.Second, 1_150_000), point(3*time.Second, 1_800_000), point(4*time.Second, 2_500_000),
	}, cpuPoints)
	require.Equal(t, []metricdata.DataPoint[int64]{point(time.Second, 4096), point(3*time.Second, 0)}, rssPoints)

	workload, err := readings.Produce(ctx)
	require.NoError(t, err)
	require.Len(t, workload, 1)
	require.Len(t, workload[0].Metrics, 1)
	require.Equal(t, telemetry.CPUStatUsage, workload[0].Metrics[0].Name)
}

type cpuConnectCounter struct {
	mac.MachinesClient
	dials atomic.Int64
}

func (c *cpuConnectCounter) Connect(context.Context, ...grpc.CallOption) (mac.Machines_ConnectClient, error) {
	c.dials.Add(1)
	return nil, context.Canceled
}

func TestMacLiveCPUShortActionSkipsConnection(t *testing.T) {
	client := &cpuConnectCounter{}
	var cpu macLiveCPU
	stop := cpu.follow(t.Context(), macLiveOutput{client: client, lease: "test-lease"})
	stop()
	require.Zero(t, client.dials.Load())
}
