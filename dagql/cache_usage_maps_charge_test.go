package dagql

import (
	"fmt"
	"testing"

	"gotest.tools/v3/assert"
)

// requireUsageLedgerMatches checks the invariant of the usage term: the ledger
// holds the sum of what the registered entries' usage maps are charged, which
// it keeps without any pass.
func requireUsageLedgerMatches(t *testing.T, c *Cache) {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	assert.Assert(t, c.chargeMu.TryLock(), "chargeMu is held")
	defer c.chargeMu.Unlock()
	var sum int64
	for _, res := range c.resultsByID {
		sum += res.usageMapsBytes()
	}
	assert.Equal(t, sum, c.state.usage)
}

// usageMapsOf returns usage maps with n identities each, the second map holding
// a record type for each.
func usageMapsOf(n int) (map[string]int64, map[string]string) {
	sizes := make(map[string]int64, n)
	recordTypes := make(map[string]string, n)
	for i := range n {
		identity := fmt.Sprintf("identity-%d", i)
		sizes[identity] = int64(i + 1)
		recordTypes[identity] = "regular"
	}
	return sizes, recordTypes
}

// A usage map is charged by its entries: nothing for no map, its header for an
// empty one, a group for the first entry up to the eighth, and then the table
// that the runtime grows. An entry with no identity holds no map, so it is
// charged nothing.
func TestUsageMapsAreChargedByTheirEntries(t *testing.T) {
	t.Parallel()

	assert.Equal(t, int64(0), (&sharedResult{}).usageMapsBytes())
	empty := &sharedResult{cacheUsageSizeByIdentity: map[string]int64{}, cacheUsageRecordTypeByID: map[string]string{}}
	assert.Equal(t, int64(2*48), empty.usageMapsBytes())

	// The first group, whatever it holds up to eight: the header of 48 and a
	// group of 208 for a size map and 288 for a record type map.
	for _, n := range []int{1, 2, 8} {
		sizes, recordTypes := usageMapsOf(n)
		res := &sharedResult{cacheUsageSizeByIdentity: sizes, cacheUsageRecordTypeByID: recordTypes}
		assert.Equal(t, int64(48+208+48+288), res.usageMapsBytes(), "%d identities fit the first group", n)
	}
	// A ninth entry makes a table of 16 slots, which holds 14: an array of two
	// groups (200 and 264 bytes each) and the table's 40 bytes. The array takes
	// the size class that holds it, with the 8-byte header of an object with
	// pointers over 512 bytes: 400 is in the class of 416, and 528 and its header
	// are in 576. A hundred need 128 slots, which hold 112.
	for _, c := range []struct {
		n           int
		size, types int64
	}{
		{9, 48 + 40 + 416, 48 + 40 + 576},
		{14, 48 + 40 + 416, 48 + 40 + 576},
		{15, 48 + 40 + 896, 48 + 40 + 1152},
		{100, 48 + 40 + 3456, 48 + 40 + 4864},
		{896, 48 + 40 + 27264, 48 + 40 + 40960},
		// A map past one table of 1,024 slots is split into tables.
		{897, 48 + 2*(40+27264), 48 + 2*(40+40960)},
	} {
		sizes, recordTypes := usageMapsOf(c.n)
		res := &sharedResult{cacheUsageSizeByIdentity: sizes, cacheUsageRecordTypeByID: recordTypes}
		assert.Equal(t, c.size+c.types, res.usageMapsBytes(), "%d identities", c.n)
	}
	// The maps are charged apart: sizes with no record types is its map only.
	sizes, _ := usageMapsOf(3)
	assert.Equal(t, int64(48+208), (&sharedResult{cacheUsageSizeByIdentity: sizes}).usageMapsBytes())
}

// The ledger follows an entry's maps as they change from one identity to many
// and back, with both maps staying present, and the estimate holds its sum. A
// map that an entry did not have before is charged when it is set, and an entry
// that is not registered changes nothing.
func TestUsageTotalFollowsTheMapsOfTheEntries(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	row := &sharedResult{id: 1}
	other := &sharedResult{id: 2}
	c.putResultLocked(row)
	c.putResultLocked(other)
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageBytes)

	one, oneTypes := usageMapsOf(1)
	many, manyTypes := usageMapsOf(100)
	bytesOf := func(sizes map[string]int64, recordTypes map[string]string) int64 {
		return (&sharedResult{cacheUsageSizeByIdentity: sizes, cacheUsageRecordTypeByID: recordTypes}).usageMapsBytes()
	}

	c.setUsageMapsLocked(row, one, oneTypes)
	atOne := c.MetadataEstimate()
	assert.Equal(t, bytesOf(one, oneTypes), atOne.UsageBytes)
	requireUsageLedgerMatches(t, c)

	c.setUsageMapsLocked(row, many, manyTypes)
	atMany := c.MetadataEstimate()
	assert.Equal(t, bytesOf(many, manyTypes), atMany.UsageBytes)
	assert.Assert(t, row.cacheUsageSizeByIdentity != nil && row.cacheUsageRecordTypeByID != nil, "both maps are still present")
	assert.Equal(t, atMany.UsageBytes-atOne.UsageBytes, atMany.EstimatedBytes-atOne.EstimatedBytes, "the estimate holds the term")
	assert.Assert(t, atMany.UsageBytes > atOne.UsageBytes)
	requireUsageLedgerMatches(t, c)

	c.setUsageMapsLocked(row, one, oneTypes)
	assert.DeepEqual(t, atOne, c.MetadataEstimate())
	requireUsageLedgerMatches(t, c)

	// An entry that joins with its maps is charged for them, and the one that
	// replaces it at the ID takes its maps out and brings its own.
	c.setUsageMapsLocked(other, many, manyTypes)
	replacement := &sharedResult{id: 2, cacheUsageSizeByIdentity: one, cacheUsageRecordTypeByID: oneTypes}
	c.putResultLocked(replacement)
	assert.Equal(t, 2*bytesOf(one, oneTypes), c.MetadataEstimate().UsageBytes)
	requireUsageLedgerMatches(t, c)

	// The entry that was replaced is not registered: giving it other maps, or
	// none, moves nothing of the ledger.
	c.setUsageMapsLocked(other, nil, nil)
	assert.Equal(t, 2*bytesOf(one, oneTypes), c.MetadataEstimate().UsageBytes)
	c.setUsageMapsLocked(other, many, manyTypes)
	assert.Equal(t, 2*bytesOf(one, oneTypes), c.MetadataEstimate().UsageBytes)
	requireUsageLedgerMatches(t, c)

	// An entry that leaves takes its maps out, and none is left at the end.
	c.deleteResultLocked(replacement)
	assert.Equal(t, bytesOf(one, oneTypes), c.MetadataEstimate().UsageBytes)
	c.setUsageMapsLocked(row, nil, nil)
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageBytes)
	requireUsageLedgerMatches(t, c)
	requireUsageLedgerMatches(t, c)
}

// A blob-backed cache's estimate is its pool's: it charges no usage maps.
func TestBlobBackedCacheChargesNoUsageMaps(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	c.blobBacked = true
	row := &sharedResult{id: 1}
	c.putResultLocked(row)
	sizes, recordTypes := usageMapsOf(2)
	c.setUsageMapsLocked(row, sizes, recordTypes)
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageBytes)
	assert.Equal(t, int64(0), c.state.usage)
}

// The publication of the usage measurements gives each entry the maps of the
// identities it owns and no map when it owns none, charges what it publishes,
// and a metadata snapshot credits each entry with its maps' bytes, so that a
// prune's plan frees them with the entry.
func TestUsagePublicationChargesWhatItPublishes(t *testing.T) {
	t.Parallel()

	c, coldIDs := removableOnlyFixture(t, 3)
	rows := coldRows(c, coldIDs)
	settleState(c)
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageBytes, "entries that own no identity hold no map")
	for _, row := range rows {
		assert.Assert(t, row.cacheUsageSizeByIdentity == nil && row.cacheUsageRecordTypeByID == nil)
	}

	measurements := map[string]cacheUsageIdentityMeasurement{
		"snapshot-a": {sizeBytes: 10, recordType: "regular"},
		"snapshot-b": {sizeBytes: 20},
		"snapshot-c": {sizeBytes: 30, recordType: "git.checkout"},
	}
	publish := func(identities map[sharedResultID][]string) {
		t.Helper()
		c.egraphMu.Lock()
		c.publishUsageMeasurementsLocked(&cacheUsageSnapshot{measurements: measurements}, identities)
		c.egraphMu.Unlock()
		requireUsageLedgerMatches(t, c)
	}

	// The first entry owns a snapshot that has a record type, the second owns
	// nothing, and the third owns two, one of which has none.
	publish(map[sharedResultID][]string{
		coldIDs[0]: {"snapshot-a"},
		coldIDs[2]: {"snapshot-b", "snapshot-c"},
	})
	assert.Equal(t, 1, len(rows[0].cacheUsageSizeByIdentity))
	assert.Equal(t, 1, len(rows[0].cacheUsageRecordTypeByID))
	assert.Assert(t, rows[1].cacheUsageSizeByIdentity == nil && rows[1].cacheUsageRecordTypeByID == nil, "an entry with no identity has no maps")
	assert.Equal(t, 2, len(rows[2].cacheUsageSizeByIdentity))
	assert.Equal(t, 1, len(rows[2].cacheUsageRecordTypeByID))
	// Each of the two has both maps, in the first group of each.
	perEntry := int64(48 + 208 + 48 + 288)
	assert.Equal(t, perEntry, rows[0].usageMapsBytes())
	assert.Equal(t, perEntry, rows[2].usageMapsBytes())
	assert.Equal(t, 2*perEntry, c.MetadataEstimate().UsageBytes)

	// An entry that owns an identity with no record type has a size map only.
	publish(map[sharedResultID][]string{coldIDs[1]: {"snapshot-b"}})
	assert.Assert(t, rows[1].cacheUsageSizeByIdentity != nil && rows[1].cacheUsageRecordTypeByID == nil)
	assert.Assert(t, rows[0].cacheUsageSizeByIdentity == nil && rows[2].cacheUsageSizeByIdentity == nil, "a publication replaces the maps of every entry")
	assert.Equal(t, int64(48+208), c.MetadataEstimate().UsageBytes)

	// One identity, then a hundred, then one again: both maps stay present, and
	// the entry's credit in a prune's snapshot moves with the maps.
	credit := func() int64 {
		t.Helper()
		snapshot := c.snapshotPruneState(pruneSnapshotMetadata, 0)
		return snapshot.results[coldIDs[0]].directResultBytes
	}
	owned := func(n int) []string {
		identities := make([]string, 0, n)
		for i := range n {
			identity := fmt.Sprintf("many-%d", i)
			measurements[identity] = cacheUsageIdentityMeasurement{sizeBytes: int64(i + 1), recordType: "regular"}
			identities = append(identities, identity)
		}
		return identities
	}
	publish(map[sharedResultID][]string{coldIDs[0]: owned(1)})
	atOne, creditAtOne := c.MetadataEstimate().UsageBytes, credit()
	publish(map[sharedResultID][]string{coldIDs[0]: owned(100)})
	atMany, creditAtMany := c.MetadataEstimate().UsageBytes, credit()
	assert.Assert(t, rows[0].cacheUsageSizeByIdentity != nil && rows[0].cacheUsageRecordTypeByID != nil)
	assert.Equal(t, 100, len(rows[0].cacheUsageSizeByIdentity))
	// 100 entries take a table of 16 groups of each map, where one takes a group.
	assert.Equal(t, int64((48+40+3456+48+40+4864)-(48+208+48+288)), atMany-atOne)
	assert.Equal(t, atMany-atOne, creditAtMany-creditAtOne, "the credit of the entry moves with its maps")
	publish(map[sharedResultID][]string{coldIDs[0]: owned(1)})
	assert.Equal(t, atOne, c.MetadataEstimate().UsageBytes)
	assert.Equal(t, creditAtOne, credit())
}

// A value replaced in place is a value with no identities measured yet: the
// entry's maps go, and the ledger with them.
func TestReplacingAValueInPlaceTakesItsUsageMapsOut(t *testing.T) {
	t.Parallel()

	c, coldIDs := removableOnlyFixture(t, 1)
	row := coldRows(c, coldIDs)[0]
	sizes, recordTypes := usageMapsOf(2)
	c.egraphMu.Lock()
	c.setUsageMapsLocked(row, sizes, recordTypes)
	assert.Assert(t, c.state.usage > 0)
	_, _, err := c.replaceResultValueInPlaceLocked(t.Context(), row, &sharedResult{}, 0)
	c.egraphMu.Unlock()
	assert.NilError(t, err)
	assert.Assert(t, row.cacheUsageSizeByIdentity == nil && row.cacheUsageRecordTypeByID == nil)
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageBytes)
	requireUsageLedgerMatches(t, c)
}

// A pass that plans from the estimate plans from its total with the usage term
// as its snapshot read it, under the hold of the graph lock that read the
// entries' credits. A publication between the pass's first reading and its
// snapshot can move the maps across the maximum, either way, and the plan
// follows the maps that the snapshot saw: the first reading's term would remove
// roots that are no longer owed when the maps fall, and leave a root that is owed
// when they rise.
func TestManualPrunePlansFromTheUsageTermOfItsSnapshot(t *testing.T) {
	t.Parallel()

	for _, rises := range []bool{false, true} {
		name := "the maps fall across the maximum"
		if rises {
			name = "the maps rise across the maximum"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const coldRoots = 3
			c, coldIDs := removableOnlyFixture(t, coldRoots)
			row := coldRows(c, coldIDs)[0]
			sizes, recordTypes := usageMapsOf(1)
			setMaps := func(sizes map[string]int64, recordTypes map[string]string) {
				c.egraphMu.Lock()
				c.setUsageMapsLocked(row, sizes, recordTypes)
				c.egraphMu.Unlock()
			}
			if !rises {
				setMaps(sizes, recordTypes)
			}
			settleState(c)
			before := c.MetadataEstimate()
			held := (&sharedResult{cacheUsageSizeByIdentity: sizes, cacheUsageRecordTypeByID: recordTypes}).usageMapsBytes()
			assert.Assert(t, held > 0)

			// The first reading is over the maximum by one byte when the maps fall,
			// and at it when they rise (the gate is open in both: it only closes
			// when no structure the rows could make would put the estimate over).
			maximum := before.EstimatedBytes - 1
			c.pruneBeforeSnapshot = func() { setMaps(nil, nil) }
			if rises {
				maximum = before.EstimatedBytes
				c.pruneBeforeSnapshot = func() { setMaps(sizes, recordTypes) }
			}
			report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1)
			assert.NilError(t, err)
			assert.Assert(t, report.Triggered)
			if rises {
				assert.Equal(t, int64(0), report.Before.UsageBytes)
				assert.Assert(t, report.RemovedPersistedRootCount > 0, "the maps the snapshot saw put the estimate over: %+v", report)
				assert.Assert(t, retainedResultCount(c, coldIDs) < coldRoots)
			} else {
				assert.Equal(t, held, report.Before.UsageBytes)
				assert.Equal(t, 0, report.RemovedPersistedRootCount, "the maps fell and the estimate is under: %+v", report)
				assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
				assert.Equal(t, int64(0), report.AfterPrune.UsageBytes)
				assert.Equal(t, before.EstimatedBytes-held, report.AfterPrune.EstimatedBytes)
			}
			requireUsageLedgerMatches(t, c)
		})
	}
}
