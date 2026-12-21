package main

import (
	"math"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/wcprof"
)

// holdWithHandoff records a hold of a lock for writing like hold, that waited,
// and took the lock handoff ms after the lock was free.
func (b *dumpBuilder) holdWithHandoff(id, taker uint64, kind, lock, stack string, start, end, handoff int64) {
	b.hold(id, taker, kind, lock, stack, start, end)
	b.events[len(b.events)-1].HandoffNS = handoff * msNS
}

// readHold records a hold of a lock for reading, as kind of work, released by
// the code stack names, from start to end ms.
func (b *dumpBuilder) readHold(kind, lock, stack string, start, end int64) {
	b.events = append(b.events, wcprof.DumpEvent{
		Type:    wcprof.DumpTypeReadHold,
		ClassID: b.id(kind), IdentID: b.id(lock), MetaID: b.id(stack),
		StartNS: start * msNS, EndNS: end * msNS,
	})
}

// noHoldDump has one critical-path wait on the graph lock, by the op of a call
// that took the lock as the wait ended after a hand-off of 4ms (a hold for
// writing from 60 to 61):
//
//	10-60   the wait, which began behind readers
//	19-20   the hand-off of the hold from 20, which took the lock 1ms after it
//	        was free: a hand-off of another op's take, inside the wait
//	20-25   a hold for writing of another op
//	56-60   the hand-off of the waiter's own take: the lock was free, the
//	        waiter not yet running
//
// so that 10-20 and 25-60 (45ms) are covered by no hold for writing, of which
// the hand-offs are 5ms. The holds for reading, recorded at 1ms or longer:
//
//	5-18    lookup   which explains 10-18, the part inside the wait
//	27-50   upkeep   which explains all of itself, and
//	30-40   lookup   inside it, which explains nothing: the one ending latest
//	                 explains the time
//	70-90   lookup   after the wait
//
// Left to no record: 18-19, 25-27 and 50-56 (9ms).
func noHoldDump(t *testing.T) *Graph {
	t.Helper()
	b := newDump(t)
	b.readMin = msNS
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.call(2, 1, "Query.slow", "main", 0, 100) // exec op 3
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 60)
	b.holdWithHandoff(200, 0, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 20, 25, 1)
	b.holdWithHandoff(201, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 60, 61, 4)
	b.readHold("lookup", "dagql.egraph", "dagql.(*Cache).readLookup < dagql.(*Cache).GetOrInitCall < dagql.(*Server).Select < dagql.run", 5, 18)
	b.readHold("upkeep", "dagql.egraph", "dagql.(*Cache).sweep", 27, 50)
	b.readHold("lookup", "dagql.egraph", "dagql.(*Cache).readLookup < dagql.(*Cache).GetOrInitCall < dagql.(*Server).Select < dagql.run", 30, 40)
	b.readHold("lookup", "dagql.egraph", "dagql.(*Cache).readLookup < dagql.(*Cache).GetOrInitCall < dagql.(*Server).Select < dagql.run", 70, 90)
	return b.graph()
}

// The holds view says what the time no hold for writing covered was: named
// reads, the hand-off, and unknown, which add up to it.
func TestHoldsViewAccountsForTheTimeNoWriteHoldCovered(t *testing.T) {
	g := noHoldDump(t)
	if len(g.ReadHolds) != 4 || g.Holds[1].Handoff != 4*msNS {
		t.Fatalf("loaded %d holds for reading, and holds %+v: want 4, and the second with a hand-off of 4ms", len(g.ReadHolds), g.Holds)
	}
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"(no write hold) 45.00ms 90.0%",
		"named reads: holds for reading recorded at 1.00ms or longer",
		// 8 + 23, the hand-offs of 1ms and 4ms, and 1 + 2 + 6 left over.
		"named reads 31.00ms 68.9%",
		"hand-off 5.00ms 11.1% 2 holds' hand-offs",
		"unknown 9.00ms 20.0%",
		"began behind readers 9.00ms 20.0%",
		// 18-19 and 50-56 lie between the end of a read and a hand-off, 25-27
		// between the end of a write hold and the start of a read.
		"unknown, by what was recorded on either side of each stretch of it:",
		"after a read ended before a hand-off began 7.00ms 15.6%",
		"after a write hold ended before a read began 2.00ms 4.4%",
		// Both stretches no hold for writing covered, 10-20 and 25-60, are 10ms
		// or longer.
		"10ms and over 2 45.00ms 100.0% | 68.9% 11.1% 20.0%",
		// The read from 30 to 40 is inside the one from 27 to 50, which ended
		// later, so it explains nothing: one distinct lookup read, 13ms long.
		"lookup 8.00ms 17.8% | 1 13.00ms 13.00ms",
		"upkeep 23.00ms 51.1% | 1 23.00ms 23.00ms",
		"23.00ms 51.1% 1 reads, longest 23.00ms upkeep dagql.(*Cache).sweep",
		"8.00ms 17.8% 1 reads, longest 13.00ms lookup dagql.(*Cache).readLookup < dagql.(*Cache).GetOrInitCall < dagql.(*Server).Select",
		"hand-offs (over the whole recording): 2 of the 2 holds for writing recorded one, the time from the lock being free to their take (they waited, and a release was stamped while they did), 5.00ms in all: p50 1.00ms p99 4.00ms max 4.00ms",
	)
	// The read after the wait took no time from it, and a stack is kept to its
	// innermost functions.
	if strings.Contains(out, "dagql.run") {
		t.Errorf("a stack is listed past its innermost %d functions:\n%s", stackKeyDepth, out)
	}
}

// With a window, only the time of the waits inside it is accounted for, and
// a hand-off is cut at its edge. The window 12 to 58ms is, of the pieces no
// hold for writing covered (12-20 and 25-58), 6ms of the first read, 23ms of
// the second, 1ms and 2ms of the hand-offs (the second cut at 58), and 9ms
// unknown: 1 + 2 + 6.
func TestHoldsViewAccountsForTheWindowOnly(t *testing.T) {
	out := fields(report(t, noHoldDump(t), Options{View: "holds", Op: 1, FromMS: 12, ToMS: 58}))
	assertContains(t, out,
		"(no write hold) 41.00ms",
		"named reads 29.00ms 70.7%",
		"hand-off 3.00ms 7.3% 2 holds' hand-offs",
		"unknown 9.00ms 22.0%",
		"unknown, by what was recorded on either side of each stretch of it:",
		"after a read ended before a hand-off began 7.00ms 17.1%",
		"after a write hold ended before a read began 2.00ms 4.9%",
		// The stretches inside the window are 12-20 (8ms: 6 read, 1 hand-off, 1
		// unknown) and 25-58 (33ms: 23, 2 and 8).
		"1ms to 10ms 1 8.00ms 19.5% | 75.0% 12.5% 12.5%",
		"10ms and over 1 33.00ms 80.5% | 69.7% 6.1% 24.2%",
	)
}

// What lies on either side of a stretch no hold for writing covered is read in
// the whole wait, and a window charges only the part of the stretch inside it:
// its edge is not where anything was recorded. The stretch 25-27 begins at the
// end of a write hold and ends where a read began, so 25-26 of it is that
// wherever the window ends; and with the window from 26 to 28, 26-27 of it is
// still after a write hold, and 27-28 is the read that began at 27.
func TestHoldsViewReadsWhatLiesBesideAStretchInTheWholeWait(t *testing.T) {
	g := noHoldDump(t)
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 20, ToMS: 26}))
	assertContains(t, out,
		"(no write hold) 1.00ms",
		"unknown 1.00ms 100.0%",
		"after a write hold ended before a read began 1.00ms 100.0%",
	)
	if strings.Contains(out, "before the wait ended") {
		t.Errorf("the window's edge is taken for the wait's end:\n%s", out)
	}
	out = fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 26, ToMS: 28}))
	assertContains(t, out,
		"(no write hold) 2.00ms",
		"named reads 1.00ms 50.0%",
		"unknown 1.00ms 50.0%",
		"after a write hold ended before a read began 1.00ms 50.0%",
	)
}

// The hand-off of a hold for writing cuts a wait whichever op took the lock, as
// long as it lies in the wait: here another op's take, 31-32, whose hand-off
// is 29-31, of which 1ms is in the wait from 10 to 30. The waiter's own take,
// at 40, has a hand-off, 38-40, that is after the wait.
func TestHoldsViewCutsAWaitAtTheHandoffOfAnyTake(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.call(2, 1, "Query.slow", "main", 0, 100) // exec op 3
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 30)
	b.holdWithHandoff(201, 4, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 31, 32, 2)
	b.holdWithHandoff(202, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 40, 41, 2)
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"named reads: the dump records no hold for reading (an engine from before they were recorded?)",
		"named reads 0ns 0.0%",
		"hand-off 1.00ms 5.0% 1 holds' hand-offs",
		"unknown 19.00ms 95.0%",
	)
}

// The index finds the holds for reading that overlap an interval, though a
// long one began before shorter ones that ended before it.
func TestReadIndexExplainsFromTheHoldThatEndsLatest(t *testing.T) {
	reads := []*ReadHold{
		{Kind: "long", Start: 0, End: 100},
		{Kind: "short", Start: 10, End: 20},
		{Kind: "short", Start: 30, End: 40},
		{Kind: "late", Start: 45, End: 70},
	}
	x := newReadIndex(reads)
	type part struct {
		kind string
		ns   int64
	}
	var got []part
	// 50-60 is inside the long read and the late one; the long one ended
	// later, so it explains all of it.
	left := x.explain(50, 60, func(r *ReadHold, a, b int64) { got = append(got, part{r.Kind, b - a}) }, nil)
	if left != 0 || len(got) != 1 || got[0] != (part{"long", 10}) {
		t.Fatalf("50-60: got %v, %d left; want the long read for 10", got, left)
	}
	// 35-80: the long read ended latest (100) and began at 0, so it explains
	// all 45.
	got = nil
	left = x.explain(35, 80, func(r *ReadHold, a, b int64) { got = append(got, part{r.Kind, b - a}) }, nil)
	if left != 0 || len(got) != 1 || got[0] != (part{"long", 45}) {
		t.Fatalf("35-80: got %v, %d left; want the long read for 45", got, left)
	}
	// Without the long read, 35-80 is the late read's 45-70, the short read
	// 30-40 for its last 5ms, and 5ms (35-40 is explained, 40-45 and 70-80 not).
	got = nil
	var gaps [][2]int64
	left = newReadIndex(reads[1:]).explain(35, 80, func(r *ReadHold, a, b int64) { got = append(got, part{r.Kind, b - a}) },
		func(a, b int64) { gaps = append(gaps, [2]int64{a, b}) })
	if left != 5+10 || len(got) != 2 || got[0] != (part{"late", 25}) || got[1] != (part{"short", 5}) {
		t.Fatalf("35-80 without the long read: got %v, %d left; want the late read for 25 and the short one for 5, 15 left", got, left)
	}
	if len(gaps) != 2 || gaps[0] != [2]int64{70, 80} || gaps[1] != [2]int64{40, 45} {
		t.Fatalf("35-80 without the long read: unexplained %v, want 70-80 and 40-45, latest first", gaps)
	}
	// Nothing overlaps 100-110.
	gaps = nil
	left = x.explain(100, 110, func(r *ReadHold, a, b int64) { t.Errorf("%+v explains time it doesn't overlap", r) },
		func(a, b int64) { gaps = append(gaps, [2]int64{a, b}) })
	if len(gaps) != 1 || gaps[0] != [2]int64{100, 110} {
		t.Fatalf("100-110: unexplained %v, want all of it", gaps)
	}
	if left != 10 {
		t.Fatalf("100-110: %d left, want 10", left)
	}
}

// The scheduler's latencies are summarized as quantiles and the share above
// two lengths, from the buckets of the runtime's histogram.
func TestHoldsViewSaysTheSchedulerLatency(t *testing.T) {
	dump := func(sched []wcprof.DumpBucket) string {
		b := newDump(t)
		b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
		b.sched = sched
		b.hold(100, 0, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 20, 25)
		return fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	}
	// The runtime's buckets are powers of two apart, so one spans each length
	// asked about: 917.5µs to 1.05ms spans 1ms and 8.39ms to 16.78ms spans 10ms.
	assertContains(t, dump([]wcprof.DumpBucket{
		{LoNS: 0, HiNS: 1_000, Count: 90},
		{LoNS: 917_504, HiNS: 1_048_576, Count: 4},
		{LoNS: 1_048_576, HiNS: 2_097_152, Count: 3},
		{LoNS: 8_388_608, HiNS: 16_777_216, Count: 2},
		{LoNS: 33_554_432, HiNS: math.MaxInt64, Count: 1},
	}),
		"scheduler latency (the Go runtime's sample of how long goroutines were runnable before they ran, over the engine process's life up to the dump): 100 samples; p50 under 1.0µs, p99 under 16.78ms, max over 33.55ms; "+
			"6 (6.00%) in buckets from 1.00ms up, and 4 more in the bucket from 917.5µs to 1.05ms that spans it; "+
			"1 (1.00%) in buckets from 10.00ms up, and 2 more in the bucket from 8.39ms to 16.78ms that spans it",
		"hand-offs: none recorded",
	)
	// A bucket that begins at a length spans nothing.
	assertContains(t, dump([]wcprof.DumpBucket{
		{LoNS: 0, HiNS: 1_000_000, Count: 90},
		{LoNS: 1_000_000, HiNS: 2_000_000, Count: 10},
	}), "10 (10.00%) in buckets from 1.00ms up; 0 (0.00%) in buckets from 10.00ms up")
	assertContains(t, dump(nil), "scheduler latency: the dump carries no histogram of it")
}
