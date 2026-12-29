//go:build unix

package dagql

import (
	"maps"
	"slices"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// The restorer's own work on a file's parts
// (engine/remotecache/restore.go), copied as this build has it, for the
// benchmarks in cache_restore_kept_benchmark_test.go. It is code under test
// and not fixture, so a build that restores otherwise has its own copy.

// restorerFile is what the restorer keeps of a file's records as its parts
// merge (restoreFile).
type restorerFile struct {
	entries  []uint64
	complete [][]PersistedPartAddress
	// replacements are, by place, the replacement count of each entry of
	// entries, with which a held row of a later part names it (heldAs).
	replacements []uint64
	placed       map[uint64]int
	// other are, by place, the records whose entry may not hold their value
	// (MergedValue.Other).
	other map[int]protocol.OtherValue
}

// beforeMerge is what the restorer does with a checked part before it merges
// it (restorer.mergePart).
func (f *restorerFile) beforeMerge(checked *CheckedValues) { checked.NameHeldRows(f.heldAs) }

// noteEntries is restoreFile.noteEntries.
func (f *restorerFile) noteEntries(part ValueBundle, reply MergeReply) {
	if f.placed == nil {
		f.placed = map[uint64]int{}
	}
	landed := make(map[TransferOrdinal]MergedValue, len(reply.Values))
	for _, value := range reply.Values {
		landed[value.Ordinal] = value
	}
	for _, value := range part.Rows {
		if value.Held != nil {
			continue
		}
		merged := landed[value.Ordinal]
		if i, ok := f.placed[value.Number]; ok {
			// Carried again, as a later segment carries a record that
			// changed: its place stays, and what its later copy landed as
			// stands for it.
			if merged.Number != 0 {
				f.entries[i], f.complete[i], f.replacements[i] = merged.Number, merged.Parts, merged.Replacements
				f.noteOther(i, merged)
			}
			continue
		}
		f.placed[value.Number] = len(f.entries)
		f.entries = append(f.entries, merged.Number)
		f.complete = append(f.complete, merged.Parts)
		f.replacements = append(f.replacements, merged.Replacements)
		f.noteOther(len(f.entries)-1, merged)
	}
}

// noteOther is restoreFile.noteOther.
func (f *restorerFile) noteOther(i int, merged MergedValue) {
	if !merged.Other || merged.Number == 0 {
		delete(f.other, i)
		return
	}
	if f.other == nil {
		f.other = map[int]protocol.OtherValue{}
	}
	name := merged.Name.EntryName
	name.Value = merged.V
	f.other[i] = protocol.OtherValue{Number: merged.Number, Replacements: merged.Replacements, EntryName: name}
}

// others is restoreFile.others.
func (f *restorerFile) others() []protocol.OtherValue {
	var others []protocol.OtherValue
	for _, i := range slices.Sorted(maps.Keys(f.other)) {
		others = append(others, f.other[i])
	}
	return others
}

// heldAs is restoreFile.heldAs.
func (f *restorerFile) heldAs(sender uint64) (PlacedRow, bool) {
	i, ok := f.placed[sender]
	if !ok || f.entries[i] == 0 {
		return PlacedRow{}, false
	}
	_, other := f.other[i]
	return PlacedRow{Number: f.entries[i], Replacements: f.replacements[i], Other: other}, true
}

// finish is what the restorer does once a file's last part merged
// (restorer.finish).
func (f *restorerFile) finish() {
	f.others()
	packCompleteParts(f.complete)
}
