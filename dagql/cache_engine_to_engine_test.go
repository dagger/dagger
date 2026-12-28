package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
)

// What engines compute goes to a store, which can't read a record, and from there to an
// engine that has none of it. That engine has what the others had: each call hits, and
// each entry has the same record, run, dependencies and requirements, where one entry
// names another by the same V. So it is however the engine comes to use what it got:
//
//   - a call looks it up,
//   - it is sent on to another store at once, and from there to one more engine,
//   - or the engine saves it and starts again.
//
// Each case goes both ways in which an engine can merge a record: with its payload left for
// its first use, as a bundle from the service has it merged, and with its payload prepared
// as it lands, as it is for a record that comes without its parts. And it goes with steps
// that follow from their inputs, whose Vs are their keys, and with steps that can differ,
// whose Vs name their runs.
//
// A run whose file no store offers is the exception: the engine has its record, but its call
// misses, and the engine doesn't save it.
func TestEngineToEngine(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		send func(t *testing.T, follows bool) *relayed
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
			for _, steps := range []struct {
				name    string
				follows bool
			}{{"follow", true}, {"can differ", false}} {
				t.Run(steps.name, func(t *testing.T) {
					t.Parallel()
					sent := test.send(t, steps.follows)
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
	// file says that the root is of a run that made a file. The store then answers its call
	// only while it offers the file.
	file bool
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
		e := newRelayEngine(t, false)
		var held []uint64
		if len(known) > 0 {
			bundle := store.bundle(known...)
			e.merge(t, store, bundle, deferred)
			for _, row := range bundle.Rows {
				held = append(held, row.Number)
			}
		}
		results := e.merge(t, store, store.bundleFor(held, roots...), deferred)
		if sent.opened != nil {
			sent.opened(t, e)
		}
		return e, results
	}
	// answers reports whether an engine that got the roots from store answers their calls.
	answers := func(store *testStore, roots []uint64) bool {
		return !sent.file || len(store.entry(roots[0]).offers) > 0
	}
	// check makes the calls on e, and checks that they hit, with the rows wanted, or that
	// they miss.
	check := func(t *testing.T, e *relayEngine, want relayRows, hits bool) {
		t.Helper()
		var results []AnyResult
		for _, call := range sent.calls {
			res, hit := e.lookUp(t, "test-session", call)
			require.Equal(t, hits, hit, "%s hits", call.res.cacheSharedResult().loadResultCall().Field)
			results = append(results, res)
		}
		if hits {
			require.Equal(t, want, e.rows(t, results...))
		}
	}
	// An engine doesn't send the parts that it was offered.
	bare := relayRows{}
	for v, row := range sent.want {
		row.Offers = nil
		bare[v] = row
	}

	t.Run("looked up", func(t *testing.T) {
		t.Parallel()
		e, results := merged(t, sent.store, sent.known, sent.roots)
		require.Equal(t, sent.want, e.rows(t, results...))
		check(t, e, sent.want, answers(sent.store, sent.roots))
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
		roots := store.merge(bundle)
		next, sentOn := merged(t, store, nil, roots)
		require.Equal(t, bare, next.rows(t, sentOn...))
		check(t, next, bare, answers(store, roots))
		check(t, e, sent.want, answers(sent.store, sent.roots))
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
		saved := answers(sent.store, sent.roots)
		require.Equal(t, saved, e.holding(t, sent.store.entry(sent.roots[0]).v) != nil)
		check(t, e, sent.want, saved)
	})
}

// relayEngine is an engine's cache, with a database.
type relayEngine struct {
	path string
	// follows says that the steps it computes follow from their inputs.
	follows bool
	ctx     context.Context
	c       *Cache
	srv     *Server
}

func newRelayEngine(t *testing.T, follows bool) *relayEngine {
	t.Helper()
	e := &relayEngine{follows: follows, path: filepath.Join(t.TempDir(), "cache.db")}
	e.open(t)
	return e
}

func (e *relayEngine) open(t *testing.T) {
	t.Helper()
	e.ctx, e.c, e.srv = persistedListTestCache(t, e.path)
	e.srv.InstallObject(NewClass(e.srv, ClassOpts[*transferTestValue]{}))
}

// frame is a call of field on a receiver, if there is one.
func (e *relayEngine) frame(field string, typ Typed, receiver *sharedResult) *ResultCall {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(typ.Type()), FollowsFromInputs: e.follows}
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.id), shared: receiver}
	}
	return frame
}

// relayNoFile are the parts of a value whose step makes no file.
func relayNoFile() []transferTestPart {
	return []transferTestPart{{Part: "snapshot", State: "absent"}}
}

// compute runs a call of field, which returns value. A value that doesn't say what its parts
// are has none: the run made no file.
func (e *relayEngine) compute(t *testing.T, field string, receiver AnyResult, value Typed) AnyResult {
	t.Helper()
	if value, ok := value.(*transferTestValue); ok && value.Parts == nil {
		value.Parts = relayNoFile()
	}
	var on *sharedResult
	if receiver != nil {
		on = receiver.cacheSharedResult()
	}
	frame := e.frame(field, value, on)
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
func (e *relayEngine) merge(t *testing.T, store *testStore, bundle ValueBundle, deferred bool) []AnyResult {
	t.Helper()
	// A row can come before those that it depends on.
	slices.Reverse(bundle.Rows)
	full := map[TransferOrdinal]bool{}
	for i := range bundle.Rows {
		row := &bundle.Rows[i]
		full[row.Ordinal] = row.Held == nil
		if !deferred {
			row.Parts = nil
		}
	}
	reply, err := e.c.MergeValues(e.ctx, cloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	store.checkReply(e.c, bundle, reply)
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
	frame := &ResultCall{Kind: had.Kind, Field: had.Field, Type: had.Type, FollowsFromInputs: had.FollowsFromInputs}
	if had.Receiver != nil {
		on := e.holding(t, call.engine.value(t, had.Receiver.ResultID))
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

// value is the V of the entry of a number.
func (e *relayEngine) value(t *testing.T, number uint64) digest.Digest {
	t.Helper()
	res := entryForTest(e.c, number)
	require.NotNil(t, res, "entry %d", number)
	return heldRowTestV(t, e.c, Result[Typed]{shared: res})
}

// holding is the entry that holds the value of a V.
func (e *relayEngine) holding(t *testing.T, v digest.Digest) *sharedResult {
	t.Helper()
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	for _, res := range e.c.resultsByID {
		if namedValueDigest(res) == v {
			return res
		}
	}
	return nil
}

// relayRows are entries by their Vs.
type relayRows map[digest.Digest]relayRow

// relayRow is an entry, which names no other by a number: its record and its offers have, in
// a number's place, a hash of the V of the entry that it is of.
type relayRow struct {
	Record   string
	Run      *RunName
	Reads    string
	Deps     []digest.Digest
	Expires  int64
	Requires []SessionResourceHandle
	Offers   []string
}

// relayName stands for the number of the entry of a V.
func relayName(v digest.Digest) uint64 { return xxh3.HashString(string(v)) }

// rows are what the engine has of roots and all that is below them, as it would send it.
func (e *relayEngine) rows(t *testing.T, roots ...AnyResult) relayRows {
	t.Helper()
	bundle := e.upload(t, roots...)
	values := map[TransferOrdinal]digest.Digest{}
	for _, row := range bundle.Rows {
		values[row.Ordinal] = e.value(t, row.Number)
	}
	rename := func(ref *PersistedRef) error {
		if ref.RecipeID == nil && ref.ResultID != 0 {
			ref.ResultID = relayName(e.value(t, ref.ResultID))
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
		out := relayRow{Record: relayJSON(t, record), Run: row.Run, Reads: relayJSON(t, row.Reads), Expires: row.ExpiresAtUnix}
		for _, dep := range row.Deps {
			out.Deps = append(out.Deps, values[dep])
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
		rows[values[row.Ordinal]] = out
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

func relayLeaf(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
	a.compute(t, "unsent", nil, String("unsent"))
	return relay(t, a, a.compute(t, "leaf", nil, &transferTestValue{Text: "leaf"}))
}

func relayReferences(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
	receiver := a.compute(t, "receiver", nil, &transferTestValue{Text: "receiver"})
	child := a.compute(t, "child", nil, String("child"))
	root := a.compute(t, "root", receiver, &transferTestValue{Text: "root", Child: rowNumber(child)})
	transferTestDependency(a.c, a.ctx, root, child)
	return relay(t, a, root)
}

// A session without the secret isn't served what depends on it.
func relaySecret(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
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
	require.Equal(t, []SessionResourceHandle{handle}, sent.want[a.value(t, rowNumber(root))].Requires)
	sent.opened = bind
	sent.looked = func(t *testing.T, e *relayEngine) {
		_, hit := e.lookUp(t, "without", sent.calls[0])
		require.False(t, hit, "a session without the secret is served what depends on it")
	}
	return sent
}

// Two engines number their entries alike, so a number means one entry in one engine's
// record and another in the other's.
func relayTwoSenders(t *testing.T, follows bool) *relayed {
	a, b := newRelayEngine(t, follows), newRelayEngine(t, follows)
	aChild, bChild := a.compute(t, "a-child", nil, String("a")), b.compute(t, "b-child", nil, String("b"))
	require.Equal(t, rowNumber(aChild), rowNumber(bChild))
	sent := relay(t, a, a.over(t, "a-root", aChild))
	sent.add(t, b, b.over(t, "b-root", bChild))
	return sent
}

// The store has come to know that two dependencies of a value are one entry.
func relayCoalesced(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
	one, other := a.compute(t, "one", nil, String("same")), a.compute(t, "other", nil, String("same"))
	list := a.compute(t, "list", nil, DynamicResultArrayOutput{Elem: String(""), Values: []AnyResult{one, other}})
	sent := relay(t, a, list)
	sent.store.coalesce(sent.store.numberOf(a.c, other), sent.store.numberOf(a.c, one))

	v, kept, gone := a.value(t, rowNumber(list)), a.value(t, rowNumber(one)), a.value(t, rowNumber(other))
	delete(sent.want, gone)
	row := sent.want[v]
	require.Len(t, row.Deps, 2)
	row.Deps = []digest.Digest{kept}
	row.Record = strings.ReplaceAll(row.Record, strconv.FormatUint(relayName(gone), 10), strconv.FormatUint(relayName(kept), 10))
	sent.want[v] = row
	return sent
}

func relayList(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
	item := a.compute(t, "item", nil, &transferTestValue{Text: "item"})
	child := a.compute(t, "child", nil, String("child"))
	frame := a.frame("list", DynamicResultArrayOutput{Elem: &transferTestValue{}}, nil)
	frame.Nth, frame.Type = 2, frame.Type.Elem
	inline, err := NewObjectResultForCall(&transferTestValue{Text: "inline", Child: rowNumber(child), Parts: relayNoFile()}, a.srv, frame)
	require.NoError(t, err)
	list := a.compute(t, "list", nil, DynamicResultArrayOutput{Elem: &transferTestValue{}, Values: []AnyResult{item, inline}})
	transferTestDependency(a.c, a.ctx, list, child)

	sent := relay(t, a, list)
	record := sent.want[a.value(t, rowNumber(list))].Record
	require.Contains(t, record, `"kind":"`+persistedResultKindRef+`"`)
	require.Contains(t, record, `"objectJSON":{"text":"inline"`)
	require.Len(t, sent.want, 3, "the inline item has no row")
	return sent
}

// relayHeld has an engine export a new root over a new value and a row that the store has
// already, so that of what is below that row nothing goes. The rows that go have other
// ordinals than they were captured with.
func relayHeld(t *testing.T, follows bool, export func(*relayEngine, *KnownRows, AnyResult, ...AnyResult) ValueBundle) *relayed {
	a := newRelayEngine(t, follows)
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

func relayHeldCapture(t *testing.T, follows bool) *relayed {
	return relayHeld(t, follows, func(e *relayEngine, known *KnownRows, output AnyResult, roots ...AnyResult) ValueBundle {
		values := linkTestCapture(t, e.ctx, e.c, known, output, roots...)
		require.Equal(t, 1, values.LeftOutHeld)
		return values.Bundle
	})
}

func relayHeldBundle(t *testing.T, follows bool) *relayed {
	return relayHeld(t, follows, func(e *relayEngine, known *KnownRows, output AnyResult, roots ...AnyResult) ValueBundle {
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
func relayOffered(t *testing.T, follows bool) (sent *relayed, a *relayEngine, root, service AnyResult) {
	a = newRelayEngine(t, follows)
	child := a.compute(t, "child", nil, String("child"))
	root = a.compute(t, "root", nil, &transferTestValue{Text: "root", Child: rowNumber(child), Parts: []transferTestPart{{Part: "snapshot", State: "pending"}}})
	transferTestDependency(a.c, a.ctx, root, child)
	service = a.compute(t, "service", nil, String("service"))
	sent = relay(t, a, root)
	sent.file = !follows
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
		ref.ResultID = relayName(sent.store.entry(ref.ResultID).v)
		return nil
	}))
	v := a.value(t, rowNumber(root))
	row := sent.want[v]
	row.Offers = []string{relayJSON(t, part)}
	sent.want[v] = row
}

// A store can offer a part that it has of another entry of the same content. Only the part
// names what that entry depends on.
func relayBorrowedPart(t *testing.T, follows bool) *relayed {
	sent, a, root, _ := relayOffered(t, follows)
	sent.wantPart(t, a, root)
	return sent
}

// What a part names is a dependency of its entry from when the store has the part, though
// the entry's record refers to nothing of the kind.
func relayPart(t *testing.T, follows bool) *relayed {
	sent, a, root, service := relayOffered(t, follows)
	sent.store.dependOn(sent.roots[0], sent.store.numberOf(a.c, service))
	transferTestDependency(a.c, a.ctx, root, service)
	sent.want = a.rows(t, root)
	sent.wantPart(t, a, root)
	return sent
}

// The dependencies stay when the store has lost the part. A run doesn't answer without it.
func relayLostPart(t *testing.T, follows bool) *relayed {
	sent, a, root, service := relayOffered(t, follows)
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
func relayContents(t *testing.T, follows bool) *relayed {
	a := newRelayEngine(t, follows)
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
	require.Contains(t, sent.want[a.value(t, rowNumber(root))].Record, `"Label":"`+call.ExtraDigestLabelReplacedContent+`"`)
	return sent
}

// Two engines run one step and make different files. What a session of any engine is
// answered then comes of one of the runs: it never reads the text of one beside the file of
// the other, unless it held the entry when a lost file made its step run again. So it is
// while an engine gets the one run and then what stands on the other, once it starts again,
// and for an engine that is sent all that the store has in the end.
func TestTwoRunsOfAStepNeverMix(t *testing.T) {
	t.Parallel()
	files := &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}
	store := newTestStore(t)
	a, b := newRunsTest(t, "a", files), newRunsTest(t, "b", files)
	ofA, ofB := a.read("first"), b.read("first")
	require.Equal(t, "a-1", ofA.run)
	require.Equal(t, "b-1", ofB.run)
	a.upload(store, ofA.results...)
	b.upload(store, ofB.results...)
	require.Equal(t, map[string]int{"source": 1, "step": 2, "copy": 2, "text": 2, "look": 2}, store.fields())

	// Another engine has called the step and a copy of what it makes, and has run neither.
	// The store knows the step's call. It can't know the copy's, which is over what only
	// that engine has, and it is told so.
	c := newRunsTest(t, "c", files)
	early := c.session("early")
	step := c.selectIn(early, c.selectIn(early, nil, "source"), "step")
	copied := c.selectIn(early, step, "copy")
	require.Equal(t, []uint64{store.numberOf(a.c, ofA.step), store.numberOf(b.c, ofB.step)}, store.answers(c.miss(step).Asked()))
	require.True(t, c.miss(copied).Named[0].Unbound)
	require.Empty(t, store.answers(c.miss(copied).Asked()))
	// The store keeps the two as they are, by the name that only that engine has for them.
	c.upload(store, copied)
	require.Equal(t, map[string]int{"source": 1, "step": 3, "copy": 3, "text": 2, "look": 2}, store.fields())
	unrun := []uint64{store.numberOf(c.c, step), store.numberOf(c.c, copied)}
	require.Nil(t, store.entry(unrun[0]).run)

	// It is sent what a made of its file, but for a's look. Its step takes a's run, and the
	// copy is a's too. What it was asked before is answered by the same entries.
	reply := c.merge(store, store.numberOf(a.c, ofA.text))
	run := a.ownRun(ofA.step)
	require.Contains(t, reply.Adopted, Adoption{Number: rowNumber(step), Value: run.Value(), Was: c.ownRun(step).Value(), Run: &run})
	require.Equal(t, heldRowTestV(t, a.c, ofA.copied), heldRowTestV(t, c.c, copied))
	require.Equal(t, c.id(step), c.id(c.selectIn(early, c.selectIn(early, nil, "source"), "step")))
	require.Equal(t, c.id(copied), c.id(c.selectIn(early, step, "copy")))

	// b's look, which read b's file, doesn't answer beside a's.
	c.merge(store, store.numberOf(b.c, ofB.look))
	for _, session := range []string{"early", "fresh"} {
		got := c.read(session)
		require.Equal(t, "a-1", got.run, session)
		require.Equal(t, "c-1 of a-1", got.looked, session)
	}
	c.upload(store, c.read("fresh").results...)
	require.Equal(t, map[string]int{"source": 1, "step": 3, "copy": 3, "text": 2, "look": 3}, store.fields())

	// Once it starts again, it answers with the same values. That can be by another entry of
	// one, as nobody holds the answers of before.
	require.Contains(t, store.whole(), unrun[1])
	before := c.values(c.read("early"))
	c.restart("early", "fresh")
	after := c.read("restarted")
	require.Equal(t, before, c.values(after))
	require.Equal(t, "a-1", after.run)
	require.Zero(t, c.steps.runs.Load())

	// a's file of the step is lost for good, once a session has the texts of a's run. The
	// step's call is made again for the file, and b's run answers it. So that session, which
	// goes on with what it holds, has a mix.
	c.restart("restarted")
	held := c.ask("holder")
	c.lose("a-1")
	store.entry(store.numberOf(a.c, ofA.step)).offers = nil
	holder := c.session("holder")
	require.Equal(t, "b-1", c.file(holder, held.step))
	require.True(t, testRowName(t, holder, c.c, held.step.cacheSharedResult()).Mixed)
	require.True(t, c.c.sessionTainted("holder"))
	again := c.ask("holder")
	require.Equal(t, c.id(held.step), c.id(again.step))
	require.Equal(t, c.id(held.copied), c.id(again.copied))

	// Another session gets one run, whole, and nothing of what is closed leaves the engine.
	fresh := c.read("new")
	require.Equal(t, "b-1", fresh.run)
	require.False(t, c.c.sessionTainted("new"))
	for _, res := range held.results[1:] {
		err := c.c.WithExportedValues(c.ctx, ValueSelection{Roots: []AnyResult{res}, ForStore: true}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
		require.ErrorContains(t, err, "is closed for a mixed run")
	}
	c.upload(store, fresh.results...)

	// A new engine gets all that the store has, with the run whose file is lost and what
	// stands on it. None of that answers, before the engine starts again or after.
	all := store.all()
	require.Subset(t, all, store.whole())
	require.Contains(t, all, store.numberOf(a.c, ofA.step))
	require.NotContains(t, store.whole(), store.numberOf(a.c, ofA.step))
	d := newRunsTest(t, "d", files)
	d.merge(store, all...)
	require.Equal(t, "b-1", d.read("first").run)
	d.restart("first")
	require.Equal(t, "b-1", d.read("second").run)
	require.Zero(t, d.steps.runs.Load())

	// One that gets that step alone runs it.
	alone := newRunsTest(t, "e", files)
	alone.merge(store, unrun...)
	require.Equal(t, "e-1", alone.read("first").run)
}

// runsTestFiles are the files that the engines of a test make, by the names of the snapshots
// that they are of. The store has each that isn't lost.
type runsTestFiles struct {
	mu    sync.Mutex
	names map[digest.Digest]string
	lost  map[string]bool
}

// offer is a part whose one layer has the file.
func (files *runsTestFiles) offer(file string) PersistedPartOffer {
	files.mu.Lock()
	defer files.mu.Unlock()
	blob := testDigest("layer of " + file)
	files.names[blob] = file
	return PersistedPartOffer{
		Address: PersistedPartAddress{Part: "snapshot"},
		Value:   SnapshotValue{Kind: "directory", Path: "/"},
		Chain: OfferedChain{
			Layers: []snapshots.ExportLayer{{Descriptor: ocispecs.Descriptor{
				MediaType: ocispecs.MediaTypeImageLayerGzip, Digest: blob, Size: 1,
				Annotations: map[string]string{"containerd.io/uncompressed": testDigest(file).String()},
			}}},
			Addresses: map[digest.Digest]BlobAddress{blob: {URL: "https://blobs.example/" + blob.Encoded()}},
		},
	}
}

// runsTestManager imports the files of the store.
type runsTestManager struct {
	partTestManager
	files *runsTestFiles
}

func (m *runsTestManager) ImportChain(_ context.Context, chain *snapshots.ExportChain) (snapshots.ImmutableRef, error) {
	m.files.mu.Lock()
	defer m.files.mu.Unlock()
	blob := chain.Layers[0].Descriptor.Digest
	file, ok := m.files.names[blob]
	if !ok || m.files.lost[file] {
		return nil, &snapshots.ChainContentError{Layer: blob, Stage: "download", Err: fmt.Errorf("the store has no %q", file)}
	}
	return &partTestRef{id: file, manager: &m.partTestManager}, nil
}

// runsTest is an engine with the steps of TestTwoRunsOfAStepNeverMix. Each says in what it
// makes which run it is of:
//
//   - source, the same everywhere, which step is called on,
//   - step, which can differ and is lazy: its file is named after the engine and the run,
//   - copy, which follows from step's file and is lazy: it names its own file after that,
//   - text, which follows from copy's file: its record has the name, and no file,
//   - look, which can differ, and is as text is, but over step, and with its own run.
type runsTest struct {
	*adoptTest
	name, path string
	files      *runsTestFiles
}

func newRunsTest(t *testing.T, name string, files *runsTestFiles) *runsTest {
	t.Helper()
	e := &runsTest{name: name, path: filepath.Join(t.TempDir(), name+".db"), files: files}
	e.start(t)
	return e
}

func (e *runsTest) start(t *testing.T) {
	t.Helper()
	e.adoptTest = newAdoptTest(t, e.path)
	require.Equal(t, CachePersistenceResetNone, e.c.PersistenceResetReason())
	e.c.snapshotManager = &runsTestManager{files: e.files}
	e.steps.name = e.name
	srv, steps := e.srv, e.steps

	lazy := func(ctx context.Context, name string, makes func(context.Context) (string, error)) (ObjectResult[*adoptTestValue], error) {
		value := &adoptTestValue{partTestValue: partTestValue{Name: adoptTestBare + name, Parts: map[string]partTestState{"snapshot": {}}}, steps: steps, makes: makes}
		return NewObjectResultForCurrentCall(ctx, srv, value)
	}
	text := func(ctx context.Context, text string) (ObjectResult[*adoptTestValue], error) {
		return NewObjectResultForCurrentCall(ctx, srv, &adoptTestValue{partTestValue: partTestValue{Name: text}, steps: steps})
	}
	Fields[cacheTestQuery]{
		NodeFunc("source", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return text(ctx, "source")
		}).IsPersistable().FollowsFromInputs(),
	}.Install(srv)
	Fields[*adoptTestValue]{
		NodeFunc("step", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return lazy(ctx, "step", func(context.Context) (string, error) { return steps.next(), nil })
		}).IsPersistable(),
		NodeFunc("copy", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return lazy(ctx, "copy", func(ctx context.Context) (string, error) {
				file, err := runsTestFile(ctx, self)
				return "copy of " + file, err
			})
		}).IsPersistable().FollowsFromInputs(),
		NodeFunc("text", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			file, err := runsTestFile(ctx, self)
			if err != nil {
				return ObjectResult[*adoptTestValue]{}, err
			}
			return text(ctx, file)
		}).IsPersistable().FollowsFromInputs(),
		NodeFunc("look", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			file, err := runsTestFile(ctx, self)
			if err != nil {
				return ObjectResult[*adoptTestValue]{}, err
			}
			return text(ctx, steps.next()+" of "+file)
		}).IsPersistable(),
	}.Install(srv)
}

// runsTestFile is the file of a value, once it has it.
func runsTestFile(ctx context.Context, res AnyResult) (string, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Evaluate(ctx, res); err != nil {
		return "", err
	}
	for _, link := range partTestAppliedLinks(res) {
		if link.Role == "snapshot" {
			return link.RefKey, nil
		}
	}
	return "", fmt.Errorf("entry %d has no file", rowNumber(res))
}

func (e *runsTest) file(ctx context.Context, res AnyResult) string {
	e.t.Helper()
	file, err := runsTestFile(ctx, res)
	require.NoError(e.t, err)
	return file
}

// runsTestRead is what a session was answered.
type runsTestRead struct {
	// run names the run that all of it is of, and looked is what look read of that.
	run, looked              string
	step, copied, text, look AnyResult
	results                  []AnyResult
}

// ask makes every call in a session. The texts come with the records, so it reads no file
// where another engine made them.
func (e *runsTest) ask(session string) runsTestRead {
	e.t.Helper()
	ctx := e.session(session)
	source := e.selectIn(ctx, nil, "source")
	got := runsTestRead{step: e.selectIn(ctx, source, "step")}
	got.copied = e.selectIn(ctx, got.step, "copy")
	got.text = e.selectIn(ctx, got.copied, "text")
	got.look = e.selectIn(ctx, got.step, "look")
	got.results = []AnyResult{source, got.step, got.copied, got.text, got.look}
	return got
}

// read asks for everything in a session, reads the files after it, and checks that all of it
// is of one run of the step.
func (e *runsTest) read(session string) runsTestRead {
	e.t.Helper()
	ctx, got := e.session(session), e.ask(session)
	name := func(res AnyResult) string {
		value, ok := UnwrapAs[*adoptTestValue](res)
		require.True(e.t, ok)
		return value.Name
	}
	got.run, got.looked = e.file(ctx, got.step), name(got.look)
	require.Equal(e.t, "copy of "+got.run, name(got.text), "%s, session %s: the text of the copy", e.name, session)
	require.Equal(e.t, "copy of "+got.run, e.file(ctx, got.copied), "%s, session %s: the file of the copy", e.name, session)
	_, of, _ := strings.Cut(got.looked, " of ")
	require.Equal(e.t, got.run, of, "%s, session %s: what the second step read", e.name, session)
	return got
}

// values are the Vs of what a session was answered.
func (e *runsTest) values(got runsTestRead) (values []digest.Digest) {
	e.t.Helper()
	for _, res := range got.results {
		values = append(values, heldRowTestV(e.t, e.c, res))
	}
	return values
}

// miss is the miss of a call that the engine has made.
func (e *runsTest) miss(res AnyResult) RemoteMiss {
	e.t.Helper()
	frame, err := res.ResultCall()
	require.NoError(e.t, err)
	return namedMiss(e.t, e.c, frame)
}

// ownRun is the run that the engine's own step of an entry makes.
func (e *runsTest) ownRun(res AnyResult) RunName { return landingTestRunOf(e.adoptTest, res) }

// upload sends a store results and the files that they have.
func (e *runsTest) upload(store *testStore, results ...AnyResult) {
	e.t.Helper()
	from := CacheID(e.c.ReportedIdentity().ID)
	bundle := uploadTestBundle(e.t, e.ctx, e.c, results...)
	store.mergeFrom(from, bundle)
	for _, row := range bundle.Rows {
		res := Result[Typed]{shared: entryForTest(e.c, row.Number)}
		for _, link := range partTestAppliedLinks(res) {
			store.setPart(store.numberOf(e.c, res), e.files.offer(link.RefKey))
		}
	}
}

// merge sends the engine what a store has for roots.
func (e *runsTest) merge(store *testStore, roots ...uint64) MergeReply {
	e.t.Helper()
	bundle := store.bundle(roots...)
	reply, err := e.c.MergeValues(e.ctx, CloudCacheID, bundle)
	require.NoError(e.t, err)
	require.True(e.t, reply.Committed, "%v", reply.StaleWhy)
	store.checkReply(e.c, bundle, reply)
	return reply
}

// restart ends the engine's sessions and starts it again.
func (e *runsTest) restart(sessions ...string) {
	e.t.Helper()
	for _, session := range sessions {
		require.NoError(e.t, e.c.ReleaseSession(e.ctx, session))
	}
	require.NoError(e.t, e.c.Close(context.Background()))
	e.start(e.t)
}

// lose takes a file from the store and from the engine.
func (e *runsTest) lose(file string) {
	e.t.Helper()
	e.files.mu.Lock()
	e.files.lost[file] = true
	e.files.mu.Unlock()
	e.c.egraphMu.RLock()
	entries := slices.Collect(maps.Values(e.c.resultsByID))
	e.c.egraphMu.RUnlock()
	for _, entry := range entries {
		if res := (Result[Typed]{shared: entry}); partTestHasLink(res, file) {
			e.adoptTest.lose(res)
		}
	}
}
