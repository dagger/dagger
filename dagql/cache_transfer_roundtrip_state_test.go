package dagql

import (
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
	for _, value := range first.Values {
		held = append(held, value.SenderNumber)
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
	bundle := exportTestBundle(t, ctx, b, results...)
	sent, err := ReadSentValues(bundle)
	require.NoError(t, err)
	require.Len(t, sent.Order, len(store.entries))
	recipeOf := func(ordinal TransferOrdinal) digest.Digest { return sent.Identities[sent.Place(ordinal)].Recipe }
	number := func(ordinal TransferOrdinal) uint64 { return store.numbers[recipeOf(ordinal)] }
	for _, place := range sent.Order {
		row, id := bundle.Values[place], sent.Identities[place]
		entry := store.entry(store.numbers[id.Recipe])
		// A receiver is a row of its bundle.
		want := entry.identity
		require.Equal(t, want.Receiver == 0, id.Receiver == 0)
		want.Receiver = id.Receiver
		require.Equal(t, want, id)
		record, err := sent.Record(place, number)
		require.NoError(t, err)
		require.Equal(t, roundTripJSON(t, entry.record), roundTripJSON(t, record.StoredRecord))
		require.Equal(t, entry.parts, record.Parts)
		var deps []uint64
		for _, dep := range row.DependencyIDs {
			deps = append(deps, number(TransferOrdinal(dep)))
		}
		require.ElementsMatch(t, entry.deps, deps)
	}
}

// roundTripJSON is the JSON that a stored record has.
func roundTripJSON(t *testing.T, record StoredRecord) string {
	t.Helper()
	var whole []byte
	for _, part := range [][]byte{record.Envelope, record.Call} {
		raw, err := decompressRecordJSON(nil, part, "record")
		require.NoError(t, err)
		whole = append(append(whole, raw...), '\n')
	}
	return string(whole)
}
