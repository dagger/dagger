package egraph

import (
	"encoding/binary"
	"encoding/hex"
	"strings"

	"github.com/opencontainers/go-digest"
	"github.com/zeebo/xxh3"
)

// kind is how a digest is stored. Nearly all are xxh3, whose 64 bits are held
// in the row. The rest are in the arena, whole: what two digests are equal by
// is never a hash of them.
type kind uint8

const (
	kindShort kind = iota // xxh3, 64 bits
	kindSHA               // sha256, 4 words
	kindText              // any other string: its length, then its bytes
	kindNone              // no digest
)

const (
	shortPrefix = "xxh3:"
	shaPrefix   = "sha256:"
)

// name is a digest taken apart.
type name struct {
	kind kind
	word uint64    // kindShort
	sha  [4]uint64 // kindSHA
	text string    // kindText
}

// parse takes d apart. A digest that isn't written as the digests of its
// algorithm are, such as one with capitals, is kept as the string it is.
func parse(d digest.Digest) name {
	s := string(d)
	switch {
	case len(s) == len(shortPrefix)+16 && strings.HasPrefix(s, shortPrefix):
		if word, ok := parseWord(s[len(shortPrefix):]); ok {
			return name{kind: kindShort, word: word}
		}
	case len(s) == len(shaPrefix)+64 && strings.HasPrefix(s, shaPrefix):
		n := name{kind: kindSHA}
		for i := range n.sha {
			word, ok := parseWord(s[len(shaPrefix)+16*i:][:16])
			if !ok {
				return name{kind: kindText, text: s}
			}
			n.sha[i] = word
		}
		return n
	}
	return name{kind: kindText, text: s}
}

// parseWord reads 16 lowercase hex digits.
func parseWord(s string) (word uint64, ok bool) {
	for i := range len(s) {
		c := s[i]
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c -= 'a' - 10
		default:
			return 0, false
		}
		word = word<<4 | uint64(c)
	}
	return word, true
}

// digest is n put together again.
func (n name) digest() digest.Digest {
	switch n.kind {
	case kindShort:
		var b [len(shortPrefix) + 16]byte
		copy(b[:], shortPrefix)
		putWord(b[len(shortPrefix):], n.word)
		return digest.Digest(b[:])
	case kindSHA:
		var b [len(shaPrefix) + 64]byte
		copy(b[:], shaPrefix)
		for i, word := range n.sha {
			putWord(b[len(shaPrefix)+16*i:], word)
		}
		return digest.Digest(b[:])
	}
	return digest.Digest(n.text)
}

func putWord(b []byte, word uint64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], word)
	hex.Encode(b, raw[:])
}

// hash is the same for equal digests, and only then for two of kindShort.
func (n name) hash() uint64 {
	switch n.kind {
	case kindShort:
		return mix(n.word)
	case kindSHA:
		h := uint64(kindSHA)
		for _, word := range n.sha {
			h = mix(h ^ word)
		}
		return h
	}
	return mix(xxh3.HashString(n.text))
}

// size is how many words n takes in an arena, and at is each of them. One of
// kindShort takes none.
func (n *name) size() uint32 {
	switch n.kind {
	case kindSHA:
		return uint32(len(n.sha))
	case kindText:
		return 1 + textWords(uint64(len(n.text)))
	}
	return 0
}

func (n *name) at(i uint32) uint64 {
	if n.kind == kindSHA {
		return n.sha[i]
	}
	if i == 0 {
		return uint64(len(n.text))
	}
	var raw [8]byte
	copy(raw[:], n.text[8*(i-1):])
	return binary.LittleEndian.Uint64(raw[:])
}

func textWords(size uint64) uint32 { return uint32((size + 7) / 8) }

// readName is the digest whose words at returns, or for kindShort is word.
func readName(k kind, word uint64, at func(uint32) uint64) name {
	n := name{kind: k}
	switch k {
	case kindShort:
		n.word = word
	case kindSHA:
		for i := range n.sha {
			n.sha[i] = at(uint32(i))
		}
	default:
		size := at(0)
		raw := make([]byte, 0, size+8)
		for i := range textWords(size) {
			raw = binary.LittleEndian.AppendUint64(raw, at(1+i))
		}
		n.text = string(raw[:size])
	}
	return n
}

// arena has what is of no fixed size, in runs of words.
type arena struct{ runs[uint64] }

// intern is what a row holds for n: its 64 bits, or where the arena has it.
func (a *arena) intern(n *name) uint64 {
	size := n.size()
	if size == 0 {
		return n.word
	}
	first := a.add(size)
	for i := range size {
		*a.at(first + i) = n.at(i)
	}
	return uint64(first)
}

// forget frees what intern returned for a digest of kind k.
func (a *arena) forget(k kind, word uint64) {
	switch at := uint32(word); k {
	case kindSHA:
		a.drop(at, uint32(len(name{}.sha)))
	case kindText:
		a.drop(at, 1+textWords(*a.at(at)))
	}
}

// interned is the digest intern returned word for.
func (a *arena) interned(k kind, word uint64) name {
	return readName(k, word, func(i uint32) uint64 { return *a.at(uint32(word) + i) })
}

// holds reports whether intern returned word for n, with nothing allocated.
func (a *arena) holds(k kind, word uint64, n *name) bool {
	if k != n.kind {
		return false
	}
	if k == kindShort {
		return word == n.word
	}
	for i := range n.size() {
		if *a.at(uint32(word) + i) != n.at(i) {
			return false
		}
	}
	return true
}
