package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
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

// sentTestBundle is an export with what a store reads of one: values that name others in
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
	bundle = exportTestBundle(t, h.ctx, h.a, root)
	require.GreaterOrEqual(t, len(bundle.Values), 5)
	bundle.Values[0].Record.Envelope.Imported = true
	return h.a, bundle, []AnyResult{h.value, item}
}

// engineHeldTestBundle is bundle with the row of each of held sent as a held
// row: its recipe and sending facts, with no record and no dependencies.
func engineHeldTestBundle(t *testing.T, c *Cache, bundle ValueBundle, held ...AnyResult) ValueBundle {
	t.Helper()
	out := bundle
	out.Values = append([]TransferredValue(nil), bundle.Values...)
	for _, res := range held {
		shared := res.cacheSharedResult()
		recipe, err := shared.loadResultCall().deriveRecipeDigest(c)
		require.NoError(t, err)
		found := false
		for i, row := range out.Values {
			if row.SenderNumber != uint64(shared.id) {
				continue
			}
			out.Values[i] = TransferredValue{Ordinal: row.Ordinal, SenderNumber: row.SenderNumber, SenderReplacements: row.SenderReplacements, Record: PersistedRecord{ResultID: row.SenderNumber}, ExpiresAtUnix: row.ExpiresAtUnix, Held: recipe}
			found = true
		}
		require.True(t, found, "the bundle carries entry %d", shared.id)
	}
	return out
}

// What a store reads of a bundle's rows, and what it keeps of their records, is what the
// engine that sent them has of them, and what one that merges them from the store then
// has: each row's identity, its parts and its read records, and its record at the numbers
// of the store's entries. The store sends the record with the JSON that it has whole.
func TestSentValuesAreWhatAnEngineHas(t *testing.T) {
	t.Parallel()
	engine, whole, held := sentTestBundle(t)
	// A bundle that a store sends has the values that both of its forms are of.
	store := newTestStore(t)
	roots := store.merge(whole)
	ctx, merged, _ := transferTestCache(t)
	reply, err := merged.MergeValues(ctx, cloudCacheID, store.bundle(roots...))
	require.NoError(t, err)
	require.True(t, reply.Committed)

	for _, bundle := range []ValueBundle{
		whole,
		// The store has some of the values, so the engine names them.
		engineHeldTestBundle(t, engine, whole, held...),
	} {
		raw, err := json.Marshal(bundle)
		require.NoError(t, err)
		sent, err := ReadSentValues(bundle)
		require.NoError(t, err)
		require.Len(t, sent.Order, len(bundle.Values))
		// The numbers that a store could give the rows.
		number := func(ordinal TransferOrdinal) uint64 { return 1000 + uint64(ordinal) }
		readPlans := map[digest.Digest]*ReadPlan{}
		done := map[TransferOrdinal]bool{}
		for _, place := range sent.Order {
			row, id := bundle.Values[place], sent.Identities[place]
			require.Equal(t, place, sent.Place(row.Ordinal))
			for _, dep := range row.DependencyIDs {
				require.True(t, done[TransferOrdinal(dep)])
			}
			done[row.Ordinal] = true
			if row.Held != "" {
				require.Equal(t, SentIdentity{Recipe: row.Held}, id)
				_, err := sent.Record(place, nil)
				require.ErrorContains(t, err, "held")
				continue
			}
			landed := merged.EquivalentEntries(id.Recipe.String())
			require.Len(t, landed, 1)
			for c, entry := range map[*Cache]uint64{engine: row.SenderNumber, merged: landed[0]} {
				plan, err := c.transferIdentityPlanOf(entryForTest(c, entry))
				require.NoError(t, err)
				require.Equal(t, plan.recipe, id.Recipe)
				require.Equal(t, plan.self, id.Self)
				require.Len(t, id.Inputs, len(plan.inputs))
				for i, input := range id.Inputs {
					require.Equal(t, plan.inputs[i], input.Digest)
					require.Equal(t, plan.provenance[i] == egraphInputProvenanceKindResult, input.Result)
				}
				require.Equal(t, plan.frame.ExtraDigests, id.Extras)
				require.Equal(t, plan.frame.FollowsFromInputs, id.FollowsFromInputs)
				require.Equal(t, plan.frame.Field, id.Field)
			}
			if row.Record.Call.Receiver != nil {
				require.Equal(t, row.Record.Call.Receiver.ResultID, bundle.Values[sent.Place(id.Receiver)].SenderNumber)
			} else {
				require.Zero(t, id.Receiver)
			}
			good, err := CheckTransferredReads(row.Reads, readPlans)
			require.NoError(t, err)
			require.Len(t, good, len(row.Reads))
			for i, read := range good {
				require.Equal(t, row.Reads[i], read)
			}

			record, err := sent.Record(place, number)
			require.NoError(t, err)
			require.Equal(t, row.Record.Envelope.Imported, record.Imported)
			if id.Field == "below" {
				part := func(name PartKey) PersistedPartAddress { return PersistedPartAddress{Part: name} }
				// That a part is absent is final.
				require.ElementsMatch(t, []PersistedPartAddress{part("done"), part("metadata"), part("meta")}, record.Parts.Complete)
				require.ElementsMatch(t, []TransferredDeclaredPart{{Address: part("fs"), State: "pending", Kind: "directory"}, {Address: part("meta"), State: "absent", Kind: "file"}}, record.Parts.Declared)
				require.True(t, record.Parts.Ran())
			} else {
				require.False(t, record.Parts.Ran())
			}

			// The same row with its record whole, at the store's numbers.
			value := TransferredValue{Ordinal: row.Ordinal, SenderNumber: number(row.Ordinal), DependencyIDs: row.DependencyIDs, Reads: row.Reads}
			want := sentTestJSON(t, value, row.Record, func(sender uint64) uint64 {
				i := slices.IndexFunc(bundle.Values, func(v TransferredValue) bool { return v.SenderNumber == sender })
				return number(bundle.Values[i].Ordinal)
			})
			value.SetStored(number(row.Ordinal), record.StoredRecord)
			got, err := json.Marshal(value)
			require.NoError(t, err)
			require.Equal(t, want, string(got))

			// A price reads no bytes.
			value.SetStored(number(row.Ordinal), StoredRecord{EnvelopeBytes: record.EnvelopeBytes, CallBytes: record.CallBytes})
			size, err := value.EncodedSize()
			require.NoError(t, err)
			require.EqualValues(t, len(want), size)
		}
		after, err := json.Marshal(bundle)
		require.NoError(t, err)
		require.Equal(t, string(raw), string(after), "the bundle is the caller's")
	}
}

// sentTestJSON is the JSON of value with rec as its record, as an engine that got it
// would send it: every reference in it is renamed.
func sentTestJSON(t *testing.T, value TransferredValue, rec PersistedRecord, renamed func(uint64) uint64) string {
	t.Helper()
	rec, err := normalizeTransferRecord(rec)
	require.NoError(t, err)
	rec, err = VisitEncodedReferences(rec, func(ref *PersistedRef) error {
		if ref.RecipeID == nil && ref.ResultID != 0 {
			ref.ResultID = renamed(ref.ResultID)
		}
		return nil
	})
	require.NoError(t, err)
	rec.ResultID, rec.Envelope.Imported = value.SenderNumber, true
	value.Record = rec
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

// A content digest that a store learns later goes into the record's call as an engine
// teaches it, once and again.
func TestAStoredRecordTakesAContentDigest(t *testing.T) {
	t.Parallel()
	ctx, c, srv := transferTestCache(t)
	res := persistedListTestResult(t, ctx, c, srv, "taught", &transferTestValue{Text: "value"})
	number := uint64(res.cacheSharedResult().id)
	sent, err := ReadSentValues(exportTestBundle(t, ctx, c, res))
	require.NoError(t, err)
	first, err := sent.Record(0, func(TransferOrdinal) uint64 { return number })
	require.NoError(t, err)
	record := first.StoredRecord
	for _, content := range []digest.Digest{testDigest("content-1"), testDigest("content-2"), testDigest("content-2")} {
		require.NoError(t, c.TeachContentDigest(ctx, res, content))
		value := TransferredValue{Ordinal: 1, SenderNumber: number}
		want := sentTestJSON(t, value, exportTestBundle(t, ctx, c, res).Values[0].Record, func(uint64) uint64 { return number })

		var extras []call.ExtraDigest
		record, extras, err = record.WithContentDigest(content)
		require.NoError(t, err)
		require.Contains(t, extras, call.ExtraDigest{Digest: content, Label: call.ExtraDigestLabelContent})
		value.SetStored(number, record)
		got, err := json.Marshal(value)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
		size, err := value.EncodedSize()
		require.NoError(t, err)
		require.EqualValues(t, len(got), size, "the lengths that the record says are of its new JSON")
	}
}

// A bundle that a merge refuses isn't read either, nor is one with calls, which only an
// engine is sent.
func TestReadSentValuesRefusesWhatAMergeRefuses(t *testing.T) {
	t.Parallel()
	engine, whole, below := sentTestBundle(t)
	_, merging, _ := transferTestCache(t)
	// Neither of the two values depends on the other.
	held, other := engineHeldTestBundle(t, engine, whole, below[0]), uint64(below[1].cacheSharedResult().id)
	sent, err := ReadSentValues(held)
	require.NoError(t, err)
	calls := held
	calls.Calls = []TransferredCall{{Value: held.Values[0].Ordinal, Self: "xxh3:1", Recipe: "xxh3:2"}}
	_, err = ReadSentValues(calls)
	require.ErrorContains(t, err, "carries calls")
	for name, edit := range map[string]func(*ValueBundle){
		"another version": func(b *ValueBundle) { b.Version++ },
		"no roots":        func(b *ValueBundle) { b.Roots = nil },
		"a cycle": func(b *ValueBundle) {
			b.Values[0].DependencyIDs = []uint64{uint64(b.Values[0].Ordinal)}
		},
		"a dependency that nothing names": func(b *ValueBundle) {
			for i := range b.Values {
				b.Values[i].DependencyIDs = nil
			}
		},
		"a held row and a record of one recipe": func(b *ValueBundle) {
			i := slices.IndexFunc(b.Values, func(v TransferredValue) bool { return v.Held != "" })
			j := slices.IndexFunc(b.Values, func(v TransferredValue) bool { return v.SenderNumber == other })
			b.Values[i].Held = sent.Identities[j].Recipe
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bundle := held
			bundle.Values = append([]TransferredValue(nil), held.Values...)
			edit(&bundle)
			_, err := ReadSentValues(bundle)
			require.Error(t, err)
			prepared, err := merging.PrepareValueMerge(t.Context(), cloudCacheID, bundle)
			if err == nil {
				// The engine has nothing that the held rows stand for.
				require.NotEmpty(t, prepared.prep.stale)
				prepared.Release()
			}
		})
	}
}

// What an engine says of a held row's parts is checked against the parts of the record that
// the store has.
func TestCheckHeldOutputs(t *testing.T) {
	t.Parallel()
	part := func(name string) PersistedPartAddress { return PersistedPartAddress{Part: PartKey(name)} }
	parts := TransferredRecordParts{
		Complete: []PersistedPartAddress{part("done"), part("metadata")},
		Declared: []TransferredDeclaredPart{{Address: part("fs"), State: "pending", Kind: "directory"}, {Address: part("none"), State: "absent"}},
	}
	chain := func(kind string) TransferredOutput {
		return TransferredOutput{State: "completed", Value: &SnapshotValue{Kind: kind}, Chain: &OfferedChain{}, Owner: &PersistedOfferOwner{}}
	}
	for _, tc := range []struct {
		part   string
		output TransferredOutput
		why    string
	}{
		{part: "done", output: TransferredOutput{State: "completed"}},
		{part: "done", output: TransferredOutput{State: "pending"}},
		{part: "done", output: chain("directory"), why: "offer at final output"},
		{part: "metadata", output: TransferredOutput{State: "metadata"}},
		{part: "metadata", output: TransferredOutput{State: "completed"}, why: "state differs"},
		{part: "fs", output: chain("directory")},
		{part: "fs", output: chain("file"), why: "kind does not match"},
		{part: "none", output: TransferredOutput{State: "absent"}},
		{part: "none", output: TransferredOutput{State: "pending"}, why: "state differs"},
		{part: "other", output: TransferredOutput{State: "pending"}, why: "missing"},
	} {
		tc.output.Address = part(tc.part)
		got := CheckHeldOutputs([]TransferredOutput{tc.output}, parts)
		if tc.why == "" {
			require.Empty(t, got, "%s: %+v", tc.part, tc.output)
		} else {
			require.Contains(t, got, tc.why, "%s: %+v", tc.part, tc.output)
		}
	}
}

// What a store learns of a row is its call, as any other session can match it, and what
// the call read, whichever of the two the row has. A call that made an entry of its own
// is one to keep only if another could be answered by the entry of its content.
func TestReadSentCall(t *testing.T) {
	t.Parallel()
	reads, record := callReadsTestRecord(t, "answer")
	engine, file := foldedTestEngine(t, "a", testDigest("content"))
	own := foldedTestRecipe(t, engine, file)
	returned := foldedTestRow(t, engine, testDigest("another recipe"), foldedTestFileFrame("a"), testDigest("content"), false)
	require.NotEmpty(t, returned.Call)
	returned.Reads = reads
	ran := foldedTestRow(t, engine, own, foldedTestFileFrame("a"), testDigest("content"), true)
	require.True(t, ran.FollowsFromInputs)
	call := &SentCall{Recipe: own, Self: ran.Term.Self, Inputs: ran.Term.Inputs, Field: "file"}
	require.NotEmpty(t, call.Inputs)
	ran.Field = "file"

	with := func(row Observation, change func(*Observation)) Observation {
		change(&row)
		return row
	}
	for name, test := range map[string]struct {
		row  Observation
		call *SentCall
		read *TransferredRead
	}{
		"a call that returned another's value": {row: returned, call: call, read: &record},
		"one that read nothing":                {row: with(returned, func(row *Observation) { row.Reads = "" }), call: call},
		"one whose record is damaged":          {row: with(returned, func(row *Observation) { row.Reads = "x" }), call: call},
		"one that is damaged":                  {row: with(returned, func(row *Observation) { row.Call = "x" })},
		"one that is another's":                {row: with(returned, func(row *Observation) { row.Request = testDigest("other") })},
		"a hidden one":                         {row: with(returned, func(row *Observation) { row.Call = "" }), read: &record},
		"one that made its value":              {row: ran, call: call},
		"one that made it, and may differ":     {row: with(ran, func(row *Observation) { row.FollowsFromInputs = false })},
		"one that made it, and that expires":   {row: with(ran, func(row *Observation) { row.ExpiresAtUnix = time.Now().Add(time.Hour).Unix() })},
		"one that made it with no content":     {row: with(ran, func(row *Observation) { row.ContentDigest = "" })},
		"one that found its value":             {row: with(ran, func(row *Observation) { row.Executed = false })},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sent, read := ReadSentCall(test.row)
			require.Equal(t, test.call, sent)
			require.Equal(t, test.read, read)
		})
	}
}
