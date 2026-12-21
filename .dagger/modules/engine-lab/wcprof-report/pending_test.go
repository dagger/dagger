package main

import (
	"testing"

	"github.com/dagger/dagger/engine/wcprof"
)

// pendingDump has a path that waited on the graph lock as a reader, from 10 to
// 60ms, and two writers that were waiting for it in the meantime:
//
//	12-20   the wait of the writer of the hold from 20 to 25
//	22-40   the wait of the writer of the hold from 40 to 41, which took the lock
//	        1ms after it was free
//
// The holds for reading, recorded at 1ms or longer, are 5-14, 27-32, 35-38 and
// 45-50, so the stretches no hold for writing or reading covers, by what lay on
// either side of them, and whether a writer's wait spans them, are:
//
//	14-20   after a read, before a write hold   6ms   spanned, by the first
//	25-27   after a write hold, before a read   2ms   spanned, by the second
//	32-35   after a read, before a read         3ms   spanned, by the second
//	38-39   after a read, before a hand-off     1ms   spanned, by the second
//	41-45   after a write hold, before a read   4ms   not spanned
//	50-60   after a read, before the wait ends  10ms  not spanned
func pendingDump(t *testing.T) *Graph {
	t.Helper()
	b := newDump(t)
	b.readMin = msNS
	const lock = "dagql.egraph"
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.call(2, 1, "Query.slow", "main", 0, 100) // exec op 3
	b.lockWaitBehind(3, lock, wcprof.HolderReaders, "other", 10, 60)
	b.lockWaitBehind(4, lock, wcprof.HolderReaders, "other", 12, 20)
	b.hold(200, 4, "part", lock, "dagql.(*Cache).settlePart", 20, 25)
	b.lockWaitBehind(5, lock, 200, "part", 22, 40)
	b.holdWithHandoff(201, 5, "publication", lock, "dagql.(*Cache).initCompletedResult", 40, 41, 1)
	for _, r := range [][2]int64{{5, 14}, {27, 32}, {35, 38}, {45, 50}} {
		b.readHold("lookup", lock, "dagql.(*Cache).readLookup", r[0], r[1])
	}
	return b.graph()
}

// The holds view tells the unknown stretches by whether a writer's wait spanned
// them, and says how many of the takes for writing recorded a wait.
func TestHoldsViewTellsWhetherAWriterWasPendingOverAStretch(t *testing.T) {
	out := fields(report(t, pendingDump(t), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"unknown 26.00ms",
		"2 of the 2 takes of the lock for writing in the recording (100.0%) recorded one that ended as they took it, 26.00ms of waiting",
		// time, then the time a writer's wait spanned and its share, and how many
		// of the stretches it spanned from end to end
		"after a read ended, before a write hold began reader 1 6.00ms | 6.00ms 100.0% 100.0% | 6.00ms 100.0% 100.0%",
		"after a read ended, before a read began reader 1 3.00ms | 3.00ms 100.0% 100.0% | 3.00ms 100.0% 100.0%",
		"after a read ended, before a hand-off began reader 1 1.00ms | 1.00ms 100.0% 100.0% | 1.00ms 100.0% 100.0%",
		// 25-27 is spanned, 41-45 is not
		"after a write hold ended, before a read began reader 2 6.00ms | 2.00ms 33.3% 50.0% | 2.00ms 33.3% 50.0%",
		"after a read ended, before the wait ended reader 1 10.00ms | 0ns 0.0% 0.0% | 0ns 0.0% 0.0%",
		// the stretches the question is of: 32-35, 25-27 and 41-45
		"after a read or write hold ended, before a read began reader 3 9.00ms | 5.00ms 55.6% 66.7% | 5.00ms 55.6% 66.7%",
	)
}

// The waiter's own wait spans the stretches of its wait when it took the lock
// for writing, which `another` leaves out: in noHoldDump the waiter took the
// lock as its wait ended, and the one other hold of the lock, taken by no op,
// recorded no wait.
func TestHoldsViewLeavesTheWaitersOwnWaitOutOfAnotherWriters(t *testing.T) {
	out := fields(report(t, noHoldDump(t), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"1 of the 2 takes of the lock for writing in the recording (50.0%) recorded one that ended as they took it, 50.00ms of waiting",
		// 18-19 and 50-56
		"after a read ended, before a hand-off began writer 2 7.00ms | 7.00ms 100.0% 100.0% | 0ns 0.0% 0.0%",
		// 25-27
		"after a write hold ended, before a read began writer 1 2.00ms | 2.00ms 100.0% 100.0% | 0ns 0.0% 0.0%",
		"after a read or write hold ended, before a read began writer 1 2.00ms | 2.00ms 100.0% 100.0% | 0ns 0.0% 0.0%",
	)
}

// A window charges the part of a stretch inside it, and a writer's wait spans
// that part: 32-34 of the stretch 32-35.
func TestHoldsViewTellsTheWriterPendingOfAWindowOnly(t *testing.T) {
	out := fields(report(t, pendingDump(t), Options{View: "holds", Op: 1, FromMS: 31, ToMS: 34}))
	assertContains(t, out,
		"after a read ended, before a read began reader 1 2.00ms | 2.00ms 100.0% 100.0% | 2.00ms 100.0% 100.0%",
	)
}

// A take under a context with no op (one of global recording) records its wait
// with no op as the waiter and its hold with no op as the taker, and those are
// told apart from a take that waited on no one by the time the wait ended. Here
// the path of op 3 waits as a reader from 10 to 60, with the holds for reading
// 5-14 and 45-50, and these takes of no op:
//
//	12-20   a wait, and the hold from 20 to 25 that began as it ended
//	28-35   a wait, and 29-35 another, and the hold from 35 to 36 that began as both ended
//	40-41   a hold with no wait (a take of the lock that did not have to wait)
//
// so the first spans the stretch 14-20 after a read and before a write hold, and
// the two that end together tie to neither take, since either could be the
// writer of the hold: the stretches 25-35 and 36-40 are spanned by no wait, and
// 1 of the 3 takes recorded one.
func TestHoldsViewTiesTheWaitOfATakeWithNoOpToItsHoldOnlyWhenUnambiguous(t *testing.T) {
	b := newDump(t)
	b.readMin = msNS
	const lock = "dagql.egraph"
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 100)
	b.call(2, 1, "Query.slow", "main", 0, 100) // exec op 3
	b.lockWaitBehind(3, lock, wcprof.HolderReaders, "other", 10, 60)
	b.lockWaitBehind(0, lock, wcprof.HolderReaders, "other", 12, 20)
	b.hold(200, 0, "part", lock, "dagql.(*Cache).settlePart", 20, 25)
	b.lockWaitBehind(0, lock, wcprof.HolderReaders, "other", 28, 35)
	b.lockWaitBehind(0, lock, wcprof.HolderReaders, "other", 29, 35)
	b.hold(201, 0, "part", lock, "dagql.(*Cache).settlePart", 35, 36)
	b.hold(202, 0, "part", lock, "dagql.(*Cache).settlePart", 40, 41)
	for _, r := range [][2]int64{{5, 14}, {45, 50}} {
		b.readHold("lookup", lock, "dagql.(*Cache).readLookup", r[0], r[1])
	}
	out := fields(report(t, b.graph(), Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"1 of the 3 takes of the lock for writing in the recording (33.3%) recorded one that ended as they took it, 8.00ms of waiting",
		"after a read ended, before a write hold began reader 1 6.00ms | 6.00ms 100.0% 100.0% | 6.00ms 100.0% 100.0%",
		"after a write hold ended, before a write hold began reader 2 14.00ms | 0ns 0.0% 0.0% | 0ns 0.0% 0.0%",
	)
}
