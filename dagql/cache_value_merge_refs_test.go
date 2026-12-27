package dagql

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// An engine prepares each record of a bundle the Cloud stored as validating
// it in full and then relocating every reference it makes, its offers'
// included, would: one visit of its references checks and relocates them.
func TestMergePreparationRelocatesAsValidateThenVisit(t *testing.T) {
	t.Parallel()
	store, roots := storeTestPool(t)
	bundle := store.bundle(roots...)
	// Each part is owned by its row's dependencies, as an engine that
	// captured it from its row's inputs offers it.
	deps := map[TransferOrdinal][]uint64{}
	for _, row := range bundle.Rows {
		deps[row.Ordinal] = plainOrdinals(row.Deps)
	}
	for i := range bundle.Outputs {
		output := &bundle.Outputs[i]
		if output.Chain != nil {
			output.Owner = &PersistedOfferOwner{DependencyIDs: slices.Clone(deps[output.Ordinal])}
		}
	}

	// Without their parts, the records are prepared as they land, as a
	// merge prepares an engine's.
	for i := range bundle.Rows {
		bundle.Rows[i].Parts = nil
	}
	ctx, engine, _ := transferTestCache(t)
	// The test reads each row's record as the bundle carried it, from the
	// prepared merge: the preparation keeps its copies of them.
	engine.testKeepRecordCopies = true
	// Provisional numbers start past the ordinals, so that relocating
	// changes every reference.
	engine.egraphMu.Lock()
	engine.nextSharedResultID.Store(10_000)
	engine.egraphMu.Unlock()
	prep, err := engine.prepareValueMerge(ctx, cloudCacheID, bundle, false, false)
	require.NoError(t, err)
	require.Empty(t, prep.stale)
	require.Equal(t, uint64(10_000), prep.firstID)

	// A record names the rows by numbers of its own, which its row says, and an offer,
	// which was an output of the bundle, by their ordinals.
	offers, owned, children := 0, 0, 0
	for _, id := range prep.order {
		row := prep.index[id]
		record := row.Record
		record.Envelope.PendingOffers = nil
		require.NoError(t, validateTransferRecord(record, row.DepNumbers))
		ordinals := map[uint64]uint64{record.ResultID: id}
		for i, number := range row.DepNumbers {
			ordinals[number] = uint64(row.Deps[i])
		}
		var refs []uint64
		relocate := func(ordinalOf func(uint64) uint64) func(*PersistedRef) error {
			return func(ref *PersistedRef) error {
				if ref.RecipeID == nil && ref.ResultID != 0 {
					if ref.Kind == PersistedRefChild {
						children++
					}
					ref.ResultID = prep.firstID + ordinalOf(ref.ResultID) - 1
					refs = append(refs, ref.ResultID)
				}
				return nil
			}
		}
		want, err := VisitEncodedReferences(record, relocate(func(number uint64) uint64 {
			require.Contains(t, ordinals, number)
			return ordinals[number]
		}))
		require.NoError(t, err)
		want.Envelope.PendingOffers, err = clonePartOffers(row.Record.Envelope.PendingOffers)
		require.NoError(t, err)
		for i := range want.Envelope.PendingOffers {
			require.NoError(t, visitPersistedPartOffer(&want.Envelope.PendingOffers[i], nil, relocate(func(ordinal uint64) uint64 { return ordinal })))
		}
		want.Envelope.Imported = true
		want.Call = prep.records[id].Call
		offers += len(want.Envelope.PendingOffers)
		for _, offer := range want.Envelope.PendingOffers {
			owned += len(offer.Owner.DependencyIDs)
		}
		slices.Sort(refs)

		gotJSON, err := json.Marshal(prep.records[id])
		require.NoError(t, err)
		wantJSON, err := json.Marshal(want)
		require.NoError(t, err)
		require.JSONEq(t, string(wantJSON), string(gotJSON), "row %d", id)
		require.Equal(t, slices.Compact(refs), prep.refs[id], "row %d", id)
	}
	require.NotZero(t, offers, "the bundle carries offers")
	require.NotZero(t, owned, "the offers reference rows")
	require.NotZero(t, children, "the payloads reference rows")
}

// A payload reference to a row the record doesn't depend on is refused, as
// a call reference is, by a merge that prepares the record as it lands: one
// whose value carries no parts, as an engine sends it. A record from the
// Cloud carrying its parts is refused at its first use instead
// (TestMergedSetWithOneBadPayloadMissesOnlyThatRecord).
func TestMergeValuesRefusesUndeclaredPayloadReference(t *testing.T) {
	t.Parallel()
	store, roots := storeTestPool(t)
	// The bundle without its records' parts.
	bundle := store.bundle(roots[0])
	for i := range bundle.Rows {
		bundle.Rows[i].Parts = nil
	}
	var target *TransferredValue
	for i := range bundle.Rows {
		if len(bundle.Rows[i].Deps) == 1 {
			target = &bundle.Rows[i]
			break
		}
	}
	require.NotNil(t, target)
	var other TransferOrdinal
	for _, row := range bundle.Rows {
		if row.Ordinal != target.Ordinal && row.Ordinal != target.Deps[0] {
			other = row.Ordinal
			break
		}
	}
	require.NotZero(t, other)
	value := new(transferTestValue)
	require.NoError(t, json.Unmarshal(target.Record.Envelope.ObjectJSON, value))
	require.Equal(t, target.DepNumbers[0], value.Child)
	value.Child = bundle.Rows[other-1].Record.ResultID
	var err error
	target.Record.Envelope.ObjectJSON, err = json.Marshal(value)
	require.NoError(t, err)

	ctx, engine, _ := transferTestCache(t)
	_, err = engine.MergeValues(ctx, cloudCacheID, bundle)
	require.ErrorContains(t, err, "not a direct dependency")
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	require.Empty(t, engine.resultsByID)
}

// plainOrdinals are a row's dependencies as the numbers that an offer's owner
// names rows by.
func plainOrdinals(ordinals []TransferOrdinal) []uint64 {
	var out []uint64
	for _, ordinal := range ordinals {
		out = append(out, uint64(ordinal))
	}
	return out
}
