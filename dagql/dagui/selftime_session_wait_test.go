package dagui

import (
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/engine/telemetryattrs"
)

// sessionWaitSnapshot is the span a call keeps while it waits on a run of
// another session: a child of the call's span, internal, that runs as long as
// the wait does. An end below zero leaves it running.
func sessionWaitSnapshot(id, parent byte, from, to float64) SpanSnapshot {
	snap := SpanSnapshot{
		ID: testID(id), ParentID: testID(parent), Name: "waiting on another session",
		StartTime: at(from), Internal: true,
	}
	if to >= 0 {
		snap.EndTime = at(to)
	}
	snap.ProcessAttribute(telemetryattrs.WaitSessionAttr, true)
	return snap
}

func TestSpanSnapshotReadsTheWaitOnAnotherSession(t *testing.T) {
	var snap SpanSnapshot
	if snap.WaitsOnSession {
		t.Fatal("a span waits on no other session until it says so")
	}
	snap.ProcessAttribute(telemetryattrs.WaitSessionAttr, true)
	if !snap.WaitsOnSession {
		t.Fatal("the attribute should mark the span")
	}
}

// A call that waits on a run of another session reads as waiting while its
// span for that wait runs, and for the time the span ran after. The run is not
// in the trace, so the row names it by what it is: another session.
func TestTimeBreakdownWaitOnAnotherSession(t *testing.T) {
	const (
		q, row, wait = 1, 2, 3
	)
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{ID: testID(q), Name: "query", StartTime: at(0), EndTime: at(20)},
		{ID: testID(row), ParentID: testID(q), Name: "Container.from", StartTime: at(0), EndTime: at(10)},
		sessionWaitSnapshot(wait, row, 2, 8),
	})
	hb := db.Spans.Map[testID(row)].TimeBreakdown(at(20))
	checkWaiting(t, hb, 4*time.Second, TimeSegment{Start: at(2), End: at(8), Label: "another session"})
	seg := waitingSegments(hb)[0]
	if seg.Indirect || seg.Via != "" || len(seg.Blockers) != 0 {
		t.Fatalf("the wait is the row's own, on nothing the trace holds: %+v", seg)
	}
	if !hb.Material || hb.DominantLabel != "another session" {
		t.Fatalf("the waiting should be drawn, on another session: %+v", hb)
	}
	if !visitedBreakdownSpans(db.Spans.Map[testID(row)])[testID(wait)] {
		t.Fatal("the breakdown should name the span it draws on, for a view that holds part of the trace")
	}
}

// While the call waits, its span runs, and the row is blocked on another
// session now: the wait edge the call emits when its wait ends is not there
// yet. Once the wait ends, the row is blocked no more.
func TestWaitingNowOnAnotherSession(t *testing.T) {
	const (
		q, row, wait = 1, 2, 3
	)
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{ID: testID(q), Name: "query", StartTime: at(0)},
		{ID: testID(row), ParentID: testID(q), Name: "Container.from", StartTime: at(0)},
		sessionWaitSnapshot(wait, row, 2, -1),
	})
	span := db.Spans.Map[testID(row)]
	now := at(5)
	seg, ok := span.TimeBreakdown(now).BlockedNow(now)
	if !ok || seg.Label != "another session" || !seg.Start.Equal(at(2)) || !seg.End.Equal(now) {
		t.Fatalf("the row should be blocked on another session since 2s: %+v, %v", seg, ok)
	}
	if blocker, waiting := span.WaitingNow(now); !waiting || blocker != nil {
		t.Fatalf("the row waits on no span of the trace: %v, %v", blocker, waiting)
	}

	db.ImportSnapshots([]SpanSnapshot{sessionWaitSnapshot(wait, row, 2, 6)})
	now = at(7)
	if seg, ok := span.TimeBreakdown(now).BlockedNow(now); ok {
		t.Fatalf("the wait ended: the row is not blocked now: %+v", seg)
	}
	checkWaiting(t, span.TimeBreakdown(now), 3*time.Second, TimeSegment{Start: at(2), End: at(6), Label: "another session"})
}

// The wait edge the call emits when its wait ends names a span of the run,
// which the trace of the call's own session may not hold. The row still reads
// as waiting on another session, not on an operation outside the trace,
// whichever of the two covers more of the time.
func TestTimeBreakdownSessionWaitBeatsAnEdgeOutsideTheTrace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		from, to   float64
		start, end float64
	}{
		{"the edge covers more", 1.9, 8.1, 1.9, 8.1},
		{"the span covers more", 2.1, 7.9, 2, 8},
		{"they cover the same time", 2, 8, 2, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside := waitLink(testID(9), "singleflight", at(tc.from), at(tc.to))
			outside.SpanContext.TraceID = TraceID{TraceID: [16]byte{1}}
			db := NewDB()
			db.ImportSnapshots([]SpanSnapshot{
				{ID: testID(1), Name: "query", StartTime: at(0), EndTime: at(20)},
				{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(0), EndTime: at(10),
					Links: []SpanLink{outside}},
				sessionWaitSnapshot(3, 2, 2, 8),
			})
			checkWaiting(t, db.Spans.Map[testID(2)].TimeBreakdown(at(20)),
				10*time.Second-at(tc.end).Sub(at(tc.start)),
				TimeSegment{Start: at(tc.start), End: at(tc.end), Label: "another session"})
		})
	}
}

// A wait edge to a span the trace holds says more than "another session": the
// row names that span, and the chain resolves it to the op that works.
func TestTimeBreakdownSessionWaitYieldsToASpanOfTheTrace(t *testing.T) {
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{ID: testID(1), Name: "query", StartTime: at(0), EndTime: at(20)},
		{ID: testID(4), ParentID: testID(1), Name: "apt-get install", StartTime: at(2), EndTime: at(8)},
		{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(0), EndTime: at(10),
			Links: []SpanLink{waitLink(testID(4), "singleflight", at(2), at(8))}},
		sessionWaitSnapshot(3, 2, 2, 8),
	})
	checkWaiting(t, db.Spans.Map[testID(2)].TimeBreakdown(at(20)), 4*time.Second,
		waitingOn(2, 8, 4, "apt-get install", ""))
}

// A call that waits on a row that waits on another session waits on that
// session while the row does: the chain ends there, and the row it went
// through is named as the way to it.
func TestTimeBreakdownChainEndsAtAWaitOnAnotherSession(t *testing.T) {
	const (
		q, waiter, via, wait = 1, 2, 3, 4
	)
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{ID: testID(q), Name: "query", StartTime: at(0), EndTime: at(20)},
		{ID: testID(via), ParentID: testID(q), Name: "Mod.build", StartTime: at(0), EndTime: at(10)},
		sessionWaitSnapshot(wait, via, 2, 8),
		{ID: testID(waiter), ParentID: testID(q), Name: "Container.stdout", StartTime: at(0), EndTime: at(10),
			Links: []SpanLink{waitLink(testID(via), "singleflight", at(0), at(10))}},
	})
	hb := db.Spans.Map[testID(waiter)].TimeBreakdown(at(20))
	segs := waitingSegments(hb)
	if len(segs) != 3 {
		t.Fatalf("the row waits on the span, then on another session through it, then on the span: %+v", segs)
	}
	seg := segs[1]
	if seg.Label != "another session" || !seg.Start.Equal(at(2)) || !seg.End.Equal(at(8)) || !seg.Indirect || seg.Via != "Mod.build" || seg.Target.IsValid() {
		t.Fatalf("the middle stretch should be a wait on another session through the span: %+v", seg)
	}
	assertBlockers(t, seg, testID(via))
	if segs[0].Target != testID(via) || segs[2].Target != testID(via) {
		t.Fatalf("the rest is a wait on the span, which works: %+v", segs)
	}
}

// A function call whose step waits on another session waits too, while
// nothing else under it works, as it does for a step that waits on a span of
// the trace. The step's span for the wait is not work under the call.
func TestRowWaitsBelowOnAnotherSession(t *testing.T) {
	db := rowWaitsDB(
		rowSpan{id: 1, name: "query", start: 0, end: 100},
		rowSpan{id: 2, parent: 1, name: "Project.build", start: 5, end: 80},
		rowSpan{id: 3, parent: 2, name: "Container.exitCode", start: 5, end: 80},
	)
	db.ImportSnapshots([]SpanSnapshot{sessionWaitSnapshot(4, 3, 10, 70)})
	row := db.Spans.Map[testID(2)]
	checkWaiting(t, row.TimeBreakdown(at(100)), 75*time.Second)

	if len(updateRowWaits(db, at(100))) == 0 {
		t.Fatal("the update should report a change")
	}
	checkWaiting(t, row.TimeBreakdown(at(100)), 15*time.Second,
		TimeSegment{Start: at(10), End: at(70), Label: "another session", Via: "Container.exitCode"})
	// the step that waited reads as it always did
	checkWaiting(t, db.Spans.Map[testID(3)].TimeBreakdown(at(100)), 15*time.Second,
		TimeSegment{Start: at(10), End: at(70), Label: "another session"})
}

// A call that waits on a row whose step waits on another session waits on
// another session too, while the step does: the row it waits on is the way to
// it, and the chain goes on through the waiting below that row.
func TestRowWaitsChainEndsAtAWaitOnAnotherSession(t *testing.T) {
	db := rowWaitsDB(
		rowSpan{id: 1, name: "query", start: 0, end: 100},
		rowSpan{id: 2, parent: 1, name: "Project.build", start: 5, end: 80},
		rowSpan{id: 3, parent: 2, name: "Container.exitCode", start: 5, end: 80},
		rowSpan{id: 5, parent: 1, name: "Sibling.call", start: 5, end: 80,
			links: []SpanLink{waitLink(testID(2), "lazy", at(5), at(80))}},
	)
	db.ImportSnapshots([]SpanSnapshot{sessionWaitSnapshot(4, 3, 10, 70)})
	updateRowWaits(db, at(100))

	segs := waitingSegments(db.Spans.Map[testID(5)].TimeBreakdown(at(100)))
	if len(segs) != 3 {
		t.Fatalf("the call waits on the row, then on another session through it, then on the row: %+v", segs)
	}
	seg := segs[1]
	if seg.Label != "another session" || !seg.Start.Equal(at(10)) || !seg.End.Equal(at(70)) || !seg.Indirect || seg.Via != "Project.build" || seg.Target.IsValid() {
		t.Fatalf("the middle stretch should be a wait on another session through the row: %+v", seg)
	}
	if segs[0].Target != testID(2) || segs[2].Target != testID(2) {
		t.Fatalf("the rest is a wait on the row, which works: %+v", segs)
	}
}

// Two stretches that adjoin and differ only in what they wait on, another
// session and an operation outside the trace, are two stretches.
func TestCoalesceKeepsAWaitOnAnotherSessionApart(t *testing.T) {
	got := coalesceResolvedWaits([]resolvedWait{
		{start: at(0), end: at(2), session: true},
		{start: at(2), end: at(4)},
		{start: at(4), end: at(6)},
	})
	if len(got) != 2 || !got[0].session || got[1].session || !got[1].end.Equal(at(6)) {
		t.Fatalf("want the wait on another session, then one outside the trace: %+v", got)
	}
}

// A view that keeps spans folded as they arrive retains the span of a wait on
// another session, so the row reads the wait as a view that keeps all does:
// otherwise the span would fold into plain work under the row. It does so
// whether the spans arrive as the exporter's or as snapshots, as a view fed by
// a remote frontend's store receives them.
func TestFoldRetainsTheSpanOfAWaitOnAnotherSession(t *testing.T) {
	spanCtx := func(id byte) trace.SpanContext {
		return trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: testID(id).SpanID})
	}
	stub := func(id, parent byte, name string, from, to int64, attrs ...attribute.KeyValue) sdktrace.ReadOnlySpan {
		s := tracetest.SpanStub{
			Name: name, SpanContext: spanCtx(id),
			StartTime: time.Unix(from, 0), EndTime: time.Unix(to, 0), Attributes: attrs,
		}
		if parent != 0 {
			s.Parent = spanCtx(parent)
		}
		return s.Snapshot()
	}
	spans := []sdktrace.ReadOnlySpan{
		stub(1, 0, "query", 0, 100),
		stub(2, 1, "Container.from", 0, 50),
		stub(3, 2, "waiting on another session", 10, 40,
			attribute.Bool(telemetryattrs.WaitSessionAttr, true), attribute.Bool(telemetry.UIInternalAttr, true)),
	}
	waitSnapshot := sessionWaitSnapshot(3, 2, 0, 0)
	waitSnapshot.StartTime, waitSnapshot.EndTime = time.Unix(10, 0), time.Unix(40, 0)
	snapshots := []SpanSnapshot{
		{ID: testID(1), Name: "query", StartTime: time.Unix(0, 0), EndTime: time.Unix(100, 0)},
		{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: time.Unix(0, 0), EndTime: time.Unix(50, 0)},
		waitSnapshot,
	}
	full := NewDB()
	full.ImportSnapshots(snapshots)
	now := time.Unix(200, 0)
	want := full.Spans.Map[testID(2)].TimeBreakdown(now)
	if want.Waiting != 30*time.Second {
		t.Fatalf("the full DB should read the row waiting 30s on another session: %+v", want)
	}

	for _, tc := range []struct {
		name string
		load func(*DB) error
	}{
		{"exported spans", func(db *DB) error { return db.ExportSpans(t.Context(), spans) }},
		{"imported snapshots", func(db *DB) error { db.ImportSnapshots(snapshots); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folded, _ := newFoldedDB(nil)
			if err := tc.load(folded); err != nil {
				t.Fatal(err)
			}
			row := folded.Spans.Map[testID(2)]
			if row == nil {
				t.Fatal("the row, the parent of a retained span, should be retained")
			}
			if got := row.TimeBreakdown(now); !sameBreakdown(got, want) {
				t.Fatalf("breakdown self %v waiting %v, want self %v waiting %v", got.Self, got.Waiting, want.Self, want.Waiting)
			}
			if folded.Spans.Map[testID(3)] == nil {
				t.Fatal("the span of the wait should be retained")
			}
		})
	}
}
