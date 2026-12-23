package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/dagger/dagger/engine/wcprof"
)

// ---- holds -----------------------------------------------------------------
//
// A dump records each hold of a tracked lock for writing as an event of its
// own (see engine/wcprof, DumpTypeHold): when it took and released the lock,
// the op of the context that took it, the kind of work it named, and the
// functions of its stack. A wait on the lock names only the holder it began
// behind, but the holds that kept it out are the ones whose interval overlaps
// its own, so a critical path's wait on the lock splits into the holds it
// waited behind (critpath -holds), and the holds view says, per kind of work,
// what each kept the critical paths waiting for.
//
// The lock's ident is the one the wait names. A hold that named no lock (a
// direct Lock) is taken to be of the cache's graph lock, graphLock, which is
// exact while that is the engine's one tracked RWMutex that is taken directly,
// as it is today; no other lock is given a hold that names none.

// Hold is one recorded hold of a lock for writing.
type Hold struct {
	ID      uint64
	TakerID uint64
	// Taker is the op of the context that took the lock, nil when the take
	// named none or the op wasn't recorded.
	Taker *Op
	// Kind is the kind of work the taker named ("other" for none).
	Kind string
	// Lock is the lock's ident, "" for a take that named none.
	Lock string
	// Stack is the functions that took the lock, innermost first.
	Stack      []string
	Start, End int64
	// Handoff is how long the take took to get the lock once it was free, when
	// it waited and the release that freed the lock was stamped: from the
	// writer's release, or the last reader leaving, to Start. 0 when it didn't
	// wait or no release was stamped in its wait.
	Handoff int64
}

// Dur is the hold's wall duration.
func (h *Hold) Dur() int64 { return h.End - h.Start }

// ReadHold is one recorded hold of a lock for reading that lasted at least
// the dump's Header.ReadHoldMinNS.
type ReadHold struct {
	// Kind is the kind of work the reader named.
	Kind string
	// Lock is the lock's ident, "" when the lock has no name.
	Lock string
	// Stack is the functions that released the lock, innermost first.
	Stack      []string
	Start, End int64
}

// Dur is the hold's wall duration.
func (h *ReadHold) Dur() int64 { return h.End - h.Start }

// readHoldsOn returns the holds for reading of the lock ident by start.
// Unlike holds for writing, they overlap one another. A hold whose lock has
// no name is taken to be of the cache's graph lock, as one for writing is.
func (g *Graph) readHoldsOn(ident string) []*ReadHold {
	if hs, ok := g.readHoldsByLock[ident]; ok {
		return hs
	}
	var hs []*ReadHold
	for _, h := range g.ReadHolds {
		if h.Lock == ident || (h.Lock == "" && ident == graphLock) {
			hs = append(hs, h)
		}
	}
	if g.readHoldsByLock == nil {
		g.readHoldsByLock = map[string][]*ReadHold{}
	}
	g.readHoldsByLock[ident] = hs
	return hs
}

// splitStack is the function names of a hold's stack description.
func splitStack(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, " < ")
}

// graphLock is the ident of the cache's graph lock, the lock the holds and
// critpath views report on unless asked for another.
const graphLock = "dagql.egraph"

// holdsOn returns the holds of the lock ident by start. Holds of one lock take
// turns, so they also end in that order.
func (g *Graph) holdsOn(ident string) []*Hold {
	if hs, ok := g.holdsByLock[ident]; ok {
		return hs
	}
	var hs []*Hold
	for _, h := range g.Holds {
		if h.Lock == ident || (h.Lock == "" && ident == graphLock) {
			hs = append(hs, h)
		}
	}
	if g.holdsByLock == nil {
		g.holdsByLock = map[string][]*Hold{}
	}
	g.holdsByLock[ident] = hs
	return hs
}

// overlapping calls f with each of holds that overlaps [from, to), and the
// time it overlaps it for. holds are sorted by start and take turns.
func overlapping(holds []*Hold, from, to int64, f func(h *Hold, overlap int64)) {
	// The first hold that ends after from.
	i, _ := slices.BinarySearchFunc(holds, from, func(h *Hold, t int64) int {
		if h.End <= t {
			return -1
		}
		return 1
	})
	for ; i < len(holds) && holds[i].Start < to; i++ {
		if ov := min(to, holds[i].End) - max(from, holds[i].Start); ov > 0 {
			f(holds[i], ov)
		}
	}
}

// noWriteHold is what a wait on a lock is attributed to while no hold for
// writing kept it out: the lock was held for reading, or was free and
// changing hands.
const noWriteHold = "(no write hold)"

// holdSplitter splits the time a critical path waited on a lock into the
// holds it waited behind.
type holdSplitter struct {
	holds []*Hold
	lock  string
	// takes are each op's holds, by start.
	takes map[uint64][]*Hold
	// noOp are the holds no op took (a take under a context with no op, which
	// records its wait with no op as the waiter), by start.
	noOp map[int64][]*Hold
	// When windowed, only the time of the waits in [from, to) is split.
	windowed bool
	from, to int64
}

func newHoldSplitter(g *Graph, lock string) *holdSplitter {
	s := &holdSplitter{holds: g.holdsOn(lock), lock: lock, takes: map[uint64][]*Hold{}, noOp: map[int64][]*Hold{}}
	for _, h := range s.holds {
		if h.TakerID != 0 {
			s.takes[h.TakerID] = append(s.takes[h.TakerID], h)
		} else {
			s.noOp[h.Start] = append(s.noOp[h.Start], h)
		}
	}
	return s
}

// window limits the splitter to the time in [from, to).
func (s *holdSplitter) window(from, to int64) {
	s.windowed, s.from, s.to = true, from, to
}

// span is the part of the wait segment p that the splitter reports on: all of
// it, or the part inside the window. It is empty when to <= from.
func (s *holdSplitter) span(p *pathNode) (from, to int64) {
	if !s.windowed {
		return p.from, p.to
	}
	return max(p.from, s.from), min(p.to, s.to)
}

// tookAsWaitEnded reports whether the op that waited took the lock for
// writing as its wait ended. A take of the lock for writing that waited ends
// its wait at the very instant its hold starts (the recorder gives both the
// same time), so the wait was one for writing when a hold of the waiting op
// starts exactly as the wait ends. Any other wait was one for reading, or for
// writing without a hold the dump ties to it: a read that was followed by a
// write of the same op, or a write that overlapped it, doesn't count.
func (s *holdSplitter) tookAsWaitEnded(w *Wait) bool {
	return s.tookHold(w) != nil
}

// tookHold is the hold of the waiting op that starts as the wait w ends (see
// tookAsWaitEnded), nil when there is none.
func (s *holdSplitter) tookHold(w *Wait) *Hold {
	holds := s.takes[w.WaiterID]
	i, found := slices.BinarySearchFunc(holds, w.End, func(h *Hold, t int64) int { return cmpInt64(h.Start, t) })
	if !found {
		return nil
	}
	return holds[i]
}

// tookNoOpHold is the hold no op took that starts as the wait w, which no op
// made either, ends. There is one only when exactly one hold no op took
// starts then, and sameEnd, the number of such waits on the lock that end then,
// is one: a take with no op has no ID to tie its wait to its hold, so a time
// that two takes share ties neither.
func (s *holdSplitter) tookNoOpHold(w *Wait, sameEnd int) *Hold {
	if w.WaiterID != 0 || sameEnd != 1 || len(s.noOp[w.End]) != 1 {
		return nil
	}
	return s.noOp[w.End][0]
}

// isLockWait reports whether p is a segment of a critical path waiting on the
// lock.
func (s *holdSplitter) isLockWait(p *pathNode) bool {
	return p.n.op == nil && p.via != nil && p.via.Reason == "lock" && p.via.Ident == s.lock
}

// split calls f with each hold the wait segment p overlaps, and for how long,
// and then with a nil hold and the time no hold for writing covered. Only the
// time inside the window, if there is one, is split.
func (s *holdSplitter) split(p *pathNode, f func(h *Hold, ns int64)) {
	from, to := s.span(p)
	if to <= from {
		return
	}
	var covered int64
	overlapping(s.holds, from, to, func(h *Hold, ns int64) {
		covered += ns
		f(h, ns)
	})
	if rest := to - from - covered; rest > 0 {
		f(nil, rest)
	}
}

// byKind is the time of the lock wait p, by the kind of work of the hold it
// waited behind.
func (s *holdSplitter) byKind(p *pathNode) map[string]int64 {
	byKind := map[string]int64{}
	s.split(p, func(h *Hold, ns int64) {
		kind := noWriteHold
		if h != nil {
			kind = h.Kind
		}
		byKind[kind] += ns
	})
	return byKind
}

// attribute adds the on-path time of the lock wait p to by, per kind of work
// of the hold it waited behind.
func (s *holdSplitter) attribute(p *pathNode, by map[string]*critAgg) {
	for kind, ns := range s.byKind(p) {
		key := fmt.Sprintf("wait lock %s held by %s", s.lock, kind)
		a := by[key]
		if a == nil {
			a = &critAgg{key: key}
			by[key] = a
		}
		a.own += ns
		a.segments++
	}
}

// describe is how a path line says what the lock wait p waited behind.
func (s *holdSplitter) describe(p *pathNode) string {
	byKind := s.byKind(p)
	parts := make([]string, 0, len(byKind))
	for _, k := range sortedKeysByValue(byKind) {
		parts = append(parts, fmt.Sprintf("%s %s", k, fmtDur(byKind[k])))
	}
	return "  [held by " + strings.Join(parts, ", ") + "]"
}

// lockWaitSegments appends the segments of p's path that wait on the lock.
func (s *holdSplitter) lockWaitSegments(p *pathNode, into *[]*pathNode) {
	if s.isLockWait(p) {
		*into = append(*into, p)
	}
	for _, k := range p.kids {
		s.lockWaitSegments(k, into)
	}
}

// noHoldShape says more of the time no hold for writing covered, in the waits
// that had some: where in its wait the time lay, who waited, and how long the
// wait lasted on the path. A wait is told apart as the whole wait it was, so
// that a window inside a gap still says it was a gap and how long the wait
// lasted; only the time charged is the part inside the window.
type noHoldShape struct {
	where [noHoldPlaces]int64
	side  [2]int64 // a writer, a reader
	// gaps are the gaps between two holds that a wait overlapped, by the hold
	// before them, so that a gap that several waits crossed counts once.
	gaps map[*Hold]gapShape
	// length is, per bucket of the wait's whole length on the path, the waits
	// that had time no hold covered and that time.
	length [len(noHoldLengths)]struct {
		waits int
		ns    int64
	}
	// windowed is set when only the time inside a window is charged.
	windowed bool
}

// gapShape is a gap between two holds: its whole length, and the part of it
// that is charged (inside the window, when there is one).
type gapShape struct {
	length, charged int64
}

const (
	// The places in a wait the time no hold covered lies: before the first hold
	// that overlaps the wait (readers, or a lock that was free), between two
	// holds, after the last one (the lock was free and the waiter not yet
	// running, or readers entered), or in a wait that overlaps no hold.
	placeBefore = iota
	placeBetween
	placeAfter
	placeWhole
	noHoldPlaces
)

var noHoldPlaceNames = [noHoldPlaces]string{
	placeBefore:  "before the wait's first hold",
	placeBetween: "between its holds",
	placeAfter:   "after its last hold",
	placeWhole:   "in a wait that overlapped no hold",
}

// noHoldLengths are the buckets of a wait's length, each up to below.
var noHoldLengths = [...]struct {
	name  string
	below int64
}{
	{"under 100µs", 100_000},
	{"100µs to 1ms", 1_000_000},
	{"1ms to 10ms", 10_000_000},
	{"10ms and over", 1 << 62},
}

// gapLengths are the buckets of the length of a gap between two holds.
var gapLengths = [...]struct {
	name  string
	below int64
}{
	{"under 10µs", 10_000},
	{"10µs to 100µs", 100_000},
	{"100µs to 1ms", 1_000_000},
	{"1ms to 10ms", 10_000_000},
	{"10ms and over", 1 << 62},
}

// add counts the time of the wait segment p that no hold for writing covered,
// and, with a window, that lies inside it. The wait is classified whole: the
// first and last hold it overlapped and the gaps between holds are those of
// the whole wait, whatever part of it the window holds.
func (n *noHoldShape) add(s *holdSplitter, p *pathNode) {
	from, to := s.span(p)
	if to <= from {
		return
	}
	// charged is the part of [a, b) inside the window.
	charged := func(a, b int64) int64 { return max(0, min(b, to)-max(a, from)) }
	var rest int64
	put := func(place int, ns int64) {
		n.where[place] += ns
		rest += ns
	}
	var prev *Hold
	lastTo := int64(-1)
	overlapping(s.holds, p.from, p.to, func(h *Hold, _ int64) {
		hFrom, hTo := max(p.from, h.Start), min(p.to, h.End)
		if lastTo < 0 {
			put(placeBefore, charged(p.from, hFrom))
		} else {
			gap := charged(lastTo, hFrom)
			put(placeBetween, gap)
			if gap > 0 {
				if n.gaps == nil {
					n.gaps = map[*Hold]gapShape{}
				}
				n.gaps[prev] = gapShape{length: h.Start - prev.End, charged: charged(prev.End, h.Start)}
			}
		}
		prev, lastTo = h, hTo
	})
	if lastTo < 0 {
		put(placeWhole, charged(p.from, p.to))
	} else {
		put(placeAfter, charged(lastTo, p.to))
	}
	if rest <= 0 {
		return
	}
	if s.tookAsWaitEnded(p.via) {
		n.side[0] += rest
	} else {
		n.side[1] += rest
	}
	for i, l := range noHoldLengths {
		if p.dur() < l.below {
			n.length[i].waits++
			n.length[i].ns += rest
			break
		}
	}
}

func (n *noHoldShape) print(o *out, total int64) {
	o.printf("  the time no hold for writing covered (%s), by where in the wait it lay:", fmtDur(total))
	for i, name := range noHoldPlaceNames {
		o.printf("    %-38s %10s %5.1f%%", name, fmtDur(n.where[i]), pct(n.where[i], total))
	}
	if len(n.gaps) > 0 {
		gaps, holds := make([]int64, 0, len(n.gaps)), make([]int64, 0, len(n.gaps))
		var sum int64
		for h, gap := range n.gaps {
			gaps, holds = append(gaps, gap.length), append(holds, h.Dur())
			sum += gap.charged
		}
		inAll, lengths := "in all", ""
		if n.windowed {
			inAll, lengths = "of them inside the window", "whole lengths "
		}
		o.printf("    the %d distinct gaps between two holds: %s %s, %sp50 %s p99 %s max %s; the hold before each: p50 %s p99 %s max %s",
			len(gaps), fmtDur(sum), inAll, lengths, fmtDur(quantile(slices.Clone(gaps), 0.5)), fmtDur(quantile(slices.Clone(gaps), 0.99)), fmtDur(slices.Max(gaps)),
			fmtDur(quantile(slices.Clone(holds), 0.5)), fmtDur(quantile(slices.Clone(holds), 0.99)), fmtDur(slices.Max(holds)))
		var byLength [len(gapLengths)]struct {
			gaps int
			ns   int64
		}
		for _, gap := range n.gaps {
			for i, l := range gapLengths {
				if gap.length < l.below {
					byLength[i].gaps++
					byLength[i].ns += gap.charged
					break
				}
			}
		}
		for i, l := range gapLengths {
			o.printf("      gaps %-16s %8d gaps %10s %5.1f%%", l.name, byLength[i].gaps, fmtDur(byLength[i].ns), pct(byLength[i].ns, sum))
		}
	}
	o.printf("  by who waited (a writer took the lock as its wait ended; a reader did not):")
	for i, name := range [...]string{"a writer", "a reader"} {
		o.printf("    %-38s %10s %5.1f%%", name, fmtDur(n.side[i]), pct(n.side[i], total))
	}
	o.printf("  by how long the wait lasted on the path:")
	for i, l := range noHoldLengths {
		o.printf("    %-38s %10s %5.1f%%  %d waits", l.name, fmtDur(n.length[i].ns), pct(n.length[i].ns, total), n.length[i].waits)
	}
}

// holdKindAgg is what the holds of one kind of work amount to, over the whole
// recording and over the critical paths' waits.
type holdKindAgg struct {
	kind string
	// All of the kind's holds in the recording.
	takes int
	total int64
	most  int64
	// onPath are the holds that kept a critical path waiting, and pathWait
	// the time the paths waited behind them.
	onPath   map[*Hold]bool
	pathWait int64
}

func (a *holdKindAgg) onPathTotals() (total, most int64) {
	for h := range a.onPath {
		total += h.Dur()
		most = max(most, h.Dur())
	}
	return total, most
}

// holdsView says, for the critical paths of the matching ops (as critpath
// walks them), what the time they waited on a lock was spent behind. Per kind
// of work the holder named: how long the paths waited behind its holds, how
// many holds kept a path waiting, how long those lasted whole and the longest;
// then the time behind no hold for writing, by how the wait began (behind
// readers, or the holder unknown or unrecorded). For publications it lists the
// calls that published, and for parts the steps that took the lock. Last come
// the stacks that kept paths waiting the longest. Given a window (from and to),
// it is all of the time of the waits inside it, and the holds it names are those
// that kept a path waiting then.
func holdsView(o *out, g *Graph, opts Options) error {
	lock := cmp.Or(opts.Lock, graphLock)
	from, to, windowed, err := holdsWindow(g, opts)
	if err != nil {
		return err
	}
	roots, err := critRoots(g, opts)
	if err != nil {
		return err
	}
	holds := g.holdsOn(lock)
	o.printf("holds of %s: %d recorded, %d events dropped by the recorder", lock, len(holds), g.Header.DroppedEvents)
	if len(roots) == 0 {
		o.printf("holds: no ops match %s", opts.Filter)
		return nil
	}
	if len(holds) == 0 {
		o.printf("holds: the dump records no hold of %s (an engine from before holds were recorded?)", lock)
		return nil
	}

	split := newHoldSplitter(g, lock)
	w := &critWalker{onPath: map[*Op]bool{}}
	var (
		segs  []*pathNode
		total int64
	)
	for _, r := range roots {
		p := w.walk(newNode(r), nil, r.Start, r.End)
		total += p.dur()
		split.lockWaitSegments(p, &segs)
	}
	var segTotal int64
	for _, s := range segs {
		segTotal += s.dur()
	}
	o.printf("critical paths of %d ops matching %s, %s summed; %d segments waiting on %s, %s (%.1f%% of the paths)",
		len(roots), opts.Filter, fmtDur(total), len(segs), lock, fmtDur(segTotal), pct(segTotal, total))
	if w.estimated {
		o.printf("part of these paths is estimated: nothing records which request a nested client waited for, so each of its requests is taken to have waited for the one that had last ended when it began.")
	}
	if windowed {
		split.window(from, to)
		var inside int
		var insideTotal int64
		for _, s := range segs {
			if f, t := split.span(s); t > f {
				inside++
				insideTotal += t - f
			}
		}
		o.printf("window %s to %s (%s): %d of those segments overlap it, %s of their time lies inside it (%.1f%% of the %s the paths waited); the rest of the report is of that time",
			g.fmtAt(from), g.fmtAt(to), fmtDur(to-from), inside, fmtDur(insideTotal), pct(insideTotal, segTotal), fmtDur(segTotal))
		segTotal = insideTotal
	}

	kinds := map[string]*holdKindAgg{}
	kindOf := func(k string) *holdKindAgg {
		a := kinds[k]
		if a == nil {
			a = &holdKindAgg{kind: k, onPath: map[*Hold]bool{}}
			kinds[k] = a
		}
		return a
	}
	for _, h := range holds {
		a := kindOf(h.Kind)
		a.takes++
		a.total += h.Dur()
		a.most = max(a.most, h.Dur())
	}
	// Each on-path wait segment's time goes to the holds it overlapped, and
	// what no hold covered to how the wait began.
	var (
		noHold   int64
		noHoldBy = map[string]int64{}
		// pathWait is, per hold that kept a path waiting, the time the paths
		// waited behind it, and waitParts how that time divides by when each
		// path's wait began and by what it waited for.
		pathWait  = map[*Hold]int64{}
		waitParts = map[*Hold]*holdWaitParts{}
	)
	shape := noHoldShape{windowed: windowed}
	account := newNoWriteAccount(g, split)
	if opts.CPU != nil {
		account.bands = newBandAccount(opts.CPU)
		account.bands.addTakes(holds)
		for _, r := range roots {
			a, b := r.Start, r.End
			if windowed {
				a, b = max(a, from), min(b, to)
			}
			account.bands.addPath(a, b)
		}
	}
	for _, s := range segs {
		shape.add(split, s)
		account.add(split, s)
		split.split(s, func(h *Hold, ns int64) {
			if h == nil {
				noHold += ns
				noHoldBy[beganBehind(s.via)] += ns
				return
			}
			a := kindOf(h.Kind)
			a.pathWait += ns
			a.onPath[h] = true
			pathWait[h] += ns
			parts := waitParts[h]
			if parts == nil {
				parts = &holdWaitParts{}
				waitParts[h] = parts
			}
			parts.add(ns, s.via.Start < h.Start, split.tookAsWaitEnded(s.via))
		})
	}

	ordered := make([]*holdKindAgg, 0, len(kinds))
	for _, a := range kinds {
		ordered = append(ordered, a)
	}
	slices.SortFunc(ordered, func(a, b *holdKindAgg) int {
		return cmp.Or(cmpInt64(b.pathWait, a.pathWait), cmpInt64(b.total, a.total), cmp.Compare(a.kind, b.kind))
	})
	o.printf("")
	o.printf("by kind of work the holder named. On the paths: the time they waited behind the kind's holds; how many holds that was, their whole duration and the longest. In the recording: all the kind's holds:")
	o.printf("  %-14s %10s %6s | %6s %10s %10s | %7s %10s %10s", "kind", "path_wait", "%", "takes", "hold", "longest", "takes", "hold", "longest")
	for _, a := range ordered {
		held, longest := a.onPathTotals()
		o.printf("  %-14s %10s %5.1f%% | %6d %10s %10s | %7d %10s %10s", a.kind, fmtDur(a.pathWait), pct(a.pathWait, segTotal),
			len(a.onPath), fmtDur(held), fmtDur(longest), a.takes, fmtDur(a.total), fmtDur(a.most))
	}
	o.printf("  %-14s %10s %5.1f%%", noWriteHold, fmtDur(noHold), pct(noHold, segTotal))
	for _, k := range sortedKeysByValue(noHoldBy) {
		o.printf("    %-38s %10s %5.1f%%", k, fmtDur(noHoldBy[k]), pct(noHoldBy[k], segTotal))
	}
	printHoldLengths(o, ordered, holds, pathWait, waitParts, segTotal, windowed)
	if noHold > 0 {
		o.printf("")
		shape.print(o, noHold)
		account.print(o, noHold, g.Header.ReadHoldMinNS, opts.Top)
	}
	if account.bands != nil {
		span := [2]int64{g.Start, g.End}
		if windowed {
			span = [2]int64{from, to}
		}
		account.bands.print(o, span, lock)
		account.bands.printSeconds(o, span, opts.Top, opts.Seconds)
	}
	o.printf("")
	printHandoffs(o, holds)
	if opts.CPU != nil {
		printHandoffBands(o, holds, opts.CPU)
	}
	printSchedLatencies(o, g.Header.SchedLatencies)

	if a := kinds["publication"]; a != nil {
		ps := publicationsOf(g, holds)
		o.printf("")
		o.printf("publication: %d %s ops in the recording; %d of them took the lock, in %d holds, %s held:",
			len(ps.ops), publishClass, ps.tookLock, ps.holds, fmtDur(ps.held))
		if len(ps.ops) > 0 {
			per := ps.perOp()
			o.printf("  hold per op (an op that took none counts 0): p50 %s p99 %s max %s",
				fmtDur(quantile(slices.Clone(per), 0.5)), fmtDur(quantile(slices.Clone(per), 0.99)), fmtDur(slices.Max(per)))
		}
		o.printf("  other publication holds, taken by no %s op (a waiter's handoff, say): %d holds by %d ops, %s held, longest %s",
			publishClass, len(ps.other), ps.otherOps, fmtDur(ps.otherHeld), fmtDur(ps.otherLongest))

		// What kept the paths waiting, by the call that published, and apart
		// from them the other publication holds by the function that took them.
		published, other := map[string]*pubAgg{}, map[string]*pubAgg{}
		for h, ns := range pathWait {
			if h.Kind != "publication" {
				continue
			}
			by, key := other, takerOf(h)
			if publishedBy(h) {
				by, key = published, publishingCall(h)
			}
			p := by[key]
			if p == nil {
				p = &pubAgg{call: key, takers: map[uint64]bool{}}
				by[key] = p
			}
			p.holds++
			p.wait += ns
			p.hold += h.Dur()
			p.longest = max(p.longest, h.Dur())
			if h.TakerID != 0 {
				p.takers[h.TakerID] = true
			}
		}
		printPubs := func(title, head string, by map[string]*pubAgg) {
			if len(by) == 0 {
				return
			}
			o.printf("%s", title)
			o.printf("  %-44s %6s %6s %10s %10s %10s", head, "ops", "holds", "path_wait", "hold", "longest")
			list := make([]*pubAgg, 0, len(by))
			for _, p := range by {
				list = append(list, p)
			}
			slices.SortFunc(list, func(a, b *pubAgg) int { return cmp.Or(cmpInt64(b.wait, a.wait), cmp.Compare(a.call, b.call)) })
			for i, p := range list {
				if i == opts.Top {
					o.printf("  … %d more (raise `top`)", len(list)-opts.Top)
					break
				}
				o.printf("  %-44s %6d %6d %10s %10s %10s", p.call, len(p.takers), p.holds, fmtDur(p.wait), fmtDur(p.hold), fmtDur(p.longest))
			}
		}
		printPubs("  by the call that published, over the holds of its publishResult op that kept a path waiting:", "call", published)
		printPubs("  other publication holds that kept a path waiting, by the function that took the lock:", "function", other)
	}

	if a := kinds["part"]; a != nil {
		o.printf("")
		o.printf("part: %d holds in the recording, %s held; by the step that took the lock (the outermost function of the stack that names one), over the holds that kept a path waiting; under each step, the function that took the lock:", a.takes, fmtDur(a.total))
		o.printf("  %-34s %6s %10s %10s %10s", "step / taking function", "holds", "path_wait", "hold", "longest")
		steps := map[string]*stepAgg{}
		for h, ns := range pathWait {
			if h.Kind != "part" {
				continue
			}
			step, taker := partStep(h.Stack), takerOf(h)
			sa := steps[step]
			if sa == nil {
				sa = &stepAgg{step: step, takers: map[string]*stepAgg{}}
				steps[step] = sa
			}
			ta := sa.takers[taker]
			if ta == nil {
				ta = &stepAgg{step: taker}
				sa.takers[taker] = ta
			}
			sa.add(h, ns)
			ta.add(h, ns)
		}
		list := make([]*stepAgg, 0, len(steps))
		var unmapped int64
		for _, s := range steps {
			list = append(list, s)
			if strings.HasPrefix(s.step, unmappedStep) {
				unmapped += s.wait
			}
		}
		slices.SortFunc(list, func(a, b *stepAgg) int { return cmp.Or(cmpInt64(b.wait, a.wait), cmp.Compare(a.step, b.step)) })
		for i, s := range list {
			if i == opts.Top {
				o.printf("  … %d more steps (raise `top`)", len(list)-opts.Top)
				break
			}
			o.printf("  %-34s %6d %10s %10s %10s", s.step, s.holds, fmtDur(s.wait), fmtDur(s.hold), fmtDur(s.longest))
			takers := make([]*stepAgg, 0, len(s.takers))
			for _, t := range s.takers {
				takers = append(takers, t)
			}
			slices.SortFunc(takers, func(a, b *stepAgg) int { return cmp.Or(cmpInt64(b.wait, a.wait), cmp.Compare(a.step, b.step)) })
			for j, t := range takers {
				if j == partTakers {
					o.printf("    … %d more taking functions", len(takers)-partTakers)
					break
				}
				o.printf("    %-32s %6d %10s %10s %10s", t.step, t.holds, fmtDur(t.wait), fmtDur(t.hold), fmtDur(t.longest))
			}
		}
		o.printf("  %s of the part holds' path wait (%.1f%%) is under no named step", fmtDur(unmapped), pct(unmapped, a.pathWait))
	}

	o.printf("")
	o.printf("stacks that kept a path waiting (innermost %d functions), by path wait:", stackKeyDepth)
	stacks := map[string]*stackAgg{}
	for h, ns := range pathWait {
		key := strings.Join(h.Stack[:min(len(h.Stack), stackKeyDepth)], " < ")
		sa := stacks[h.Kind+"\x00"+key]
		if sa == nil {
			sa = &stackAgg{kind: h.Kind, key: key}
			stacks[h.Kind+"\x00"+key] = sa
		}
		sa.holds++
		sa.wait += ns
		sa.hold += h.Dur()
	}
	list := make([]*stackAgg, 0, len(stacks))
	for _, s := range stacks {
		list = append(list, s)
	}
	slices.SortFunc(list, func(a, b *stackAgg) int {
		return cmp.Or(cmpInt64(b.wait, a.wait), cmp.Compare(a.kind, b.kind), cmp.Compare(a.key, b.key))
	})
	for i, s := range list {
		if i == opts.Top {
			o.printf("  … %d more stacks (raise `top`)", len(list)-opts.Top)
			break
		}
		o.printf("  %10s %6d holds %10s held  %-11s %s", fmtDur(s.wait), s.holds, fmtDur(s.hold), s.kind, cmp.Or(s.key, "(no stack)"))
	}
	return nil
}

// holdsWindow is the window of the dump that opts bounds the holds view to:
// the time of the paths' waits that lies in it is what the view reports. It
// is given by from and to together, in ms from the dump's start, as the window
// view's are; windowed is false when both are negative (omitted). Zero is a
// bound like any other.
func holdsWindow(g *Graph, opts Options) (from, to int64, windowed bool, err error) {
	switch {
	case opts.FromMS < 0 && opts.ToMS < 0:
		return 0, 0, false, nil
	case opts.FromMS < 0 || opts.ToMS < 0:
		return 0, 0, false, fmt.Errorf("the holds view's window needs both from and to (from %gms, to %gms)", opts.FromMS, opts.ToMS)
	case opts.ToMS <= opts.FromMS:
		return 0, 0, false, fmt.Errorf("the holds view's window is empty (from %gms, to %gms)", opts.FromMS, opts.ToMS)
	}
	return g.Start + int64(opts.FromMS*1e6), g.Start + int64(opts.ToMS*1e6), true, nil
}

// beganBehind says what held the lock when the wait w began, for the time of
// the wait that no hold for writing covered.
func beganBehind(w *Wait) string {
	switch w.HolderID {
	case wcprof.HolderReaders:
		return "began behind readers"
	case wcprof.HolderUnknown, 0:
		return "began with the holder unknown"
	}
	return "began behind a hold, then no hold"
}

// stackKeyDepth is how many of a hold's innermost functions the holds view
// tells stacks apart by.
const stackKeyDepth = 3

// partTakers bounds the taking functions printed under a part step.
const partTakers = 4

type stackAgg struct {
	kind, key string
	holds     int
	wait      int64
	hold      int64
}

type pubAgg struct {
	call    string
	holds   int
	wait    int64
	hold    int64
	longest int64
	takers  map[uint64]bool
}

// stepAgg is a row of the part table: a step, or one function that took the
// lock under it.
type stepAgg struct {
	step                string
	holds               int
	wait, hold, longest int64
	takers              map[string]*stepAgg
}

func (s *stepAgg) add(h *Hold, wait int64) {
	s.holds++
	s.wait += wait
	s.hold += h.Dur()
	s.longest = max(s.longest, h.Dur())
}

// publishClass is the class of the op a call's result is published under: the
// step that takes the lock as a publication for the result it publishes.
const publishClass = "dagql.publishResult"

// publishedBy reports whether h is a result's publication: a hold taken for
// publication by a publishResult op. Other publication holds, such as the
// handoff a waiter takes under its own call op once the publishing op has
// ended, are not.
func publishedBy(h *Hold) bool {
	return h.Kind == "publication" && h.Taker != nil && h.Taker.Class == publishClass
}

// publications are the publication holds of a recording: those taken by each
// publishResult op, and the rest.
type publications struct {
	// ops are all the publishResult ops of the recording, and heldBy the
	// time each held the lock for publication (0 for one that took none).
	ops    []*Op
	heldBy map[*Op]int64
	// tookLock is how many of them took it, in holds holds that lasted held.
	tookLock, holds int
	held            int64
	// other are the publication holds no publishResult op took, by otherOps
	// ops.
	other        []*Hold
	otherOps     int
	otherHeld    int64
	otherLongest int64
}

func publicationsOf(g *Graph, holds []*Hold) *publications {
	ps := &publications{heldBy: map[*Op]int64{}}
	for _, op := range g.Ops {
		if op.Class == publishClass {
			ps.ops = append(ps.ops, op)
		}
	}
	otherTakers := map[uint64]bool{}
	for _, h := range holds {
		switch {
		case publishedBy(h):
			if _, ok := ps.heldBy[h.Taker]; !ok {
				ps.tookLock++
			}
			ps.heldBy[h.Taker] += h.Dur()
			ps.holds++
			ps.held += h.Dur()
		case h.Kind == "publication":
			ps.other = append(ps.other, h)
			if h.TakerID != 0 {
				otherTakers[h.TakerID] = true
			}
			ps.otherHeld += h.Dur()
			ps.otherLongest = max(ps.otherLongest, h.Dur())
		}
	}
	ps.otherOps = len(otherTakers)
	return ps
}

// perOp is the time each publishResult op held the lock for publication.
func (ps *publications) perOp() []int64 {
	per := make([]int64, 0, len(ps.ops))
	for _, op := range ps.ops {
		per = append(per, ps.heldBy[op])
	}
	return per
}

// publishingCall is the call a publication hold was taken for: the class of
// the nearest call, call_exec or lazy op at or above the op that took the
// lock. That op is the dagql.publishResult step, a child of the call's
// execution.
func publishingCall(h *Hold) string {
	if h.Taker == nil {
		return "(no op)"
	}
	for p := h.Taker; p != nil; p = p.Parent {
		switch p.Kind {
		case "call", "call_exec", "lazy":
			return p.Class
		}
	}
	return "(under no call) " + h.Taker.Class
}

// takerOf is the function that took the lock: the first of the stack.
func takerOf(h *Hold) string {
	if len(h.Stack) == 0 {
		return "(no stack)"
	}
	return h.Stack[0]
}

// unmappedStep starts the name of a part step the table doesn't name.
const unmappedStep = "(unmapped) "

// partSteps name the steps of the part machinery that take the lock. A step
// is named by the functions on a hold's stack, matched by a lower-case
// substring: the stack is searched from its outermost function in, so the
// step is the entry the lock was taken from, and the first step of the table
// that has a match in a function wins.
var partSteps = []struct {
	step     string
	patterns []string
}{
	{"prefetcher", []string{"partprefetcher"}},
	{"capture", []string{"capture"}},
	{"read on demand", []string{
		"demandpart", "evaluateacquired", "runlazyoperationdecision", "joinlazyevaluation",
		"runcallforpart", "usespartacquisition", "selectdemandpartsource", "checkpartsources",
		"scanpartsources",
	}},
	{"install", []string{"readypart", "installchainpart", "settlepart", "prepareevaluatedparts"}},
	// A native evaluation takes the lock to enter the part's gate and again to
	// publish what its body wrote (PartHost.RunNative), a lazy task takes it to
	// end its body in the part's gate (endPartTaskBody), and then to release
	// the row it held (releasePartRow).
	{"native evaluation", []string{"runnative"}},
	{"end of task body", []string{"endparttaskbody"}},
	{"release", []string{"releasepartrow"}},
}

// partStep is the step of the part machinery that the stack's outermost
// function naming one is part of, or the outermost function, marked as
// unmapped, when no function of the stack names a step.
func partStep(stack []string) string {
	for i := len(stack) - 1; i >= 0; i-- {
		l := strings.ToLower(stack[i])
		for _, s := range partSteps {
			for _, pat := range s.patterns {
				if strings.Contains(l, pat) {
					return s.step
				}
			}
		}
	}
	if len(stack) == 0 {
		return unmappedStep + "(no stack)"
	}
	return unmappedStep + stack[len(stack)-1]
}

// sortedKeysByValue are m's keys, largest value first.
func sortedKeysByValue(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmpInt64(m[b], m[a]), cmp.Compare(a, b)) })
	return keys
}
