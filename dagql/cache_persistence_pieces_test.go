package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// A writer that comes while a save walks the store gets the cache's lock
// while the walk goes on, not once it has ended, and so does a lookup that
// comes after the writer, which Go's lock would otherwise queue behind it.
// The walk is slowed by 2 ms an entry, so a walk under one hold keeps both
// out for about a second.
func TestCachePersistenceSaveLetsWritersInWhileItWalks(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Close(context.Background()))
	}()
	call := func(session, field string) {
		t.Helper()
		key := cacheTestIntCall(field)
		_, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{
			ResultCall:    key,
			IsPersistable: true,
		}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(key, len(field)), nil
		})
		require.NoError(t, err)
	}

	const entries = 500
	for i := range entries {
		call("test-session", fmt.Sprintf("lets-writers-in-%d", i))
	}
	cacheTestReleaseSession(t, c, ctx)

	var read atomic.Int64
	walking := make(chan struct{})
	var once sync.Once
	c.testPersistRead = func() {
		read.Add(1)
		once.Do(func() { close(walking) })
		time.Sleep(2 * time.Millisecond)
	}
	saved := make(chan error, 1)
	go func() { saved <- c.persistCurrentState(ctx) }()
	<-walking

	type done struct {
		waited time.Duration
		read   int64
	}
	writer := make(chan done, 1)
	start := time.Now()
	go func() {
		call("writer-session", "lets-writers-in-writer")
		writer <- done{time.Since(start), read.Load()}
	}()
	// The lookup comes once the writer waits for the lock, or has had it.
	for !c.egraphMu.Waiting() && len(writer) == 0 {
		time.Sleep(100 * time.Microsecond)
	}
	lookup := make(chan done, 1)
	lookupStart := time.Now()
	go func() {
		call("lookup-session", "lets-writers-in-0")
		lookup <- done{time.Since(lookupStart), read.Load()}
	}()

	w, l := <-writer, <-lookup
	require.NoError(t, <-saved)
	t.Logf("writer waited %v, the walk having read %d entries; the lookup %v, at %d", w.waited, w.read, l.waited, l.read)
	require.Less(t, w.read, int64(entries/2), "the writer got the lock only after the walk")
	require.Less(t, l.read, int64(entries/2), "the lookup got the lock only after the walk")
	require.Less(t, w.waited, 250*time.Millisecond)
	require.Less(t, l.waited, 250*time.Millisecond)
}

// persistTestFullSave is a full save of the cache as it is now, read under
// one hold, as an empty database would take it.
func persistTestFullSave(t *testing.T, c *Cache) *persistStateSnapshot {
	t.Helper()
	c.egraphMu.RLock()
	full := newPersistRead(&persistKept{}, c.persistSeed)
	full.prints = nil
	err := c.walkStoreLocked(full, nil)
	next := sharedResultID(c.nextSharedResultID.Load())
	c.egraphMu.RUnlock()
	require.NoError(t, err)
	snapshot, err := full.assemble(next)
	require.NoError(t, err)
	return &snapshot
}

// A save that reads the store in pieces saves the store as it was at its end,
// whatever was written while it read: new entries, a merged one, a dependency, a content
// digest that joins two classes, one that a class has already and that only gets its
// label, and a prune, all made while the save had let the lock go, after it had read every
// unit. The store it leaves is what a full save of the cache as the save
// returns would write.
func TestASaveReadsWhatIsWrittenWhileItReads(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(context.Background())) }()
	call := func(session, field string) AnyResult {
		t.Helper()
		frame := cacheTestIntCall(field)
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, ValueFunc(cacheTestIntResult(frame, len(field))))
		require.NoError(t, err)
		return res
	}
	for i := range 5 {
		call("goes", fmt.Sprintf("before-goes-%d", i))
	}
	first, second := call("stays", "before-first"), call("stays", "before-second")
	require.NoError(t, c.TeachContentDigest(ctx, first, testDigest("content")))
	require.NoError(t, c.ReleaseSession(ctx, "goes"))
	require.NoError(t, c.persistCurrentState(ctx))
	bundle := mergeTestSource(t, "during-merged", "merged")

	c.egraphMu.RLock()
	entries := len(c.resultsByID)
	label := c.currentKeysLocked(second.cacheSharedResult().id)[0]
	c.egraphMu.RUnlock()
	writes := []func(){
		func() { call("stays", "during-new") },
		func() {
			_, err := c.MergeValues(ctx, cloudCacheID, protocoltest.Download(bundle))
			require.NoError(t, err)
		},
		func() { require.NoError(t, c.addExplicitDependency(ctx, second, first, "test")) },
		// The recipe is in the entry's class already: no join.
		func() { require.NoError(t, c.TeachContentDigest(ctx, second, label)) },
		func() { require.NoError(t, c.TeachContentDigest(ctx, second, testDigest("content"))) },
		func() {
			report, err := c.Prune(ctx, []CachePrunePolicy{{All: true}})
			require.NoError(t, err)
			require.NotEmpty(t, report.Entries)
		},
		func() { call("stays", "during-last") },
	}
	wrote, yielded := 0, 0
	c.readPieceSize = 1
	c.testReadPieceYielded = func() { yielded++ }
	c.testPersistWalked = func() {
		for _, write := range writes {
			write()
			wrote++
		}
	}
	require.NoError(t, c.persistCurrentState(ctx))
	c.readPieceSize, c.testReadPieceYielded, c.testPersistWalked = 0, nil, nil
	require.Equal(t, len(writes), wrote, "every write ran while the save read")
	require.Greater(t, yielded, entries, "the save read in pieces")
	require.NoError(t, checkPersistFullSave(ctx, c, persistTestFullSave(t, c)))
	require.NoError(t, c.ReleaseSession(ctx, "stays"))
}
