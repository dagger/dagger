package idtui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dagger.io/dagger"
	"github.com/charmbracelet/huh"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/cleanups"
	telemetry "github.com/dagger/otel-go"
	"github.com/muesli/termenv"
	"github.com/pkg/browser"
	"github.com/vito/go-interact/interact"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

const plainMaxLiteralLen = 256 // same value as cloud currently

type frontendPlain struct {
	dagui.FrontendOpts

	// telemetryError records errors from the OTel telemetry pipeline.
	telemetryError atomic.Pointer[error]

	// db stores info about all the spans
	db       *dagui.DB
	data     map[dagui.SpanID]*spanData
	testLogs map[dagui.SpanID]*Vterm

	// replay folds the spans of a trace being read back, nil otherwise
	replay *replayFold

	// silent is set for a frontend built by NewSilent, which prints nothing
	// but the primary span's output: it keeps nothing per span to print.
	silent bool

	// idx is an incrementing counter to assign human-readable names to spans
	idx uint

	// lastContext stores the chain of parent spans for the span that was last
	// rendered, from shallowest to deepest
	lastContext []dagui.SpanID
	// lastContextLock is the span in lastContext that is being held for the
	// contextHold duration (not always the last one rendered, since there are
	// a couple points we need to manually transfer the lock for best results)
	lastContextLock dagui.SpanID
	// lastContextTime is the time at which the lastContext was rendered at
	lastContextTime time.Time
	// lastContextStartTime is the time at which the lastContext first acquired the lock
	lastContextStartTime time.Time
	// lastContextDepth is a cached value to indicate the depth of the
	// lastContext (since it may be relatively expensive to compute)
	lastContextDepth int

	// contextHold is the amount of time that a span is allowed exclusive
	// access for - during this amount of time after a render, no context
	// switches are allowed
	contextHold time.Duration
	// contextHoldMax is the amount of time that a span is allowed exclusive
	// for - after this amount of time, a span's lock is evicted, even if it
	// has continued to renew the lock.
	contextHoldMax time.Duration

	// output is the target to render to
	output  *termenv.Output
	profile termenv.Profile

	// msgPreFinalRender contains messages to display on the final render
	msgPreFinalRender strings.Builder

	// ticker keeps a constant frame rate
	ticker *time.Ticker

	// changed is set by whatever can change what the next render prints: new
	// spans, logs or metrics, a virtual log such as the Cloud trace URL, new
	// options, and a render that held a span back
	// while another span's context held the output. A frame without
	// any of them would print nothing, so it isn't rendered: rendering walks
	// every span, and a long session would otherwise walk them all 20 times a
	// second while it waits.
	changed bool

	// done is closed during shutdown
	done     chan struct{}
	doneOnce sync.Once

	mu sync.Mutex
}

type spanData struct {
	// idx is the human-readable number for this span
	idx uint

	// the parent span ID, if the span has a parent
	parentID dagui.SpanID

	// ready indicates that the span is ready to be displayed - this allows to
	// start bufferings logs before we've actually exported the span itself
	ready bool
	// started indicates that the span has started and has been rendered for
	// the first time
	started bool
	// ended indicates that the span has copmleted and has been rendered for
	// the second time
	ended bool

	// logs is a list of log lines pending printing for this span
	logs        []logLine
	logsPending bool
}

// plainFrame is how often the plain frontend renders what changed.
const plainFrame = 50 * time.Millisecond

// plainPause is how long the plain frontend waits after a render that took
// this long. A render walks every span the view holds, and holds the lock that
// telemetry is taken in under. With the many thousands of spans of a large
// build, which change all the time, rendering on every frame would keep a core
// busy that the build could use. So rendering gets a tenth of the time, and a
// line waits two seconds at most.
func plainPause(took time.Duration) time.Duration {
	return min(9*took, 2*time.Second)
}

type logLine struct {
	line cursorBuffer
	time time.Time
}

func NewPlain(w io.Writer) Frontend {
	return newPlain(w, dagui.NewDB())
}

func newPlain(w io.Writer, db *dagui.DB) *frontendPlain {
	return &frontendPlain{
		db:       db,
		data:     make(map[dagui.SpanID]*spanData),
		testLogs: make(map[dagui.SpanID]*Vterm),

		profile:        ColorProfile(),
		output:         NewOutput(w),
		contextHold:    1 * time.Second,
		contextHoldMax: 10 * time.Second,

		done:   make(chan struct{}),
		ticker: time.NewTicker(plainFrame),
	}
}

func (fe *frontendPlain) SetSidebarContent(SidebarSection) {}

func (fe *frontendPlain) SetStatusLine(StatusLineData) {}

func (fe *frontendPlain) GetLLMTokenMetrics() *dagui.LLMTokenMetrics {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return fe.db.LLMTokenMetrics
}

func (fe *frontendPlain) Shell(ctx context.Context, handler ShellHandler) {
	fmt.Fprintln(fe.output.Writer(), "Shell not supported in plain mode")
}

func (fe *frontendPlain) SetCloudURL(ctx context.Context, url string, msg string, logged bool) {
	if fe.OpenWeb {
		if err := browser.OpenURL(url); err != nil {
			slog.Warn("failed to open URL", "url", url, "err", err)
		}
	}
	if fe.Silent {
		return
	}
	fe.addVirtualLog(trace.SpanFromContext(ctx), "cloud", "url", url)

	if cmdContext, ok := FromCmdContext(ctx); ok && cmdContext.printTraceLink {
		if logged {
			fe.msgPreFinalRender.WriteString(traceMessage(fe.profile, url, msg))
		} else if !skipLoggedOutTraceMsg() {
			fe.msgPreFinalRender.WriteString(loggedOutTraceMsg)
		}
	}
}

func (fe *frontendPlain) SetClient(client *dagger.Client) {
}

// addVirtualLog attaches a fake log row to a given span
func (fe *frontendPlain) addVirtualLog(span trace.Span, name string, fields ...string) {
	if !span.SpanContext().SpanID().IsValid() {
		return
	}

	fe.mu.Lock()
	defer fe.mu.Unlock()

	line := name
	for i := 0; i+1 < len(fields); i += 2 {
		line += " " + fe.output.String(fields[i]+"=").Faint().String() + fields[i+1]
	}

	spanID := dagui.SpanID{SpanID: span.SpanContext().SpanID()}
	spanDt, ok := fe.data[spanID]
	if !ok {
		spanDt = &spanData{}
		fe.data[spanID] = spanDt
	}
	spanDt.logs = append(spanDt.logs, logLine{newCursorBuffer([]byte(line)), time.Now()})
	fe.changed = true
}

func (fe *frontendPlain) Run(ctx context.Context, opts dagui.FrontendOpts, run func(context.Context) (cleanups.CleanupF, error)) error {
	if opts.TooFastThreshold == 0 {
		opts.TooFastThreshold = 100 * time.Millisecond
	}
	if fe.silent {
		opts.Silent = true
	}
	fe.FrontendOpts = opts

	if !fe.Silent {
		go func() {
		loop:
			for {
				select {
				case <-fe.ticker.C:
				case <-fe.done:
					break loop
				case <-ctx.Done():
					break loop
				}

				if pause := plainPause(fe.render()); pause > plainFrame {
					select {
					case <-time.After(pause):
					case <-fe.done:
						break loop
					case <-ctx.Done():
						break loop
					}
				}
			}
			fe.render()
		}()
	}

	cleanup, runErr := run(ctx)
	if cleanup != nil {
		runErr = errors.Join(runErr, cleanup())
	}
	if failure := outputDrainFailure(runErr); failure != nil {
		return failure
	}

	if _, ok := renderQuietError(fe.output.Writer(), runErr); ok {
		fe.db.WriteDot(opts.DotOutputFilePath, opts.DotFocusField, opts.DotShowInternal)
		return normalizeFrontendExit(runErr, fe.db)
	}

	fe.finalRender()

	fe.db.WriteDot(opts.DotOutputFilePath, opts.DotFocusField, opts.DotShowInternal)

	return normalizeFrontendExit(runErr, fe.db)
}

func (fe *frontendPlain) HandlePrompt(ctx context.Context, _, prompt string, dest any) error {
	return resolveInteraction(prompt, dest)
}

// resolveInteraction asks prompt on the terminal, answered into dest. Only
// its last line is the prompt proper: go-interact puts a terminal in raw mode
// while it reads, where the other lines would print as a staircase (a bare
// newline does not return to the first column), so they are printed before.
func resolveInteraction(prompt string, dest any) error {
	prompt = strings.TrimRight(prompt, "\n")
	interaction := interact.NewInteraction(prompt)
	if i := strings.LastIndex(prompt, "\n"); i >= 0 {
		if _, err := fmt.Fprintln(interaction.Output, prompt[:i]); err != nil {
			return err
		}
		interaction.Prompt = prompt[i+1:]
	}
	return interaction.Resolve(dest)
}

func (fe *frontendPlain) HandleForm(ctx context.Context, form *huh.Form) error {
	return runStreamForm(ctx, form)
}

func (fe *frontendPlain) Opts() *dagui.FrontendOpts {
	return &fe.FrontendOpts
}

func (fe *frontendPlain) SetVerbosity(n int) {
	fe.mu.Lock()
	fe.Opts().Verbosity = n
	fe.changed = true
	fe.mu.Unlock()
}

func (fe *frontendPlain) SetTelemetryError(err error) {
	fe.telemetryError.Store(&err)
}

func (fe *frontendPlain) SetPrimary(spanID dagui.SpanID) {
	fe.mu.Lock()
	fe.db.SetPrimarySpan(spanID)
	fe.ZoomedSpan = spanID
	fe.FocusedSpan = spanID
	fe.changed = true
	fe.mu.Unlock()
}

// FoldReplay folds the spans the view doesn't show while a trace is read back.
// A view showing internal and encapsulated spans (-vv) shows the trace nearly
// whole: folding would hold no less, and reading each span back costs far more
// than keeping it.
func (fe *frontendPlain) FoldReplay(trace dagui.TraceID) func([]*tracepb.ResourceSpans) {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if fe.Silent || fe.DotOutputFilePath != "" || fe.Verbosity >= dagui.ShowInternalVerbosity {
		// silent renders no view, and the graph draws every span
		return nil
	}
	fe.replay = newViewFold(fe.db, trace)
	return func(batch []*tracepb.ResourceSpans) {
		fe.mu.Lock()
		defer fe.mu.Unlock()
		fe.replay.observe(batch)
	}
}

func (fe *frontendPlain) RevealAllSpans() {
	fe.mu.Lock()
	// a view of every span shows what the fold would hide
	fe.replay.unfold()
	fe.FrontendOpts.ZoomedSpan = dagui.SpanID{}
	fe.changed = true
	fe.mu.Unlock()
}

func (fe *frontendPlain) Background(cmd ExecCommand, raw bool) error {
	return fmt.Errorf("running shell without the TUI is not supported")
}

func (fe *frontendPlain) Shutdown(ctx context.Context) error {
	fe.doneOnce.Do(func() {
		fe.ticker.Stop()
		close(fe.done)
	})
	return fe.db.Shutdown(ctx)
}

func (fe *frontendPlain) SpanExporter() sdktrace.SpanExporter {
	return plainSpanExporter{fe}
}

type plainSpanExporter struct {
	*frontendPlain
}

func (fe plainSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	fe.changed = true

	if err := fe.db.ExportSpans(ctx, spans); err != nil {
		return err
	}
	if fe.silent {
		// nothing is printed per span: the text parked for a digest that
		// reached its creator is in the primary span's output already
		// (DB.PrimaryLogs)
		for _, span := range spans {
			fe.db.DrainResolvedLogs(dagui.SpanID{SpanID: span.SpanContext().SpanID()})
		}
		return nil
	}

	if fe.Debug {
		spanIDs := make([]string, len(spans))
		for i, span := range spans {
			spanIDs[i] = span.SpanContext().SpanID().String()
		}
	}

	fe.replay.exported(spans)
	fe.replay.startFoldingOnRoot()

	for _, span := range spans {
		spanID := dagui.SpanID{SpanID: span.SpanContext().SpanID()}

		spanDt, ok := fe.data[spanID]
		if fe.db.Fold().IsFolded(spanID) {
			if !fe.testSummaryMayShow(spanID) {
				delete(fe.testLogs, spanID)
			}
			// nothing is known of a folded span until it's read back to be
			// rendered (see renderRow)
			if !ok {
				continue
			}
		}
		if !ok {
			spanDt = &spanData{}
			fe.data[spanID] = spanDt
		}

		// NOTE: assign parent ID unconditionally in case it was initialized at
		// a time that we didn't have it (i.e. from a log)
		spanDt.parentID = dagui.SpanID{SpanID: span.Parent().SpanID()}

		spanDt.ready = true

		if logs := fe.db.DrainResolvedLogs(spanID); len(logs) > 0 {
			fe.appendLogs(spanID, logs)
		}
		if !fe.testSummaryMayShow(spanID) {
			delete(fe.testLogs, spanID)
		}
	}
	return nil
}

// testSummaryMayShow is the shared testSummaryMayShow, knowing that a folded
// span is no test.
func (fe *frontendPlain) testSummaryMayShow(spanID dagui.SpanID) bool {
	if fold := fe.db.Fold(); fold.IsFolded(spanID) {
		return fold.FoldedRunning(spanID)
	}
	return testSummaryMayShow(fe.db, spanID)
}

func (fe *frontendPlain) LogExporter() sdklog.Exporter {
	return plainLogExporter{fe}
}

type plainLogExporter struct {
	*frontendPlain
}

func (fe plainLogExporter) Export(ctx context.Context, logs []sdklog.Record) error {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	fe.changed = true

	if fe.silent {
		// nothing is printed per span: no record is rendered
		return fe.db.LogExporter().Export(ctx, logs)
	}

	fe.replay.beforeLogs(logs)
	logs = fe.db.IngestLogs(logs)
	for _, record := range logs {
		// Check if this log is marked as verbose
		isVerbose := false
		record.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key == telemetry.LogsVerboseAttr {
				isVerbose, _ = dagui.LogValueBool(kv.Value)
				return !isVerbose
			}
			return true // continue walking
		})

		// Skip verbose logs in the plain frontend
		if isVerbose {
			continue
		}

		spanID := fe.db.LogTargetSpanID(record)
		if !spanID.IsValid() {
			continue
		}

		fe.appendLogs(spanID, []sdklog.Record{record})
	}
	return nil
}

func (fe *frontendPlain) appendLogs(spanID dagui.SpanID, records []sdklog.Record) {
	if fe.testSummaryMayShow(spanID) {
		appendTestSummaryLogRecords(fe.testLogs, fe.profile, spanID, records)
	}

	spanDt, ok := fe.data[spanID]
	if !ok {
		spanDt = &spanData{}
		fe.data[spanID] = spanDt
	}

	for _, record := range records {
		body, ok := dagui.LogBodyString(record)
		if !ok || body == "" {
			// NOTE: likely just indicates EOF (stdio.eof=true attr); either way we
			// want to avoid giving it its own line.
			continue
		}

		lines := strings.SplitAfter(body, "\n")
		for _, line := range lines {
			if line == "" {
				continue
			}

			hasNewline := line[len(line)-1] == '\n'
			if hasNewline {
				line = line[:len(line)-1]
			}

			if spanDt.logsPending && len(spanDt.logs) > 0 {
				spanDt.logs[len(spanDt.logs)-1].line.Write([]byte(line))
				spanDt.logs[len(spanDt.logs)-1].time = record.Timestamp()
			} else {
				spanDt.logs = append(spanDt.logs, logLine{
					line: newCursorBuffer([]byte(line)),
					time: record.Timestamp(),
				})
			}

			spanDt.logsPending = !hasNewline
		}
	}
}

func (fe *frontendPlain) ForceFlush(context.Context) error {
	return nil
}

func (fe *frontendPlain) MetricExporter() sdkmetric.Exporter {
	return PlainFrontendMetricExporter{fe}
}

type PlainFrontendMetricExporter struct {
	*frontendPlain
}

func (fe PlainFrontendMetricExporter) Export(ctx context.Context, resourceMetrics *metricdata.ResourceMetrics) error {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	fe.changed = true

	return fe.db.MetricExporter().Export(ctx, resourceMetrics)
}

func (fe PlainFrontendMetricExporter) Temporality(ik sdkmetric.InstrumentKind) metricdata.Temporality {
	return fe.db.Temporality(ik)
}

func (fe PlainFrontendMetricExporter) Aggregation(ik sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return fe.db.Aggregation(ik)
}

func (fe PlainFrontendMetricExporter) ForceFlush(context.Context) error {
	return nil
}

// render prints what changed since the last frame, returning how long that
// took, the wait for the lock apart.
func (fe *frontendPlain) render() time.Duration {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if !fe.changed {
		return 0
	}
	fe.changed = false
	began := time.Now()
	fe.renderProgress()
	return time.Since(began)
}

func (fe *frontendPlain) finalRender() {
	fe.mu.Lock()
	defer fe.mu.Unlock()

	stderr := fe.output.Writer()
	if !fe.Silent {
		// disable context holds, for this final render of *everything*
		fe.contextHold = 0
		fe.renderProgress()
	}
	if fe.idx > 0 {
		// if we rendered anything, leave a newline
		fmt.Fprintln(stderr)
	}
	if !fe.Silent && fe.renderFinalTests() {
		fmt.Fprintln(stderr)
	}

	var telemetryErr error
	if p := fe.telemetryError.Load(); p != nil {
		telemetryErr = *p
	}
	handleTelemetryErrorOutput(stderr, fe.output, telemetryErr)

	if fe.msgPreFinalRender.Len() > 0 {
		fmt.Fprintln(stderr, "\n"+fe.msgPreFinalRender.String()+"\n")
	}
	renderPrimaryOutput(stderr, fe.db, false)
}

func (fe *frontendPlain) renderFinalTests() bool {
	view := fe.db.TestView()
	if !view.HasTests() {
		return false
	}
	tv := &TestView{
		Profile:         fe.profile,
		AgentStyle:      agentStyle(fe.Opts()),
		Logs:            fe.testLogs,
		SummaryLogLines: -1,
	}
	for _, line := range tv.renderTestSummaryLines(fe.output, view, 80, finalTestViewHeight(tv)) {
		fmt.Fprintln(fe.output, line)
	}
	return true
}

func (fe *frontendPlain) renderProgress() {
	rowsView := fe.db.RowsView(fe.FrontendOpts)
	for fe.replay.expandShown(rowsView) {
		rowsView = fe.db.RowsView(fe.FrontendOpts)
	}

	// quickly sanity check the context - if a span from it has gone missing
	// from the db, or has been marked as passthrough, it will no longer appear
	// in the logs row!
	if len(fe.lastContext) > 0 {
		newLock := dagui.SpanID{}
		for _, spanID := range fe.lastContext {
			span, ok := fe.db.Spans.Map[spanID]
			if !ok || !span.Passthrough {
				// pass the lock to the last most-valid span
				break
			}

			newLock = span.ID

			if spanID == fe.lastContextLock {
				// don't accidentally lock further in the context than we were before
				break
			}
		}
		fe.lastContextLock = newLock
	}

	for _, row := range rowsView.Body {
		fe.renderRow(row)
	}
}

func (fe *frontendPlain) renderRow(tree *dagui.TraceTree) {
	span := tree.Span
	spanDt := fe.data[span.ID]
	if fe.replay != nil && span.Received && (spanDt == nil || !spanDt.ready) {
		// a span read back reached the DB without being exported here
		spanDt = fe.readBack(span)
	}
	if spanDt == nil {
		slog.Warn("spanDt is nil", "id", span.ID.String())
		return
	}
	if !spanDt.ready {
		// don't render! this span hasn't been exported yet
		return
	}

	if !spanDt.started {
		// render! this span has just started
		depth, ok := fe.renderContext(tree)
		if !ok {
			return
		}
		fe.renderStep(span, depth, false)
		fe.renderLogs(tree, depth)
		spanDt.started = true
	}

	// render all the children - it's important that we render the children
	// details first to avoid unnecessary context switches
	//
	// The plain frontend prints every span as it goes, collapsed or not, so
	// it builds every tree the view holds.
	for _, child := range tree.ChildTrees() {
		fe.renderRow(child)
	}

	if len(spanDt.logs) > 0 {
		lastVertex := fe.lastVertex()
		depth, ok := fe.renderContext(tree)
		if !ok {
			return
		}
		if tree.Span.ID != lastVertex {
			fe.renderStep(span, depth, spanDt.ended)
		}
		fe.renderLogs(tree, depth)
	}
	// An ended check has finished, whatever still runs beneath it.
	if !spanDt.ended && (span.CheckEnded() || !tree.IsRunningOrChildRunning) {
		// render! this span has finished
		// this renders last, so that we have the chance to render logs and
		// finished children first - this ensures we get a LIFO structure
		// to the logs which makes them easier to read
		depth, ok := fe.renderContext(tree)
		if !ok {
			return
		}
		fe.renderStep(span, depth, true)
		spanDt.ended = true

		// nothing else *should* happen with this step, so we can switch
		// context to the parent
		if tree.Parent == nil {
			fe.lastContextLock = dagui.SpanID{}
		} else {
			fe.lastContextLock = tree.Parent.Span.ID
		}
	}
}

// readBack is what ExportSpans does of a span, for one the DB read back.
func (fe *frontendPlain) readBack(span *dagui.Span) *spanData {
	spanDt, ok := fe.data[span.ID]
	if !ok {
		spanDt = &spanData{}
		fe.data[span.ID] = spanDt
	}
	spanDt.parentID = span.ParentID
	spanDt.ready = true
	if logs := fe.db.DrainResolvedLogs(span.ID); len(logs) > 0 {
		fe.appendLogs(span.ID, logs)
	}
	return spanDt
}

func (fe *frontendPlain) renderStep(span *dagui.Span, depth int, done bool) {
	spanDt := fe.data[span.ID]
	if spanDt.idx == 0 {
		fe.idx++
		spanDt.idx = fe.idx
	}
	if fe.replay == nil {
		fe.writeStep(fe.output, span, spanDt, depth, done)
		return
	}
	if done {
		fe.replay.breakdown(span)
	}
	for {
		var step strings.Builder
		fe.writeStep(NewOutput(&step, termenv.WithProfile(fe.output.Profile)), span, spanDt, depth, done)
		// again if it named calls of spans that were folded
		if !fe.replay.readAsked() {
			fmt.Fprint(fe.output, step.String())
			return
		}
	}
}

func (fe *frontendPlain) writeStep(out *termenv.Output, span *dagui.Span, spanDt *spanData, depth int, done bool) {
	r := newRenderer(fe.db, plainMaxLiteralLen, fe.FrontendOpts, true)

	prefix := fe.stepPrefix(span, spanDt)
	fmt.Fprint(out, prefix)
	r.indent(out, depth)
	if spanCall := span.Call(); spanCall != nil {
		call := &callpbv1.Call{
			Field:          spanCall.Field,
			Args:           spanCall.Args,
			Type:           spanCall.Type,
			ReceiverDigest: spanCall.ReceiverDigest,
		}
		if done {
			call.Args = nil
			call.Type = nil
		}
		r.renderCall(out, nil, call, prefix, false, depth-1, span.Internal, nil, false)
	} else {
		r.renderSpan(out, nil, span.Name)
	}
	if done {
		if span.IsFailedOrCausedFailure() {
			fmt.Fprint(out, out.String(" ERROR").Foreground(termenv.ANSIRed))
		} else if span.IsCached() {
			fmt.Fprint(out, out.String(" CACHED").Foreground(termenv.ANSIBlue))
		} else {
			fmt.Fprint(out, out.String(" DONE").Foreground(termenv.ANSIGreen))
		}
		hb := span.TimeBreakdown(time.Now())
		var durText string
		if hb.Material {
			// the time the op actually spent executing; note where the
			// rest went since a log line can't be hovered
			durText = dagui.FormatDuration(hb.Self)
			if hb.DominantLabel != "" {
				durText += ", waited on " + hb.DominantLabel
			}
		} else {
			durText = dagui.FormatDuration(span.ActiveDuration(time.Now()))
		}
		fmt.Fprint(out, out.String(fmt.Sprintf(" [%s]", durText)).Foreground(termenv.ANSIBrightBlack))
		r.renderMetrics(out, span)

		if span.IsFailed() && span.Status.Description != "" {
			fmt.Fprintln(out)
			fmt.Fprint(out, prefix)
			r.indent(out, depth)
			// print error description above it
			fmt.Fprintf(out,
				out.String("! %s").Foreground(termenv.ANSIYellow).String(),
				span.Status.Description,
			)
		}
	}
	fmt.Fprintln(out)
}

func (fe *frontendPlain) renderLogs(row *dagui.TraceTree, depth int) {
	out := fe.output

	span := row.Span
	spanDt := fe.data[span.ID]

	r := newRenderer(fe.db, plainMaxLiteralLen, fe.FrontendOpts, true)

	prefix := fe.stepPrefix(span, spanDt)

	var logs []logLine
	if spanDt.logsPending && len(spanDt.logs) > 0 && row.IsRunningOrChildRunning {
		logs = spanDt.logs[:len(spanDt.logs)-1]
		spanDt.logs = spanDt.logs[len(spanDt.logs)-1:]
	} else {
		logs = spanDt.logs
		spanDt.logs = nil
	}

	for _, logLine := range logs {
		fmt.Fprint(out, prefix)
		r.indent(fe.output, depth)

		if !logLine.time.IsZero() {
			duration := dagui.FormatDuration(logLine.time.Sub(span.StartTime))
			fmt.Fprint(out, out.String(fmt.Sprintf("[%s] ", duration)).Foreground(termenv.ANSIBrightBlack))
		}
		pipe := out.String("|").Foreground(termenv.ANSIBrightBlack)
		fmt.Fprintln(out, pipe, strings.TrimSuffix(logLine.line.String(), "\n"))
	}
}

func (fe *frontendPlain) stepPrefix(span *dagui.Span, dt *spanData) string {
	prefix := fe.output.String(fmt.Sprintf("%-4d: ", dt.idx)).Foreground(termenv.ANSIBrightMagenta).String()
	if fe.Debug {
		prefix += fe.output.String(fmt.Sprintf("%s: ", span.ID.String())).Foreground(termenv.ANSIBrightBlack).String()
	}
	return prefix
}

func (fe *frontendPlain) renderContext(row *dagui.TraceTree) (int, bool) {
	now := time.Now()

	if row.Span.ID == fe.lastVertex() {
		// this is the last vertex we rendered, we're already in the right
		// context: attempt to renew the lock and return
		if now.Sub(fe.lastContextStartTime) < fe.contextHoldMax {
			fe.lastContextLock = fe.lastVertex()
			fe.lastContextTime = now
			return fe.lastContextDepth, true
		}
	}

	// determine the current context
	switchContext := fe.lastContextLock.IsValid()
	currentContext := []*dagui.TraceTree{}
	for parent := row; parent != nil; parent = parent.Parent {
		if switchContext && parent.Span.ID == fe.lastContextLock {
			// this span is a child to the last context
			switchContext = false
		}
		currentContext = append(currentContext, parent)
	}
	slices.Reverse(currentContext)

	if switchContext {
		// this context is not directly related to the last one, so we need to
		// context-switch
		if now.Sub(fe.lastContextTime) < fe.contextHold {
			// another context still has an exclusive hold; try again on a
			// later frame
			fe.changed = true
			return 0, false
		}
	}

	// insert whitespace when changing top-most context span
	if len(fe.lastContext) > 0 && len(currentContext) > 0 && currentContext[0].Span.ID != fe.lastContext[0] {
		fmt.Fprintln(fe.output)
	}

	// render the context
	depth := 0
	for _, i := range sampleContext(currentContext) {
		call := currentContext[i]

		show := true
		if i < len(fe.lastContext) {
			show = call.Span.ID != fe.lastContext[i]
		}
		if show {
			fe.renderStep(call.Span, depth, false)
		}
		depth += 1
	}

	fe.lastContext = make([]dagui.SpanID, 0, len(currentContext))
	for _, row := range currentContext {
		fe.lastContext = append(fe.lastContext, row.Span.ID)
	}
	fe.lastContextLock = fe.lastVertex()
	fe.lastContextDepth = depth
	fe.lastContextStartTime = now
	fe.lastContextTime = now
	return depth, true
}

func (fe *frontendPlain) lastVertex() dagui.SpanID {
	if len(fe.lastContext) == 0 {
		return dagui.SpanID{}
	}
	return fe.lastContext[len(fe.lastContext)-1]
}

// sampleContext selects vertices from a row context to display
func sampleContext(rows []*dagui.TraceTree) []int {
	if len(rows) == 0 {
		return nil
	}

	// don't ever sample the current row
	rows = rows[:len(rows)-1]
	if len(rows) == 0 {
		return nil
	}

	// NB: break glass for all the context
	// all := make([]int, len(rows))
	// for i := range rows {
	// 	all[i] = i
	// }
	// return all

	result := []int{}

	// find the first call
	for i := range len(rows) {
		row := rows[i]
		result = append(result, i)
		if row.Span.Call() != nil {
			break
		}
	}
	// iterate backwards to find the last call
	for i := len(rows) - 1; i > result[len(result)-1]; i-- {
		row := rows[i]
		if row.Span.Call() != nil {
			result = append(result, i)
			break
		}
	}

	return result
}
