package dagui

import (
	"slices"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

func TestSpanSnapshotReadsACopy(t *testing.T) {
	var snap SpanSnapshot
	if snap.Copy {
		t.Fatal("a span is no copy until it says so")
	}
	snap.ProcessAttribute(telemetryattrs.TelemetryCopyAttr, true)
	if !snap.Copy {
		t.Fatal("the attribute should mark the span")
	}
}

// copyTraceSpans is the trace of a session whose call "Container.from" (span
// 2) joined at second 20 a run of another session that began at second 5, and
// waited on it until second 50. With copies, the trace also holds what the run
// did beneath the call, at the times it did it: before the call began, in part.
func copyTraceSpans(copies bool) []sdktrace.ReadOnlySpan {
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
	copied := attribute.Bool(telemetryattrs.TelemetryCopyAttr, true)
	wait := attribute.Bool(telemetryattrs.WaitSessionAttr, true)
	spans := []sdktrace.ReadOnlySpan{
		stub(1, 0, "query", 0, 100),
		stub(2, 1, "Container.from", 20, 50),
		stub(3, 2, "waiting on another session", 20, 50, wait, attribute.Bool(telemetry.UIInternalAttr, true)),
	}
	if copies {
		spans = append(spans,
			stub(4, 2, "Container.withExec", 5, 45, copied),
			stub(5, 4, "exec", 6, 44, copied),
			// what the run waited on, itself, which is none of the row's waits
			stub(6, 4, "waiting on another session", 10, 20, copied, wait),
			// the run's lazy evaluation, whose link to its call the copy leaves
			stub(7, 2, "resume Container.from", 30, 40, copied),
		)
	}
	return spans
}

// copyTraceSnapshots is copyTraceSpans as the snapshots a remote frontend's
// store delivers.
func copyTraceSnapshots(copies bool) []SpanSnapshot {
	snaps := []SpanSnapshot{
		{ID: testID(1), Name: "query", StartTime: at(0), EndTime: at(100)},
		{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(20), EndTime: at(50)},
		sessionWaitSnapshot(3, 2, 20, 50),
	}
	if copies {
		runWait := sessionWaitSnapshot(6, 4, 10, 20)
		runWait.Copy = true
		snaps = append(snaps,
			SpanSnapshot{ID: testID(4), ParentID: testID(2), Name: "Container.withExec", StartTime: at(5), EndTime: at(45), Copy: true},
			SpanSnapshot{ID: testID(5), ParentID: testID(4), Name: "exec", StartTime: at(6), EndTime: at(44), Copy: true},
			runWait,
			SpanSnapshot{ID: testID(7), ParentID: testID(2), Name: "resume Container.from", StartTime: at(30), EndTime: at(40), Copy: true},
		)
	}
	return snaps
}

// A copy of what a run did is no work of the row that waited on it, whether
// the copy is held as a span or folded into a stub, and whether it arrives as
// spans or as snapshots: the row's time breakdown, and its waiting below, read
// as they do with no copy, though the copy ran before the row began, in part.
func TestACopyOfARunIsNoWorkOfTheRowThatWaits(t *testing.T) {
	now := time.Unix(200, 0)
	bare := NewDB()
	if err := bare.ExportSpans(t.Context(), copyTraceSpans(false)); err != nil {
		t.Fatal(err)
	}
	want := bare.Spans.Map[testID(2)].TimeBreakdown(now)
	if want.Waiting != 30*time.Second || want.Self != 0 {
		t.Fatalf("with no copy the row waits all of its 30s: %+v", want)
	}

	// the clock of the snapshots is the epoch of the tests, the spans' the
	// Unix epoch: each is compared to a trace of its own
	bareSnapshots := NewDB()
	bareSnapshots.ImportSnapshots(copyTraceSnapshots(false))
	nowSnapshots := at(200)
	wantSnapshots := bareSnapshots.Spans.Map[testID(2)].TimeBreakdown(nowSnapshots)
	if wantSnapshots.Waiting != 30*time.Second || wantSnapshots.Self != 0 {
		t.Fatalf("with no copy the row waits all of its 30s: %+v", wantSnapshots)
	}

	foldedSpans, _ := newFoldedDB(func(FoldSpan) bool { return false })
	foldedSnapshots, _ := newFoldedDB(func(FoldSpan) bool { return false })
	for _, tc := range []struct {
		name     string
		db       *DB
		load     func(*DB) error
		bare     *DB
		now      time.Time
		want     *TimeBreakdown
		isFolded bool
	}{
		{"held spans", NewDB(), func(db *DB) error { return db.ExportSpans(t.Context(), copyTraceSpans(true)) }, bare, now, want, false},
		{"folded spans", foldedSpans, func(db *DB) error { return db.ExportSpans(t.Context(), copyTraceSpans(true)) }, bare, now, want, true},
		{"held snapshots", NewDB(), func(db *DB) error { db.ImportSnapshots(copyTraceSnapshots(true)); return nil }, bareSnapshots, nowSnapshots, wantSnapshots, false},
		{"folded snapshots", foldedSnapshots, func(db *DB) error { db.ImportSnapshots(copyTraceSnapshots(true)); return nil }, bareSnapshots, nowSnapshots, wantSnapshots, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, bare, now, want := tc.db, tc.bare, tc.now, tc.want
			if err := tc.load(db); err != nil {
				t.Fatal(err)
			}
			if tc.isFolded && db.Spans.Map[testID(4)] != nil {
				t.Fatal("the test means the copies to fold")
			}
			row := db.Spans.Map[testID(2)]
			if got := row.TimeBreakdown(now); !sameBreakdown(got, want) {
				t.Fatalf("breakdown self %v waiting %v segments %+v, want self %v waiting %v segments %+v",
					got.Self, got.Waiting, got.Segments, want.Self, want.Waiting, want.Segments)
			}
			updateRowWaits(db, now)
			updateRowWaits(bare, now)
			// the row, and the query above it, which the row's waiting rises to
			for _, id := range []byte{2, 1} {
				got, want := db.Spans.Map[testID(id)].TimeBreakdown(now), bare.Spans.Map[testID(id)].TimeBreakdown(now)
				if !sameBreakdown(got, want) {
					t.Fatalf("span %d, once the waiting below is computed: self %v waiting %v segments %+v, want self %v waiting %v segments %+v",
						id, got.Self, got.Waiting, got.Segments, want.Self, want.Waiting, want.Segments)
				}
			}
		})
	}
}

// A copy of a span of the run that waited on yet another session is the run's
// wait: it is held and drawn, and it is none of the waiting row's own.
func TestACopyOfAWaitOfTheRunIsNoWaitOfTheRow(t *testing.T) {
	db := NewDB()
	if err := db.ExportSpans(t.Context(), copyTraceSpans(true)); err != nil {
		t.Fatal(err)
	}
	run := db.Spans.Map[testID(4)]
	copiedWait := db.Spans.Map[testID(6)]
	if copiedWait == nil || !copiedWait.WaitsOnSession || !copiedWait.Copy {
		t.Fatalf("the run's wait should be held as a copy: %+v", copiedWait)
	}
	if got := waitingSegments(run.TimeBreakdown(time.Unix(200, 0))); len(got) != 0 {
		t.Fatalf("the copy of a run's own span waits on no session: %+v", got)
	}
	visited := visitedBreakdownSpans(db.Spans.Map[testID(2)])
	if visited[testID(6)] || !visited[testID(3)] {
		t.Fatalf("the row's breakdown should draw on its own wait only: %v", visited)
	}
	if db.Spans.Map[testID(7)].isLazyEvaluation() {
		t.Fatal("a copy of a lazy evaluation has no link to the call it evaluates, and evaluates nothing here")
	}
}

// A copy of another session's call is held with its frame, so the row that
// shows it can draw its arguments, and it is not the trace's own record of
// when that call ran.
func TestACopyOfACallIsNoneOfTheTracesIntervals(t *testing.T) {
	call := &callpbv1.Call{Digest: "xxh3:copied", Field: "from", Type: &callpbv1.Type{NamedType: "Container"}}
	payload, err := call.Encode()
	if err != nil {
		t.Fatal(err)
	}
	snaps := []SpanSnapshot{
		{ID: testID(1), Name: "query", StartTime: at(0), EndTime: at(20)},
		{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(1), EndTime: at(10), CallDigest: "xxh3:own"},
		{ID: testID(3), ParentID: testID(2), Name: "Container.from", StartTime: at(0.5), EndTime: at(9), CallDigest: "xxh3:copied", CallPayload: payload, Copy: true},
		{ID: testID(4), ParentID: testID(1), Name: "Container.from", StartTime: at(11), EndTime: at(12), CallDigest: "xxh3:copied"},
	}
	db := NewDB()
	db.ImportSnapshots(snaps)
	if _, ok := db.Calls["xxh3:copied"]; !ok {
		t.Fatal("a copy's frame should be held, to draw the copy")
	}
	if got := db.Intervals["xxh3:copied"]; len(got) != 1 || got[0].ID != testID(4) {
		t.Fatalf("only the trace's own call of the digest has its interval: %+v", got)
	}
	if got := db.Intervals["xxh3:own"]; len(got) != 1 {
		t.Fatalf("a call's own interval is kept: %+v", got)
	}
}

// A copy of what a run did keeps the times it happened, and may predate the
// trace of the session that shows it. The trace's own epoch, which a reader
// takes as its beginning, stays at its own first span, whichever arrives first.
func TestACopyDoesNotMoveTheEpochOfTheTrace(t *testing.T) {
	own := []SpanSnapshot{
		{ID: testID(1), Name: "query", StartTime: at(10), EndTime: at(100)},
		{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(20), EndTime: at(50)},
		sessionWaitSnapshot(3, 2, 20, 50),
	}
	copied := SpanSnapshot{ID: testID(4), ParentID: testID(2), Name: "Container.withExec", StartTime: at(5), EndTime: at(45), Copy: true}

	for _, tc := range []struct {
		name  string
		order []SpanSnapshot
	}{
		{"the copy arrives last", append(slices.Clone(own), copied)},
		{"the copy arrives first", append([]SpanSnapshot{copied}, own...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewDB()
			db.ImportSnapshots(tc.order)
			if !db.Epoch.Equal(at(10)) {
				t.Fatalf("epoch = %v, want the trace's own first span at %v", db.Epoch, at(10))
			}
			if got := db.Spans.Map[testID(4)]; got == nil || !got.StartTime.Equal(at(5)) {
				t.Fatalf("the copy keeps the time it began: %+v", got)
			}
		})
	}
}

// A copy under a folded child of a row is no work of the row, as one under the
// row itself is not: a folded child tells the row's waiting its own interval
// and its children's, and a copy of what a run of another session did is none
// of them. The row waits on another session for 30s, and the folded child
// works 2s of it.
func TestACopyBeneathAFoldedChildIsNoWorkOfTheRow(t *testing.T) {
	trace := func(copies bool) []SpanSnapshot {
		snaps := []SpanSnapshot{
			{ID: testID(1), Name: "query", StartTime: at(0), EndTime: at(100)},
			{ID: testID(2), ParentID: testID(1), Name: "Container.from", StartTime: at(20), EndTime: at(50)},
			sessionWaitSnapshot(3, 2, 20, 50),
			{ID: testID(4), ParentID: testID(2), Name: "Container.withExec", StartTime: at(20), EndTime: at(22)},
		}
		if copies {
			snaps = append(snaps, SpanSnapshot{ID: testID(5), ParentID: testID(4), Name: "exec", StartTime: at(30), EndTime: at(40), Copy: true})
		}
		return snaps
	}
	now := at(200)
	bare, _ := newFoldedDB(func(FoldSpan) bool { return false })
	bare.ImportSnapshots(trace(false))
	updateRowWaits(bare, now)

	db, _ := newFoldedDB(func(FoldSpan) bool { return false })
	db.ImportSnapshots(trace(true))
	if db.Spans.Map[testID(4)] != nil || db.Spans.Map[testID(5)] != nil {
		t.Fatal("the test means the child and its copy to fold")
	}
	updateRowWaits(db, now)

	for _, id := range []byte{2, 1} {
		got, want := db.Spans.Map[testID(id)].TimeBreakdown(now), bare.Spans.Map[testID(id)].TimeBreakdown(now)
		if !sameBreakdown(got, want) {
			t.Fatalf("span %d: self %v waiting %v segments %+v, want self %v waiting %v segments %+v",
				id, got.Self, got.Waiting, got.Segments, want.Self, want.Waiting, want.Segments)
		}
	}
}

// A copy is no call of the trace, so rendering that asks for a call's digest
// does not retain a copy that carries it, whether the copy was folded before
// the ask or arrives after it.
func TestACopyIsNotRetainedForTheDigestOfItsCall(t *testing.T) {
	call := &callpbv1.Call{Field: "directory", Digest: "xxh3:000000000000000d", Type: &callpbv1.Type{NamedType: "Directory"}}
	copied := func(id, parent byte) sdktrace.ReadOnlySpan {
		attrs := append(callAttrs(t, call, ""), attribute.Bool(telemetryattrs.TelemetryCopyAttr, true))
		return lateTestSpan(id, parent, false, attrs...)
	}
	folded, store := newFoldedDB(nil)
	export := func(spans ...sdktrace.ReadOnlySpan) {
		t.Helper()
		if err := store.ExportSpans(t.Context(), spans); err != nil {
			t.Fatal(err)
		}
	}
	export(lateTestSpan(1, 0, true), lateTestSpan(2, 1, false), copied(3, 2))
	if !folded.Fold().IsFolded(testID(3)) {
		t.Fatal("the copy should fold before anything asks for its digest")
	}

	folded.MostInterestingSpan(call.Digest)
	folded.Fold().RetainAsked()
	if !folded.Fold().IsFolded(testID(3)) {
		t.Error("a copy that was folded is retained for the digest of its call")
	}
	export(copied(4, 2))
	if !folded.Fold().IsFolded(testID(4)) {
		t.Error("a copy that arrives after the ask is retained for the digest of its call")
	}
}
