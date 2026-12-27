package dagql

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"

	"github.com/dagger/dagger/dagql/call"
)

// What engines compute goes to a store, which can't read a record, and from there to an
// engine that has none of it. That engine has what the others had: each call hits, and
// each entry has the same record, dependencies and requirements, where one entry names
// another by the same recipe. So it is however the engine comes to use what it got:
//
//   - a call looks it up,
//   - it is sent on to another store at once, and from there to one more engine,
//   - or the engine saves it and starts again.
//
// Each case goes both ways in which an engine can merge a record: with its payload left for
// its first use, as a bundle from the service has it merged, and with its payload prepared
// as it lands, as it is for a record that comes without its parts.
func TestEngineToEngine(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		send func(*testing.T) *relayed
	}{
		{"a value without dependencies", relayLeaf},
		{"references in the call and the payload", relayReferences},
		{"a session secret", relaySecret},
		{"two engines with the same numbers", relayTwoSenders},
		{"two dependencies that are one entry", relayCoalesced},
		{"a list of a result and an object", relayList},
		{"rows left out below a held row", relayHeldCapture},
		{"rows left out of a built bundle", relayHeldBundle},
		{"a part of another entry", relayBorrowedPart},
		{"a part with a dependency of its own", relayPart},
		{"a lost part with dependencies of its own", relayLostPart},
		{"content digests learned late", relayContents},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			sent := test.send(t)
			for _, way := range []struct {
				name     string
				deferred bool
			}{{"first use", true}, {"prepared", false}} {
				t.Run(way.name, func(t *testing.T) {
					t.Parallel()
					sent.receive(t, way.deferred)
				})
			}
		})
	}
}

// relayed is what engines sent a store.
type relayed struct {
	store *testStore
	roots []uint64
	// calls are the calls of the roots, each on the engine that made it.
	calls []relayedCall
	// want has the entries that a receiving engine is to have.
	want relayRows
	// opened, if set, gets a receiving engine ready for the calls.
	opened func(*testing.T, *relayEngine)
	// looked, if set, checks more of an engine that looked the calls up.
	looked func(*testing.T, *relayEngine)
	// known, if set, are roots that a receiving engine gets first. The bundle after it
	// has held rows for them and what is below them.
	known []uint64
}

type relayedCall struct {
	engine *relayEngine
	res    AnyResult
}

// receive has engines get what the store has, and use it in each way.
func (sent *relayed) receive(t *testing.T, deferred bool) {
	merged := func(t *testing.T, store *testStore, known, roots []uint64) (*relayEngine, []AnyResult) {
		e := newRelayEngine(t)
		var held []uint64
		if len(known) > 0 {
			bundle := store.bundle(known...)
			e.merge(t, bundle, deferred)
			for _, row := range bundle.Rows {
				held = append(held, row.Number)
			}
		}
		results := e.merge(t, store.bundleFor(held, roots...), deferred)
		if sent.opened != nil {
			sent.opened(t, e)
		}
		return e, results
	}
	lookUp := func(t *testing.T, e *relayEngine) (results []AnyResult) {
		for _, call := range sent.calls {
			res, hit := e.lookUp(t, "test-session", call)
			require.True(t, hit, "%s hits", call.res.cacheSharedResult().loadResultCall().Field)
			results = append(results, res)
		}
		return results
	}
	// An engine doesn't send the parts that it was offered.
	bare := relayRows{}
	for recipe, row := range sent.want {
		row.Offers = nil
		bare[recipe] = row
	}

	t.Run("looked up", func(t *testing.T) {
		t.Parallel()
		e, _ := merged(t, sent.store, sent.known, sent.roots)
		require.Equal(t, sent.want, e.rows(t, lookUp(t, e)...))
		if sent.looked != nil {
			sent.looked(t, e)
		}
	})
	t.Run("sent on", func(t *testing.T) {
		t.Parallel()
		e, results := merged(t, sent.store, sent.known, sent.roots)
		bundle := e.upload(t, results...)
		for _, row := range bundle.Rows {
			require.True(t, row.About.Imported, "row %d is of an engine before this one", row.Ordinal)
		}
		store := newTestStore(t)
		next, _ := merged(t, store, nil, store.merge(bundle))
		require.Equal(t, bare, next.rows(t, lookUp(t, next)...))
		require.Equal(t, sent.want, e.rows(t, lookUp(t, e)...))
	})
	t.Run("saved", func(t *testing.T) {
		t.Parallel()
		e, _ := merged(t, sent.store, sent.known, sent.roots)
		require.NoError(t, e.c.Close(e.ctx))
		e.open(t)
		require.Equal(t, CachePersistenceResetNone, e.c.PersistenceResetReason())
		if sent.opened != nil {
			sent.opened(t, e)
		}
		require.Equal(t, sent.want, e.rows(t, lookUp(t, e)...))
	})
}

// relayEngine is an engine's cache, with a database.
type relayEngine struct {
	path string
	ctx  context.Context
	c    *Cache
	srv  *Server
}

func newRelayEngine(t *testing.T) *relayEngine {
	t.Helper()
	e := &relayEngine{path: filepath.Join(t.TempDir(), "cache.db")}
	e.open(t)
	return e
}

func (e *relayEngine) open(t *testing.T) {
	t.Helper()
	e.ctx, e.c, e.srv = persistedListTestCache(t, e.path)
	e.srv.InstallObject(NewClass(e.srv, ClassOpts[*transferTestValue]{}))
}

// relayFrame is a call of field on a receiver, if there is one.
func relayFrame(field string, typ Typed, receiver *sharedResult) *ResultCall {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(typ.Type())}
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.id), shared: receiver}
	}
	return frame
}

// compute runs a call of field, which returns value.
func (e *relayEngine) compute(t *testing.T, field string, receiver AnyResult, value Typed) AnyResult {
	t.Helper()
	var on *sharedResult
	if receiver != nil {
		on = receiver.cacheSharedResult()
	}
	frame := relayFrame(field, value, on)
	res, err := e.c.GetOrInitCall(e.ctx, "test-session", e.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame)
	})
	require.NoError(t, err)
	return res
}

// over computes a value that names another result, which it depends on.
func (e *relayEngine) over(t *testing.T, field string, child AnyResult) AnyResult {
	t.Helper()
	res := e.compute(t, field, nil, &transferTestValue{Text: field, Child: rowNumber(child)})
	transferTestDependency(e.c, e.ctx, res, child)
	return res
}

// upload is what the engine sends a store of roots.
func (e *relayEngine) upload(t *testing.T, roots ...AnyResult) ValueBundle {
	t.Helper()
	return uploadTestBundle(t, e.ctx, e.c, roots...)
}

// merge merges what a store sends, and returns the roots.
func (e *relayEngine) merge(t *testing.T, bundle ValueBundle, deferred bool) []AnyResult {
	t.Helper()
	// A row can come before those that it depends on.
	slices.Reverse(bundle.Rows)
	full := map[TransferOrdinal]bool{}
	for i := range bundle.Rows {
		row := &bundle.Rows[i]
		full[row.Ordinal] = row.Held == ""
		if !deferred {
			row.Parts = nil
		}
	}
	reply, err := e.c.MergeValues(e.ctx, cloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	for _, value := range reply.Values {
		if full[value.Ordinal] {
			require.Equal(t, deferred, entryForTest(e.c, value.Number).holdsUnpreparedPayload(), "row %d is left for its first use", value.Ordinal)
		}
	}
	var results []AnyResult
	for _, root := range reply.Roots {
		res, release, err := e.c.HoldEntry(e.ctx, root.Number)
		require.NoError(t, err)
		t.Cleanup(func() { _ = release(context.WithoutCancel(e.ctx)) })
		results = append(results, res)
	}
	return results
}

// lookUp makes another engine's call in a session, and says whether it hit.
func (e *relayEngine) lookUp(t *testing.T, session string, call relayedCall) (AnyResult, bool) {
	t.Helper()
	had := call.res.cacheSharedResult().loadResultCall()
	frame := &ResultCall{Kind: had.Kind, Field: had.Field, Type: had.Type}
	if had.Receiver != nil {
		recipe := call.engine.recipe(t, had.Receiver.ResultID)
		e.c.egraphMu.RLock()
		on := e.c.currentEntryForRecipeLocked(recipe)
		e.c.egraphMu.RUnlock()
		require.NotNil(t, on, "the receiver of %s", had.Field)
		frame.Receiver = &ResultCallRef{ResultID: uint64(on.id), shared: on}
	}
	ran := false
	res, err := e.c.GetOrInitCall(currentEntryTestSession(e.ctx, e.c, session), session, e.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		ran = true
		return NewResultForCall(&transferTestValue{Text: "ran " + had.Field}, frame)
	})
	require.NoError(t, err)
	return res, !ran
}

func (e *relayEngine) recipe(t *testing.T, number uint64) digest.Digest {
	t.Helper()
	res := entryForTest(e.c, number)
	require.NotNil(t, res, "entry %d", number)
	recipe, err := res.loadResultCall().deriveRecipeDigest(e.c)
	require.NoError(t, err)
	return recipe
}

// relayRows are entries by their recipes.
type relayRows map[digest.Digest]relayRow

// relayRow is an entry, which names no other by a number: its record and its offers have, in
// a number's place, a hash of the recipe of the entry that it is of.
type relayRow struct {
	Record   string
	Reads    string
	Deps     []digest.Digest
	Expires  int64
	Requires []SessionResourceHandle
	Offers   []string
}

// relayName stands for the number of the entry of a recipe.
func relayName(recipe digest.Digest) uint64 { return xxh3.HashString(string(recipe)) }

// rows are what the engine has of roots and all that is below them, as it would send it.
func (e *relayEngine) rows(t *testing.T, roots ...AnyResult) relayRows {
	t.Helper()
	bundle := e.upload(t, roots...)
	recipes := map[TransferOrdinal]digest.Digest{}
	for _, row := range bundle.Rows {
		recipes[row.Ordinal] = e.recipe(t, row.Number)
	}
	rename := func(ref *PersistedRef) error {
		if ref.RecipeID == nil && ref.ResultID != 0 {
			ref.ResultID = relayName(e.recipe(t, ref.ResultID))
		}
		return nil
	}
	rows := relayRows{}
	for _, row := range bundle.Rows {
		record, err := VisitEncodedReferences(row.Record, rename)
		require.NoError(t, err)
		// An engine that got a record says so, and one that has used a call can have
		// worked out more of it.
		record.Envelope.Imported = false
		require.NoError(t, walkTransferCalls(record.Call, func(frame *ResultCall) error { frame.ContentPreferred = nil; return nil }, nil))
		out := relayRow{Record: relayJSON(t, record), Reads: relayJSON(t, row.Reads), Expires: row.ExpiresAtUnix}
		for _, dep := range row.Deps {
			out.Deps = append(out.Deps, recipes[dep])
		}
		slices.Sort(out.Deps)
		res := entryForTest(e.c, row.Number)
		var offers []PersistedPartOffer
		e.c.egraphMu.RLock()
		if res.requiredSessionResources != nil {
			out.Requires = slices.Collect(res.requiredSessionResources.Items())
		}
		for _, offer := range res.testPartOffers() {
			offers = append(offers, offer.record())
		}
		e.c.egraphMu.RUnlock()
		offers, err = clonePartOffers(offers)
		require.NoError(t, err)
		for i := range offers {
			require.NoError(t, visitPersistedPartOffer(&offers[i], nil, rename))
			compactOfferOwners(offers[i : i+1])
			out.Offers = append(out.Offers, relayJSON(t, offers[i]))
		}
		slices.Sort(out.Offers)
		rows[recipes[row.Ordinal]] = out
	}
	return rows
}

func relayJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

// relay has an engine send a new store its results.
func relay(t *testing.T, e *relayEngine, results ...AnyResult) *relayed {
	t.Helper()
	sent := &relayed{store: newTestStore(t), want: relayRows{}}
	sent.add(t, e, results...)
	return sent
}

func (sent *relayed) add(t *testing.T, e *relayEngine, results ...AnyResult) {
	t.Helper()
	sent.roots = append(sent.roots, sent.store.merge(e.upload(t, results...))...)
	for _, res := range results {
		sent.calls = append(sent.calls, relayedCall{e, res})
	}
	maps.Copy(sent.want, e.rows(t, results...))
}

func relayLeaf(t *testing.T) *relayed {
	a := newRelayEngine(t)
	a.compute(t, "unsent", nil, String("unsent"))
	return relay(t, a, a.compute(t, "leaf", nil, &transferTestValue{Text: "leaf"}))
}

func relayReferences(t *testing.T) *relayed {
	a := newRelayEngine(t)
	receiver := a.compute(t, "receiver", nil, &transferTestValue{Text: "receiver"})
	child := a.compute(t, "child", nil, String("child"))
	root := a.compute(t, "root", receiver, &transferTestValue{Text: "root", Child: rowNumber(child)})
	transferTestDependency(a.c, a.ctx, root, child)
	return relay(t, a, root)
}

// A session without the secret isn't served what depends on it.
func relaySecret(t *testing.T) *relayed {
	a := newRelayEngine(t)
	handle := cacheTestVolatileSessionResourceHandle("relayed")
	bind := func(t *testing.T, e *relayEngine) {
		require.NoError(t, e.c.BindSessionResource(e.ctx, "test-session", "dagql-test-client", handle, "secret"))
	}
	bind(t, a)
	leaf, err := cacheTestSessionResourceLeaf(a.ctx, handle)
	require.NoError(t, err)
	secret, err := a.c.AttachResult(a.ctx, "test-session", a.srv, leaf)
	require.NoError(t, err)
	root := a.compute(t, "root", nil, &transferTestValue{Text: "root", Child: rowNumber(secret)})
	require.NoError(t, a.c.AddExplicitDependency(a.ctx, root, secret, "test"))

	sent := relay(t, a, root)
	require.Equal(t, []SessionResourceHandle{handle}, sent.want[a.recipe(t, rowNumber(root))].Requires)
	sent.opened = bind
	sent.looked = func(t *testing.T, e *relayEngine) {
		_, hit := e.lookUp(t, "without", sent.calls[0])
		require.False(t, hit, "a session without the secret is served what depends on it")
	}
	return sent
}

// Two engines number their entries alike, so a number means one entry in one engine's
// record and another in the other's.
func relayTwoSenders(t *testing.T) *relayed {
	a, b := newRelayEngine(t), newRelayEngine(t)
	aChild, bChild := a.compute(t, "a-child", nil, String("a")), b.compute(t, "b-child", nil, String("b"))
	require.Equal(t, rowNumber(aChild), rowNumber(bChild))
	sent := relay(t, a, a.over(t, "a-root", aChild))
	sent.add(t, b, b.over(t, "b-root", bChild))
	return sent
}

// The store has come to know that two dependencies of a value are one entry.
func relayCoalesced(t *testing.T) *relayed {
	a := newRelayEngine(t)
	one, other := a.compute(t, "one", nil, String("same")), a.compute(t, "other", nil, String("same"))
	list := a.compute(t, "list", nil, DynamicResultArrayOutput{Elem: String(""), Values: []AnyResult{one, other}})
	sent := relay(t, a, list)
	sent.store.coalesce(sent.store.numberOf(a.c, other), sent.store.numberOf(a.c, one))

	recipe, kept, gone := a.recipe(t, rowNumber(list)), a.recipe(t, rowNumber(one)), a.recipe(t, rowNumber(other))
	delete(sent.want, gone)
	row := sent.want[recipe]
	require.Len(t, row.Deps, 2)
	row.Deps = []digest.Digest{kept}
	row.Record = strings.ReplaceAll(row.Record, strconv.FormatUint(relayName(gone), 10), strconv.FormatUint(relayName(kept), 10))
	sent.want[recipe] = row
	return sent
}

func relayList(t *testing.T) *relayed {
	a := newRelayEngine(t)
	item := a.compute(t, "item", nil, &transferTestValue{Text: "item"})
	child := a.compute(t, "child", nil, String("child"))
	frame := relayFrame("list", DynamicResultArrayOutput{Elem: &transferTestValue{}}, nil)
	frame.Nth, frame.Type = 2, frame.Type.Elem
	inline, err := NewObjectResultForCall(&transferTestValue{Text: "inline", Child: rowNumber(child)}, a.srv, frame)
	require.NoError(t, err)
	list := a.compute(t, "list", nil, DynamicResultArrayOutput{Elem: &transferTestValue{}, Values: []AnyResult{item, inline}})
	transferTestDependency(a.c, a.ctx, list, child)

	sent := relay(t, a, list)
	record := sent.want[a.recipe(t, rowNumber(list))].Record
	require.Contains(t, record, `"kind":"`+persistedResultKindRef+`"`)
	require.Contains(t, record, `"objectJSON":{"text":"inline"`)
	require.Len(t, sent.want, 3, "the inline item has no row")
	return sent
}

// relayHeld has an engine export a new root over a new value and a row that the store has
// already, so that of what is below that row nothing goes. The rows that go have other
// ordinals than they were captured with.
func relayHeld(t *testing.T, export func(*relayEngine, *KnownRows, AnyResult, ...AnyResult) ValueBundle) *relayed {
	a := newRelayEngine(t)
	low := a.compute(t, "low", nil, String("low"))
	had := a.over(t, "had", low)
	child := a.compute(t, "child", nil, String("child"))
	known := NewKnownRows()
	sent := &relayed{store: newTestStore(t)}
	for _, root := range []AnyResult{had, child} {
		bundle, rows, _ := recordsOnlyCapture(t, a.ctx, a.c, known, root)
		known.Merged(rows)
		sent.known = append(sent.known, sent.store.merge(bundle)...)
	}
	value := a.over(t, "value", child)
	root := a.compute(t, "root", value, &transferTestValue{Text: "root", Child: rowNumber(had)})
	transferTestDependency(a.c, a.ctx, root, had)

	bundle := export(a, known, value, root)
	held, full := heldNumbers(bundle)
	require.Equal(t, map[uint64]bool{rowNumber(had): true, rowNumber(child): true}, held)
	require.Equal(t, map[uint64]bool{rowNumber(value): true, rowNumber(root): true}, full)
	sent.roots = sent.store.merge(bundle)
	sent.calls = []relayedCall{{a, root}}
	sent.want = a.rows(t, root)
	require.Len(t, sent.want, 5)
	return sent
}

func relayHeldCapture(t *testing.T) *relayed {
	return relayHeld(t, func(e *relayEngine, known *KnownRows, output AnyResult, roots ...AnyResult) ValueBundle {
		values := linkTestCapture(t, e.ctx, e.c, known, output, roots...)
		require.Equal(t, 1, values.LeftOutHeld)
		return values.Bundle
	})
}

func relayHeldBundle(t *testing.T) *relayed {
	return relayHeld(t, func(e *relayEngine, known *KnownRows, output AnyResult, roots ...AnyResult) ValueBundle {
		e.c.testKeepEveryKnownRow = true
		defer func() { e.c.testKeepEveryKnownRow = false }()
		values := linkTestCapture(t, e.ctx, e.c, known, output, roots...)
		require.Zero(t, values.LeftOutHeld)
		leftOut, keptEveryRow := KeepNeededBundleRows(&values.Bundle, values.Chains)
		require.Equal(t, 1, leftOut)
		require.Empty(t, keptEveryRow)
		return values.Bundle
	})
}

// relayOffered has the store have a part of a root, with a service that it binds twice. The
// root's record doesn't refer to the service.
func relayOffered(t *testing.T) (sent *relayed, a *relayEngine, root, service AnyResult) {
	a = newRelayEngine(t)
	root = a.over(t, "root", a.compute(t, "child", nil, String("child")))
	service = a.compute(t, "service", nil, String("service"))
	sent = relay(t, a, root)
	sent.store.merge(a.upload(t, service))
	number := sent.store.numberOf(a.c, service)
	part := storeTestPart(1)
	part.Value.Platform = &ocispecs.Platform{OS: "linux", Architecture: "arm64", OSFeatures: []string{"a"}, Variant: "v8"}
	part.Value.Services = []TransferredServiceBinding{{ServiceResultID: number, Hostname: "db", Aliases: []string{"db1", "db2"}}, {ServiceResultID: number, Hostname: "cache"}}
	part.Owner.DependencyIDs = []uint64{number}
	sent.store.setPart(sent.roots[0], part)
	return sent, a, root, service
}

// wantPart has the receiving engines have the part that the store has of a root.
func (sent *relayed) wantPart(t *testing.T, a *relayEngine, root AnyResult) {
	t.Helper()
	part, err := persistedPartOfferOf(sent.store.entry(sent.roots[0]).offers[0])
	require.NoError(t, err)
	part, err = clonePartOffer(part)
	require.NoError(t, err)
	require.NoError(t, visitPersistedPartOffer(&part, nil, func(ref *PersistedRef) error {
		ref.ResultID = relayName(sent.store.entry(ref.ResultID).about.Recipe)
		return nil
	}))
	recipe := a.recipe(t, rowNumber(root))
	row := sent.want[recipe]
	row.Offers = []string{relayJSON(t, part)}
	sent.want[recipe] = row
}

// A store can offer a part that it has of another entry of the same content. Only the part
// names what that entry depends on.
func relayBorrowedPart(t *testing.T) *relayed {
	sent, a, root, _ := relayOffered(t)
	sent.wantPart(t, a, root)
	return sent
}

// What a part names is a dependency of its entry from when the store has the part, though
// the entry's record refers to nothing of the kind.
func relayPart(t *testing.T) *relayed {
	sent, a, root, service := relayOffered(t)
	sent.store.dependOn(sent.roots[0], sent.store.numberOf(a.c, service))
	transferTestDependency(a.c, a.ctx, root, service)
	sent.want = a.rows(t, root)
	sent.wantPart(t, a, root)
	return sent
}

// The dependencies stay when the store has lost the part.
func relayLostPart(t *testing.T) *relayed {
	sent, a, root, service := relayOffered(t)
	other := a.compute(t, "other", nil, String("other"))
	sent.store.merge(a.upload(t, other))
	for _, dep := range []AnyResult{service, other} {
		sent.store.dependOn(sent.roots[0], sent.store.numberOf(a.c, dep))
		transferTestDependency(a.c, a.ctx, root, dep)
	}
	sent.store.entry(sent.roots[0]).offers = nil
	sent.want = a.rows(t, root)
	return sent
}

// An engine can find a value's content digest once it has sent the value. The store learns
// it from a span, and the next one too. The digest before stays with the value, as it does
// on the engine that found them.
func relayContents(t *testing.T) *relayed {
	a := newRelayEngine(t)
	child := a.compute(t, "child", nil, &transferTestValue{Text: "child"})
	root := a.compute(t, "root", child, &transferTestValue{Text: "root", Child: rowNumber(child)})
	require.NoError(t, a.c.TeachContentDigest(a.ctx, child, testDigest("content 0")))
	sent := relay(t, a, root)
	for _, res := range []AnyResult{child, root} {
		for _, content := range []string{"content 1", "content 2"} {
			require.NoError(t, a.c.TeachContentDigest(a.ctx, res, testDigest(content+res.cacheSharedResult().loadResultCall().Field)))
			sent.store.teach(sent.store.numberOf(a.c, res), testDigest(content+res.cacheSharedResult().loadResultCall().Field))
		}
	}
	sent.want = a.rows(t, root)
	require.Contains(t, sent.want[a.recipe(t, rowNumber(root))].Record, `"Label":"`+call.ExtraDigestLabelReplacedContent+`"`)
	return sent
}
