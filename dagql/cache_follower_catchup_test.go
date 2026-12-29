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
	"github.com/opencontainers/go-digest"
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
	// reader indexes read records in the leader, and now is the time of the
	// last of them.
	reader *readPersistTest
	now    int64
	plans  []*ReadPlan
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
	w.reader = &readPersistTest{t: w.t, ctx: w.ctx, c: c}
	w.plans = []*ReadPlan{
		w.reader.plan(
			readFileStep(ReadStepRef{Kind: ReadRefSlot}, "notes/a.md", readRecipeArg("recipe")),
			readFileStep(ReadStepRef{Kind: ReadRefStep, Index: 0}, "notes/b.md"),
		),
		w.reader.plan(readLockStep),
	}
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

// read indexes a record of what a function read, for an entry, of one of two
// plans: those of a plan that a base has share its use, which the record
// touches.
func (w *catchUpWorld) read(i, n int) {
	w.t.Helper()
	w.leader.egraphMu.RLock()
	target := w.leader.resultsByID[sharedResultID(w.roots[i%len(w.roots)])]
	w.leader.egraphMu.RUnlock()
	if target == nil {
		return
	}
	w.now++
	if n%2 == 0 {
		w.leader.egraphMu.Lock()
		_, _, err := w.leader.indexReadRecordLocked(ReadRecord{
			BaseSelfDigest:   testDigest("fn-files"),
			Plan:             w.plans[0],
			NonRevInputEqIDs: w.reader.classesLocked([]string{"input-" + strconv.Itoa(n%3)}),
			AnswerEqIDs:      w.reader.classesLocked([]string{"answer-a", "answer-" + strconv.Itoa(n%5)}),
			OwnCall:          n%4 == 0,
		}, target, w.now)
		w.leader.egraphMu.Unlock()
		require.NoError(w.t, err)
		return
	}
	w.leader.egraphMu.Lock()
	_, _, err := w.leader.indexReadRecordLocked(ReadRecord{
		BaseSelfDigest: testDigest("fn-lock"),
		Plan:           w.plans[1],
		AnswerEqIDs:    w.reader.classesLocked([]string{"lock-" + strconv.Itoa(n%3)}),
	}, target, w.now)
	w.leader.egraphMu.Unlock()
	require.NoError(w.t, err)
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

	w.read(0, 0)
	w.read(1, 1)
	w.save()
	w.catchUp()

	w.read(0, 2)
	w.save()
	w.catchUp()

	// A plan used again by a record it has: the base's use of it is all that
	// changes.
	w.read(0, 0)
	w.save()
	w.catchUp()

	// An entry that others depend on, written, keeps its dependents.
	w.storeDep(0)
	w.save()
	w.catchUp()

	w.teach()
	w.save()
	w.catchUp()

	w.store(0)
	w.save()
	w.catchUp()

	w.unite(0, 2)
	w.save()
	w.catchUp()

	w.prune(1)
	w.save()
	w.catchUp()

	w.merge()
	w.prune(0)
	w.save()
	w.catchUp()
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
					w.read(rng.Intn(1<<10), rng.Intn(1<<10))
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

// A follower catches up to the read records the Cloud keeps for an entry and
// for a call that returned another entry, as the leader adds them, and to the
// loss of them with their entry.
func TestAFollowerCatchesUpToTheCallsAndReadRecordsTheCloudKeeps(t *testing.T) {
	t.Parallel()
	w := newCatchUpWorld(t)
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	number := keptReadsTestMerge(t, w.ctx, w.leader, bundle)
	w.roots = append(w.roots, number)
	w.save()
	w.catchUp()
	require.Len(t, keptReadsTestState(t, w.follower)[fmt.Sprint(number)], 2, "the follower keeps the records the entry came with")

	// A call that returned another entry, with a record of its own.
	calledNumber := w.keepCall("cache-call")
	called := storedBundleTestEntry(w.leader, calledNumber)
	foreign := bundle.Values[0].Reads[0]
	foreign.Answers = [][]string{{readTransferAnswer("the call's")}}
	var request digest.Digest
	w.leader.egraphMu.Lock()
	for dig, call := range called.keptCallsLocked() {
		request = dig
		require.True(t, w.leader.keepReadLocked(called, call, keptReadsTestPrepared(t, w.leader, foreign)))
	}
	w.leader.egraphMu.Unlock()
	require.NotEmpty(t, request)
	w.roots = append(w.roots, calledNumber)
	w.save()
	w.catchUp()
	require.Equal(t, keptReadsTestState(t, w.leader), keptReadsTestState(t, w.follower), "and those of the call")
	require.Len(t, keptReadsTestState(t, w.follower)[fmt.Sprintf("%d/%s", calledNumber, request)], 1)

	// One more record of the first entry.
	more := bundle.Values[0].Reads[0]
	more.Answers = [][]string{{readTransferAnswer("one more")}}
	w.leader.egraphMu.Lock()
	require.True(t, w.leader.keepReadLocked(storedBundleTestEntryLocked(w.leader, number), nil, keptReadsTestPrepared(t, w.leader, more)))
	w.leader.egraphMu.Unlock()
	w.save()
	w.catchUp()
	require.Equal(t, keptReadsTestState(t, w.leader), keptReadsTestState(t, w.follower))
	require.Len(t, keptReadsTestState(t, w.follower)[fmt.Sprint(number)], 3)

	// The first entry goes, with its records.
	w.prune(len(w.roots) - 2)
	w.save()
	w.catchUp()
	require.NotContains(t, keptReadsTestState(t, w.follower), fmt.Sprint(number))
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
