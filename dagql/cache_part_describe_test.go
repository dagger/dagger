package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// describedPartValue has one part, "snapshot", complete once done, of the
// snapshot it names, if any. It describes its parts from its live value, as
// its family's codec describes its encoding, and counts its encodings.
type describedPartValue struct {
	done     bool
	snapshot string
	links    []PersistedSnapshotRefLink
	// cant makes the live description defer to the encoding.
	cant bool
	// fail fails both the encoding and the live description.
	fail error
	// changes advances the value's output revision while it is described.
	changes bool
	rev     atomic.Uint64
	encodes atomic.Int32
}

type persistedDescribedPartValue struct {
	Done     bool   `json:"done"`
	Snapshot string `json:"snapshot,omitempty"`
}

func (*describedPartValue) Type() *ast.Type {
	return &ast.Type{NamedType: "DescribedPartValue", NonNull: true}
}

func (v *describedPartValue) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	v.encodes.Add(1)
	if v.fail != nil {
		return PersistedObjectEncoding{}, v.fail
	}
	if v.changes {
		v.rev.Add(1)
	}
	raw, err := json.Marshal(persistedDescribedPartValue{Done: v.done, Snapshot: v.snapshot})
	return PersistedObjectEncoding{JSON: raw, SnapshotLinks: cloneSnapshotRefLinks(v.links)}, err
}

func (v *describedPartValue) DescribePersistedParts(_ context.Context, enc *PersistEncodeContext) (PersistedPartsDescription, bool, error) {
	if v.cant {
		return PersistedPartsDescription{}, false, nil
	}
	if v.fail != nil {
		return PersistedPartsDescription{}, false, v.fail
	}
	if v.changes {
		v.rev.Add(1)
	}
	desc := PersistedPartsDescription{SnapshotLinks: cloneSnapshotRefLinks(v.links)}
	if v.done {
		desc.Complete = []PartDescriptor{{Address: PersistedPartAddress{OutputPath: enc.path, Part: "snapshot"}, Value: &SnapshotValue{Kind: "directory"}, SnapshotID: v.snapshot}}
	}
	return desc, true, nil
}

func (*describedPartValue) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, raw json.RawMessage) (Typed, error) {
	var persisted persistedDescribedPartValue
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, err
	}
	return &describedPartValue{done: persisted.Done, snapshot: persisted.Snapshot}, nil
}

func (v *describedPartValue) PersistedOutputRevision() (OutputRevision, error) {
	return OutputRevision(v.rev.Load()), nil
}

type describedPartCodec struct{}

func (describedPartCodec) NormalizeForeign(v PersistedPayloadVisit) (ForeignPayload, error) {
	return ForeignPayload{JSON: slices.Clone(v.Payload)}, nil
}

func (describedPartCodec) ValidateForeign(PersistedPayloadVisit) error { return nil }

func (describedPartCodec) MapSnapshotParts(v PersistedPayloadVisit) ([]CapturedCodecOutput, error) {
	var persisted persistedDescribedPartValue
	if err := json.Unmarshal(v.Payload, &persisted); err != nil {
		return nil, err
	}
	out := CapturedCodecOutput{Address: PersistedPartAddress{OutputPath: v.Path, Part: "snapshot"}, State: "pending", ValueKind: "directory"}
	if persisted.Done {
		out.State, out.Value, out.SnapshotID = "completed", &SnapshotValue{Kind: "directory"}, persisted.Snapshot
	}
	return []CapturedCodecOutput{out}, nil
}

func (describedPartCodec) DescribeParts(v PersistedPayloadVisit) ([]PartProbe, error) {
	outputs, err := (describedPartCodec{}).MapSnapshotParts(v)
	if err != nil {
		return nil, err
	}
	probes := make([]PartProbe, 0, len(outputs))
	for _, out := range outputs {
		probes = append(probes, PartProbe{Descriptor: PartDescriptor{Address: out.Address, Value: out.Value, SnapshotID: out.SnapshotID}, LocalComplete: out.State == "completed"})
	}
	return probes, nil
}

// plainPartValue is of a family that describes no parts, with a payload as
// large as a record's, and counts its encodings.
type plainPartValue struct {
	fail    error
	encodes atomic.Int32
}

func (*plainPartValue) Type() *ast.Type {
	return &ast.Type{NamedType: "PlainPartValue", NonNull: true}
}

func (v *plainPartValue) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	v.encodes.Add(1)
	if v.fail != nil {
		return PersistedObjectEncoding{}, v.fail
	}
	raw, err := json.Marshal(mergeBenchBody("plain", 44))
	return PersistedObjectEncoding{JSON: raw}, err
}

func (*plainPartValue) DecodePersistedObject(context.Context, *PersistDecodeContext, json.RawMessage) (Typed, error) {
	return &plainPartValue{}, nil
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.DescribedPart", Typed: (*describedPartValue)(nil),
		Visitor: PersistedNoReferences{}, Transfer: describedPartCodec{},
	})
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.PlainPart", Typed: (*plainPartValue)(nil),
		Visitor: PersistedNoReferences{},
	})
}

// describedPartSizes is a snapshot manager that reads each snapshot's usage as
// a number of bytes its name gives, in a chain of its own parents.
type describedPartSizes map[string]string

func (describedPartSizes) SnapshotUsage(_ context.Context, id string) (int64, error) {
	return int64(1000 * len(id)), nil
}

func (parents describedPartSizes) SnapshotParent(_ context.Context, id string) (string, error) {
	return parents[id], nil
}

func (describedPartSizes) OwnFileSize(context.Context, string, string) (int64, bool, error) {
	return 0, false, nil
}

// capturedRecordParts is what completePartsHeld reported before objects described
// their own parts, with a reader that reads sizes: the complete parts of the
// row's captured record, with the sizes of the parts' snapshots, or the parts
// its gate settled when the record couldn't be captured or described.
func capturedRecordParts(ctx context.Context, c *Cache, row *sharedResult, reader partSizeReader) ([]string, []int64) {
	record, err := c.captureRowRecord(ctx, row)
	if err != nil {
		return row.settledPartKeys(), nil
	}
	probes, err := describePartRecord(record)
	if err != nil {
		return row.settledPartKeys(), nil
	}
	keys, parts := keyedCompleteParts(completePartDescriptors(probes))
	if reader == nil {
		return keys, nil
	}
	sizes := make([]int64, len(parts))
	for i, part := range parts {
		if sizes[i], err = partRawSize(ctx, reader, part); err != nil {
			return keys, nil
		}
	}
	return keys, sizes
}

// A row's complete parts, and their sizes when a snapshot manager reads them,
// are the same whether its objects describe them from their live values or
// its record is captured and described, in every case the record's capture
// and description handle: a value that can't describe itself, a description
// that fails, links the record would refuse, an output that changes while it
// is read, and inline list items. A value that describes itself isn't
// encoded, and nor is one of a family that describes no parts, whose record
// has none either way.
func TestCompletePartsDescribedFromLiveValues(t *testing.T) {
	t.Parallel()
	key := func(path PersistedRefPath) string {
		key, err := partAddressKey(PersistedPartAddress{OutputPath: path, Part: "snapshot"})
		require.NoError(t, err)
		return key
	}
	duplicate := []PersistedSnapshotRefLink{{RefKey: "a", Role: "snapshot"}, {RefKey: "b", Role: "snapshot"}}
	for _, test := range []struct {
		name  string
		value func() Typed
		want  []string
		// size is the size of the part when there is one part: its
		// snapshot's, by describedPartSizes.
		size    int64
		encodes int32
		// readsWithoutCapture is set where the record can't be captured, because
		// its value fails to encode, but the value is of a family that describes
		// no parts, so it is never encoded: its read succeeds, with no parts,
		// where the record's capture reads the parts its gate settled.
		readsWithoutCapture bool
	}{
		{name: "complete", value: func() Typed { return &describedPartValue{done: true, snapshot: "snap"} }, want: []string{key(nil)}, size: 4000},
		{name: "complete with no snapshot", value: func() Typed { return &describedPartValue{done: true} }, want: []string{key(nil)}},
		{name: "pending", value: func() Typed { return &describedPartValue{} }},
		{name: "with its snapshot link", value: func() Typed {
			return &describedPartValue{done: true, links: []PersistedSnapshotRefLink{{RefKey: "ref", Role: "snapshot"}}}
		}, want: []string{key(nil)}},
		{name: "deferring to its encoding", value: func() Typed { return &describedPartValue{done: true, cant: true, snapshot: "snap"} }, want: []string{key(nil)}, size: 4000, encodes: 1},
		{name: "failing", value: func() Typed { return &describedPartValue{done: true, fail: errors.New("boom")} }},
		{name: "with a role declared twice", value: func() Typed { return &describedPartValue{done: true, links: duplicate} }},
		{name: "with a link inside itself", value: func() Typed {
			return &describedPartValue{done: true, links: []PersistedSnapshotRefLink{{OutputPath: PersistedRefPath{}.Field("items").Index(0), RefKey: "ref", Role: "snapshot"}}}
		}},
		{name: "changing while read", value: func() Typed { return &describedPartValue{done: true, changes: true} }},
		{name: "inline list items", value: func() Typed {
			return Array[*describedPartValue]{{done: true, snapshot: "first"}, {}, {done: true, cant: true, snapshot: "third"}}
		}, want: sortedStrings([]string{key(PersistedRefPath{}.Field("items").Index(0)), key(PersistedRefPath{}.Field("items").Index(2))}), encodes: 1},
		{name: "nested list items", value: func() Typed {
			return Array[Array[*describedPartValue]]{{{done: true}}, {{}, {done: true}}}
		}, want: sortedStrings([]string{
			key(PersistedRefPath{}.Field("items").Index(0).Field("items").Index(0)),
			key(PersistedRefPath{}.Field("items").Index(1).Field("items").Index(1)),
		})},
		{name: "plain list items", value: func() Typed { return Array[String]{"a", "b"} }},
		{name: "of a family with no parts", value: func() Typed { return &plainPartValue{} }},
		{name: "of a family with no parts, failing to encode", value: func() Typed { return &plainPartValue{fail: errors.New("boom")} }, readsWithoutCapture: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, c, srv := statePartCache(t, "")
			t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
			srv.InstallObject(NewClass(srv, ClassOpts[*describedPartValue]{}))
			srv.InstallObject(NewClass(srv, ClassOpts[*plainPartValue]{}))
			value := test.value()
			res := persistedListTestResult(t, ctx, c, srv, "described", value)
			row := res.cacheSharedResult()
			encodes := func() int32 {
				switch value := value.(type) {
				case *describedPartValue:
					return value.encodes.Load()
				case *plainPartValue:
					return value.encodes.Load()
				case Array[*describedPartValue]:
					var n int32
					for _, item := range value {
						n += item.encodes.Load()
					}
					return n
				}
				return 0
			}

			before := encodes()
			parts, version, err := c.describeRowParts(ctx, row)
			described := encodes() - before
			var keys []string
			if err != nil {
				keys = row.settledPartKeys()
			} else {
				require.NotNil(t, version)
				keys, _ = keyedCompleteParts(parts)
			}
			require.Equal(t, test.want, keys)
			require.Equal(t, test.encodes, described, "objects encoded while described")
			refKeys, _ := capturedRecordParts(ctx, c, row, nil)
			require.Equal(t, refKeys, keys)
			require.Equal(t, test.want, c.completePartKeys(ctx, row))

			// With a snapshot manager that reads sizes, the row's parts and
			// their sizes are the record's, and read from the descriptions
			// without capturing the record when the objects describe them.
			reader := describedPartSizes{}
			row.completeParts.Store(nil)
			before = encodes()
			gotKeys, gotSizes, gotErr := c.completeParts(ctx, row, reader)
			require.Equal(t, test.encodes, encodes()-before, "objects encoded while their sizes are read")
			refKeys, refSizes := capturedRecordParts(ctx, c, row, reader)
			require.Equal(t, refKeys, gotKeys)
			if test.readsWithoutCapture {
				require.NoError(t, gotErr, "the read doesn't capture the record")
				require.Empty(t, gotKeys)
				require.Equal(t, []int64{}, gotSizes, "sizes are read, and there are none")
				require.Nil(t, refSizes, "the capture of the record fails")
			} else {
				require.Equal(t, refSizes, gotSizes)
			}
			if test.size != 0 {
				require.Equal(t, []int64{test.size}, gotSizes)
			}
			cached := row.completeParts.Load()
			if cached != nil && len(gotKeys) == len(test.want) && len(test.want) > 0 {
				require.Equal(t, gotSizes, cached.sizes, "the read is kept with its sizes")
			}
		})
	}
}
