package main

import (
	"cmp"
	"slices"
	"sort"
)

// ---- does a writer's recorded wait span the stretch? --------------------------
//
// A take of the lock for writing that has to wait records the wait, if it had a
// context, and the dump has its hold. A stretch no recorded hold explains, in a
// path's wait on the lock, can be told by whether such a wait spans it. That is
// a count of the time the recorded waits cover, and says no more than that a
// recorded writer wait was running: it does not say that readers were kept
// out. Go's RWMutex.Unlock restores the reader count before it releases the
// mutex a waiting writer takes, so a writer that waits on that mutex doesn't
// exclude readers that come in the meantime, and the dump has nothing that
// tells readers that were admitted before a writer came from readers that came
// after the last hold ended.
//
// The waiter of a path's wait on the lock may itself be a take for writing,
// whose own wait spans the whole of the wait it is the segment of. So the
// account says both: with any writer's wait counted, and with the waiter's own
// left out.

// writerWaits are the recorded waits of takes of a lock for writing.
type writerWaits struct {
	waits  []*Wait // by start
	maxEnd []int64 // maxEnd[i] is the latest end of waits[:i+1]
	writer map[*Wait]bool
	// takes are the holds of the lock for writing in the recording, and recorded
	// those of them whose wait is among waits (a wait that ended as they took the
	// lock, of the op that took it, or of no op when a single wait and a single
	// hold of no op end and begin then).
	takes, recorded int
	// waited is the time of the waits.
	waited int64
}

func newWriterWaits(g *Graph, s *holdSplitter) *writerWaits {
	x := &writerWaits{writer: map[*Wait]bool{}, takes: len(s.holds)}
	recorded := map[*Hold]bool{}
	// A take under a context with no op records its wait with no op as the
	// waiter, and its hold with no op as the taker. Those are tied by the time
	// the wait ended, when no other wait of no op on the lock ended then.
	noOpEnds := map[int64]int{}
	for _, w := range g.Waits {
		if w.Reason == "lock" && w.Ident == s.lock && w.WaiterID == 0 {
			noOpEnds[w.End]++
		}
	}
	for _, w := range g.Waits {
		if w.Reason != "lock" || w.Ident != s.lock {
			continue
		}
		h := s.tookHold(w)
		if h == nil {
			h = s.tookNoOpHold(w, noOpEnds[w.End])
		}
		if h == nil {
			continue
		}
		x.waits = append(x.waits, w)
		x.writer[w] = true
		x.waited += w.Dur()
		recorded[h] = true
	}
	x.recorded = len(recorded)
	slices.SortStableFunc(x.waits, func(a, b *Wait) int { return cmpInt64(a.Start, b.Start) })
	x.maxEnd = make([]int64, len(x.waits))
	var latest int64
	for i, w := range x.waits {
		latest = max(latest, w.End)
		x.maxEnd[i] = latest
	}
	return x
}

// cover is the time of [a, b) that a writer's wait spans: any writer's, and any
// but own's.
func (x *writerWaits) cover(a, b int64, own *Wait) (all, other int64) {
	first := sort.Search(len(x.waits), func(i int) bool { return x.maxEnd[i] > a })
	allEnd, otherEnd := a, a
	for i := first; i < len(x.waits) && x.waits[i].Start < b; i++ {
		w := x.waits[i]
		if w.End <= a {
			continue
		}
		s, e := max(w.Start, a), min(w.End, b)
		if e > allEnd {
			all += e - max(s, allEnd)
			allEnd = e
		}
		if w != own && e > otherEnd {
			other += e - max(s, otherEnd)
			otherEnd = e
		}
	}
	return all, other
}

// pendKey tells the stretches apart by what lay on either side of them and by
// whether the waiter took the lock for writing.
type pendKey struct {
	side   [2]string
	writer bool
}

// pendAgg is what the stretches of one kind were: how many, their time, and
// how much of it a writer's wait spanned (any, or another's), and how many
// of them it spanned from end to end.
type pendAgg struct {
	n, whole, wholeOther int
	ns, any, other       int64
}

// pend counts the stretch [a, b), of a wait of p that no hold for writing
// covered, with the side it lay on.
func (n *noWriteAccount) pend(side [2]string, p *pathNode, a, b int64) {
	if n.writers == nil {
		return
	}
	key := pendKey{side: side, writer: n.writers.writer[p.via]}
	agg := n.pending[key]
	if agg == nil {
		agg = &pendAgg{}
		n.pending[key] = agg
	}
	all, other := n.writers.cover(a, b, p.via)
	agg.n++
	agg.ns += b - a
	agg.any += all
	agg.other += other
	if all == b-a {
		agg.whole++
	}
	if other == b-a {
		agg.wholeOther++
	}
}

// printPending says, for the stretches of unknown time, whether a writer's wait
// spanned them.
func (n *noWriteAccount) printPending(o *out) {
	x := n.writers
	if x == nil || len(n.pending) == 0 {
		return
	}
	o.printf("    does a recorded writer's wait span those stretches? A take of the lock for writing that had to wait records its wait if it had a context, so %d of the %d takes of the lock for writing in the recording (%.1f%%) recorded one that ended as they took it, %s of waiting, and the shares are of the waits recorded. They say that a writer's wait was running over a stretch, not that readers were kept out of it: Go's RWMutex.Unlock restores the reader count before a writer waiting on its mutex takes it, so readers can come in while a writer waits. `any` counts any writer's wait, the waiter's own too when it took the lock for writing; `another` leaves the waiter's own out; `whole` is the share of the stretches, by number, spanned from end to end:",
		x.recorded, x.takes, pct(int64(x.recorded), int64(x.takes)), fmtDur(x.waited))
	o.printf("      %-54s %-6s %9s %10s | %10s %6s %6s | %10s %6s %6s", "stretch, by what lay on either side", "waiter", "stretches", "time", "any", "%", "whole", "another", "%", "whole")
	keys := make([]pendKey, 0, len(n.pending))
	for k := range n.pending {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b pendKey) int {
		return cmp.Or(cmpInt64(n.pending[b].ns, n.pending[a].ns), cmp.Compare(a.side[0]+a.side[1], b.side[0]+b.side[1]), cmp.Compare(boolInt(a.writer), boolInt(b.writer)))
	})
	row := func(label, waiter string, a *pendAgg) {
		o.printf("      %-54s %-6s %9d %10s | %10s %5.1f%% %5.1f%% | %10s %5.1f%% %5.1f%%", label, waiter, a.n, fmtDur(a.ns),
			fmtDur(a.any), pct(a.any, a.ns), 100*float64(a.whole)/float64(max(a.n, 1)),
			fmtDur(a.other), pct(a.other, a.ns), 100*float64(a.wholeOther)/float64(max(a.n, 1)))
	}
	var asked [2]pendAgg
	for _, k := range keys {
		a := n.pending[k]
		waiter := "reader"
		if k.writer {
			waiter = "writer"
		}
		row("after "+k.side[0]+", before "+k.side[1], waiter, a)
		if k.side[1] == beforeRead && (k.side[0] == afterRead || k.side[0] == afterWrite) {
			t := &asked[boolInt(k.writer)]
			t.n += a.n
			t.whole += a.whole
			t.wholeOther += a.wholeOther
			t.ns += a.ns
			t.any += a.any
			t.other += a.other
		}
	}
	// The stretches from the end of a read or of a write hold to the start of a
	// read, by who waited.
	if asked[0].n+asked[1].n > 0 {
		const askedLabel = "after a read or write hold ended, before a read began"
		o.printf("    the stretches from the end of a read or of a write hold to the start of a read, summed:")
		var both pendAgg
		for i, waiter := range []string{"reader", "writer"} {
			if a := asked[i]; a.n > 0 {
				row(askedLabel, waiter, &a)
			}
			t := asked[i]
			both.n += t.n
			both.whole += t.whole
			both.wholeOther += t.wholeOther
			both.ns += t.ns
			both.any += t.any
			both.other += t.other
		}
		row(askedLabel, "both", &both)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
