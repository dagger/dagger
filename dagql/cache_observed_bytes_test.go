package dagql

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

// observedBytesFromScratch is the estimate's term for the records worked out
// from what the cache holds, without the total it keeps as it holds and drops
// each record and list.
func observedBytesFromScratch(c *Cache) int64 {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var n int64
	for _, entry := range c.observedByResult {
		n += observedEntryBytes(entry)
	}
	for _, list := range c.observedLists {
		n += observedListBytes(list)
	}
	return n +
		observedMapBytes(observedByResultLayout, len(c.observedByResult)) +
		observedMapBytes(observedByKeyLayout, len(c.observedByKey)) +
		observedMapBytes(observedListsLayout, len(c.observedLists)) +
		observedMapBytes(observedDroppedLayout, len(c.observedListsDropped))
}

// The estimate counts each record when the cache holds it and each list of
// paths once, however many records name it, and counts neither once the cache
// has dropped them.
func TestObservedBytesFollowTheRecordsAndListsTheCacheHolds(t *testing.T) {
	t.Parallel()
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	observed := func() int64 {
		t.Helper()
		estimate := c.MetadataEstimate()
		require.Equal(t, observedBytesFromScratch(c), estimate.ObservedBytes, "the total the cache keeps is what its records and lists take")
		return estimate.ObservedBytes
	}
	require.Zero(t, observed(), "a cache with no record counts none")

	first := observedTestRun(t, ctx, c, srv, "session", "first", observedTestRecord("go.mod"))
	afterFirst := observed()
	require.Positive(t, afterFirst)

	// A second record reads the same path, so it names the list the first made.
	second := observedTestRun(t, ctx, c, srv, "session", "second", observedTestRecord("go.mod"))
	afterSecond := observed()
	require.Len(t, c.observedLists, 1, "the records share their list")
	require.Equal(t, 2, c.observedLists[c.observedByResult[first.cacheSharedResult().id].lists[0]].records)
	require.Less(t, afterSecond-afterFirst, afterFirst, "the second record is counted without the list the first holds")
	require.Positive(t, afterSecond-afterFirst)

	// A record with a path of its own makes a list of its own.
	third := observedTestRun(t, ctx, c, srv, "session", "third", observedTestRecord("go.sum"))
	afterThird := observed()
	require.Len(t, c.observedLists, 2)
	require.Greater(t, afterThird-afterSecond, afterSecond-afterFirst, "a record with a list of its own takes more than one that shares")

	// The list stays while a record names it, and goes with the last.
	c.egraphMu.Lock()
	c.dropObservedLocked(first.cacheSharedResult())
	c.egraphMu.Unlock()
	require.Len(t, c.observedLists, 2)
	afterDropFirst := observed()
	require.Less(t, afterDropFirst, afterThird)

	c.egraphMu.Lock()
	c.dropObservedLocked(second.cacheSharedResult())
	c.egraphMu.Unlock()
	require.Len(t, c.observedLists, 1)
	afterDropSecond := observed()
	require.Less(t, afterDropSecond, afterDropFirst, "the list nothing names goes with the record")

	// A record goes with its result, and with it what it counted.
	require.NoError(t, c.ReleaseSession(ctx, "session"))
	require.NoError(t, c.WaitSessionRelease(ctx, "session"))
	_, removed, err := c.removePersistedEdge(ctx, third.cacheSharedResult().id)
	require.NoError(t, err)
	require.True(t, removed)
	require.Empty(t, c.observedLists)
	require.Zero(t, observed(), "no record and no list is no bytes")
}

// A prune that removes a result frees the result's record, and its lists only
// when no other record names them: a list others name stays counted, and is
// credited to none of them.
func TestPruneCreditsTheRecordsOfAResultItRemoves(t *testing.T) {
	t.Parallel()
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	one := observedTestRun(t, ctx, c, srv, "session", "one", observedTestRecord("go.mod")).cacheSharedResult()
	two := observedTestRun(t, ctx, c, srv, "session", "two", observedTestRecord("go.mod")).cacheSharedResult()
	plain := observedTestRun(t, ctx, c, srv, "session", "plain", nil).cacheSharedResult()

	paid := func(res *sharedResult) int64 {
		c.egraphMu.RLock()
		defer c.egraphMu.RUnlock()
		return c.paidObservedBytesLocked(res)
	}
	drop := func(res *sharedResult) (freed int64) {
		before := c.MetadataEstimate().ObservedBytes
		c.egraphMu.Lock()
		c.dropObservedLocked(res)
		c.egraphMu.Unlock()
		return before - c.MetadataEstimate().ObservedBytes
	}
	require.Zero(t, paid(plain), "a result with no record frees none")

	c.egraphMu.RLock()
	entry := c.observedByResult[one.id]
	list := c.observedLists[entry.lists[0]]
	c.egraphMu.RUnlock()
	require.Equal(t, 2, list.records, "both records name the list")

	// The list is counted once, so it is credited to neither record.
	require.Equal(t, entry.bytes+observedByResultLayout.Step(2), paid(one))
	creditedTwo := paid(two)
	require.GreaterOrEqual(t, drop(two), creditedTwo, "the estimate gives back at least what the prune was credited")

	// The record that is left names the list alone, so it is credited with it.
	alone := paid(one)
	require.Equal(t, entry.bytes+observedByResultLayout.Step(1)+list.bytes, alone)
	require.GreaterOrEqual(t, drop(one), alone, "the estimate gives back at least what the prune was credited")
}

// observedHeapRun gives n results records the way the engine gives them: an
// exec that read paths of two directories, from lists that many records share,
// and the calls whose reads it also holds. It returns the estimate's term for
// them and the heap they take.
func observedHeapRun(t *testing.T, n int) (counted, heap int64) {
	t.Helper()
	const lists = 200
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	session := "observed-heap"
	ctx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: session, SessionID: session})
	results := make([]*sharedResult, n)
	for i := range n {
		call := cacheTestIntCall(fmt.Sprintf("observed-heap-%d", i))
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: call}, ValueFunc(cacheTestIntResult(call, i)))
		require.NoError(t, err)
		results[i] = res.cacheSharedResult()
	}

	// The first n paths of a list, in an array of their own.
	paths := func(list, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("core/integration/package-%d/file-%d.go", list, i)
		}
		return out
	}
	base := heapAfterCollections()
	c.egraphMu.Lock()
	for i, res := range results {
		record := &ObservedRecord{
			Key: digest.FromString(fmt.Sprintf("key-%d", i%500)),
			Run: digest.FromString(fmt.Sprintf("run-%d", i)),
			Of:  []digest.Digest{digest.FromString(fmt.Sprintf("call-%d", i)), digest.FromString(fmt.Sprintf("other-%d", i))},
			Reads: []ObservedReads{
				{Mount: "/src", Source: digest.FromString(fmt.Sprintf("source-%d", i)), Complete: true, Looked: paths(i%lists, 60), Listed: paths((i+1)%lists, 10), Digest: digest.FromString(fmt.Sprintf("read-%d", i))},
				{Mount: "/cache", Source: digest.FromString("cache"), Complete: true, Looked: paths((i+2)%lists, 5), Digest: digest.FromString(fmt.Sprintf("cache-%d", i))},
			},
			Also: []ObservedReads{
				{Mount: "/src", Source: digest.FromString(fmt.Sprintf("source-%d", i)), Complete: true, Looked: paths((i+3)%lists, 20), Digest: digest.FromString(fmt.Sprintf("also-%d", i))},
			},
		}
		entry, err := newObservedEntry(record)
		require.NoError(t, err)
		c.holdObservedLocked(res, entry)
	}
	c.egraphMu.Unlock()
	heap = int64(heapAfterCollections() - base)
	counted = c.MetadataEstimate().ObservedBytes
	runtime.KeepAlive(c)
	require.Equal(t, observedBytesFromScratch(c), counted)
	return counted, heap
}

// The estimate's term for the records follows the heap they take: the same
// records, built five thousand at a time, hold 1.0 to 1.01 of what is counted
// from a thousand to twenty thousand of them.
func TestObservedBytesTrackTheHeapOfRecords(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const n = 5000
	counted, heap := observedHeapRun(t, n)
	ratio := float64(counted) / float64(heap)
	t.Logf("%d records: counted %d bytes, the heap holds %d, ratio %.2f (%d bytes a record counted, %d held)",
		n, counted, heap, ratio, counted/n, heap/n)
	require.InDelta(t, 1.0, ratio, 0.25, "counted bytes against live heap")
}
