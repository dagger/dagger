package dagql

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// partRecordAt rebases only the codec view; the row and its ownership stay put.
func partRecordAt(record PersistedRecord, path PersistedRefPath) (PersistedRecord, error) {
	scopes, err := partitionSnapshotLinks(record.Envelope, record.SnapshotLinks)
	if err != nil {
		return PersistedRecord{}, err
	}
	leaf, err := persistedEnvelopeAt(&record.Envelope, path)
	if err != nil {
		return PersistedRecord{}, err
	}
	if leaf.Kind != persistedResultKindObject {
		return PersistedRecord{}, fmt.Errorf("part scope is not a codec envelope")
	}
	frame := record.Call
	for i := 1; i < len(path); i += 2 {
		if frame != nil {
			frame = persistedListItemCall(frame, path[i].Index+1)
		}
	}
	return PersistedRecord{ResultID: record.ResultID, Envelope: *leaf, Call: frame, SnapshotLinks: scopes.project(path)}, nil
}

func replacePartRecord(record PersistedRecord, path PersistedRefPath, replacement PersistedRecord) (PersistedRecord, error) {
	next, err := clonePersistedEnvelope(record.Envelope)
	if err != nil {
		return PersistedRecord{}, err
	}
	leaf, err := persistedEnvelopeAt(&next, path)
	if err != nil {
		return PersistedRecord{}, err
	}
	*leaf = replacement.Envelope
	links := cloneSnapshotRefLinks(record.SnapshotLinks)
	links = slices.DeleteFunc(links, func(link PersistedSnapshotRefLink) bool { return slices.Equal(link.OutputPath, path) })
	links = append(links, prefixSnapshotLinks(replacement.SnapshotLinks, path)...)
	record.Envelope, record.SnapshotLinks = next, links
	return record, nil
}

func prepareScopedPartRecord(record, source PersistedRecord, descriptor PartDescriptor, address PersistedPartAddress) (PersistedRecord, error) {
	current, err := partRecordAt(record, address.OutputPath)
	if err != nil {
		return PersistedRecord{}, err
	}
	donor, err := partRecordAt(source, descriptor.Address.OutputPath)
	if err != nil {
		return PersistedRecord{}, err
	}
	family, ok := PersistedObjectFamilyByName(current.Envelope.ObjectCodec)
	if !ok {
		return PersistedRecord{}, fmt.Errorf("unknown part codec")
	}
	installer, ok := family.Transfer.(PersistedPartInstaller)
	if !ok {
		return PersistedRecord{}, fmt.Errorf("codec has no part installer")
	}
	descriptor.Address.OutputPath = nil
	next, err := installer.PreparePartRecord(current, donor, descriptor, PersistedPartAddress{Part: address.Part})
	if err != nil {
		return PersistedRecord{}, err
	}
	return replacePartRecord(record, address.OutputPath, next)
}

func (dec *PersistDecodeContext) atPath(path PersistedRefPath) *PersistDecodeContext {
	for i := 1; i < len(path); i += 2 {
		var frame *ResultCall
		if dec.call != nil {
			frame = persistedListItemCall(dec.call, path[i].Index+1)
		}
		dec = dec.item(frame, path[i].Index)
	}
	return dec
}

func describePartRecord(record PersistedRecord) ([]PartProbe, error) {
	return describeMemoPartRecord(record, nil)
}

func describeMemoPartRecord(record PersistedRecord, memos payloadMemos) ([]PartProbe, error) {
	var probes []PartProbe
	err := readMemoTransferPayloads(&record.Envelope, record.Call, record.SnapshotLinks, memos, func(family PersistedObjectFamily, v PersistedPayloadVisit) error {
		if describer, ok := family.Transfer.(PersistedPartDescriber); ok {
			parts, err := describer.DescribeParts(v)
			if err != nil {
				return err
			}
			for i := range parts {
				parts[i].Descriptor.Family = family.Name
			}
			probes = append(probes, parts...)
		}
		return nil
	})
	return probes, err
}

// partDescription collects the complete parts of a row described rather than
// encoded: the descriptors of those describePartRecord reports for the record
// it would encode to. Each object is described as that record's payload walk
// describes it, except that an object isn't encoded when it describes its own
// parts, or when its family describes none.
type partDescription struct {
	complete []PartDescriptor
}

func (d *partDescription) describe(ctx context.Context, enc *PersistEncodeContext, family PersistedObjectFamily, object PersistedObject) error {
	var desc PersistedPartsDescription
	described := false
	if describer, ok := object.(PersistedPartsDescriber); ok {
		var err error
		desc, described, err = describer.DescribePersistedParts(ctx, enc)
		if err != nil {
			return err
		}
	}
	if !described {
		describer, ok := family.Transfer.(PersistedPartDescriber)
		if !ok {
			// A family that describes no parts has none, whatever its
			// objects encode to, so the encoding isn't read: it would only
			// be checked for links no part depends on, and an object whose
			// encoding fails has no parts either way.
			return nil
		}
		encoding, err := object.EncodePersistedObject(ctx, enc)
		if err != nil {
			return err
		}
		desc.SnapshotLinks = encoding.SnapshotLinks
		v := enc.PayloadVisit(cloneSnapshotRefLinks(encoding.SnapshotLinks))
		v.Payload = encoding.JSON
		probes, err := describer.DescribeParts(v)
		if err != nil {
			return err
		}
		desc.Complete = completePartDescriptors(probes)
	}
	if err := checkObjectSnapshotLinks(desc.SnapshotLinks); err != nil {
		return err
	}
	// The record's description names each part's family, as
	// describeMemoPartRecord does.
	for i := range desc.Complete {
		desc.Complete[i].Family = family.Name
	}
	d.complete = append(d.complete, desc.Complete...)
	return nil
}

// checkObjectSnapshotLinks checks one object's snapshot links as
// partitionSnapshotLinks checks those of the record they would be part of:
// each names a role of the object itself, once, with a snapshot key.
func checkObjectSnapshotLinks(links []PersistedSnapshotRefLink) error {
	for i, link := range links {
		switch {
		case len(link.OutputPath) != 0:
			return fmt.Errorf("snapshot role %q path does not name a declared inline envelope", link.Role)
		case link.Role == "":
			return fmt.Errorf("empty snapshot role")
		case link.RefKey == "":
			return fmt.Errorf("snapshot role %q has empty key", link.Role)
		}
		for _, prior := range links[:i] {
			if prior.Role == link.Role {
				return fmt.Errorf("storage role %q declared twice", link.Role)
			}
		}
	}
	return nil
}

// completePartDescriptors returns the descriptors of probes' locally complete
// parts.
func completePartDescriptors(probes []PartProbe) []PartDescriptor {
	var complete []PartDescriptor
	for _, probe := range probes {
		if probe.LocalComplete {
			complete = append(complete, probe.Descriptor)
		}
	}
	return complete
}

// keyedCompleteParts returns the keys of parts' addresses, sorted and without
// duplicates, and each key's descriptor, the first of those with the key. A
// part whose address has no key is left out, and a list of none is nil.
func keyedCompleteParts(parts []PartDescriptor) ([]string, []PartDescriptor) {
	type keyed struct {
		key  string
		desc PartDescriptor
	}
	var ordered []keyed
	for _, part := range parts {
		if key, err := partAddressKey(part.Address); err == nil {
			ordered = append(ordered, keyed{key: key, desc: part})
		}
	}
	if len(ordered) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(ordered, func(a, b keyed) int { return strings.Compare(a.key, b.key) })
	ordered = slices.CompactFunc(ordered, func(a, b keyed) bool { return a.key == b.key })
	keys := make([]string, len(ordered))
	descs := make([]PartDescriptor, len(ordered))
	for i, part := range ordered {
		keys[i], descs[i] = part.key, part.desc
	}
	return keys, descs
}

// partAddressKeys returns the keys of addresses, sorted and without
// duplicates. An address without a key is left out.
func partAddressKeys(addresses []PersistedPartAddress) []string {
	var keys []string
	for _, address := range addresses {
		if key, err := partAddressKey(address); err == nil {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func (c *Cache) openAcquiredPart(ctx context.Context, res AnyResult, address PersistedPartAddress) error {
	value, err := inlineValueAt(res, res.cacheSharedResult().loadResultCall(), address.OutputPath)
	if err != nil {
		return err
	}
	if opener, ok := UnwrapAs[PartOutputOpener](value); ok {
		return opener.OpenPart(ctx, PersistedPartAddress{Part: address.Part})
	}
	return nil
}
