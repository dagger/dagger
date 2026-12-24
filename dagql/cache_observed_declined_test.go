package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A call that declines reuse (DeclineReuse) leaves no record that a later run
// may take: no other call is answered with its result, so no lookup by the
// record's key finds it. What the run read stays with the result, for the work
// that is handed it.
func TestCacheObservedRecordOfAResultThatDeclinedReuseIsNoCandidate(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	session := currentEntryTestSession(ctx, c, "session")
	get := func(field string, work func(context.Context)) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		res, err := c.GetOrInitCall(session, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			work(ctx)
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	kept := get("keeps", func(ctx context.Context) { SetObservedRecord(ctx, observedTestRecord("go.mod")) })
	declined := get("declines", func(ctx context.Context) {
		SetObservedRecord(ctx, observedTestRecord("go.mod"))
		DeclineReuse(ctx)
	})
	require.Equal(t, []uint64{uint64(kept.cacheSharedResult().id)}, observedTestIDs(session, c))

	record := c.ObservedRecordOf(session, declined)
	require.NotNil(t, record, "the result keeps what its run read")
	require.Empty(t, record.Key)
	require.Equal(t, observedTestRecord("go.mod").Reads, record.Reads)
}
