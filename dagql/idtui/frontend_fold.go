package idtui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/muesli/termenv"
	"github.com/vito/tuist"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/slog"
)

// NoFoldEnv turns fold-on-ingest off for the live CLI: set, its frontend
// keeps every span it receives in full, as before.
const NoFoldEnv = "DAGGER_NO_FOLD"

// SpanQueryFunc reads the newest snapshots of spans from the store of the
// live session that streams them. An error wrapping ErrSpanStoreGone says
// the store can't answer again, e.g. the session ended.
type SpanQueryFunc func(ctx context.Context, ids []dagui.SpanID) ([]sdktrace.ReadOnlySpan, error)

// ErrSpanStoreGone reports a span store gone for good: what's folded can't
// be read back anymore.
var ErrSpanStoreGone = errors.New("span store gone")

// foldGoneReason says why folded spans can't be read back, once they can't,
// unless SpanStoreGone gave a reason.
const foldGoneReason = "session ended"

// FoldFrontend is a frontend whose DB folds the spans it doesn't render
// (dagui.WithFold), reading them back from the live session on demand.
type FoldFrontend interface {
	// SetSpanQuery starts folding the live session's trace: from then on,
	// the spans of trace arriving that the frontend doesn't render are
	// folded, and read back with query when a row is expanded over them,
	// zoomed into or searched for. Until it's called, and for other traces
	// (e.g. one a resumed agent session loads), every span is retained.
	SetSpanQuery(trace dagui.TraceID, query SpanQueryFunc)
	// SettleFold reads back the folded spans the final render shows, while
	// the session can still answer: call it before the session closes.
	SettleFold(ctx context.Context)
	// SpanStoreGone tells the frontend that what it folded can't be read
	// back anymore, as a query answering ErrSpanStoreGone does: the view
	// says so, with reason, where it would show folded spans, and nothing
	// folds after.
	SpanStoreGone(reason string)
}

// foldQueryTimeout bounds a read of folded spans.
const foldQueryTimeout = 30 * time.Second

// foldReadBackoff is the first wait before a failed read of folded spans is
// asked again; each further failure doubles it, up to 10s.
var foldReadBackoff = 250 * time.Millisecond

// foldSearchLimit bounds the folded spans a name search reads back: past
// it, the match count says it's a lower bound.
var foldSearchLimit = 1000

// foldSettleRounds bounds SettleFold's rounds: each reads back the
// children of the rows the last showed expanded.
const foldSettleRounds = 16

// liveFold is the live CLI's side of a folding DB.
type liveFold struct {
	fe *frontendPretty
	// query reads folded spans of trace back; nil until the session serves
	// span queries, and until then nothing folds (retain).
	trace dagui.TraceID
	query SpanQueryFunc
	// inflight counts the reads not dispatched yet; idle is closed when
	// there are none.
	mu       sync.Mutex
	inflight int
	idle     chan struct{}
	// reading marks a read under way; queued holds the spans asked for
	// meanwhile, by queuedReads loads, which the next round trip reads
	// together: one at a time, so a burst of promotions is few round
	// trips, not one per batch at once.
	reading     bool
	queued      []dagui.SpanID
	queuedReads int
	// Reads counts the round trips, ReadSpans the spans asked in them.
	Reads, ReadSpans int
	// gone is set once the store answered ErrSpanStoreGone: nothing is
	// read back from then on, and the view says what that leaves out.
	// goneReason, when set before gone, says why.
	gone       atomic.Bool
	goneReason string
	// settled is set once SettleFold returns in report mode: nothing is
	// read back after.
	settled bool

	// fills holds the read-back spans still to ingest, foldIngestStep at a
	// time, one step per frame, so that a big answer doesn't stall the
	// event loop. fillAwaitsFrame marks a step waiting for the next frame
	// (see frameRendering), fillQueued one dispatched. They're the event
	// loop's.
	fills           []sdktrace.ReadOnlySpan
	fillAwaitsFrame bool
	fillQueued      bool
}

// foldIngestStep bounds the read-back spans the event loop ingests between
// two frames: ingesting a span retained costs far more than folding one,
// and a read-back answer can hold thousands.
var foldIngestStep = 256

// fill ingests read-back spans: on the event loop, a step at a time (see
// fills); without one (report mode), all at once.
func (lf *liveFold) fill(spans []sdktrace.ReadOnlySpan) {
	if lf.fe.reportOnly {
		lf.fe.exportSpansLocked(dagui.FoldFill(context.Background()), spans)
		return
	}
	lf.fills = append(lf.fills, spans...)
	if !lf.fillAwaitsFrame && !lf.fillQueued {
		lf.fillStep()
	}
}

// fillStep ingests the next foldIngestStep read-back spans; the rest wait
// for the next frame.
func (lf *liveFold) fillStep() {
	n := min(len(lf.fills), foldIngestStep)
	step := lf.fills[:n:n]
	lf.fills = lf.fills[n:]
	if len(lf.fills) == 0 {
		lf.fills = nil
	}
	lf.fillAwaitsFrame = len(lf.fills) > 0
	if n > 0 {
		lf.fe.exportSpansLocked(dagui.FoldFill(context.Background()), step)
	}
}

// frameRendering runs as a frame renders: a fill step waiting for it is
// dispatched to run once it's drawn, after the input that came meanwhile.
func (lf *liveFold) frameRendering() {
	if !lf.fillAwaitsFrame {
		return
	}
	lf.fillAwaitsFrame = false
	lf.fillQueued = true
	lf.fe.tui.Dispatch(func() {
		lf.fillQueued = false
		lf.fillStep()
	})
}

// filling reports whether read-back spans wait for a frame to land.
func (lf *liveFold) filling() bool {
	return lf != nil && (len(lf.fills) > 0 || lf.fillQueued)
}

// drainFills ingests every read-back span still waiting, at once: for
// what needs the DB complete (SettleFold).
func (lf *liveFold) drainFills() {
	if len(lf.fills) == 0 {
		return
	}
	spans := lf.fills
	lf.fills = nil
	lf.fillAwaitsFrame = false
	lf.fe.exportSpansLocked(dagui.FoldFill(context.Background()), spans)
}

func (lf *liveFold) end() {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	lf.inflight--
	if lf.inflight == 0 {
		close(lf.idle)
	}
}

// newFolding builds the pretty frontend of the live CLI: its DB folds what it
// doesn't render once the session it runs serves span queries (see
// SetSpanQuery), unless NoFoldEnv is set.
func newFolding(w io.Writer, reportOnly bool) *frontendPretty {
	if os.Getenv(NoFoldEnv) != "" {
		fe := NewWithDB(w, dagui.NewDB())
		fe.reportOnly = reportOnly
		return fe
	}
	db, lf := newFoldingDB()
	fe := NewWithDB(w, db)
	fe.reportOnly = reportOnly
	lf.attach(fe)
	return fe
}

// newFoldingDB builds the DB of a live CLI frontend that folds, to attach
// to the frontend built over it.
func newFoldingDB() (*dagui.DB, *liveFold) {
	lf := &liveFold{}
	db := dagui.NewDB(dagui.WithFold(dagui.FoldOptions{
		Retain:   lf.retain,
		Load:     lf.load,
		Foldable: lf.foldable,
		Asked:    lf.asked,
	}))
	return db, lf
}

func (lf *liveFold) attach(fe *frontendPretty) {
	fe.fold = lf
	lf.fe = fe
}

// retain is the fold policy: everything until the session can read folded
// spans back, then what the live CLI may render -- and everything again once
// nothing can be read back.
func (lf *liveFold) retain(span dagui.FoldSpan) bool {
	return lf.query == nil || lf.gone.Load() || dagui.RetainRendered(span)
}

// foldable folds only the live session's trace: what query reads, while it
// can.
func (lf *liveFold) foldable(trace dagui.TraceID) bool {
	return lf.query != nil && trace == lf.trace && !lf.gone.Load()
}

// load reads back the folded spans the DB retained, asynchronously. It runs
// on the frontend's event loop, as every DB call does. While a read is
// under way, the spans asked for wait to be read with the next.
func (lf *liveFold) load(ids []dagui.SpanID) {
	query := lf.query
	if query == nil {
		return
	}
	lf.mu.Lock()
	defer lf.mu.Unlock()
	if lf.gone.Load() || lf.settled {
		// nothing can read them back (set under mu), or nothing is to
		// (SettleFold)
		return
	}
	if lf.inflight == 0 {
		lf.idle = make(chan struct{})
	}
	lf.inflight++
	lf.queued = append(lf.queued, ids...)
	lf.queuedReads++
	if !lf.reading {
		lf.reading = true
		go lf.read(query)
	}
}

// read reads the queued spans back, until none are. A read that fails is
// asked again, with what was queued since, after a backoff.
func (lf *liveFold) read(query SpanQueryFunc) {
	var failures int
	for {
		lf.mu.Lock()
		ids, reads := lf.queued, lf.queuedReads
		lf.queued, lf.queuedReads = nil, 0
		if reads == 0 {
			lf.reading = false
			lf.mu.Unlock()
			return
		}
		lf.Reads++
		lf.ReadSpans += len(ids)
		lf.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), foldQueryTimeout)
		spans, err := query(ctx, ids)
		cancel()
		if len(spans) > 0 {
			lf.fe.dispatch(func() { lf.fill(spans) })
		}
		if errors.Is(err, ErrSpanStoreGone) {
			// nothing can be read back anymore: stop, and let the view say
			slog.Debug("folded spans can't be read back", "spans", len(ids), "err", err)
			lf.mu.Lock()
			lf.gone.Store(true)
			reads += lf.queuedReads
			lf.queued, lf.queuedReads = nil, 0
			lf.reading = false
			lf.mu.Unlock()
			lf.fe.dispatch(lf.fe.foldGoneLocked)
			for range reads {
				lf.end()
			}
			return
		}
		if err != nil {
			// what it did answer is taken; the DB keeps only the first
			// answer for each span
			slog.Warn("error reading folded spans", "spans", len(ids), "err", err)
			lf.mu.Lock()
			lf.queued = append(ids, lf.queued...)
			lf.queuedReads += reads
			lf.mu.Unlock()
			failures++
			time.Sleep(min(time.Duration(1<<min(failures-1, 6))*foldReadBackoff, 10*time.Second))
			continue
		}
		failures = 0
		// done once dispatched: what's dispatched after runs after it (and
		// the console applies it with its next step)
		for range reads {
			lf.end()
		}
	}
}

// wait blocks until the reads in flight are dispatched for ingestion, or
// ctx ends.
func (lf *liveFold) wait(ctx context.Context) {
	lf.mu.Lock()
	if lf.inflight == 0 {
		lf.mu.Unlock()
		return
	}
	idle := lf.idle
	lf.mu.Unlock()
	select {
	case <-idle:
	case <-ctx.Done():
	}
}

func (fe *frontendPretty) SetSpanQuery(trace dagui.TraceID, query SpanQueryFunc) {
	fe.dispatch(func() {
		if fe.fold != nil {
			fe.fold.trace = trace
			fe.fold.query = query
		}
	})
}

func (fe *frontendPretty) SpanStoreGone(reason string) {
	lf := fe.fold
	if lf == nil {
		return
	}
	lf.mu.Lock()
	if !lf.gone.Load() {
		lf.goneReason = reason
	}
	already := lf.gone.Swap(true)
	reads := lf.queuedReads
	lf.queued, lf.queuedReads = nil, 0
	lf.mu.Unlock()
	for range reads {
		lf.end()
	}
	if !already {
		fe.dispatch(fe.foldGoneLocked)
	}
}

func (fe *frontendPretty) folding() bool {
	return fe.fold != nil && fe.fold.query != nil
}

// readFoldedRowsLocked reads back the folded children of what the view
// shows expanded -- its rows and the span it's zoomed into -- after a
// recalculation, so that they render a round trip later.
func (fe *frontendPretty) readFoldedRowsLocked() {
	if !fe.folding() {
		return
	}
	f := fe.db.Fold()
	for _, id := range fe.foldedRowsLocked(nil) {
		f.Expand(id)
	}
	// and the spans the layout looked up by digest (a row's base)
	f.RetainAsked()
}

// asked runs Fold.RetainAsked once the frame that asked is drawn: rendering
// asks about the spans behind the calls it renders (see dagui's
// fold_args.go), and mustn't change the DB itself. Report mode, which draws
// no frames as it goes, leaves them to SettleFold.
func (lf *liveFold) asked() {
	fe := lf.fe
	if fe == nil || fe.reportOnly || fe.tui == nil {
		return
	}
	fe.tui.Dispatch(func() {
		if fe.db.Fold().RetainAsked() {
			fe.Update()
		}
	})
}

// foldedRowsLocked appends the spans whose folded children the view would
// show (see dagui.RowsView.FoldedPlacements).
func (fe *frontendPretty) foldedRowsLocked(ids []dagui.SpanID) []dagui.SpanID {
	if zoomed := fe.db.Spans.Map[fe.ZoomedSpan]; zoomed != nil {
		ids = fe.rowsView.FoldedPlacements(zoomed, ids)
	}
	for _, row := range fe.rows.Order {
		if row.Expanded {
			ids = fe.rowsView.FoldedPlacements(row.Span, ids)
		}
	}
	return ids
}

// SettleFold reads back, round after round, the folded children of the rows
// the final render shows expanded, until there are none, the reads fail, or
// ctx ends.
func (fe *frontendPretty) SettleFold(ctx context.Context) {
	lf := fe.fold
	if lf == nil {
		return
	}
	if fe.reportOnly {
		// once settled, report mode reads nothing more back: its final
		// render runs off any event loop, where a read landing would race
		// it (a TUI applies reads on its own loop, and keeps reading for
		// what's browsed after)
		defer func() {
			lf.mu.Lock()
			lf.settled = true
			lf.mu.Unlock()
		}()
	}
	for range foldSettleRounds {
		lf.wait(ctx)
		if ctx.Err() != nil || lf.gone.Load() {
			return
		}
		var asked bool
		done := make(chan struct{})
		fe.dispatch(func() {
			defer close(done)
			if !fe.folding() {
				return
			}
			// what was read back lands first: the rows are laid out over it
			lf.drainFills()
			f := fe.db.Fold()
			for _, id := range fe.finalFoldedRowsLocked() {
				if f.Expand(id) {
					asked = true
				}
			}
			// the spans the final render looked up by digest: the calls
			// it renders
			if f.RetainAsked() {
				asked = true
			}
		})
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
		if !asked {
			return
		}
	}
}

// finalFoldedRowsLocked lists the spans whose folded children the final
// render would show, as laid out by a throwaway frontend over the same DB
// and options, so the live view is left as it is.
func (fe *frontendPretty) finalFoldedRowsLocked() []dagui.SpanID {
	final := newWithTerminalProfile(io.Discard, fe.db, tuist.NewHeadlessTerminal(consoleWidth, consoleHeight), termenv.Ascii)
	final.reportOnly = true
	final.FrontendOpts = fe.FrontendOpts
	final.SpanExpanded = maps.Clone(fe.SpanExpanded)
	final.SpanVerbosity = maps.Clone(fe.SpanVerbosity)
	final.pinnedZoom = fe.pinnedZoom
	final.reportScopedSubtree = fe.reportScopedSubtree
	final.setupFinalRenderLocked()
	// rendering it asks about the spans behind the calls it renders, for
	// SettleFold to read back
	final.tui.RenderLines()
	ids := final.foldedRowsLocked(nil)
	// what the live view shows expanded, too: it renders until the end
	return fe.foldedRowsLocked(ids)
}

// readFoldedMatchesLocked reads back the folded spans whose name matches a
// search's query, so they take part in it once they arrive, and returns how
// many more match than it reads (foldSearchLimit) and, once nothing can be
// read back, how many match that it can't read.
func (fe *frontendPretty) readFoldedMatchesLocked(query string) (more, lost int) {
	if !fe.folding() {
		return 0, 0
	}
	query = strings.ToLower(query)
	match := func(name string) bool {
		return strings.Contains(strings.ToLower(name), query)
	}
	f := fe.db.Fold()
	if fe.foldGone() {
		_, lost = f.MatchNames(match, 1)
		return 0, lost
	}
	ids, total := f.MatchNames(match, foldSearchLimit)
	f.Retain(ids...)
	return total - len(ids), 0
}

// renderFoldGone says, beneath an expanded row over folded spans the view
// may show, that they can't be read back, rather than show the row as if it
// had nothing beneath it.
func (fe *frontendPretty) renderFoldGone(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string) {
	if !row.Expanded || !fe.foldGone() || fe.rowsView.UnloadedPlacements(row.Span) == 0 {
		return
	}
	fmt.Fprint(out, prefix)
	r.fancyIndent(out, row, false, false)
	fmt.Fprintln(out, "  "+out.String("folded spans not available: "+fe.foldGoneReason()).Faint().String())
}

// foldGone reports whether folded spans can't be read back anymore.
func (fe *frontendPretty) foldGone() bool {
	return fe.fold != nil && fe.fold.gone.Load()
}

// foldGoneReason says why folded spans can't be read back, once they can't.
func (fe *frontendPretty) foldGoneReason() string {
	if fe.fold != nil && fe.fold.gone.Load() && fe.fold.goneReason != "" {
		return fe.fold.goneReason
	}
	return foldGoneReason
}

// foldGoneLocked brings the view up to date once folded spans can't be
// read back: rows expanded over them, and a search that matched them, say
// so.
func (fe *frontendPretty) foldGoneLocked() {
	if fe.searchQuery != "" {
		fe.searchFoldedMore, fe.searchFoldedLost = fe.readFoldedMatchesLocked(fe.searchQuery)
		fe.refreshKeymap()
	}
	for _, sr := range fe.spanTrees {
		sr.Update()
	}
	fe.viewDirty = true
	fe.Update()
}

// readFoldedTargetLocked reads back a folded span a source's log search
// found a match in, reporting whether it's being read.
func (fe *frontendPretty) readFoldedTargetLocked(id dagui.SpanID) bool {
	if !fe.folding() || !fe.db.Fold().IsFolded(id) {
		return false
	}
	fe.db.Fold().Retain(id)
	return true
}
