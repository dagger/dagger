package idtui

import (
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// sessionWaitSnapshot is the span a call keeps while it waits on a run of
// another session (see dagql.beginOTelSessionWait).
func sessionWaitSnapshot(id, parent dagui.SpanID, from, to time.Time) dagui.SpanSnapshot {
	snap := dagui.SpanSnapshot{
		ID: id, TraceID: prettyTestTraceID(), ParentID: parent,
		Name: "waiting on another session", StartTime: from, EndTime: to, Internal: true,
	}
	snap.ProcessAttribute(telemetryattrs.WaitSessionAttr, true)
	return snap
}

// A call that waits on a run of another session says so while it waits, with
// the time it spent working still, and says how long it waited once it did.
// Neither shows a row for the span of the wait: that is internal.
func TestRenderWaitOnAnotherSession(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	root := prettyTestSpanID(1)
	call := prettyTestSpanID(2)
	wait := prettyTestSpanID(3)
	now := time.Now()
	ago := func(sec float64) time.Time { return now.Add(-time.Duration(sec * float64(time.Second))) }

	// line is the call's row, from a rendering in which the span of the wait has
	// no row of its own: "waiting on another session" appears at most as the
	// call's own suffix, and not at all once the wait is over.
	line := func(t *testing.T, db *dagui.DB, suffixes int) string {
		t.Helper()
		got := renderedLines(db)
		if n := strings.Count(got, "waiting on another session"); n != suffixes {
			t.Fatalf("want %d mentions of the wait, got %d:\n%s", suffixes, n, got)
		}
		for _, l := range strings.Split(got, "\n") {
			if strings.Contains(l, "the-waiting-call") {
				return l
			}
		}
		t.Fatalf("no row for the call:\n%s", got)
		return ""
	}

	t.Run("while it waits", func(t *testing.T) {
		db := dagui.NewDB()
		db.ImportSnapshots([]dagui.SpanSnapshot{
			{ID: root, TraceID: prettyTestTraceID(), Name: "root", StartTime: ago(10)},
			{ID: call, TraceID: prettyTestTraceID(), ParentID: root, Name: "the-waiting-call", StartTime: ago(9)},
			sessionWaitSnapshot(wait, call, ago(8), time.Time{}),
		})
		db.SetPrimarySpan(root)
		got := line(t, db, 1)
		if !strings.Contains(got, "⋯ waiting on another session") {
			t.Errorf("a call blocked now should say it waits on another session:\n%s", got)
		}
		if strings.Contains(got, "9s") || strings.Contains(got, "9.") {
			t.Errorf("a call blocked now must not tick up wall-clock:\n%s", got)
		}
	})

	t.Run("once it waited", func(t *testing.T) {
		db := dagui.NewDB()
		base := now.Add(-time.Hour)
		at := func(sec float64) time.Time { return base.Add(time.Duration(sec * float64(time.Second))) }
		db.ImportSnapshots([]dagui.SpanSnapshot{
			{ID: root, TraceID: prettyTestTraceID(), Name: "root", StartTime: at(0), EndTime: at(20), Final: true},
			{ID: call, TraceID: prettyTestTraceID(), ParentID: root, Name: "the-waiting-call", StartTime: at(1), EndTime: at(11), Final: true},
			func() dagui.SpanSnapshot {
				s := sessionWaitSnapshot(wait, call, at(2), at(8))
				s.Final = true
				return s
			}(),
		})
		db.SetPrimarySpan(root)
		got := line(t, db, 0)
		if !strings.Contains(got, "waited 6.0s on another session") {
			t.Errorf("a call that waited should say for how long, and on what:\n%s", got)
		}
		if strings.Contains(got, "waiting on") {
			t.Errorf("a completed call is not waiting any more:\n%s", got)
		}
	})
}
