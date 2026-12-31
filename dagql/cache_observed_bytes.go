package dagql

import (
	"slices"
	"unsafe"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/heapmodel"
)

// The estimate counts the observed records the cache holds (cache_observed.go)
// as ObservedBytes: what each record and each list of paths takes, which the
// cache adds when it holds one and takes away when it drops it, what the three
// maps of the records take at their lengths, and what each name in the set of
// the dropped lists takes. A record keeps the paths it read in lists that
// records share, so a list is counted once, with the record that made it, and
// again for no other.

// The maps of the records that the estimate counts at their lengths, in the
// model of the runtime's maps (heapmodel): the slot of each is its key and its
// element laid out as a struct.
var (
	observedByResultLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		id    sharedResultID
		entry *observedEntry
	}{}))}
	observedByKeyLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key     digest.Digest
		indexed []observedIndexed
	}{}))}
	observedListsLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		name digest.Digest
		list *observedList
	}{}))}
)

// observedDroppedKeyBytes is what the slot of a name in observedListsDropped
// takes, twice the slot's size, which is what the model's tables of a few
// hundred names take of each name (1.5 to 2.3 times the slots). It does not
// count the name's string: the key keeps alive the digest of the list, which the
// record that named it counted and the estimate gave back when the record went,
// so a name that waits for a save takes about 130 bytes in all, and the term
// counts fewer. The names are few, those of the lists dropped since the last
// save. The map is counted by its names, not by the model of its tables,
// because the removal of a record can add a name to it and the prune is credited
// what that removal frees: a name that costs the same whatever the map's length
// comes out of the credit as an exact amount, and a step of the model at some
// length could not.
const observedDroppedKeyBytes = 2 * int64(unsafe.Sizeof(struct {
	name digest.Digest
	drop uint64
}{}))

// observedIndexSlotBytes is what a record takes of the index of its key, when it
// has one: the place of a result that a lookup finds in the slice of them under
// the key, with the slice of its spares. A spare takes a pointer of that, but the
// count is the same for each record, so the index moving a spare into the place
// of the result a lookup finds changes no count.
const observedIndexSlotBytes = int64(unsafe.Sizeof(observedIndexed{}))

// stringBytes is what a string takes as an allocation of its own.
func stringBytes[S ~string](s S) int64 {
	return heapmodel.AllocBytes(int64(len(s)), false)
}

// digestsBytes is what a slice of digests takes: its array, and each digest's
// string.
func digestsBytes(digests []digest.Digest) int64 {
	n := heapmodel.AllocBytes(int64(cap(digests))*int64(unsafe.Sizeof(digest.Digest(""))), true)
	for _, d := range digests {
		n += stringBytes(d)
	}
	return n
}

// observedReadsBytes is what the array of reads takes, and the strings of each,
// but for its paths, which the lists hold.
func observedReadsBytes(all []ObservedReads) int64 {
	n := heapmodel.AllocBytes(int64(cap(all))*int64(unsafe.Sizeof(ObservedReads{})), true)
	for _, reads := range all {
		n += stringBytes(reads.Mount) + stringBytes(reads.Source) + stringBytes(reads.Digest)
	}
	return n
}

// observedEntryBytes is what the entry takes once the cache holds it, with its
// paths in the lists (holdObservedListsLocked): the entry, its record and the
// record's arrays and strings, what the entry has of the saved record, and its
// place in the index of its key.
func observedEntryBytes(entry *observedEntry) int64 {
	record := entry.record
	n := heapmodel.AllocBytes(int64(unsafe.Sizeof(observedEntry{})), true) +
		heapmodel.AllocBytes(int64(unsafe.Sizeof(ObservedRecord{})), true) +
		observedReadsBytes(record.Reads) + observedReadsBytes(record.Also) +
		digestsBytes(record.Of) + digestsBytes(record.Executed) + digestsBytes(entry.lists) +
		stringBytes(record.Key) + stringBytes(record.Run) + stringBytes(entry.identity) +
		heapmodel.AllocBytes(int64(cap(entry.encoded)), false)
	if record.Key != "" {
		n += observedIndexSlotBytes
	}
	return n
}

// observedListBytes is what the list takes: itself, its three arrays of paths
// and each path's string, and the saved form.
func observedListBytes(list *observedList) int64 {
	n := heapmodel.AllocBytes(int64(unsafe.Sizeof(observedList{})), true) +
		heapmodel.AllocBytes(int64(cap(list.saved)), false)
	for _, paths := range [][]string{list.paths.Looked, list.paths.Listed, list.paths.Absent} {
		n += heapmodel.AllocBytes(int64(cap(paths))*int64(unsafe.Sizeof("")), true)
		for _, p := range paths {
			n += stringBytes(p)
		}
	}
	return n
}

// observedMapBytes is what a map of the records takes at its length: nothing
// for a map that holds nothing.
func observedMapBytes(layout heapmodel.MapLayout, entries int) int64 {
	if entries == 0 {
		return 0
	}
	return layout.Bytes(entries)
}

// observedBytesLocked is the estimate's term for the records: the bytes it
// counted as it held each record and list, the three maps at their lengths and
// each name that a save still has to delete. Requires egraphMu.
func (c *Cache) observedBytesLocked() int64 {
	return c.observedBytes +
		observedMapBytes(observedByResultLayout, len(c.observedByResult)) +
		observedMapBytes(observedByKeyLayout, len(c.observedByKey)) +
		observedMapBytes(observedListsLayout, len(c.observedLists)) +
		int64(len(c.observedListsDropped))*observedDroppedKeyBytes
}

// paidObservedBytesLocked is what a prune that removes res is credited for the
// records: res's record and each list that no record but res's names, less the
// name each such list may add to the lists a save still has to delete. It is at
// most what the estimate falls by when res goes, so the credit of the results a
// prune removes together is at most what the estimate falls by when it removes
// them, whatever order it removes them in.
//
// The maps that the records are in are not credited. The estimate counts them at
// their lengths, and removing a result shortens them by a step of the model
// only where the length crosses a table's size, so a step is the fall of the
// removal that crosses it, and not of each removal that a prune plans before it
// makes any. A list that another record names stays counted, and is credited to
// none of them. Requires egraphMu.
func (c *Cache) paidObservedBytesLocked(res *sharedResult) int64 {
	entry := c.observedByResult[res.id]
	if entry == nil {
		return 0
	}
	n := entry.bytes
	for i, name := range entry.lists {
		if slices.Contains(entry.lists[:i], name) {
			continue
		}
		// The list counts each record that names it once for each time the
		// record does.
		named := 0
		for _, other := range entry.lists[i:] {
			if other == name {
				named++
			}
		}
		// Whether the database holds the list is not known until the removal
		// (a save that runs between marks it), so the name it may add is
		// always taken out.
		if list := c.observedLists[name]; list != nil && list.records == named {
			n += list.bytes - observedDroppedKeyBytes
		}
	}
	return n
}
