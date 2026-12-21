package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/dagger/dagger/engine/wcprof"
)

// ---- what the time no write hold covered was --------------------------------
//
// A wait on a lock has to outlast the holds for reading that were in progress
// when it began, and the hand-off: the lock is free and changes hands. Neither
// is a hold for writing, so the holds view cannot name them as it names the
// writers. A dump records the holds for reading that lasted at least
// Header.ReadHoldMinNS (DumpTypeReadHold), and, for each hold for writing that
// waited, how long it took to get the lock once it was free (Hold.Handoff).
// The time of a wait that no hold for writing covered then divides into:
//
//   - hand-off: the time the lock was free and being taken, as the hold for
//     writing that took it recorded it, whether the waiter took it or another
//     writer did first. It is the last part of the gap before that hold, and
//     none of it lies in a hold for writing;
//   - named reads: of the rest, the time a recorded hold for reading explains,
//     found as the critical path finds what a wait waited for: walking back
//     from the end of the time to explain, the hold for reading that ended
//     latest explains the time back to where it began, and what lies before
//     that is explained the same way;
//   - unknown: the rest. It holds the holds for reading shorter than the
//     threshold, which the dump doesn't record, the time readers took to run
//     once the lock was free of the writer, and anything else that kept the
//     waiter out.
//
// The hand-off is taken out first, because no hold for reading is in progress
// while the lock is being handed over.
//
// The account is also told by the length of the stretch no hold for writing
// covered (the time between two holds for writing, inside the wait), which
// says whether the unknown lies in many short stretches, as a lock that keeps
// changing hands leaves, or in few long ones, as a stall leaves.

// readIndex finds the holds for reading that overlap an interval. The holds
// overlap one another, so it keeps, for each hold, the latest end of those
// that start no later: the holds that end by an instant are then a prefix.
type readIndex struct {
	reads  []*ReadHold // by start
	maxEnd []int64     // maxEnd[i] is the latest end of reads[:i+1]
}

func newReadIndex(reads []*ReadHold) *readIndex {
	x := &readIndex{reads: reads, maxEnd: make([]int64, len(reads))}
	var latest int64
	for i, r := range reads {
		latest = max(latest, r.End)
		x.maxEnd[i] = latest
	}
	return x
}

// explain calls f with each hold for reading that explains time in [from, to),
// and the interval [a, b) of it that it explains, walking back from to as
// described above, and gap, unless nil, with each stretch it does not explain,
// from the latest back. It returns the time it did not explain.
func (x *readIndex) explain(from, to int64, f func(r *ReadHold, a, b int64), gap func(a, b int64)) int64 {
	if to <= from {
		return 0
	}
	// The first hold that ends after from, or one before it that starts
	// earlier: the holds before it all end by from.
	first := sort.Search(len(x.reads), func(i int) bool { return x.maxEnd[i] > from })
	var cands []*ReadHold
	for i := first; i < len(x.reads) && x.reads[i].Start < to; i++ {
		if x.reads[i].End > from {
			cands = append(cands, x.reads[i])
		}
	}
	// Latest end first: walking back from t, the first hold that started
	// before t is the one that ended latest. Holds passed over started at or
	// after t, and t only decreases, so the scan never revisits them.
	slices.SortFunc(cands, func(a, b *ReadHold) int {
		return cmp.Or(cmpInt64(b.End, a.End), cmpInt64(b.Start, a.Start))
	})
	explained := int64(0)
	t, i := to, 0
	for t > from {
		for i < len(cands) && cands[i].Start >= t {
			i++
		}
		if i == len(cands) || cands[i].End <= from {
			break
		}
		r := cands[i]
		i++
		e, s := min(r.End, t), max(r.Start, from)
		if gap != nil && t > e {
			gap(e, t)
		}
		if e > s {
			explained += e - s
			f(r, s, e)
		}
		t = s
	}
	if gap != nil && t > from {
		gap(from, t)
	}
	return (to - from) - explained
}

// handoffsIn calls f with each hold for writing whose hand-off lies in
// [from, to), and the part of the hand-off that does. The holds take turns, so
// their hand-offs follow one another and do not overlap, and none of them
// overlaps a hold for writing.
func handoffsIn(holds []*Hold, from, to int64, f func(h *Hold, a, b int64)) {
	// A hold that starts at or before from took the lock before from.
	i, _ := slices.BinarySearchFunc(holds, from, func(h *Hold, t int64) int {
		if h.Start <= t {
			return -1
		}
		return 1
	})
	for ; i < len(holds); i++ {
		h := holds[i]
		start := h.Start - h.Handoff
		if start >= to {
			break
		}
		if h.Handoff <= 0 {
			continue
		}
		if a, b := max(start, from), min(h.Start, to); b > a {
			f(h, a, b)
		}
	}
}

// readAgg is what the holds for reading of one kind of work, or one stack,
// explained of the time no hold for writing covered.
type readAgg struct {
	kind, key string
	ns        int64
	// reads are the distinct holds that explained some of it.
	reads map[*ReadHold]bool
}

func (a *readAgg) add(r *ReadHold, ns int64) {
	a.ns += ns
	if a.reads == nil {
		a.reads = map[*ReadHold]bool{}
	}
	a.reads[r] = true
}

// wholeDur is the whole duration of the distinct holds, and the longest.
func (a *readAgg) wholeDur() (total, longest int64) {
	for r := range a.reads {
		total += r.Dur()
		longest = max(longest, r.Dur())
	}
	return total, longest
}

// noWriteAccount says what the time of the waits on a lock that no hold for
// writing covered was: named reads, hand-off, or unknown.
type noWriteAccount struct {
	reads *readIndex
	// named is the time holds for reading explain, by kind of work and by
	// kind of work with the innermost stackKeyDepth functions of the stack.
	named   int64
	byKind  map[string]*readAgg
	byStack map[string]*readAgg
	// handoff is the time inside the hand-offs of holds for writing, and
	// handoffs the distinct holds whose hand-off it was.
	handoff   int64
	handoffs  map[*Hold]bool
	unknown   int64
	unknownBy map[string]int64
	// unknownSides is the unknown time by what lay on either side of each
	// stretch of it (sideKey).
	unknownSides map[[2]string]int64
	// writers are the waits of the takes of the lock for writing, and pending
	// what the unknown stretches were by whether one of them spanned each
	// (pendKey).
	writers *writerWaits
	pending map[pendKey]*pendAgg
	// bands, when there is a series of the engine's CPU use, is the account by
	// band of it.
	bands *bandAccount
	// byLength is what the time was, by the length of the stretch no hold for
	// writing covered that it lay in (gapLengths).
	byLength [len(gapLengths)]stretchAgg
}

// stretchAgg is what the stretches of one length held.
type stretchAgg struct {
	n                       int
	named, handoff, unknown int64
}

func newNoWriteAccount(g *Graph, s *holdSplitter) *noWriteAccount {
	return &noWriteAccount{
		reads:     newReadIndex(g.readHoldsOn(s.lock)),
		byKind:    map[string]*readAgg{},
		byStack:   map[string]*readAgg{},
		handoffs:  map[*Hold]bool{},
		unknownBy: map[string]int64{},

		unknownSides: map[[2]string]int64{},
		writers:      newWriterWaits(g, s),
		pending:      map[pendKey]*pendAgg{},
	}
}

// What lay on either side of a stretch of unknown time: what ended before it
// and what began after it.
const (
	afterWait     = "the wait began"
	afterWrite    = "a write hold ended"
	afterRead     = "a read ended"
	afterHandoff  = "a hand-off ended"
	beforeWait    = "the wait ended"
	beforeWrite   = "a write hold began"
	beforeRead    = "a read began"
	beforeHandoff = "a hand-off began"
)

// add accounts for the time of the wait segment p, inside the splitter's
// window if it has one, that no hold for writing covered. What lies on either
// side of a stretch of time is read in the whole wait, and the window charges
// only the part of the stretch inside it, so that a window's edge, which is
// not where anything was recorded, never gives a stretch a neighbor it did not
// have.
func (n *noWriteAccount) add(s *holdSplitter, p *pathNode) {
	from, to := s.span(p)
	if to <= from {
		return
	}
	if n.bands != nil {
		n.bands.addWait(from, to)
		before := n.named + n.handoff + n.unknown
		defer func() { n.bands.addSegment(from, n.named+n.handoff+n.unknown-before) }()
	}
	// The pieces of the whole wait no hold for writing covers.
	var pieces [][2]int64
	cursor := p.from
	overlapping(s.holds, p.from, p.to, func(h *Hold, _ int64) {
		if start := max(p.from, h.Start); start > cursor {
			pieces = append(pieces, [2]int64{cursor, start})
		}
		cursor = max(cursor, min(h.End, p.to))
	})
	if cursor < p.to {
		pieces = append(pieces, [2]int64{cursor, p.to})
	}
	// Each piece is cut at the hand-offs in it: what lies between them is for
	// the holds for reading to explain.
	for _, piece := range pieces {
		charged := [2]int64{max(piece[0], from), min(piece[1], to)}
		if charged[1] <= charged[0] {
			continue
		}
		named, handoff, unknown := n.named, n.handoff, n.unknown
		// What lay before the piece and what begins after it: a hold for
		// writing, or the edge of the wait.
		after, before := afterWrite, beforeWrite
		if piece[0] == p.from {
			after = afterWait
		}
		if piece[1] == p.to {
			before = beforeWait
		}
		cursor := piece[0]
		handoffsIn(s.holds, piece[0], piece[1], func(h *Hold, a, b int64) {
			n.readsIn(p, cursor, a, after, beforeHandoff, from, to)
			if a, b := max(a, from), min(b, to); b > a {
				n.handoff += b - a
				if n.bands != nil {
					n.bands.add(a, b, timeHandoff)
				}
				n.handoffs[h] = true
			}
			cursor, after = b, afterHandoff
		})
		n.readsIn(p, cursor, piece[1], after, before, from, to)
		// The stretch is told by its length inside the wait and the window.
		length := charged[1] - charged[0]
		i := 0
		for i < len(gapLengths)-1 && length >= gapLengths[i].below {
			i++
		}
		agg := &n.byLength[i]
		agg.n++
		agg.named += n.named - named
		agg.handoff += n.handoff - handoff
		agg.unknown += n.unknown - unknown
	}
}

// readsIn accounts for [from, to) of the wait p, time that neither a hold for
// writing nor the hand-off covers: by the holds for reading that explain it,
// and the rest as unknown. after is what lay before from and before what began
// at to, for the unknown stretches that reach them. Only the part inside
// [charge0, charge1) is charged.
func (n *noWriteAccount) readsIn(p *pathNode, from, to int64, after, before string, charge0, charge1 int64) {
	if to <= from {
		return
	}
	n.reads.explain(from, to, func(r *ReadHold, a, b int64) {
		a, b = max(a, charge0), min(b, charge1)
		if b <= a {
			return
		}
		ns := b - a
		n.named += ns
		if n.bands != nil {
			n.bands.add(a, b, timeNamed)
		}
		kind := n.byKind[r.Kind]
		if kind == nil {
			kind = &readAgg{kind: r.Kind}
			n.byKind[r.Kind] = kind
		}
		kind.add(r, ns)
		key := strings.Join(r.Stack[:min(len(r.Stack), stackKeyDepth)], " < ")
		stack := n.byStack[r.Kind+"\x00"+key]
		if stack == nil {
			stack = &readAgg{kind: r.Kind, key: key}
			n.byStack[r.Kind+"\x00"+key] = stack
		}
		stack.add(r, ns)
	}, func(a, b int64) {
		// An unexplained stretch lies after the end of a hold for reading
		// unless it begins where the time to explain does, and ends where a
		// hold for reading began unless it ends where that time does.
		side := [2]string{afterRead, beforeRead}
		if a == from {
			side[0] = after
		}
		if b == to {
			side[1] = before
		}
		a, b = max(a, charge0), min(b, charge1)
		if b <= a {
			return
		}
		n.unknownSides[side] += b - a
		n.unknown += b - a
		n.unknownBy[beganBehind(p.via)] += b - a
		n.pend(side, p, a, b)
		if n.bands != nil {
			n.bands.add(a, b, kindOfSides(side))
		}
	})
}

// print says what the noHold time was, in the order named reads, hand-off,
// unknown. readMin is the dump's threshold for recording a hold for reading.
func (n *noWriteAccount) print(o *out, noHold, readMin int64, top int) {
	o.printf("  what that time was (named reads, the hand-off, or unknown; each from a different record):")
	switch {
	case readMin > 0:
		o.printf("    named reads: holds for reading recorded at %s or longer", fmtDur(readMin))
	case len(n.reads.reads) > 0:
		o.printf("    named reads: holds for reading the dump records (it says no threshold)")
	default:
		o.printf("    named reads: the dump records no hold for reading (an engine from before they were recorded?)")
	}
	o.printf("    %-38s %10s %5.1f%%", "named reads", fmtDur(n.named), pct(n.named, noHold))
	o.printf("    %-38s %10s %5.1f%%  %d holds' hand-offs", "hand-off", fmtDur(n.handoff), pct(n.handoff, noHold), len(n.handoffs))
	o.printf("    %-38s %10s %5.1f%%", "unknown", fmtDur(n.unknown), pct(n.unknown, noHold))
	for _, k := range sortedKeysByValue(n.unknownBy) {
		o.printf("      %-36s %10s %5.1f%%", k, fmtDur(n.unknownBy[k]), pct(n.unknownBy[k], noHold))
	}
	if n.unknown > 0 {
		o.printf("    unknown, by what was recorded on either side of each stretch of it:")
		sides := make([][2]string, 0, len(n.unknownSides))
		for side := range n.unknownSides {
			sides = append(sides, side)
		}
		slices.SortFunc(sides, func(a, b [2]string) int {
			return cmp.Or(cmpInt64(n.unknownSides[b], n.unknownSides[a]), cmp.Compare(a[0]+a[1], b[0]+b[1]))
		})
		for _, side := range sides {
			o.printf("      after %-26s before %-26s %10s %5.1f%%", side[0], side[1], fmtDur(n.unknownSides[side]), pct(n.unknownSides[side], noHold))
		}
		n.printPending(o)
	}
	o.printf("  by the length of the stretch no hold for writing covered, inside the wait (what share of each stretch's time was what):")
	o.printf("    %-14s %9s %10s %6s | %7s %9s %8s", "length", "stretches", "time", "%", "named", "hand-off", "unknown")
	for i, b := range gapLengths {
		a := n.byLength[i]
		if a.n == 0 {
			continue
		}
		total := a.named + a.handoff + a.unknown
		o.printf("    %-14s %9d %10s %5.1f%% | %6.1f%% %8.1f%% %7.1f%%", b.name, a.n, fmtDur(total), pct(total, noHold),
			pct(a.named, total), pct(a.handoff, total), pct(a.unknown, total))
	}
	if len(n.byKind) == 0 {
		return
	}
	o.printf("  named reads by the kind of work that read. Time explained, and the distinct holds for reading that explained it, their whole duration and the longest:")
	o.printf("    %-14s %10s %6s | %6s %10s %10s", "kind", "explained", "%", "reads", "hold", "longest")
	kinds := aggsByTime(n.byKind)
	for _, a := range kinds {
		total, longest := a.wholeDur()
		o.printf("    %-14s %10s %5.1f%% | %6d %10s %10s", a.kind, fmtDur(a.ns), pct(a.ns, noHold), len(a.reads), fmtDur(total), fmtDur(longest))
	}
	o.printf("  named reads by the code that released them (innermost %d functions):", stackKeyDepth)
	for i, a := range aggsByTime(n.byStack) {
		if i == top {
			o.printf("    … %d more stacks (raise `top`)", len(n.byStack)-top)
			break
		}
		_, longest := a.wholeDur()
		o.printf("    %10s %5.1f%% %6d reads, longest %10s  %-11s %s", fmtDur(a.ns), pct(a.ns, noHold), len(a.reads), fmtDur(longest), a.kind, cmp.Or(a.key, "(no stack)"))
	}
}

// aggsByTime are m's values, the most time first.
func aggsByTime(m map[string]*readAgg) []*readAgg {
	list := make([]*readAgg, 0, len(m))
	for _, a := range m {
		list = append(list, a)
	}
	slices.SortFunc(list, func(a, b *readAgg) int {
		return cmp.Or(cmpInt64(b.ns, a.ns), cmp.Compare(a.kind, b.kind), cmp.Compare(a.key, b.key))
	})
	return list
}

// printHandoffs says how long the holds for writing of the lock that waited
// took to get it once it was free, over the whole recording.
func printHandoffs(o *out, holds []*Hold) {
	var hand []int64
	var total int64
	for _, h := range holds {
		if h.Handoff > 0 {
			hand = append(hand, h.Handoff)
			total += h.Handoff
		}
	}
	if len(hand) == 0 {
		o.printf("hand-offs: none recorded (a hold for writing that waited records the time from the lock being free to its take; none did, or the dump is from an engine from before they were recorded)")
		return
	}
	o.printf("hand-offs (over the whole recording): %d of the %d holds for writing recorded one, the time from the lock being free to their take (they waited, and a release was stamped while they did), %s in all: p50 %s p99 %s max %s",
		len(hand), len(holds), fmtDur(total), fmtDur(quantile(slices.Clone(hand), 0.5)), fmtDur(quantile(slices.Clone(hand), 0.99)), fmtDur(slices.Max(hand)))
}

// schedAbove are the lengths printSchedLatencies counts the share of the
// scheduler's latencies above.
var schedAbove = [...]int64{1_000_000, 10_000_000}

// printSchedLatencies says how long goroutines spent runnable before they ran,
// from the Go runtime's histogram that the dump carries: over the engine
// process's life up to the dump, and sampled by the runtime. A quantile is the
// upper bound of the bucket it falls in. The runtime's buckets are not
// aligned with the lengths asked about, so a share above a length counts the
// buckets that begin at or above it, and says how many samples more are in the
// bucket that spans it, which may hold some of them.
func printSchedLatencies(o *out, buckets []wcprof.DumpBucket) {
	var total uint64
	for _, b := range buckets {
		total += b.Count
	}
	if total == 0 {
		o.printf("scheduler latency: the dump carries no histogram of it (an engine from before it was recorded?)")
		return
	}
	bound := func(b wcprof.DumpBucket) string {
		if b.HiNS == math.MaxInt64 {
			return "over " + fmtDur(b.LoNS)
		}
		return "under " + fmtDur(b.HiNS)
	}
	quantileOf := func(q float64) string {
		want := uint64(math.Ceil(q * float64(total)))
		var seen uint64
		for _, b := range buckets {
			if seen += b.Count; seen >= want {
				return bound(b)
			}
		}
		return bound(buckets[len(buckets)-1])
	}
	shares := make([]string, 0, len(schedAbove))
	for _, above := range schedAbove {
		var n, spanning uint64
		var span wcprof.DumpBucket
		for _, b := range buckets {
			switch {
			case b.LoNS >= above:
				n += b.Count
			case b.HiNS > above:
				spanning += b.Count
				span = b
			}
		}
		share := fmt.Sprintf("%d (%.2f%%) in buckets from %s up", n, 100*float64(n)/float64(total), fmtDur(above))
		if spanning > 0 {
			share += fmt.Sprintf(", and %d more in the bucket from %s to %s that spans it", spanning, fmtDur(span.LoNS), strings.TrimPrefix(bound(span), "under "))
		}
		shares = append(shares, share)
	}
	o.printf("scheduler latency (the Go runtime's sample of how long goroutines were runnable before they ran, over the engine process's life up to the dump): %d samples; p50 %s, p99 %s, max %s; %s",
		total, quantileOf(0.5), quantileOf(0.99), bound(buckets[len(buckets)-1]), strings.Join(shares, "; "))
}
