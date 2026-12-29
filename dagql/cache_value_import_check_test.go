package dagql

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// validateStoredBundle checks a bundle from the remote cache, whose rows' declared
// parts are stored by ordinal, as a merge checks it.
func validateStoredBundle(bundle ValueBundle, stored map[uint64][]declaredPart) error {
	_, err := checkValueBundle(cloudCacheID, bundle, true, stored)
	return err
}

// checkTestRecord is the record of a call at a number, whose value is null: what the
// parts of a row are is said apart from its record.
func checkTestRecord(number uint64, field string) PersistedRecord {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&transferTestValue{}).Type())}
	frame.Type.NonNull = false
	return PersistedRecord{
		ResultID: number,
		Envelope: PersistedResultEnvelope{Version: persistedResultEnvelopeVersion, Kind: persistedResultKindNull, ResultID: number},
		Call:     frame,
	}
}

// checkTestBundle is a bundle as the remote cache sends it: a
// root record over a held row, which comes first, with an output at a part the
// root's record declares pending; and the root's declared parts. The record is
// 7 of the engine that made it, and calls the held row 8.
func checkTestBundle(t *testing.T) (ValueBundle, map[uint64][]declaredPart) {
	t.Helper()
	address := PersistedPartAddress{OutputPath: PersistedRefPath{}.Field("fs"), Part: "snapshot"}
	key, err := partAddressKey(address)
	require.NoError(t, err)
	value := WirePartValue(SnapshotValue{Kind: "directory", Path: "/"})
	bundle := ValueBundle{
		Roots: []TransferredRoot{{Ordinal: 1}},
		Rows: []TransferredValue{
			{Ordinal: 2, Number: 1002, Held: &HeldRow{V: "xxh3:0123456789abcdef"}},
			{Ordinal: 1, Number: 1001, Record: checkTestRecord(7, "checked"), Deps: []TransferOrdinal{2}, DepNumbers: []uint64{8}},
		},
		Outputs: []TransferredOutput{{Ordinal: 1, Address: address, State: "completed", Value: &value, Chain: &OfferedChain{}, Owner: &PersistedOfferOwner{}}},
	}
	stored := map[uint64][]declaredPart{1: {{key: key, address: address, state: "pending", kind: "directory"}}}
	return bundle, stored
}

// A stored bundle's check finds each fault it is given, one at a time, and
// passes the bundle without it: its rows by ordinal, the numbers that a record
// has for them, its calls' values and input lists, its outputs' services' rows, a
// row's declared parts, where the last part declared at an address is the one an
// output is checked against, and its closure.
func TestAStoredBundlesCheckFindsEachFault(t *testing.T) {
	t.Parallel()
	bundle, stored := checkTestBundle(t)
	require.NoError(t, validateStoredBundle(bundle, stored), "the bundle as built")

	for _, tc := range []struct {
		name  string
		fault func(*ValueBundle, map[uint64][]declaredPart)
		err   string
	}{
		{"an ordinal past the rows", func(b *ValueBundle, _ map[uint64][]declaredPart) { b.Rows[1].Ordinal = 3 }, "invalid ordinal 3"},
		{"two rows of one ordinal", func(b *ValueBundle, _ map[uint64][]declaredPart) { b.Rows[1].Ordinal = 2 }, "duplicate ordinal 2"},
		{"a call with no self digest", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Calls = []TransferredCall{{Key: "call", Value: 1}}
		}, "call 0: no self digest"},
		{"a call on no row", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Calls = []TransferredCall{{Self: "self", Key: "call", Value: 5}}
		}, "call 0: value 5 is no row"},
		{"a call's input in no list", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Calls = []TransferredCall{{Self: "self", Key: "call", Value: 1, Inputs: []int{5}}}
		}, "call 0: input 0's list 5 is no list"},
		{"a list with no digest", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.InputDigests = [][]string{{}}
		}, "input list 1: a class has 0 digests"},
		{"a list with what is no digest", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.InputDigests = [][]string{{"nothing"}}
		}, `input list 1: a class has "nothing", which is not a digest`},
		{"a held row that carries reads", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[0].Reads = []TransferredRead{{Base: "base"}}
		}, "row 2: held row carries reads"},
		{"a held row that carries a record", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[0].Record.ResultID = 8
		}, "row 2: held row carries a record"},
		{"a held row that carries a record's numbers", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[0].DepNumbers = []uint64{9}
		}, "row 2: held row carries a record's numbers"},
		{"a held row that carries content digests", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[0].Contents = []digest.Digest{testDigest("content")}
		}, "row 2: held row carries content digests"},
		{"an empty content digest", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].Contents = []digest.Digest{testDigest("content"), ""}
		}, "row 1: empty content digest"},
		{"no number for a dependency", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].DepNumbers = nil
		}, "row 1: 0 numbers for 1 dependencies"},
		{"a number for no dependency", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].DepNumbers = []uint64{8, 0}
		}, "row 1: 2 numbers for 1 dependencies"},
		{"one number for two dependencies", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].Deps, b.Rows[1].DepNumbers = []TransferOrdinal{2, 2}, []uint64{8, 8}
		}, "row 1: zero or duplicate dependency 8"},
		{"the record's own number for a dependency", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].DepNumbers = []uint64{7}
		}, "row 1: a dependency has the record's own number 7"},
		{"a record whose envelope has another number", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].Record.Envelope.ResultID = 1001
		}, "row 1: row/envelope self ID mismatch"},
		{"a record that names a row by a number that isn't said", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].Record.Call.Receiver = &ResultCallRef{ResultID: 8}
			b.Rows[1].DepNumbers = []uint64{0}
		}, "to 8 is not a direct dependency"},
		{"a record that names a row by the service's number", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows[1].Record.Call.Receiver = &ResultCallRef{ResultID: 1002}
		}, "to 1002 is not a direct dependency"},
		{"an output's service on no row", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			value := WirePartValue(SnapshotValue{Kind: "directory", Path: "/", Services: []TransferredServiceBinding{{ServiceResultID: 9, Hostname: "svc"}}})
			b.Outputs[0].Value = &value
			b.Outputs[0].Owner = &PersistedOfferOwner{DependencyIDs: []uint64{9}}
		}, "output refers to missing service 9"},
		{"an output whose value can't be read", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			value := *b.Outputs[0].Value
			value.Record = json.RawMessage(`{"services":[{"service":1}]}`)
			b.Outputs[0].Value = &value
		}, "part value's record names 1 services, and the value has 0"},
		{"an output at a part the record doesn't declare", func(_ *ValueBundle, s map[uint64][]declaredPart) {
			part := s[1][0]
			part.key = "other"
			s[1] = []declaredPart{part}
		}, "unknown output address"},
		{"a part declared absent after pending", func(_ *ValueBundle, s map[uint64][]declaredPart) {
			absent := s[1][0]
			absent.state = "absent"
			s[1] = []declaredPart{s[1][0], absent}
		}, "output state differs from recorded part"},
		{"a row outside the roots' closure", func(b *ValueBundle, _ map[uint64][]declaredPart) {
			b.Rows = append(b.Rows, TransferredValue{Ordinal: 3, Number: 9, Held: &HeldRow{V: "xxh3:fedcba9876543210"}})
		}, "outside its root closure"},
		{"a row only a call names as its value", func(b *ValueBundle, s map[uint64][]declaredPart) {
			b.Rows = append(b.Rows, TransferredValue{Ordinal: 3, Number: 9, Record: checkTestRecord(9, "outside")})
			s[3] = []declaredPart{}
			b.Calls = []TransferredCall{{Self: "self", Key: "call", Value: 3}}
		}, "outside its root closure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bundle, stored := checkTestBundle(t)
			tc.fault(&bundle, stored)
			require.ErrorContains(t, validateStoredBundle(bundle, stored), tc.err)
		})
	}

	// A record needn't refer to a row's dependency, nor to any of several, and
	// can have two names for one.
	for _, numbers := range [][]uint64{{0}, {0, 0}, {0, 8, 0}, {8, 9}} {
		bundle, stored = checkTestBundle(t)
		bundle.Rows[1].DepNumbers = numbers
		bundle.Rows[1].Deps = slices.Repeat([]TransferOrdinal{2}, len(numbers))
		require.NoError(t, validateStoredBundle(bundle, stored), "the numbers %v", numbers)
	}

	// Declared pending after absent, the part is pending, as the output
	// needs.
	bundle, stored = checkTestBundle(t)
	absent := stored[1][0]
	absent.state = "absent"
	stored[1] = []declaredPart{absent, stored[1][0]}
	require.NoError(t, validateStoredBundle(bundle, stored), "the last part declared at the address")
}

// The records of any other cache than the service have the numbers of that cache's
// rows, so a bundle of one says no others.
func TestABundleOfACachesOwnRecordsSaysNoOtherNumbers(t *testing.T) {
	t.Parallel()
	for _, from := range []CacheID{imageCacheID, ""} {
		build := func() (ValueBundle, map[uint64][]declaredPart) {
			bundle, stored := checkTestBundle(t)
			bundle.Rows[0].Number, bundle.Rows[1].Number, bundle.Rows[1].DepNumbers = 8, 7, nil
			bundle.Rows[1].Record.Call.Receiver = &ResultCallRef{ResultID: 8}
			return bundle, stored
		}
		bundle, stored := build()
		_, err := checkValueBundle(from, bundle, true, stored)
		require.NoError(t, err)

		bundle.Rows[1].DepNumbers = []uint64{8}
		_, err = checkValueBundle(from, bundle, true, stored)
		require.ErrorContains(t, err, "row 1: numbers of dependencies, which only the Cloud sends")

		bundle, stored = build()
		bundle.Rows[1].Contents = []digest.Digest{testDigest("content")}
		_, err = checkValueBundle(from, bundle, true, stored)
		require.ErrorContains(t, err, "row 1: content digests beside the record, which only the Cloud sends")

		bundle, stored = build()
		bundle.Rows[1].Number = 1001
		_, err = checkValueBundle(from, bundle, true, stored)
		require.ErrorContains(t, err, "row 1: record 7 is not its sender number 1001")
	}
}

// A part its producer knows has no source is an output that is pending and
// has no chain: it offers nothing, so a merge attaches no offer to its row,
// and the part is made. It may keep its owner, which holds the rows the owner
// names in the bundle's closure, as it does with a chain: a bundle refuses a
// row its roots don't reach. Only a pending output may: another state with an
// owner and no chain is refused.
func TestAPendingOutputWithoutAChainMayKeepItsOwner(t *testing.T) {
	t.Parallel()
	// The bundle has a row, 3, that only the output's owner reaches.
	build := func(t *testing.T) (ValueBundle, map[uint64][]declaredPart) {
		t.Helper()
		bundle, stored := checkTestBundle(t)
		bundle.Rows = append(bundle.Rows, TransferredValue{Ordinal: 3, Number: 9, Held: &HeldRow{V: "xxh3:fedcba9876543210"}})
		bundle.Outputs = []TransferredOutput{{Ordinal: 1, Address: bundle.Outputs[0].Address, State: "pending", Owner: &PersistedOfferOwner{DependencyIDs: []uint64{3}}}}
		return bundle, stored
	}
	bundle, stored := build(t)
	require.NoError(t, validateStoredBundle(bundle, stored), "the owner keeps row 3 in the closure")

	bundle.Outputs[0].Owner = nil
	require.ErrorContains(t, validateStoredBundle(bundle, stored), "outside its root closure", "without the owner, row 3 is no part of it")

	for _, state := range []string{"absent", "metadata"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			bundle, stored := build(t)
			bundle.Outputs[0].State = state
			part := stored[1][0]
			part.state = state
			stored[1] = []declaredPart{part}
			require.ErrorContains(t, validateStoredBundle(bundle, stored), "output owner without chain")
		})
	}
}
