package dagql

import (
	"context"
	"sync"
	"testing"
	"time"
	"unsafe"

	"gotest.tools/v3/assert"
)

// withoutRefreshTime is estimate without the time of the last pass that visited
// every entry, which a test that compares whole estimates cannot know.
func withoutRefreshTime(estimate CacheMetadataEstimate) CacheMetadataEstimate {
	estimate.StateRefreshedUnixNano = 0
	return estimate
}

// The weights of the structures and of their extras.
var (
	snapW, lazyW, partsW                  = stateStructureBytes[stateSnapshots], stateStructureBytes[stateLazy], stateStructureBytes[stateCompleteParts]
	linksW, ownersW, groupsW, partsExtraW = stateExtraBytes[stateExtraLinks], stateExtraBytes[stateExtraOwners], stateExtraBytes[stateExtraGroups], stateExtraBytes[stateExtraParts]
)

func stateTestCache() *Cache {
	return &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
}

// withStructures gives res the structures, as the code that makes them does.
func withStructures(res *sharedResult, structures ...stateStructure) *sharedResult {
	for _, s := range structures {
		switch s {
		case stateSnapshots:
			res.snapshotState()
		case stateLazy:
			res.lazyState()
		case stateCompleteParts:
			res.completeParts.Store(&rowCompleteParts{})
		}
	}
	return res
}

// withExtras gives res the extras, with the structure each is part of, as the
// code that makes them does.
func withExtras(res *sharedResult, extras ...stateExtra) *sharedResult {
	for _, e := range extras {
		switch e {
		case stateExtraLinks:
			res.payloadMu.Lock()
			res.snapshotState().ownerLinks = []PersistedSnapshotRefLink{{RefKey: "ref", Role: "role"}}
			res.payloadMu.Unlock()
		case stateExtraOwners:
			res.payloadMu.Lock()
			res.snapshotState().addLeaseCleanupRoleLocked(snapshotOwnerKey{Path: "path", Role: "role"})
			res.payloadMu.Unlock()
		case stateExtraGroups:
			lz := res.lazyState()
			lz.mu.Lock()
			lz.groupStateLocked("group")
			lz.mu.Unlock()
		case stateExtraParts:
			res.completeParts.Store(&rowCompleteParts{keys: []string{"key"}})
		}
	}
	return res
}

// requireLedgerMatchesCharges checks the invariant of the ledger: its total is
// the sum of the recorded charges of the registered entries.
func requireLedgerMatchesCharges(t *testing.T, c *Cache) {
	t.Helper()
	assert.Assert(t, c.chargeMu.TryLock(), "chargeMu is held")
	defer c.chargeMu.Unlock()
	var sum int64
	for _, res := range c.resultsByID {
		sum += res.charged.bytes()
	}
	assert.Equal(t, sum, c.state.total)
}

// What an entry is charged is the sum of the weights of the structures it has,
// whichever they are.
func TestStateChargeIsTheWeightsOfTheStructuresAnEntryHas(t *testing.T) {
	t.Parallel()

	assert.Equal(t, int64(0), (&sharedResult{}).stateCode().bytes())
	weights := map[stateStructure]int64{stateSnapshots: snapW, stateLazy: lazyW, stateCompleteParts: partsW}
	subsets := [][]stateStructure{
		{}, {stateSnapshots}, {stateLazy}, {stateCompleteParts},
		{stateSnapshots, stateLazy}, {stateSnapshots, stateCompleteParts}, {stateLazy, stateCompleteParts},
		{stateSnapshots, stateLazy, stateCompleteParts},
	}
	for _, subset := range subsets {
		var want int64
		for _, s := range subset {
			want += weights[s]
		}
		res := withStructures(&sharedResult{}, subset...)
		assert.Equal(t, want, res.stateCode().bytes(), "structures %v", subset)
	}
	for s, want := range weights {
		assert.Equal(t, want, stateStructureBytes[s], StateStructureName(int(s)))
	}
}

// The total follows an entry that joins, an entry that another replaces at its
// ID, one that leaves, and the reset of a cache with none, at once. The
// structures an entry makes after it joins are charged when a pass that visits
// every entry reaches it, and the estimate does not walk to find them.
func TestStateTotalFollowsTheEntriesOfTheCache(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	a := withStructures(&sharedResult{id: 1}, stateSnapshots)
	b := &sharedResult{id: 2}
	c.putResultLocked(a)
	c.putResultLocked(b)
	c.putResultLocked(a) // the same entry again changes nothing
	assert.Equal(t, snapW, c.state.total)
	requireLedgerMatchesCharges(t, c)

	// The structure b makes outside the graph lock is not counted, however many
	// times the total is read, until a pass charges b.
	withStructures(b, stateLazy)
	assert.Equal(t, snapW, c.readState().bytes)
	assert.Equal(t, snapW, c.readState().bytes)
	assert.Equal(t, lazyW, c.chargeRow(b).bytes())
	reading := c.readState()
	assert.Equal(t, snapW+lazyW, reading.bytes)
	assert.Assert(t, reading.refreshedAt.IsZero(), "a row's charge is not a pass that visited every entry")
	requireLedgerMatchesCharges(t, c)

	// An entry that replaces another at the ID takes its charge, and the
	// replaced one is charged nothing.
	a2 := withStructures(&sharedResult{id: 1}, stateLazy, stateCompleteParts)
	c.putResultLocked(a2)
	assert.Equal(t, 2*lazyW+partsW, c.state.total)
	assert.Equal(t, stateCode(0), a.charged)
	requireLedgerMatchesCharges(t, c)

	// A stale entry leaves nothing to take out.
	c.deleteResultLocked(a)
	assert.Equal(t, 2*lazyW+partsW, c.state.total)
	c.deleteResultLocked(b)
	assert.Equal(t, lazyW+partsW, c.state.total)
	requireLedgerMatchesCharges(t, c)
	c.deleteResultLocked(a2)
	assert.Equal(t, int64(0), c.state.total)
	assert.Equal(t, stateCode(0), a2.charged)

	// A cache with no entries is reset, and starts over.
	var refresh stateRefresh
	refresh.add(stateCode(1 << stateLazy))
	c.publishRefresh(&refresh)
	assert.Assert(t, !c.state.refreshedAt.IsZero())
	c.maybeResetEgraphLocked()
	assert.Equal(t, int64(0), c.state.total)
	assert.Assert(t, c.state.refreshedAt.IsZero())
	assert.Equal(t, [stateStructureCount]int64{}, c.state.refreshBytes)
}

// Charging an entry takes the charge of the structures that it lost too, and a
// charge moves the total by its difference and no more, however often it is made.
func TestStateChargeFollowsTheStructuresAnEntryLost(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	res := withStructures(&sharedResult{id: 1}, stateSnapshots, stateLazy, stateCompleteParts)
	c.putResultLocked(res)
	assert.Equal(t, snapW+lazyW+partsW, c.state.total)
	res.lazy.Store(nil)
	assert.Equal(t, snapW+lazyW+partsW, c.state.total)
	c.chargeRow(res)
	c.chargeRow(res)
	assert.Equal(t, snapW+partsW, c.state.total)
	requireLedgerMatchesCharges(t, c)
}

// A pass is added up as its entries are charged, by structure, and a completed
// pass records its sums and the time.
func TestStateRefreshAddsUpTheChargesOfAPass(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	var refresh stateRefresh
	for _, structures := range [][]stateStructure{
		{stateSnapshots},
		{stateSnapshots, stateLazy},
		{stateCompleteParts},
		{},
	} {
		res := withStructures(&sharedResult{id: sharedResultID(len(c.resultsByID) + 1)}, structures...)
		c.putResultLocked(res)
		refresh.add(c.chargeRow(res))
	}
	assert.Equal(t, 2*snapW+lazyW+partsW, refresh.bytes)
	assert.Equal(t, [stateStructureCount]int64{2 * snapW, lazyW, partsW}, refresh.sums)
	assert.Equal(t, refresh.bytes, c.state.total)
	assert.Assert(t, c.readState().refreshedAt.IsZero(), "nothing is recorded until the pass completes")
	assert.Equal(t, [stateStructureCount]int64{}, c.readState().refreshBytes)

	c.publishRefresh(&refresh)
	reading := c.readState()
	assert.Equal(t, refresh.sums, reading.refreshBytes)
	assert.Assert(t, !reading.refreshedAt.IsZero())
	assert.Equal(t, refresh.bytes, reading.bytes)
}

// The estimate has the state term as recorded, by structure as the last pass
// that visited every entry found them, with the time of that pass, and the part
// of the term that the pass did not find shows as the difference between the
// term and its structures.
func TestMetadataEstimateHasTheStateTerm(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	first := withStructures(&sharedResult{id: 1}, stateSnapshots, stateLazy)
	c.putResultLocked(first)
	var refresh stateRefresh
	refresh.add(c.chargeRow(first))
	c.publishRefresh(&refresh)
	estimate := c.cacheMetadataEstimateLocked(0)
	assert.Equal(t, snapW+lazyW, estimate.StateBytes)
	assert.Equal(t, [StateStructureCount]int64{snapW, lazyW, 0}, estimate.StateByStructure)
	assert.Assert(t, estimate.StateRefreshedUnixNano > 0)
	assert.Equal(t, cacheMetadataResultEstimatedBytes+snapW+lazyW, estimate.EstimatedBytes)

	// An entry that joins after the pass is in the term and not in the
	// structures, and so is a structure that the first entry makes, until a pass
	// charges it: the estimate walks nothing.
	c.putResultLocked(withStructures(&sharedResult{id: 2}, stateCompleteParts))
	withStructures(first, stateCompleteParts)
	estimate = c.cacheMetadataEstimateLocked(0)
	assert.Equal(t, snapW+lazyW+partsW, estimate.StateBytes)
	assert.Equal(t, [StateStructureCount]int64{snapW, lazyW, 0}, estimate.StateByStructure)
	assert.Equal(t, 2*cacheMetadataResultEstimatedBytes+snapW+lazyW+partsW, estimate.EstimatedBytes)
}

// The most the state term could be is the weight of every structure for every
// entry, and the term is what the entries are charged, never more.
func TestStateUpperBoundIsEveryStructureOfEveryEntry(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	assert.Equal(t, int64(0), c.stateUpperBoundLocked())
	for i := range 3 {
		c.putResultLocked(&sharedResult{id: sharedResultID(i + 1)})
	}
	assert.Equal(t, 3*(snapW+lazyW+partsW+linksW+ownersW+groupsW+partsExtraW), c.stateUpperBoundLocked())
	c.blobBacked = true
	assert.Equal(t, int64(0), c.stateUpperBoundLocked())
}

// A blob-backed cache's estimate is its pool's: it charges no state.
func TestBlobBackedCacheChargesNoState(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	c.blobBacked = true
	res := withStructures(&sharedResult{id: 1}, stateSnapshots, stateLazy, stateCompleteParts)
	c.putResultLocked(res)
	assert.Equal(t, int64(0), c.state.total)
	assert.Equal(t, stateCode(0), res.charged)
	assert.Equal(t, int64(0), c.readState().bytes)
}

// An entry stays in the size class that holds it with its charge: the charge
// is the byte that its small fields leave.
func TestEntryChargeFitsInTheByteTheSmallFieldsLeave(t *testing.T) {
	t.Parallel()

	var res sharedResult
	assert.Equal(t, uintptr(1), unsafe.Sizeof(res.charged))
	assert.Assert(t, unsafe.Sizeof(res) <= 576-8, "an entry of %d bytes", unsafe.Sizeof(res))
}

// A structure is charged the size class of its own object, which the profiles
// of an engine at rest confirm, so that a change to one that moves it to
// another class shows here, and the weight is read again.
func TestStateStructuresAreTheSizeClassesTheirWeightsAre(t *testing.T) {
	t.Parallel()

	assert.Equal(t, int64(48), stateStructureBytes[stateSnapshots])
	assert.Equal(t, int64(96), stateStructureBytes[stateLazy])
	assert.Equal(t, int64(96), stateStructureBytes[stateCompleteParts])
	// The flag of resultLazy's groups sits in the padding of its last word.
	assert.Equal(t, uintptr(88), unsafe.Sizeof(resultLazy{}))
	assert.Assert(t, stateBitCount <= 8, "a code is the byte the entry has room for")
}

// The extras of a structure are charged when it holds them and only then, to the
// structure they are part of, and a structure's extras are not another's.
func TestStateChargeIsTheWeightOfEachExtraAStructureHolds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		extra     stateExtra
		structure stateStructure
		weight    int64
	}{
		{"owner links", stateExtraLinks, stateSnapshots, linksW},
		{"lease roles", stateExtraOwners, stateSnapshots, ownersW},
		{"evaluation groups", stateExtraGroups, stateLazy, groupsW},
		{"complete parts keys", stateExtraParts, stateCompleteParts, partsExtraW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := stateTestCache()
			res := withStructures(&sharedResult{id: 1}, tc.structure)
			c.putResultLocked(res)
			assert.Equal(t, stateStructureBytes[tc.structure], c.chargeRow(res).bytes(), "the structure without its extra")
			assert.Equal(t, tc.extra.bit()&res.stateCode(), stateCode(0))

			withExtras(res, tc.extra)
			assert.Equal(t, stateStructureBytes[tc.structure]+tc.weight, c.chargeRow(res).bytes())
			assert.Assert(t, res.stateCode()&tc.extra.bit() != 0)
			assert.Equal(t, stateStructureBytes[tc.structure]+tc.weight, c.state.total)
			requireLedgerMatchesCharges(t, c)

			// The other structures are not charged for it.
			other := withStructures(&sharedResult{id: 2})
			c.putResultLocked(other)
			assert.Equal(t, int64(0), c.chargeRow(other).bytes())
		})
	}

	// An extra does not make its structure: a lazy state that lost its groups
	// is charged its own object and no more, and an entry with none is charged
	// nothing.
	c := stateTestCache()
	res := withExtras(&sharedResult{id: 1}, stateExtraLinks, stateExtraOwners, stateExtraGroups, stateExtraParts)
	c.putResultLocked(res)
	assert.Equal(t, snapW+linksW+ownersW+lazyW+groupsW+partsW+partsExtraW, c.state.total)
	res.completeParts.Store(&rowCompleteParts{})
	res.payloadMu.Lock()
	res.snapshots.Load().ownerLinks = nil
	res.snapshots.Load().leaseCleanupRoles = nil
	res.payloadMu.Unlock()
	assert.Equal(t, snapW+lazyW+groupsW+partsW, c.chargeRow(res).bytes())
	requireLedgerMatchesCharges(t, c)
}

// A pass adds the extras to the structure that they are part of, so that the
// state term by structure holds them and the term less its structures is what
// joined and left since.
func TestStateRefreshAddsTheExtrasToTheirStructures(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	var refresh stateRefresh
	res := withExtras(&sharedResult{id: 1}, stateExtraLinks, stateExtraOwners, stateExtraGroups, stateExtraParts)
	c.putResultLocked(res)
	refresh.add(c.chargeRow(res))
	want := [stateStructureCount]int64{snapW + linksW + ownersW, lazyW + groupsW, partsW + partsExtraW}
	assert.Equal(t, want, refresh.sums)
	assert.Equal(t, want[0]+want[1]+want[2], refresh.bytes)
	assert.Equal(t, refresh.bytes, c.state.total)
}

// resultLazy says that it has groups by a flag that follows partGroups, which is
// what the charge reads in place of its mutex.
func TestLazyGroupsFlagFollowsThePartGroups(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	res := withStructures(&sharedResult{id: 1}, stateLazy)
	lz := res.lazyState()
	assert.Assert(t, !lz.groupsMade.Load())

	lz.mu.Lock()
	lz.groupStateLocked(LazyGroupWhole)
	lz.mu.Unlock()
	assert.Assert(t, !lz.groupsMade.Load(), "the whole group is not in the map")

	withExtras(res, stateExtraGroups)
	assert.Assert(t, lz.groupsMade.Load())
	lz.mu.Lock()
	lz.groupStateLocked("another")
	lz.mu.Unlock()
	assert.Assert(t, lz.groupsMade.Load())

	assert.NilError(t, c.finishValueReplacement(t.Context(), res, func(context.Context) error { return nil }))
	assert.Assert(t, !lz.groupsMade.Load())
	assert.Equal(t, 0, len(lz.partGroups))
	assert.Equal(t, stateCode(1<<stateLazy), res.stateCode())
}

// A pass reads what it charges without the lazy state's mutex, which a holder
// keeps while it captures a record, and without waiting for the lock of an entry
// that is being written.
func TestStateChargeDoesNotWaitForTheLazyStateMutex(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	res := withExtras(&sharedResult{id: 1}, stateExtraGroups)
	c.putResultLocked(res)
	lz := res.lazyState()
	lz.mu.Lock()
	defer lz.mu.Unlock()

	charged := make(chan stateCode, 1)
	go func() { charged <- c.chargeRow(res) }()
	select {
	case code := <-charged:
		assert.Equal(t, lazyW+groupsW, code.bytes())
	case <-time.After(10 * time.Second):
		t.Fatal("the charge waited for the lazy state's mutex")
	}
}

// What the charge reads of the snapshot links it reads under payloadMu: a pass
// that races the writers of those fields sees one state or the other, and the
// ledger ends up equal to the charges. Run with -race, a read without the lock
// fails here.
func TestStateChargeReadsTheSnapshotExtrasUnderPayloadMu(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	res := withStructures(&sharedResult{id: 1}, stateSnapshots)
	c.putResultLocked(res)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 500 {
			res.payloadMu.Lock()
			s := res.snapshots.Load()
			if i%2 == 0 {
				s.ownerLinks = []PersistedSnapshotRefLink{{RefKey: "ref"}}
				s.leaseCleanupRoles = map[snapshotOwnerKey]struct{}{{Path: "p"}: {}}
			} else {
				s.ownerLinks, s.leaseCleanupRoles = nil, nil
			}
			res.payloadMu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for range 500 {
			c.chargeRow(res)
		}
	}()
	wg.Wait()
	c.chargeRow(res)
	assert.Equal(t, res.stateCode(), res.charged)
	requireLedgerMatchesCharges(t, c)
}
