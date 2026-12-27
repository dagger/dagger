package dagql

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// A value encodes to the same JSON whether its holder's encoder writes it in
// place or copies MarshalJSON's bytes: one whose record a store has
// compressed, one that an engine sends, and a held row, alone and inside a
// bundle.
func TestTransferredValueEncodesTheSameInPlace(t *testing.T) {
	t.Parallel()
	bundle := mergeTestRecords(t, 20)
	store := newTestStore(t)
	stored := store.built(nil, store.merge(bundle)...)
	require.NotNil(t, stored.Values[0].storedEnvelope)

	values := append([]TransferredValue{}, stored.Values...)
	values = append(values, bundle.Values...)
	held := bundle.Values[0]
	held.Record = PersistedRecord{ResultID: held.SenderNumber}
	held.Held = testDigest("held")
	values = append(values, held)
	for i, v := range values {
		want, err := v.MarshalJSON()
		require.NoError(t, err, "value %d", i)
		got, err := json.Marshal(v)
		require.NoError(t, err, "value %d", i)
		require.Equal(t, string(want), string(got), "value %d", i)
	}
	for _, b := range []ValueBundle{stored, bundle} {
		got, err := json.Marshal(b)
		require.NoError(t, err)
		var copied []json.RawMessage
		for _, v := range b.Values {
			raw, err := v.MarshalJSON()
			require.NoError(t, err)
			copied = append(copied, raw)
		}
		var want map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &want))
		gotValues, err := json.Marshal(copied)
		require.NoError(t, err)
		require.Equal(t, string(gotValues), string(want["values"]))
	}
}
