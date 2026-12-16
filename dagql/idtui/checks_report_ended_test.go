package idtui

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

func endedCheckContext(id byte) trace.SpanContext {
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{id},
	})
}

func endedCheckSpan(id, parent byte, name string, start, end time.Time, links ...sdktrace.Link) tracetest.SpanStub {
	return tracetest.SpanStub{
		Name:        name,
		SpanContext: endedCheckContext(id),
		Parent:      endedCheckContext(parent),
		StartTime:   start,
		EndTime:     end,
		Links:       links,
	}
}

// A check whose own span ended has its verdict. Work beneath it whose end never
// arrived -- here a deferred evaluation linked to a call inside the check --
// must not keep it running: not in the report, the progress line, its duration
// or what it says it waits on.
//
// With a root span, the root's end cancels the leftover work. A session with a
// TRACEPARENT has no root span, so nothing does.
func TestEndedCheckIsNotRunning(t *testing.T) {
	for _, tc := range []struct {
		name string
		// topParent is the parent of the session's top span: none makes it
		// the trace's root.
		topParent byte
	}{
		{name: "no root span", topParent: 9},
		{name: "root span", topParent: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", "1")
			start := time.Unix(100, 0)
			at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }

			top := endedCheckSpan(1, tc.topParent, "check", at(0), at(20))
			if tc.topParent == 0 {
				top.Parent = trace.SpanContext{}
			}
			// The check waits, until it ends, on work outside itself.
			check := checkSpanStub(2, "go:test", at(1), at(11), codes.Ok)
			check.Parent = endedCheckContext(1)
			check.Links = []sdktrace.Link{{
				SpanContext: endedCheckContext(5),
				Attributes: []attribute.KeyValue{
					attribute.String(telemetry.LinkPurposeAttr, telemetryattrs.LinkPurposeWait),
					attribute.String(telemetryattrs.WcprofWaitReasonAttr, "lazy"),
					attribute.String(telemetryattrs.WcprofWaitStartUnixNanoAttr, strconv.FormatInt(at(3).UnixNano(), 10)),
					attribute.String(telemetryattrs.WcprofWaitEndUnixNanoAttr, strconv.FormatInt(at(11).UnixNano(), 10)),
				},
			}}
			spans := tracetest.SpanStubs{
				endedCheckSpan(5, 1, "Container.sync", at(1), at(11)),
				check,
				endedCheckSpan(3, 2, "Container.withExec", at(2), at(3)),
				// Its end never arrived.
				// A link with no purpose names the call it evaluates, which
				// takes the evaluation's time.
				endedCheckSpan(4, 3, "resume Container.withExec", at(4), time.Time{},
					sdktrace.Link{SpanContext: endedCheckContext(3)}),
				top,
			}

			fe := NewWithDB(io.Discard, dagui.NewDB())
			fe.reportOnly = true
			require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), spans.Snapshots()))
			checkID := prettyTestSpanID(2)
			span := fe.db.Spans.Map[checkID]

			require.False(t, span.IsRunningOrEffectsRunning())
			require.Contains(t, fe.reportHeartbeatLine(time.Minute), "checks: 1/1 done")
			require.Equal(t, 10*time.Second, span.ActiveDuration(time.Now()))

			// Just after the check ended, a live row must not say that it
			// still waits.
			var row strings.Builder
			renderSpanDuration(termenv.NewOutput(&row, termenv.WithProfile(termenv.Ascii)), span, at(11).Add(500*time.Millisecond), false)
			require.NotContains(t, row.String(), "waiting on")

			fe.db.SetPrimarySpan(prettyTestSpanID(1))
			fe.recalculateViewLocked()
			var buf bytes.Buffer
			require.NoError(t, fe.FinalRender(&buf))
			got := buf.String()
			require.Contains(t, got, "1 passed")
			require.Contains(t, got, "go:test 10.0s OK")
			require.NotContains(t, got, "RUNNING")
			require.NotContains(t, got, "running")

			if tc.topParent != 0 {
				// The work under the check may still log.
				require.True(t, span.WorkRunning())
				require.True(t, fe.liveLogActivity(checkID).Active)
			}
		})
	}
}

// The plain frontend closes an ended check's step, whatever still runs beneath
// it.
func TestPlainEndedCheckIsDone(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var out strings.Builder
	fe := NewPlain(&out).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	fe.FrontendOpts.Verbosity = dagui.ShowCompletedVerbosity
	// Don't let the step beneath hold the output back from the check.
	fe.contextHold = 0
	start := time.Unix(100, 0)
	check := checkSpanStub(2, "go:test", start, start.Add(10*time.Second), codes.Ok)
	// Not the trace's root, whose end would cancel the work beneath.
	check.Parent = endedCheckContext(9)
	require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), tracetest.SpanStubs{
		check,
		endedCheckSpan(3, 2, "exec httpd", start.Add(time.Second), time.Time{}),
	}.Snapshots()))
	fe.render()
	require.Contains(t, out.String(), "go:test DONE [10.0s]")
}
