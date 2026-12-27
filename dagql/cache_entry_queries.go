package dagql

import (
	"slices"

	"github.com/opencontainers/go-digest"
)

// EquivalentEntries returns the numbers of the entries in the class that dig
// names, sorted, read under one hold. It is nil when no class has the digest.
// An entry's number stays its own while its class changes or is freed, so
// the numbers are safe to keep past the call.
func (c *Cache) EquivalentEntries(dig string) []uint64 {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	var numbers []uint64
	for id := range c.entriesOfClassLocked(c.classOfDigestLocked(dig)) {
		if c.resultsByID[id] != nil {
			numbers = append(numbers, uint64(id))
		}
	}
	slices.Sort(numbers)
	return numbers
}

// TermEntries returns the numbers of the entries a call's term matches, as
// the structural lookup matches it: its self digest over its inputs'
// classes. They are the entries of the matching terms' output classes,
// sorted, read under one hold, as EquivalentEntries names a class's. It is
// nil when an input has no class or no term matches.
func (c *Cache) TermEntries(self digest.Digest, inputs []digest.Digest) []uint64 {
	if self == "" {
		return nil
	}
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	var numbers []uint64
	classes, _ := c.classesOfTermLocked(self, inputs)
	for _, class := range classes {
		for id := range c.entriesOfClassLocked(class) {
			if c.resultsByID[id] != nil {
				numbers = append(numbers, uint64(id))
			}
		}
	}
	slices.Sort(numbers)
	return slices.Compact(numbers)
}
