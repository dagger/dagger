package clientdb

import (
	"context"
	"slices"
	"sort"
)

// SubtreeTail follows what a store holds beneath one span, as it arrives: the
// spans beneath it over parent edges, and the text logs of those spans and of
// the span itself. A reader that wants a running call's own telemetry, and
// nothing of what else the store holds, uses it.
//
// It reads the store's own indexes and nothing else, so what it costs follows
// the subtree and not the store: the in-memory index of parent edges places each
// span as it arrives (a span that arrives before its parent is placed when its
// parent does), a span's newest snapshot alone is read, since snapshots are
// cumulative, and the log index selects the rows to read by their span. It
// holds no row of a span it has not placed.
//
// Cause links are not followed, unlike the log scopes (SpanLogScope): a span
// that the root links to as its cause is not beneath it, and a copy of the
// subtree should hold what the root's own work emitted and no more.
//
// A tail can follow the subtree of a second span as well (TailAlso), without
// some of its direct children. That span's own span is never returned either,
// and its own logs are.
//
// A SubtreeTail belongs to one reader and is not safe for concurrent use.
type SubtreeTail struct {
	db *DB

	root    uint32
	in      map[uint32]struct{}
	members []uint32 // placed spans beneath root, in placement order
	// names holds the root and its members by name, which is how the log
	// index matches a row's span.
	names    map[string]bool
	arrivals int
	// sent is the newest snapshot row of each member that was returned.
	sent map[uint32]int64
	// fresh holds the members placed since the log index was last read for
	// them.
	fresh []string
	gen   uint64

	moreSpans bool
	// logCursor is the last log row the window scan covered, and backlog the
	// earlier text rows of members placed later, ascending.
	logCursor int64
	backlog   []int64

	// also is the second root, or nil.
	also *tailAlso
}

// tailAlso is the second root of a tail: the span whose logs and subtree the
// tail follows as well, except the direct children that skip leaves out.
//
// A tail places a span from the parent edges of the store's in-memory index
// alone, which say nothing of what a span is. So a direct child of the second
// root is not placed until the tail has read its newest row and skip has
// judged it, and what is beneath a child that skip leaves out is never placed.
type tailAlso struct {
	span uint32
	skip func(Span) bool
	// state is what the tail knows of each direct child of the second root
	// that has arrived. pending holds those whose rows are not read yet.
	state   map[uint32]alsoState
	pending []uint32
}

type alsoState uint8

const (
	alsoPending alsoState = iota + 1
	alsoKept
	alsoSkipped
)

// noteLocked records that n is a direct child of the second root, to be judged.
func (a *tailAlso) noteLocked(n uint32) {
	if _, known := a.state[n]; !known {
		a.state[n] = alsoPending
		a.pending = append(a.pending, n)
	}
}

// TailOption changes what a SubtreeTail follows.
type TailOption func(*tailOptions)

type tailOptions struct {
	also string
	skip func(Span) bool
}

// TailAlso makes the tail follow a second span as well as the root: the spans
// beneath also, and also's own logs, but not its own span. It leaves out each
// direct child of also for which skip is true, and everything beneath that
// child. skip is called once for each child, with the child's newest row. also
// need not be in the store yet.
//
// Where the root lies beneath a child that skip leaves out, the root's own
// subtree is still followed.
func TailAlso(also string, skip func(Span) bool) TailOption {
	return func(o *tailOptions) { o.also, o.skip = also, skip }
}

// SubtreeBatch is what a SubtreeTail found. More says that it stopped at a
// limit, or at the end of a window, and that a call without waiting may find
// more.
type SubtreeBatch struct {
	// Spans holds the newest snapshot of each span that changed since the last
	// batch, in the order the store appended them.
	Spans []Span
	// Logs holds text log rows, in the order the store appended them, except
	// that the earlier rows of a span placed late come before the rows after
	// them.
	Logs []Log
	More bool
}

const (
	// subtreeTailLogWindow is how many log rows' metadata one call scans.
	subtreeTailLogWindow = 8192
	// subtreeTailMaxDepth bounds the walk from a span up to its ancestors, which
	// a malformed parent cycle would otherwise never end.
	subtreeTailMaxDepth = 1 << 16
)

// TailSubtree starts following the subtree of root. The span need not be in
// the store yet.
func (s *DB) TailSubtree(root string, opts ...TailOption) *SubtreeTail {
	var o tailOptions
	for _, opt := range opts {
		opt(&o)
	}
	l := s.lookup
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.internLocked(root)
	t := &SubtreeTail{
		db:    s,
		root:  n,
		in:    map[uint32]struct{}{n: {}},
		names: map[string]bool{root: true},
		sent:  map[uint32]int64{},
	}
	seeds := []uint32{n}
	if o.also != "" && o.skip != nil {
		also := l.internLocked(o.also)
		t.also = &tailAlso{span: also, skip: o.skip, state: map[uint32]alsoState{}}
		t.names[o.also] = true
		seeds = append(seeds, also)
	}
	t.closeLocked(l, seeds)
	t.arrivals = len(l.arrivals)
	t.fresh = nil
	t.moreSpans = true
	return t
}

func (t *SubtreeTail) addLocked(l *spanLookup, n uint32) {
	t.in[n] = struct{}{}
	t.members = append(t.members, n)
	name := l.ids.name(n)
	t.names[name] = true
	t.fresh = append(t.fresh, name)
}

// closeLocked places the spans beneath seeds, which are placed already, over
// the parent edges of spans that arrived before them. The direct children of
// the second root are not placed: they are noted, to be judged.
func (t *SubtreeTail) closeLocked(l *spanLookup, seeds []uint32) {
	queue := slices.Clone(seeds)
	for i := 0; i < len(queue); i++ {
		parent := queue[i]
		judged := t.also != nil && parent == t.also.span
		eachInList(l.parentOfHead, l.parentOfNext, parent, func(kid uint32) bool {
			if _, placed := t.in[kid]; placed {
				return true
			}
			if judged {
				t.also.noteLocked(kid)
				return true
			}
			t.addLocked(l, kid)
			queue = append(queue, kid)
			return true
		})
	}
}

// beneathLocked reports whether the parent edges lead from span up to a placed
// span. A path that reaches the second root does not end there: its last step
// is a direct child of the root, which the tail places once it has judged it,
// and not before, so the span is not placed yet.
func (t *SubtreeTail) beneathLocked(l *spanLookup, span uint32) bool {
	for n, steps := span, 0; steps < subtreeTailMaxDepth; steps++ {
		if _, placed := t.in[n]; placed {
			return true
		}
		parent, ok := l.parentLocked(n)
		if !ok {
			return false
		}
		if t.also != nil && parent == t.also.span {
			t.also.noteLocked(n)
			return false
		}
		n = parent
	}
	return false
}

// judge reads the rows of the direct children of the second root that arrived
// since the last call, and places those that skip leaves in, with what lies
// beneath them.
func (t *SubtreeTail) judge(ctx context.Context) error {
	a := t.also
	if a == nil || len(a.pending) == 0 {
		return nil
	}
	l := t.db.lookup
	type child struct {
		span uint32
		row  int64
	}
	var children []child
	l.mu.RLock()
	for _, n := range a.pending {
		if row := l.lastRow[n]; row != 0 {
			children = append(children, child{n, row})
		}
	}
	l.mu.RUnlock()
	if len(children) == 0 {
		return nil
	}
	sort.Slice(children, func(i, j int) bool { return children[i].row < children[j].row })
	ids := make([]int64, len(children))
	for i, c := range children {
		ids[i] = c.row
	}
	rows, err := readIndexedRows(ctx, t.db.spans, ids, func(row Span) int64 { return row.ID }, "span")
	if err != nil {
		return err
	}
	var kept []uint32
	for i, c := range children {
		if a.skip(rows[i]) {
			a.state[c.span] = alsoSkipped
		} else {
			a.state[c.span] = alsoKept
			kept = append(kept, c.span)
		}
	}
	a.pending = slices.DeleteFunc(a.pending, func(n uint32) bool { return a.state[n] != alsoPending })
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, n := range kept {
		t.addLocked(l, n)
	}
	t.closeLocked(l, kept)
	return nil
}

// advanceLocked places the spans that arrived since the last call, and those
// beneath them.
func (t *SubtreeTail) advanceLocked(l *spanLookup) {
	var seeds []uint32
	for _, span := range l.arrivals[t.arrivals:] {
		if _, placed := t.in[span]; placed {
			continue
		}
		if t.beneathLocked(l, span) {
			t.addLocked(l, span)
			seeds = append(seeds, span)
		}
	}
	t.arrivals = len(l.arrivals)
	t.closeLocked(l, seeds)
}

// Next returns what changed beneath the root since the last call: at most
// maxSpans snapshots, and the log rows of one scan window. The root's own span
// is never returned.
func (t *SubtreeTail) Next(ctx context.Context, maxSpans int) (SubtreeBatch, error) {
	var batch SubtreeBatch
	if err := ctx.Err(); err != nil {
		return batch, err
	}
	spans, err := t.nextSpans(ctx, maxSpans)
	if err != nil {
		return batch, err
	}
	logs, logsMore, err := t.nextLogs(ctx)
	if err != nil {
		return batch, err
	}
	batch.Spans, batch.Logs = spans, logs
	batch.More = t.moreSpans || logsMore
	return batch, nil
}

func (t *SubtreeTail) nextSpans(ctx context.Context, maxSpans int) ([]Span, error) {
	l := t.db.lookup
	gen := l.generation()
	if gen == t.gen && !t.moreSpans {
		return nil, nil
	}
	type changed struct {
		span uint32
		row  int64
	}
	var changes []changed
	l.mu.RLock()
	t.advanceLocked(l)
	l.mu.RUnlock()
	if err := t.judge(ctx); err != nil {
		return nil, err
	}
	l.mu.RLock()
	for _, n := range t.members {
		if row := l.lastRow[n]; row != 0 && row != t.sent[n] {
			changes = append(changes, changed{n, row})
		}
	}
	l.mu.RUnlock()
	sort.Slice(changes, func(i, j int) bool { return changes[i].row < changes[j].row })
	more := false
	if maxSpans > 0 && len(changes) > maxSpans {
		changes, more = changes[:maxSpans], true
	}
	if len(changes) == 0 {
		t.gen, t.moreSpans = gen, false
		return nil, nil
	}
	ids := make([]int64, len(changes))
	for i, c := range changes {
		ids[i] = c.row
	}
	rows, err := readIndexedRows(ctx, t.db.spans, ids, func(row Span) int64 { return row.ID }, "span")
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		t.sent[c.span] = c.row
	}
	t.gen, t.moreSpans = gen, more
	return rows, nil
}

func (t *SubtreeTail) nextLogs(ctx context.Context) ([]Log, bool, error) {
	idx := t.db.logIdx
	idx.mu.RLock()
	end := int64(len(idx.meta))
	idx.mu.RUnlock()

	// The rows a span placed late had before the window that follows: the
	// window covers its later rows, since its name is in the set by now.
	if len(t.fresh) > 0 {
		if t.logCursor > 0 {
			fresh := make(map[string]struct{}, len(t.fresh))
			for _, name := range t.fresh {
				fresh[name] = struct{}{}
			}
			ids := idx.rowIDsForSpans(fresh, 0)
			idx.mu.RLock()
			for _, id := range ids {
				if id <= t.logCursor && idx.meta[id-1].flags().has(logText) {
					t.backlog = append(t.backlog, id)
				}
			}
			idx.mu.RUnlock()
			sort.Slice(t.backlog, func(i, j int) bool { return t.backlog[i] < t.backlog[j] })
		}
		t.fresh = nil
	}
	if len(t.backlog) > 0 {
		var take int
		var bytes int64
		idx.mu.RLock()
		for take < len(t.backlog) {
			size := idx.meta[t.backlog[take]-1].size()
			if take > 0 && size > selectedLogBatchBytes-bytes {
				break
			}
			bytes += size
			take++
		}
		idx.mu.RUnlock()
		rows, err := t.db.SelectLogRows(ctx, t.backlog[:take])
		if err != nil {
			return nil, false, err
		}
		t.backlog = t.backlog[take:]
		return rows, true, nil
	}
	rows, next, err := t.db.scanLogs(ctx, SelectLogsRangeParams{AfterID: t.logCursor, ThroughID: end, Limit: subtreeTailLogWindow},
		func(lk *logLookup, _ int64, m logMeta) (bool, error) {
			// A row that failed to decode is not text, and is skipped rather than
			// failing the copy.
			if !m.flags().has(logText) {
				return false, nil
			}
			return lk.spans.in(m.span, t.names), nil
		})
	if err != nil {
		return nil, false, err
	}
	t.logCursor = next
	return rows, next < end, nil
}
