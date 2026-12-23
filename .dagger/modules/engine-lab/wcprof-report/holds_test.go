package main

import (
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/wcprof"
)

// hold records a hold of a lock for writing: taken by op taker (0 for none)
// as kind of work, from the code stack names (innermost first, " < "-joined),
// from start to end ms. lock is "" for a take that named none.
func (b *dumpBuilder) hold(id, taker uint64, kind, lock, stack string, start, end int64) {
	b.events = append(b.events, wcprof.DumpEvent{
		Type: wcprof.DumpTypeHold, OpID: id, ParentID: taker,
		ClassID: b.id(kind), IdentID: b.id(lock), MetaID: b.id(stack),
		StartNS: start * msNS, EndNS: end * msNS,
	})
}

// lockWaitBehind records a lock wait on ident that began behind the holder
// holderID (a hold's ID, or wcprof.HolderReaders), and that a writer of kind
// let in.
func (b *dumpBuilder) lockWaitBehind(waiter uint64, ident string, holderID uint64, kind string, start, end int64) {
	b.events = append(b.events, wcprof.DumpEvent{
		Type: "wait", Reason: "lock", ParentID: waiter, IdentID: b.id(ident), ClassID: b.id(kind),
		HolderID: holderID, StartNS: start * msNS, EndNS: end * msNS,
	})
}

// fields collapses each line of a report to its fields separated by single
// spaces, so that assertions don't depend on column widths.
func fields(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

// holdsDump builds a check whose only critical-path wait is one on the graph
// lock, from 20 to 60ms, that overlaps four holds and a gap with no hold:
//
//	15-35   publication, by the publishResult op of a call the check also ran
//	35-50   part, taken by the prefetcher
//	50-55   no hold (the wait began behind readers)
//	55-58   a direct Lock, naming no lock
//	58-62   publication again, but the handoff the call's waiter takes under
//	        its own call op once the publishing op has ended
//
// A part hold from 70 to 75 overlaps no wait, nor does a publication hold from
// 80 to 82 that no op took (an uncached result attached under no op). A second
// publishResult op, of a call whose result was published without the lock,
// took none.
func holdsDump(t *testing.T) *Graph {
	t.Helper()
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.call(2, 1, "Query.slow", "main", 10, 100) // exec op 3
	b.call(5, 1, "Query.published", "main", 0, 12)
	b.op(10, 6, "internal", "dagql.publishResult", "main", "ok", 2, 8)
	b.call(7, 1, "Query.cached", "main", 0, 3) // exec op 8
	b.op(11, 8, "internal", "dagql.publishResult", "main", "ok", 1, 2)
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 20, 60)

	b.hold(100, 10, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult < dagql.(*Cache).GetOrInitCall", 15, 35)
	b.hold(101, 0, "part", "dagql.egraph", "dagql.(*Cache).PrepareReadyPart < dagql.(*partPrefetcher).run", 35, 50)
	b.hold(102, 0, "other", "", "dagql.(*Cache).offerRestore", 55, 58)
	b.hold(103, 0, "part", "dagql.egraph", "dagql.(*Cache).holdRowsForCapture < dagql.(*Cache).CapturePersistedRecord", 70, 75)
	b.hold(104, 5, "publication", "dagql.egraph", "dagql.(*Cache).releaseOngoingCallHandoff < dagql.(*Cache).GetOrInitCall", 58, 62)
	b.hold(105, 0, "publication", "dagql.egraph", "dagql.(*Cache).AttachResult", 80, 82)
	return b.graph()
}

// The holds view splits the time a check's critical path waited on the lock
// into the holds it waited behind, by kind, publishing call and step, and
// says what no write hold covered; the parts sum to the wait.
func TestHoldsView(t *testing.T) {
	g := holdsDump(t)
	if len(g.Holds) != 6 || g.Holds[0].Taker == nil || g.Holds[0].Taker.ID != 10 {
		t.Fatalf("holds: got %+v, want 6 by start, the first taken by op 10", g.Holds)
	}
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"holds of dagql.egraph: 6 recorded, 0 events dropped by the recorder",
		"critical paths of 1 ops matching all ops, 100.00ms summed; 1 segments waiting on dagql.egraph, 40.00ms (40.0% of the paths)",
		// kind: path_wait % | on-path takes, hold, longest | all takes, hold, longest
		"publication 17.00ms 42.5% | 2 24.00ms 20.00ms | 3 26.00ms 20.00ms",
		"part 15.00ms 37.5% | 1 15.00ms 15.00ms | 2 20.00ms 15.00ms",
		"other 3.00ms 7.5% | 1 3.00ms 3.00ms | 1 3.00ms 3.00ms",
		// 17 (15 + the handoff's 2) + 15 + 3 + the 5 no hold covered make the
		// 40ms of the wait.
		"(no write hold) 5.00ms 12.5%",
		"began behind readers 5.00ms 12.5%",
		// Publications are the publishResult ops, two in the recording, one
		// of which took the lock once; the handoff is not a publication.
		"publication: 2 dagql.publishResult ops in the recording; 1 of them took the lock, in 1 holds, 20.00ms held:",
		"hold per op (an op that took none counts 0): p50 0ns p99 20.00ms max 20.00ms",
		"other publication holds, taken by no dagql.publishResult op (a waiter's handoff, say): 2 holds by 1 ops, 6.00ms held, longest 4.00ms",
		// The call that published, found from the publishResult op's parent;
		// the handoff by the function that took it.
		"Query.published 1 1 15.00ms 20.00ms 20.00ms",
		"dagql.(*Cache).releaseOngoingCallHandoff 1 1 2.00ms 4.00ms 4.00ms",
		// The step, and the function that took the lock under it.
		"prefetcher 1 15.00ms 15.00ms 15.00ms",
		"dagql.(*Cache).PrepareReadyPart 1 15.00ms 15.00ms 15.00ms",
		"0ns of the part holds' path wait (0.0%) is under no named step",
		"15.00ms 1 holds 20.00ms held publication dagql.(*Cache).initCompletedResult < dagql.(*Cache).GetOrInitCall",
	)
	// The part hold that no wait overlapped isn't on a path.
	if strings.Contains(out, "holdRowsForCapture") {
		t.Errorf("a hold no critical path waited behind is listed on a path:\n%s", out)
	}
}

// The time no hold for writing covered is told apart by where in its wait it
// lay, who waited and how long the wait was. The fixture has two waits on the
// graph lock:
//
//	10-40   a writer's: holds 14-20 and 25-28 overlap it, and it took the lock
//	        as it ended (a hold of its own from 40)
//	70-72   a reader's: no hold overlaps it, and its op took none
func TestHoldsViewShapesTheTimeBehindNoHold(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 200)
	b.call(2, 1, "Query.writer", "main", 0, 50)   // exec op 3
	b.call(4, 1, "Query.reader", "main", 60, 100) // exec op 5
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 40)
	b.lockWaitBehind(5, "dagql.egraph", wcprof.HolderUnknown, "other", 70, 72)
	b.hold(200, 20, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 14, 20)
	b.hold(201, 21, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 25, 28)
	b.hold(202, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 40, 41)
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"(no write hold) 23.00ms 71.9%",
		"the time no hold for writing covered (23.00ms), by where in the wait it lay:",
		"before the wait's first hold 4.00ms 17.4%",
		"between its holds 5.00ms 21.7%",
		"after its last hold 12.00ms 52.2%",
		"in a wait that overlapped no hold 2.00ms 8.7%",
		// One gap between the two holds (20-25), 5ms, after a 6ms hold.
		"the 1 distinct gaps between two holds: 5.00ms in all, p50 5.00ms p99 5.00ms max 5.00ms; the hold before each: p50 6.00ms p99 6.00ms max 6.00ms",
		"gaps 1ms to 10ms 1 gaps 5.00ms 100.0%",
		"gaps under 10µs 0 gaps 0ns 0.0%",
		"a writer 21.00ms 91.3%",
		"a reader 2.00ms 8.7%",
		"under 100µs 0ns 0.0% 0 waits",
		"100µs to 1ms 0ns 0.0% 0 waits",
		"1ms to 10ms 2.00ms 8.7% 1 waits",
		"10ms and over 21.00ms 91.3% 1 waits",
	)
}

// With a window, the holds view reports the time of the waits inside it: a
// wait that crosses the window's edge counts only the part inside, one outside
// it not at all, and both edges are needed. In the fixture of the test above,
// the window 15-30ms has 15ms of the writer's wait, with the 5ms of the hold
// 14-20 and the 3ms of 25-28 inside it, and none of the reader's.
func TestHoldsViewWindow(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 200)
	b.call(2, 1, "Query.writer", "main", 0, 50)   // exec op 3
	b.call(4, 1, "Query.reader", "main", 60, 100) // exec op 5
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 40)
	b.lockWaitBehind(5, "dagql.egraph", wcprof.HolderUnknown, "other", 70, 72)
	b.hold(200, 20, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 14, 20)
	b.hold(201, 21, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 25, 28)
	b.hold(202, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 40, 41)
	g := b.graph()

	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 15, ToMS: 30}))
	assertContains(t, out,
		"window +15.00ms to +30.00ms (15.00ms): 1 of those segments overlap it, 15.00ms of their time lies inside it (46.9% of the 32.00ms the paths waited)",
		// The holds' own columns say what each kind held in the whole recording.
		"part 8.00ms 53.3% | 2 9.00ms 6.00ms | 2 9.00ms 6.00ms",
		"publication 0ns 0.0% | 0 0ns 0ns | 1 1.00ms 1.00ms",
		"(no write hold) 7.00ms 46.7%",
		"between its holds 5.00ms 71.4%",
		"after its last hold 2.00ms 28.6%",
		"the 1 distinct gaps between two holds: 5.00ms of them inside the window, whole lengths p50 5.00ms p99 5.00ms max 5.00ms",
		// A wait that began behind readers, 10ms before the window.
		"began behind readers 7.00ms 46.7%",
		"a writer 7.00ms 100.0%",
		// The 30ms wait, not the 15ms of it inside the window.
		"10ms and over 7.00ms 100.0% 1 waits",
	)

	// No window is the whole wait, and the same as before the window existed.
	whole := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, whole, "2 segments waiting on dagql.egraph, 32.00ms")
	if strings.Contains(whole, "window ") {
		t.Errorf("a report with no window names one:\n%s", whole)
	}
	// A window beyond every wait has none of their time, and says so.
	assertContains(t, fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 150, ToMS: 180})),
		"0 of those segments overlap it, 0ns of their time lies inside it (0.0% of the 32.00ms the paths waited)")

	for name, opts := range map[string]Options{
		"only from": {View: "holds", Op: 1, FromMS: 15, ToMS: -1},
		"only to":   {View: "holds", Op: 1, FromMS: -1, ToMS: 30},
		"empty":     {View: "holds", Op: 1, FromMS: 30, ToMS: 15},
		// Zero is a bound like any other: a window from 0 to 0 is empty, not
		// the whole recording.
		"empty at zero": {View: "holds", Op: 1, FromMS: 0, ToMS: 0},
	} {
		var buf strings.Builder
		if err := Report(&buf, g, opts); err == nil || !strings.Contains(err.Error(), "window") {
			t.Errorf("%s: got error %v, want one about the window", name, err)
		}
	}
}

// A window inside a gap between two holds is still a gap in a wait of the
// length the wait had: the shape is told from the whole wait, and only the time
// charged is the window's. The window 21-24ms lies between the holds 14-20 and
// 25-28 of the writer's 30ms wait, and sees no hold.
func TestHoldsViewWindowInsideAGap(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 200)
	b.call(2, 1, "Query.writer", "main", 0, 50) // exec op 3
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 40)
	b.hold(200, 20, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 14, 20)
	b.hold(201, 21, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 25, 28)
	b.hold(202, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 40, 41)
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: 21, ToMS: 24}))
	assertContains(t, out,
		"window +21.00ms to +24.00ms (3.00ms): 1 of those segments overlap it, 3.00ms of their time lies inside it (10.0% of the 30.00ms the paths waited)",
		"(no write hold) 3.00ms 100.0%",
		"part 0ns 0.0% | 0 0ns 0ns | 2 9.00ms 6.00ms",
		"before the wait's first hold 0ns 0.0%",
		"between its holds 3.00ms 100.0%",
		"after its last hold 0ns 0.0%",
		"in a wait that overlapped no hold 0ns 0.0%",
		// The gap is 5ms long, 3ms of it in the window.
		"the 1 distinct gaps between two holds: 3.00ms of them inside the window, whole lengths p50 5.00ms p99 5.00ms max 5.00ms; the hold before each: p50 6.00ms p99 6.00ms max 6.00ms",
		"gaps 1ms to 10ms 1 gaps 3.00ms 100.0%",
		"a writer 3.00ms 100.0%",
		// The wait lasted 30ms on the path, not the 3ms of the window.
		"1ms to 10ms 0ns 0.0% 0 waits",
		"10ms and over 3.00ms 100.0% 1 waits",
	)
}

// A wait was one for writing when a hold of its op starts exactly as the wait
// ends, which is how the recorder writes a take that waited. A hold of the
// same op during the wait (another goroutine's write), or one that starts just
// after it (a read, then a write), doesn't make it a writer's.
func TestHoldsViewWhoWaited(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 200)
	b.call(2, 1, "Query.exact", "main", 5, 25)   // exec op 3
	b.call(4, 1, "Query.during", "main", 28, 45) // exec op 5
	b.call(6, 1, "Query.after", "main", 48, 65)  // exec op 7
	b.lockWaitBehind(3, "dagql.egraph", wcprof.HolderReaders, "other", 10, 20)
	b.lockWaitBehind(5, "dagql.egraph", wcprof.HolderReaders, "other", 30, 40)
	b.lockWaitBehind(7, "dagql.egraph", wcprof.HolderReaders, "other", 50, 60)
	b.hold(200, 3, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 20, 21)
	b.hold(201, 5, "publication", "dagql.egraph", "dagql.(*Cache).initCompletedResult", 35, 37)
	// 5µs after the wait ended.
	b.events = append(b.events, wcprof.DumpEvent{
		Type: wcprof.DumpTypeHold, OpID: 202, ParentID: 7,
		ClassID: b.id("publication"), IdentID: b.id("dagql.egraph"), MetaID: b.id("dagql.(*Cache).initCompletedResult"),
		StartNS: 60*msNS + 5_000, EndNS: 61 * msNS,
	})
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	// 10ms of the exact wait, 8ms of the one with a hold during it, and 10ms
	// of the last.
	assertContains(t, out,
		"a writer 10.00ms 35.7%",
		"a reader 18.00ms 64.3%",
	)
}

// holdsByLengthDump is four paths waiting on the graph lock until 90ms, from
// 19, 31, 45 and 60ms, behind five holds of kind restore and a part hold too
// short for a share of the wait:
//
//	hold             behind it                                 wait    queued  joined
//	20-22  restore   the first, which began before it          2ms     2ms
//	30-40  restore   the first, and the second joining at 31   19ms    10ms    9ms
//	50-80  restore   the first three, and the fourth joining   110ms   90ms    20ms
//	85-86  restore   all four, queued                          4ms     4ms
//	88-89  restore   all four, queued                          4ms     4ms
//	44-45  part      the first and the second                  2ms     2ms
//
// The part hold's 2ms are 1.0% of the 205ms the paths waited. The waits of the
// second and the fourth path are a writer's: in the table, hold 30-40's joined
// 9ms, hold 50-80's queued 30ms (the second) and joined 20ms (the fourth), and
// 2ms of the queued time of each of the holds of 1ms.
func holdsByLengthDump(t *testing.T) *dumpBuilder {
	b := newDump(t)
	for i, start := range []int64{19, 31, 45, 60} {
		session := uint64(1 + 10*i)
		b.op(session, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 200)
		b.call(session+1, session, "Query.waits", "main", 0, 200) // exec op session+2
		b.lockWaitBehind(session+2, "dagql.egraph", wcprof.HolderReaders, "other", start, 90)
	}
	for i, h := range [][2]int64{{20, 22}, {30, 40}, {50, 80}, {85, 86}, {88, 89}} {
		b.hold(uint64(100+i), 0, "restore", "dagql.egraph", "dagql.(*Cache).CommitValueMerge", h[0], h[1])
	}
	b.hold(110, 0, "part", "dagql.egraph", "dagql.(*Cache).settlePart", 44, 45)
	// The second and the fourth path take the lock for writing as their waits
	// end: their waits are a writer's, the others' a reader's.
	b.hold(111, 13, "other", "dagql.egraph", "dagql.(*Cache).other", 90, 91)
	b.hold(112, 33, "other", "dagql.egraph", "dagql.(*Cache).other", 90, 91)
	return b
}

// The holds view tells the holds of each kind that kept the paths waiting for
// a share of their wait by length, with the time the paths waited behind each
// length, as queued (the path's wait began before the hold did) and joined
// (while it lasted), and fits the wait of a hold to its length and to its
// square.
func TestHoldsViewTellsTheWaitBehindHoldsByLength(t *testing.T) {
	b := holdsByLengthDump(t)
	out := fields(report(t, b.graph(), Options{View: "holds", FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"critical paths of 4 ops matching all ops, 800.00ms summed; 4 segments waiting on dagql.egraph, 205.00ms (25.6% of the paths)",
		"the holds of each kind that kept the paths waiting for 2% or more of their wait on the lock, by the hold's length.",
		"restore: 5 holds, the paths waited 139.00ms behind them",
		// holds, held | on path, wait, queued, its writers, joined, its writers, per hold | queued/ms, joined/ms
		"1 to 3ms 3 4.00ms | 3 10.00ms 10.00ms 4.00ms 0ns 0ns 3.33ms | 2.50 0.00",
		"10 to 30ms 1 10.00ms | 1 19.00ms 10.00ms 0ns 9.00ms 9.00ms 19.00ms | 1.00 0.90",
		"30 to 100ms 1 30.00ms | 1 110.00ms 90.00ms 30.00ms 20.00ms 20.00ms 110.00ms | 3.00 0.67",
		// Fitted on lengths 2, 10, 30, 1, 1ms and waits 2, 19, 110, 4, 4ms.
		"over the kind's 5 holds, wait = a·length: a = 3.481 ms per ms, explaining 0.96 of the variance; wait = b·length²: b = 0.1231 ms per ms², explaining 0.99",
	)
	if strings.Contains(out, "part: 1 holds, the paths waited") {
		t.Errorf("a kind with 1.0%% of the wait is told by length:\n%s", out)
	}
}

// A window clips the time the paths waited behind a hold and leaves the hold
// whole, so a report of a window doesn't tell the holds by length. The window
// here lies inside the 50-80ms hold, which all four paths wait behind for the
// whole of it.
func TestHoldsViewLeavesOutTheHoldsByLengthForAWindow(t *testing.T) {
	b := holdsByLengthDump(t)
	out := fields(report(t, b.graph(), Options{View: "holds", FromMS: 55, ToMS: 65}))
	assertContains(t, out,
		// The first three paths wait the window's 10ms, the fourth its last 5ms.
		"4 of those segments overlap it, 35.00ms of their time lies inside it",
		"the holds by length are not told for a window: it clips the time the paths waited behind a hold, not the hold",
	)
	if strings.Contains(out, "by the hold's length") || strings.Contains(out, "per hold") || strings.Contains(out, "wait = a·length") {
		t.Errorf("a window's report tells the holds by length:\n%s", out)
	}
}

// With -holds, critpath attributes a wait on the lock to the kind of work of
// the holds it waited behind, and says so on the path.
func TestCritpathSplitsLockWaitsByHold(t *testing.T) {
	g := holdsDump(t)
	whole := fields(report(t, g, Options{View: "critpath", Op: 1}))
	assertContains(t, whole, "40.00ms 40.0% 1 wait lock dagql.egraph\n")

	out := fields(report(t, g, Options{View: "critpath", Op: 1, Holds: true}))
	assertContains(t, out,
		"critpath of op 1: 100.00ms",
		"17.00ms 17.0% 1 wait lock dagql.egraph held by publication\n",
		"15.00ms 15.0% 1 wait lock dagql.egraph held by part\n",
		"3.00ms 3.0% 1 wait lock dagql.egraph held by other\n",
		"5.00ms 5.0% 1 wait lock dagql.egraph held by (no write hold)\n",
		"dur 40.00ms own 40.00ms ⏳ lock → dagql.egraph [held by publication 17.00ms, part 15.00ms, (no write hold) 5.00ms, other 3.00ms]\n",
	)
	if strings.Contains(out, "% 1 wait lock dagql.egraph\n") {
		t.Errorf("the lock wait stays whole with -holds:\n%s", out)
	}
}

// With both -chain and -holds, a lock wait inside one of the chain's requests
// is split by its holds, and the total is still the chain's span.
func TestCritpathChainSplitsLockWaitsByHold(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 30)
	b.op(2, 0, "session_phase", "session.serveQuery", "main", "ok", 40, 100)
	b.call(3, 2, "Query.slow", "main", 45, 95) // exec op 4
	b.lockWaitBehind(4, "dagql.egraph", wcprof.HolderReaders, "other", 50, 70)
	b.hold(100, 0, "publication", "dagql.egraph", "dagql.(*Cache).AttachResult", 45, 65)

	out := fields(report(t, b.graph(), Options{View: "critpath", Chain: true, Holds: true}))
	assertContains(t, out,
		"critpath of 2 ops matching all ops (outermost matches only) as one chain: 100.00ms",
		"15.00ms 15.0% 1 wait lock dagql.egraph held by publication\n",
		"5.00ms 5.0% 1 wait lock dagql.egraph held by (no write hold)\n",
		"10.00ms 10.0% 1 chain (no op on path)\n",
		"⏳ lock → dagql.egraph [held by publication 15.00ms, (no write hold) 5.00ms]\n",
	)
}

// The holds view walks paths as critpath does. A nested client sends a and b
// together, then c once b returns, while a is still running: the wait counted
// is b's, not a's, and the view says the paths are estimated.
func TestHoldsViewOverANestedClientsRequests(t *testing.T) {
	b := newDump(t)
	b.call(1, 0, "mod:Mod.fn", "c", 0, 110) // exec op 2
	b.op(3, 2, "exec", "exec.run", "c", "ok", 5, 100)
	b.op(7, 3, "exec_phase", "exec.processRun", "", "ok", 10, 100)
	b.events = append(b.events, wcprof.DumpEvent{Type: "link", LinkKind: "nested_client", ParentID: 3, IdentID: b.id("nested"), StartNS: 15 * msNS, EndNS: 15 * msNS})
	request := func(id uint64, class string, start, end int64) {
		b.op(id, 0, "session_phase", "session.serveQuery", "nested", "ok", start, end)
		b.op(id+1, id, "call", class, "nested", "ok", start, end)
	}
	request(8, "Query.a", 20, 90)
	request(10, "Query.b", 20, 40)
	request(12, "Query.c", 45, 101)
	b.lockWaitBehind(9, "dagql.egraph", wcprof.HolderReaders, "other", 22, 42)  // a's
	b.lockWaitBehind(11, "dagql.egraph", wcprof.HolderReaders, "other", 25, 35) // b's
	b.hold(100, 0, "publication", "dagql.egraph", "dagql.(*Cache).AttachResult", 22, 42)

	const warning = "part of these paths is estimated"
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"critical paths of 1 ops matching all ops, 110.00ms summed; 1 segments waiting on dagql.egraph, 10.00ms (9.1% of the paths)",
		"publication 10.00ms 100.0% |",
		warning,
	)
	if out := report(t, holdsDump(t), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}); strings.Contains(out, warning) {
		t.Errorf("paths with no nested client's request warn of an estimate:\n%s", out)
	}
}

// A dump from an engine that recorded no holds says so, in both views, rather
// than reporting every wait as behind no hold.
func TestHoldsViewWithoutHolds(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.lockWait(1, "dagql.egraph", "other", 20, 60)
	g := b.graph()
	assertContains(t, report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}), "the dump records no hold of dagql.egraph")
	out := report(t, g, Options{View: "critpath", Op: 1, Holds: true})
	assertContains(t, fields(out), "the dump records no hold of dagql.egraph, so its waits stay whole", "40.00ms 40.0% 1 wait lock dagql.egraph\n")
}

// The lock a view reports on is the one its option names; the holds of other
// locks are left out.
func TestHoldsViewLockOption(t *testing.T) {
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.lockWaitBehind(1, "other.mu", wcprof.HolderUnknown, "other", 10, 30)
	b.hold(100, 0, "part", "other.mu", "pkg.takeIt", 5, 20)
	b.hold(101, 0, "part", "dagql.egraph", "pkg.takeItToo", 20, 30)
	// A direct Lock names no lock: it is a hold of the graph lock, not of
	// every lock a view is asked about.
	b.hold(102, 0, "other", "", "dagql.(*Cache).countBootRestored", 22, 28)
	g := b.graph()
	out := fields(report(t, g, Options{View: "holds", Op: 1, Lock: "other.mu", FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"holds of other.mu: 1 recorded",
		"part 10.00ms 50.0% | 1 15.00ms 15.00ms | 1 15.00ms 15.00ms",
		"(no write hold) 10.00ms 50.0%",
		"began with the holder unknown 10.00ms 50.0%",
	)
	if strings.Contains(out, "takeItToo") || strings.Contains(out, "countBootRestored") {
		t.Errorf("a hold of another lock is reported:\n%s", out)
	}
	// The graph lock has the hold that named no lock, and a lock that has no
	// hold of its own says so rather than splitting its waits by the graph's.
	assertContains(t, fields(report(t, g, Options{View: "holds", Op: 1, Lock: "dagql.egraph", FromMS: -1, ToMS: -1})),
		"holds of dagql.egraph: 2 recorded", "other 0ns 0.0% | 0 0ns 0ns | 1 6.00ms 6.00ms")
	b = newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.lockWaitBehind(1, "dagql.sessions", wcprof.HolderUnknown, "other", 10, 30)
	b.hold(100, 0, "other", "", "dagql.(*Cache).countBootRestored", 5, 25)
	g = b.graph()
	assertContains(t, report(t, g, Options{View: "holds", Op: 1, Lock: "dagql.sessions", FromMS: -1, ToMS: -1}), "the dump records no hold of dagql.sessions")
	assertContains(t, fields(report(t, g, Options{View: "critpath", Op: 1, Holds: true, Lock: "dagql.sessions"})),
		"the dump records no hold of dagql.sessions, so its waits stay whole", "20.00ms 20.0% 1 wait lock dagql.sessions\n")
}

// A part hold's step is the entry its lock was taken from: the outermost
// function of its stack that names a step.
func TestPartStep(t *testing.T) {
	for name, tc := range map[string]struct {
		stack []string
		want  string
	}{
		"prefetcher installing": {
			[]string{"dagql.(*Cache).PrepareReadyPart", "dagql.(*partPrefetcher).run", "dagql.(*partPrefetcher).runAhead.func1"},
			"prefetcher",
		},
		"demand installing": {
			[]string{"dagql.(*Cache).CommitReadyPart", "dagql.(*Cache).installChainPart", "dagql.(*Cache).demandPart"},
			"read on demand",
		},
		"capture": {
			[]string{"dagql.(*Cache).holdRowsForCapture", "dagql.(*Cache).CapturePersistedRecord"},
			"capture",
		},
		"install alone": {
			[]string{"dagql.(*Cache).settlePart", "dagql.(*Cache).RunLazyTask"},
			"install",
		},
		"native evaluation": {
			[]string{"dagql.(*PartHost).RunNative", "core.(*filesystemOutput).lazyEvalFunc.func3", "dagql.(*Cache).runLazyEvalBody", "dagql.(*Cache).runLazyTask.func1"},
			"native evaluation",
		},
		"end of task body": {
			[]string{"dagql.(*Cache).endPartTaskBody", "dagql.(*Cache).runLazyEvalBody", "dagql.(*Cache).runLazyTask.func1"},
			"end of task body",
		},
		"release": {
			[]string{"dagql.(*Cache).releasePartRow", "dagql.(*Cache).runLazyTask.func1.1", "dagql.(*Cache).runLazyTask.func1"},
			"release",
		},
		"unnamed":  {[]string{"dagql.(*Cache).releaseOwned", "dagql.(*Cache).release"}, unmappedStep + "dagql.(*Cache).release"},
		"no stack": {nil, unmappedStep + "(no stack)"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := partStep(tc.stack); got != tc.want {
				t.Fatalf("partStep(%v) = %q, want %q", tc.stack, got, tc.want)
			}
		})
	}
}

// A filter on the client takes several, so that the views walk the critical
// paths of the checks that share an engine in one report.
func TestFilterTakesSeveralClients(t *testing.T) {
	f := Filter{Client: "aa11,bb22"}
	for client, want := range map[string]bool{"x-aa11-y": true, "bb22": true, "cc33": false, "": false} {
		if got := f.Match(&Op{Client: client}); got != want {
			t.Errorf("client %q matches %q: %t, want %t", client, f.Client, got, want)
		}
	}
	if !(Filter{}).Match(&Op{Client: "cc33"}) {
		t.Error("an empty client filter excludes an op")
	}
}
