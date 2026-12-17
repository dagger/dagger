package dagql

import (
	"context"
	"encoding/json"
	"runtime"

	"github.com/vektah/gqlparser/v2/ast"
)

// completeBenchValue is a value of a family that describes one part, "snapshot",
// of the snapshot it names, with a payload as large as a record's. It describes
// its parts from its live value, unless cant is set.
type completeBenchValue struct {
	snapshot string
	cant     bool
	bulk     []transferTestField
}

type persistedCompleteBenchValue struct {
	Snapshot string              `json:"snapshot"`
	Bulk     []transferTestField `json:"bulk"`
}

func (*completeBenchValue) Type() *ast.Type {
	return &ast.Type{NamedType: "CompleteBenchValue", NonNull: true}
}

func (v *completeBenchValue) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	raw, err := json.Marshal(persistedCompleteBenchValue{Snapshot: v.snapshot, Bulk: v.bulk})
	return PersistedObjectEncoding{JSON: raw}, err
}

func (*completeBenchValue) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, raw json.RawMessage) (Typed, error) {
	var persisted persistedCompleteBenchValue
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, err
	}
	return &completeBenchValue{snapshot: persisted.Snapshot, bulk: persisted.Bulk}, nil
}

type completeBenchCodec struct{}

func (completeBenchCodec) NormalizeForeign(v PersistedPayloadVisit) (ForeignPayload, error) {
	return ForeignPayload{JSON: append([]byte(nil), v.Payload...)}, nil
}

func (completeBenchCodec) ValidateForeign(PersistedPayloadVisit) error { return nil }

func (completeBenchCodec) MapSnapshotParts(v PersistedPayloadVisit) ([]CapturedCodecOutput, error) {
	var persisted persistedCompleteBenchValue
	if err := json.Unmarshal(v.Payload, &persisted); err != nil {
		return nil, err
	}
	return []CapturedCodecOutput{{Address: PersistedPartAddress{OutputPath: v.Path, Part: "snapshot"}, State: "completed", ValueKind: "directory", Value: &SnapshotValue{Kind: "directory"}, SnapshotID: persisted.Snapshot}}, nil
}

func (completeBenchCodec) DescribeParts(v PersistedPayloadVisit) ([]PartProbe, error) {
	outputs, err := (completeBenchCodec{}).MapSnapshotParts(v)
	if err != nil {
		return nil, err
	}
	probes := make([]PartProbe, 0, len(outputs))
	for _, out := range outputs {
		probes = append(probes, PartProbe{Descriptor: PartDescriptor{Address: out.Address, Value: out.Value, SnapshotID: out.SnapshotID}, LocalComplete: out.State == "completed"})
	}
	return probes, nil
}

// completeBenchPlain is a value of a family that describes no parts, with a
// payload as large as a record's.
type completeBenchPlain struct {
	bulk []transferTestField
}

func (*completeBenchPlain) Type() *ast.Type {
	return &ast.Type{NamedType: "CompleteBenchPlain", NonNull: true}
}

func (v *completeBenchPlain) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	raw, err := json.Marshal(persistedCompleteBenchValue{Bulk: v.bulk})
	return PersistedObjectEncoding{JSON: raw}, err
}

func (*completeBenchPlain) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, raw json.RawMessage) (Typed, error) {
	var persisted persistedCompleteBenchValue
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, err
	}
	return &completeBenchPlain{bulk: persisted.Bulk}, nil
}

// completeBenchSizes is a snapshot manager that reads each snapshot's usage as
// a number of bytes its name gives, with no parents.
type completeBenchSizes struct{}

func (completeBenchSizes) SnapshotUsage(_ context.Context, id string) (int64, error) {
	return int64(1000 * len(id)), nil
}

func (completeBenchSizes) SnapshotParent(context.Context, string) (string, error) { return "", nil }

func (completeBenchSizes) OwnFileSize(context.Context, string, string) (int64, bool, error) {
	return 0, false, nil
}

func completeBenchMemStats() runtime.MemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.CompleteBenchValue", Typed: (*completeBenchValue)(nil),
		Visitor: PersistedNoReferences{}, Transfer: completeBenchCodec{},
	})
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.CompleteBenchPlain", Typed: (*completeBenchPlain)(nil),
		Visitor: PersistedNoReferences{},
	})
}
