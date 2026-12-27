package dagql

import (
	"context"
	"fmt"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/snapshots/config"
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
	parts := map[uint64][]PersistedPartAddress{}
	for _, value := range reply.Values {
		parts[value.Number] = value.Parts
	}

	for _, bundle := range []ValueBundle{whole, partial} {
		for _, row := range bundle.Rows {
			if row.Held != "" {
				require.Nil(t, row.About, "held row %d", row.Ordinal)
				require.Nil(t, row.Parts, "held row %d", row.Ordinal)
				continue
			}
			about := row.About
			landed := merged.EquivalentEntries(about.Recipe.String())
			require.Len(t, landed, 1)
			for c, entry := range map[*Cache]uint64{engine: row.Number, merged: landed[0]} {
				plan, err := c.transferIdentityPlanOf(entryForTest(c, entry))
				require.NoError(t, err)
				require.Equal(t, plan.recipe, about.Recipe)
				require.Equal(t, plan.self, about.Self)
				require.Len(t, about.Inputs, len(plan.inputs))
				for i, input := range about.Inputs {
					require.Equal(t, plan.inputs[i], input.Digest)
					require.Equal(t, plan.provenance[i] == egraphInputProvenanceKindResult, input.Result)
				}
				require.Equal(t, plan.frame.ExtraDigests, about.Extras)
				require.Equal(t, plan.frame.Field, about.Field)
				require.Equal(t, plan.frame.Type.NamedType, about.Type)
			}
			require.False(t, about.Imported)

			require.ElementsMatch(t, parts[landed[0]], row.Parts.Complete)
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
