package macexec

import (
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/dagger/dagger/dagql/dagui"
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
		shift  time.Duration
		placed time.Duration
	}{
		{name: "one clock", placed: 2 * time.Second},
		{name: "guest clock ahead", skew: 28 * time.Minute, placed: 4 * time.Second},
		{name: "guest clock behind", skew: -28 * time.Minute},
		{name: "live clock offset", skew: 28 * time.Minute, shift: -28*time.Minute + 50*time.Millisecond, placed: 2050 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := workerPhases{
				queue:  interval(tc.skew+2*time.Second, tc.skew+3*time.Second),
				fetch:  interval(tc.skew+3*time.Second, tc.skew+4*time.Second),
				exec:   interval(tc.skew+4*time.Second, tc.skew+8*time.Second),
				upload: interval(tc.skew+9*time.Second, tc.skew+10*time.Second),
			}
			got := placeWorkerPhases(request, remote, tc.shift)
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
	require.Equal(t, workerPhases{exec: remote.exec}, placeWorkerPhases(interval(0, 10*time.Second), remote, 0))
	require.Equal(t, workerPhases{}, placeWorkerPhases(interval(10*time.Second, 0), remote, 0))
	require.Equal(t, workerPhases{}, placeWorkerPhases(nil, remote, 0))
}

func TestRecordMacWorkerPhasesUsesEngineTime(t *testing.T) {
	base := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	workerStart := base.Add(28 * time.Minute)
	md := &command.Metadata{EventTimes: map[string]*command.TimeInterval{
		command.EventExecuteRemotely: {From: base, To: base.Add(10 * time.Second)},
		command.EventServerQueued:    {From: workerStart, To: workerStart.Add(time.Second)},
		command.EventServerWorkerInputFetch: {
			From: workerStart.Add(time.Second), To: workerStart.Add(2 * time.Second),
		},
		command.EventServerWorkerExecution: {
			From: workerStart.Add(2 * time.Second), To: workerStart.Add(9 * time.Second),
		},
		command.EventServerWorkerOutputUpload: {
			From: workerStart.Add(9 * time.Second), To: workerStart.Add(10 * time.Second),
		},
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
			ctx, public := traces.Tracer("test").Start(t.Context(), "withExec", telemetry.Encapsulate(), trace.WithTimestamp(base))
			public.End(trace.WithTimestamp(base))
			ctx = WithPublicCallOrigin(ctx, "mac-digest", public.SpanContext())
			ctx, parent := traces.Tracer("test").Start(ctx, "Mac action", telemetry.Passthrough(), trace.WithTimestamp(base))
			recordActionMetadata(ctx, md, tc.result, false, &simulatorUsage{cpuUS: 1, peakRSS: 1024, samples: 1}, nil, command.TimeInterval{
				From: workerStart.Add(4 * time.Second),
				To:   workerStart.Add(4020 * time.Millisecond),
			})
			parent.End(trace.WithTimestamp(base.Add(11 * time.Second)))
			spans := recorder.Ended()
			if tc.result.Status == command.CacheHitResultStatus {
				require.Len(t, spans, 2)
				return
			}
			require.Len(t, spans, 10)
			byName := make(map[string]sdktrace.ReadOnlySpan)
			for _, span := range spans {
				byName[span.Name()] = span
			}
			db := dagui.NewDB()
			require.NoError(t, db.ExportSpans(t.Context(), spans))
			call := db.Spans.Map[dagui.SpanID{SpanID: public.SpanContext().SpanID()}]
			require.NotNil(t, call)
			for _, phase := range []struct {
				name       string
				start, end time.Duration
			}{
				{"Queue Mac command", 0, time.Second},
				{"Fetch Mac worker inputs", time.Second, 2 * time.Second},
				{"Prepare Mac workspace", 2 * time.Second, 4 * time.Second},
				{"Run Mac command", 4 * time.Second, 4020 * time.Millisecond},
				{"Save Mac workspace", 4020 * time.Millisecond, 9 * time.Second},
				{"Upload Mac worker outputs", 9 * time.Second, 10 * time.Second},
			} {
				span := byName[phase.name]
				require.NotNil(t, span, phase.name)
				require.Contains(t, span.Attributes(), attribute.Bool(telemetry.UIRevealAttr, true), phase.name)
				require.Equal(t, base.Add(phase.start), span.StartTime(), phase.name)
				require.Equal(t, base.Add(phase.end), span.EndTime(), phase.name)
				require.True(t, call.RevealedSpans.Has(dagui.SpanID{SpanID: span.SpanContext().SpanID()}), phase.name)
			}
		})
	}
}
