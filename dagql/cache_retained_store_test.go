package dagql

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// retainedStoreTestCache opens an engine's cache at path with crash recovery
// under token.
func retainedStoreTestCache(t *testing.T, path, token string, opts ...CacheOption) (context.Context, *Cache, *Server) {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, path, nil, nil, append([]CacheOption{WithCrashRecovery(token)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	return srvToContext(ContextWithCache(ctx, cache), srv), cache, srv
}

// killTestCache leaves the cache's stores as a process that died leaves
// them: nothing saved, nothing marked clean, the files closed.
func killTestCache(t *testing.T, c *Cache) {
	t.Helper()
	c.closeOnce.Do(func() {
		c.closeRetainedStore("", false)
		require.NoError(t, closeCacheDBs(c.sqlDB, c.pdb))
		c.sqlDB, c.pdb = nil, nil
	})
}

func retainedStoreTestCall(t *testing.T, ctx context.Context, c *Cache, srv *Server, session, field string, persistable bool, ran *int) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: persistable}, func(context.Context) (AnyResult, error) {
		*ran++
		return NewResultForCall(String(field), frame)
	})
	require.NoError(t, err)
	return res
}

// An engine's store is saved when it stops, so a process that dies leaves
// one as old as its last clean stop, and the next start discards it. The
// results a caller retained are also saved while the engine runs: a start
// after such a death restores those, with what they own, and nothing else. A
// second death before anything is retained again keeps them too. A store
// saved under another token, another boot of the machine, is discarded as
// every unclean store was.
func TestCacheRetainedResultsSurviveADeadProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")

	var ran int
	s := currentEntryTestSession(ctx, c, "source")
	dep := retainedStoreTestCall(t, s, c, srv, "source", "kept-dep", false, &ran)
	kept := retainedStoreTestCall(t, s, c, srv, "source", "kept", false, &ran)
	retainedStoreTestCall(t, s, c, srv, "source", "stored-root", true, &ran)
	retainedStoreTestCall(t, s, c, srv, "source", "session-only", false, &ran)
	require.NoError(t, c.AddExplicitDependency(s, kept, dep, "test"))
	keptID, depID := kept.cacheSharedResult().id, dep.cacheSharedResult().id
	_, err := c.RetainResult(s, kept)
	require.NoError(t, err)
	require.NoError(t, c.saveRetained(ctx))
	killTestCache(t, c)

	restart := func(token string) (context.Context, *Cache, *Server) {
		t.Helper()
		ctx, c, srv := retainedStoreTestCache(t, path, token)
		return currentEntryTestSession(ctx, c, "resumed"), c, srv
	}
	check := func(c *Cache) {
		t.Helper()
		require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
		require.True(t, c.RecoveredRetained())
		c.egraphMu.RLock()
		_, depLive := c.resultsByID[depID]
		edge := c.persistedEdgesByResult[keptID]
		entries := len(c.resultsByID)
		c.egraphMu.RUnlock()
		require.True(t, depLive, "what the retained result owns is restored with it")
		require.True(t, edge.retained, "the restored result is still one a caller retained")
		require.Equal(t, 2, entries, "nothing but the retained result and what it owns is restored")
	}

	s, c, srv = restart("boot-1")
	check(c)
	ran = 0
	hit := retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran, "the retained result is a hit after the process died")
	require.True(t, hit.HitCache())
	retainedStoreTestCall(t, s, c, srv, "resumed", "stored-root", true, &ran)
	require.Equal(t, 1, ran, "a stored root nobody retained is gone with the unclean store")
	require.NoError(t, c.ReleaseSession(s, "resumed"))
	require.NoError(t, c.WaitSessionRelease(s, "resumed"))

	// The start saved what it restored: dying again at once loses nothing.
	killTestCache(t, c)
	s, c, srv = restart("boot-1")
	check(c)
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran)

	// A clean stop saves everything, and the next start is an ordinary one.
	require.NoError(t, c.ReleaseSession(s, "resumed"))
	require.NoError(t, c.WaitSessionRelease(s, "resumed"))
	require.NoError(t, c.Close(ctx))
	s, c, srv = restart("boot-1")
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
	require.False(t, c.RecoveredRetained())
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Zero(t, ran)
	c.egraphMu.RLock()
	require.True(t, c.persistedEdgesByResult[keptID].retained, "a clean restart keeps which roots a caller retained")
	c.egraphMu.RUnlock()

	// The machine restarted since the store was saved: nothing is trusted.
	killTestCache(t, c)
	s, c, srv = restart("boot-2")
	require.Equal(t, CachePersistenceResetUncleanShutdown, c.PersistenceResetReason())
	require.False(t, c.RecoveredRetained())
	ran = 0
	retainedStoreTestCall(t, s, c, srv, "resumed", "kept", false, &ran)
	require.Equal(t, 1, ran, "a store saved in another boot is discarded")
}

// A retained result the engine cannot save while it runs, here one whose
// record a start would refuse, is left out with what only it owns, and costs
// the other retained results nothing. Once its retention goes, so does what
// the store held for it.
func TestCacheRetainedStoreLeavesOutWhatItCannotSave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")
	srv.InstallObject(NewClass(srv, ClassOpts[*savedCheckTestObj]{}))

	var ran int
	s := currentEntryTestSession(ctx, c, "source")
	good := retainedStoreTestCall(t, s, c, srv, "source", "good", false, &ran)
	other := retainedStoreTestCall(t, s, c, srv, "source", "other", false, &ran)
	otherID, err := c.PersistedResultID(other)
	require.NoError(t, err)
	// Its record names a row its entry does not depend on.
	badFrame := &ResultCall{Kind: ResultCallKindField, Field: "bad", Type: NewResultCallType((&savedCheckTestObj{}).Type())}
	bad, err := c.GetOrInitCall(s, "source", srv, &CallRequest{ResultCall: badFrame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(&savedCheckTestObj{Child: otherID}, badFrame)
	})
	require.NoError(t, err)
	for _, res := range []AnyResult{good, other, bad} {
		_, err := c.RetainResult(s, res)
		require.NoError(t, err)
	}
	require.NoError(t, c.saveRetained(ctx))
	saved := func() map[int64]bool {
		t.Helper()
		rows, err := c.retained.pdb.ListMirrorResults(ctx)
		require.NoError(t, err)
		out := map[int64]bool{}
		for _, row := range rows {
			out[row.ID] = true
		}
		return out
	}
	goodID, badID := int64(good.cacheSharedResult().id), int64(bad.cacheSharedResult().id)
	rows := saved()
	require.True(t, rows[goodID])
	require.True(t, rows[int64(otherID)])
	require.False(t, rows[badID], "a record a start would refuse is not in the store a start may restore")

	_, err = c.ReleaseRetention(s, good)
	require.NoError(t, err)
	require.NoError(t, c.saveRetained(ctx))
	rows = saved()
	require.False(t, rows[goodID], "what is no longer retained leaves the store")
	require.True(t, rows[int64(otherID)])
}

// retainedSavesTest follows the saves a cache's retained store makes behind
// the callers that ask for them (runRetainedSaves): each one, once made,
// holds them there until the test lets them go on.
type retainedSavesTest struct {
	c     *Cache
	made  chan [2]time.Time
	goOn  chan struct{}
	ended chan struct{}
	// inNext runs once, in the next save that reads an entry.
	inNext atomic.Pointer[func()]
}

// retainedSavesTestCache opens an engine's cache whose retained store leaves
// window between its saves, with a session to retain results from.
func retainedSavesTestCache(t *testing.T, window time.Duration) (context.Context, *Server, *retainedSavesTest) {
	t.Helper()
	saves := &retainedSavesTest{
		made:  make(chan [2]time.Time),
		goOn:  make(chan struct{}),
		ended: make(chan struct{}),
	}
	ctx, c, srv := retainedStoreTestCache(t, filepath.Join(t.TempDir(), "cache.db"), "boot-1", func(c *Cache) {
		c.testRetainedSaveWindow = window
		c.testRetainedSaved = func(began, ended time.Time) {
			select {
			case saves.made <- [2]time.Time{began, ended}:
			case <-saves.ended:
				return
			}
			select {
			case <-saves.goOn:
			case <-saves.ended:
			}
		}
		c.testPersistRead = func() {
			if in := saves.inNext.Swap(nil); in != nil {
				(*in)()
			}
		}
	})
	saves.c = c
	// Before the cache closes, which waits for its saves to end.
	t.Cleanup(func() { close(saves.ended) })
	return currentEntryTestSession(ctx, c, "source"), srv, saves
}

// resume lets the saves go on from the save that holds them.
func (saves *retainedSavesTest) resume() {
	saves.goOn <- struct{}{}
}

// next waits for the next save: it returns when that one began and ended,
// and holds the saves there.
func (saves *retainedSavesTest) next(t *testing.T) (began, ended time.Time) {
	t.Helper()
	select {
	case save := <-saves.made:
		return save[0], save[1]
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the retained store made no save")
		return began, ended
	}
}

// taken waits until the saves have taken the request made of them.
func (saves *retainedSavesTest) taken(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return len(saves.c.retained.wake) == 0 }, 30*time.Second, time.Millisecond)
}

// retain retains a new result, and returns the number of its row.
func (saves *retainedSavesTest) retain(t *testing.T, ctx context.Context, srv *Server, field string) int64 {
	t.Helper()
	var ran int
	res := retainedStoreTestCall(t, ctx, saves.c, srv, "source", field, false, &ran)
	_, err := saves.c.RetainResult(ctx, res)
	require.NoError(t, err)
	return int64(res.cacheSharedResult().id)
}

// saved reports whether the retained store holds the row numbered id.
func (saves *retainedSavesTest) saved(t *testing.T, ctx context.Context, id int64) bool {
	t.Helper()
	rows, err := saves.c.retained.pdb.ListMirrorResults(ctx)
	require.NoError(t, err)
	for _, row := range rows {
		if row.ID == id {
			return true
		}
	}
	return false
}

// A save of the retained results reads everything they own again, so the
// saves made behind the callers that ask for them leave a window between the
// end of one and the start of the next (retainedSaveWindow). The requests
// made within the window, however many, are answered by one save, made once
// the window has passed, and so is one made while the saves wait for that. A
// request made during a save is answered by the next, which leaves the
// window from that save's end, however long it took.
func TestCacheRetainedSavesLeaveAWindow(t *testing.T) {
	t.Parallel()
	const window = 250 * time.Millisecond
	ctx, srv, saves := retainedSavesTestCache(t, window)
	c := saves.c

	first := saves.retain(t, ctx, srv, "first")
	c.SaveRetained()
	_, ended := saves.next(t)
	require.True(t, saves.saved(t, ctx, first))
	// No save after the first is made sooner than the window after the one
	// before it ended.
	next := func() (time.Time, time.Time) {
		t.Helper()
		began, end := saves.next(t)
		require.GreaterOrEqual(t, began.Sub(ended), window, "a save was made within the window of the one before it")
		ended = end
		return began, end
	}

	// Asked before the saves go on from the first one: within its window.
	second := saves.retain(t, ctx, srv, "second")
	for range 3 {
		c.SaveRetained()
	}
	saves.resume()
	next()
	require.True(t, saves.saved(t, ctx, second))
	require.Empty(t, c.retained.wake, "one save answers every request made before it starts")

	// Asked once the saves have taken a request and wait for the window to
	// pass: the save they wait to make answers it, or the one after that
	// does if this test was held up for the whole of the window.
	saves.resume()
	c.SaveRetained()
	saves.taken(t)
	third := saves.retain(t, ctx, srv, "third")
	asked := time.Now()
	c.SaveRetained()
	for began, _ := next(); began.Before(asked); began, _ = next() {
		saves.resume()
	}
	require.True(t, saves.saved(t, ctx, third), "a request made while the saves wait is answered")

	// Asked during a save that takes as long as the window.
	slow := func() {
		c.SaveRetained()
		time.Sleep(window)
	}
	saves.inNext.Store(&slow)
	c.SaveRetained()
	saves.resume()
	began, end := next()
	require.GreaterOrEqual(t, end.Sub(began), window)
	require.Len(t, c.retained.wake, 1, "a request made during a save is left for the next one")
	saves.resume()
	next()
}

// The window holds up neither the first request, which is answered at once,
// nor a stop: saves that wait for the window to pass end with the cache's
// stop, without making the save they waited to make.
func TestCacheRetainedSavesStopWithinTheWindow(t *testing.T) {
	t.Parallel()
	// Longer than the test may take: nothing here waits for it to pass.
	ctx, srv, saves := retainedSavesTestCache(t, time.Hour)
	c := saves.c

	first := saves.retain(t, ctx, srv, "first")
	c.SaveRetained()
	saves.next(t)
	require.True(t, saves.saved(t, ctx, first))

	saves.resume()
	c.SaveRetained()
	saves.taken(t)
	c.SaveRetained()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.stopRetainedSaves()
	}()
	select {
	case <-stopped:
	case <-saves.made:
		require.FailNow(t, "the stop made the save that waited for the window")
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the stop waited for the window to pass")
	}
}
