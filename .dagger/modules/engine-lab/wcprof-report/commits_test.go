package main

import (
	"testing"

	"github.com/dagger/dagger/engine/wcprof"
)

// commit records a commit op of a merge, held from start to end ms, whose
// ident is ident, as a child of op 1.
func (b *dumpBuilder) commit(id uint64, ident string, start, end int64) {
	b.events = append(b.events, wcprof.DumpEvent{
		Type: "op", OpKind: "remote", WorkType: "engine", Outcome: "ok",
		OpID: id, ParentID: 1, ClassID: b.id(commitClass), IdentID: b.id(ident), ClientID: b.id("main"),
		StartNS: start * msNS, EndNS: end * msNS,
	})
}

// step records a step of a commit, from start to end ms.
func (b *dumpBuilder) step(id, commit uint64, name string, start, end int64) {
	b.op(id, commit, "remote", commitClass+"."+name, "main", "ok", start, end)
}

// commitsDump has three commits, of 10, 1000 and 2000 rows, held for 2, 20 and
// 40ms, the last two in steps, with a hold of kind restore as long as the
// second, and a fourth commit that says no rows.
func commitsDump(t *testing.T) *Graph {
	t.Helper()
	b := newDump(t)
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 5000)
	b.commit(10, "rows=10 installs=5", 1000, 1002)
	b.step(11, 10, "targets", 1000, 1001)
	b.step(12, 10, "plan", 1001, 1002)

	b.commit(20, "rows=1000 installs=500", 2000, 2020)
	b.step(21, 20, "targets", 2000, 2002)
	b.step(22, 20, "plan", 2002, 2005)
	b.step(23, 20, "values", 2005, 2017)
	b.step(24, 20, "hold", 2017, 2018)
	b.hold(300, 0, "restore", "dagql.egraph", "dagql.(*Cache).CommitValueMerge", 2000, 2020)

	b.commit(30, "rows=2000 installs=1000", 3000, 3040)
	b.step(31, 30, "targets", 3000, 3004)
	b.step(32, 30, "plan", 3004, 3010)
	b.step(33, 30, "values", 3010, 3035)
	b.step(34, 30, "hold", 3035, 3037)

	b.commit(40, "", 4000, 4001)
	return b.graph()
}

// The commits view tells the time of the commits that held the lock long by
// step, and says how the hold grows with the rows of the merge.
func TestCommitsView(t *testing.T) {
	out := fields(report(t, commitsDump(t), Options{View: "commits", MinMS: 10, Top: 30, FromMS: -1, ToMS: -1}))
	assertContains(t, out,
		"commits of merges (remotecache.merge.commit): 4 in the recording, 63.00ms held in all: p50 2.00ms p99 40.00ms max 40.00ms",
		"1 of them have no rows in their ident, and count as 0 rows",
		"2 commits held the lock for 10.00ms or longer, 60.00ms in all (95.2% of the commits' time); the recording's holds of kind restore of that length are 1, 20.00ms",
		"by step, over those 2 commits (3000 rows in all); the time of the commits outside any step is on the last line:",
		// step: total, share of the 60ms, p50 p99 max, per row of the 3000.
		"values 37.00ms 61.7% 12.00ms 25.00ms 25.00ms 12.3µs",
		"plan 9.00ms 15.0% 3.00ms 6.00ms 6.00ms 3.0µs",
		"targets 6.00ms 10.0% 2.00ms 4.00ms 4.00ms 2.0µs",
		"hold 3.00ms 5.0% 1.00ms 2.00ms 2.00ms 1.0µs",
		"(outside) 5.00ms 8.3%",
		// By size: the 10-row commit and the 0-row one fall under 100.
		"under 100 2 3.00ms 1.50ms 2.00ms 300.0µs",
		"1000 to 10000 2 60.00ms 30.00ms 40.00ms 20.0µs",
		"held = ",
		"per row of the merge, a line that explains",
		// The longest first, and the step that took most of it.
		"40.00ms 2000 1000 values 25.00ms (62.5%)",
		"20.00ms 1000 500 values 12.00ms (60.0%)",
	)
}

// A dump of an engine that recorded no commit says so.
func TestCommitsViewWithNoCommits(t *testing.T) {
	out := report(t, syntheticDump(t), Options{View: "commits", MinMS: 10})
	assertContains(t, out, "commits: the dump records no remotecache.merge.commit op")
}

func TestFitLine(t *testing.T) {
	// y = 3 + 2x, exactly.
	a, b, r2, ok := fitLine([]float64{0, 1, 2, 3}, []float64{3, 5, 7, 9})
	if !ok || a < 2.999 || a > 3.001 || b < 1.999 || b > 2.001 || r2 < 0.999 {
		t.Fatalf("fit: a %v b %v r2 %v ok %v, want 3, 2, 1", a, b, r2, ok)
	}
	if _, _, _, ok := fitLine([]float64{1, 1, 1}, []float64{1, 2, 3}); ok {
		t.Fatalf("a fit of points that share one x says it holds")
	}
	if _, _, _, ok := fitLine([]float64{1, 2}, []float64{1, 2}); ok {
		t.Fatalf("a fit of 2 points says it holds")
	}
}
