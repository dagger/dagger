package macexec

import (
	"context"
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestMacCommandResourceMetricsUseWorkerTimes(t *testing.T) {
	ctx := t.Context()
	spanRecorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.WithoutCancel(ctx))) })
	ctx, public := traces.Tracer("test").Start(ctx, "public Mac call")
	defer public.End()
	ctx = WithPublicCallOrigin(ctx, "mac-digest", public.SpanContext())
	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, meters.Shutdown(context.WithoutCancel(ctx))) })
	ctx = telemetry.WithMeterProvider(ctx, meters)
	readings := enginetel.NewWorkloadReadings(time.Second)
	ctx = enginetel.WithWorkloadReadings(ctx, readings)
	var exports []*metricdata.ResourceMetrics
	ctx = enginetel.WithTimedMetricExporter(ctx, func(_ context.Context, metrics *metricdata.ResourceMetrics) error {
		exports = append(exports, metrics)
		return nil
	})

	var usage []byte
	for i, elapsed := range []time.Duration{1500 * time.Millisecond, 500 * time.Millisecond} {
		value, err := proto.Marshal(durationpb.New(elapsed))
		require.NoError(t, err)
		usage = protowire.AppendTag(usage, protowire.Number(i+1), protowire.BytesType)
		usage = protowire.AppendBytes(usage, value)
	}
	usage = protowire.AppendTag(usage, 3, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 4096)
	started := time.Now().Add(-time.Minute)
	ended := started.Add(4 * time.Second)
	workerClockOffset := -time.Hour
	md := &command.Metadata{
		EventTimes: map[string]*command.TimeInterval{
			command.EventExecuteRemotely:       {From: started, To: ended.Add(time.Second)},
			command.EventServerWorkerExecution: {From: started.Add(workerClockOffset), To: ended.Add(workerClockOffset)},
		},
		AuxiliaryMetadata: []*anypb.Any{{TypeUrl: "type.googleapis.com/buildbarn.resourceusage.POSIXResourceUsage", Value: usage}},
	}
	recordActionMetadata(ctx, md, &command.Result{Status: command.CacheHitResultStatus}, false, nil, nil)
	require.Empty(t, exports)
	recordActionMetadata(ctx, md, command.NewResultFromExitCode(0), false, nil, nil)
	require.Len(t, exports, 1)
	require.Len(t, exports[0].ScopeMetrics, 1)
	scope := exports[0].ScopeMetrics[0]
	require.Equal(t, instrumentation, scope.Scope.Name)
	var run sdktrace.ReadOnlySpan
	for _, span := range spanRecorder.Ended() {
		if span.Name() == "exec.run" {
			run = span
		}
	}
	require.NotNil(t, run)
	attrs := attribute.NewSet(
		attribute.String(telemetry.MetricsSpanIDAttr, run.SpanContext().SpanID().String()),
		attribute.String(telemetry.MetricsTraceIDAttr, public.SpanContext().TraceID().String()),
		attribute.String(telemetry.DagDigestAttr, "mac-digest"),
	)
	point := func(at time.Time, value int64) metricdata.DataPoint[int64] {
		return metricdata.DataPoint[int64]{Time: at, Attributes: attrs, Value: value}
	}
	got := make(map[string][]metricdata.DataPoint[int64])
	for _, m := range scope.Metrics {
		got[m.Name] = m.Data.(metricdata.Gauge[int64]).DataPoints
	}
	require.Equal(t, map[string][]metricdata.DataPoint[int64]{
		telemetry.CPUStatUsage:    {point(started, 0), point(ended, 2_000_000)},
		telemetry.CPUStatUser:     {point(ended, 1_500_000)},
		telemetry.CPUStatSystem:   {point(ended, 500_000)},
		telemetry.MemoryPeakBytes: {point(ended, 4096)},
	}, got)

	var ordinary metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &ordinary))
	require.Empty(t, ordinary.ScopeMetrics)
	workload, err := readings.Produce(ctx)
	require.NoError(t, err)
	require.Len(t, workload, 1)
	require.Len(t, workload[0].Metrics, 1)
	require.Equal(t, telemetry.CPUStatUsage, workload[0].Metrics[0].Name)
	workloadPoint := point(ended, 2_000_000)
	workloadPoint.Attributes = attribute.NewSet(append(attrs.ToSlice(), attribute.String(enginetel.SamplePhaseAttr, "final"))...)
	require.Equal(t, []metricdata.DataPoint[int64]{workloadPoint}, workload[0].Metrics[0].Data.(metricdata.Gauge[int64]).DataPoints)
}
