package compressutil

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func sameBuffer(a, b []byte) bool {
	return unsafe.SliceData(a[:1]) == unsafe.SliceData(b[:1])
}

// A buffer is the least power of two of 1<<minShift bytes or more that holds
// what it is asked for, up to the largest size. A request for none, or for
// more than the largest, is a plain allocation of its own size.
func TestBuffersSizes(t *testing.T) {
	t.Parallel()
	b := NewBuffers(12, 23, 32<<20)
	for _, c := range []struct{ n, size int }{
		{0, 0},
		{1, 4 << 10},
		{4 << 10, 4 << 10},
		{4<<10 + 1, 8 << 10},
		{1 << 20, 1 << 20},
		{1<<20 + 1, 2 << 20},
		{8 << 20, 8 << 20},
		{8<<20 + 1, 8<<20 + 1},
	} {
		require.Equal(t, c.size, b.Size(c.n), "a buffer of %d bytes", c.n)
		got, kept := b.Get(c.n)
		require.False(t, kept)
		require.Len(t, got, c.n)
		if c.n > 0 {
			require.Equal(t, c.size, cap(got), "the capacity of a buffer of %d bytes", c.n)
		}
	}
}

// Buffers give back the ones put, of the size asked for, and keep no more than
// their limit idle, whatever the sizes put: with four of 8 MiB idle, one of
// 1 MiB isn't kept, and with 32 of 1 MiB, 32 are.
func TestBuffersKeepNoMoreThanTheirLimitIdle(t *testing.T) {
	t.Parallel()
	b := NewBuffers(12, 23, 32<<20)
	var held [][]byte
	for range 4 {
		buf, _ := b.Get(5 << 20)
		require.Len(t, buf, 5<<20)
		require.Equal(t, 8<<20, cap(buf))
		held = append(held, buf)
	}
	for _, buf := range held {
		b.Put(buf)
	}
	require.EqualValues(t, 32<<20, b.idleBytes)
	small, _ := b.Get(1 << 20)
	b.Put(small)
	require.EqualValues(t, 32<<20, b.idleBytes, "the buffer that doesn't fit isn't kept")
	reused := 0
	for range 5 {
		buf, kept := b.Get(6 << 20)
		for _, h := range held {
			if sameBuffer(buf, h) {
				require.True(t, kept)
				reused++
			}
		}
	}
	require.Equal(t, 4, reused, "the four buffers kept are the four got, and the fifth is new")
	require.Zero(t, b.idleBytes)

	// Smaller ones fill the same bytes: 32 of 1 MiB.
	held = held[:0]
	for range 40 {
		buf, _ := b.Get(1<<20 - 5)
		held = append(held, buf)
	}
	for _, buf := range held {
		b.Put(buf)
	}
	require.EqualValues(t, 32<<20, b.idleBytes)
	reused = 0
	for range 40 {
		buf, _ := b.Get(1 << 20)
		for _, h := range held {
			if sameBuffer(buf, h) {
				reused++
			}
		}
	}
	require.Equal(t, 32, reused)
	runtime.KeepAlive(held)
}

// What is larger than the largest size is a plain allocation of its own size,
// which Buffers don't keep, and a buffer of no bytes is none. Nor do they
// keep a buffer that they didn't make.
func TestBuffersLeaveWhatIsLargerThanTheirSizesToTheCollector(t *testing.T) {
	t.Parallel()
	b := NewBuffers(12, 23, 32<<20)
	big, kept := b.Get(8<<20 + 1)
	require.False(t, kept)
	require.Len(t, big, 8<<20+1)
	b.Put(big)
	require.Zero(t, b.idleBytes)
	again, kept := b.Get(8<<20 + 1)
	require.False(t, kept)
	require.False(t, sameBuffer(big, again))
	empty, kept := b.Get(0)
	require.False(t, kept)
	require.Empty(t, empty)
	b.Put(empty)
	require.Zero(t, b.idleBytes)
	// Nor is one of a capacity that no Get makes.
	b.Put(make([]byte, 5000))
	require.Zero(t, b.idleBytes)
}

// The idle buffers the collector has freed don't count against the limit for
// long: Buffers whose idle buffers were all freed keep the next put of a size
// they had none of, where counting the freed ones as idle would keep nothing.
func TestBuffersKeepBuffersAfterTheCollectorFreedTheIdleOnes(t *testing.T) {
	t.Parallel()
	b := NewBuffers(12, 23, 32<<20)
	func() {
		var held [][]byte
		for range 32 {
			buf, _ := b.Get(1 << 20)
			held = append(held, buf)
		}
		for _, buf := range held {
			b.Put(buf)
		}
	}()
	require.EqualValues(t, 32<<20, b.idleBytes)
	runtime.GC()
	runtime.GC()
	buf, _ := b.Get(2 << 20)
	b.Put(buf)
	require.EqualValues(t, 2<<20, b.idleBytes, "the freed buffers are not counted idle")
	again, kept := b.Get(2 << 20)
	require.True(t, kept)
	require.True(t, sameBuffer(buf, again), "the buffer put after the collection is the one got")
}
