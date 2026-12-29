package idtui

import (
	"context"

	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// ReplayFrontend is a frontend that can read a whole trace back without
// holding all of its spans.
type ReplayFrontend interface {
	Frontend
	// FoldReplay is called before the trace is read into the frontend. It
	// returns what is to be given each batch of the trace's spans ahead of
	// the frontend's SpanExporter, or nil if the frontend needs them all.
	FoldReplay(trace dagui.TraceID) func([]*tracepb.ResourceSpans)
}

var (
	_ ReplayFrontend = (*frontendLogs)(nil)
	_ ReplayFrontend = (*frontendDots)(nil)
	_ ReplayFrontend = (*frontendPlain)(nil)
)

// replayFold keeps the memory of a frontend that prints a trace as it reads it
// back from growing with the trace's spans. Its DB folds those that can't print
// (dagui.WithFold), and reads one back from a compressed copy of the trace if
// it turns out it can.
//
// The logs and dots frontends print a span only where it shows in the trace
// under parents that all show (streamsSpan). So the children of every span of
// which that holds are retained, and a folded span is one that can't print: a
// parent of it is hidden or encapsulates it. A change that shows such a parent
// reads its children back.
//
// The plain frontend prints every span of its view instead, placed as the view
// places them (newViewFold): what it shows is expanded as it's rendered.
//
// A nil *replayFold folds nothing, and every method accepts one.
type replayFold struct {
	db    *dagui.DB
	opts  *dagui.FrontendOpts
	trace dagui.TraceID
	store replayStore
	// folding is whether spans fold yet: dots keeps them all until the run
	// has succeeded.
	folding bool
	// load lists the folded spans the DB asked to have read back.
	load []dagui.SpanID
	// changed lists the DB's spans to look at again, queued their set.
	changed []*dagui.Span
	queued  map[*dagui.Span]bool
	// seen is what was last made of each span.
	seen map[dagui.SpanID]replayState
}

// replayState is what decides which of the spans beneath a span can print.
type replayState struct {
	// open: its children show if they show themselves.
	open bool
	// failed: an encapsulating parent shows its children once it failed.
	failed bool
}

// newReplayFold folds db's spans of trace, from now on or, unless folding,
// from startFolding on.
func newReplayFold(db *dagui.DB, opts *dagui.FrontendOpts, trace dagui.TraceID, folding bool) *replayFold {
	r := &replayFold{
		db:      db,
		opts:    opts,
		trace:   trace,
		folding: folding,
		queued:  map[*dagui.Span]bool{},
		seen:    map[dagui.SpanID]replayState{},
	}
	db.StartFold(dagui.FoldOptions{
		// Tests and the like are in the reports wherever they sit, and
		// progress shows a span that would be hidden. A failed span shows
		// however deep.
		Retain: func(span dagui.FoldSpan) bool {
			return span.SurfacedKind() || span.Progress()
		},
		RetainFailed: true,
		NoWaits:      true,
		// A full DB keeps what it first made of a receiver, the guess made
		// before the receiver arrived included. What a rendering asked about
		// may be folded, so it is read back and rendered again (readAsked).
		CacheCalls: true,
		Idle:       func() bool { return !r.folding },
		Foldable:   func(id dagui.TraceID) bool { return id == trace },
		Load:       func(ids []dagui.SpanID) { r.load = append(r.load, ids...) },
		Updated:    r.look,
	})
	return r
}

// newViewFold folds db's spans of trace for a frontend that renders every span
// of a view and reads back what a view and a row need as it renders them
// (expandShown, breakdown). It folds from startFoldingOnRoot on.
func newViewFold(db *dagui.DB, trace dagui.TraceID) *replayFold {
	r := &replayFold{db: db, trace: trace}
	db.StartFold(dagui.FoldOptions{
		// As newReplayFold, and where else a view places a span than beneath
		// its parent: by what caused it, or revealed.
		Retain: func(span dagui.FoldSpan) bool {
			return span.SurfacedKind() || span.Progress() || span.CauseLinks() || span.Reveal()
		},
		RetainFailed: true,
		NoWaits:      true,
		CacheCalls:   true,
		Idle:         func() bool { return !r.folding },
		Foldable:     func(id dagui.TraceID) bool { return id == trace },
		// at once, so that the DB has a span when it links one to it
		Load: r.read,
	})
	return r
}

// startFoldingOnRoot starts folding once the trace's primary span has arrived:
// until a view can be zoomed on it, it lists spans wherever they are.
func (r *replayFold) startFoldingOnRoot() {
	if r == nil || r.folding {
		return
	}
	root := r.db.Spans.Map[r.db.PrimarySpan]
	r.folding = root != nil && root.Received && root.TraceID == r.trace
}

// expandShown reads back what a view may show beneath what it shows, and what
// building it looked up, reporting whether it read anything: the view is then
// to be built again.
func (r *replayFold) expandShown(view *dagui.RowsView) bool {
	if r == nil {
		return false
	}
	read := r.db.Fold().ExpandShown(view)
	r.settle()
	return r.readAsked() || read
}

// breakdown reads back what span's time breakdown draws on.
func (r *replayFold) breakdown(span *dagui.Span) {
	if r == nil {
		return
	}
	for more := true; more; {
		more = r.db.Fold().RetainBreakdown(span)
		r.settle()
	}
}

// startFoldingOnSuccess starts folding once the trace's primary span has
// completed successfully: the report of a failed run shows any span.
func (r *replayFold) startFoldingOnSuccess() {
	if r == nil || r.folding {
		return
	}
	root := r.db.Spans.Map[r.db.PrimarySpan]
	if root == nil || !root.Received || root.TraceID != r.trace || root.IsRunning() || root.IsFailedOrCausedFailure() {
		return
	}
	r.folding = true
	for _, span := range r.db.Spans.Order {
		r.look(span)
	}
	r.settle()
}

// observe keeps a batch of the trace's spans, ahead of the DB's ingesting it.
func (r *replayFold) observe(batch []*tracepb.ResourceSpans) {
	if r == nil {
		return
	}
	// until it folds, every span is retained as it arrives, and none is read
	// back
	if r.folding {
		if err := r.store.add(batch); err != nil {
			// what isn't stored can't be read back
			slog.Warn("failed to store spans, so keeping them all", "error", err)
			r.unfold()
			r.trace = dagui.TraceID{}
			return
		}
	}
	// A span that resumes an output is one with a cause too, which the fold
	// can't tell from its stub. It is linked to the creator of the output
	// that started last among those the DB holds: hold them all.
	resumes, outputs := resumedOutputs(batch)
	for _, output := range outputs {
		r.db.Fold().RetainCreators(output)
	}
	if r.folding {
		// until then every span is retained as it arrives
		r.db.Fold().Retain(resumes...)
	}
	r.settle()
}

// resumedOutputs returns the spans of a batch that resume an output, and the
// outputs they resume.
func resumedOutputs(batch []*tracepb.ResourceSpans) (spans []dagui.SpanID, outputs []string) {
	for _, resource := range batch {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				for _, attr := range span.GetAttributes() {
					if attr.GetKey() == telemetryattrs.UIResumeOutputAttr {
						spans = append(spans, dagui.SpanID{SpanID: replayKey(span)})
						outputs = append(outputs, attr.GetValue().GetStringValue())
					}
				}
			}
		}
	}
	return spans, outputs
}

// exported catches up with a batch of spans the DB ingested.
func (r *replayFold) exported(spans []sdktrace.ReadOnlySpan) {
	if r == nil {
		return
	}
	// The DB reads a parent it hasn't received as a span of its own, which
	// shows, so its children may too. A parent that came later in the same
	// batch is not missed.
	fold := r.db.Fold()
	for _, span := range spans {
		if parent, ok := fold.MissingParent(dagui.SpanID{SpanID: span.SpanContext().SpanID()}); ok {
			fold.Expand(parent)
		}
	}
	r.settle()
}

// beforeLogs reads back the spans a batch of log records may be routed to: a
// record naming a digest goes to the creator of it that started last.
func (r *replayFold) beforeLogs(records []sdklog.Record) {
	if r == nil {
		return
	}
	for _, record := range records {
		record.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key != telemetry.DagDigestAttr {
				return true
			}
			if digest, ok := dagui.LogValueString(kv.Value); ok {
				r.db.Fold().RetainCreators(digest)
			}
			return false
		})
	}
	r.settle()
}

// readAsked reads back the folded spans that rendering looked up by digest,
// reporting whether it looked any up: what was rendered is then to be rendered
// again, and only then does it keep what it made of them (CacheCalls).
func (r *replayFold) readAsked() bool {
	if r == nil || !r.db.Fold().Asked() {
		return false
	}
	r.db.Fold().RetainAsked()
	r.settle()
	return true
}

// resolved decides what shows, again for as long as deciding looks up spans
// that were folded: a creator it can't find would not hide what it hides.
func (r *replayFold) resolved(decide func() bool) bool {
	for {
		got := decide()
		if !r.readAsked() {
			return got
		}
	}
}

// unfold reads every folded span back and folds no more, for a report that may
// show any of them.
func (r *replayFold) unfold() {
	// what never folded dropped nothing
	if r == nil || !r.folding {
		return
	}
	r.folding = false
	r.db.Fold().Retain(r.store.folded(r.db.Fold())...)
	r.settle()
	// the spans read while folding had their waits dropped
	r.db.RegisterWaitTargets()
}

// look queues a span to be evaluated.
func (r *replayFold) look(span *dagui.Span) {
	if r.folding && !r.queued[span] {
		r.queued[span] = true
		r.changed = append(r.changed, span)
	}
}

// settle retains what the DB's changes made printable, and reads back what it
// retained, until neither brings more.
func (r *replayFold) settle() {
	if r == nil {
		return
	}
	for {
		// evaluating queues more
		for i := 0; i < len(r.changed); i++ {
			span := r.changed[i]
			delete(r.queued, span)
			r.evaluate(span)
		}
		r.changed = r.changed[:0]
		if len(r.load) == 0 {
			return
		}
		ids := r.load
		r.load = nil
		r.read(ids)
	}
}

// read reads folded spans back into the DB.
func (r *replayFold) read(ids []dagui.SpanID) {
	spans, err := r.store.read(ids)
	if err == nil {
		err = r.db.ExportSpans(dagui.FoldFill(context.Background()), spans)
	}
	if err != nil {
		slog.Warn("failed to read spans back", "error", err)
	}
}

func (r *replayFold) evaluate(span *dagui.Span) {
	if !span.Received {
		return
	}
	state := replayState{
		open:   !span.Encapsulate && r.opts.ShouldShow(r.db, span) && parentsStream(r.db, r.opts, span),
		failed: span.IsFailed(),
	}
	was, ok := r.seen[span.ID]
	if ok && was == state {
		return
	}
	r.seen[span.ID] = state
	for _, child := range span.ChildSpans.Spans() {
		r.look(child)
	}
	if state.open && !was.open {
		r.db.Fold().Expand(span.ID)
	}
}
