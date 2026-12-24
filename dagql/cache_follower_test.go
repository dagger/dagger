package dagql

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/stretchr/testify/require"
)

// liveGraph is what a cache holds of the store in memory, besides its
// entries' payloads, printed so that two caches' can be compared: the
// classes, the terms, the entries' places in them, and the counts that make
// the collector keep or free each.
type liveGraph struct {
	parents, uses     string
	digestToClass     map[string]eqClassID
	classDigests      map[eqClassID][]string
	classExtras       map[eqClassID]string
	terms             map[egraphTermID]string
	provenance        map[egraphTermID]string
	termsByInput      map[eqClassID][]egraphTermID
	termsByOutput     map[eqClassID][]egraphTermID
	classResults      map[eqClassID][]sharedResultID
	results           map[sharedResultID]string
	edges             map[sharedResultID]persistedEdge
	indexedDigests    map[sharedResultID][]string
	broadlyIndexed    []sharedResultID
	free, ended       []eqClassID
	live              int
	nextTerm          egraphTermID
	writes, restored  uint64
	dependencyEdges   int64
	nextResult        sharedResultID
	storedEntryStates map[uint64]storedPersistenceTestEntry
	// The indexes an entry is found by: the entries posted under each
	// digest, the terms under each term digest, the entries of each term and
	// the terms of each entry, the entry of each recipe, and for each entry
	// the classes it was posted under as restored (members and digests).
	postings        map[string][]sharedResultID
	termDigests     map[string][]egraphTermID
	termResults     map[egraphTermID][]sharedResultID
	resultTerms     map[sharedResultID][]egraphTermID
	recipes         map[string]sharedResultID
	postingGroups   map[sharedResultID][]string
	payloadBytes    int64
	frameBytes      int64
	restoredTaught  []sharedResultID
	nextEgraphTerm  egraphTermID
	callInputCounts map[string]map[sharedResultID]int
	// The observed record each entry holds, as saved, and the entries a lookup
	// by each key finds.
	observed      map[sharedResultID]string
	observedByKey map[string][]sharedResultID
	// The lists of paths the records name, with how many records name each and
	// whether the store may hold it (observedList.captured), and the lists the
	// next save would delete.
	observedLists        map[string]string
	observedListsDropped []string
}

func liveGraphOf(c *Cache) liveGraph {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	g := liveGraph{
		digestToClass:   maps.Clone(c.egraphDigestToClass),
		classDigests:    map[eqClassID][]string{},
		classExtras:     map[eqClassID]string{},
		terms:           map[egraphTermID]string{},
		provenance:      map[egraphTermID]string{},
		termsByInput:    map[eqClassID][]egraphTermID{},
		termsByOutput:   map[eqClassID][]egraphTermID{},
		classResults:    map[eqClassID][]sharedResultID{},
		results:         map[sharedResultID]string{},
		edges:           nonEmpty(maps.Clone(c.persistedEdgesByResult)),
		indexedDigests:  map[sharedResultID][]string{},
		live:            c.liveEqClasses,
		nextTerm:        c.nextEgraphTermID,
		writes:          c.writes,
		restored:        c.restoredWrites,
		dependencyEdges: c.dependencyEdges,
		nextResult:      sharedResultID(c.nextSharedResultID.Load()),
	}
	g.parents = fmt.Sprint(c.egraphParents)
	g.uses = fmt.Sprint(c.egraphUses)
	for id, digests := range c.eqClassToDigests {
		g.classDigests[id] = slices.Sorted(digests.All())
	}
	for id, extras := range c.eqClassExtraDigests {
		g.classExtras[id] = fmt.Sprint(extras)
	}
	for id, term := range c.egraphTerms {
		g.terms[id] = fmt.Sprint(term.selfDigest, term.inputEqIDs, term.termDigest, term.outputEqID)
	}
	for id, provenance := range c.termInputProvenance {
		g.provenance[id] = fmt.Sprintf("%d", provenance)
	}
	for class := range c.inputEqClassToTerms.Keys() {
		g.termsByInput[class] = slices.Sorted(c.inputEqClassToTerms.All(class))
	}
	for class := range c.outputEqClassToTerms.Keys() {
		g.termsByOutput[class] = slices.Sorted(c.outputEqClassToTerms.All(class))
	}
	for class := range c.outputEqClassResults.Keys() {
		g.classResults[class] = slices.Sorted(c.outputEqClassResults.All(class))
	}
	for id, res := range c.resultsByID {
		deps := slices.Clone(res.deps)
		slices.Sort(deps)
		parents := slices.Clone(res.depParents)
		slices.Sort(parents)
		g.results[id] = fmt.Sprint(res.expiresAtUnix, res.replacements, res.createdAtUnixNano, res.lastUsedAtUnixNano,
			res.description, res.recordType, res.changedAt, res.storedRecordBytes, res.incomingOwnershipCount.Load(), deps, parents,
			res.inPool, res.poolRefs, res.requiredSessionResources != nil)
	}
	for id, digests := range c.resultIndexedDigests {
		g.indexedDigests[id] = slices.Sorted(slices.Values(digests))
	}
	g.postings = map[string][]sharedResultID{}
	for dig := range c.egraphResultsByDigest.Digests() {
		g.postings[dig] = slices.Sorted(c.egraphResultsByDigest.Items(dig))
	}
	g.termDigests = map[string][]egraphTermID{}
	for dig := range c.egraphTermsByTermDigest.Keys() {
		g.termDigests[dig] = slices.Sorted(c.egraphTermsByTermDigest.All(dig))
	}
	g.termResults = map[egraphTermID][]sharedResultID{}
	for term := range c.termResults.Keys() {
		g.termResults[term] = slices.Sorted(c.termResults.All(term))
	}
	g.resultTerms = map[sharedResultID][]egraphTermID{}
	for id := range c.resultTerms.Keys() {
		g.resultTerms[id] = slices.Sorted(c.resultTerms.All(id))
	}
	g.recipes = map[string]sharedResultID{}
	for recipe, id := range c.entriesByRecipe {
		g.recipes[string(recipe)] = id
	}
	g.postingGroups = map[sharedResultID][]string{}
	for id, groups := range c.restoredDigestGroups {
		for _, group := range groups {
			g.postingGroups[id] = append(g.postingGroups[id], fmt.Sprint(slices.Sorted(group.members.All()), slices.Sorted(slices.Values(group.digests))))
		}
		slices.Sort(g.postingGroups[id])
	}
	g.payloadBytes, g.frameBytes = c.resultPayloadBytes.Load(), c.resultFrameBytes.Load()
	// The entries that await taught content digests: the list a restore
	// keeps of them (restoredTaught) is the body worker's to take, as soon as
	// a cache that writes opens, but not a follower's.
	for id, res := range c.resultsByID {
		if res.taughtContent.pendingLocked() {
			g.restoredTaught = append(g.restoredTaught, id)
		}
	}
	slices.Sort(g.restoredTaught)
	g.nextEgraphTerm = c.nextEgraphTermID
	g.callInputCounts = map[string]map[sharedResultID]int{}
	for dig, entries := range c.callInputEntries {
		g.callInputCounts[dig] = maps.Clone(entries)
	}
	g.observed = map[sharedResultID]string{}
	for id, entry := range c.observedByResult {
		g.observed[id] = fmt.Sprint(entry.identity, string(entry.encoded))
	}
	g.observedByKey = map[string][]sharedResultID{}
	for key, results := range c.observedByKey {
		for _, res := range results {
			g.observedByKey[string(key)] = append(g.observedByKey[string(key)], res.id)
		}
		slices.Sort(g.observedByKey[string(key)])
	}
	g.observedLists = map[string]string{}
	for name, list := range c.observedLists {
		g.observedLists[string(name)] = fmt.Sprint(list.records, list.captured.Load(), string(list.saved))
	}
	for name := range c.observedListsDropped {
		g.observedListsDropped = append(g.observedListsDropped, string(name))
	}
	slices.Sort(g.observedListsDropped)
	g.broadlyIndexed = slices.Sorted(maps.Keys(c.broadlyIndexedResults))
	g.free = slices.Sorted(slices.Values(c.freeEqClassIDs))
	g.ended = slices.Compact(slices.Sorted(slices.Values(c.endedEqClasses)))
	return g
}

// fullSaveTables is every table a full save of the cache's graph holds: the
// rows of the whole of it, written to a database of its own.
func fullSaveTables(t *testing.T, ctx context.Context, c *Cache) map[string][]string {
	t.Helper()
	snapshot, err := c.snapshotPersistState(ctx)
	require.NoError(t, err)
	full := snapshot.full
	if full == nil && c.persistKept.empty() {
		// A cache that holds nothing of the store has nothing to compare a
		// save with: its save is a full save.
		full = &snapshot
	}
	require.NotNil(t, full, "the test run keeps a full save of each save it reads (testPersistFullSave)")
	db, pdb, err := prepareCacheDBs(ctx, filepath.Join(t.TempDir(), "full.db"), c.blobBacked)
	require.NoError(t, err)
	defer closeCacheDBs(db, pdb)
	require.NoError(t, c.applyPersistStateSnapshot(ctx, db, pdb, full))
	tables := map[string][]string{}
	for _, table := range persistCompareTables {
		rows, err := persistTableRows(ctx, db, table)
		require.NoError(t, err)
		tables[table] = rows
	}
	return tables
}

// compareLiveGraphs requires that two caches hold the same graph: the rows a
// full save of each writes, and what each holds in memory besides.
func compareLiveGraphs(t *testing.T, ctx context.Context, want, got *Cache) {
	t.Helper()
	wantTables, gotTables := fullSaveTables(t, ctx, want), fullSaveTables(t, ctx, got)
	for _, table := range persistCompareTables {
		require.True(t, slices.Equal(wantTables[table], gotTables[table]), "table %s: a full save of each writes %d and %d rows, differing: %s",
			table, len(wantTables[table]), len(gotTables[table]), persistRowsDiff(wantTables[table], gotTables[table]))
	}
	wantGraph, gotGraph := liveGraphOf(want), liveGraphOf(got)
	wantGraph.storedEntryStates = storedPersistenceTestState(want)
	gotGraph.storedEntryStates = storedPersistenceTestState(got)
	require.Equal(t, wantGraph, gotGraph)
}

// followerTestStore makes a store with values and a dependency, saved while a
// follower is attached, and returns the leader and its path.
func followerTestStore(t *testing.T) (ctx context.Context, leader *Cache, path string, detach func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "cloud.db")
	ctx, leader = storedPersistenceTestCloud(t, path)
	t.Cleanup(func() { require.NoError(t, leader.CloseDiscardingPersistence()) })
	var err error
	detach, err = leader.AttachFollower(ctx)
	require.NoError(t, err)
	t.Cleanup(detach)
	followerTestMerge(t, ctx, leader, "follow-root")
	// Numbers allocated and never given to an entry the save names: a restart
	// takes them back from the store, and so does a follower.
	leader.takeResultIDs(7)
	require.NoError(t, leader.Checkpoint(ctx))
	return ctx, leader, path, detach
}

// followerTestMerge stores a value with a dependency, and a stored part, in
// the leader.
func followerTestMerge(t *testing.T, ctx context.Context, leader *Cache, name string) (uint64, uint64) {
	t.Helper()
	actx, a, asrv := transferTestCache(t)
	root := persistedListTestResult(t, actx, a, asrv, name, &transferTestValue{Text: name})
	dep := persistedListTestResult(t, actx, a, asrv, name+"-dep", &transferTestValue{Text: "dep of " + name})
	transferTestDependency(a, actx, root, dep)
	numbers := storedPersistenceTestMerge(t, ctx, leader, exportTestBundle(t, actx, a, root))
	stored, _, err := leader.SetStoredPart(ctx, numbers[0], testLiveOffer(), 0)
	require.NoError(t, err)
	require.True(t, stored)
	otherBundle, _ := mergeTestSource(t, name+"-other", "other")
	return numbers[0], storedPersistenceTestMerge(t, ctx, leader, otherBundle)[0]
}

// restoreOfCopy restores a copy of the saved store at path, as a restart would.
func restoreOfCopy(t *testing.T, ctx context.Context, path string) *Cache {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(to+suffix, data, 0o600))
	}
	restored, err := NewCache(ctx, to, nil, nil, WithBlobStore())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.CloseDiscardingPersistence()) })
	return restored
}

// A follower opened on a store another process writes holds what a restart
// would restore from it, and the number of the save it holds, without
// writing the store.
func TestAFollowerHoldsWhatARestoreOfTheStoreWould(t *testing.T) {
	t.Parallel()
	ctx, leader, path, _ := followerTestStore(t)
	statBefore := storeFilesState(t, path)

	follower, err := OpenFollowerCache(ctx, path, WithBlobStore())
	require.NoError(t, err)
	require.EqualValues(t, 1, follower.FollowedSave(), "the save the store was left by")
	restored := restoreOfCopy(t, ctx, path)
	compareLiveGraphs(t, ctx, restored, follower)
	var highest sharedResultID
	for id := range liveGraphOf(follower).results {
		if id > highest {
			highest = id
		}
	}
	require.Greater(t, liveGraphOf(follower).nextResult, highest+1, "the numbers the leader allocated and no entry holds are not given out again")
	require.Equal(t, statBefore, storeFilesState(t, path), "a follower writes neither the database nor its log")

	// It refuses to save, a close of it saves nothing, and its handle can't write.
	require.ErrorContains(t, follower.Checkpoint(ctx), "copy of a store another process writes")
	require.Error(t, follower.pdb.UpsertMeta(ctx, "probe", "1"), "the database is read-only")
	_, err = follower.AttachFollower(ctx)
	require.Error(t, err)
	require.NoError(t, follower.Close(ctx))
	require.Equal(t, statBefore, storeFilesState(t, path), "a close of a follower writes nothing")

	// The leader goes on.
	followerTestMerge(t, ctx, leader, "after-follower")
	require.NoError(t, leader.Checkpoint(ctx))
}

// storeFilesState is the size and the modification time of the store's files.
func storeFilesState(t *testing.T, path string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range []string{path, path + "-wal"} {
		info, err := os.Stat(name)
		if err != nil {
			out[name] = "absent"
			continue
		}
		out[name] = fmt.Sprint(info.Size(), info.ModTime().UnixNano())
	}
	return out
}

// A follower reads every table as of one save: a save that commits while its
// restore reads the store leaves no mark on its copy, which holds the store as
// of the snapshot its read transaction began with. The log names the later
// save for a catch-up to read.
func TestAFollowerRestoresOneSnapshotOfAStoreThatIsBeingWritten(t *testing.T) {
	t.Parallel()
	ctx, leader, path, _ := followerTestStore(t)
	restored := restoreOfCopy(t, ctx, path)

	var duringErr error
	follower, err := OpenFollowerCache(ctx, path, WithBlobStore(), func(c *Cache) {
		c.testAfterFollowerSnapshot = func() {
			// The leader saves while the follower holds its snapshot: its
			// checkpoint does not wait for the follower's read.
			start := time.Now()
			followerTestMerge(t, ctx, leader, "while-following")
			duringErr = leader.Checkpoint(ctx)
			require.Less(t, time.Since(start), 5*time.Second)
		}
	})
	require.NoError(t, err)
	require.NoError(t, duringErr)
	require.EqualValues(t, 1, follower.FollowedSave(), "the save the snapshot began at")
	compareLiveGraphs(t, ctx, restored, follower)

	rows, err := persistdb.New(leader.sqlDB).SaveLogRows(ctx, follower.FollowedSave())
	require.NoError(t, err)
	require.Contains(t, rows, persistdb.SaveLogRow{Seq: 2, Kind: persistdb.SaveLogSave}, "the log names the save the follower did not read")
	require.NoError(t, follower.Close(ctx))
}

// A follower does not wipe a store it can't read: one of another schema
// version, or one that was never saved.
func TestAFollowerLeavesAStoreItCantReadAlone(t *testing.T) {
	t.Parallel()
	ctx, _, path, _ := followerTestStore(t)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	other := filepath.Join(t.TempDir(), "other.db")
	require.NoError(t, os.WriteFile(other, data, 0o600))
	// The store stays open while the follower tries it, as its writer's does.
	db, err := sql.Open("sqlite", other)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `UPDATE meta SET value = 'another-version' WHERE key = ?`, persistdb.MetaKeySchemaVersion)
	require.NoError(t, err)
	before := storeFilesState(t, other)

	_, err = OpenFollowerCache(ctx, other, WithBlobStore())
	require.ErrorIs(t, err, ErrFollowerStoreMismatch)
	require.Equal(t, before, storeFilesState(t, other), "the store is as it was")
	var results int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM results`).Scan(&results))
	require.Positive(t, results, "the store still holds what it held")

	// A store with the schema and no schema version: nothing was saved.
	empty := filepath.Join(t.TempDir(), "empty.db")
	emptyDB, err := sql.Open("sqlite", empty)
	require.NoError(t, err)
	_, err = emptyDB.ExecContext(ctx, persistdb.Schema)
	require.NoError(t, err)
	require.NoError(t, emptyDB.Close())
	_, err = OpenFollowerCache(ctx, empty, WithBlobStore())
	require.ErrorIs(t, err, ErrFollowerStoreMismatch)

	// A cache with no blob store can't follow.
	_, err = OpenFollowerCache(ctx, path)
	require.ErrorContains(t, err, "no blob store")
}

// nonEmpty is m, or nil if it holds nothing: a map that has never held a key
// and one that has lost them all hold the same.
func nonEmpty[K comparable, V any](m map[K]V) map[K]V {
	if len(m) == 0 {
		return nil
	}
	return m
}
