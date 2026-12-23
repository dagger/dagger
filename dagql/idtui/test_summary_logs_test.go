package idtui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/util/cleanups"
)

func testSummarySpan(id, parent dagui.SpanID, ended bool, attrs ...attribute.KeyValue) tracetest.SpanStub {
	spanContext := func(id dagui.SpanID) trace.SpanContext {
		return trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: prettyTestTraceID().TraceID,
			SpanID:  id.SpanID,
		})
	}
	stub := tracetest.SpanStub{
		Name:        "span " + id.String(),
		SpanContext: spanContext(id),
		StartTime:   time.Unix(100, 0),
		Attributes:  attrs,
	}
	if parent.IsValid() {
		stub.Parent = spanContext(parent)
	}
	if ended {
		stub.EndTime = time.Unix(101, 0)
	}
	return stub
}

func testSummaryRecord(id dagui.SpanID) sdklog.Record {
	return frontendTestLogRecord(id.SpanID, attribute.StringValue("output\n"))
}

// The plain, logs and dots frontends keep a second copy of a span's logs for
// the test summary. Kept for every span, it grows with the trace.
func TestFrontendsKeepOnlyTheLogsTheTestSummaryMayShow(t *testing.T) {
	var (
		root    = prettyTestSpanID(1)
		step    = prettyTestSpanID(2)
		test    = prettyTestSpanID(3)
		running = prettyTestSpanID(4)
		early   = prettyTestSpanID(5)
	)
	spans := tracetest.SpanStubs{
		testSummarySpan(root, dagui.SpanID{}, false),
		testSummarySpan(step, root, true),
		testSummarySpan(test, root, true, semconv.TestCaseName("TestIt")),
		testSummarySpan(running, root, false),
		testSummarySpan(early, root, true),
	}.Snapshots()

	for name, newFrontend := range map[string]func() (Frontend, map[dagui.SpanID]*Vterm){
		"logs": func() (Frontend, map[dagui.SpanID]*Vterm) {
			fe := NewLogs(io.Discard).(*frontendLogs)
			return fe, fe.logs.testLogs
		},
		"plain": func() (Frontend, map[dagui.SpanID]*Vterm) {
			fe := NewPlain(io.Discard).(*frontendPlain)
			t.Cleanup(fe.ticker.Stop)
			return fe, fe.testLogs
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fe, kept := newFrontend()
			// one span's logs arrive before it does, the rest after
			require.NoError(t, fe.LogExporter().Export(ctx, []sdklog.Record{testSummaryRecord(early)}))
			require.NoError(t, fe.SpanExporter().ExportSpans(ctx, spans))
			require.NoError(t, fe.LogExporter().Export(ctx, []sdklog.Record{
				testSummaryRecord(step), testSummaryRecord(test), testSummaryRecord(running),
			}))
			require.ElementsMatch(t, []dagui.SpanID{test, running}, slices.Collect(maps.Keys(kept)))
		})
	}
}

// A span left running when the root ends is given the root's end, and its own
// final snapshot, which may yet name it a test, can arrive after its logs.
func TestTestSummaryKeepsLogsOfASpanLeftRunning(t *testing.T) {
	root, child := prettyTestSpanID(1), prettyTestSpanID(2)
	for name, newFrontend := range map[string]func() (Frontend, map[dagui.SpanID]*Vterm){
		"logs": func() (Frontend, map[dagui.SpanID]*Vterm) {
			fe := NewLogs(io.Discard).(*frontendLogs)
			return fe, fe.logs.testLogs
		},
		"plain": func() (Frontend, map[dagui.SpanID]*Vterm) {
			fe := NewPlain(io.Discard).(*frontendPlain)
			t.Cleanup(fe.ticker.Stop)
			return fe, fe.testLogs
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fe, kept := newFrontend()
			export := func(stubs ...tracetest.SpanStub) {
				t.Helper()
				require.NoError(t, fe.SpanExporter().ExportSpans(ctx, tracetest.SpanStubs(stubs).Snapshots()))
			}
			export(testSummarySpan(root, dagui.SpanID{}, true))
			export(testSummarySpan(child, root, false))
			require.NoError(t, fe.LogExporter().Export(ctx, []sdklog.Record{testSummaryRecord(child)}))
			export(testSummarySpan(child, root, true, semconv.TestCaseName("TestIt")))
			require.Contains(t, kept, child)
		})
	}
}

// Dots' final report may show any span's logs, and which it shows depends on
// how the run ends, which a fetch can still change after the root succeeded. It
// keeps them all without building their buffers while the trace is read.
func TestDotsReportShowsLogsKeptWhileReading(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var (
		root    = prettyTestSpanID(1)
		step    = prettyTestSpanID(2)
		test    = prettyTestSpanID(3)
		message = prettyTestSpanID(4)
		tool    = prettyTestSpanID(5)
	)
	logs := map[dagui.SpanID]string{
		step:    "what the step printed",
		test:    "why the test failed",
		message: "what the user asked",
		tool:    "what the tool returned",
	}
	for name, tc := range map[string]struct {
		rootStatus, stepStatus codes.Code
		conversation           bool
		runErr                 error
		// shown is whose logs the report has, and kept whose buffers it needed
		shown, kept []dagui.SpanID
	}{
		"succeeded": {
			rootStatus:   codes.Ok,
			conversation: true,
			shown:        []dagui.SpanID{test},
			kept:         []dagui.SpanID{test},
		},
		"failed": {
			rootStatus:   codes.Error,
			stepStatus:   codes.Error,
			conversation: true,
			shown:        []dagui.SpanID{test, message, tool},
			kept:         []dagui.SpanID{step, test, message, tool},
		},
		"the fetch failed after the root succeeded": {
			rootStatus:   codes.Ok,
			conversation: true,
			runErr:       errors.New("fetch failed"),
			shown:        []dagui.SpanID{test, message, tool},
			kept:         []dagui.SpanID{step, test, message, tool},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			fe := NewDots(&out).(*frontendDots)
			var streamed, builtWhileReading int
			err := fe.Run(context.Background(), dagui.FrontendOpts{}, func(ctx context.Context) (cleanups.CleanupF, error) {
				fe.SetPrimary(root)
				rootSpan := testSummarySpan(root, dagui.SpanID{}, true)
				rootSpan.Status = sdktrace.Status{Code: tc.rootStatus}
				stepSpan := testSummarySpan(step, root, true)
				stepSpan.Status = sdktrace.Status{Code: tc.stepStatus}
				testSpan := testSummarySpan(test, root, true, semconv.TestCaseName("TestIt"), semconv.TestCaseResultStatusFail)
				testSpan.Status = sdktrace.Status{Code: codes.Error}
				spans := tracetest.SpanStubs{rootSpan, stepSpan, testSpan}
				ids := []dagui.SpanID{step, test}
				if tc.conversation {
					spans = append(spans,
						testSummarySpan(message, root, true, attribute.String(telemetry.LLMRoleAttr, "user")),
						testSummarySpan(tool, root, true,
							attribute.String(telemetry.LLMRoleAttr, "assistant"),
							attribute.String(telemetry.LLMToolAttr, "look")))
					ids = append(ids, message, tool)
				}
				require.NoError(t, fe.SpanExporter().ExportSpans(ctx, spans.Snapshots()))
				for _, id := range ids {
					require.NoError(t, fe.LogExporter().Export(ctx, []sdklog.Record{
						frontendTestLogRecord(id.SpanID, attribute.StringValue(logs[id]+"\n")),
					}))
				}
				// the logs print as they are read, ahead of the report
				streamed, builtWhileReading = out.Len(), len(fe.logs.testLogs)
				return nil, tc.runErr
			})
			if tc.runErr != nil {
				require.ErrorIs(t, err, tc.runErr)
			}
			for _, id := range tc.shown {
				assert.Contains(t, out.String()[streamed:], logs[id])
			}
			assert.Zero(t, builtWhileReading, "buffers built while reading")
			assert.ElementsMatch(t, tc.kept, slices.Collect(maps.Keys(fe.logs.testLogs)))
		})
	}
}
