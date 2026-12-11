package macexec

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkinstrumentation "go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
)

const instrumentation = "dagger.io/engine.macexec"

type callDigestKey struct{}

// WithCallDigest associates a native action with the DagQL call that runs it.
func WithCallDigest(ctx context.Context, digest string) context.Context {
	return context.WithValue(ctx, callDigestKey{}, digest)
}

func startMacSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	// The public origin's digest belongs to the resource readings. Adding
	// it to a worker phase makes the UI render that phase as the public call.
	if digest, _ := ctx.Value(callDigestKey{}).(string); digest != "" && !PublicCallSpan(ctx).IsValid() {
		opts = append(opts, trace.WithAttributes(attribute.String(telemetry.DagDigestAttr, digest)))
	}
	return telemetry.Tracer(ctx, instrumentation).Start(ctx, name, opts...)
}

func endMacSpan(span trace.Span, err *error) {
	if *err != nil {
		span.SetStatus(codes.Error, "Mac operation failed")
	}
	span.End()
}

var traceMacVMName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func recordMacDispatch(span trace.Span, header metadata.MD) {
	if !span.IsRecording() {
		return
	}
	var details []string
	if vm := header.Get(mac.MacVMHeader); len(vm) == 1 && traceMacVMName.MatchString(vm[0]) {
		details = append(details, vm[0])
		span.SetAttributes(attribute.String("dagger.mac.vm", vm[0]))
	}
	if dispatch := header.Get(mac.MacVMDispatchHeader); len(dispatch) == 1 && (dispatch[0] == "new" || dispatch[0] == "reused") {
		details = append(details, dispatch[0])
		span.SetAttributes(attribute.String("dagger.mac.vm.dispatch", dispatch[0]))
	}
	if slots := header.Get(mac.SharedWorkerSlotHeader); len(slots) == 1 {
		if slot, err := strconv.ParseUint(slots[0], 10, 16); err == nil && strconv.FormatUint(slot, 10) == slots[0] {
			label := fmt.Sprintf("slot %d", slot+1)
			span.SetAttributes(attribute.String("dagger.mac.worker.slot", slots[0]))
			if counts := header.Get(mac.SharedWorkerSlotsHeader); len(counts) == 1 {
				if count, err := strconv.ParseUint(counts[0], 10, 16); err == nil && count > slot {
					label += fmt.Sprintf("/%d", count)
					span.SetAttributes(attribute.Int("dagger.mac.worker.slots", int(count)))
				}
			}
			details = append(details, label)
		}
	}
	if len(details) > 0 {
		span.SetName("Acquire Mac worker (" + strings.Join(details, ", ") + ")")
	}
}

func recordActionMetadata(ctx context.Context, md *command.Metadata, result *command.Result, skipCache bool, simulator *simulatorUsage, cpu *macLiveCPU, timing command.TimeInterval) {
	live := cpu != nil && cpu.run != nil
	if live {
		defer func() {
			if cpu.run != nil {
				cpu.run.End(trace.WithTimestamp(cpu.last))
			}
		}()
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	cached := result.Status == command.CacheHitResultStatus
	request := md.EventTimes[command.EventExecuteRemotely]
	span.SetAttributes(
		attribute.String("dagger.io/mac.reapi.result", result.Status.String()),
		attribute.Bool("dagger.io/mac.reapi.cache_hit", cached),
		attribute.Bool("dagger.io/mac.reapi.cache_bypass", skipCache),
	)
	emitMacPhase(ctx, "Hash Mac inputs", md.EventTimes[command.EventComputeMerkleTree], trace.WithAttributes(
		attribute.Int("dagger.io/mac.input.files", md.InputFiles),
		attribute.Int64("dagger.io/mac.input.bytes", md.TotalInputBytes),
	))
	emitMacPhase(ctx, "Check Mac action cache", md.EventTimes[command.EventCheckActionCache],
		trace.WithAttributes(attribute.Bool(telemetry.CachedAttr, cached && request == nil)))
	emitMacPhase(ctx, "Upload Mac inputs", md.EventTimes[command.EventUploadInputs], telemetry.Reveal(),
		trace.WithAttributes(attribute.Int64("dagger.io/mac.input.uploaded_bytes", md.RealBytesUploaded)))
	if cached {
		// The ActionResult can describe the original worker run. Do not report
		// its timing or resources as fresh work on this cache hit.
		return
	}
	if result.Status == command.RemoteErrorResultStatus {
		if live {
			cpu.run.SetStatus(codes.Error, "Mac command failed")
		}
		return
	}
	var shift time.Duration
	if live {
		shift = cpu.shift
	}
	actual := md.EventTimes[command.EventServerWorkerExecution]
	worker := placeWorkerPhases(request, workerPhases{
		queue:  md.EventTimes[command.EventServerQueued],
		fetch:  md.EventTimes[command.EventServerWorkerInputFetch],
		exec:   actual,
		upload: md.EventTimes[command.EventServerWorkerOutputUpload],
	}, shift)
	emitMacPhase(ctx, "Queue Mac command", worker.queue, telemetry.Reveal())
	emitMacPhase(ctx, "Fetch Mac worker inputs", worker.fetch, telemetry.Reveal())
	commandRun := worker.exec
	if worker.exec != nil {
		if timing.From.IsZero() && live {
			// If the output is unavailable, the startup sample still marks
			// the end of preparation.
			timing = command.TimeInterval{From: cpu.start.Add(-cpu.shift), To: actual.To}
		}
		if validInterval(&timing) && !timing.From.Before(actual.From) && !timing.To.After(actual.To) {
			shift = worker.exec.From.Sub(actual.From)
			commandRun = &command.TimeInterval{From: timing.From.Add(shift), To: timing.To.Add(shift)}
			const minWorkspacePhase = 250 * time.Millisecond
			if commandRun.From.Sub(worker.exec.From) >= minWorkspacePhase {
				emitMacPhase(ctx, "Prepare Mac workspace", &command.TimeInterval{From: worker.exec.From, To: commandRun.From}, telemetry.Reveal())
			}
			if result.IsOk() && worker.exec.To.Sub(commandRun.To) >= minWorkspacePhase {
				emitMacPhase(ctx, "Save Mac workspace", &command.TimeInterval{From: commandRun.To, To: worker.exec.To}, telemetry.Reveal())
			}
		}
	}
	recordRemoteCommand(ctx, worker.exec, commandRun, md, result, cpu)
	if simulator != nil && worker.exec != nil {
		recordSimulatorUsage(ctx, simulator, worker.exec)
	}
	emitMacPhase(ctx, "Upload Mac worker outputs", worker.upload, telemetry.Reveal())
}

func emitMacPhase(ctx context.Context, name string, interval *command.TimeInterval, opts ...trace.SpanStartOption) {
	if !validInterval(interval) {
		return
	}
	_, span := startMacSpan(ctx, name, append(opts, trace.WithTimestamp(interval.From))...)
	span.End(trace.WithTimestamp(interval.To))
}

func validInterval(interval *command.TimeInterval) bool {
	return interval != nil && !interval.From.IsZero() && !interval.To.IsZero() && !interval.To.Before(interval.From)
}

func startRemoteCommand(ctx context.Context, at time.Time) (context.Context, trace.Span) {
	return startMacSpan(ctx, "exec.run",
		telemetry.Passthrough(), trace.WithTimestamp(at),
		trace.WithAttributes(attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindExec.String())),
	)
}

func recordRemoteCommand(ctx context.Context, wrapper, commandRun *command.TimeInterval, md *command.Metadata, result *command.Result, cpu *macLiveCPU) {
	var run trace.Span
	var baseline, end time.Time
	if cpu != nil && cpu.run != nil {
		ctx, run = cpu.runCtx, cpu.run
		cpu.run = nil
		end = cpu.last
		if validInterval(wrapper) && wrapper.To.After(end) {
			end = wrapper.To
		}
		if !validInterval(commandRun) {
			commandRun = &command.TimeInterval{From: cpu.start, To: end}
		}
	} else {
		if !validInterval(wrapper) {
			return
		}
		ctx, run = startRemoteCommand(ctx, wrapper.From)
		end = wrapper.To
		if wrapper.From.Before(end) {
			baseline = wrapper.From
		}
	}
	_, commandSpan := startMacSpan(ctx, "Run Mac command", telemetry.Reveal(), trace.WithTimestamp(commandRun.From),
		trace.WithAttributes(
			attribute.String(telemetryattrs.WcprofOpKindAttr, wcprof.OpKindExecPhase.String()),
			attribute.String(telemetryattrs.WcprofWorkTypeAttr, wcprof.WorkTypeUser.String()),
			attribute.Int("process.exit.code", result.ExitCode),
		),
	)
	if !result.IsOk() {
		run.SetStatus(codes.Error, "Mac command failed")
		commandSpan.SetStatus(codes.Error, "Mac command failed")
	}
	if usage, ok := buildbarnResourceUsage(md.AuxiliaryMetadata); ok {
		// The final totals cover the worker's wrapper as well as the command.
		recordResources(ctx, run, usage, end, baseline, "final")
	}
	commandSpan.End(trace.WithTimestamp(commandRun.To))
	run.End(trace.WithTimestamp(end))
}

func recordResources(ctx context.Context, span trace.Span, usage processUsage, at, baseline time.Time, phase string) {
	sc := span.SpanContext()
	attrs := []attribute.KeyValue{
		attribute.String(telemetry.MetricsSpanIDAttr, sc.SpanID().String()),
		attribute.String(telemetry.MetricsTraceIDAttr, sc.TraceID().String()),
	}
	if digest, _ := ctx.Value(callDigestKey{}).(string); digest != "" {
		attrs = append(attrs, attribute.String(telemetry.DagDigestAttr, digest))
	}
	set := attribute.NewSet(attrs...)
	ctx = enginetel.WithWorkloadReadingAttributes(ctx, set)
	ctx = enginetel.WithWorkloadReadingTime(ctx, at)
	ctx = enginetel.WithSamplePhase(ctx, phase)
	export := enginetel.TimedMetricExporter(ctx)
	var ordinary, meter metric.Meter
	if export == nil {
		ordinary = telemetry.Meter(ctx, instrumentation)
		meter = ordinary
	} else if enginetel.HasWorkloadReadings(ctx) {
		meter = noop.NewMeterProvider().Meter(instrumentation)
	}
	if meter != nil {
		meter = enginetel.WorkloadReadingMeter(ctx, meter, instrumentation)
	}
	var metrics []metricdata.Metrics
	record := func(name, unit, desc string, value int64) {
		recordMeter := meter
		if name == telemetry.MemoryCurrentBytes {
			// Process RSS has different semantics from cgroup memory.current
			// in the workload export.
			recordMeter = ordinary
		}
		if recordMeter != nil {
			gauge, err := recordMeter.Int64Gauge(name, metric.WithUnit(unit), metric.WithDescription(desc))
			if err == nil {
				gauge.Record(ctx, value, metric.WithAttributeSet(set))
			}
		}
		if export != nil {
			var points []metricdata.DataPoint[int64]
			// The total CPU counter starts at zero. A reader needs both times
			// to calculate the command's average CPU use.
			if name == telemetry.CPUStatUsage && !baseline.IsZero() {
				points = append(points, metricdata.DataPoint[int64]{Time: baseline, Attributes: set})
			}
			points = append(points, metricdata.DataPoint[int64]{Time: at, Value: value, Attributes: set})
			metrics = append(metrics, metricdata.Metrics{
				Name: name, Unit: unit, Description: desc,
				Data: metricdata.Gauge[int64]{DataPoints: points},
			})
		}
	}
	const usagePrefix = telemetryattrs.WcprofUsageAttrPrefix + "mac_process."
	if usage.hasUser {
		record(telemetry.CPUStatUser, telemetry.MicrosecondUnitName, "Mac command user CPU time", usage.userUS)
		if phase == "final" {
			span.SetAttributes(attribute.Int64(usagePrefix+"cpu_user_us", usage.userUS))
		}
	}
	if usage.hasSystem {
		record(telemetry.CPUStatSystem, telemetry.MicrosecondUnitName, "Mac command system CPU time", usage.systemUS)
		if phase == "final" {
			span.SetAttributes(attribute.Int64(usagePrefix+"cpu_system_us", usage.systemUS))
		}
	}
	if usage.hasUser && usage.hasSystem {
		record(telemetry.CPUStatUsage, telemetry.MicrosecondUnitName, "Mac command total CPU time", usage.userUS+usage.systemUS)
	}
	if usage.rssBytes != nil {
		record(telemetry.MemoryCurrentBytes, "bytes", "Mac command process tree sum of resident set sizes", *usage.rssBytes)
	}
	if usage.maxRSS > 0 {
		record(telemetry.MemoryPeakBytes, "bytes", "Mac command maximum resident set size", usage.maxRSS)
		span.SetAttributes(attribute.Int64(usagePrefix+"mem_peak_bytes", usage.maxRSS))
	}
	if len(metrics) > 0 {
		err := export(ctx, &metricdata.ResourceMetrics{
			Resource: telemetry.Resource,
			ScopeMetrics: []metricdata.ScopeMetrics{{
				Scope:   sdkinstrumentation.Scope{Name: instrumentation},
				Metrics: metrics,
			}},
		})
		if err != nil {
			slog.WarnContext(ctx, "export Mac command resource metrics", "error", err)
		}
	}
}

type processUsage struct {
	userUS, systemUS, maxRSS int64
	rssBytes                 *int64
	hasUser, hasSystem       bool
}

// Read the three fields we use from Buildbarn's POSIXResourceUsage message.
// https://github.com/buildbarn/bb-remote-execution/blob/48fc8b7/pkg/proto/resourceusage/resourceusage.proto
// The runner has already converted maximum resident set size to bytes.
func buildbarnResourceUsage(metadata []*anypb.Any) (processUsage, bool) {
	for _, item := range metadata {
		if item.MessageName() != "buildbarn.resourceusage.POSIXResourceUsage" {
			continue
		}
		return decodeResourceUsage(item.Value)
	}
	return processUsage{}, false
}

func decodeResourceUsage(data []byte) (usage processUsage, ok bool) {
	for len(data) != 0 {
		num, typ, tag := protowire.ConsumeTag(data)
		if tag < 0 {
			return processUsage{}, false
		}
		data = data[tag:]
		n := protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return processUsage{}, false
		}
		switch {
		case (num == 1 || num == 2) && typ == protowire.BytesType:
			value, _ := protowire.ConsumeBytes(data)
			var duration durationpb.Duration
			if proto.Unmarshal(value, &duration) == nil && duration.CheckValid() == nil && duration.Seconds >= 0 && duration.Nanos >= 0 {
				us := duration.Seconds*1_000_000 + int64(duration.Nanos)/1_000
				if num == 1 {
					usage.userUS, usage.hasUser = us, true
				} else {
					usage.systemUS, usage.hasSystem = us, true
				}
			}
		case num == 3 && typ == protowire.VarintType:
			value, _ := protowire.ConsumeVarint(data)
			usage.maxRSS = int64(value)
		}
		data = data[n:]
	}
	return usage, usage.hasUser || usage.hasSystem || usage.maxRSS > 0
}
