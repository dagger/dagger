package dagql

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strconv"
	"testing"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/stretchr/testify/require"
)

// catchUpWorld is a leader that saves its store with a follower attached, and
// the follower that follows it, with the changes a Cloud makes to its entries.
type catchUpWorld struct {
	t        *testing.T
	ctx      context.Context
	leader   *Cache
	follower *Cache
	path     string
	// roots are the entries the leader merged, which its changes act on, and
	// deps the entries they depend on.
	roots []uint64
	deps  []uint64
	names int
	// united counts the content digests that made classes of entries.
	united int
	// engines are the engines whose entries the leader holds.
	engines []CacheID
}

// newCatchUpWorld makes a leader with some entries, saved, and a follower that
// holds that save.
func newCatchUpWorld(t *testing.T) *catchUpWorld {
	t.Helper()
	ctx, leader, path, detach := followerTestStore(t)
	t.Cleanup(detach)
	w := &catchUpWorld{t: t, ctx: ctx, path: path, engines: []CacheID{"cache-a", "cache-h"}}
	w.leads(leader)
	w.follow()
	return w
}

// leads makes c, a writer of the store, the cache the changes are made to.
func (w *catchUpWorld) leads(c *Cache) {
	w.leader = c
}

// follow opens a follower of the store. A follower that has taken the store
// over has become a writer by the time the test ends, and saves at its close.
func (w *catchUpWorld) follow() {
	w.t.Helper()
	follower, err := OpenFollowerCache(w.ctx, w.path, WithBlobStore())
	require.NoError(w.t, err)
	w.t.Cleanup(func() { require.NoError(w.t, follower.Close(context.WithoutCancel(w.ctx))) })
	w.follower = follower
}

// merge brings a new entry with a dependency, and another entry, into the
// leader, with a stored part.
func (w *catchUpWorld) merge() {
	w.t.Helper()
	w.names++
	root, other := followerTestMerge(w.t, w.ctx, w.leader, "catch-up-"+strconv.Itoa(w.names))
	w.roots = append(w.roots, root, other)
	w.leader.egraphMu.RLock()
	for _, dep := range w.leader.resultsByID[sharedResultID(root)].deps {
		w.deps = append(w.deps, uint64(dep))
	}
	w.leader.egraphMu.RUnlock()
}

// storeDep gives the part to an entry that another depends on, which stays.
func (w *catchUpWorld) storeDep(i int) {
	w.t.Helper()
	if len(w.deps) == 0 {
		return
	}
	w.setPart(w.deps[i%len(w.deps)])
}

// setPart gives an entry a stored part. An entry the leader has collected
// takes none, and the change is not the test's.
func (w *catchUpWorld) setPart(number uint64) {
	w.t.Helper()
	_, _, err := w.leader.SetStoredPart(w.ctx, number, testLiveOffer(), 0)
	_ = err
}

// store gives an entry's record a stored part, which changes the record the
// save writes.
func (w *catchUpWorld) store(i int) {
	w.t.Helper()
	w.setPart(w.roots[i%len(w.roots)])
}

// observe gives an entry the record of a run that read a path of a directory
// it had at mount, in place of the one it holds. A record of another mount or
// path is another record, and records of the same path name the same list.
func (w *catchUpWorld) observe(i int, mount string, read string) {
	w.t.Helper()
	w.leader.egraphMu.RLock()
	res := w.leader.resultsByID[sharedResultID(w.roots[i%len(w.roots)])]
	w.leader.egraphMu.RUnlock()
	if res == nil {
		// An entry the leader has collected takes none.
		return
	}
	record := observedTestRecord(read)
	record.Reads[0].Mount = mount
	w.leader.setObserved(w.ctx, res, record)
}

// observedRecordOf is the record c holds of the entry numbered id, as it is
// saved, or "".
func observedRecordOf(c *Cache, id uint64) string {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	if entry := c.observedByResult[sharedResultID(id)]; entry != nil {
		return string(entry.encoded)
	}
	return ""
}

// prune drops the value of an entry, and collects what that leaves no holding.
func (w *catchUpWorld) prune(i int) {
	w.t.Helper()
	w.drop(sharedResultID(w.roots[i%len(w.roots)]))
	w.collect()
}

// drop prunes the entry numbered id.
func (w *catchUpWorld) drop(id sharedResultID) {
	w.t.Helper()
	// Whether the entry had an edge to remove is not the test's concern.
	_, removed, _, err := w.leader.removePrunedEdge(w.ctx, id)
	require.NoError(w.t, err)
	_ = removed
}

// pruneAll prunes every entry the leader holds, and collects what that leaves
// no holding: the store then holds no entry.
func (w *catchUpWorld) pruneAll() {
	w.t.Helper()
	w.leader.egraphMu.RLock()
	ids := slices.Sorted(maps.Keys(w.leader.resultsByID))
	w.leader.egraphMu.RUnlock()
	for _, id := range ids {
		w.drop(id)
	}
	w.collect()
}

// collect releases the engines' holdings, and collects the entries no holding
// keeps.
func (w *catchUpWorld) collect() {
	w.t.Helper()
	var candidates []HolderKey
	for _, engine := range w.engines {
		candidates = append(candidates, w.leader.ReleaseRemoteCache(w.ctx, engine).Candidates...)
	}
	_, _, err := w.leader.CollectRemoteHoldings(w.ctx, candidates, nil)
	require.NoError(w.t, err)
}

// unite makes two entries one class, by a content digest they are both taught.
func (w *catchUpWorld) unite(i, j int) {
	w.t.Helper()
	w.united++
	for _, k := range []int{i, j} {
		w.leader.egraphMu.RLock()
		res := w.leader.resultsByID[sharedResultID(w.roots[k%len(w.roots)])]
		w.leader.egraphMu.RUnlock()
		if res == nil {
			return
		}
		require.NoError(w.t, w.leader.TeachContentDigest(w.ctx, Result[Typed]{shared: res}, testDigest("catch-up-same-"+strconv.Itoa(w.united))))
	}
}

// teach brings a new entry into the leader, from an engine of its own, whose
// frame is given a content digest that a span taught, once the body worker
// has given it.
func (w *catchUpWorld) teach() {
	w.t.Helper()
	w.names++
	engine := CacheID("cache-teach-" + strconv.Itoa(w.names))
	bundle, aNumber := storedContentTestRoot(w.t, "catch-up-taught-"+strconv.Itoa(w.names))
	reply, err := w.leader.MergeValues(w.ctx, engine, bundle)
	require.NoError(w.t, err)
	number := reply.Imported()[0].ResultID
	w.roots = append(w.roots, number)
	w.engines = append(w.engines, engine)
	content := testDigest("catch-up-content-" + strconv.Itoa(w.names))
	_, _, err = w.leader.UpdateRemoteHolding(w.ctx, HolderKey{Cache: engine, Number: aNumber}, RemoteHoldingUpdate{ContentDigest: content})
	require.NoError(w.t, err)
	storedContentTestWait(w.t, w.leader, number, content)
}

// keepCall has an engine of its own report a call that returned an entry, and
// the leader keep the call with the entry. It returns the entry's number.
func (w *catchUpWorld) keepCall(engine CacheID) uint64 {
	w.t.Helper()
	ctx, producer, srv := transferTestCache(w.t)
	frame := callRecordTestFrame("outer")
	inner := persistedListTestResult(w.t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return inner, nil })
	require.NoError(w.t, err)
	reply, err := w.leader.MergeValues(w.ctx, engine, exportTestBundle(w.t, ctx, producer, inner))
	require.NoError(w.t, err)
	w.engines = append(w.engines, engine)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: frame, inner: inner, cloud: w.leader}
	_, err = w.leader.AttachRemoteHolding(w.ctx, HolderKey{Cache: engine, Number: uint64(inner.cacheSharedResult().id)}, test.span(w.t, true, 0))
	require.NoError(w.t, err)
	return reply.Imported()[0].ResultID
}

func (w *catchUpWorld) save() {
	w.t.Helper()
	require.NoError(w.t, w.leader.Checkpoint(w.ctx))
}

// catchUp has the follower catch up, and requires that it holds what a restore
// of a copy of the store holds, and the number of the leader's last save.
func (w *catchUpWorld) catchUp() {
	w.t.Helper()
	require.NoError(w.t, w.follower.CatchUpFollower(w.ctx))
	seq, ok, err := w.follower.pdb.SelectMetaValue(w.ctx, persistdb.MetaKeySaveSeq)
	require.NoError(w.t, err)
	require.True(w.t, ok)
	require.Equal(w.t, seq, strconv.FormatInt(w.follower.FollowedSave(), 10), "the number of the last save it caught up to")
	compareLiveGraphs(w.t, w.ctx, restoreOfCopy(w.t, w.ctx, w.path), w.follower)
	w.follower.egraphMu.RLock()
	pending := w.follower.changesPendingLocked()
	w.follower.egraphMu.RUnlock()
	require.False(w.t, pending, "a catch-up leaves no change for a reader to be handed")
}

// A follower that catches up holds what a restore of the store as of the save
// it has caught up to would hold, after each kind of change a Cloud makes
// to what it keeps: entries that come, a record that changes, entries that
// go, and entries that become one class.
func TestAFollowerCatchesUpToWhatTheLeaderSaved(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)

	w.merge()
	w.save()
	w.catchUp()

	// An entry that others depend on, written, keeps its dependents.
	w.storeDep(0)
	w.save()
	w.catchUp()

	w.teach()
	w.save()
	w.catchUp()

	// An entry's record comes with it, and stays with it when a save writes
	// the entry for another reason.
	w.observe(0, "/src", "go.mod")
	w.save()
	w.catchUp()

	w.store(0)
	w.save()
	w.catchUp()

	// A record that changes, and the record of another entry.
	w.observe(0, "/src", "go.sum")
	w.observe(1, "/other", "go.sum")
	w.save()
	w.catchUp()

	w.unite(0, 2)
	w.save()
	w.catchUp()

	// An entry that goes takes its record with it.
	w.prune(1)
	w.save()
	w.catchUp()

	w.merge()
	w.prune(0)
	w.save()
	w.catchUp()
}

// A follower that catches up to a save that wrote an entry holds the record
// the store holds of it, and none for an entry the store no longer holds: the
// save that rewrote the entry does not take its record, and an entry that is
// gone leaves none.
func TestAFollowerKeepsTheRecordsOfTheEntriesASaveWrote(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.observe(0, "/src", "go.mod")
	w.observe(1, "/other", "go.sum")
	w.save()
	w.catchUp()
	first, second := w.roots[0], w.roots[1]
	record := observedRecordOf(w.leader, first)
	require.NotEmpty(t, record, "the leader holds the record it was given")
	require.Equal(t, record, observedRecordOf(w.follower, first))
	require.Equal(t, observedRecordOf(w.leader, second), observedRecordOf(w.follower, second))

	// The save writes the entry for another reason than its record.
	w.store(0)
	w.save()
	w.catchUp()
	require.Equal(t, record, observedRecordOf(w.follower, first), "the entry the save rewrote has its record")

	// The record changes.
	w.observe(0, "/src", "go.sum")
	w.save()
	w.catchUp()
	changed := observedRecordOf(w.leader, first)
	require.NotEqual(t, record, changed)
	require.Equal(t, changed, observedRecordOf(w.follower, first), "the record the store holds now")

	// The entry goes with its record.
	w.prune(1)
	w.save()
	w.catchUp()
	require.Empty(t, observedRecordOf(w.leader, second))
	require.Empty(t, observedRecordOf(w.follower, second), "the record of an entry the store lost")
}

// pendingObservedLists are the lists c's next save would delete.
func pendingObservedLists(c *Cache) []string {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var names []string
	for name := range c.observedListsDropped {
		names = append(names, string(name))
	}
	slices.Sort(names)
	return names
}

// A follower that catches up to a save that deleted an observed list holds
// no drop of it: the store has deleted the list, the copy mirrors the store, and
// a follower makes no save to drain a drop.
func TestAFollowerHoldsNoDropOfAnObservedListTheStoreDeleted(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.observe(0, "/src", "go.mod")
	w.save()
	w.catchUp()

	// The record that named the list is replaced by one that names another,
	// and the save deletes the list.
	w.observe(0, "/src", "go.sum")
	w.save()
	require.NoError(t, w.follower.CatchUpFollower(w.ctx))
	require.Empty(t, pendingObservedLists(w.follower), "the list the store deleted")
	require.Empty(t, pendingObservedLists(w.leader), "the leader's save drained its own")

	// The entry that held the other list goes too.
	w.prune(0)
	w.save()
	require.NoError(t, w.follower.CatchUpFollower(w.ctx))
	require.Empty(t, pendingObservedLists(w.follower), "the list of an entry the store lost")
}

// A follower that caught up to a save that deleted an observed list takes the
// store over with no list to delete, because the store has deleted it already:
// its first save writes no unit and deletes none (requireNothingToSave).
func TestAFollowerThatTakesOverHasNoObservedListToDelete(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.observe(0, "/src", "go.mod")
	w.save()
	w.catchUp()

	// A save replaces the record that named the list, and deletes the list. The
	// follower catches up without the comparison catchUp makes, which fails on
	// the drop itself.
	w.observe(0, "/src", "go.sum")
	w.save()
	require.NoError(t, w.follower.CatchUpFollower(w.ctx))
	w.takeOverAsIs()
}

// A list that a record names again once it has gone is held as a restore of the
// store holds it, whether it comes back in a later catch-up or within the one
// that sees it go.
func TestAFollowerCatchesUpToAnObservedListThatComesBack(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.observe(0, "/src", "go.mod")
	w.save()
	w.catchUp()

	// The list goes, and an entry of another mount names it again later.
	w.observe(0, "/src", "go.sum")
	w.save()
	w.catchUp()
	require.Empty(t, pendingObservedLists(w.follower))
	w.observe(1, "/other", "go.mod")
	w.save()
	w.catchUp()
	require.Empty(t, pendingObservedLists(w.follower))

	// The list goes and comes back between two saves a follower reads at once.
	w.observe(1, "/other", "main.go")
	w.save()
	w.observe(1, "/other", "go.mod")
	w.save()
	w.catchUp()
	require.Empty(t, pendingObservedLists(w.follower))

	w.takeOver()
}

// A follower that is several saves behind applies each unit as the last save
// left it: an entry the first of them wrote and the third deleted, and an
// entry that one wrote and the next changed.
func TestAFollowerCatchesUpThroughSeveralSaves(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)

	w.merge()
	w.save()
	w.store(1)
	w.save()
	w.unite(0, 1)
	w.merge()
	w.save()
	w.prune(0)
	w.prune(3)
	w.save()
	w.catchUp()
}

// A follower with no save to catch up to holds what it held.
func TestAFollowerWithNoSaveToCatchUpToHoldsWhatItHeld(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.catchUp()
	w.catchUp()
	require.EqualValues(t, 1, w.follower.FollowedSave())
}

// The save a leader's close makes is the last one a follower reads.
func TestAFollowerCatchesUpToTheSaveALeadersCloseMakes(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.store(0)
	require.NoError(t, w.leader.Close(w.ctx))
	w.catchUp()
}

// A follower that has not read a save that wrote no log can't catch up: it
// would miss what that save wrote.
func TestAFollowerCantCatchUpToASaveThatLeftNoLog(t *testing.T) {
	t.Parallel()
	ctx, leader, path, detach := followerTestStore(t)
	follower, err := OpenFollowerCache(ctx, path, WithBlobStore())
	require.NoError(t, err)
	defer follower.Close(ctx)

	// The leader's follower goes, a save is made with none attached, and
	// another follower attaches.
	detach()
	followerTestMerge(t, ctx, leader, "unlogged")
	require.NoError(t, leader.Checkpoint(ctx))
	again, err := leader.AttachFollower(ctx)
	require.NoError(t, err)
	defer again()
	followerTestMerge(t, ctx, leader, "logged")
	require.NoError(t, leader.Checkpoint(ctx))

	require.ErrorIs(t, follower.CatchUpFollower(ctx), ErrFollowerLogGap)
}

// Whatever a Cloud does to its entries, in whatever order, and however many
// saves a follower is behind, it holds what a restore of the store holds when
// it has caught up. Each case is a sequence of changes, saves and catch-ups
// drawn from its number.
func TestAFollowerThatCatchesUpHoldsWhatARestoreWould(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= 6; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			w := newCatchUpWorld(t)
			w.merge()
			w.save()
			for step := 0; step < 14; step++ {
				switch n := rng.Intn(12); {
				case n < 3:
					w.merge()
				case n < 4:
					w.store(rng.Intn(1 << 10))
				case n < 5:
					w.storeDep(rng.Intn(1 << 10))
				case n < 6:
					w.unite(rng.Intn(1<<10), rng.Intn(1<<10))
				case n < 8:
					w.prune(rng.Intn(1 << 10))
				case n < 10:
					w.observe(rng.Intn(1<<10), []string{"/src", "/other"}[rng.Intn(2)], []string{"go.mod", "go.sum", "main.go"}[rng.Intn(3)])
				default:
					w.teach()
				}
				if rng.Intn(3) != 0 {
					w.save()
				}
				if rng.Intn(4) == 0 {
					w.save()
					w.catchUp()
				}
			}
			w.save()
			w.catchUp()

			// The leader ends, and the follower takes the store over and goes
			// on from there.
			w.takeOver()
			w.merge()
			w.prune(rng.Intn(1 << 10))
			w.save()
			w.catchUp()
		})
	}
}

// A follower catches up to a call the Cloud keeps with an entry that the call
// returned, as the leader adds it, and to the loss of it with its entry.
func TestAFollowerCatchesUpToTheCallsTheCloudKeeps(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.save()
	w.catchUp()

	called := w.keepCall("cache-call")
	w.roots = append(w.roots, called)
	w.save()
	w.catchUp()
	for _, c := range []*Cache{w.leader, w.follower} {
		entry := storedBundleTestEntry(c, called)
		require.NotNil(t, entry)
		c.egraphMu.RLock()
		require.NotEmpty(t, entry.keptCallsLocked(), "each keeps the call")
		c.egraphMu.RUnlock()
	}

	// The entry goes, with its call.
	w.prune(len(w.roots) - 1)
	w.save()
	w.catchUp()
}

// A store emptied of every entry has no write count a restore takes back, and
// a follower that catches up to it holds none either: no position, as a
// restore of it holds, until the store holds entries again.
func TestAFollowerCatchesUpToAStoreThatLostEveryEntry(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	w.merge()
	w.store(0)
	w.save()
	w.catchUp()
	require.NotZero(t, w.follower.RestoredPosition(), "the store the follower opened on has a write count")

	w.pruneAll()
	w.save()
	w.catchUp()
	restored := restoreOfCopy(t, w.ctx, w.path)
	require.Empty(t, restored.resultsByID, "no entry is left")
	require.True(t, w.follower.persistKept.empty(), "it keeps nothing of what the store held")
	require.Zero(t, w.follower.BundlePosition())
	require.Zero(t, w.follower.RestoredPosition())
	require.Equal(t, restored.RestoredPosition(), w.follower.RestoredPosition())

	w.merge()
	w.store(0)
	w.save()
	w.catchUp()
	require.NotZero(t, w.follower.RestoredPosition(), "and again once it holds entries")
	require.Equal(t, restoreOfCopy(t, w.ctx, w.path).RestoredPosition(), w.follower.RestoredPosition())
}

// The session resources an entry requires reach every entry that depends on
// it, however the entries that changed are ordered: P depends on M and X, and
// M on L, and L comes to require a resource. P is taken before M, and again
// once M requires it.
func TestRequiredSessionResourcesReachEveryDependentInAnyOrder(t *testing.T) {
	t.Parallel()
	handle := cacheTestVolatileSessionResourceHandle("catch-up-order")
	for _, lowLeaf := range []bool{false, true} {
		t.Run(fmt.Sprint("leaf below sibling: ", lowLeaf), func(t *testing.T) {
			t.Parallel()
			l, x := sharedResultID(1), sharedResultID(2)
			if !lowLeaf {
				l, x = x, l
			}
			const m, p = sharedResultID(3), sharedResultID(4)
			c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
			for _, id := range []sharedResultID{l, x, m, p} {
				c.resultsByID[id] = &sharedResult{id: id}
			}
			depend := func(parent, dep sharedResultID) {
				c.resultsByID[parent].deps.add(dep)
				c.resultsByID[dep].depParents.add(parent)
			}
			depend(p, m)
			depend(m, l)
			depend(p, x)
			c.resultsByID[l].sessionResourceHandle = handle
			_, err := c.recomputeRequiredSessionResourcesLocked(c.resultsByID[l])
			require.NoError(t, err)

			require.NoError(t, c.recomputeRequiredByDependentsLocked(map[sharedResultID]struct{}{l: {}, x: {}}))
			require.NoError(t, cacheRequiredSessionResourcesError(c))
			for _, id := range []sharedResultID{l, m, p} {
				require.True(t, c.resultsByID[id].requiredSessionResources.Contains(handle), "entry %d requires the resource", id)
			}
			require.Nil(t, c.resultsByID[x].requiredSessionResources)
		})
	}
}
