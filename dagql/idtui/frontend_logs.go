package idtui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"dagger.io/dagger"
	"github.com/charmbracelet/huh"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui/multiprefixw"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/muesli/termenv"
	"github.com/pkg/browser"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

type frontendLogs struct {
	profile        termenv.Profile
	out            TermOutput
	mu             sync.Mutex
	db             *dagui.DB
	opts           dagui.FrontendOpts
	logs           streamingLogExporter
	telemetryError atomic.Pointer[error]
}

// NewLogs creates a new logs-style frontend that only prints logs from spans,
// as they arrive, prefixed by span name.
//
// This frontend does not support interactive features like shell or prompts.
func NewLogs(output io.Writer) Frontend {
	profile := ColorProfile()
	if output == nil {
		output = os.Stderr
	}
	out := NewOutput(output, termenv.WithProfile(profile))

	db := dagui.NewDB()

	fe := &frontendLogs{
		profile: profile,
		out:     out,
		db:      db,
	}
	fe.logs = streamingLogExporter{
		db:          db,
		opts:        &fe.opts,
		profile:     profile,
		out:         out,
		prefixW:     multiprefixw.New(out),
		pendingLogs: make(map[dagui.SpanID][]sdklog.Record),
		heldLogs:    make(map[dagui.SpanID][]sdklog.Record),
		testLogs:    make(map[dagui.SpanID]*Vterm),
	}
	return fe
}

func (fe *frontendLogs) SetClient(client *dagger.Client) {}

func (fe *frontendLogs) SetSidebarContent(SidebarSection) {}

func (fe *frontendLogs) SetStatusLine(StatusLineData) {}

func (fe *frontendLogs) GetLLMTokenMetrics() *dagui.LLMTokenMetrics {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return fe.db.LLMTokenMetrics
}

func (fe *frontendLogs) Run(ctx context.Context, opts dagui.FrontendOpts, f func(context.Context) (cleanups.CleanupF, error)) error {
	fe.opts = opts
	cleanup, runErr := f(ctx)
	if cleanup != nil {
		runErr = errors.Join(runErr, cleanup())
	}
	if failure := outputDrainFailure(runErr); failure != nil {
		return failure
	}
	// A timed-out telemetry shutdown can leave an export in flight. Final
	// reads must share its lock; canceled exports waiting on it are rejected.
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if _, ok := renderQuietError(fe.out, runErr); ok {
		return normalizeFrontendExit(runErr, fe.db)
	}
	if !opts.Silent && fe.renderFinalTests() {
		fmt.Fprintln(fe.out)
	}
	// Write the primary output log to stdout/stderr.
	if writeErr := renderPrimaryOutput(fe.out, fe.db, true); writeErr != nil {
		runErr = errors.Join(runErr, writeErr)
	}
	if p := fe.telemetryError.Load(); p != nil {
		handleTelemetryErrorOutput(fe.out, fe.out, *p)
	}
	return normalizeFrontendExit(runErr, fe.db)
}

// FoldReplay folds the spans that can't print while a trace is read back.
// A view showing internal and encapsulated spans (-vv) prints nearly all of
// them, so folding would hold no less and read almost every span back.
func (fe *frontendLogs) FoldReplay(trace dagui.TraceID) func([]*tracepb.ResourceSpans) {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if fe.opts.Verbosity >= dagui.ShowInternalVerbosity {
		return nil
	}
	fe.logs.replay = newReplayFold(fe.db, &fe.opts, trace, true)
	return func(batch []*tracepb.ResourceSpans) {
		fe.mu.Lock()
		defer fe.mu.Unlock()
		fe.logs.replay.observe(batch)
	}
}

func (fe *frontendLogs) renderFinalTests() bool {
	return fe.logs.renderFinalTests(fe.Opts())
}

// renderFinalTests prints the test summary, if the trace ran tests.
func (s *streamingLogExporter) renderFinalTests(opts *dagui.FrontendOpts) bool {
	view := s.db.TestView()
	if !view.HasTests() {
		return false
	}
	s.loadReportLogs(func(id dagui.SpanID) bool { return view.BySpan[id] != nil })
	tv := &TestView{
		Profile:         s.profile,
		AgentStyle:      agentStyle(opts),
		Logs:            s.testLogs,
		SummaryLogLines: -1,
	}
	for _, line := range tv.renderTestSummaryLines(s.out, view, 80, finalTestViewHeight(tv)) {
		fmt.Fprintln(s.out, line)
	}
	return true
}

func (fe *frontendLogs) Opts() *dagui.FrontendOpts {
	return &fe.opts
}

func (fe *frontendLogs) SetTelemetryError(err error) {
	fe.telemetryError.Store(&err)
}

func (fe *frontendLogs) SetVerbosity(verbosity int) {
	fe.mu.Lock()
	fe.opts.Verbosity = verbosity
	fe.mu.Unlock()
}

func (fe *frontendLogs) SetPrimary(spanID dagui.SpanID) {
	fe.mu.Lock()
	fe.db.SetPrimarySpan(spanID)
	fe.opts.ZoomedSpan = spanID
	fe.opts.FocusedSpan = spanID
	fe.mu.Unlock()
}

func (fe *frontendLogs) Background(cmd ExecCommand, raw bool) error {
	return fmt.Errorf("running shell without the TUI is not supported")
}

func (fe *frontendLogs) RevealAllSpans() {
	fe.mu.Lock()
	fe.opts.ZoomedSpan = dagui.SpanID{}
	fe.mu.Unlock()
}

func (fe *frontendLogs) SpanExporter() sdktrace.SpanExporter {
	return &logsSpanExporter{fe}
}

func (fe *frontendLogs) LogExporter() sdklog.Exporter {
	return &logsLogExporter{
		streamingLogExporter: &fe.logs,
		mu:                   &fe.mu,
	}
}

// DiscardsMetrics reports that this frontend shows no metrics, so a trace it
// reads needn't fetch them.
func (fe *frontendLogs) DiscardsMetrics() bool { return true }

func (fe *frontendLogs) MetricExporter() sdkmetric.Exporter {
	return &logsMetricExporter{fe: fe}
}

func (fe *frontendLogs) SetCloudURL(ctx context.Context, url string, msg string, logged bool) {
	if fe.opts.OpenWeb {
		if err := browser.OpenURL(url); err != nil {
			slog.Warn("failed to open URL", "url", url, "err", err)
		}
	}
	if fe.opts.Silent {
		return
	}

	if cmdContext, ok := FromCmdContext(ctx); ok && cmdContext.printTraceLink {
		if logged {
			fe.out.Write([]byte(traceMessage(fe.profile, url, msg) + "\n"))
		} else if !skipLoggedOutTraceMsg() {
			fmt.Fprintln(fe.out, loggedOutTraceMsg)
		}
	}
}

func (fe *frontendLogs) Shell(ctx context.Context, handler ShellHandler) {
	// Logs frontend doesn't support shell
}

func (fe *frontendLogs) HandlePrompt(ctx context.Context, _, prompt string, dest any) error {
	return resolveInteraction(prompt, dest)
}

func (fe *frontendLogs) HandleForm(ctx context.Context, form *huh.Form) error {
	return form.WithTheme(huh.ThemeBase16()).RunWithContext(ctx)
}

// logsSpanExporter implements trace.SpanExporter for the logs frontend
type logsSpanExporter struct {
	*frontendLogs
}

func (e *logsSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	// Export to DB first like other frontends
	if err := e.db.ExportSpans(ctx, spans); err != nil {
		return err
	}
	e.logs.replay.exported(spans)

	for _, span := range spans {
		id := dagui.SpanID{SpanID: span.SpanContext().SpanID()}
		if e.db.Fold().IsFolded(id) {
			e.logs.spanFolded(id)
			continue
		}
		dbSpan := e.db.Spans.Map[id]
		if dbSpan == nil {
			continue // Span not found in DB?
		}

		// Check if there are pending logs for this span and flush them
		e.logs.flushResolvedLogsForSpan(id)
	}

	return nil
}

func (e *logsSpanExporter) Shutdown(ctx context.Context) error {
	return nil
}

func (e *logsSpanExporter) ForceFlush(ctx context.Context) error {
	return nil
}

// logsMetricExporter implements metric.Exporter for the logs frontend
type logsMetricExporter struct {
	fe *frontendLogs
}

func (e *logsMetricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	// Dots style doesn't show metrics
	return nil
}

func (e *logsMetricExporter) Temporality(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

func (e *logsMetricExporter) Aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(kind)
}

func (e *logsMetricExporter) ForceFlush(ctx context.Context) error {
	return nil
}

func (e *logsMetricExporter) Shutdown(ctx context.Context) error {
	return nil
}

// logsLogExporter implements log.Exporter for the logs frontend
type logsLogExporter struct {
	*streamingLogExporter
	mu *sync.Mutex
}

func (e *logsLogExporter) Export(ctx context.Context, records []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.streamingLogExporter.Export(ctx, records)
}

func (e *logsLogExporter) ForceFlush(ctx context.Context) error {
	return nil
}

func (e *logsLogExporter) Shutdown(ctx context.Context) error {
	return nil
}
