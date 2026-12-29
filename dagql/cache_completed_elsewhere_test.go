package dagql

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// completedTestParts are the parts of a record that an engine made before the operation of
// its value ran: the metadata, which lists the parts, and one without its bytes.
var completedTestParts = []transferTestPart{{Part: "metadata", State: "metadata"}, {Part: "snapshot", State: "pending", Kind: "directory"}}

// completedTestStore is a store that has an engine's record of field, made before the
// operation of its value ran, and the store's number of its entry.
func completedTestStore(t *testing.T, field string) (*testStore, uint64) {
	t.Helper()
	ctx, engine, srv := transferTestCache(t)
	res := persistedListTestResult(t, ctx, engine, srv, field, &transferTestValue{Text: field, Operation: "pending", Parts: completedTestParts})
	store := newTestStore(t)
	store.merge(uploadTestBundle(t, ctx, engine, res))
	return store, store.numberOf(engine, res)
}

// completedTestMerge merges bundle, the store's, on engine, and returns the engine's number
// of the store's entry.
func completedTestMerge(t *testing.T, ctx context.Context, engine *Cache, bundle ValueBundle, number uint64) uint64 {
	t.Helper()
	reply, err := engine.MergeValues(ctx, cloudCacheID, bundle)
	require.NoError(t, err)
	return firstUseTestEntry(t, bundle, reply, number)
}

func completedTestLoad(t *testing.T, ctx context.Context, engine *Cache, srv *Server, id uint64) AnyResult {
	t.Helper()
	res, err := engine.LoadResultByResultID(ctx, "completed-reader", srv, id)
	require.NoError(t, err)
	return res
}

// completedTestFlag is the mark of the engine's entry, whose value it doesn't load.
func completedTestFlag(engine *Cache, id uint64) bool {
	return entryForTest(engine, id).loadPayloadState().completedElsewhere
}

// An engine says beside a record that its operation hadn't completed as the record was made,
// if the record lists every part that the operation makes. One whose metadata is pending
// may not: the metadata is what lists them.
func TestARecordSaysThatItsOperationIsPending(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		operation string
		parts     []transferTestPart
		pending   bool
	}{
		"pending":                {"pending", completedTestParts, true},
		"completed":              {"evaluated", completedTestParts, false},
		"none":                   {"", completedTestParts, false},
		"with pending metadata":  {"pending", []transferTestPart{{Part: "snapshot", State: "pending"}, {Part: "metadata", State: "pending"}}, false},
		"with nothing but bytes": {"pending", []transferTestPart{{Part: "snapshot", State: "pending"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, engine, srv := transferTestCache(t)
			res := persistedListTestResult(t, ctx, engine, srv, "completed-says", &transferTestValue{Text: "says", Operation: tc.operation, Parts: tc.parts})
			bundle := uploadTestBundle(t, ctx, engine, res)
			require.Len(t, bundle.Rows, 1)
			require.Equal(t, tc.pending, bundle.Rows[0].Parts.OperationPending)
			require.False(t, bundle.Rows[0].Completed)
		})
	}
}

// An engine takes it from the Cloud that the operation of a record has completed since the
// record was made: with the record, or later onto the record or the value that it has,
// while calls read that. A sync then has nothing to do. The same record merged again without
// the mark says nothing.
func TestAnEngineTakesThatAnOperationHasCompleted(t *testing.T) {
	t.Parallel()
	t.Run("with the record", func(t *testing.T) {
		t.Parallel()
		store, number := completedTestStore(t, "completed-new")
		store.complete(number)
		ctx, engine, srv := transferTestCache(t)
		id := completedTestMerge(t, ctx, engine, store.bundle(number), number)
		require.True(t, CompletedElsewhere(completedTestLoad(t, ctx, engine, srv, id)))
	})
	for name, decoded := range map[string]bool{"onto a record that nothing has used": false, "onto a decoded value": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, number := completedTestStore(t, "completed-kept")
			ctx, engine, srv := transferTestCache(t)
			id := completedTestMerge(t, ctx, engine, store.bundle(number), number)
			var held AnyResult
			if decoded {
				held = completedTestLoad(t, ctx, engine, srv, id)
				require.False(t, CompletedElsewhere(held))
			}
			// Its entry has changed at the store, so the engine takes the row again.
			store.changed(store.entry(number))
			require.Equal(t, id, completedTestMerge(t, ctx, engine, store.bundle(number), number))
			require.False(t, completedTestFlag(engine, id), "a second copy of the pending record says nothing")

			store.complete(number)
			var readers sync.WaitGroup
			for range 4 {
				readers.Go(func() {
					for range 20 {
						res, err := engine.LoadResultByResultID(ctx, "completed-reader", srv, id)
						if err != nil {
							t.Error(err)
							return
						}
						CompletedElsewhere(res)
					}
				})
			}
			require.Equal(t, id, completedTestMerge(t, ctx, engine, store.bundle(number), number))
			readers.Wait()
			require.True(t, CompletedElsewhere(completedTestLoad(t, ctx, engine, srv, id)))
			if held != nil {
				require.True(t, CompletedElsewhere(held), "the value that calls hold already is of the entry")
			}
			require.NoError(t, engine.Sync(ctx, completedTestLoad(t, ctx, engine, srv, id)))
		})
	}
}

// A completion that is merged while the first use of the record prepares it is kept, and so
// is the preparation: the record's reference names the engine's entry.
func TestACompletionMergedDuringAFirstUseIsKept(t *testing.T) {
	t.Parallel()
	actx, a, asrv := transferTestCache(t)
	dep := persistedListTestResult(t, actx, a, asrv, "completed-first-use-dep", &transferTestValue{Text: "dep"})
	root := persistedListTestResult(t, actx, a, asrv, "completed-first-use", &transferTestValue{
		Text: "root", Operation: "pending", Parts: completedTestParts, Child: uint64(dep.cacheSharedResult().id),
	})
	transferTestDependency(a, actx, root, dep)
	store := newTestStore(t)
	store.merge(uploadTestBundle(t, actx, a, root))
	number, depNumber := store.numberOf(a, root), store.numberOf(a, dep)

	ctx, engine, srv := transferTestCache(t)
	first := store.bundle(number)
	id := completedTestMerge(t, ctx, engine, first, number)
	depID := completedTestMerge(t, ctx, engine, first, depNumber)
	store.complete(number)
	completed := store.bundle(number)
	var once sync.Once
	engine.testFirstUseInstall = func(res *sharedResult) {
		if uint64(res.id) == id {
			once.Do(func() {
				if _, err := engine.MergeValues(ctx, cloudCacheID, completed); err != nil {
					t.Error(err)
				}
			})
		}
	}
	loaded := completedTestLoad(t, ctx, engine, srv, id)
	require.True(t, CompletedElsewhere(loaded))
	value, ok := UnwrapAs[*transferTestValue](loaded)
	require.True(t, ok)
	require.Equal(t, depID, value.Child)
	require.False(t, loaded.cacheSharedResult().holdsUnpreparedPayload())
}

// What an engine is told of a record's operation is of the value that came with it. It says
// nothing of a value that the engine computed itself, or that hasn't expired while the record
// has, and it goes when another value takes the entry.
func TestACompletionIsOfOneValue(t *testing.T) {
	t.Parallel()
	t.Run("not of one computed here", func(t *testing.T) {
		t.Parallel()
		store, number := completedTestStore(t, "completed-local")
		store.complete(number)
		ctx, engine, srv := transferTestCache(t)
		local := persistedListTestResult(t, ctx, engine, srv, "completed-local", &transferTestValue{Text: "local", Operation: "pending", Parts: completedTestParts})
		id := completedTestMerge(t, ctx, engine, store.bundle(number), number)
		require.Equal(t, uint64(local.cacheSharedResult().id), id)
		require.False(t, completedTestFlag(engine, id))
		require.False(t, CompletedElsewhere(local))
	})
	t.Run("not of one that outlives the record", func(t *testing.T) {
		t.Parallel()
		actx, a, asrv := transferTestCache(t)
		dep := persistedListTestResult(t, actx, a, asrv, "completed-expired-dep", &transferTestValue{Text: "dep", Operation: "pending", Parts: completedTestParts})
		root := persistedListTestResult(t, actx, a, asrv, "completed-expired", &transferTestValue{Text: "root"})
		transferTestDependency(a, actx, root, dep)
		store := newTestStore(t)
		store.merge(uploadTestBundle(t, actx, a, root))
		number, depNumber := store.numberOf(a, root), store.numberOf(a, dep)

		ctx, engine, srv := transferTestCache(t)
		id := completedTestMerge(t, ctx, engine, store.bundle(number), depNumber)
		store.complete(depNumber)
		expired := store.bundle(number)
		firstUseTestValue(t, expired, depNumber).ExpiresAtUnix = time.Now().Add(-time.Hour).Unix()
		require.Equal(t, id, completedTestMerge(t, ctx, engine, expired, depNumber))
		require.False(t, CompletedElsewhere(completedTestLoad(t, ctx, engine, srv, id)), "the expired record can be of an older run")
	})
	t.Run("not of the next one on its entry", func(t *testing.T) {
		t.Parallel()
		store, number := completedTestStore(t, "completed-replaced")
		store.complete(number)
		ctx, engine, _ := transferTestCache(t)
		id := completedTestMerge(t, ctx, engine, store.bundle(number), number)
		require.True(t, completedTestFlag(engine, id))
		mergeTestExpire(engine, entryForTest(engine, id))

		next := store.entry(number)
		next.replacements, next.completed = next.replacements+1, false
		store.changed(next)
		require.Equal(t, id, completedTestMerge(t, ctx, engine, store.bundle(number), number), "it replaces the expired value in place")
		require.False(t, completedTestFlag(engine, id))
	})
}

// An engine that restarts knows still that the operation of a record has completed, whether
// something had used the record or not, and also when it learned it of a record that it had
// saved before. What it sends of the entry is the record as it came.
func TestACompletionIsSaved(t *testing.T) {
	t.Parallel()
	for name, used := range map[string]bool{"of a record that nothing has used": false, "of a decoded value": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cache.db")
			open := func() (context.Context, *Cache, *Server) {
				ctx, engine, srv := persistedListTestCache(t, path)
				srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
				require.Equal(t, CachePersistenceResetNone, engine.PersistenceResetReason())
				return ctx, engine, srv
			}
			store, number := completedTestStore(t, "completed-saved")
			ctx, engine, srv := open()
			id := completedTestMerge(t, ctx, engine, store.bundle(number), number)
			if used {
				completedTestLoad(t, ctx, engine, srv, id)
			}
			require.NoError(t, engine.Close(ctx))

			ctx, engine, srv = open()
			require.False(t, completedTestFlag(engine, id))
			store.complete(number)
			require.Equal(t, id, completedTestMerge(t, ctx, engine, store.bundle(number), number))
			require.True(t, completedTestFlag(engine, id))
			if used {
				completedTestLoad(t, ctx, engine, srv, id)
			}
			require.NoError(t, engine.Close(ctx))

			ctx, engine, srv = open()
			loaded := completedTestLoad(t, ctx, engine, srv, id)
			require.True(t, CompletedElsewhere(loaded))
			sent := uploadTestBundle(t, ctx, engine, loaded)
			require.Len(t, sent.Rows, 1)
			require.True(t, sent.Rows[0].Parts.OperationPending)
			require.False(t, sent.Rows[0].Completed)
			record, err := json.Marshal(sent.Rows[0].Record)
			require.NoError(t, err)
			require.NotContains(t, string(record), "completedElsewhere")
		})
	}
}

// completedTestSynced has e sync res, which has nothing left to complete. That takes no file.
func completedTestSynced(t *testing.T, e *runsTest, res AnyResult) {
	t.Helper()
	require.True(t, CompletedElsewhere(res))
	require.NoError(t, e.c.Sync(e.ctx, res))
	value, ok := UnwrapAs[*adoptTestValue](res)
	require.True(t, ok)
	require.NotEmpty(t, value.pending())
}

// An entry that takes another engine's run has nothing left to complete, whether this engine
// made the entry or merged it from a record that was made before the run. So a sync of it
// takes no file, also after a restart, and a read takes the run's. While the store lacks a
// file of the run, there is no run to take.
func TestAnEntryThatTakesARunHasCompleted(t *testing.T) {
	t.Parallel()
	for name, merged := range map[string]bool{"made here": false, "merged before the run": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}
			a, b, store := newRunsTest(t, "a", files), newRunsTest(t, "b", files), newTestStore(t)
			step := func(e *runsTest) AnyResult { return e.sel(e.sel(nil, "source"), "step") }
			ran := step(a)
			if merged {
				a.upload(store, ran)
				b.merge(store, store.all()...)
			}
			taken := step(b)
			require.False(t, CompletedElsewhere(taken))

			run := a.file(a.ctx, ran)
			store.mergeFrom(CacheID(a.c.ReportedIdentity().ID), uploadTestBundle(t, a.ctx, a.c, ran))
			b.merge(store, store.all()...)
			require.False(t, CompletedElsewhere(taken), "the store lacks the run's file")

			a.upload(store, ran)
			b.merge(store, store.all()...)
			completedTestSynced(t, b, taken)
			id := b.id(taken)
			b.restart("test-session")
			taken = step(b)
			require.Equal(t, id, b.id(taken))
			completedTestSynced(t, b, taken)
			require.Equal(t, run, b.file(b.ctx, taken))
			require.Zero(t, b.steps.runs.Load())
		})
	}
}

// A store names a run on a record that was made before the step ran, if the entry of the engine
// that sent the record took the run since. It says then that the operation has completed. An
// engine that gets the record holds the run, and has nothing left to complete.
func TestARunNamedOnAnOlderRecordHasCompleted(t *testing.T) {
	t.Parallel()
	files := &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}
	a, b, c, store := newRunsTest(t, "a", files), newRunsTest(t, "b", files), newRunsTest(t, "c", files), newTestStore(t)
	step := func(e *runsTest) AnyResult { return e.sel(e.sel(nil, "source"), "step") }
	early, ran := step(c), step(a)
	c.upload(store, early)
	file, run, number := a.file(a.ctx, ran), a.ownRun(ran), store.numberOf(c.c, early)
	entry := store.entry(number)
	require.Nil(t, entry.run)
	entry.run, entry.v, entry.completed = &run, run.Value(), true
	store.setPart(number, files.offer(file))

	b.merge(store, number)
	landed := step(b)
	require.Equal(t, entryRan, landingTestEntry(t, b.c, b.id(landed)).state)
	completedTestSynced(t, b, landed)
	require.Equal(t, file, b.file(b.ctx, landed))
	require.Zero(t, b.steps.runs.Load())
}
