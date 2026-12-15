package dagql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	"golang.org/x/sync/errgroup"
)

// ErrFollowerLogGap says a follower can't catch up to the store: the save log
// does not name every save after the one its copy holds, or the store's last
// save is before it. The writer's log was deleted, because it has no follower
// attached or another process has been the writer since, and the copy can no
// longer be brought in step. A copy that can't catch up is discarded, and a
// new one is opened.
var ErrFollowerLogGap = errors.New("follower: the store's save log does not reach the save the copy holds")

// followedUnits are the units the saves a follower catches up with wrote or
// deleted, each as its last save left it: true for a unit the store no
// longer holds.
type followedUnits struct {
	results, terms, classes, readTerms map[int64]bool
	readPlans, readSlots               map[string]bool
}

// followedUnitsOf reads the units the rows of the saves after from, up to
// to, name. The rows are in the order of their saves, so that a unit a later
// save names is as that save left it. They must name each save from from+1 to
// to once: a save names itself even when it wrote and deleted no unit.
func followedUnitsOf(rows []persistdb.SaveLogRow, from, to int64) (*followedUnits, error) {
	u := &followedUnits{
		results: map[int64]bool{}, terms: map[int64]bool{}, classes: map[int64]bool{}, readTerms: map[int64]bool{},
		readPlans: map[string]bool{}, readSlots: map[string]bool{},
	}
	var saves int64
	for _, row := range rows {
		switch row.Kind {
		case persistdb.SaveLogSave:
			saves++
		case persistdb.SaveLogResult:
			u.results[row.ID] = row.Gone
		case persistdb.SaveLogTerm:
			u.terms[row.ID] = row.Gone
		case persistdb.SaveLogClass:
			u.classes[row.ID] = row.Gone
		case persistdb.SaveLogReadTerm:
			u.readTerms[row.ID] = row.Gone
		case persistdb.SaveLogReadPlan:
			u.readPlans[row.Key] = row.Gone
		case persistdb.SaveLogReadSlot:
			u.readSlots[row.Key] = row.Gone
		default:
			return nil, fmt.Errorf("the save log names a kind of unit, %d, this cache does not know", row.Kind)
		}
	}
	if saves != to-from {
		return nil, fmt.Errorf("%w: it names %d of the %d saves after save %d", ErrFollowerLogGap, saves, to-from, from)
	}
	return u, nil
}

// writtenUnits are the numbers of the units of kind that were written, sorted.
func writtenUnits(kind map[int64]bool) []int64 {
	var ids []int64
	for id, gone := range kind {
		if !gone {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// followedRows are the rows of the units a catch-up installs, read from the
// store in one transaction, as the save it ends at left them.
type followedRows struct {
	results        []importedResultRow
	classes        []persistdb.MirrorEqClass
	classDigests   []persistdb.MirrorEqClassDigest
	terms          []persistdb.MirrorTerm
	termInputs     []persistdb.MirrorTermInput
	outputClasses  []persistdb.MirrorResultOutputEqClass
	edges          []persistdb.MirrorPersistedEdge
	calls          []persistdb.MirrorResultCall
	reads          []persistdb.MirrorResultRead
	taught         []persistdb.MirrorResultTaught
	deps           []persistdb.MirrorResultDep
	snapshots      []persistdb.MirrorResultSnapshotLink
	readTerms      []persistdb.MirrorReadTerm
	readTermInputs []persistdb.MirrorReadTermInput
	readPlans      []persistdb.MirrorReadPlan
	readSlots      []persistdb.MirrorReadPlanSlot
	// plans are the plans the rows' plan rows make again, by digest.
	plans map[string]*ReadPlan
	// maxTermID and maxReadTermID are the highest numbers the store's terms
	// and read terms have, and empty says the store holds no entry, class or
	// term, which a restore reads nothing from.
	maxTermID, maxReadTermID int64
	empty                    bool
	// bundleWrites is the write count the store holds, if it holds one.
	bundleWrites    uint64
	hasBundleWrites bool
	// maxResultNumber is the highest number of the entries read.
	maxResultNumber sharedResultID
}

// readFollowedRows reads, through q, the rows of the units that were written,
// and what the catch-up sets from the store as a whole.
func (c *Cache) readFollowedRows(ctx context.Context, q *persistdb.Queries, units *followedUnits) (*followedRows, error) {
	rows := &followedRows{}
	resultIDs := writtenUnits(units.results)
	lists, listCtx := errgroup.WithContext(ctx)
	listImportedResultRows(lists, listCtx, &rows.results, c.storedLayers, c.persistSeed, func(ctx context.Context, fn func(persistdb.MirrorResult) error) error {
		return q.EachMirrorResultFor(ctx, resultIDs, fn)
	})
	if err := lists.Wait(); err != nil {
		return nil, err
	}
	if len(rows.results) != len(resultIDs) {
		return nil, fmt.Errorf("the save log names %d entries written, and the store holds %d of them", len(resultIDs), len(rows.results))
	}
	for i := range rows.results {
		id := sharedResultID(rows.results[i].ID)
		if id > rows.maxResultNumber {
			rows.maxResultNumber = id
		}
	}

	var err error
	read := func(what string, run func() error) {
		if err == nil {
			if rerr := run(); rerr != nil {
				err = fmt.Errorf("read %s of the units the save log names: %w", what, rerr)
			}
		}
	}
	classIDs, termIDs, readTermIDs := writtenUnits(units.classes), writtenUnits(units.terms), writtenUnits(units.readTerms)
	read("classes", func() (err error) { rows.classes, err = q.ListMirrorEqClassesFor(ctx, classIDs); return })
	read("class digests", func() (err error) { rows.classDigests, err = q.ListMirrorEqClassDigestsFor(ctx, classIDs); return })
	read("terms", func() (err error) { rows.terms, err = q.ListMirrorTermsFor(ctx, termIDs); return })
	read("term inputs", func() (err error) { rows.termInputs, err = q.ListMirrorTermInputsFor(ctx, termIDs); return })
	read("output classes", func() (err error) {
		rows.outputClasses, err = q.ListMirrorResultOutputEqClassesFor(ctx, resultIDs)
		return
	})
	read("retention edges", func() (err error) { rows.edges, err = q.ListMirrorPersistedEdgesFor(ctx, resultIDs); return })
	read("kept calls", func() (err error) { rows.calls, err = q.ListMirrorResultCallsFor(ctx, resultIDs); return })
	read("kept reads", func() (err error) { rows.reads, err = q.ListMirrorResultReadsFor(ctx, resultIDs); return })
	read("taught digests", func() (err error) { rows.taught, err = q.ListMirrorResultTaughtFor(ctx, resultIDs); return })
	read("dependencies", func() (err error) { rows.deps, err = q.ListMirrorResultDepsFor(ctx, resultIDs); return })
	read("snapshot links", func() (err error) { rows.snapshots, err = q.ListMirrorResultSnapshotLinksFor(ctx, resultIDs); return })
	read("read terms", func() (err error) { rows.readTerms, err = q.ListMirrorReadTermsFor(ctx, readTermIDs); return })
	read("read term inputs", func() (err error) { rows.readTermInputs, err = q.ListMirrorReadTermInputsFor(ctx, readTermIDs); return })
	if err != nil {
		return nil, err
	}
	if len(rows.classes) != len(classIDs) || len(rows.terms) != len(termIDs) || len(rows.readTerms) != len(readTermIDs) {
		return nil, fmt.Errorf("the save log names %d classes, %d terms and %d read terms written, and the store holds %d, %d and %d of them",
			len(classIDs), len(termIDs), len(readTermIDs), len(rows.classes), len(rows.terms), len(rows.readTerms))
	}

	// The plans the records read by, and each base's uses of them.
	plans, bases := map[string]struct{}{}, map[string]struct{}{}
	for key, gone := range units.readPlans {
		if !gone {
			plans[key] = struct{}{}
		}
	}
	for key, gone := range units.readSlots {
		if base, _, ok := persistdb.SplitSaveLogSlotKey(key); ok && !gone {
			bases[base] = struct{}{}
		}
	}
	for _, row := range rows.readTerms {
		plans[row.PlanDigest] = struct{}{}
		bases[row.BaseSelfDigest] = struct{}{}
	}
	for _, row := range rows.reads {
		plans[row.PlanDigest] = struct{}{}
	}
	read("read plans", func() (err error) {
		rows.readPlans, err = q.ListMirrorReadPlansFor(ctx, slices.Sorted(maps.Keys(plans)))
		return
	})
	read("read plan uses", func() (err error) {
		rows.readSlots, err = q.ListMirrorReadPlanSlotsFor(ctx, slices.Sorted(maps.Keys(bases)))
		return
	})
	rows.plans = c.decodeReadPlans(rows.readPlans)
	read("the highest term number", func() (err error) { rows.maxTermID, err = q.MaxMirrorTermID(ctx); return })
	read("the highest read term number", func() (err error) { rows.maxReadTermID, err = q.MaxMirrorReadTermID(ctx); return })
	read("whether the store is empty", func() (err error) { rows.empty, err = q.MirrorStoreEmpty(ctx); return })
	read("the write count", func() error {
		val, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeyBundleWrites)
		if err != nil || !found {
			return err
		}
		if rows.bundleWrites, err = strconv.ParseUint(val, 10, 64); err != nil {
			slog.Warn("dagql persistence: the saved write count can't be read; the follower keeps the one it has", "value", val, "err", err)
			return nil
		}
		rows.hasBundleWrites = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// CatchUpFollower brings a follower's copy up to the store's last save: it reads
// the save log for the saves after the one the copy holds (FollowedSave),
// and then the rows of the units they wrote, in one read transaction, which
// it ends before it changes the copy, and installs them in place of what the
// copy held of them, so that the copy holds what a restore of the store as of
// that save would. It does the work of the writer that the restore does
// not: nothing is saved, and the store is not written.
//
// A copy that can't be caught up is not left to be used: an error leaves it
// in a state between two saves, and the follower is discarded (Close) and
// opened again.
func (c *Cache) CatchUpFollower(ctx context.Context) error {
	if !c.follower {
		return errors.New("catch up: the cache is not a follower")
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return fmt.Errorf("catch up: %w", err)
	}
	defer op.finish(false)
	units, rows, to, err := c.readFollowedUnits(ctx)
	if err != nil || units == nil {
		return err
	}
	indexed, finalOffers, err := c.applyFollowedUnits(ctx, units, rows)
	if err != nil {
		return err
	}
	// The rest of what a restore does once the graph is in place, for the
	// entries it installed.
	if err := c.indexRestoredEntries(indexed); err != nil {
		return err
	}
	if err := c.holdRestoredFramesCompressed(); err != nil {
		return err
	}
	if err := c.settleRestoredOffers(ctx, finalOffers); err != nil {
		return err
	}
	c.persistKept = c.followedKept(units, rows)
	c.followedSeq.Store(to)
	// What indexing the entries marked is not a change for any reader either:
	// the follower serves none, and a restore leaves none.
	c.egraphMu.Lock()
	c.clearChangesLocked()
	c.egraphMu.Unlock()
	return nil
}

// readFollowedUnits reads, in one transaction, the units the saves after the
// copy's name, and their rows. It returns no units when the store has had no
// save since.
func (c *Cache) readFollowedUnits(ctx context.Context) (*followedUnits, *followedRows, int64, error) {
	tx, err := c.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("begin the follower's read transaction: %w", err)
	}
	defer tx.Rollback()
	q := persistdb.New(tx)
	to, err := storedSaveSeq(ctx, q)
	if err != nil {
		return nil, nil, 0, err
	}
	from := c.FollowedSave()
	switch {
	case to == from:
		return nil, nil, to, nil
	case to < from:
		return nil, nil, to, fmt.Errorf("%w: the store's last save is %d, and the copy holds %d", ErrFollowerLogGap, to, from)
	}
	logged, err := q.SaveLogRows(ctx, from)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read the save log: %w", err)
	}
	units, err := followedUnitsOf(logged, from, to)
	if err != nil {
		return nil, nil, 0, err
	}
	if err := c.raiseNextResultIDFromStore(ctx, q); err != nil {
		return nil, nil, 0, err
	}
	rows, err := c.readFollowedRows(ctx, q, units)
	if err != nil {
		return nil, nil, 0, err
	}
	return units, rows, to, nil
}

// applyFollowedUnits puts the units into the copy: the entries, terms, classes
// and read records the saves deleted leave it, the ones they wrote leave it and
// come back as the rows say, and what the store holds as a whole (counters,
// pool) is taken again, all in one hold of the graph lock. It returns the
// entries a restore indexes by their recipe once the lock is released, and
// the offers it settles.
//
//nolint:gocyclo // one pass over the kinds of unit a save names; split by kind it would hide the order they must be applied in
func (c *Cache) applyFollowedUnits(ctx context.Context, units *followedUnits, rows *followedRows) (indexed map[sharedResultID]struct{}, finalOffers []restoredFinalOffer, _ error) {
	importRunID := c.nextImportRunID()
	plans := rows.plans
	indexed = map[sharedResultID]struct{}{}
	installed := make(map[sharedResultID]struct{}, len(rows.results))
	for i := range rows.results {
		installed[sharedResultID(rows.results[i].ID)] = struct{}{}
	}

	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	c.initEgraphLocked()
	if c.restoredDigestGroups == nil {
		c.restoredDigestGroups = map[sharedResultID][]*importedPostingGroup{}
	}

	// What leaves: the entries the saves deleted, and those they wrote, which
	// come back as their rows say. A written entry that dependents keep
	// keeps them.
	var leaving []*sharedResult
	leavingIDs := map[sharedResultID]struct{}{}
	for id := range units.results {
		if res := c.resultsByID[sharedResultID(id)]; res != nil {
			leaving = append(leaving, res)
			leavingIDs[res.id] = struct{}{}
		}
	}
	slices.SortFunc(leaving, compareSharedResults)
	dependents := map[sharedResultID][]sharedResultID{}
	for _, res := range leaving {
		if units.results[int64(res.id)] {
			continue
		}
		for _, parentID := range res.depParents {
			if _, leaves := leavingIDs[parentID]; !leaves {
				dependents[res.id] = append(dependents[res.id], parentID)
			}
		}
	}

	// The digests' postings of every class an entry leaves or joins, and of
	// every class the saves wrote, are taken back, and posted again once the
	// classes' entries and digests are in place.
	dirty := map[eqClassID]struct{}{}
	dirtyClass := func(id eqClassID) {
		if root := c.findEqClassLocked(id); root != 0 {
			dirty[root] = struct{}{}
		}
	}
	for _, res := range leaving {
		for class := range c.resultOutputEqClasses.All(res.id) {
			dirtyClass(class)
		}
	}
	for id := range units.classes {
		dirtyClass(eqClassID(id))
	}
	for _, row := range rows.outputClasses {
		dirtyClass(eqClassID(row.EqClassID))
	}
	for class := range dirty {
		c.forgetClassPostingsLocked(class)
	}

	for id := range units.readTerms {
		if term := c.reads.terms[readTermID(id)]; term != nil {
			c.removeReadTermLocked(term)
		}
	}
	gone := map[*sharedResult]struct{}{}
	for _, res := range leaving {
		if err := c.uninstallFollowerResultLocked(ctx, res, !units.results[int64(res.id)]); err != nil {
			return nil, nil, err
		}
		gone[res] = struct{}{}
	}
	c.restoredTaught = slices.DeleteFunc(c.restoredTaught, func(res *sharedResult) bool { _, leaves := gone[res]; return leaves })
	for id := range units.terms {
		if term := c.egraphTerms[egraphTermID(id)]; term != nil {
			c.removeTermLocked(ctx, term, c.findEqClassLocked(term.outputEqID))
		}
	}
	for id, deleted := range units.classes {
		if err := c.takeBackFollowedClassLocked(eqClassID(id), deleted); err != nil {
			return nil, nil, err
		}
	}

	// What comes: the written classes, then the entries and the rest of the
	// rows, in the order the restore installs them.
	if err := c.installEqClassesLocked(rows.classes, rows.classDigests); err != nil {
		return nil, nil, err
	}
	for _, row := range rows.classDigests {
		c.forgetCallTermsLocked(row.Digest)
	}
	for i := range rows.results {
		row := &rows.results[i]
		id := sharedResultID(row.ID)
		if id == 0 {
			return nil, nil, fmt.Errorf("import result: zero ID")
		}
		if row.Indexed {
			indexed[id] = struct{}{}
		}
		if _, err := c.installResultLocked(ctx, importRunID, row); err != nil {
			return nil, nil, err
		}
	}
	for _, row := range rows.calls {
		if err := c.installResultCallLocked(row); err != nil {
			return nil, nil, err
		}
	}
	if restored, dropped := c.restoreKeptReadsLocked(rows.reads, rows.readPlans, plans); restored+dropped > 0 {
		slog.Debug("dagql persistence: restored read records of the Cloud", "restored", restored, "dropped", dropped)
	}
	for _, row := range rows.taught {
		if err := c.installResultTaughtLocked(row); err != nil {
			return nil, nil, err
		}
	}
	for _, row := range rows.edges {
		if err := c.installPersistedEdgeLocked(ctx, row); err != nil {
			return nil, nil, err
		}
	}
	if _, err := c.installTermsLocked(ctx, importRunID, rows.terms, rows.termInputs); err != nil {
		return nil, nil, err
	}
	for _, row := range rows.outputClasses {
		if err := c.installResultOutputEqClassLocked(row); err != nil {
			return nil, nil, err
		}
	}
	if restored, dropped := c.restoreReadIndexLocked(plans, rows.readSlots, rows.readTerms, rows.readTermInputs); restored+dropped > 0 {
		slog.Debug("dagql persistence: restored the read index", "records", restored, "left out", dropped)
	}
	c.followReadSlotUsesLocked(units, rows)
	for _, row := range rows.deps {
		if err := c.installResultDepLocked(ctx, importRunID, row); err != nil {
			return nil, nil, err
		}
	}
	for _, row := range rows.snapshots {
		if err := c.installResultSnapshotLinkLocked(ctx, importRunID, row); err != nil {
			return nil, nil, err
		}
	}
	// The dependents that stay with an entry that came back depend on it as
	// they did, and own it.
	for id, parentIDs := range dependents {
		res := c.resultsByID[id]
		if res == nil {
			return nil, nil, fmt.Errorf("the entry %d the save log names written is not in the store", id)
		}
		for _, parentID := range parentIDs {
			c.rememberDependencyEdgeLocked(c.resultsByID[parentID], res)
			c.incrementIncomingOwnershipLocked(ctx, res)
		}
	}

	var err error
	if finalOffers, err = c.finishRestoredResultsLocked(ctx, installed); err != nil {
		return nil, nil, err
	}
	if err := c.recomputeRequiredByDependentsLocked(installed); err != nil {
		return nil, nil, err
	}
	for id := range units.classes {
		dirtyClass(eqClassID(id))
	}
	for class := range dirty {
		if members := c.outputEqClassResults.Clone(class); members.Size() > 0 {
			c.restoreClassPostingsLocked(class, members)
		}
	}

	// What the store holds as a whole.
	c.raiseNextResultID(rows.maxResultNumber + 1)
	c.nextEgraphTermID = egraphTermID(rows.maxTermID) + 1
	c.reads.nextTermID = readTermID(rows.maxReadTermID)
	switch {
	case rows.empty:
		// A restore of a store with no entry, class or term returns before it
		// reads the write count: the cache counts from none.
		c.writes, c.restoredWrites = 0, 0
	case rows.hasBundleWrites:
		c.writes, c.restoredWrites = rows.bundleWrites, rows.bundleWrites
	}
	c.settleFollowedClassesLocked()
	c.maybeResetEgraphLocked()
	c.poolRecountLocked()
	// The marks of the units' changes name classes that are gone now, which no
	// check of a collection that comes before the catch-up ends may find.
	c.clearChangesLocked()
	return indexed, finalOffers, nil
}

// uninstallFollowerResultLocked takes res out of the graph as a restore put it
// in, for an entry the store no longer holds, or holds in another state, and
// then installs again (replaced). The terms stay: the save log names those the
// store lost, and the term of an entry that a restore of the store installs
// is its own. The read records whose target res is stay with an entry that
// is replaced. Requires egraphMu for writing.
func (c *Cache) uninstallFollowerResultLocked(ctx context.Context, res *sharedResult, replaced bool) error {
	var rerr error
	for _, offer := range res.partOffersLocked() {
		_, err := c.retirePartOfferLocked(ctx, res, offer.held.Address)
		rerr = errors.Join(rerr, err)
	}
	c.unindexRecipesLocked(res)
	if !replaced {
		c.removeReadTermsOfResultLocked(res.id)
	}
	c.detachResultFromEgraphLocked(ctx, res)
	depIDs := slices.Clone(res.deps)
	res.deps = nil
	c.dependencyEdges -= int64(len(res.depParents))
	res.depParents = nil
	for _, depID := range depIDs {
		c.forgetDependencyEdgeLocked(res.id, depID)
		if dep := c.resultsByID[depID]; dep != nil {
			c.traceDependencyRemoved(ctx, res.id, depID, "follower_replaced")
			_, err := c.decrementIncomingOwnershipLocked(ctx, dep, nil)
			rerr = errors.Join(rerr, err)
		}
	}
	if _, found := c.persistedEdgesByResult[res.id]; found {
		deleteCounted(c.persistedEdgesByResult, res.id, &c.graphSlack.persistedEdgesByResult)
	}
	return rerr
}

// takeBackFollowedClassLocked takes the class numbered id out of the graph when
// the store no longer holds it (deleted), or takes back its digests, which
// the rows of the class the store holds replace. Its terms and entries are
// gone by now. Requires egraphMu for writing.
func (c *Cache) takeBackFollowedClassLocked(id eqClassID, deleted bool) error {
	if int(id) >= len(c.egraphParents) || c.egraphParents[id] == 0 {
		return nil
	}
	if !deleted {
		for dig := range c.eqClassToDigests[id].All() {
			if c.egraphDigestToClass[dig] == id {
				deleteCounted(c.egraphDigestToClass, dig, &c.graphSlack.egraphDigestToClass)
			}
			c.forgetCallTermsLocked(dig)
		}
		deleteCounted(c.eqClassToDigests, id, &c.graphSlack.eqClassToDigests)
		delete(c.eqClassExtraDigests, id)
		c.noteSavedClassLocked(id)
		return nil
	}
	if uses := c.egraphUses[id]; uses != 0 {
		return fmt.Errorf("the store no longer holds class %d, which %d terms and entries of the copy still use", id, uses)
	}
	c.freeEqClassLocked(id)
	return nil
}

// followReadSlotUsesLocked sets each held plan's last use to the one the store
// holds, for the uses the saves wrote. Requires egraphMu for writing.
func (c *Cache) followReadSlotUsesLocked(units *followedUnits, rows *followedRows) {
	want := map[persistReadSlotKey]int64{}
	for _, row := range rows.readSlots {
		key := persistReadSlotKey{base: row.BaseSelfDigest, plan: row.PlanDigest}
		if gone, named := units.readSlots[persistdb.SaveLogSlotKey(key.base, key.plan)]; named && !gone {
			want[key] = row.LastUsedAtUnixNano
		}
	}
	if len(want) == 0 {
		return
	}
	for _, slots := range c.reads.plansByBaseSelf {
		for _, slot := range slots {
			if last, ok := want[persistReadSlotKey{base: string(slot.base), plan: string(slot.plan.Digest)}]; ok {
				slot.lastUsedAtUnixNano.Store(last)
			}
		}
	}
}

// recomputeRequiredByDependentsLocked recomputes the session resources the
// dependents of the entries named require, and those of their dependents for
// as long as one changes, as a restore does for each entry from its
// dependencies. An entry is recomputed again whenever a dependency of it
// changed after it was, so the sets do not depend on the order the queue is
// taken in (as in AddExplicitDependency). Requires egraphMu for writing.
func (c *Cache) recomputeRequiredByDependentsLocked(named map[sharedResultID]struct{}) error {
	var queue []sharedResultID
	queued := map[sharedResultID]struct{}{}
	enqueueParents := func(res *sharedResult) {
		for _, parent := range res.depParents {
			if _, waiting := queued[parent]; !waiting {
				queued[parent] = struct{}{}
				queue = append(queue, parent)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(named)) {
		if res := c.resultsByID[id]; res != nil {
			enqueueParents(res)
		}
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		delete(queued, id)
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		changed, err := c.recomputeRequiredSessionResourcesLocked(res)
		if err != nil {
			return fmt.Errorf("recompute required session resources for result %d: %w", id, err)
		}
		if changed {
			// Its own dependents read what it requires now.
			enqueueParents(res)
		}
	}
	return nil
}

// settleFollowedClassesLocked makes the class tables, and the lists of the
// numbers that are free and the classes that ended, what a restore of the
// store makes them: the tables end at the highest class the store holds, and
// a class nothing uses has ended. Requires egraphMu for writing.
func (c *Cache) settleFollowedClassesLocked() {
	last := len(c.egraphParents)
	for last > 1 && c.egraphParents[last-1] == 0 {
		last--
	}
	c.egraphParents = c.egraphParents[:last:last]
	c.egraphRanks = c.egraphRanks[:last:last]
	c.egraphUses = c.egraphUses[:last:last]
	c.rebuildFreeEqClassesLocked()
	c.endedEqClasses = nil
	for id := 1; id < last; id++ {
		if c.egraphParents[id] == eqClassID(id) && c.egraphUses[id] == 0 {
			c.endedEqClasses = append(c.endedEqClasses, eqClassID(id))
		}
	}
}

// followedKept is what the store holds as the catch-up leaves it: what it held
// of the units the saves did not name, and what the rows read say of the
// units they wrote and of the plans and uses read with them. A save writes
// only what differs from it.
func (c *Cache) followedKept(units *followedUnits, rows *followedRows) persistKept {
	added := keptFromImportedRows(c.persistSeed, rows.results, rows.classes, rows.classDigests, rows.terms, rows.termInputs,
		rows.outputClasses, rows.edges, rows.calls, rows.reads, rows.taught, rows.deps, rows.snapshots,
		rows.readPlans, rows.readSlots, rows.readTerms, rows.readTermInputs, rows.plans)
	replacedPlans := map[string]struct{}{}
	for key := range units.readPlans {
		replacedPlans[key] = struct{}{}
	}
	for _, row := range rows.readPlans {
		replacedPlans[row.Digest] = struct{}{}
	}
	replacedSlots := map[persistReadSlotKey]struct{}{}
	for key := range units.readSlots {
		if base, plan, ok := persistdb.SplitSaveLogSlotKey(key); ok {
			replacedSlots[persistReadSlotKey{base: base, plan: plan}] = struct{}{}
		}
	}
	for _, row := range rows.readSlots {
		replacedSlots[persistReadSlotKey{base: row.BaseSelfDigest, plan: row.PlanDigest}] = struct{}{}
	}
	named := func(kind map[int64]bool, id uint64) bool { _, ok := kind[int64(id)]; return ok }
	byID := func(a, b keptUnit) int { return cmp.Compare(a.id, b.id) }
	old := c.persistKept
	return persistKept{
		entries: mergeKept(old.entries, added.entries, func(e keptEntry) bool { return named(units.results, uint64(e.id)) },
			func(a, b keptEntry) int { return cmp.Compare(a.id, b.id) }),
		terms:     mergeKept(old.terms, added.terms, func(u keptUnit) bool { return named(units.terms, u.id) }, byID),
		classes:   mergeKept(old.classes, added.classes, func(u keptUnit) bool { return named(units.classes, u.id) }, byID),
		readTerms: mergeKept(old.readTerms, added.readTerms, func(u keptUnit) bool { return named(units.readTerms, u.id) }, byID),
		readPlans: mergeKept(old.readPlans, added.readPlans, func(p keptReadPlan) bool { _, ok := replacedPlans[p.digest]; return ok },
			func(a, b keptReadPlan) int { return cmp.Compare(a.digest, b.digest) }),
		readSlots: mergeKept(old.readSlots, added.readSlots, func(s keptReadSlot) bool { _, ok := replacedSlots[s.key]; return ok },
			func(a, b keptReadSlot) int { return a.key.compare(b.key) }),
		edges: old.edges,
	}
}

// mergeKept is old, sorted by compare, without the units drop names, and with
// added, sorted by compare too, in their places.
func mergeKept[T any](old, added []T, drop func(T) bool, compare func(a, b T) int) []T {
	old = slices.DeleteFunc(old, drop)
	if len(added) == 0 {
		return old
	}
	merged := make([]T, 0, len(old)+len(added))
	i, j := 0, 0
	for i < len(old) && j < len(added) {
		if compare(old[i], added[j]) <= 0 {
			merged = append(merged, old[i])
			i++
		} else {
			merged = append(merged, added[j])
			j++
		}
	}
	merged = append(merged, old[i:]...)
	return append(merged, added[j:]...)
}
