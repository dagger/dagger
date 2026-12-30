package clientdb

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A closed store keeps next to nothing in memory, for something that still
// reaches it, and what it does keep answers as before: where its streams end,
// and where to reopen them.
func TestClosedStoreReleasesMemory(t *testing.T) {
	const spans = 20000
	registry := NewDBs(t.TempDir())
	before := heapInUse()
	store, err := registry.Open(t.Context(), "client")
	require.NoError(t, err)
	rows := footprintRows(t, spans)
	for start := 0; start < len(rows); start += 1000 {
		_, err := store.AppendSpans(freshRows(rows[start:min(start+1000, len(rows))]))
		require.NoError(t, err)
	}
	logs := make([]Log, 1000)
	for i := range logs {
		logs[i] = Log{TraceID: validString(rows[0].TraceID), SpanID: validString(rows[2*i].SpanID), Body: fmt.Appendf(nil, "line %d", i)}
	}
	_, err = store.AppendLogs(logs)
	require.NoError(t, err)
	last := rows[len(rows)-1].SpanID
	root := rows[0].SpanID
	require.True(t, store.HasSpan(last))
	open := heapInUse() - before
	end := store.HighWater()

	require.NoError(t, store.Close())
	closed := int64(heapInUse()) - int64(before)
	t.Logf("a store of %d spans keeps %d B open, %d B closed", spans, open, closed)
	require.Less(t, closed, int64(open)/10)

	require.Equal(t, end, store.HighWater())
	require.False(t, store.HasSpan(last))
	require.Empty(t, store.SpanIDs())
	require.Empty(t, store.CallDigests())
	require.Len(t, store.SpanLogScope(root), 1)
	require.Empty(t, store.LogRowIDsForSpans(map[string]struct{}{root: {}}))
	_, err = store.AppendSpans([]Span{{SpanID: "late"}})
	require.ErrorIs(t, err, errStoreClosed)
	require.False(t, store.HasSpan("late"))
	runtime.KeepAlive(store)

	// Another reader finds everything, and rows go on from the same IDs.
	reopened, err := registry.Open(t.Context(), "client")
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.Equal(t, end, reopened.HighWater())
	require.True(t, reopened.HasSpan(last))
	require.Len(t, reopened.SpanIDs(), spans)
	require.Len(t, reopened.LogRowIDsForSpans(reopened.SpanIDs()), 1000)
	stats, err := reopened.AppendSpans([]Span{{TraceID: "trace", SpanID: "more"}})
	require.NoError(t, err)
	require.Equal(t, end.Spans+1, stats.LastID)
}
