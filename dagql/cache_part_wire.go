package dagql

import (
	"encoding/json"
	"errors"
	"fmt"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// A bundle and an offer carry a part's value in the remote cache protocol's form
// (protocol.PartValue): its kind, the services that it binds, and a record of the rest, which
// the service passes on unread. A cache holds it as a SnapshotValue. These convert between
// the two.

// partValueRecord is the record of a protocol.PartValue: what a SnapshotValue has besides its
// kind.
type partValueRecord struct {
	Path     string             `json:"path,omitempty"`
	Platform *ocispecs.Platform `json:"platform,omitempty"`
	// Services are the names that the value gives its services.
	Services []partServiceNames `json:"services,omitempty"`
}

// partServiceNames are the names that a value has for the service at a place in
// protocol.PartValue.Services, counted from 1.
type partServiceNames struct {
	Service  int      `json:"service"`
	Hostname string   `json:"hostname"`
	Aliases  []string `json:"aliases,omitempty"`
}

// WirePartValue returns value as a bundle carries it.
func WirePartValue(value SnapshotValue) protocol.PartValue {
	out := protocol.PartValue{Kind: value.Kind}
	record := partValueRecord{Path: value.Path, Platform: value.Platform}
	for i, service := range value.Services {
		out.Services = append(out.Services, service.ServiceResultID)
		record.Services = append(record.Services, partServiceNames{Service: i + 1, Hostname: service.Hostname, Aliases: service.Aliases})
	}
	raw, err := json.Marshal(record)
	if err != nil {
		// It has nothing but strings and numbers.
		panic(fmt.Errorf("encode a part value's record: %w", err))
	}
	out.Record = raw
	return out
}

// snapshotValueOf returns a value of a bundle or an offer as a cache holds it.
func snapshotValueOf(value protocol.PartValue) (SnapshotValue, error) {
	return partValueRecords{}.snapshotValue(value)
}

// partValueRecords are the decoded records of one bundle's values, by their bytes: many of a
// bundle's parts are at the same path of the same platform.
type partValueRecords map[string]*partValueRecord

// snapshotValue is snapshotValueOf. The values that it returns share what their records say,
// which nobody changes, but not their services.
func (records partValueRecords) snapshotValue(value protocol.PartValue) (SnapshotValue, error) {
	record := records[string(value.Record)]
	if record == nil {
		if err := json.Unmarshal(value.Record, &record); err != nil {
			return SnapshotValue{}, fmt.Errorf("part value's record: %w", err)
		}
		if record == nil {
			// A value that was sent without a record arrives with a null.
			return SnapshotValue{}, errors.New("part value's record: null")
		}
		records[string(value.Record)] = record
	}
	if len(record.Services) != len(value.Services) {
		return SnapshotValue{}, fmt.Errorf("part value's record names %d services, and the value has %d", len(record.Services), len(value.Services))
	}
	out := SnapshotValue{Kind: value.Kind, Path: record.Path, Platform: record.Platform}
	for _, names := range record.Services {
		if names.Service < 1 || names.Service > len(value.Services) {
			return SnapshotValue{}, fmt.Errorf("part value's record names service %d of %d", names.Service, len(value.Services))
		}
		out.Services = append(out.Services, TransferredServiceBinding{ServiceResultID: value.Services[names.Service-1], Hostname: names.Hostname, Aliases: names.Aliases})
	}
	return out, nil
}

// WirePartOffer returns offer as the protocol carries it.
func WirePartOffer(offer PersistedPartOffer) protocol.PartOffer {
	return protocol.PartOffer{Address: offer.Address, Value: WirePartValue(offer.Value), Chain: offer.Chain, Owner: offer.Owner}
}

// persistedPartOfferOf returns an offer of the protocol's as a cache holds it.
func persistedPartOfferOf(offer protocol.PartOffer) (PersistedPartOffer, error) {
	value, err := snapshotValueOf(offer.Value)
	return PersistedPartOffer{Address: offer.Address, Value: value, Chain: offer.Chain, Owner: offer.Owner}, err
}
