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

// recordsMerge is a merge shaped as a fresh engine's placement merges are:
// 2,000 records, each with its object's JSON and its call, over the record
// before it.
func recordsMerge() protocol.Merge[dagql.PersistedRecord] {
	object := json.RawMessage(`{"rootfs":{"id":"` + strings.Repeat("a", 64) + `"},"config":{"env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin","GOTOOLCHAIN=auto"],"workdir":"/src","entrypoint":["/bin/sh","-c"]},"platform":"linux/arm64","mounts":[]}`)
	bundle := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 2000}}}
	for i := range 2000 {
		v := dagql.TransferredValue{
			Ordinal: dagql.TransferOrdinal(i + 1),
			Number:  uint64(1000 + i),
			Record: dagql.PersistedRecord{
				ResultID: uint64(1000 + i),
				Envelope: dagql.PersistedResultEnvelope{Version: 1, Kind: "object", TypeName: "Container", ObjectCodec: "core", ResultID: uint64(1000 + i), ObjectJSON: object},
				Call:     &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "withExec", EffectIDs: []string{fmt.Sprintf("effect-%d", i)}},
			},
			ExpiresAtUnix: 1790086400,
		}
		if i > 0 {
			v.Deps = []protocol.Ordinal{protocol.Ordinal(i)}
		}
		bundle.Rows = append(bundle.Rows, v)
	}
	return protocol.Merge[dagql.PersistedRecord]{Bundle: bundle}
}

// allocatedBy returns the bytes the heap allocated running f, on average
// over n runs, each after two collections: encoding/json's buffer pools are
// empty for every run, as a collection empties them, so that a run's count
// doesn't depend on what an earlier run left pooled.
func allocatedBy(n int, f func()) float64 {
	var total uint64
	for range n {
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		total += after.TotalAlloc - before.TotalAlloc
	}
	return float64(total) / float64(n)
}

// EncodeEnvelope gives the bytes json.Marshal gives for NewEnvelope's
// envelope, for a merge and for other bodies, its error as NewEnvelope's.
func TestEncodeEnvelopeIsTheEnvelopesJSON(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		re   uint64
		typ  protocol.Type
		body any
	}{
		"merge":  {0, protocol.TypeMerge, sharedLayersMerge()},
		"lookup": {0, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: dagql.ValueBundle{}, Lookup: 7}},
		"reply":  {41, protocol.TypeError, protocol.Error{Message: "<no & such>"}},
		"hello":  {0, protocol.TypeHello, protocol.Hello{CacheID: "cache-a", Generation: 2}},
	} {
		env, err := protocol.NewEnvelope(9, c.re, c.typ, c.body)
		require.NoError(t, err, name)
		want, err := json.Marshal(env)
		require.NoError(t, err, name)
		got, err := protocol.EncodeEnvelope(9, c.re, c.typ, c.body)
		require.NoError(t, err, name)
		require.Equal(t, string(want), string(got), name)
	}
	_, want := protocol.NewEnvelope(1, 0, protocol.TypeMerge, func() {})
	_, got := protocol.EncodeEnvelope(1, 0, protocol.TypeMerge, func() {})
	require.Error(t, got)
	require.Equal(t, want.Error(), got.Error())
}
