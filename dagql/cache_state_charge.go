package dagql

import (
	"math/bits"
	"time"
	"unsafe"

	"github.com/dagger/dagger/util/heapmodel"
)

// The state of a result's entry that something makes when it first needs it,
// and the entry keeps until it leaves the cache: its snapshot links
// (resultSnapshots), its lazy evaluation state (resultLazy) and its complete
// parts (rowCompleteParts). An entry that nothing touched has none of them, so
// they are not a weight of every result (cacheMetadataResultEstimatedBytes):
// the estimate charges each registered entry what each of these structures it
// has takes, and the cache keeps the sum of those charges (stateLedger.total) so
// that reading the estimate walks nothing.
//
// The structures are made and dropped outside the graph lock, by an atomic
// pointer, so the cache cannot count their making. Each entry instead records
// what it was last charged for (sharedResult.charged: a code with a bit for
// each structure it had, and for each optional part of one), and the total
// follows the entries as they are charged. An entry that joins, leaves or is
// replaced changes the total at once. An entry is charged for the structures it
// has when a pass that already visits every entry reaches it: a metadata prune's
// snapshot (the cache's refresh of the state term) and the publication of the
// usage measurements. The estimate does not walk the entries to read the total,
// so the structures that an entry makes after it joins are not in it until the
// next such pass. Everything the total changes by, it changes by an entry's
// charge in one hold of chargeMu, so it is equal to the sum of the charges at
// every moment, and a pass that stops anywhere leaves it right.

// stateStructure is one of the structures that the estimate charges for.
type stateStructure uint8

const (
	// stateSnapshots is resultSnapshots.
	stateSnapshots stateStructure = iota
	// stateLazy is resultLazy.
	stateLazy
	// stateCompleteParts is rowCompleteParts.
	stateCompleteParts
	stateStructureCount
)

// StateStructureCount is how many structures the estimate's state term is
// split into (CacheMetadataEstimate.StateByStructure).
const StateStructureCount = int(stateStructureCount)

var stateStructureNames = [stateStructureCount]string{"result_snapshots", "result_lazy", "row_complete_parts"}

// StateStructureName is the name of the nth structure of
// CacheMetadataEstimate.StateByStructure.
func StateStructureName(n int) string { return stateStructureNames[n] }

// stateExtra is an optional part of a structure: the objects that a structure
// holds only when something has put a value in them. A structure's own object
// is the same size for every entry, and what it keeps alive is not. Most
// entries of an engine that has run few builds hold none of the extras, and
// most of an engine that has run many hold them all, so a weight for the
// structure and its extras together is right for one and wrong for the other.
type stateExtra uint8

const (
	// stateExtraLinks is the slice of a resultSnapshots's owner links
	// (ownerLinks): present when it has any.
	stateExtraLinks stateExtra = iota
	// stateExtraOwners is the slice of lease roles that a resultSnapshots cleans
	// up (leaseCleanupRoles), with the strings of the keys of the roles: present
	// when the slice was made.
	stateExtraOwners
	// stateExtraGroups is the map of a resultLazy's named evaluation groups
	// (partGroups), with the group states in it: present when the map was made
	// (resultLazy.groupsMade).
	stateExtraGroups
	// stateExtraParts is what a rowCompleteParts holds of its parts: the keys, and
	// the strings and capture versions that go with them.
	stateExtraParts
	stateExtraCount
)

// stateExtraStructure is the structure that each extra is part of, so that the
// state term by structure holds the extras of each.
var stateExtraStructure = [stateExtraCount]stateStructure{
	stateExtraLinks:  stateSnapshots,
	stateExtraOwners: stateSnapshots,
	stateExtraGroups: stateLazy,
	stateExtraParts:  stateCompleteParts,
}

// stateBitCount is the bits of a stateCode: one for each structure, then one for
// each extra.
const stateBitCount = int(stateStructureCount) + int(stateExtraCount)

// A structure's weight is the heap that its own object takes: the object's size
// in the allocator's size class, which is the same for each entry. What it keeps
// alive and nothing else counts is the weight of its extras.
//
// The weight of an extra is the bytes under its field, over the objects of its
// type, in the heap-reachability profiles of two engines at rest, taken together:
// one that had run cli/cli to a prune, and one that had run a second, much larger
// workload. The weights are 89 bytes for each slice of owner links, 70 for each
// slice of lease roles with the strings of its keys, 383 for each map of
// evaluation groups with its group states, and 120 for the keys of each complete
// parts with their strings and capture versions.
//
// The two profiles read the extras differently. 16% of the second engine's
// snapshot structures hold links, against 66% of cli/cli's, and 19% of its lazy
// structures hold groups, against 70%. Read apart, the profiles give 95 and 72
// bytes for a slice of links, 391 and 360 for a map of groups and 118 and 128 for
// the keys of the complete parts (cli/cli, then the second workload). Weights read
// from cli/cli alone (92, 216, 199 and 119) charged the second engine 22.7 MiB,
// 1.3 MiB under what it holds. One weight for each whole structure, read from
// cli/cli (224, 233 and 188 bytes), charged the second engine 50.0 MiB.
//
// Those three were read from engines that held the lease roles of a snapshot
// structure in a map, which takes a 48-byte header and a 352-byte group for its
// first role (a 40-byte slot, since the empty value pads the 32-byte key), and
// charged 414 bytes for it. A slice holds that role in 32 bytes, so the weight of
// the roles was read again from profiles of engines that hold slices: one that had
// run cli/cli to its first prune that removed results, where 37,597 slices hold
// 2.48 MiB (69 bytes each), and one that had run the second workload, where 2,132
// hold 0.17 MiB (84 bytes each). Taken together they give 70. The change from 414
// lowers the state term by 344 bytes for each slice of roles, so, projected from
// each engine's state gauge as compiled (80.0 and 25.7 MiB) and the slices of its
// profile, the weights charge the state term of cli/cli 67.7 MiB, where its profile
// holds 69.8 (0.97), and the second workload's 25.0, where it holds 24.8 (1.01).
// They are projections, and not readings of an engine that has the weight.
const (
	stateExtraLinksBytes  int64 = 89
	stateExtraOwnersBytes int64 = 70
	stateExtraGroupsBytes int64 = 383
	stateExtraPartsBytes  int64 = 120
)

// stateStructureBytes is the weight of each structure's own object: the size
// class that the allocator gives it, which the profiles confirm (96 bytes for a
// resultLazy and a rowCompleteParts, and 64 for a resultSnapshots, which was 48
// while it held its lease roles in a map).
var stateStructureBytes = [stateStructureCount]int64{
	stateSnapshots:     heapmodel.AllocBytes(int64(unsafe.Sizeof(resultSnapshots{})), true),
	stateLazy:          heapmodel.AllocBytes(int64(unsafe.Sizeof(resultLazy{})), true),
	stateCompleteParts: heapmodel.AllocBytes(int64(unsafe.Sizeof(rowCompleteParts{})), true),
}

// stateExtraBytes is the weight of each extra.
var stateExtraBytes = [stateExtraCount]int64{
	stateExtraLinks:  stateExtraLinksBytes,
	stateExtraOwners: stateExtraOwnersBytes,
	stateExtraGroups: stateExtraGroupsBytes,
	stateExtraParts:  stateExtraPartsBytes,
}

// stateBitBytes is the weight of each bit of a code, and stateBitStructure the
// structure whose share of the term it is.
var stateBitBytes, stateBitStructure = func() (bytes [stateBitCount]int64, structure [stateBitCount]stateStructure) {
	for s := range stateStructureCount {
		bytes[s], structure[s] = stateStructureBytes[s], s
	}
	for e := range stateExtraCount {
		bit := int(stateStructureCount) + int(e)
		bytes[bit], structure[bit] = stateExtraBytes[e], stateExtraStructure[e]
	}
	return bytes, structure
}()

// stateCode says which structures an entry had when it was charged, and which of
// their extras: bit n is stateStructure n, and bit stateStructureCount+n is
// stateExtra n. It is one byte because the entry has room for one
// (TestAnEntryFitsGosSizeClassOf576Bytes), and what it stands for is a sum of
// constants, so a code and its bytes never disagree.
type stateCode uint8

// bit is the bit of code that stateExtra e is.
func (e stateExtra) bit() stateCode { return 1 << (int(stateStructureCount) + int(e)) }

// bit is the bit of code that structure s is.
func (s stateStructure) bit() stateCode { return 1 << s }

// stateCodeBytes is the charge of each code.
var stateCodeBytes = func() (table [1 << stateBitCount]int64) {
	for code := range table {
		for bit := range stateBitCount {
			if code&(1<<bit) != 0 {
				table[code] += stateBitBytes[bit]
			}
		}
	}
	return table
}()

// bytes is what code is charged.
func (code stateCode) bytes() int64 { return stateCodeBytes[code] }

// stateCode returns which of the charged structures and extras res has now.
//
// It reads the structures by their atomic pointers, resultLazy's groups by an
// atomic flag, and rowCompleteParts's keys from an object that is never
// changed once it is published. The two extras of the snapshot links are in
// resultSnapshots, whose fields payloadMu guards, so they are read under it.
// A pass that holds the graph lock waits for the holders of payloadMu, and not
// all of them keep it for a read or a write of a field:
//   - storeSnapshotOwnerLinks compares the old links with the new ones, and
//     when there are as many of each it formats every link of both for it, so
//     it holds the lock in proportion to the links of the entry (a link is 64
//     bytes with its strings and path elements besides, and the slices of
//     cli/cli's profile with all of that average 92 bytes);
//   - CommitReadyPart, which takes the graph lock before payloadMu, applies the
//     part's dependencies, walks its protections and output addresses, copies
//     the slices of the earlier installation, and publishes to the part's store
//     when it has one;
//   - replaceResultValueInPlaceLocked takes chargeMu while it holds payloadMu,
//     through setUsageMapsLocked.
//
// The audited regions and their immediate callees contain no direct acquisition
// of the graph lock or chargeSnapMu under payloadMu. chargeMu is taken after
// payloadMu in both places that take them together: by the replacement above,
// under payloadMu, and by a pass, once it has released payloadMu.
//
// The lazy state's own mutex (resultLazy.mu) is not taken at all. Its holders do
// more: captureHeldPersistedRecord keeps it across the capture of a record,
// which encodes the value through its codec and so runs code of core that this
// package cannot show takes no graph lock. A pass that waited for it under the
// graph lock could wait on a lock order it does not know, so resultLazy says
// whether it has groups by an atomic flag (groupsMade).
//
// The lock order of a pass is chargeSnapMu, then the graph lock (egraphMu, for
// reading or writing), then payloadMu, for reading and released, and then
// chargeMu. The code is read before chargeMu is taken (chargeRow,
// chargeJoinedLocked), so that chargeMu is never held while payloadMu is
// waited for.
func (res *sharedResult) stateCode() stateCode {
	var code stateCode
	if s := res.snapshots.Load(); s != nil {
		code |= stateSnapshots.bit()
		res.payloadMu.RLock()
		if len(s.ownerLinks) > 0 {
			code |= stateExtraLinks.bit()
		}
		if s.leaseCleanupRoles != nil {
			code |= stateExtraOwners.bit()
		}
		res.payloadMu.RUnlock()
	}
	if lz := res.lazy.Load(); lz != nil {
		code |= stateLazy.bit()
		if lz.groupsMade.Load() {
			code |= stateExtraGroups.bit()
		}
	}
	if parts := res.completeParts.Load(); parts != nil {
		code |= stateCompleteParts.bit()
		if len(parts.keys) > 0 {
			code |= stateExtraParts.bit()
		}
	}
	return code
}

// stateLedger is the sum of the entries' charges, and what the last charging
// pass that visited every entry found. All of it is guarded by Cache.chargeMu.
type stateLedger struct {
	// total is the sum of sharedResult.charged over the registered entries,
	// in bytes. It changes only together with an entry's charge, in one hold of
	// chargeMu.
	total int64
	// usage is the sum of usageMapsBytes over the registered entries, in bytes.
	// An entry's usage maps change only under egraphMu held for writing, and
	// the ledger changes by the difference in the same step, so unlike total it
	// is exact at every moment and waits for no pass.
	usage int64
	// refreshedAt is when the last charging pass that visited every registered
	// entry completed, or the zero time before the first (and after a reset).
	// refreshBytes is that pass's sum for each structure. A pass that stops
	// before it has visited every entry keeps the charges it made and leaves
	// both as they were.
	refreshedAt  time.Time
	refreshBytes [stateStructureCount]int64
}

// chargeRowHeld charges res for code, which is what it has now (stateCode),
// in one step with the total, and returns what it is charged. Requires chargeMu,
// and egraphMu for reading or writing, which keeps res registered and the
// cache's own membership still.
func (c *Cache) chargeRowHeld(res *sharedResult, code stateCode) stateCode {
	if code != res.charged {
		c.state.total += code.bytes() - res.charged.bytes()
		res.charged = code
	}
	return code
}

// countsState is whether the cache charges its entries for their state: an
// engine's does, and a blob-backed cache's estimate is its pool's, which has
// no such term.
func (c *Cache) countsState() bool { return !c.blobBacked }

// chargeJoinedLocked charges res, which has just joined the cache, and takes
// the charge of the entry it replaced at the same ID, if any, out of the total,
// with the usage maps of each. Requires egraphMu for writing.
func (c *Cache) chargeJoinedLocked(res, replaced *sharedResult) {
	if !c.countsState() {
		return
	}
	code := res.stateCode()
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	if replaced != nil {
		c.state.total -= replaced.charged.bytes()
		replaced.charged = 0
		c.state.usage -= replaced.usageMapsBytes()
	}
	c.chargeRowHeld(res, code)
	c.state.usage += res.usageMapsBytes()
}

// chargeLeftLocked takes the charge of res, which has just left the cache, and
// its usage maps, out of the total. Requires egraphMu for writing.
func (c *Cache) chargeLeftLocked(res *sharedResult) {
	if !c.countsState() {
		return
	}
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	c.state.total -= res.charged.bytes()
	res.charged = 0
	c.state.usage -= res.usageMapsBytes()
}

// resetChargesLocked is the total of a cache with no entries. Requires egraphMu
// for writing.
func (c *Cache) resetChargesLocked() {
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	c.state = stateLedger{}
}

// The usage maps of an entry (cacheUsageSizeByIdentity and
// cacheUsageRecordTypeByID) hold the sizes and record types that the usage
// measurement published for the identities the entry owns. An entry that owns
// none has no map at all, and the cache charges each map an entry has by its
// entries, in the same step as the maps change, so the charge needs no pass and
// no row of its own: setUsageMapsLocked changes the maps and the ledger
// together, and an entry that joins or leaves takes its maps' bytes in or out.
//
// The weights come from the layout of the runtime's maps (heapmodel.MapLayout), not from
// a reading of the maps: a heap-reachability profile of an engine at rest held,
// for 75,064 entries, 96,188 objects under the size map field and 90,439 under
// the record type field, which fits a header for each entry and one group for
// each of 21,124 size maps and 15,375 record type maps (within 1.3% of the
// bytes), but the profile cannot show the entries of a map. Each publication
// logs the maps it made (published usage maps: their number, their entries and
// the largest), which is where to read the population.

// The layouts of the usage maps, in the model of the runtime's maps
// (heapmodel).
var (
	// sizeMapLayout is a map[string]int64 (cacheUsageSizeByIdentity).
	sizeMapLayout = heapmodel.MapLayout{SlotBytes: 24}
	// stringMapLayout is a map[string]string (cacheUsageRecordTypeByID, and the
	// parents of the usage chains).
	stringMapLayout = heapmodel.MapLayout{SlotBytes: 32}
	// chainMapLayout is a map[string][]string (the usage chains).
	chainMapLayout = heapmodel.MapLayout{SlotBytes: 40}
)

// usageMapBytes is what a usage map is charged: nothing for no map, and what a
// map of its layout with its entries takes.
func usageMapBytes(present bool, entries int, layout heapmodel.MapLayout) int64 {
	if !present {
		return 0
	}
	return layout.Bytes(entries)
}

// usageMapsBytes is what res's two usage maps are charged. Requires egraphMu
// for reading or writing, under which they do not change.
func (res *sharedResult) usageMapsBytes() int64 {
	return usageMapBytes(res.cacheUsageSizeByIdentity != nil, len(res.cacheUsageSizeByIdentity), sizeMapLayout) +
		usageMapBytes(res.cacheUsageRecordTypeByID != nil, len(res.cacheUsageRecordTypeByID), stringMapLayout)
}

// setUsageMapsLocked gives res its usage maps (nil for none) and moves the
// ledger by the difference between what the maps it had and the new ones are
// charged, if res is registered. A map that is empty is stored as nil by the
// callers, which is why an entry with no identities holds none. Requires
// egraphMu for writing.
func (c *Cache) setUsageMapsLocked(res *sharedResult, sizes map[string]int64, recordTypes map[string]string) {
	before := res.usageMapsBytes()
	res.cacheUsageSizeByIdentity = sizes
	res.cacheUsageRecordTypeByID = recordTypes
	if !c.countsState() || c.resultsByID[res.id] != res {
		return
	}
	if delta := res.usageMapsBytes() - before; delta != 0 {
		c.chargeMu.Lock()
		c.state.usage += delta
		c.chargeMu.Unlock()
	}
}

// stateRefresh is what a charging pass adds up as it charges the entries it
// visits: their charges, in bytes and by structure.
type stateRefresh struct {
	bytes int64
	sums  [stateStructureCount]int64
}

// add counts an entry charged as code.
func (r *stateRefresh) add(code stateCode) {
	r.bytes += code.bytes()
	for code != 0 {
		bit := bits.TrailingZeros8(uint8(code))
		r.sums[stateBitStructure[bit]] += stateBitBytes[bit]
		code &= code - 1
	}
}

// chargeRow charges res for the structures it has now, and returns what it is
// charged. Requires egraphMu for reading or writing, which keeps res registered
// and the cache's own membership still. A pass that charges under a hold for
// reading (a metadata prune's snapshot) holds chargeSnapMu too, taken before
// egraphMu, so that no other pass charges meanwhile; a hold for writing excludes
// every reader.
func (c *Cache) chargeRow(res *sharedResult) stateCode {
	code := res.stateCode()
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	return c.chargeRowHeld(res, code)
}

// publishRefresh records the sums and the time of a charging pass that visited
// every registered entry and completed. Requires egraphMu for reading or
// writing, held since before the pass's first entry.
func (c *Cache) publishRefresh(refresh *stateRefresh) {
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	c.state.refreshBytes = refresh.sums
	c.state.refreshedAt = time.Now()
}

// stateUpperBoundLocked is the most the state term could be if every registered
// entry had every structure. A reading of the estimate that takes its state
// term from the total can be short of the entries' structures by at most this
// less the total. Requires egraphMu for reading or writing.
func (c *Cache) stateUpperBoundLocked() int64 {
	if !c.countsState() {
		return 0
	}
	return int64(len(c.resultsByID)) * stateCodeBytes[len(stateCodeBytes)-1]
}

// stateReading is what the estimate takes of the ledger.
type stateReading struct {
	bytes        int64
	usageBytes   int64
	refreshBytes [stateStructureCount]int64
	refreshedAt  time.Time
}

// readState returns the total charge as recorded, and what the last pass that
// visited every entry found. It makes no pass: an entry that made a structure
// after it joined is charged for it when the next pass reaches it. Requires
// egraphMu for reading or writing.
func (c *Cache) readState() stateReading {
	if !c.countsState() {
		return stateReading{}
	}
	c.chargeMu.Lock()
	defer c.chargeMu.Unlock()
	return stateReading{bytes: c.state.total, usageBytes: c.state.usage, refreshBytes: c.state.refreshBytes, refreshedAt: c.state.refreshedAt}
}
