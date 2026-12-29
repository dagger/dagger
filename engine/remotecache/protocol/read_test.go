package protocol_test

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// readTestBody gives a merge request's body to decode in one pass.
func readTestBody(env protocol.Envelope) any {
	if env.Re == 0 && env.Type == protocol.TypeMerge {
		return &protocol.Merge[dagql.PersistedRecord]{}
	}
	return nil
}

func readTestMessage(t testing.TB, id, re uint64, typ protocol.Type, body any) []byte {
	t.Helper()
	env, err := protocol.NewEnvelope(id, re, typ, body)
	require.NoError(t, err)
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	return raw
}

// ReadEnvelope decodes a message NewEnvelope wrote, whose type comes before
// its body, straight into the body bodyFor gives, leaving the raw Body nil.
// Every other message reads exactly as json.Unmarshal into an Envelope reads
// it, its raw Body included, and a message Unmarshal refuses is refused.
func TestReadEnvelope(t *testing.T) {
	merge := protocol.Merge[dagql.PersistedRecord]{Bundle: testBundle(), Lookup: 3}
	env, body, err := protocol.ReadEnvelope(readTestMessage(t, 9, 0, protocol.TypeMerge, merge), readTestBody)
	require.NoError(t, err)
	require.Equal(t, protocol.Envelope{ID: 9, Type: protocol.TypeMerge}, env)
	require.Equal(t, &merge, body)

	for name, raw := range map[string][]byte{
		"no body for the type": readTestMessage(t, 10, 4, protocol.TypeLookedUp, protocol.LookedUp{Misses: []protocol.LookedUpMiss{{Status: protocol.LookupDeferred}}}),
		"a reply":              readTestMessage(t, 11, 2, protocol.TypeMerge, merge),
		"body before type":     []byte(`{"body": {"bundle": {"roots": [{"ordinal": 3}]}}, "id": 12, "type": "merge"}`),
		"other key case":       []byte(`{"ID": 13, "Type": "merge", "Body": {"bundle": {"roots": [{"ordinal": 3}]}}}`),
		"unknown key":          []byte(`{"id": 14, "type": "merge", "extra": 1, "body": {"bundle": {"roots": [{"ordinal": 3}]}}}`),
		"a body it can't read": []byte(`{"id": 15, "type": "merge", "body": {"bundle": {"roots": "three"}}}`),
	} {
		t.Run(name, func(t *testing.T) {
			var want protocol.Envelope
			require.NoError(t, json.Unmarshal(raw, &want))
			env, body, err := protocol.ReadEnvelope(raw, readTestBody)
			require.NoError(t, err)
			require.Nil(t, body)
			require.Equal(t, want, env)
		})
	}

	for name, raw := range map[string]string{
		"truncated":     `{"id": 1, "type": "merge", "body": {"bundle": `,
		"trailing data": `{"id": 1, "type": "merge", "body": {"bundle": {"roots": [{"ordinal": 3}]}}} x`,
		"not an object": `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			var want protocol.Envelope
			require.Error(t, json.Unmarshal([]byte(raw), &want))
			_, _, err := protocol.ReadEnvelope([]byte(raw), readTestBody)
			require.Error(t, err)
		})
	}
}

// readTestBundle is a merge's bundle of n records of about 4 KB.
func readTestBundle(t testing.TB, n int) dagql.ValueBundle {
	t.Helper()
	bundle := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}}
	payload, err := json.Marshal(map[string]string{"text": strings.Repeat("a module's function, described ", 128)})
	require.NoError(t, err)
	for i := range n {
		bundle.Rows = append(bundle.Rows, dagql.TransferredValue{
			Ordinal: dagql.TransferOrdinal(i + 1),
			Number:  uint64(i + 1),
			Record: dagql.PersistedRecord{
				ResultID: uint64(i + 1),
				Call:     &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: fmt.Sprint("field-", i), Type: dagql.NewResultCallType(dagql.NewString("").Type())},
				Envelope: dagql.PersistedResultEnvelope{Kind: "object", TypeName: "Module", ObjectJSON: payload},
			},
		})
	}
	return bundle
}

// readTestAllocated is how many bytes f allocates.
func readTestAllocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Reading a merge's body in one pass allocates less than json.Unmarshal of
// the envelope then Decode of its body: no copy of the body, nor of the
// message.
func TestReadEnvelopeAllocatesLess(t *testing.T) {
	raw := readTestMessage(t, 7, 0, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: readTestBundle(t, 200)})
	unmarshal := readTestAllocated(func() {
		var env protocol.Envelope
		require.NoError(t, json.Unmarshal(raw, &env))
		var m protocol.Merge[dagql.PersistedRecord]
		require.NoError(t, env.Decode(&m))
	})
	read := readTestAllocated(func() {
		_, body, err := protocol.ReadEnvelope(raw, readTestBody)
		require.NoError(t, err)
		require.NotNil(t, body)
	})
	t.Logf("message %d bytes; allocated: unmarshal then decode %d, ReadEnvelope %d", len(raw), unmarshal, read)
	require.Less(t, read, unmarshal)
}

// BenchmarkReadEnvelope reads a merge of 2,000 records of about 4 KB, as
// json.Unmarshal of the envelope then Decode of its body, and as
// ReadEnvelope, in one run. It reports the time per record.
func BenchmarkReadEnvelope(b *testing.B) {
	const records = 2_000
	bundle := readTestBundle(b, records)
	raw := readTestMessage(b, 7, 0, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle})
	b.Logf("message bytes: %d", len(raw))
	b.Run("unmarshal-then-decode", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for range b.N {
			var env protocol.Envelope
			require.NoError(b, json.Unmarshal(raw, &env))
			var m protocol.Merge[dagql.PersistedRecord]
			require.NoError(b, env.Decode(&m))
		}
		b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N*records), "µs/record")
	})
	b.Run("read-envelope", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for range b.N {
			_, body, err := protocol.ReadEnvelope(raw, readTestBody)
			require.NoError(b, err)
			require.NotNil(b, body)
		}
		b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N*records), "µs/record")
	})
}
