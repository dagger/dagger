package macexec

import (
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestPlaceMacWorkerPhasesPreservesDurations(t *testing.T) {
	base := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	interval := func(start, end time.Duration) *command.TimeInterval {
		return &command.TimeInterval{From: base.Add(start), To: base.Add(end)}
	}
	request := interval(0, 12*time.Second)
	for _, tc := range []struct {
		name   string
		skew   time.Duration
		placed time.Duration
	}{
		{name: "one clock", placed: 2 * time.Second},
		{name: "guest clock ahead", skew: 28 * time.Minute, placed: 4 * time.Second},
		{name: "guest clock behind", skew: -28 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := workerPhases{
				queue:  interval(tc.skew+2*time.Second, tc.skew+3*time.Second),
				fetch:  interval(tc.skew+3*time.Second, tc.skew+4*time.Second),
				exec:   interval(tc.skew+4*time.Second, tc.skew+8*time.Second),
				upload: interval(tc.skew+9*time.Second, tc.skew+10*time.Second),
			}
			got := placeWorkerPhases(request, remote)
			require.Equal(t, workerPhases{
				queue:  interval(tc.placed, tc.placed+time.Second),
				fetch:  interval(tc.placed+time.Second, tc.placed+2*time.Second),
				exec:   interval(tc.placed+2*time.Second, tc.placed+6*time.Second),
				upload: interval(tc.placed+7*time.Second, tc.placed+8*time.Second),
			}, got)
			require.Equal(t, base.Add(tc.skew+4*time.Second), remote.exec.From)
		})
	}
}

func TestPlaceMacWorkerPhasesDropsImpossibleIntervals(t *testing.T) {
	base := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	interval := func(start, end time.Duration) *command.TimeInterval {
		return &command.TimeInterval{From: base.Add(start), To: base.Add(end)}
	}
	remote := workerPhases{
		queue:  interval(-time.Minute, -time.Minute+time.Second),
		fetch:  interval(2*time.Second, time.Second),
		exec:   interval(3*time.Second, 5*time.Second),
		upload: interval(5*time.Second, 30*time.Second),
	}
	require.Equal(t, workerPhases{exec: remote.exec}, placeWorkerPhases(interval(0, 10*time.Second), remote))
	require.Equal(t, workerPhases{}, placeWorkerPhases(interval(10*time.Second, 0), remote))
	require.Equal(t, workerPhases{}, placeWorkerPhases(nil, remote))
}

func TestRecordMacWorkerPhasesUsesEngineTime(t *testing.T) {
	base := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	workerStart := base.Add(28 * time.Minute)
	md := &command.Metadata{EventTimes: map[string]*command.TimeInterval{
		command.EventExecuteRemotely:       {From: base, To: base.Add(10 * time.Second)},
		command.EventServerWorkerExecution: {From: workerStart, To: workerStart.Add(7 * time.Second)},
	}}
	for _, tc := range []struct {
		name   string
		result *command.Result
	}{
		{name: "fresh", result: command.NewResultFromExitCode(0)},
		{name: "cache hit", result: &command.Result{Status: command.CacheHitResultStatus}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer traces.Shutdown(t.Context())
			ctx, parent := traces.Tracer("test").Start(t.Context(), "Mac action", trace.WithTimestamp(base))
			recordActionMetadata(ctx, md, tc.result, false, &simulatorUsage{cpuUS: 1, peakRSS: 1024, samples: 1}, nil)
			parent.End(trace.WithTimestamp(base.Add(11 * time.Second)))
			spans := recorder.Ended()
			if tc.result.Status == command.CacheHitResultStatus {
				require.Len(t, spans, 1)
				require.Equal(t, "Mac action", spans[0].Name())
				return
			}
			require.Len(t, spans, 4)
			require.Equal(t, "Run Mac command", spans[0].Name())
			require.Contains(t, spans[0].Attributes(), attribute.Bool(telemetry.UIRevealAttr, true))
			for _, span := range spans[:3] {
				require.Equal(t, base.Add(3*time.Second), span.StartTime(), span.Name())
				require.Equal(t, base.Add(10*time.Second), span.EndTime(), span.Name())
			}
		})
	}
}
