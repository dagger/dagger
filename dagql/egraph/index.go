package egraph

import "math/bits"

// index finds rows by the hash of what they hold. A slot has a row's number and
// 32 bits of its hash, so whoever asks compares the row itself. Several rows
// can have one hash, and one row can't be in twice.
//
// It is in segments that each grow by a quarter on their own, so no write pays
// for a rehash of the whole.
type index struct {
	segs []indexSeg
	n    int
}

type indexSeg struct {
	slots []uint64 // a tag above a row number, or 0 where it is free
	n     int
}

const (
	indexBits = 6
	indexSegs = 1 << indexBits
	// A segment is at most fillNum/fillDen full.
	fillNum, fillDen = 17, 20
)

// mix spreads x over all 64 bits. No two values give one result.
func mix(x uint64) uint64 {
	x ^= x >> 32
	x *= 0xd6e8feb86659fd93
	x ^= x >> 32
	x *= 0xd6e8feb86659fd93
	return x ^ x>>32
}

// homeOf is where a tag belongs among size slots.
func homeOf(tag uint32, size int) int {
	hi, _ := bits.Mul64(uint64(tag)<<32, uint64(size))
	return int(hi)
}

// probe walks the rows that can have a hash.
type probe struct {
	slots []uint64
	at    int
	tag   uint32
}

// find begins a walk of the rows that can have the hash h. The index mustn't
// change during it.
func (x *index) find(h uint64) probe {
	if x.segs == nil {
		return probe{}
	}
	s := &x.segs[h>>(64-indexBits)]
	return probe{slots: s.slots, at: homeOf(uint32(h), len(s.slots)), tag: uint32(h)}
}

// next returns the next row, or 0 after the last.
func (p *probe) next() uint32 {
	if len(p.slots) == 0 {
		return 0
	}
	for {
		slot := p.slots[p.at]
		if slot == 0 {
			return 0
		}
		if p.at++; p.at == len(p.slots) {
			p.at = 0
		}
		if uint32(slot>>32) == p.tag {
			return uint32(slot)
		}
	}
}

// add puts in a row whose hash is h.
func (x *index) add(h uint64, row uint32) {
	if x.segs == nil {
		x.segs = make([]indexSeg, indexSegs)
	}
	s := &x.segs[h>>(64-indexBits)]
	if (s.n+1)*fillDen > len(s.slots)*fillNum {
		old := s.slots
		s.slots = make([]uint64, max(8, len(old)+len(old)/4+1))
		for _, slot := range old {
			if slot != 0 {
				s.insert(slot)
			}
		}
	}
	s.insert(h<<32 | uint64(row))
	s.n++
	x.n++
}

func (s *indexSeg) insert(slot uint64) {
	i := homeOf(uint32(slot>>32), len(s.slots))
	for s.slots[i] != 0 {
		if i++; i == len(s.slots) {
			i = 0
		}
	}
	s.slots[i] = slot
}

// remove takes out a row whose hash is h, and reports whether it was in.
func (x *index) remove(h uint64, row uint32) bool {
	if x.segs == nil {
		return false
	}
	s := &x.segs[h>>(64-indexBits)]
	size := len(s.slots)
	if size == 0 {
		return false
	}
	want := h<<32 | uint64(row)
	i := homeOf(uint32(h), size)
	for s.slots[i] != want {
		if s.slots[i] == 0 {
			return false
		}
		if i++; i == size {
			i = 0
		}
	}
	s.n--
	x.n--
	// Close the gap, so that a walk that passed the row still finds what
	// comes after it.
	for j := i; ; {
		s.slots[i] = 0
		for {
			if j++; j == size {
				j = 0
			}
			if s.slots[j] == 0 {
				return true
			}
			home := homeOf(uint32(s.slots[j]>>32), size)
			if i <= j && (i < home && home <= j) || i > j && (i < home || home <= j) {
				continue // it can't move back past where it belongs
			}
			break
		}
		s.slots[i] = s.slots[j]
		i = j
	}
}

func (x *index) bytes() (n int64) {
	for i := range x.segs {
		n += int64(cap(x.segs[i].slots)) * 8
	}
	return n
}
