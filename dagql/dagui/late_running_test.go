package dagui

import (
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// A running snapshot taken before a span's end can arrive after it, such as one
// a nested client posts late. It must not make the span run again, however the
// DB takes spans in.
func TestRunningSnapshotKeepsOwnEnd(t *testing.T) {
	// 1 root, running
	// └── 2 ended
	//     └── 3
	root := lateTestSpan(1, 0, true)
	child := lateTestSpan(2, 1, false)
	ended := lateTestSpan(3, 2, false)
	started := lateTestSpan(3, 2, true)

	t.Run("spans", func(t *testing.T) {
		db := NewDB()
		require.NoError(t, db.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{root, child, ended}))
		require.NoError(t, db.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{started}))
		require.False(t, db.Spans.Map[testID(3)].IsRunning())
		require.Zero(t, db.Spans.Map[testID(2)].RunningSpans.Len())
	})

	t.Run("snapshots", func(t *testing.T) {
		db := NewDB()
		require.NoError(t, db.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{root, child, ended}))
		snapshot := db.Spans.Map[testID(3)].Snapshot()
		end := snapshot.EndTime
		snapshot.EndTime = snapshot.StartTime.Add(-1)
		db.ImportSnapshots([]SpanSnapshot{snapshot})
		require.Equal(t, end, db.Spans.Map[testID(3)].EndTime)
		require.Zero(t, db.Spans.Map[testID(2)].RunningSpans.Len())
	})

	t.Run("folded", func(t *testing.T) {
		db, _ := newFoldedDB(nil)
		require.NoError(t, db.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{root, child, ended}))
		require.NoError(t, db.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{started}))
		if span := db.Spans.Map[testID(3)]; span != nil {
			require.False(t, span.IsRunning())
		}
		parent := db.Spans.Map[testID(2)]
		require.Zero(t, parent.RunningSpans.Len())
		require.False(t, db.fold.foldedRunning(parent))
	})
}
