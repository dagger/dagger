package dagql

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// sentTestCall has an engine compute field on receiver, with args as results that it
// takes, and returns what it computed.
func sentTestCall(t *testing.T, ctx context.Context, c *Cache, srv *Server, field string, value Typed, receiver AnyResult, args ...AnyResult) AnyResult {
	t.Helper()
	ref := func(res AnyResult) *ResultCallRef {
		return &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}
	}
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(value.Type()), View: "v1.0.0"}
	if receiver != nil {
		frame.Receiver = ref(receiver)
	}
	for i, arg := range args {
		frame.Args = append(frame.Args, &ResultCallArg{Name: fmt.Sprint("arg", i), Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref(arg)}})
	}
	frame.Args = append(frame.Args, &ResultCallArg{Name: "name", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: field}})
	made := frame.clone()
	made.ExtraDigests = []call.ExtraDigest{{Digest: testDigest(field + "-manifest"), Label: call.ExtraDigestLabelManifest}}
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, made)
	})
	require.NoError(t, err)
	return res
}

// sentTestBundle is an export with what a store is told of one: values that name others in
// their calls and in their payloads, a list of results, parts in each state, read
// records, and a chain that is the first layers of another's. deps are two of its values.
func sentTestBundle(t *testing.T) (c *Cache, bundle ValueBundle, deps []AnyResult) {
	t.Helper()
	h := newReadTransferTest(t)
	h.index(true, "one")
	h.index(true, "two")
	parts := []transferTestPart{{Part: "metadata", State: "metadata"}, {Part: "fs", State: "pending", Kind: "directory"}, {Part: "meta", State: "absent", Kind: "file"}, {Part: "done", State: "completed", Kind: "snapshot"}}
	below := sentTestCall(t, h.ctx, h.a, h.srv, "below", &transferTestValue{Text: "below", Parts: parts}, h.value)
	child := uint64(below.cacheSharedResult().id)
	item := sentTestCall(t, h.ctx, h.a, h.srv, "item", String("text"), nil)
	list := sentTestCall(t, h.ctx, h.a, h.srv, "list", DynamicResultArrayOutput{Elem: String(""), Values: []AnyResult{item}}, below)
	root := sentTestCall(t, h.ctx, h.a, h.srv, "root", &transferTestValue{Text: "root", Child: child}, list, below, item)
	transferTestDependency(h.a, h.ctx, root, below)
	bundle = uploadTestBundle(t, h.ctx, h.a, root)
	require.GreaterOrEqual(t, len(bundle.Rows), 5)
	return h.a, bundle, []AnyResult{h.value, item}
}

// An engine says beside each record that it exports for a store which call the record is of
// and which parts it has, also beside one that names a row which the store has. That is
// what the engine itself has of the value, and what one that merges the record reads from
// it. In any other export it says nothing beside a record.
func TestAnExportForAStoreSaysWhatItsRecordsHave(t *testing.T) {
	t.Parallel()
	engine, whole, deps := sentTestBundle(t)
	ctx := cacheTestContext(t.Context())
	root := Result[Typed]{shared: entryForTest(engine, whole.Rows[len(whole.Rows)-1].Number)}
	export := func(known *KnownRows, forStore bool) (bundle ValueBundle, rows ExportedRows) {
		require.NoError(t, engine.WithExportedValues(ctx, ValueSelection{Roots: []AnyResult{root}, Known: known, ForStore: forStore}, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
			bundle, rows = values.Bundle, values.Rows
			return nil
		}))
		return bundle, rows
	}
	known := NewKnownRows()
	_, rows := export(nil, true)
	kept := ExportedRows{Full: map[uint64]RowRevision{}}
	for _, dep := range deps {
		kept.Full[rowNumber(dep)] = rows.Full[rowNumber(dep)]
	}
	known.Merged(kept)
	partial, _ := export(known, true)
	held, full := heldNumbers(partial)
	require.NotEmpty(t, held)
	require.NotEmpty(t, full)

	// The bundle that another engine merges has only the records.
	store := newTestStore(t)
	bare := store.bundle(store.merge(whole)...)
	for i := range bare.Rows {
		bare.Rows[i].Parts = nil
	}
	mergedCtx, merged, _ := transferTestCache(t)
	reply, err := merged.MergeValues(mergedCtx, cloudCacheID, bare)
	require.NoError(t, err)
	parts, landed := map[uint64][]PersistedPartAddress{}, map[digest.Digest]uint64{}
	for _, value := range reply.Values {
		parts[value.Number] = value.Parts
		landed[store.entry(bare.Rows[value.Ordinal-1].Number).v] = value.Number
	}

	for _, bundle := range []ValueBundle{whole, partial} {
		for _, row := range bundle.Rows {
			if row.Held != nil {
				require.Nil(t, row.About, "held row %d", row.Ordinal)
				require.Nil(t, row.Parts, "held row %d", row.Ordinal)
				continue
			}
			about := row.About
			v := cmp.Or(about.Key, about.Recipe)
			require.Equal(t, about.FollowsFromInputs, row.Run == nil, "a run is named of a step that can differ")
			if row.Run != nil {
				v = row.Run.Value()
			}
			number := landed[v]
			require.NotZero(t, number)
			for c, entry := range map[*Cache]uint64{engine: row.Number, merged: number} {
				plan, err := c.transferIdentityPlanOf(entryForTest(c, entry))
				require.NoError(t, err)
				require.Equal(t, plan.recipe, about.Recipe)
				require.Equal(t, plan.self, about.Self)
				require.Equal(t, plan.frame.FollowsFromInputs, about.FollowsFromInputs)
				require.Len(t, about.Inputs, len(plan.inputs))
				for i, input := range about.Inputs {
					require.Equal(t, plan.inputs[i], input.Digest)
					require.Equal(t, plan.provenance[i] == egraphInputProvenanceKindResult, input.Result)
				}
				key, err := c.callKey(plan.frame)
				require.NoError(t, err)
				require.Equal(t, key, cmp.Or(about.Key, about.Recipe))
				require.NotEqual(t, about.Recipe, about.Key, "a key that is the recipe is left out")
				require.Equal(t, plan.frame.ExtraDigests, about.Extras)
				require.Equal(t, plan.frame.Field, about.Field)
				require.Equal(t, plan.frame.Type.NamedType, about.Type)
			}
			require.False(t, about.Imported)

			require.ElementsMatch(t, parts[number], row.Parts.Complete)
			if about.Field == "below" {
				part := func(name PartKey) PersistedPartAddress { return PersistedPartAddress{Part: name} }
				// That a part is absent is final.
				require.ElementsMatch(t, []PersistedPartAddress{part("done"), part("metadata"), part("meta")}, row.Parts.Complete)
				require.ElementsMatch(t, []TransferredDeclaredPart{{Address: part("fs"), State: "pending", Kind: "directory"}, {Address: part("meta"), State: "absent", Kind: "file"}}, row.Parts.Declared)
				require.True(t, row.Parts.Ran())
			} else {
				require.False(t, row.Parts.Ran())
			}
		}
	}

	plain, _ := export(nil, false)
	for _, row := range plain.Rows {
		require.Nil(t, row.About, "row %d", row.Ordinal)
		require.Nil(t, row.Parts, "row %d", row.Ordinal)
	}
}

// A record holds a value unless its object is still to be made: a part that its step makes
// is pending, and none that it makes is complete. A part that it only copies, and one that
// is absent, hold nothing of its run. Complete metadata does, which carries what a step
// below computed.
func TestWhichRecordsHoldAValue(t *testing.T) {
	t.Parallel()
	at := func(parts ...PartKey) (addresses []PersistedPartAddress) {
		for _, part := range parts {
			addresses = append(addresses, PersistedPartAddress{Part: part})
		}
		return addresses
	}
	part := func(name PartKey, state string) TransferredDeclaredPart {
		return TransferredDeclaredPart{Address: at(name)[0], State: state}
	}
	pending := []TransferredDeclaredPart{part("snapshot", "pending")}
	object := persistedResultKindObject
	for name, tc := range map[string]struct {
		kind  string
		parts TransferredRecordParts
		holds bool
	}{
		"a scalar":                   {kind: persistedResultKindScalar, holds: true},
		"a list":                     {kind: persistedResultKindList, holds: true},
		"a list with a pending part": {kind: persistedResultKindList, parts: TransferredRecordParts{Declared: pending}, holds: true},
		"a reference":                {kind: persistedResultKindRef, holds: true},
		"an object with no parts":    {kind: object, holds: true},
		"a pending part":             {kind: object, parts: TransferredRecordParts{Declared: pending}},
		"only a copied part pending": {kind: object, parts: TransferredRecordParts{Declared: pending, Copied: at("snapshot")}, holds: true},
		"a complete part beside it":  {kind: object, parts: TransferredRecordParts{Declared: pending, Complete: at("meta")}, holds: true},
		"a complete copied part":     {kind: object, parts: TransferredRecordParts{Declared: pending, Complete: at("meta"), Copied: at("meta")}},
		"an absent part":             {kind: object, parts: TransferredRecordParts{Declared: append(slices.Clone(pending), part("meta", "absent")), Complete: at("meta")}},
		"metadata":                   {kind: object, parts: TransferredRecordParts{Declared: pending, Complete: at("metadata")}, holds: true},
		"copied metadata":            {kind: object, parts: TransferredRecordParts{Declared: pending, Complete: at("metadata"), Copied: at("metadata")}, holds: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, !tc.holds, holdsNoValue(tc.kind, tc.parts))
		})
	}
}

// An export says so of an object that is still to be made, and not of a list that has the
// same object as an item without an entry of its own.
func TestAnExportSaysWhichRecordHoldsNoValue(t *testing.T) {
	t.Parallel()
	e := newRelayEngine(t, false)
	unmade := func() *transferTestValue {
		return &transferTestValue{Text: "unmade", Parts: []transferTestPart{{Part: "snapshot", State: "pending", Kind: "directory"}}}
	}
	object := e.compute(t, "object", nil, unmade())
	frame := e.frame("list", DynamicResultArrayOutput{Elem: &transferTestValue{}}, nil)
	frame.Nth, frame.Type = 1, frame.Type.Elem
	item, err := NewObjectResultForCall(unmade(), e.srv, frame)
	require.NoError(t, err)
	list := e.compute(t, "list", nil, DynamicResultArrayOutput{Elem: &transferTestValue{}, Values: []AnyResult{item}})

	said := map[string]*TransferredValue{}
	bundle := e.upload(t, object, list)
	for i, row := range bundle.Rows {
		said[row.About.Field] = &bundle.Rows[i]
	}
	require.Len(t, said, 2)
	for field, row := range said {
		require.Len(t, row.Parts.Declared, 1, "%s has a pending part", field)
		require.Empty(t, row.Parts.Complete)
	}
	require.True(t, said["object"].About.HoldsNoValue)
	require.False(t, said["list"].About.HoldsNoValue)
}
