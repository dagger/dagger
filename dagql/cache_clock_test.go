package dagql

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// A cache's clock stands apart from the wall clock: base is the wall clock's
// moment when a test starts, and the clock reads it moved by the offset the
// test sets.
func clockTestClock(offset *atomic.Int64) (base time.Time, clock func() time.Time) {
	base = time.Now()
	return base, func() time.Time { return base.Add(time.Duration(offset.Load())) }
}

// mergeAfterMovingTheClock merges a record that expires never into a cache
// whose entry for the record's recipe expires expiresIn from the wall clock's
// moment at the start, after moving the cache's clock to clockAt from it. It
// reports whether the merge replaced the entry, and the reply's count of
// replacements.
func mergeAfterMovingTheClock(t *testing.T, expiresIn, clockAt time.Duration) (replaced bool, replacements uint64) {
	t.Helper()
	bundle := mergeTestSource(t, "root", "sent")
	var offset atomic.Int64
	base, clock := clockTestClock(&offset)
	bctx, b, bsrv := transferTestCache(t, WithClock(clock))
	local := persistedListTestResult(t, bctx, b, bsrv, "root", &transferTestValue{Text: "local"})
	require.NoError(t, b.ReleaseSession(bctx, "test-session"))
	row := local.cacheSharedResult()
	b.egraphMu.Lock()
	row.expiresAtUnix = base.Add(expiresIn).Unix()
	b.egraphMu.Unlock()
	offset.Store(int64(clockAt))

	reply, err := b.MergeValues(bctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	require.Equal(t, uint64(row.id), reply.Imported()[0].ResultID, "the record lands on the recipe's entry, replaced or kept")
	b.egraphMu.RLock()
	imported := row.imported
	b.egraphMu.RUnlock()
	return imported, reply.Values[0].Replacements
}

// A merge judges whether an entry has expired by the cache's clock
// (WithClock), as the cache's other decisions do, not by the wall clock. In
// each case the two clocks disagree about the entry's expiry. Where the
// cache's clock is past it, the merge replaces the entry with the record, as
// it does for an entry the wall clock calls expired; where the wall clock is
// past it and the cache's is not, the merge keeps the entry's own value.
func TestMergeValuesJudgesAnEntrysExpiryByTheCachesClock(t *testing.T) {
	t.Parallel()
	t.Run("the cache's clock is past the expiry and the wall clock is not", func(t *testing.T) {
		t.Parallel()
		replaced, replacements := mergeAfterMovingTheClock(t, time.Hour, 2*time.Hour)
		require.True(t, replaced, "the entry's value now comes from the record")
		require.Equal(t, uint64(1), replacements)
	})
	t.Run("the wall clock is past the expiry and the cache's clock is not", func(t *testing.T) {
		t.Parallel()
		replaced, replacements := mergeAfterMovingTheClock(t, -time.Hour, -2*time.Hour)
		require.False(t, replaced, "the entry keeps its own value")
		require.Equal(t, uint64(0), replacements)
	})
}

// A lookup judges whether an entry has expired by the cache's clock, and a
// new entry's expiry, and its retention edge's, count from that clock too. The
// cache's clock starts ten hours ahead of the wall clock, so that an expiry
// counted from the wall clock is long past by the cache's. A call's entry then
// lives an hour from the cache's clock: half an hour on, another session's
// call hits it, and two hours on, with the wall clock where it was, that call
// misses and computes again.
func TestLookupJudgesAnEntrysExpiryByTheCachesClock(t *testing.T) {
	t.Parallel()
	var offset atomic.Int64
	base, clock := clockTestClock(&offset)
	offset.Store(int64(10 * time.Hour))
	started := base.Add(10 * time.Hour).Unix()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil, WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	ctx = ContextWithCache(ctx, c)
	frame := cacheTestIntCall("lookup-by-the-caches-clock")
	call := func(session string, value int) AnyResult {
		t.Helper()
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame.clone(), IsPersistable: true, TTL: 3600}, ValueFunc(cacheTestIntResult(frame, value)))
		require.NoError(t, err)
		return res
	}

	first := call("first", 1)
	entry := first.cacheSharedResult()
	c.egraphMu.RLock()
	entryExpiry := entry.expiresAtUnix
	edge, retained := c.persistedEdgesByResult[entry.id]
	c.egraphMu.RUnlock()
	require.Equal(t, started+3600, entryExpiry, "the entry expires an hour after the cache's clock")
	require.True(t, retained, "a persistable result keeps its retention edge")
	require.Equal(t, started+3600, edge.expiresAtUnix, "and so does its retention edge")

	offset.Store(int64(10*time.Hour + 30*time.Minute))
	require.Equal(t, entry.id, call("within", 2).cacheSharedResult().id, "within the hour, the call hits the entry")
	offset.Store(int64(12 * time.Hour))
	require.NotEqual(t, entry.id, call("after", 3).cacheSharedResult().id, "after it, the call computes again")
}
