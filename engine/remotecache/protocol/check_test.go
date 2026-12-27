package protocol_test

import (
	"testing"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// What an engine says of a held row's parts is checked against the parts of the record that
// the store has.
func TestCheckHeldOutputs(t *testing.T) {
	t.Parallel()
	part := func(name string) protocol.PersistedPartAddress {
		return protocol.PersistedPartAddress{Part: protocol.PartKey(name)}
	}
	parts := protocol.RecordParts{
		Complete: []protocol.PersistedPartAddress{part("done"), part("metadata")},
		Declared: []protocol.DeclaredPart{
			{Address: part("fs"), State: "pending", Kind: "directory"},
			{Address: part("none"), State: "absent"},
			// A kind is the engine's own: the check only compares it.
			{Address: part("new"), State: "pending", Kind: "a kind to come"},
		},
	}
	layer := protocol.ExportLayer{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerGzip, Digest: digest.FromString("layer"), Size: 1}}
	chain := func(kind string, edit ...func(*protocol.Output)) protocol.Output {
		output := protocol.Output{
			State: "completed", Value: &protocol.PartValue{Kind: kind},
			Chain: &protocol.OfferedChain{Layers: []protocol.ExportLayer{layer}}, Owner: &protocol.PersistedOfferOwner{},
		}
		for _, edit := range edit {
			edit(&output)
		}
		return output
	}
	for _, tc := range []struct {
		part   string
		output protocol.Output
		parts  *protocol.RecordParts
		why    string
	}{
		{part: "done", output: protocol.Output{State: "completed"}},
		{part: "done", output: protocol.Output{State: "pending"}},
		{part: "done", output: chain("directory"), why: "offer at final output"},
		{part: "metadata", output: protocol.Output{State: "metadata"}},
		{part: "metadata", output: protocol.Output{State: "completed"}, why: "state differs"},
		{part: "fs", output: chain("directory")},
		{part: "fs", output: chain("file"), why: "kind does not match"},
		{part: "new", output: chain("a kind to come")},
		{part: "none", output: protocol.Output{State: "absent"}},
		{part: "none", output: protocol.Output{State: "pending"}, why: "state differs"},
		{part: "other", output: protocol.Output{State: "pending"}, why: "missing"},
		{part: "fs", why: "zero or duplicate dependency 0", output: chain("directory", func(o *protocol.Output) {
			o.Owner.DependencyIDs = []uint64{0}
		})},
		{part: "fs", why: "zero or duplicate dependency 7", output: chain("directory", func(o *protocol.Output) {
			o.Owner.DependencyIDs = []uint64{7, 7}
		})},
		{part: "fs", why: "zero service reference", output: chain("directory", func(o *protocol.Output) {
			o.Value.Services = []uint64{0}
		})},
		{part: "fs", why: "outside owner dependencies", output: chain("directory", func(o *protocol.Output) {
			o.Value.Services, o.Owner.DependencyIDs = []uint64{8}, []uint64{7}
		})},
		{part: "fs", why: "invalid layer digest", output: chain("directory", func(o *protocol.Output) {
			o.Chain.Layers = []protocol.ExportLayer{{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerGzip, Digest: "sha256:short"}}}
		})},
		{part: "fs", why: "invalid layer descriptor", output: chain("directory", func(o *protocol.Output) {
			o.Chain.Layers = []protocol.ExportLayer{{Descriptor: ocispecs.Descriptor{Digest: digest.FromString("layer")}}}
		})},
		{part: "fs", why: "address for unknown layer", output: chain("directory", func(o *protocol.Output) {
			o.Chain.Addresses = map[digest.Digest]protocol.BlobAddress{digest.FromString("another"): {}}
		})},
		{part: "metadata", why: "metadata cannot carry a chain", output: chain("directory"), parts: &protocol.RecordParts{
			Declared: []protocol.DeclaredPart{{Address: part("metadata"), State: "pending"}},
		}},
	} {
		tc.output.Address = part(tc.part)
		checked := parts
		if tc.parts != nil {
			checked = *tc.parts
		}
		got := protocol.CheckHeldOutputs([]protocol.Output{tc.output}, checked)
		if tc.why == "" {
			require.Empty(t, got, "%s: %+v", tc.part, tc.output)
		} else {
			require.Contains(t, got, tc.why, "%s: %+v", tc.part, tc.output)
		}
	}
}
