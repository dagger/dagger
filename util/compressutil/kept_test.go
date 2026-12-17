package compressutil

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// item is larger than the allocator's tiny blocks, which hold their objects
// until the last of them is unreachable.
type item struct{ id [64]byte }

func newItem(id byte) *item {
	it := &item{}
	it.id[0] = id
	return it
}

// A Kept gives back the items put, each once, and keeps no more than its
// capacity.
func TestKeptKeepsNoMoreThanItsCapacity(t *testing.T) {
	t.Parallel()
	k := NewKept[item](3)
	require.Nil(t, k.Get())
	var put []*item
	for i := range 5 {
		it := newItem(byte(i))
		put = append(put, it)
		k.Put(it)
	}
	got := map[*item]bool{}
	for it := k.Get(); it != nil; it = k.Get() {
		require.False(t, got[it], "an item was given twice")
		got[it] = true
	}
	require.Len(t, got, 3)
	// the first ones put are the ones kept: those put after it was full are not
	for _, it := range put[:3] {
		require.True(t, got[it])
	}
	runtime.KeepAlive(put)
}

// An item the collector found idle isn't given: the keep holds it weakly.
func TestKeptDoesNotHoldItsIdleItems(t *testing.T) {
	t.Parallel()
	k := NewKept[item](4)
	kept := newItem(1)
	func() {
		for i := range 3 {
			k.Put(newItem(byte(10 + i)))
		}
	}()
	k.Put(kept)
	runtime.GC()
	// only the item still referenced is left, and the others' places are
	// skipped, not given as nil
	got := k.Get()
	require.Same(t, kept, got)
	require.Nil(t, k.Get())
	runtime.KeepAlive(kept)
}
