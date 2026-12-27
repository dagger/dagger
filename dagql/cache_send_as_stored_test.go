package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// sendAsStoredTestEngine is an engine with a root R whose payload names its
// dependency P, made after unrelated entries, so that no entry's number is
// its place in a bundle.
func sendAsStoredTestEngine(t *testing.T) (context.Context, *Cache, AnyResult, AnyResult) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	for i := range 5 {
		persistedListTestResult(t, ctx, c, srv, fmt.Sprintf("as-stored-padding-%d", i), String("unrelated"))
	}
	p := persistedListTestResult(t, ctx, c, srv, "as-stored-dep", &transferTestValue{Text: "dep"})
	r := persistedListTestResult(t, ctx, c, srv, "as-stored-root", &transferTestValue{Text: "root", Child: rowNumber(p)})
	transferTestDependency(c, ctx, r, p)
	return ctx, c, r, p
}

// sentChild is the entry number a transferTestValue record names as its
// child, as the bundle's encoding carries it.
func sentChild(t *testing.T, sent TransferredValue) uint64 {
	t.Helper()
	var value transferTestValue
	require.NoError(t, json.Unmarshal(sentRecord(t, sent).Envelope.ObjectJSON, &value))
	return value.Child
}

// sentRecord is a bundle value's record as the bundle's encoding carries it.
func sentRecord(t *testing.T, value TransferredValue) PersistedRecord {
	t.Helper()
	var decoded TransferredValue
	require.NoError(t, json.Unmarshal(mustTransferJSON(t, value), &decoded))
	return decoded.Record
}

// requireNamesItself checks that a sent record names itself by its sender
// number, in the record and in its root envelope.
func requireNamesItself(t *testing.T, value TransferredValue) {
	t.Helper()
	require.Equal(t, value.SenderNumber, value.Record.ResultID, "row %d names itself by its entry's number", value.Ordinal)
	if value.Record.Envelope.ResultID != 0 {
		require.Equal(t, value.SenderNumber, value.Record.Envelope.ResultID, "row %d's envelope names its entry's number", value.Ordinal)
	}
}

// An engine's export carries each record as the engine holds it: naming
// itself and the records it references by the engine's own entry numbers,
// not by places in the bundle.
func TestExportSendsRecordsAsTheEngineHoldsThem(t *testing.T) {
	t.Parallel()
	ctx, c, r, p := sendAsStoredTestEngine(t)
	bundle := exportTestBundle(t, ctx, c, r)
	require.Len(t, bundle.Values, 2)
	for _, value := range bundle.Values {
		requireNamesItself(t, value)
		if value.SenderNumber == rowNumber(r) {
			require.Equal(t, rowNumber(p), sentChild(t, value), "R names P by P's entry number")
		}
	}
}

// A store sends each record at its own entry numbers, in which it had the record written
// (SentValues.Record): the record names itself and those it references by them.
func TestAStoreSendsRecordsAtItsOwnNumbers(t *testing.T) {
	t.Parallel()
	ctx, c, r, p := sendAsStoredTestEngine(t)
	store := newTestStore(t)
	store.merge(exportTestBundle(t, ctx, c, r))
	rStored, pStored := store.numberOf(c, r), store.numberOf(c, p)
	require.NotEqual(t, rowNumber(r), rStored)

	got := store.bundle(rStored)
	require.Len(t, got.Values, 2)
	for _, value := range got.Values {
		requireNamesItself(t, value)
		if value.SenderNumber == rStored {
			require.Equal(t, pStored, sentChild(t, value), "R names P by the store's number")
		}
	}
}

// A record that names a number no row of its bundle has is refused, and the
// merge changes nothing.
func TestMergeValuesRefusesAReferenceOutsideTheBundle(t *testing.T) {
	t.Parallel()
	ctx, c, r, _ := sendAsStoredTestEngine(t)
	bundle := exportTestBundle(t, ctx, c, r)
	var broken ValueBundle
	require.NoError(t, json.Unmarshal(mustTransferJSON(t, bundle), &broken))
	for i := range broken.Values {
		if broken.Values[i].SenderNumber != rowNumber(r) {
			continue
		}
		payload, err := json.Marshal(&transferTestValue{Text: "root", Child: 424242})
		require.NoError(t, err)
		broken.Values[i].Record.Envelope.ObjectJSON = payload
	}
	bctx, b, _ := transferTestCache(t)
	b.egraphMu.RLock()
	before := len(b.resultsByID)
	b.egraphMu.RUnlock()
	_, err := b.MergeValues(bctx, cloudCacheID, broken)
	require.ErrorContains(t, err, "424242")
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	require.Len(t, b.resultsByID, before)
}
