package protocol

import (
	"fmt"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"
)

// The checks of a bundle's contents that the service and an engine both make.

// CheckHeldOutputs says why a store's value doesn't have what an engine's bundle
// says of its parts, in outputs on a held row that stands for the value, or ""
// if it has it all (checkHeldPart). parts are the parts of the value's record.
func CheckHeldOutputs(outputs []Output, parts RecordParts) string {
	for _, output := range outputs {
		key, err := PartAddressKey(output.Address)
		if err != nil {
			return fmt.Sprintf("part address: %v", err)
		}
		part, ok := parts.at(key, output.Address)
		if !ok {
			return fmt.Sprintf("part %s missing", key)
		}
		if err := checkHeldPart(output, part); err != nil {
			return fmt.Sprintf("part %s: %v", key, err)
		}
	}
	return ""
}

// checkHeldPart checks a part an export puts on a held row against the
// store's own copy of that part, the row's recipe's current entry's. The row's
// recipe is the copy's, so the two are interchangeable: a part the row says is
// pending is held by a copy that has it completed, which holds everything still
// to come of it, as long as the row puts nothing on it to store. Every other
// part is checked as an engine checks a bundle's output against its own record:
// the same state, or a completed output of a part the record has pending; and
// an output with a chain, which becomes an offer, only of a pending part, and
// as an offer the part takes. So an upload onto a completed part, and a part in
// any other state than the copy's, don't hold.
func checkHeldPart(output Output, part DeclaredPart) error {
	if output.State == "pending" && part.State == "completed" && output.Chain == nil && output.Value == nil && output.Owner == nil {
		return nil
	}
	if output.State != part.State && (part.State != "pending" || output.State != "completed") {
		return fmt.Errorf("output state differs from recorded part: %s against %s", output.State, part.State)
	}
	if output.Chain == nil || output.Value == nil || output.Owner == nil {
		return nil
	}
	if part.State != "pending" {
		return fmt.Errorf("offer at final output")
	}
	return checkOffer(*output.Value, *output.Chain, *output.Owner, part)
}

// checkOffer checks an offer's references and layers, and that it fits the part
// it is offered for.
func checkOffer(value PartValue, chain OfferedChain, owner PersistedOfferOwner, part DeclaredPart) error {
	owned := map[uint64]bool{}
	for _, id := range owner.DependencyIDs {
		if id == 0 || owned[id] {
			return fmt.Errorf("offer owner: zero or duplicate dependency %d", id)
		}
		owned[id] = true
	}
	if slices.Contains(value.Services, 0) {
		return fmt.Errorf("offer descriptor: zero service reference")
	}
	for _, service := range value.Services {
		if !owned[service] {
			return fmt.Errorf("offer descriptor: reference %d outside owner dependencies", service)
		}
	}
	if part.Kind != "" && part.Kind != value.Kind {
		return fmt.Errorf("offer kind does not match part")
	}
	if part.Address.Part == "metadata" {
		return fmt.Errorf("metadata cannot carry a chain")
	}
	blobs := map[digest.Digest]bool{}
	for _, layer := range chain.Layers {
		if err := ValidateExportLayer(layer); err != nil {
			return err
		}
		blobs[layer.Descriptor.Digest] = true
	}
	return ValidateChainBlobs(chain, func(blob digest.Digest) bool { return blobs[blob] })
}

// ValidateExportLayer checks a layer of an offer's chain: its digest, size
// and media type.
func ValidateExportLayer(layer ExportLayer) error {
	if err := validateLayerDigest(layer.Descriptor.Digest); err != nil {
		return fmt.Errorf("invalid layer digest: %w", err)
	}
	if layer.Descriptor.Size < 0 || layer.Descriptor.MediaType == "" {
		return fmt.Errorf("invalid layer descriptor")
	}
	return nil
}

// ValidateChainBlobs checks that a chain's addresses and packs are each for
// one of its layers, which own reports, and that each pack is a digest.
func ValidateChainBlobs(chain OfferedChain, own func(blob digest.Digest) bool) error {
	for dig := range chain.Addresses {
		if !own(dig) {
			return fmt.Errorf("address for unknown layer %s", dig)
		}
	}
	for dig, pack := range chain.Packs {
		if !own(dig) {
			return fmt.Errorf("pack for unknown layer %s", dig)
		}
		if err := pack.Validate(); err != nil {
			return fmt.Errorf("invalid pack of layer %s: %w", dig, err)
		}
	}
	return nil
}

// validateLayerDigest validates d as digest.Digest.Validate does, with the
// common digests checked without its regular expression: an engine checks every
// layer of every bundle that it merges. A test compares the two.
func validateLayerDigest(d digest.Digest) error {
	i := strings.IndexByte(string(d), ':')
	if i > 0 {
		switch alg := digest.Algorithm(d[:i]); alg {
		case digest.SHA256, digest.SHA384, digest.SHA512:
			encoded := string(d[i+1:])
			if encoded == "" {
				return digest.ErrDigestInvalidFormat
			}
			if len(encoded) != alg.Size()*2 {
				return digest.ErrDigestInvalidLength
			}
			for j := 0; j < len(encoded); j++ {
				if c := encoded[j]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
					return digest.ErrDigestInvalidFormat
				}
			}
			return nil
		}
	}
	return d.Validate()
}

// MaxClassDigests is the most digests a class of a Read, or of a Call's input,
// may have: a sender names such a class by the digests of one of its members and
// the labeled digests of the class, and a recipient that is sent more than a few
// has been sent something that is not a class.
const MaxClassDigests = 8

// CheckReadClasses checks that each class of a record has the digests of one
// class, as many as a class travels by.
func CheckReadClasses(read Read) error {
	for _, class := range slices.Concat(read.NonRev, read.Answers) {
		if err := CheckClass(class); err != nil {
			return err
		}
	}
	return nil
}

// CheckClass checks that class, the digests a bundle names a class by, has as
// many digests as a class travels by.
func CheckClass(class []string) error {
	if len(class) == 0 || len(class) > MaxClassDigests {
		return fmt.Errorf("a class has %d digests", len(class))
	}
	for _, dig := range class {
		// An algorithm:encoded form, which go-digest doesn't validate of the
		// xxh3 digests a recipe has.
		if algorithm, encoded, ok := strings.Cut(dig, ":"); !ok || algorithm == "" || encoded == "" {
			return fmt.Errorf("a class has %q, which is not a digest", dig)
		}
	}
	return nil
}
