package core

import (
	"github.com/dagger/dagger/dagql"
)

func (family foreignFamilyCodec) DescribeParts(v dagql.PersistedPayloadVisit) ([]dagql.PartProbe, error) {
	payload, err := family.decodePartPayload(v)
	if err != nil {
		return nil, err
	}
	return family.describePayload(v, payload)
}

// describeLivePayload describes an object from the payload its encoder builds
// and the snapshot links its encoding carries, as DescribeParts describes that
// encoding, without encoding it. The description reads only names, kinds,
// paths and flags of the payload, which decode from the encoding as built.
func (family foreignFamilyCodec) describeLivePayload(enc *dagql.PersistEncodeContext, payload *partPayload, links []dagql.PersistedSnapshotRefLink) (dagql.PersistedPartsDescription, bool, error) {
	probes, err := family.describePayload(enc.PayloadVisit(links), payload)
	if err != nil {
		return dagql.PersistedPartsDescription{}, false, err
	}
	desc := dagql.PersistedPartsDescription{SnapshotLinks: links}
	for _, probe := range probes {
		if probe.LocalComplete {
			desc.Complete = append(desc.Complete, probe.Descriptor)
		}
	}
	return desc, true, nil
}

// describePayload is DescribeParts for v's decoded payload.
func (family foreignFamilyCodec) describePayload(v dagql.PersistedPayloadVisit, payload *partPayload) ([]dagql.PartProbe, error) {
	outputs, err := family.mapSnapshotParts(v, payload)
	if err != nil {
		return nil, err
	}
	// Every output is routed on the one decode its outputs were mapped from:
	// per output, a Container with many mounts would decode them all again. A
	// payload that decodes strictly decodes to the same value as RouteParts
	// decodes it, so each route is the one RouteParts returns.
	router := &partRouter{family: family, v: v, payload: payload}
	probes := make([]dagql.PartProbe, 0, len(outputs))
	for _, out := range outputs {
		route, err := router.route(out.Address.Part, false)
		if err != nil {
			return nil, err
		}
		p := dagql.PartProbe{Descriptor: dagql.PartDescriptor{Address: out.Address, Value: out.Value, Absent: out.State == "absent", SnapshotID: out.SnapshotID}, LocalComplete: out.State == "completed" || out.State == "absent" || out.State == "metadata", RestoreOnly: out.SnapshotID != "", HasLazyOperation: route.HasLazyOperation, Copies: route.Copies || route.Delegation != nil}
		if out.Value != nil {
			for _, svc := range out.Value.Services {
				p.Descriptor.DependencyIDs = append(p.Descriptor.DependencyIDs, svc.ServiceResultID)
			}
		}
		if out.Address.Part == ContainerPartMetadata && p.LocalComplete {
			m := payload.container.Metadata.Value
			add := func(id uint64) {
				if id != 0 {
					p.Descriptor.DependencyIDs = append(p.Descriptor.DependencyIDs, id)
				}
			}
			for _, mount := range m.Mounts {
				add(mount.CacheSourceResultID)
				add(mount.VolumeSourceResultID)
				for _, id := range mount.FilesSourceResultIDs {
					add(id)
				}
			}
			for _, secret := range m.Secrets {
				add(secret.SecretResultID)
			}
			for _, socket := range m.Sockets {
				add(socket.SourceResultID)
			}
			for _, svc := range m.Services {
				add(svc.ServiceResultID)
			}
		}
		probes = append(probes, p)
	}
	return probes, nil
}
