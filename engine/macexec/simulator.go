package macexec

import (
	"context"
	"strconv"
	"strings"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type simulatorUsage struct {
	cpuUS, peakRSS, samples int64
}

func readSimulatorUsage(ctx context.Context, c *rc.Client, md *command.Metadata) *simulatorUsage {
	digest, ok := md.OutputFileDigests[simulatorUsageFile]
	if !ok || digest.Size <= 0 || digest.Size > 80 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, _, err := c.ReadBlob(ctx, digest)
	if err != nil {
		return nil
	}
	return parseSimulatorUsage(string(data))
}

func parseSimulatorUsage(data string) *simulatorUsage {
	fields := strings.Fields(data)
	if len(fields) != 3 {
		return nil
	}
	cpu, cpuErr := strconv.ParseInt(fields[0], 10, 64)
	rss, rssErr := strconv.ParseInt(fields[1], 10, 64)
	n, nErr := strconv.ParseInt(fields[2], 10, 64)
	if cpuErr != nil || rssErr != nil || nErr != nil || cpu < 0 || rss < 0 || n <= 0 {
		return nil
	}
	return &simulatorUsage{cpuUS: cpu, peakRSS: rss, samples: n}
}

func recordSimulatorUsage(ctx context.Context, usage *simulatorUsage, interval *command.TimeInterval) {
	scope := attribute.String(telemetryattrs.MacSimulatorScopeAttr, "outside_command_tree")
	samples := attribute.Int64(telemetryattrs.MacSimulatorSamplesAttr, usage.samples)
	_, span := startMacSpan(ctx, "Mac simulator resource samples", trace.WithTimestamp(interval.From),
		trace.WithAttributes(
			scope, samples,
			attribute.Int64("dagger.io/mac.simulator.cpu_sampled_us", usage.cpuUS),
			attribute.Int64("dagger.io/mac.simulator.peak_sum_rss_sampled_bytes", usage.peakRSS),
		),
	)
	defer span.End(trace.WithTimestamp(interval.To))
	sc := span.SpanContext()
	attrs := []attribute.KeyValue{
		scope, samples,
		attribute.String(telemetry.MetricsSpanIDAttr, sc.SpanID().String()),
		attribute.String(telemetry.MetricsTraceIDAttr, sc.TraceID().String()),
	}
	if digest, _ := ctx.Value(callDigestKey{}).(string); digest != "" {
		attrs = append(attrs, attribute.String(telemetry.DagDigestAttr, digest))
	}
	set := attribute.NewSet(attrs...)
	ctx = enginetel.WithWorkloadReadingAttributes(ctx, set)
	ctx = enginetel.WithWorkloadReadingTime(ctx, interval.To)
	ctx = enginetel.WithSamplePhase(ctx, "final")
	meter := enginetel.WorkloadReadingMeter(ctx, telemetry.Meter(ctx, instrumentation), instrumentation)
	cpu, err := meter.Int64Gauge(telemetryattrs.MacSimulatorCPUSampled, metric.WithUnit(telemetry.MicrosecondUnitName),
		metric.WithDescription("Sampled Mac simulator CPU time outside the command process tree"))
	if err == nil {
		cpu.Record(ctx, usage.cpuUS, metric.WithAttributeSet(set))
	}
	memory, err := meter.Int64Gauge(telemetryattrs.MacSimulatorPeakSumRSSSampled, metric.WithUnit("bytes"),
		metric.WithDescription("Peak sampled sum of Mac simulator resident memory outside the command process tree"))
	if err == nil {
		memory.Record(ctx, usage.peakRSS, metric.WithAttributeSet(set))
	}
}
