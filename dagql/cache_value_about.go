package dagql

import (
	"fmt"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
)

// bundleIdentities derives the identities of a bundle's rows from their records'
// calls. A call's digests are over those of the calls that it refers to, so a row
// stands for its number in the calls of the rows above it: with its own call, or,
// as a held row, with one that has its recipe.
type bundleIdentities struct {
	// rows are the rows that stand for their numbers so far.
	rows map[uint64]*sharedResult
	// held returns the recipe of the held row of a number, if it is one.
	held func(number uint64) (digest.Digest, bool)
}

// plan returns the identity of the row of a number, whose record has call. The rows
// that call refers to come first.
func (ids *bundleIdentities) plan(number uint64, call *ResultCall) (transferIdentityPlan, error) {
	frame := call.clone()
	if err := walkTransferCalls(frame, func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
		if ref.ResultID == 0 {
			return nil
		}
		row := ids.rows[ref.ResultID]
		if row == nil {
			recipe, ok := ids.held(ref.ResultID)
			if !ok {
				return fmt.Errorf("transfer reference %d names no row", ref.ResultID)
			}
			stand := &ResultCall{}
			stand.knowRecipeDigest(recipe)
			row = ids.add(ref.ResultID, stand)
		}
		ref.shared = row
		return nil
	}); err != nil {
		return transferIdentityPlan{}, err
	}
	// Nothing of a plan is read from a cache, as each reference has its call.
	return (*Cache)(nil).transferIdentityPlanOf(ids.add(number, frame))
}

func (ids *bundleIdentities) add(number uint64, frame *ResultCall) *sharedResult {
	row := &sharedResult{}
	row.storeResultCall(frame)
	if ids.rows == nil {
		ids.rows = map[uint64]*sharedResult{}
	}
	ids.rows[number] = row
	return row
}

// aboutOf is what a bundle says of a record's call to a store that doesn't read
// the record (TransferredValue.About). plan is the call's identity.
func aboutOf(rec PersistedRecord, plan transferIdentityPlan) *protocol.About {
	about := &protocol.About{Recipe: plan.recipe, Self: plan.self, Extras: transferExtras(plan.frame.ExtraDigests), Imported: rec.Envelope.Imported}
	for i, input := range plan.inputs {
		about.Inputs = append(about.Inputs, protocol.Input{Digest: input, Result: plan.provenance[i] == egraphInputProvenanceKindResult})
	}
	about.Field, _, about.Type = debugResultCallSummary(plan.frame)
	return about
}
