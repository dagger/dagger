package compressutil

import (
	"math/bits"
	"sync"
	"unsafe"
	"weak"
)

// Buffers keeps idle byte buffers between uses, by size and not by number as
// Kept does: a buffer for each power of two from 1<<minShift to 1<<maxShift
// bytes, and no more bytes idle than its limit, all sizes together. It keeps
// them by weak pointers, as Kept does, so the collector frees what sits idle
// and what is idle adds nothing to what the collector finds live.
//
// A request for more bytes than the largest size, or for none, is a plain
// allocation: Get makes the buffer, and Put leaves it to the collector.
type Buffers struct {
	minShift, maxShift int
	limit              int64

	mu   sync.Mutex
	idle [][]weak.Pointer[byte]
	// idleBytes is the size of the idle buffers, those the collector has
	// freed too, until a Put that finds the limit reached sweeps those out.
	idleBytes int64
}

// NewBuffers is a Buffers of the buffers of 1<<minShift to 1<<maxShift bytes,
// and of at most limit bytes idle.
func NewBuffers(minShift, maxShift int, limit int64) *Buffers {
	return &Buffers{minShift: minShift, maxShift: maxShift, limit: limit, idle: make([][]weak.Pointer[byte], maxShift-minShift+1)}
}

// class is the index of the size of n bytes' buffer, and that size: the least
// power of two from 1<<minShift that holds n. It is not ok for n of none or of
// more than the largest size.
func (b *Buffers) class(n int) (class, size int, ok bool) {
	if n <= 0 || n > 1<<b.maxShift {
		return 0, 0, false
	}
	shift := max(bits.Len(uint(n-1)), b.minShift)
	return shift - b.minShift, 1 << shift, true
}

// Size is how many bytes the buffer Get returns for n holds: the least power
// of two that holds n, and n itself when it has no buffer of its size.
func (b *Buffers) Size(n int) int {
	if _, size, ok := b.class(n); ok {
		return size
	}
	return n
}

// Get returns a buffer of n bytes, with the capacity Size says, and whether it
// is one Put kept.
func (b *Buffers) Get(n int) (buf []byte, kept bool) {
	class, size, ok := b.class(n)
	if !ok {
		return make([]byte, n), false
	}
	b.mu.Lock()
	for len(b.idle[class]) > 0 {
		last := len(b.idle[class]) - 1
		idle := b.idle[class][last]
		b.idle[class] = b.idle[class][:last]
		b.idleBytes -= int64(size)
		if p := idle.Value(); p != nil {
			b.mu.Unlock()
			return unsafe.Slice(p, size)[:n], true
		}
	}
	b.mu.Unlock()
	return make([]byte, n, size), false
}

// Put keeps buf idle, a buffer that Get returned, unless that would leave more
// bytes idle than the limit. A buffer not kept, and one that isn't of a size
// Get makes, is left to the collector. The caller doesn't use buf after it.
func (b *Buffers) Put(buf []byte) {
	class, size, ok := b.class(cap(buf))
	if !ok || cap(buf) != size {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.idleBytes+int64(size) > b.limit {
		b.sweep()
		if b.idleBytes+int64(size) > b.limit {
			return
		}
	}
	b.idle[class] = append(b.idle[class], weak.Make(unsafe.SliceData(buf)))
	b.idleBytes += int64(size)
}

// sweep drops the entries of the buffers the collector has freed.
func (b *Buffers) sweep() {
	b.idleBytes = 0
	for class := range b.idle {
		kept := b.idle[class][:0]
		for _, idle := range b.idle[class] {
			if idle.Value() != nil {
				kept = append(kept, idle)
			}
		}
		b.idle[class] = kept
		b.idleBytes += int64(len(kept)) << (b.minShift + class)
	}
}
