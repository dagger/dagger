package dagql

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// A merge's preparation reserves its records' numbers without the graph
// lock (takeResultIDs): it finishes while a reader holds the lock, as a
// save's snapshot does. Taking the lock for writing to
// reserve them waited for every reader in progress, and every new reader
// waited behind it.
func TestPrepareValueMergeReservesItsNumbersBesideAReader(t *testing.T) {
	t.Parallel()
	bundle := splitTestSource(t)
	ctx, c, _ := transferTestCache(t)
	type prepared struct {
		p   *PreparedValueMerge
		err error
	}
	done := make(chan prepared, 1)
	c.egraphMu.RLock()
	go func() {
		p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		done <- prepared{p, err}
	}()
	var got prepared
	var waited bool
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		waited = true
	}
	c.egraphMu.RUnlock()
	if waited {
		got = <-done
		if got.p != nil {
			got.p.Release()
		}
		t.Fatal("the preparation waited for the reader to let go of the graph lock")
	}
	require.NoError(t, got.err)
	reply, err := c.CommitValueMerge(ctx, got.p)
	require.NoError(t, err)
	require.True(t, reply.Committed)
}

// Entry numbers stay one an entry when merges reserve theirs beside the
// engine's own new entries: merges of distinct records prepared and committed
// side by side with calls that make entries of their own leave every
// record and every call on an entry of its own.
func TestResultIDsStayUniqueBesideMergesReservations(t *testing.T) {
	t.Parallel()
	ctx, c := bareTestCache(t)
	const n = 16
	bundles := make([]ValueBundle, n)
	for i := range bundles {
		bundles[i] = mergeTestSource(t, fmt.Sprint("merged root ", i), fmt.Sprint("sent ", i))
	}
	replies := make([]MergeReply, n)
	errs := make([]error, n)
	calls := make([]uint64, n)
	callErrs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			replies[i], errs[i] = c.MergeValues(ctx, cloudCacheID, protocoltest.Download(bundles[i]))
		})
		wg.Go(func() {
			frame := cacheTestIntCall(fmt.Sprint("call ", i))
			res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: frame}, ValueFunc(cacheTestIntResult(frame, i)))
			if callErrs[i] = err; err == nil {
				calls[i] = uint64(res.cacheSharedResult().id)
			}
		})
	}
	wg.Wait()
	for _, err := range slices.Concat(errs, callErrs) {
		require.NoError(t, err)
	}
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	owner := map[uint64]string{}
	claim := func(number uint64, by string) {
		t.Helper()
		require.NotZero(t, number, "%s has a number", by)
		if other, ok := owner[number]; ok {
			require.Equal(t, other, by, "entry %d is one record's", number)
		}
		owner[number] = by
		require.NotNil(t, c.resultsByID[sharedResultID(number)], "%s's entry %d is in the cache", by, number)
	}
	for i, reply := range replies {
		require.True(t, reply.Committed)
		for _, value := range reply.Values {
			claim(value.Number, fmt.Sprintf("merge %d's record %d", i, value.Ordinal))
		}
	}
	for i, number := range calls {
		claim(number, fmt.Sprint("call ", i))
	}
	for id, res := range c.resultsByID {
		require.Equal(t, id, res.id, "entry %d is filed under its own number", id)
	}
}

// A cache saved after a merge reserved its records' numbers and committed
// them, and reopened, numbers its new entries above every entry it had: a
// save's snapshot reads the counter beside the entries it saves, under the
// graph lock for reading, while a merge reserves its numbers without it,
// and every entry is installed under the lock for writing.
func TestAReopenedCacheNumbersAboveAMergesReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := persistedListTestCache(t, path)
	persistedListTestResult(t, ctx, cache, srv, "before", Int(1))
	p, err := cache.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(splitTestSource(t)))
	require.NoError(t, err)
	reply, err := cache.CommitValueMerge(ctx, p)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	var highest sharedResultID
	cache.egraphMu.RLock()
	for id := range cache.resultsByID {
		if id > highest {
			highest = id
		}
	}
	cache.egraphMu.RUnlock()
	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))

	ctx, cache, srv = persistedListTestCache(t, path)
	after := persistedListTestResult(t, ctx, cache, srv, "after", Int(2))
	id, err := cache.PersistedResultID(after)
	require.NoError(t, err)
	require.Greater(t, id, uint64(highest), "a new entry's number is above every number the cache gave out before")
}
