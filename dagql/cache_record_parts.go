package dagql

import (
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
	parts := transferredRecordParts(declared, memoRecordCompletePartKeys(rec, memos))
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
// complete, and those it declares absent or pending, each sorted by its key.
func transferredRecordParts(declared []declaredPart, complete []string) TransferredRecordParts {
	var parts TransferredRecordParts
	for _, key := range complete {
		parts.Complete = appendPartAddress(parts.Complete, key)
	}
	sorted := slices.Clone(declared)
	slices.SortStableFunc(sorted, func(a, b declaredPart) int { return strings.Compare(a.key, b.key) })
	for _, part := range sorted {
		parts.Declared = append(parts.Declared, TransferredDeclaredPart{Address: part.address, State: part.state, Kind: part.kind})
	}
	return parts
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
