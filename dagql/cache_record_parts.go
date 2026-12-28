package dagql

import (
	"maps"
	"slices"
	"strings"
	"sync"
)

// declaredPart is one part a record declares absent or pending: its address and
// that address's key, its state and the kind of its value, which the check of a
// bundle's own outputs reads.
type declaredPart struct {
	key     string
	address PersistedPartAddress
	state   string
	kind    string
}

// output is the part as an output of the record's mapping, with what a check
// of an output against it reads (checkOutputPart).
func (p declaredPart) output() CapturedCodecOutput {
	return CapturedCodecOutput{Address: p.address, State: p.state, ValueKind: p.kind}
}

// declaredPartsOf returns the parts of outputs declared absent or pending.
func declaredPartsOf(outputs []CapturedCodecOutput) ([]declaredPart, error) {
	var parts []declaredPart
	for _, output := range outputs {
		if output.State != "absent" && output.State != "pending" {
			continue
		}
		key, err := partAddressKey(output.Address)
		if err != nil {
			return nil, err
		}
		kind := output.ValueKind
		if output.Value != nil {
			kind = output.Value.Kind
		}
		parts = append(parts, declaredPart{key: key, address: output.Address, state: output.State, kind: kind})
	}
	return parts, nil
}

// transferredPartsOf returns the parts of rec as a bundle carries them. Each of
// its payloads is decoded through memos.
func transferredPartsOf(rec PersistedRecord, memos payloadMemos) (TransferredRecordParts, error) {
	outputs, err := mapMemoTransferredOutputs(rec, memos)
	if err != nil {
		return TransferredRecordParts{}, err
	}
	// A record with an output at an address that has no key declares none.
	declared, err := declaredPartsOf(outputs)
	complete, copied := memoRecordPartKeys(rec, memos)
	parts := transferredRecordParts(declared, complete, copied)
	parts.OperationPending = err == nil && pendingOperationListed(outputs)
	return parts, nil
}

// pendingOperationListed reports whether a record's operation hadn't completed
// when the record was made, and outputs, the record's, list every part that it
// makes (TransferredRecordParts.OperationPending). They may not while the
// payload's metadata is pending.
func pendingOperationListed(outputs []CapturedCodecOutput) (pending bool) {
	for _, output := range outputs {
		if output.Address.Part == "metadata" && output.State == "pending" {
			return false
		}
		pending = pending || output.OperationPending
	}
	return pending
}

// transferredRecordParts are a record's parts as a bundle carries them
// (TransferredValue.Parts): those whose keys are complete, which it proves
// complete, those it declares absent or pending, and those its step only
// copies, each sorted by its key.
func transferredRecordParts(declared []declaredPart, complete []string, copied map[string]bool) TransferredRecordParts {
	var parts TransferredRecordParts
	for _, key := range complete {
		parts.Complete = appendPartAddress(parts.Complete, key)
	}
	for _, key := range slices.Sorted(maps.Keys(copied)) {
		parts.Copied = appendPartAddress(parts.Copied, key)
	}
	sorted := slices.Clone(declared)
	slices.SortStableFunc(sorted, func(a, b declaredPart) int { return strings.Compare(a.key, b.key) })
	for _, part := range sorted {
		parts.Declared = append(parts.Declared, TransferredDeclaredPart{Address: part.address, State: part.state, Kind: part.kind})
	}
	return parts
}

// holdsNoValue reports whether a record of an envelope of kind, with parts,
// holds nothing that a run computed (protocol.About.HoldsNoValue). A record of
// an object that is still lazy holds none: it has a part its step makes that is
// pending, and none such that is complete, so whoever gets it makes the object
// again. Complete metadata counts as a value also where the step only copies it:
// it carries what a step below computed, such as from its inputs' files, and the
// record doesn't show which did. Every other record holds a value: a scalar, a
// list, a reference, or an object with nothing left to make.
func holdsNoValue(kind string, parts TransferredRecordParts) bool {
	if kind != persistedResultKindObject {
		return false
	}
	copied, absent, lazy := map[string]bool{}, map[string]bool{}, false
	for _, key := range partAddressKeys(parts.Copied) {
		copied[key] = true
	}
	for _, part := range parts.Declared {
		key, err := partAddressKey(part.Address)
		switch {
		case err != nil:
		case part.State == "absent":
			// It is complete, and holds nothing.
			absent[key] = true
		case !copied[key]:
			lazy = true
		}
	}
	return lazy && !slices.ContainsFunc(parts.Complete, func(address PersistedPartAddress) bool {
		key, err := partAddressKey(address)
		return err != nil || !absent[key] && (!copied[key] || address.Part == "metadata")
	})
}

// partKeySet is a sorted set of part keys, of which every holder of the same
// set shares one copy (sharedPartKeys).
type partKeySet struct {
	keys []string
}

// partKeySets are the copies sharedPartKeys hands out, by their keys joined.
var partKeySets sync.Map

// sharedPartKeys returns the shared copy of the set of keys, sorted, or nil
// for none: the records an engine merges prove only a few distinct sets of
// complete parts, so each keeps a reference to its set's copy.
func sharedPartKeys(keys []string) *partKeySet {
	if len(keys) == 0 {
		return nil
	}
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	joined := strings.Join(keys, "\x00")
	if set, ok := partKeySets.Load(joined); ok {
		return set.(*partKeySet)
	}
	set, _ := partKeySets.LoadOrStore(joined, &partKeySet{keys: keys})
	return set.(*partKeySet)
}

// list returns the set's keys, which its holders share and don't change, or
// none for a nil set.
func (s *partKeySet) list() []string {
	if s == nil {
		return nil
	}
	return s.keys
}
