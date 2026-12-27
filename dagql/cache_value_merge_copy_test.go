package dagql

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// A merge prepares its own copy of a bundle (cloneValueBundle): what it
// changes of the copy's outputs, every map, slice and pointer below them
// included, never reaches the caller's bundle, and an output that can't be
// encoded is refused.
func TestMergeCopyOfABundleLeavesItsOutputsUntouched(t *testing.T) {
	t.Parallel()
	created := time.Unix(1_700_000_000, 0).UTC()
	output := func(created *time.Time) TransferredOutput {
		return TransferredOutput{
			Ordinal: 1,
			Address: PersistedPartAddress{OutputPath: PersistedRefPath{{Field: "rootfs"}}, Part: "snapshot"},
			State:   "complete",
			Value:   &protocol.PartValue{Kind: "directory", Services: []uint64{2}, Record: json.RawMessage(`{"path":"/a"}`)},
			Chain: &OfferedChain{
				Layers:     []snapshots.ExportLayer{{Description: "layer", CreatedAt: created}},
				Addresses:  map[digest.Digest]BlobAddress{"sha256:aa": {URL: "https://example.invalid/aa"}},
				RenewalKey: "renewal",
				Packs:      map[digest.Digest]digest.Digest{"sha256:aa": "sha256:pack"},
			},
			Prefix: &ChainPrefix{Ordinal: 1, Address: PersistedPartAddress{OutputPath: PersistedRefPath{{Field: "mount"}}, Part: "snapshot"}, Layers: 1},
			Owner:  &PersistedOfferOwner{DependencyIDs: []uint64{2}},
			Layers: []int{0},
		}
	}

	t.Run("a change to the copy leaves the input as it was", func(t *testing.T) {
		t.Parallel()
		in := ValueBundle{Outputs: []TransferredOutput{output(&created)}}
		before, err := json.Marshal(in.Outputs)
		require.NoError(t, err)

		out, err := cloneValueBundle(in)
		require.NoError(t, err)
		require.Equal(t, in.Outputs, out.Outputs)

		got := &out.Outputs[0]
		got.Address.OutputPath[0].Field = "changed"
		got.Value.Kind = "changed"
		got.Value.Services[0] = 9
		copy(got.Value.Record, `{"PATH":"/a"}`)
		got.Chain.RenewalKey = "changed"
		got.Chain.Addresses["sha256:aa"] = BlobAddress{URL: "https://example.invalid/changed"}
		got.Chain.Packs["sha256:aa"] = "sha256:changed"
		got.Chain.Layers = append(got.Chain.Layers, snapshots.ExportLayer{Description: "appended"})
		got.Prefix.Address.OutputPath[0].Field = "changed"
		got.Prefix.Layers = 9
		got.Owner.DependencyIDs[0] = 9
		got.Layers[0] = 9

		after, err := json.Marshal(in.Outputs)
		require.NoError(t, err)
		require.JSONEq(t, string(before), string(after))
		require.Len(t, in.Outputs[0].Chain.Layers, 1)
	})

	t.Run("an output whose layer time can't be encoded is refused", func(t *testing.T) {
		t.Parallel()
		unencodable := time.Date(10_000, 1, 1, 0, 0, 0, 0, time.UTC)
		_, err := cloneValueBundle(ValueBundle{Outputs: []TransferredOutput{output(&unencodable)}})
		require.Error(t, err)
	})
}
