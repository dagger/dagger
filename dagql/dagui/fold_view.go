package dagui

import "github.com/dagger/dagger/engine/telemetryattrs"

// What a frontend that prints every span of a view as it reads a trace back
// asks of a fold: unlike the live CLI, it opens every row, and it shows a row's
// time breakdown only once, as the row ends. So what the view shows is
// expanded as it's rendered, and what a breakdown draws on is read back when
// one is needed, instead of being retained all along for it (NoWaits).

// ExpandShown retains the spans a view may show beneath those it shows: the
// children of each, and of those it shows nothing of but what they hold. It
// reports whether any is to be read back, as the view is then to be built
// again.
func (f *Fold) ExpandShown(view *RowsView) bool {
	if f == nil || f.idle() {
		return false
	}
	settle := f.db.deferSpanOrder()
	defer settle()
	before := f.Loads + len(f.load)

	expand := func(span *Span) {
		f.expand(f.intern(span.ID))
	}
	var walk func(*TraceTree)
	walk = func(tree *TraceTree) {
		expand(tree.Span)
		for _, child := range tree.ChildTrees() {
			walk(child)
		}
	}
	if view.Zoomed != nil {
		expand(view.Zoomed)
	}
	for _, tree := range view.Body {
		walk(tree)
	}
	// once every tree is built, the walk has met all of those
	if view.walker != nil {
		for _, span := range view.walker.passed {
			expand(span)
		}
	}

	asked := f.Loads+len(f.load) > before
	f.finishBatch()
	return asked
}

// RetainBreakdown retains the spans span's time breakdown draws on (see
// Span.TimeBreakdownSpans): those, their children and the targets of their
// waits, which a fold with NoWaits didn't retain. It reports whether any is to
// be read back; it is then to be called again, since those name more.
func (f *Fold) RetainBreakdown(span *Span) bool {
	if f == nil || f.idle() {
		return false
	}
	drawn := []*Span{span}
	var named []*Span
	span.timeBreakdownSpans(
		func(s *Span) { drawn = append(drawn, s) },
		func(s *Span) { named = append(named, s) })

	settle := f.db.deferSpanOrder()
	defer settle()
	before := f.Loads + len(f.load)
	// A wait is named by the command of the exec beneath the span it's named
	// by, as far as two levels down (execArgv).
	for _, s := range named {
		f.expand(f.intern(s.ID))
		for _, child := range s.ChildSpans.Spans() {
			f.expand(f.intern(child.ID))
		}
	}
	for _, s := range drawn {
		f.expand(f.intern(s.ID))
		for _, link := range s.Links {
			target := link.SpanContext
			if link.Purpose != telemetryattrs.LinkPurposeWait || target.TraceID != s.TraceID || target.SpanID == s.ID {
				continue
			}
			f.promote(f.intern(target.SpanID), noSpan)
			// as registerWaitTarget does in a DB that folds nothing: the
			// wait is on an operation of the trace, received or not
			f.db.initSpan(target.SpanID)
		}
	}
	asked := f.Loads+len(f.load) > before
	f.finishBatch()
	return asked
}

// FoldedRunning reports whether span id is folded and, as the DB would have
// it, still running, or left running when the root ended.
func (f *Fold) FoldedRunning(id SpanID) bool {
	if !f.IsFolded(id) {
		return false
	}
	i, _ := f.lookup(id)
	_, left := f.leftRunning[i]
	return f.state[i].cat() == stateRunning || (left && !f.holdsOwnEnd(i))
}
