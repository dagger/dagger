package dagql

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/stretchr/testify/require"
)

// storeTables are the rows the store at c's database holds.
func storeTables(t *testing.T, ctx context.Context, c *Cache) map[string][]string {
	t.Helper()
	tables := map[string][]string{}
	for _, table := range persistCompareTables {
		rows, err := persistTableRows(ctx, c.sqlDB, table)
		require.NoError(t, err)
		tables[table] = rows
	}
	return tables
}

// requireNothingToSave requires that a save of c would write no unit and
// delete none: c holds what its store holds.
func requireNothingToSave(t *testing.T, ctx context.Context, c *Cache) {
	t.Helper()
	snapshot, err := c.snapshotPersistState(ctx)
	require.NoError(t, err)
	var entries []int64
	for i := range snapshot.results {
		// The entries the save log names (writeSaveLog).
		if result := &snapshot.results[i]; result.recordWritten || result.write&^persistWriteRecord != 0 {
			entries = append(entries, int64(result.resultID))
		}
	}
	require.Empty(t, entries, "entries a save would write")
	require.Empty(t, snapshot.terms, "terms")
	require.Empty(t, snapshot.classes, "classes")
	require.Empty(t, snapshot.readTerms, "read terms")
	require.Empty(t, snapshot.readPlans, "read plans")
	require.Empty(t, snapshot.readSlots, "read plan slots")
	require.Empty(t, snapshot.goneResults, "entries a save would delete")
	require.Empty(t, snapshot.goneTerms, "terms a save would delete")
	require.Empty(t, snapshot.goneClasses, "classes a save would delete")
	require.Empty(t, snapshot.goneReadTerms, "read terms a save would delete")
	require.Empty(t, snapshot.goneReadPlans, "read plans a save would delete")
	require.Empty(t, snapshot.goneReadSlots, "read plan slots a save would delete")
}

// storedMeta is the value the store at c's database holds under key.
func storedMeta(t *testing.T, ctx context.Context, c *Cache, key string) string {
	t.Helper()
	val, found, err := c.pdb.SelectMetaValue(ctx, key)
	require.NoError(t, err)
	require.True(t, found, key)
	return val
}

// takeOver has the follower catch up to the leader's final save, the leader
// end with no more saves, and the follower take the store over, and requires
// that the follower then holds what the store holds, with nothing to save, and
// writes the store as the next generation of its identity. The cache that took
// over then leads, with a follower of its own.
func (w *catchUpWorld) takeOver() {
	w.t.Helper()
	w.save()
	w.catchUp()
	w.takeOverAsIs()
}

// takeOverAsIs is takeOver for a follower as it is: it does not save, or
// catch up, first.
func (w *catchUpWorld) takeOverAsIs() {
	w.t.Helper()
	identity := w.leader.Identity()
	require.NoError(w.t, w.leader.CloseDiscardingPersistence())
	before := storeTables(w.t, w.ctx, w.follower)
	seq := w.follower.FollowedSave()

	taker := w.follower
	require.NoError(w.t, taker.TakeOver(w.ctx))

	require.Equal(w.t, CacheIdentity{ID: identity.ID, Generation: identity.Generation + 1}, taker.Identity(), "the next generation of the store's identity")
	require.True(w.t, taker.OpenedExisting())
	require.Equal(w.t, strconv.FormatUint(identity.Generation+1, 10), storedMeta(w.t, w.ctx, taker, persistdb.MetaKeyGeneration))
	require.Positive(w.t, taker.BootRestoredResults(), "it counts what it holds as a restart counts what it restored")
	requireNothingToSave(w.t, w.ctx, taker)
	require.NoError(w.t, taker.Checkpoint(w.ctx))
	require.Zero(w.t, taker.PersistedWritten(), "its first save writes no entry")
	require.Equal(w.t, before, storeTables(w.t, w.ctx, taker), "and leaves the store's rows as they were")
	require.Equal(w.t, strconv.FormatInt(seq+1, 10), storedMeta(w.t, w.ctx, taker, persistdb.MetaKeySaveSeq), "the next save number")
	compareLiveGraphs(w.t, w.ctx, restoreOfCopy(w.t, w.ctx, w.path), taker)

	w.leads(taker)
	detach, err := taker.AttachFollower(w.ctx)
	require.NoError(w.t, err)
	w.t.Cleanup(detach)
	w.follow()
}

// A follower that takes its store over saves nothing it has caught up to, and
// goes on as the store's writer: its changes are saved, a follower of its own
// follows them, and takes the store over in turn.
func TestAFollowerThatTakesOverIsTheStoresWriter(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)

	w.merge()
	w.read(0, 0)
	w.read(1, 1)
	w.store(0)
	w.unite(0, 2)
	w.teach()
	w.save()
	w.catchUp()
	w.takeOver()

	// Its own changes, of every kind, are saved and followed.
	w.merge()
	w.store(1)
	w.read(0, 2)
	w.prune(0)
	w.teach()
	w.save()
	w.catchUp()
	w.merge()
	w.save()
	w.catchUp()

	// And the follower of that writer does the same.
	w.takeOver()
	w.unite(1, 3)
	w.merge()
	w.save()
	w.catchUp()
}

// A follower of a store that no save has changed since it opened takes it
// over as it is.
func TestAFollowerThatNeverCaughtUpTakesTheStoreOver(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.takeOverAsIs()
	w.merge()
	w.save()
	w.catchUp()
}

// A follower takes the store over only as of the last save: a save the copy
// does not hold is a change that the copy's next save would write over. The
// store is left as it was, and the cache is still a follower that can catch up
// and try again.
func TestAFollowerThatIsBehindDoesNotTakeTheStoreOver(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.save()
	w.catchUp()

	w.store(0)
	w.save()
	generation := storedMeta(t, w.ctx, w.follower, persistdb.MetaKeyGeneration)
	require.NoError(t, w.leader.CloseDiscardingPersistence())
	err := w.follower.TakeOver(w.ctx)
	require.ErrorIs(t, err, ErrFollowerLogGap)

	require.Error(t, w.follower.Checkpoint(w.ctx), "it is still a copy that saves nothing")
	require.Equal(t, generation, storedMeta(t, w.ctx, w.follower, persistdb.MetaKeyGeneration), "the store is not marked as taken")
	require.Zero(t, w.follower.Identity().Generation)

	// Caught up, it takes the store over.
	w.catchUp()
	require.NoError(t, w.follower.TakeOver(w.ctx))
	requireNothingToSave(t, w.ctx, w.follower)
	require.NoError(t, w.follower.Checkpoint(w.ctx))
}

// A cache that is not a follower has nothing to take over.
func TestOnlyAFollowerTakesAStoreOver(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	require.ErrorContains(t, w.leader.TakeOver(w.ctx), "not a follower")
	require.NoError(t, w.follower.TakeOver(w.ctx))
	require.ErrorContains(t, w.follower.TakeOver(w.ctx), "not a follower")
}

// An entry whose taught content digest the body worker had not yet given when
// the last save was made is given it by the cache that takes the store over,
// as by a restart.
func TestAFollowerThatTakesOverGivesTheContentDigestsASaveHadNotGiven(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	blocked, release, _ := storedContentTestHold(t, w.leader)

	// The leader's body worker is busy with the first entry, and holds the
	// second's digest back: the save names it taught and not given.
	first, firstNumber := storedContentTestRoot(t, "pending-first")
	_, err := w.leader.MergeValues(w.ctx, "cache-pending-first", first)
	require.NoError(t, err)
	_, _, err = w.leader.UpdateRemoteHolding(w.ctx, HolderKey{Cache: "cache-pending-first", Number: firstNumber}, RemoteHoldingUpdate{ContentDigest: testDigest("pending-first-content")})
	require.NoError(t, err)
	<-blocked
	second, secondNumber := storedContentTestRoot(t, "pending-second")
	secondReply, err := w.leader.MergeValues(w.ctx, "cache-pending-second", second)
	require.NoError(t, err)
	content := testDigest("pending-second-content")
	_, _, err = w.leader.UpdateRemoteHolding(w.ctx, HolderKey{Cache: "cache-pending-second", Number: secondNumber}, RemoteHoldingUpdate{ContentDigest: content})
	require.NoError(t, err)
	number := secondReply.Imported()[0].ResultID
	w.engines = append(w.engines, "cache-pending-first", "cache-pending-second")

	// A restore of the store gives the digest as it starts, so the follower's
	// copy is not compared with one until the digest is given.
	w.save()
	require.NoError(t, w.follower.CatchUpFollower(w.ctx))
	require.Contains(t, liveGraphOf(w.follower).restoredTaught, sharedResultID(number), "the follower holds the entry's digest as one it is yet to give")
	release()
	require.NoError(t, w.leader.CloseDiscardingPersistence())

	// The body worker the takeover starts gives the digest, and records that it
	// has, before the save below reads the entry.
	done := make(chan struct{})
	var once sync.Once
	w.follower.testTaughtContent = func(int) { once.Do(func() { close(done) }) }
	require.NoError(t, w.follower.TakeOver(w.ctx))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the taken-over cache's body worker never gave the digest")
	}
	storedContentTestWait(t, w.follower, number, content)
	require.NoError(t, w.follower.Checkpoint(w.ctx))

	// The save recorded the digest as given: a restore of the store gives
	// nothing, and holds the frame as the taker does.
	// It is read from the store, as a restore would find it: a restore starts
	// a body worker, which gives a digest the save left.
	taught, err := w.follower.pdb.ListMirrorResultTaughtFor(w.ctx, []int64{int64(number)})
	require.NoError(t, err)
	require.Len(t, taught, 1)
	require.Equal(t, content.String(), taught[0].Digest)
	require.True(t, taught[0].Given, "the store holds the digest as given")
}

// A follower that has been closed takes nothing over and catches up to
// nothing: the store is as it was.
func TestAClosedFollowerDoesNotTakeTheStoreOver(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	generation := storedMeta(t, w.ctx, w.leader, persistdb.MetaKeyGeneration)
	require.NoError(t, w.follower.CloseDiscardingPersistence())

	require.ErrorIs(t, w.follower.TakeOver(w.ctx), ErrCacheClosed)
	require.ErrorIs(t, w.follower.CatchUpFollower(w.ctx), ErrCacheClosed)
	require.Equal(t, generation, storedMeta(t, w.ctx, w.leader, persistdb.MetaKeyGeneration), "the store is not marked as taken")
	require.Error(t, w.follower.Checkpoint(w.ctx))
}
