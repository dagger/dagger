package dagql

import (
	"fmt"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
)

// bundleIdentities derives the identities of a bundle's rows from their records'
// calls. A call's digests are over those of the calls that it refers to, so a row
// stands for its number in the calls of the rows above it, with its own call and
// the V of what it holds. A held row, which has no record, stands with the frame
// of its entry.
type bundleIdentities struct {
	capture *HeldCapturedClosure
	// rows are the rows that stand for their numbers so far.
	rows map[uint64]*sharedResult
}

// rowIdentity is the identity of a bundle's row: that of its call, whose term is
// over the Vs of its inputs, and the call's K.
type rowIdentity struct {
	transferIdentityPlan
	key digest.Digest
}

// plan returns the identity of row, which the bundle carries as value. The rows
// that its call refers to come first.
func (ids *bundleIdentities) plan(row *capturedTransferRow, value TransferredValue) (rowIdentity, error) {
	frame := value.Record.Call.clone()
	if err := walkTransferCalls(frame, func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
		if ref.ResultID == 0 {
			return nil
		}
		below := ids.rows[ref.ResultID]
		if below == nil {
			held := ids.capture.rows[sharedResultID(ref.ResultID)]
			if held == nil || !held.held {
				return fmt.Errorf("transfer reference %d names no row", ref.ResultID)
			}
			var err error
			if below, err = ids.standHeld(held); err != nil {
				return err
			}
		}
		ref.shared = below
		return nil
	}); err != nil {
		return rowIdentity{}, err
	}
	// Nothing of a plan is read from a cache, as each reference has its call.
	stand := ids.stand(value.Number, frame)
	plan, err := (*Cache)(nil).transferIdentityPlanOf(stand)
	if err != nil {
		return rowIdentity{}, err
	}
	key, err := (*Cache)(nil).callKey(frame)
	if err != nil {
		return rowIdentity{}, err
	}
	v := key
	switch {
	case value.Run != nil:
		v = value.Run.Value()
	case frame.canDiffer():
		// It hasn't run, and its V stands for the entry (TransferredValue.Run).
		v = ids.capture.cache.runValue(&sharedResult{id: row.shared.id, replacements: row.replacements})
	}
	if v != plan.recipe {
		stand.setValue(v)
	}
	return rowIdentity{transferIdentityPlan: plan, key: key}, nil
}

func (ids *bundleIdentities) stand(number uint64, frame *ResultCall) *sharedResult {
	row := &sharedResult{}
	row.storeResultCall(frame)
	if ids.rows == nil {
		ids.rows = map[uint64]*sharedResult{}
	}
	ids.rows[number] = row
	return row
}

// standHeld has the held row stand for its number, with what a call takes of its
// frame: its recipe digest, and the digests that name its content, by which a
// call takes the module it runs.
func (ids *bundleIdentities) standHeld(held *capturedTransferRow) (*sharedResult, error) {
	recipe, err := held.frame.deriveRecipeDigest(ids.capture.cache)
	if err != nil {
		return nil, fmt.Errorf("held row %d: %w", held.shared.id, err)
	}
	frame := &ResultCall{ExtraDigests: held.frame.ExtraDigests}
	frame.knowRecipeDigest(recipe)
	row := ids.stand(uint64(held.shared.id), frame)
	if held.v != recipe {
		row.setValue(held.v)
	}
	return row, nil
}

// aboutOf is what a bundle says of a record's call to a store that doesn't read
// the record (TransferredValue.About). parts are the record's, and id is the
// identity of its call.
func aboutOf(rec PersistedRecord, parts TransferredRecordParts, id rowIdentity) *protocol.About {
	about := &protocol.About{
		Recipe:            id.recipe,
		FollowsFromInputs: !id.frame.canDiffer(),
		Self:              id.self,
		Extras:            transferExtras(id.frame.ExtraDigests),
		Imported:          rec.Envelope.Imported,
		HoldsNoValue:      holdsNoValue(rec.Envelope.Kind, parts),
	}
	if id.key != id.recipe {
		about.Key = id.key
	}
	for i, input := range id.inputs {
		about.Inputs = append(about.Inputs, protocol.Input{Digest: input, Result: id.provenance[i] == egraphInputProvenanceKindResult})
	}
	about.Field, _, about.Type = debugResultCallSummary(id.frame)
	return about
}
