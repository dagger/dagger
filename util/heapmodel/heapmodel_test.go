package heapmodel

import (
	"fmt"
	"runtime"
	"testing"
	"unsafe"

	"gotest.tools/v3/assert"
)

// heapAfterCollections is the heap the program holds after two collections.
func heapAfterCollections() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

var (
	// sizeMapLayout is a map[string]int64.
	sizeMapLayout = MapLayout{SlotBytes: 24}
	// stringMapLayout is a map[string]string.
	stringMapLayout = MapLayout{SlotBytes: 32}
	// chainMapLayout is a map[string][]string.
	chainMapLayout = MapLayout{SlotBytes: 40}
	// setMapLayout is a map[string]struct{}. Its slot is a string and an element
	// of no size, which the compiler pads to 24 bytes.
	setMapLayout = MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key  string
		elem struct{}
	}{}))}
)

// The model of the runtime's maps (MapLayout.Bytes) follows the heap that maps of
// each layout take, from one entry to tens of thousands: the maps are built the
// way the cache builds them, by inserts into a map made with no size, and the
// bytes the model gives for all of them are compared with what a collection
// finds live. The keys are made before the heap is read, so only the maps count.
func TestMapLayoutBytesTrackTheHeap(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const maxEntries = 100000
	keys := make([]string, maxEntries)
	for i := range keys {
		keys[i] = fmt.Sprintf("%025x", i)
	}
	for _, layout := range []struct {
		name string
		l    MapLayout
		// maxEntries, when it is set, is the most entries the layout is built at:
		// the layouts share the code that splits tables, which the others check at
		// every size, so a set is checked where its layout differs, in the group
		// and the first tables.
		maxEntries int
		build      func(entries, count int) any
	}{
		{"size map", sizeMapLayout, 0, func(entries, count int) any {
			maps := make([]map[string]int64, count)
			for i := range maps {
				m := map[string]int64{}
				for _, key := range keys[:entries] {
					m[key] = 1
				}
				maps[i] = m
			}
			return maps
		}},
		{"string map", stringMapLayout, 0, func(entries, count int) any {
			maps := make([]map[string]string, count)
			for i := range maps {
				m := map[string]string{}
				for _, key := range keys[:entries] {
					m[key] = key
				}
				maps[i] = m
			}
			return maps
		}},
		{"set", setMapLayout, 1500, func(entries, count int) any {
			maps := make([]map[string]struct{}, count)
			for i := range maps {
				m := map[string]struct{}{}
				for _, key := range keys[:entries] {
					m[key] = struct{}{}
				}
				maps[i] = m
			}
			return maps
		}},
		{"chain map", chainMapLayout, 0, func(entries, count int) any {
			maps := make([]map[string][]string, count)
			for i := range maps {
				m := map[string][]string{}
				for _, key := range keys[:entries] {
					m[key] = nil
				}
				maps[i] = m
			}
			return maps
		}},
	} {
		// The entries around the first two points where the tables of a split map
		// split, where the average number of tables of many maps is between two
		// powers (see mapSplitTableLoad), are accepted at 0.6 to 1.4 of the heap in
		// aggregate. That is a result for the population of maps, not a bound on one.
		for _, entries := range []int{1600, 1601, 1700, 1792, 1800, 1900, 3400, 3584, 3700} {
			if layout.maxEntries > 0 && entries > layout.maxEntries {
				continue
			}
			count := 3000000 / entries / 10
			base := heapAfterCollections()
			maps := layout.build(entries, count)
			heap := int64(heapAfterCollections()-base) - int64(count)*8
			runtime.KeepAlive(maps)
			counted := int64(count) * layout.l.Bytes(entries)
			ratio := float64(counted) / float64(heap)
			t.Logf("%s, %d entries, %d maps: counted %d bytes, heap %d, ratio %.3f (transition)", layout.name, entries, count, counted, heap, ratio)
			if ratio < 0.6 || ratio > 1.4 {
				t.Errorf("%s with %d entries: counted %d against heap %d", layout.name, entries, counted, heap)
			}
		}
		for _, entries := range []int{1, 3, 8, 9, 14, 15, 100, 300, 896, 897, 1500, 3000, 10000, 30000, 100000} {
			if layout.maxEntries > 0 && entries > layout.maxEntries {
				continue
			}
			// About 300,000 entries of each size, and at most 100,000 maps.
			count := 300000 / entries
			if count < 3 {
				count = 3
			}
			if count > 100000 {
				count = 100000
			}
			base := heapAfterCollections()
			maps := layout.build(entries, count)
			heap := int64(heapAfterCollections() - base)
			// The slice of the maps is the test's own.
			heap -= int64(count) * 8
			runtime.KeepAlive(maps)
			counted := int64(count) * layout.l.Bytes(entries)
			ratio := float64(counted) / float64(heap)
			t.Logf("%s, %d entries, %d maps: counted %d bytes, heap %d, ratio %.3f", layout.name, entries, count, counted, heap, ratio)
			if ratio < 0.88 || ratio > 1.12 {
				t.Errorf("%s with %d entries: counted %d against heap %d", layout.name, entries, counted, heap)
			}
		}
	}
}

// What an allocation takes follows the runtime's rounding: the size classes, the
// header of an object with pointers over 512 bytes, and whole pages from 32,761
// bytes on, where there is no header.
func TestAllocBytesFollowsTheRuntimesRounding(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		n        int64
		pointers bool
		want     int64
	}{
		{0, true, 0},
		{1, false, 8},
		{24, false, 24},
		{25, false, 32},
		{200, true, 208},
		{512, true, 512},
		// Over 512 bytes with pointers, the header joins the request.
		{513, true, 576},
		{513, false, 576},
		{568, true, 576},
		{569, true, 640},
		{3200, true, 3456},
		{3200, false, 3200},
		{32760, true, 32768},
		{32760, false, 32768},
		// From 32,761 bytes the allocation is pages of 8 KiB, with no header: a
		// page-aligned array of pointers takes its own size.
		{32761, true, 32768},
		{32768, true, 32768},
		{32769, true, 40960},
		{40960, true, 40960},
		{40960, false, 40960},
		{40961, true, 49152},
	} {
		assert.Equal(t, c.want, AllocBytes(c.n, c.pointers), "%d bytes, pointers %v", c.n, c.pointers)
	}
}

// A slot of a set of strings is 24 bytes and not 16: the compiler pads a struct
// that ends in a field of no size, so a group of a set is 200 bytes and takes
// the 208-byte class, where a group of 16-byte slots would take 144.
func TestASetSlotIsPaddedToAWord(t *testing.T) {
	t.Parallel()

	assert.Equal(t, int64(24), setMapLayout.SlotBytes)
	assert.Equal(t, int64(208), setMapLayout.Step(1))
}

// Step is what each insert adds, and what each delete gives back: the steps of
// the inserts that make a map of n entries add up to what it takes less its
// header, and a first entry takes the first group.
func TestStepsOfAMapAddUpToItsBytes(t *testing.T) {
	t.Parallel()

	for _, l := range []MapLayout{{SlotBytes: 16}, {SlotBytes: 24}, {SlotBytes: 32}, {SlotBytes: 40}} {
		var sum int64
		assert.Equal(t, int64(0), l.Step(0))
		assert.Equal(t, AllocBytes(8+8*l.SlotBytes, true), l.Step(1), "the first entry takes a group")
		for n := 1; n <= 5000; n++ {
			sum += l.Step(n)
			assert.Equal(t, l.Bytes(n)-MapHeaderBytes, sum, "layout %d, %d entries", l.SlotBytes, n)
		}
		assert.Equal(t, MapHeaderBytes, int(l.Bytes(0)))
	}
}

// A map takes one table up to the entries a table of 1,024 slots holds at seven
// eighths, and from there the smallest power of two of tables that hold its entries
// at that load: the tables the runtime makes for a map made at that size.
func TestMapTablesStepAtEachPowerOfTwo(t *testing.T) {
	t.Parallel()
	for entries, want := range map[int]int64{
		-1: 1, 0: 1, 1: 1, 896: 1,
		897: 2, 1792: 2,
		1793: 4, 3584: 4,
		3585: 8, 7168: 8,
		114688: 128, 114689: 256,
		229376: 256, 229377: 512,
	} {
		assert.Equal(t, MapTables(entries), want, "entries %d", entries)
	}
	// Bytes charges a map the tables MapTables counts.
	for _, entries := range []int{897, 1792, 1793, 114688, 114689} {
		want := MapHeaderBytes + MapTables(entries)*(mapTableBytes+AllocBytes(mapTableMaxSlots/mapGroupSlots*(8+mapGroupSlots*sizeMapLayout.SlotBytes), true))
		assert.Equal(t, sizeMapLayout.Bytes(entries), want, "entries %d", entries)
	}
}
