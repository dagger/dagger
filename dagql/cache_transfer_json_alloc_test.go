//go:build go1.27 && goexperiment.jsonv2

package dagql

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A value whose record a store has compressed is written into its holder's
// encoder in place: its envelope and call frame are decompressed into the
// encoder's spare buffer, not each into a buffer of its own. Encoding a
// bundle of such values allocated more than the values' envelopes and
// frames came to decompressed.
//
// Not parallel: it counts the process's allocation, which other tests
// running beside it would change.
func TestStoredValueIsWrittenInPlace(t *testing.T) {
	store := newTestStore(t)
	stored := store.built(nil, store.merge(mergeTestRecords(t, 100))...)
	var bodies int
	var largest int64
	for _, v := range stored.Values {
		require.NotNil(t, v.storedEnvelope)
		require.NotNil(t, v.storedCall)
		bodies += int(v.storedEnvelopeBytes + v.storedCallBytes)
		largest = max(largest, max(v.storedEnvelopeBytes, v.storedCallBytes))
	}

	// What the decoder allocates of its own decompressing the same bodies,
	// each into one buffer that holds it: nothing, but under the race
	// detector, which empties at random the sync.Pool the decoder keeps its
	// tables in. The encoding decompresses each body once too, and is
	// counted less the decoder's own.
	codecs, err := recordJSONCodec()
	require.NoError(t, err)
	scratch := make([]byte, 0, largest)
	decompress := func() {
		for _, v := range stored.Values {
			for _, compressed := range [][]byte{v.storedEnvelope, v.storedCall} {
				if scratch, err = codecs.decoder.DecodeAll(compressed, scratch[:0]); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	// Encoded to a writer that keeps nothing: what is counted is the
	// encoding's, not a destination's growth.
	var written countingWriter
	encode := func() {
		written = 0
		if err := jsonv2.MarshalWrite(&written, stored, json.DefaultOptionsV1()); err != nil {
			t.Fatal(err)
		}
	}
	encode()
	decompress()
	const runs = 5
	allocatedBy := func(f func()) float64 {
		var total uint64
		for range runs {
			runtime.GC()
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			f()
			runtime.ReadMemStats(&after)
			total += after.TotalAlloc - before.TotalAlloc
		}
		return float64(total) / runs
	}
	decoder := allocatedBy(decompress)
	allocated := allocatedBy(encode) - decoder
	t.Logf("%.0f bytes allocated encoding %d values whose envelopes and frames are %d bytes decompressed, %d bytes of JSON in all, less %.0f the decoder allocates of its own", allocated, len(stored.Values), bodies, written, decoder)
	require.Less(t, allocated, 0.5*float64(bodies))
}

// countingWriter counts what is written to it, and keeps none of it.
type countingWriter int

func (w *countingWriter) Write(p []byte) (int, error) {
	*w += countingWriter(len(p))
	return len(p), nil
}
