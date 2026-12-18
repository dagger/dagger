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
