package protocol

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/opencontainers/go-digest"
)

// ShareChainLayers returns the bundle with its outputs' chains' layers
// listed once, each with the pack its chains store it in, in its Layers, and
// each blob's download address once, in its Addresses: each output names its
// chain's layers by their place in Layers (Output.Layers), and its chain keeps
// all but its layers and their packs, such as its renewal key, and of its
// addresses only those the bundle's don't give. A closure's outputs build on
// the same bases, and each chain lists every layer from its base up, so a
// merge of a large closure otherwise lists each layer, with its pack and its
// address, about a hundred times over. ResolveChainPrefixes gives each output
// its chain back. An output that names its chain's layers by place already, as
// in a bundle the Cloud builds, is left as it is, and the layers listed for
// the others follow the bundle's. The bundle passed in is left as it is.
func ShareChainLayers[R any](bundle Bundle[R]) (Bundle[R], error) {
	if !slices.ContainsFunc(bundle.Outputs, func(out Output) bool { return out.Chain != nil && out.Layers == nil }) {
		return bundle, nil
	}
	places := map[string]int{}
	bundle.Outputs = slices.Clone(bundle.Outputs)
	bundle.Layers = slices.Clip(bundle.Layers)
	bundle.Addresses = maps.Clone(bundle.Addresses)
	for i := range bundle.Outputs {
		out := &bundle.Outputs[i]
		if out.Chain == nil || out.Layers != nil {
			continue
		}
		// The chain keeps all but its layers, their packs and their
		// addresses, such as its renewal key.
		chain := *out.Chain
		chain.Layers, chain.Addresses = nil, nil
		packs := maps.Clone(out.Chain.Packs)
		refs := make([]int, 0, len(out.Chain.Layers))
		own := map[digest.Digest]bool{}
		for _, layer := range out.Chain.Layers {
			blob := layer.Descriptor.Digest
			own[blob] = true
			listed := BundleLayer{Layer: layer, Pack: out.Chain.Packs[blob]}
			delete(packs, blob)
			data, err := json.Marshal(listed)
			if err != nil {
				return Bundle[R]{}, err
			}
			place, ok := places[string(data)]
			if !ok {
				place = len(bundle.Layers)
				places[string(data)] = place
				bundle.Layers = append(bundle.Layers, listed)
			}
			refs = append(refs, place)
		}
		chain.Packs = nil
		if len(packs) > 0 {
			chain.Packs = packs
		}
		for blob, address := range out.Chain.Addresses {
			shared, ok := bundle.Addresses[blob]
			switch {
			case own[blob] && !ok:
				if bundle.Addresses == nil {
					bundle.Addresses = map[digest.Digest]BlobAddress{}
				}
				bundle.Addresses[blob] = address
			case own[blob] && shared == address:
			default:
				if chain.Addresses == nil {
					chain.Addresses = map[digest.Digest]BlobAddress{}
				}
				chain.Addresses[blob] = address
			}
		}
		out.Chain, out.Layers = &chain, refs
	}
	return bundle, nil
}

// resolveSharedLayers gives each output that names its chain's layers in
// the bundle's Layers (ShareChainLayers) its chain's layers, which chains
// naming the same listed layer share, as an engine's copies of an offer do (an
// offered layer is never written), their packs, and the bundle's addresses of
// their blobs where the chain has none of its own, in place; then the bundle's
// Layers and Addresses are cleared. A chain that carried no address for one of
// its layers gets the bundle's address for that blob, if another chain carried
// one: an address of its own blob.
func resolveSharedLayers[R any](bundle *Bundle[R]) error {
	for i := range bundle.Outputs {
		out := &bundle.Outputs[i]
		if out.Layers == nil {
			continue
		}
		if out.Chain == nil {
			return fmt.Errorf("output %d names layers without a chain", out.Ordinal)
		}
		chain := *out.Chain
		chain.Layers = make([]ExportLayer, 0, len(out.Layers))
		addresses := maps.Clone(chain.Addresses)
		packs := maps.Clone(chain.Packs)
		for _, place := range out.Layers {
			if place < 0 || place >= len(bundle.Layers) {
				return fmt.Errorf("output %d names layer %d of %d", out.Ordinal, place, len(bundle.Layers))
			}
			listed := bundle.Layers[place]
			layer := listed.Layer
			chain.Layers = append(chain.Layers, layer)
			blob := layer.Descriptor.Digest
			if listed.Pack != "" {
				if packs == nil {
					packs = map[digest.Digest]digest.Digest{}
				}
				packs[blob] = listed.Pack
			}
			if address, ok := bundle.Addresses[blob]; ok {
				if _, own := addresses[blob]; !own {
					if addresses == nil {
						addresses = map[digest.Digest]BlobAddress{}
					}
					addresses[blob] = address
				}
			}
		}
		chain.Addresses, chain.Packs = addresses, packs
		out.Chain, out.Layers = &chain, nil
	}
	bundle.Layers, bundle.Addresses = nil, nil
	return nil
}

// ResolveChainPrefixes gives each of the bundle's outputs that names a chain
// prefix its chain, in place: the first layers of the chain of the output it
// names, which the two share, with that chain's addresses, packs and renewal
// key for them. It refuses a prefix that names no output of the
// bundle carrying a chain, takes more layers than that chain has or none, or
// sits on an output that carries a chain too. First, each output that names
// its chain's layers in the bundle's list gets them (resolveSharedLayers).
func ResolveChainPrefixes[R any](bundle *Bundle[R]) error {
	if err := resolveSharedLayers(bundle); err != nil {
		return err
	}
	chains := map[string]*OfferedChain{}
	for _, output := range bundle.Outputs {
		if output.Chain == nil {
			continue
		}
		key, err := PartAddressKey(output.Address)
		if err != nil {
			return err
		}
		chains[fmt.Sprintf("%d:%s", output.Ordinal, key)] = output.Chain
	}
	for i := range bundle.Outputs {
		output := &bundle.Outputs[i]
		prefix := output.Prefix
		if prefix == nil {
			continue
		}
		if output.Chain != nil {
			return fmt.Errorf("output %d has both a chain and a prefix", output.Ordinal)
		}
		key, err := PartAddressKey(prefix.Address)
		if err != nil {
			return err
		}
		chain := chains[fmt.Sprintf("%d:%s", prefix.Ordinal, key)]
		if chain == nil {
			return fmt.Errorf("output %d's prefix names no output %d:%s with a chain", output.Ordinal, prefix.Ordinal, key)
		}
		if prefix.Layers < 1 || prefix.Layers > len(chain.Layers) {
			return fmt.Errorf("output %d's prefix takes %d of a chain of %d layers", output.Ordinal, prefix.Layers, len(chain.Layers))
		}
		// The full slice expression caps the prefix's layers at its own, so
		// an append to them can't write over the chain's. The layers are the
		// chain's blobs, so the prefix reads them as the chain does: at the
		// chain's addresses and packs, renewed by its key.
		resolved := &OfferedChain{Layers: chain.Layers[:prefix.Layers:prefix.Layers], RenewalKey: chain.RenewalKey}
		for _, layer := range resolved.Layers {
			blob := layer.Descriptor.Digest
			if address, ok := chain.Addresses[blob]; ok {
				if resolved.Addresses == nil {
					resolved.Addresses = map[digest.Digest]BlobAddress{}
				}
				resolved.Addresses[blob] = address
			}
			if pack, ok := chain.Packs[blob]; ok {
				if resolved.Packs == nil {
					resolved.Packs = map[digest.Digest]digest.Digest{}
				}
				resolved.Packs[blob] = pack
			}
		}
		output.Chain = resolved
		output.Prefix = nil
	}
	return nil
}
