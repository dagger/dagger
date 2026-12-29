package dagql

import (
	"encoding/json"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// The values of a check's bundle go from an engine through a store to a second engine,
// which takes one root and what is below it first, and then all, so that the second bundle
// has held rows. The second engine then has every value as the store has it, under the
// same recipe: what it would send of them is what the store keeps, but for the numbers.
func TestTransferRoundTripState(t *testing.T) {
	t.Parallel()
	store, roots := storeTestPool(t)
	ctx, b, _ := transferTestCache(t)

	first := store.bundle(roots[0])
	reply, err := b.MergeValues(ctx, cloudCacheID, first)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	var held []uint64
	for _, value := range first.Rows {
		held = append(held, value.Number)
	}
	reply, err = b.MergeValues(ctx, cloudCacheID, store.bundleFor(held, roots...))
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.NotZero(t, reply.Rows.Held, "the second bundle has held rows")
	require.Equal(t, MergeRowCounts{Held: reply.Rows.Held, Created: len(store.entries) - len(held)}, reply.Rows)

	var results []AnyResult
	for _, root := range reply.Roots {
		res, release, err := b.HoldEntry(ctx, root.Number)
		require.NoError(t, err)
		defer func() { require.NoError(t, release(ctx)) }()
		results = append(results, res)
	}
	bundle := uploadTestBundle(t, ctx, b, results...)
	require.Len(t, bundle.Rows, len(store.entries))
	// The store's numbers, by the second engine's.
	numbers := map[uint64]uint64{}
	recipes := map[TransferOrdinal]digest.Digest{}
	for _, row := range bundle.Rows {
		numbers[row.Number], recipes[row.Ordinal] = store.numbers[row.About.Recipe], row.About.Recipe
	}
	for _, row := range bundle.Rows {
		entry := store.entry(numbers[row.Number])
		about := entry.about
		about.Imported = true
		require.Equal(t, &about, row.About)
		require.Equal(t, &entry.parts, row.Parts)

		var record PersistedRecord
		require.NoError(t, json.Unmarshal(entry.record, &record))
		sent := map[uint64]uint64{record.ResultID: entry.number}
		var deps []digest.Digest
		for _, dep := range entry.deps {
			sent[dep.sender] = dep.entry
			deps = append(deps, store.entry(dep.entry).about.Recipe)
		}
		var got []digest.Digest
		for _, dep := range row.Deps {
			got = append(got, recipes[dep])
		}
		require.ElementsMatch(t, deps, got)
		record.Envelope.Imported = true
		require.Equal(t, roundTripJSON(t, record, sent), roundTripJSON(t, row.Record, numbers))
	}
}

// roundTripJSON is the JSON of a record once the numbers that it has are the others that
// numbers has for them.
func roundTripJSON(t *testing.T, record PersistedRecord, numbers map[uint64]uint64) string {
	t.Helper()
	record, err := VisitEncodedReferences(record, func(ref *PersistedRef) error {
		if ref.RecipeID == nil && ref.ResultID != 0 {
			require.Contains(t, numbers, ref.ResultID)
			ref.ResultID = numbers[ref.ResultID]
		}
		return nil
	})
	require.NoError(t, err)
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	return string(raw)
}
