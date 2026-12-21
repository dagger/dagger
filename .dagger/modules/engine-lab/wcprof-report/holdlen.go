package main

import (
	"math"
)

// ---- how long the paths waited behind each hold, by the hold's length --------
//
// The holds view says, per kind of work, how long the critical paths waited
// behind its holds. It does not say how that wait grows with the length of one
// hold, which bears on whether cutting one long hold into several shorter ones
// would shorten it. The time the paths waited behind a hold is, for each path
// that waited while the hold lasted, the time its wait and the hold overlapped.
// This view tells that time in two parts, by when the path's wait began:
//
//   - queued: before the hold began. The path was already waiting, and waits
//     behind the whole hold, unless its wait ends in it. With q paths queued at
//     the start of every hold, the queued wait of a hold of length L is q·L.
//   - joined: while the hold lasted. The longer the hold, the more paths come in,
//     and each waits for what is left of it. With paths arriving at a steady
//     rate, the joined wait of a hold of length L grows with L².
//
// Each part is told again by what the path waited for: a wait that ended as the
// op took the lock for writing was a writer's, any other a reader's, or a write
// the dump does not tie to the wait. The two wait differently. A writer waits
// for the mutex a hold of the lock for writing releases, which a writer already
// running may take again first. Readers blocked behind a writer are released as
// a group when its hold ends, and the next writer waits for them, but a
// particular blocked reader has no place reserved: a reader that comes in
// before it runs may take the permit its release left, and it blocks again, so
// it can wait through two holds in a row. A recorded wait also begins before
// the reader reaches the lock, so it may not yet have been blocked when a hold
// began.
//
// The recording says how much of the wait was of each. It does not say what a
// split would save: whether a path that was queued would get through between two
// shorter holds depends on how the lock lets waiters in, which no dump records.
//
// A window clips the wait behind a hold and leaves the hold whole, so over a
// hold's whole length the wait would come out too small. A report of a window
// leaves the view out.

// holdLengths are the lengths a kind's holds are told apart by, each up to
// below.
var holdLengths = [...]struct {
	name  string
	below int64
}{
	{"under 100µs", 100_000},
	{"100µs to 1ms", 1_000_000},
	{"1 to 3ms", 3_000_000},
	{"3 to 10ms", 10_000_000},
	{"10 to 30ms", 30_000_000},
	{"30 to 100ms", 100_000_000},
	{"100ms and over", 1 << 62},
}

const (
	// holdLengthShare is the share of the paths' wait on the lock, in per cent,
	// that a kind of work's holds must have kept them waiting for the view to
	// tell them by length.
	holdLengthShare = 2.0
	// holdLengthMin is the fewest holds of a kind the view fits a line over.
	holdLengthMin = minFit
)

// holdWaitParts is the time the paths waited behind a hold, told by when each
// path's wait began and by what it waited for: queued is the part of it of
// waits that began before the hold did, and queuedWriters and joinedWriters the
// parts of the queued time and of the rest (joined) that were of waits that
// took the lock for writing.
type holdWaitParts struct {
	queued, queuedWriters, joinedWriters int64
}

// add counts ns of a path's wait behind the hold.
func (p *holdWaitParts) add(ns int64, queued, writer bool) {
	switch {
	case queued && writer:
		p.queued += ns
		p.queuedWriters += ns
	case queued:
		p.queued += ns
	case writer:
		p.joinedWriters += ns
	}
}

// holdLengthAgg is what the holds of one kind of one length amount to: wait is
// the time the paths waited behind them, and parts how that time divides.
type holdLengthAgg struct {
	holds, onPath int
	held          int64
	wait          int64
	parts         holdWaitParts
}

// printHoldLengths tells, for each kind of work whose holds kept the paths
// waiting for at least holdLengthShare of the time they waited on the lock, its
// holds by length and the time the paths waited behind them, in all and as
// queued, joined and by writers (pathWait and waitParts, by hold, from holdsView), then how the wait
// followed the length. total is the time the paths waited on the lock. kinds
// are in the order the holds view lists them. A window clips the wait and not
// the hold, so a windowed report says it leaves the view out.
func printHoldLengths(o *out, kinds []*holdKindAgg, holds []*Hold, pathWait map[*Hold]int64, waitParts map[*Hold]*holdWaitParts, total int64, windowed bool) {
	if windowed {
		o.printf("")
		o.printf("the holds by length are not told for a window: it clips the time the paths waited behind a hold, not the hold")
		return
	}
	byKind := map[string][]*Hold{}
	for _, h := range holds {
		byKind[h.Kind] = append(byKind[h.Kind], h)
	}
	first := true
	for _, a := range kinds {
		if total == 0 || 100*float64(a.pathWait)/float64(total) < holdLengthShare {
			continue
		}
		if first {
			o.printf("")
			o.printf("the holds of each kind that kept the paths waiting for %.0f%% or more of their wait on the lock, by the hold's length. All of the kind's holds in the recording count, those no path waited behind too. A hold's wait is the time the paths waited behind it: queued if the path's wait began before the hold did, joined if it began while the hold lasted. Per ms held is each part over the time held, the average number of paths waiting during it, grouped by when their wait began: queued/ms for those whose wait began before the hold did, joined/ms for those whose wait began while it lasted. A path that joins late adds less to joined/ms than one that joins early. The writers columns are the parts of the queued and of the joined time that were waits which ended as the op took the lock for writing:", holdLengthShare)
			first = false
		}
		of := byKind[a.kind]
		var aggs [len(holdLengths)]holdLengthAgg
		for _, h := range of {
			for i, l := range holdLengths {
				if h.Dur() < l.below {
					g := &aggs[i]
					g.holds++
					g.held += h.Dur()
					if w := pathWait[h]; w > 0 {
						g.onPath++
						g.wait += w
						if p := waitParts[h]; p != nil {
							g.parts.queued += p.queued
							g.parts.queuedWriters += p.queuedWriters
							g.parts.joinedWriters += p.joinedWriters
						}
					}
					break
				}
			}
		}
		o.printf("  %s: %d holds, the paths waited %s behind them", a.kind, len(of), fmtDur(a.pathWait))
		o.printf("    %-16s %7s %10s | %8s %10s %10s %10s %10s %10s %10s | %9s %9s", "hold length", "holds", "held", "on path", "wait", "queued", "writers", "joined", "writers", "per hold", "queued/ms", "joined/ms")
		for i, l := range holdLengths {
			g := aggs[i]
			if g.holds == 0 {
				continue
			}
			q, joined := g.parts.queued, g.wait-g.parts.queued
			o.printf("    %-16s %7d %10s | %8d %10s %10s %10s %10s %10s %10s | %9.2f %9.2f", l.name, g.holds, fmtDur(g.held), g.onPath, fmtDur(g.wait),
				fmtDur(q), fmtDur(g.parts.queuedWriters), fmtDur(joined), fmtDur(g.parts.joinedWriters), fmtDur(g.wait/int64(g.holds)),
				float64(q)/float64(g.held), float64(joined)/float64(g.held))
		}
		printHoldLengthFit(o, of, pathWait)
	}
}

// printHoldLengthFit fits the time the paths waited behind each of holds to the
// hold's length, and to its square, each through the origin, as ms against ms
// and ms². It says how much of the variance of the wait each line explains. A
// line through the origin has no intercept to give, so the share explained is
// what to compare the two by, and a line that explains less than the mean of
// the waits does gives a negative share.
func printHoldLengthFit(o *out, holds []*Hold, pathWait map[*Hold]int64) {
	if len(holds) < holdLengthMin {
		o.printf("    fewer than %d holds: no line is fitted", holdLengthMin)
		return
	}
	x := make([]float64, len(holds))
	x2 := make([]float64, len(holds))
	y := make([]float64, len(holds))
	for i, h := range holds {
		x[i] = float64(h.Dur()) / 1e6
		x2[i] = x[i] * x[i]
		y[i] = float64(pathWait[h]) / 1e6
	}
	line := func(x []float64) (slope, explained float64) {
		var sxy, sxx float64
		for i := range x {
			sxy += x[i] * y[i]
			sxx += x[i] * x[i]
		}
		if sxx == 0 {
			return math.NaN(), math.NaN()
		}
		slope = sxy / sxx
		mean := mean(y)
		var sse, sst float64
		for i := range x {
			sse += (y[i] - slope*x[i]) * (y[i] - slope*x[i])
			sst += (y[i] - mean) * (y[i] - mean)
		}
		if sst == 0 {
			return slope, math.NaN()
		}
		return slope, 1 - sse/sst
	}
	a, ra := line(x)
	b, rb := line(x2)
	o.printf("    over the kind's %d holds, wait = a·length: a = %s ms per ms, explaining %s of the variance; wait = b·length²: b = %s ms per ms², explaining %s",
		len(holds), num("%.3f", a), num("%.2f", ra), num("%.4f", b), num("%.2f", rb))
}
