// Package heapmodel is what the Go runtime's allocator and its maps take of the
// heap, for the code that counts the memory of the data it keeps (the dagql
// cache and the snapshot manager). It models the runtime and reads no heap: a
// size class for an allocation, and for a map the header, groups and tables of
// its layout as the runtime grows them by inserts.
package heapmodel

import "sort"

// sizeClasses are the sizes of the runtime's small-object size classes
// (internal/runtime/gc.SizeClassToSize, Go 1.27). An allocation of up to 32 KiB
// takes the smallest class that holds it, and a larger one takes whole pages
// of 8 KiB.
var sizeClasses = [...]int64{8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208, 224, 240, 256, 288, 320, 352, 384, 416, 448, 480, 512, 576, 640, 704, 768, 896, 1024, 1152, 1280, 1408, 1536, 1792, 2048, 2304, 2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144, 6528, 6784, 6912, 8192, 9472, 9728, 10240, 10880, 12288, 13568, 14336, 16384, 18432, 19072, 20480, 21760, 24576, 27264, 28672, 32768}

// AllocBytes is what an allocation of n bytes takes, as the runtime's
// roundupsize gives it. An object of up to 32,760 bytes takes the smallest size
// class that holds it, with a header of 8 bytes in that class when it holds
// pointers and is over 512 bytes. A larger object takes whole pages of 8 KiB and
// has no header.
func AllocBytes(n int64, pointers bool) int64 {
	if n <= 0 {
		return 0
	}
	if n > sizeClasses[len(sizeClasses)-1]-8 {
		return (n + 8191) / 8192 * 8192
	}
	if pointers && n > 512 {
		n += 8
	}
	return sizeClasses[sort.Search(len(sizeClasses), func(i int) bool { return sizeClasses[i] >= n })]
}

// MapLayout is what the runtime's map takes for one kind of map (Go 1.24 and
// later, internal/runtime/maps). A map is its header, and its slots in groups of
// eight, each group with a control word. A map of at most eight entries is one
// group, allocated at once. Past eight, the entries are in a table whose
// capacity doubles whenever it holds seven eighths of its slots, up to 1,024
// slots, in one array of groups; a map with more entries than one table of that
// size holds is split into tables of 1,024 slots.
type MapLayout struct {
	// SlotBytes is the size of a key and an element laid out as a struct: 24 for a
	// map of a string to an int64, 32 for a string to a string and 40 for a string
	// to a slice. A set of strings (map[string]struct{}) takes 24 too, and not 16,
	// because the compiler pads a struct that ends in a field of no size by a
	// word: take it from unsafe.Sizeof of a struct of the key and the element.
	SlotBytes int64
}

const (
	// MapHeaderBytes is what a map takes before it holds an entry.
	MapHeaderBytes = 48
	// mapTableBytes is what a table, with its entry in the map's directory,
	// takes besides its groups.
	mapTableBytes    = 40
	mapGroupSlots    = 8
	mapTableMaxSlots = 1024
	// mapSplitTableLoad is the entries a full-size table holds when the runtime
	// splits it: seven eighths of its 1,024 slots. The model charges a map with
	// more entries than one table holds the smallest power of two of tables that
	// holds them at this load. That is the model and not the runtime's rule: the
	// length of the map's directory is a power of two, but the tables split one at
	// a time, so a map can hold a number of tables between two powers, and the model
	// is off for that map (four tables charged for seven that exist are 43% under).
	// The heap test builds many maps of one size by the same inserts and compares
	// the total. Around 896 times a power of two the average number of tables
	// passes through the values between (maps that grow by 25 entries: 2.0 tables
	// up to 1,700 entries, 2.3 at 1,750, 3.1 at 1,800, 3.9 at 1,850 and 4.0 from
	// 1,900; 4.0 up to 3,350, 4.8 at 3,500, 6.1 at 3,600 and 7.4 at 3,700; 8.0 up
	// to 6,600, 9.7 at 7,000, 12.4 at 7,200 and 15.8 at 7,600). The test accepts
	// 0.6 to 1.4 of the heap at the entry counts around the first two windows and
	// 0.88 to 1.12 at the others. These are results for a population of maps and
	// bound no single map.
	mapSplitTableLoad = 896
)

// Bytes is what a map of this layout with the given number of entries takes, as
// the runtime grows it by inserts into a map made with no size. A map that is
// made and empty is its header. It is a function of the number of entries alone:
// the runtime does not give a map's tables back when entries are deleted, so a
// map that has shrunk holds more than this.
func (l MapLayout) Bytes(entries int) int64 {
	if entries <= 0 {
		return MapHeaderBytes
	}
	groupBytes := 8 + mapGroupSlots*l.SlotBytes
	if entries <= mapGroupSlots {
		return MapHeaderBytes + AllocBytes(groupBytes, true)
	}
	slots, tables := int64(2*mapGroupSlots), MapTables(entries)
	if tables == 1 {
		for slots/mapGroupSlots*7 < int64(entries) {
			slots *= 2
		}
	} else {
		slots = mapTableMaxSlots
	}
	return MapHeaderBytes + tables*(mapTableBytes+AllocBytes(slots/mapGroupSlots*groupBytes, true))
}

// MapTables is the number of tables of a map of the given number of entries, in
// the model of Bytes: one up to the entries a table of 1,024 slots holds at
// seven eighths, and from there the smallest power of two of them that holds
// the entries at that load. It is also what the runtime sizes the directory of
// a map made with that number as its size to (internal/runtime/maps NewMap),
// which a map copied into one made at its length starts with. The tables split
// one at a time as the map fills, so near each power of two a map can take more
// tables than this.
func MapTables(entries int) int64 {
	tables := int64(1)
	for tables*mapSplitTableLoad < int64(entries) {
		tables *= 2
	}
	return tables
}

// Step is what the insert that takes a map of this layout to the given number
// of entries adds to it, and what the delete that takes it from there gives
// back: its first entry takes the first group, and the entry that grows a table
// takes the difference of two tables. A counter that adds Step as entries come
// and goes holds Bytes less the header of the map, whatever order they came in.
func (l MapLayout) Step(entries int) int64 {
	if entries <= 0 {
		return 0
	}
	return l.Bytes(entries) - l.Bytes(entries-1)
}
