package clientdb

import (
	"database/sql"
	"testing"

	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/stretchr/testify/require"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

func tailSpan(id, parent string) Span {
	row := Span{TraceID: selectionTrace, SpanID: id}
	if parent != "" {
		row.ParentSpanID = sql.NullString{String: parent, Valid: true}
	}
	return row
}

func tailNamed(id, parent, name string) Span {
	row := tailSpan(id, parent)
	row.Name = name
	return row
}

func tailSpanIDs(rows []Span) []string {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.SpanID
	}
	return ids
}

func tailLogBodies(t *testing.T, rows []Log) []string {
	t.Helper()
	bodies := make([]string, len(rows))
	for i, row := range rows {
		var v commonpb.AnyValue
		require.NoError(t, proto.Unmarshal(row.Body, &v))
		bodies[i] = v.GetStringValue()
	}
	return bodies
}

func openTailStore(t *testing.T) *DB {
	t.Helper()
	db, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// The tail returns the spans and text logs beneath the root, and the root's own
// logs, and nothing else the store holds. The root's own span is never
// returned, and it need not be in the store.
func TestSubtreeTailHoldsOnlyTheSubtree(t *testing.T) {
	db := openTailStore(t)
	_, err := db.AppendSpans([]Span{
		tailSpan("a", "root"),
		tailSpan("b", "a"),
		tailSpan("elsewhere", "other"),
		tailSpan("c", "elsewhere"),
	})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{
		selectionLog(t, "root", selectionText("on the root")),
		selectionLog(t, "b", selectionText("on b")),
		selectionLog(t, "c", selectionText("on c")),
		selectionLog(t, "b", selectionText("a role"), selectionAttr(telemetryattrs.LogRoleAttr, telemetryattrs.LogRoleSpanName)),
	})
	require.NoError(t, err)

	tail := db.TailSubtree("root")
	batch, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"a", "b"}, tailSpanIDs(batch.Spans))
	require.Equal(t, []string{"on the root", "on b"}, tailLogBodies(t, batch.Logs), "text rows of the subtree only")
	again, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, again.Spans)
	require.Empty(t, again.Logs)
	require.False(t, again.More)

	// What arrives later is placed by where its parent edges lead.
	_, err = db.AppendSpans([]Span{tailSpan("d", "b"), tailSpan("far", "elsewhere"), tailSpan("stray", "nowhere")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{selectionLog(t, "far", selectionText("on far")), selectionLog(t, "d", selectionText("on d"))})
	require.NoError(t, err)
	later, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Equal(t, []string{"d"}, tailSpanIDs(later.Spans))
	require.Equal(t, []string{"on d"}, tailLogBodies(t, later.Logs))
}

// A span is placed when its parent arrives, though it arrived first, and its
// earlier logs come then: the tail holds no row of a span it has not placed.
func TestSubtreeTailPlacesAChildThatArrivesBeforeItsParent(t *testing.T) {
	db := openTailStore(t)
	tail := db.TailSubtree("root")
	_, err := db.AppendSpans([]Span{tailSpan("b", "a")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{selectionLog(t, "b", selectionText("before its parent"))})
	require.NoError(t, err)

	batch, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, batch.Spans)
	require.Empty(t, batch.Logs)

	_, err = db.AppendLogs([]Log{selectionLog(t, "b", selectionText("after"))})
	require.NoError(t, err)
	_, err = db.AppendSpans([]Span{tailSpan("a", "root")})
	require.NoError(t, err)

	var spans []string
	var logs []string
	for range 4 {
		batch, err = tail.Next(t.Context(), 100)
		require.NoError(t, err)
		spans = append(spans, tailSpanIDs(batch.Spans)...)
		logs = append(logs, tailLogBodies(t, batch.Logs)...)
	}
	require.ElementsMatch(t, []string{"a", "b"}, spans)
	require.Equal(t, []string{"before its parent", "after"}, logs)
}

// A span's snapshots are cumulative, so the tail returns the newest of those
// that came between two calls, and returns a span again only when it changed.
func TestSubtreeTailReturnsTheNewestSnapshotOnceChanged(t *testing.T) {
	db := openTailStore(t)
	first, second := tailSpan("a", "root"), tailSpan("a", "root")
	first.Name, second.Name = "running", "ended"
	_, err := db.AppendSpans([]Span{first, second})
	require.NoError(t, err)
	tail := db.TailSubtree("root")

	batch, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Len(t, batch.Spans, 1)
	require.Equal(t, "ended", batch.Spans[0].Name)

	batch, err = tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, batch.Spans)

	// the store changed, and the span did not
	_, err = db.AppendSpans([]Span{tailSpan("unrelated", "other")})
	require.NoError(t, err)
	batch, err = tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, batch.Spans, "a span that did not change is not sent again because the store did")

	third := tailSpan("a", "root")
	third.Name = "later"
	_, err = db.AppendSpans([]Span{third})
	require.NoError(t, err)
	batch, err = tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Len(t, batch.Spans, 1)
	require.Equal(t, "later", batch.Spans[0].Name)
}

// A reader bounds what one call returns, and is told that more is waiting.
func TestSubtreeTailBoundsASpanBatch(t *testing.T) {
	db := openTailStore(t)
	_, err := db.AppendSpans([]Span{tailSpan("a", "root"), tailSpan("b", "root"), tailSpan("c", "root")})
	require.NoError(t, err)
	tail := db.TailSubtree("root")

	var got []string
	for range 3 {
		batch, err := tail.Next(t.Context(), 1)
		require.NoError(t, err)
		require.LessOrEqual(t, len(batch.Spans), 1)
		got = append(got, tailSpanIDs(batch.Spans)...)
	}
	require.Equal(t, []string{"a", "b", "c"}, got)
	last, err := tail.Next(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, last.More)
}

// A tail started late finds what the subtree already holds.
func TestSubtreeTailStartedLateFindsTheWholeSubtree(t *testing.T) {
	db := openTailStore(t)
	_, err := db.AppendSpans([]Span{tailSpan("a", "root"), tailSpan("b", "a"), tailSpan("c", "b")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{
		selectionLog(t, "c", selectionText("one")),
		selectionLog(t, "c", selectionText("two")),
	})
	require.NoError(t, err)

	batch, err := db.TailSubtree("root").Next(t.Context(), 100)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"a", "b", "c"}, tailSpanIDs(batch.Spans))
	require.Equal(t, []string{"one", "two"}, tailLogBodies(t, batch.Logs))
}

// leavesOutSkipped is the skip rule of the tests: a direct child named
// "skipped" is left out.
func leavesOutSkipped(row Span) bool { return row.Name == "skipped" }

// A tail that also follows a second root returns what is beneath it and its
// own logs, and not its own span, except the direct children that skip leaves
// out, with what is beneath them and their logs. The root's own subtree is
// followed even where the root lies beneath a child that is left out, which
// is where a check's call lies beneath the report of the check's run.
func TestSubtreeTailAlsoFollowsTheSecondRootLeavingOutWhatSkipSays(t *testing.T) {
	db := openTailStore(t)
	_, err := db.AppendSpans([]Span{
		tailNamed("attr", "", "check"),
		tailNamed("run-report", "attr", "skipped"),
		tailSpan("run", "run-report"),
		tailSpan("fn", "run"),
		tailNamed("request", "attr", "request"),
		tailSpan("exec", "request"),
		tailNamed("rerun-report", "attr", "skipped"),
		tailSpan("rerun-fn", "rerun-report"),
		tailSpan("elsewhere", "other"),
	})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{
		selectionLog(t, "attr", selectionText("on the second root")),
		selectionLog(t, "run-report", selectionText("on a report")),
		selectionLog(t, "run", selectionText("on the root")),
		selectionLog(t, "fn", selectionText("on the root's child")),
		selectionLog(t, "exec", selectionText("on the output")),
		selectionLog(t, "rerun-fn", selectionText("on a left out child's child")),
		selectionLog(t, "elsewhere", selectionText("on elsewhere")),
	})
	require.NoError(t, err)

	batch, err := db.TailSubtree("run", TailAlso("attr", leavesOutSkipped)).Next(t.Context(), 100)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"fn", "request", "exec"}, tailSpanIDs(batch.Spans),
		"neither root, nor a child that is left out, nor what is beneath one")
	require.ElementsMatch(t,
		[]string{"on the second root", "on the root", "on the root's child", "on the output"},
		tailLogBodies(t, batch.Logs))
}

// A span is judged when its row arrives, whenever that is, and what lies beneath
// it follows the judgement: it is placed with the child that is kept, though it
// arrived first, and is never placed beneath a child that is left out, whether
// it arrived before the child or after the judgement.
func TestSubtreeTailAlsoJudgesAChildWhenItArrives(t *testing.T) {
	db := openTailStore(t)
	tail := db.TailSubtree("run", TailAlso("attr", leavesOutSkipped))

	_, err := db.AppendSpans([]Span{tailSpan("early-kept", "request"), tailSpan("early-left-out", "report")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{
		selectionLog(t, "early-kept", selectionText("kept, early")),
		selectionLog(t, "early-left-out", selectionText("left out, early")),
	})
	require.NoError(t, err)
	batch, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, batch.Spans, "the parents have not arrived")

	_, err = db.AppendSpans([]Span{tailNamed("request", "attr", "request"), tailNamed("report", "attr", "skipped")})
	require.NoError(t, err)
	var spans, logs []string
	for range 3 {
		batch, err = tail.Next(t.Context(), 100)
		require.NoError(t, err)
		spans = append(spans, tailSpanIDs(batch.Spans)...)
		logs = append(logs, tailLogBodies(t, batch.Logs)...)
	}
	require.ElementsMatch(t, []string{"request", "early-kept"}, spans)
	require.Equal(t, []string{"kept, early"}, logs)

	_, err = db.AppendSpans([]Span{tailSpan("late-kept", "request"), tailSpan("late-left-out", "report"), tailSpan("deeper-left-out", "early-left-out")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{
		selectionLog(t, "late-kept", selectionText("kept, late")),
		selectionLog(t, "late-left-out", selectionText("left out, late")),
	})
	require.NoError(t, err)
	batch, err = tail.Next(t.Context(), 100)
	require.NoError(t, err)
	require.Equal(t, []string{"late-kept"}, tailSpanIDs(batch.Spans))
	require.Equal(t, []string{"kept, late"}, tailLogBodies(t, batch.Logs))
}

// Only a direct child of the second root is judged, once, with its newest row:
// the tail reads the row of a span it places by its parent edges alone, so what
// the reading costs follows the second root's children, and not its subtree.
func TestSubtreeTailAlsoJudgesEachDirectChildOnceAndNothingElse(t *testing.T) {
	db := openTailStore(t)
	judged := map[string]int{}
	tail := db.TailSubtree("run", TailAlso("attr", func(row Span) bool {
		judged[row.SpanID]++
		return row.Name == "skipped"
	}))
	_, err := db.AppendSpans([]Span{tailNamed("a", "attr", "a"), tailSpan("a-child", "a"), tailNamed("b", "attr", "skipped"), tailSpan("b-child", "b")})
	require.NoError(t, err)
	_, err = tail.Next(t.Context(), 100)
	require.NoError(t, err)

	// a snapshot that ends a child, and more of the subtree
	ended := tailNamed("a", "attr", "a")
	ended.Name = "a, ended"
	_, err = db.AppendSpans([]Span{ended, tailSpan("a-grandchild", "a-child"), tailNamed("c", "attr", "c")})
	require.NoError(t, err)
	batch, err := tail.Next(t.Context(), 100)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"a", "c", "a-grandchild"}, tailSpanIDs(batch.Spans), "the new snapshot of a placed child is sent again, as of any span")
	require.Equal(t, map[string]int{"a": 1, "b": 1, "c": 1}, judged)
}

// A tail follows a second root that is not in the store yet, and a tail
// without one follows only its root, whatever hangs on a span beside it.
func TestSubtreeTailFollowsASecondRootThatIsNotInTheStoreYet(t *testing.T) {
	db := openTailStore(t)
	_, err := db.AppendSpans([]Span{tailNamed("request", "attr", "request")})
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{selectionLog(t, "attr", selectionText("on the second root"))})
	require.NoError(t, err)

	only, err := db.TailSubtree("run").Next(t.Context(), 100)
	require.NoError(t, err)
	require.Empty(t, only.Spans)
	require.Empty(t, only.Logs)

	both, err := db.TailSubtree("run", TailAlso("attr", leavesOutSkipped)).Next(t.Context(), 100)
	require.NoError(t, err)
	require.Equal(t, []string{"request"}, tailSpanIDs(both.Spans))
	require.Equal(t, []string{"on the second root"}, tailLogBodies(t, both.Logs))
}
