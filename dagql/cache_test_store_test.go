package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// testStore keeps what engines send it and sends it on, as the remote cache service does,
// for the tests of what an engine sends to it and merges from it. It has the JSON of
// bundles, and to it a record is bytes: what it knows of a value is what the value's row
// says beside the record (protocol.Row). It numbers its entries itself, unlike any engine,
// and decides nothing that the tests are about: it has one entry for each V, keeps the first
// record of one until that expires, and has each part and each call that it is given. The
// record of an entry that hasn't run makes way for one of the entry's run.
type testStore struct {
	t       testing.TB
	id      string
	entries map[uint64]*testStoreEntry
	// numbers has the entry of each V.
	numbers map[digest.Digest]uint64
	// same has, of each digest, the digests that are known to be of the same value,
	// itself among them.
	same   map[digest.Digest][]digest.Digest
	writes uint64
}

type testStoreEntry struct {
	number, replacements uint64
	// v is the V of the entry, which for one that hasn't run is what the engine that sent
	// it calls it.
	v digest.Digest
	// stamp counts the store's writes at the entry's last change.
	stamp  uint64
	about  protocol.About
	record json.RawMessage
	parts  protocol.RecordParts
	// run names the run that made the value, if the record does.
	run *RunName
	// wrote is the first Wrote that the store was sent of the entry.
	wrote digest.Digest
	// deps are the record's dependencies, and more are those that the entry has besides:
	// what its parts name.
	deps []testStoreDep
	more []uint64
	// contents are the content digests that the store has learned since it has the record,
	// and completed says that the record's pending operation has completed since.
	contents      []digest.Digest
	completed     bool
	expiresAtUnix int64
	// offers are the parts that the store has the layers of. They name entries by
	// the store's numbers.
	offers          []protocol.PartOffer
	reads, returned []protocol.Read
	calls           []testStoreCall
}

// testStoreDep is a dependency of a record: the entry, and the number that the record has
// for it, which is that of the engine that sent the record.
type testStoreDep struct{ entry, sender uint64 }

// testStoreRow is what a store learns from the span of an engine's call that returned an
// entry.
type testStoreRow struct {
	// Value is the V of the entry.
	Value digest.Digest
	// Call is the call, or nil if the span has none for a store to keep.
	Call *testStoreCall
	// Reads is what the call read, as the span has it (protocol.EncodeCallReads).
	Reads string
	// ExpiresAtUnix is the expiry that the call gave the entry (0: none).
	ExpiresAtUnix int64
}

// testStoreCall is a call that returned the entry of another, as a store keeps it on the
// entry: its K, its term and the extra digests of its request.
type testStoreCall struct {
	Key, Self digest.Digest
	Inputs    []digest.Digest
	Extras    []call.ExtraDigest
}

// testStoreCallOf is the call of frame on c.
func testStoreCallOf(t testing.TB, c *Cache, frame *ResultCall) *testStoreCall {
	t.Helper()
	key, err := c.callKey(frame)
	require.NoError(t, err)
	self, refs, err := frame.selfDigestAndInputRefs(c)
	require.NoError(t, err)
	kept := &testStoreCall{Key: key, Self: self, Extras: frame.ExtraDigests}
	for _, ref := range refs {
		input, err := ref.inputValue(c)
		require.NoError(t, err)
		kept.Inputs = append(kept.Inputs, input)
	}
	return kept
}

// testStoreRowOf is the row of the call of frame on c, which returned res.
func testStoreRowOf(t testing.TB, c *Cache, res AnyResult, frame *ResultCall) testStoreRow {
	t.Helper()
	return testStoreRow{Value: heldRowTestV(t, c, res), Call: testStoreCallOf(t, c, frame)}
}

func newTestStore(t testing.TB) *testStore {
	return &testStore{
		t: t, id: "test-store/1", entries: map[uint64]*testStoreEntry{},
		numbers: map[digest.Digest]uint64{}, same: map[digest.Digest][]digest.Digest{},
	}
}

// merge keeps the values of a bundle that an engine sent, all of which have run, and
// returns the store's numbers of its roots.
func (s *testStore) merge(bundle ValueBundle) []uint64 {
	s.t.Helper()
	return s.mergeFrom("", bundle)
}

// rowValue is the V of a row that an engine whose cache is from sent.
func (s *testStore) rowValue(from CacheID, row protocol.Row[json.RawMessage]) digest.Digest {
	s.t.Helper()
	switch {
	case row.Held != nil:
		return row.Held.V
	case row.Run != nil:
		require.False(s.t, row.About.FollowsFromInputs, "row %d follows from its inputs, and names a run", row.Ordinal)
		return row.Run.Value()
	case row.About.FollowsFromInputs:
		return cmp.Or(row.About.Key, row.About.Recipe)
	}
	require.NotEmpty(s.t, from, "row %d hasn't run, and is known by the engine that sent it", row.Ordinal)
	return RunName{Cache: from, Number: row.Number, Replacements: row.Replacements}.Value()
}

// mergeFrom is merge for the engine whose cache is from, some of whose values may not have
// run.
func (s *testStore) mergeFrom(from CacheID, bundle ValueBundle) []uint64 {
	s.t.Helper()
	// As it goes over the network.
	raw, err := json.Marshal(bundle)
	require.NoError(s.t, err)
	var sent protocol.Bundle[json.RawMessage]
	require.NoError(s.t, json.Unmarshal(raw, &sent))

	outputs := map[protocol.Ordinal][]protocol.Output{}
	for _, output := range sent.Outputs {
		outputs[output.Ordinal] = append(outputs[output.Ordinal], output)
	}
	now := time.Now().Unix()
	entries, senders, kept := map[protocol.Ordinal]uint64{}, map[protocol.Ordinal]uint64{}, map[protocol.Ordinal]*testStoreEntry{}
	for _, row := range sent.Rows {
		senders[row.Ordinal] = row.Number
		require.Empty(s.t, row.DepNumbers, "row %d has numbers that only the store gives", row.Ordinal)
		if row.Held != nil {
			require.Zero(s.t, row.Held.Number, "an engine names held row %d by its own V", row.Ordinal)
			had := s.entries[s.numbers[row.Held.V]]
			require.NotNil(s.t, had, "the store has the value of held row %d", row.Ordinal)
			require.Empty(s.t, protocol.CheckHeldOutputs(outputs[row.Ordinal], had.parts), "the outputs on held row %d", row.Ordinal)
			require.Empty(s.t, row.Record, "held row %d", row.Ordinal)
			require.Nil(s.t, row.About, "held row %d", row.Ordinal)
			require.Nil(s.t, row.Parts, "held row %d", row.Ordinal)
			require.Nil(s.t, row.Run, "held row %d", row.Ordinal)
			s.takeWrote(had, row.Wrote)
			entries[row.Ordinal] = had.number
			continue
		}
		require.NotNil(s.t, row.About, "row %d", row.Ordinal)
		require.NotNil(s.t, row.Parts, "row %d", row.Ordinal)
		v := s.rowValue(from, row)
		s.join(append([]digest.Digest{v}, equalDigestsOf(row.About.Extras)...)...)
		had := s.entries[s.numbers[v]]
		live := had != nil && (had.expiresAtUnix == 0 || had.expiresAtUnix > now)
		ran := had != nil && had.run == nil && row.Run != nil
		if live && !ran {
			s.takeWrote(had, row.Wrote)
			entries[row.Ordinal] = had.number
			continue
		}
		entry := &testStoreEntry{number: 1_000_001 + uint64(len(s.entries))}
		if had != nil {
			entry.number, entry.replacements, entry.offers, entry.more = had.number, had.replacements, had.offers, had.more
			if !live {
				entry.replacements++
			}
			entry.calls, entry.returned = had.calls, had.returned
		}
		entry.v, entry.run, entry.wrote = v, row.Run, row.Wrote
		entry.about, entry.record, entry.parts = *row.About, row.Record, *row.Parts
		entry.reads, entry.expiresAtUnix = row.Reads, row.ExpiresAtUnix
		s.numbers[v], s.entries[entry.number] = entry.number, entry
		entries[row.Ordinal], kept[row.Ordinal] = entry.number, entry
		s.changed(entry)
	}
	// A row can come before those that it depends on.
	for _, row := range sent.Rows {
		if entry := kept[row.Ordinal]; entry != nil {
			for _, dep := range row.Deps {
				entry.deps = append(entry.deps, testStoreDep{entry: entries[dep], sender: senders[dep]})
			}
		}
	}
	var roots []uint64
	for _, root := range sent.Roots {
		roots = append(roots, entries[root.Ordinal])
	}
	return roots
}

// equalDigestsOf are the digests that name the value of an entry with the extras, and
// not those that only find it.
// takeWrote keeps what the store is first sent of what an entry's step wrote.
func (s *testStore) takeWrote(entry *testStoreEntry, wrote digest.Digest) {
	if entry.wrote == "" && wrote != "" {
		entry.wrote = wrote
		s.changed(entry)
	}
}

func equalDigestsOf(extras []call.ExtraDigest) []digest.Digest {
	var out []digest.Digest
	for _, extra := range extras {
		if !protocol.FindsOnly(extras, extra.Digest) {
			out = append(out, extra.Digest)
		}
	}
	return out
}

// join puts digests of one value together.
func (s *testStore) join(digests ...digest.Digest) {
	var all []digest.Digest
	for _, dig := range digests {
		all = append(append(all, dig), s.same[dig]...)
	}
	slices.Sort(all)
	all = slices.Compact(all)
	for _, dig := range all {
		s.same[dig] = all
	}
}

func (s *testStore) changed(entry *testStoreEntry) {
	s.writes++
	entry.stamp = s.writes
}

// entry returns the entry of a number.
func (s *testStore) entry(number uint64) *testStoreEntry {
	s.t.Helper()
	require.Contains(s.t, s.entries, number)
	return s.entries[number]
}

// numberOf returns the number of the entry of res, which is c's.
func (s *testStore) numberOf(c *Cache, res AnyResult) uint64 {
	s.t.Helper()
	v := heldRowTestV(s.t, c, res)
	require.Contains(s.t, s.numbers, v)
	return s.numbers[v]
}

// observe keeps what the row of an engine's call says of the entry of its V: the
// call, if it was another entry's own, what that read, and when the value expires.
func (s *testStore) observe(row testStoreRow) *testStoreEntry {
	s.t.Helper()
	require.Contains(s.t, s.numbers, row.Value)
	return s.keep(s.numbers[row.Value], row)
}

// keep is observe for a call whose value is kept by another entry than that of its
// V, as is a call that made an equal value of its own. The call finds the entry, and its
// K names no value: nothing says whether the call can give another each time it runs.
func (s *testStore) keep(number uint64, row testStoreRow) *testStoreEntry {
	s.t.Helper()
	entry := s.entry(number)
	s.join(entry.v, row.Value)
	if row.Call != nil {
		entry.calls = append(entry.calls, *row.Call)
	}
	if row.Reads != "" {
		read, err := protocol.DecodeCallReads(row.Reads)
		require.NoError(s.t, err)
		entry.returned = append(entry.returned, read)
	}
	entry.expiresAtUnix = mergeSharedResultExpiryUnix(entry.expiresAtUnix, row.ExpiresAtUnix)
	s.changed(entry)
	return entry
}

// state says what the store has: the dependencies of each entry, all by their Vs.
func (s *testStore) state() map[digest.Digest][]digest.Digest {
	state := map[digest.Digest][]digest.Digest{}
	for _, entry := range s.entries {
		deps := []digest.Digest{}
		for _, dep := range entry.below() {
			deps = append(deps, s.entries[dep].v)
		}
		slices.Sort(deps)
		state[entry.v] = slices.Compact(deps)
	}
	return state
}

// fields counts the entries by the fields of their calls.
func (s *testStore) fields() map[string]int {
	counts := map[string]int{}
	for _, entry := range s.entries {
		counts[entry.about.Field]++
	}
	return counts
}

// answers are the entries that a call of a K is answered with, the oldest first.
func (s *testStore) answers(key digest.Digest) []uint64 {
	var found []uint64
	for number, entry := range s.entries {
		if cmp.Or(entry.about.Key, entry.about.Recipe) == key {
			found = append(found, number)
		}
	}
	slices.Sort(found)
	return found
}

// all are the store's entries.
func (s *testStore) all() []uint64 { return slices.Sorted(maps.Keys(s.entries)) }

// whole are the entries that can go to any engine: those whose files the store has, or
// that are still to be made, and that stand on no others.
func (s *testStore) whole() []uint64 {
	var is func(number uint64) bool
	is = func(number uint64) bool {
		entry := s.entries[number]
		unmade := entry.run == nil && entry.about.HoldsNoValue
		for _, part := range entry.parts.Declared {
			if !unmade && part.State == "pending" && !slices.ContainsFunc(entry.offers, func(offer protocol.PartOffer) bool { return offer.Address.Part == part.Address.Part }) {
				return false
			}
		}
		return !slices.ContainsFunc(entry.below(), func(below uint64) bool { return !is(below) })
	}
	return slices.DeleteFunc(s.all(), func(number uint64) bool { return !is(number) })
}

// setPart gives an entry the layers of one of its parts. The part names entries by the
// store's numbers.
func (s *testStore) setPart(number uint64, part PersistedPartOffer) {
	s.t.Helper()
	entry := s.entry(number)
	entry.offers = append(slices.DeleteFunc(entry.offers, func(other protocol.PartOffer) bool {
		return other.Address.Part == part.Address.Part && slices.Equal(other.Address.OutputPath, part.Address.OutputPath)
	}), WirePartOffer(part))
	s.changed(entry)
}

// dependOn has an entry depend on another, as one does that a part of it names.
func (s *testStore) dependOn(number, dep uint64) {
	entry := s.entry(number)
	entry.more = append(entry.more, dep)
	s.changed(entry)
}

// teach has the store learn that content is the content digest of an entry's value.
func (s *testStore) teach(number uint64, content digest.Digest) {
	entry := s.entry(number)
	entry.contents = append(entry.contents, content)
	s.join(entry.v, content)
	s.changed(entry)
}

// complete has the store learn that the pending operation of an entry's record has completed.
func (s *testStore) complete(number uint64) {
	entry := s.entry(number)
	entry.completed = true
	s.changed(entry)
}

// coalesce has the store keep one entry for the values of two, which it has found to be the
// same.
func (s *testStore) coalesce(gone, kept uint64) {
	s.numbers[s.entry(gone).v] = kept
	delete(s.entries, gone)
	for _, entry := range s.entries {
		for i := range entry.deps {
			if entry.deps[i].entry == gone {
				entry.deps[i].entry = kept
				s.changed(entry)
			}
		}
	}
}

// bundle returns the bundle of roots, as an engine receives it.
func (s *testStore) bundle(roots ...uint64) ValueBundle {
	s.t.Helper()
	return s.bundleFor(nil, roots...)
}

// bundleFor is bundle for an engine that has the entries held, each of which goes as a
// held row that names it by its V.
func (s *testStore) bundleFor(held []uint64, roots ...uint64) ValueBundle {
	s.t.Helper()
	return s.bundleOver(s.byValue(held), roots...)
}

func (s *testStore) byValue(held []uint64) map[uint64]HeldRow {
	as := make(map[uint64]HeldRow, len(held))
	for _, number := range held {
		as[number] = HeldRow{V: s.entry(number).v}
	}
	return as
}

// bundleOver is bundleFor with what each held row names its entry by.
func (s *testStore) bundleOver(held map[uint64]HeldRow, roots ...uint64) ValueBundle {
	s.t.Helper()
	raw, err := json.Marshal(s.built(held, roots...))
	require.NoError(s.t, err)
	var got ValueBundle
	require.NoError(s.t, json.Unmarshal(raw, &got))
	return got
}

// checkReply checks what the engine of c replies to a bundle: it names what each row landed
// on where that isn't the row's value, and a store takes an entry that the reply says nothing
// of to hold the V of its row (protocol.MergedValue).
func (s *testStore) checkReply(c *Cache, bundle ValueBundle, reply MergeReply) {
	s.t.Helper()
	rows := map[TransferOrdinal]TransferredValue{}
	for _, row := range bundle.Rows {
		rows[row.Ordinal] = row
	}
	for _, value := range reply.Values {
		row := rows[value.Ordinal]
		held := heldRowTestV(s.t, c, Result[Typed]{shared: entryForTest(c, value.Number)})
		switch {
		case !value.Other:
			require.False(s.t, value.Name.Unbound, "entry %d has no value, and the reply doesn't say so", value.Number)
			require.Equal(s.t, s.entry(row.Number).v, held, "entry %d has the value of row %d", value.Number, row.Ordinal)
		case !value.Name.Unbound:
			require.Equal(s.t, held, value.V, "entry %d has another value than row %d", value.Number, row.Ordinal)
		}
	}
}

// built is the bundle of bundleOver before it is encoded.
func (s *testStore) built(held map[uint64]HeldRow, roots ...uint64) protocol.Bundle[json.RawMessage] {
	s.t.Helper()
	b := protocol.Bundle[json.RawMessage]{Store: s.id}
	ordinals := map[uint64]protocol.Ordinal{}
	var visit func(number uint64)
	visit = func(number uint64) {
		if ordinals[number] != 0 {
			return
		}
		entry := s.entry(number)
		row := protocol.Row[json.RawMessage]{Number: number, Replacements: entry.replacements, ExpiresAtUnix: entry.expiresAtUnix, ReturnedReads: entry.returned}
		if as, ok := held[number]; ok {
			row.Held = &as
		} else {
			for _, below := range entry.below() {
				visit(below)
			}
			for _, offer := range entry.offers {
				for _, named := range offer.Owner.DependencyIDs {
					visit(named)
				}
			}
			row.Stamp, row.Record, row.Contents, row.Parts, row.Reads = entry.stamp, entry.record, entry.contents, &entry.parts, entry.reads
			row.Run, row.Wrote = entry.run, entry.wrote
			row.Completed = entry.completed
			for _, dep := range entry.deps {
				row.Deps, row.DepNumbers = append(row.Deps, ordinals[dep.entry]), append(row.DepNumbers, dep.sender)
			}
			for _, dep := range entry.more {
				// The record has no number for what it doesn't refer to.
				if !slices.Contains(row.Deps, ordinals[dep]) {
					row.Deps, row.DepNumbers = append(row.Deps, ordinals[dep]), append(row.DepNumbers, 0)
				}
			}
		}
		row.Ordinal = protocol.Ordinal(len(b.Rows) + 1)
		ordinals[number] = row.Ordinal
		b.Rows = append(b.Rows, row)
	}
	for _, root := range roots {
		visit(root)
		b.Roots = append(b.Roots, protocol.Root{Ordinal: ordinals[root], ExpiresAtUnix: s.entry(root).expiresAtUnix})
	}
	lists := map[string]int{}
	for i := range b.Rows {
		entry := s.entry(b.Rows[i].Number)
		for _, sent := range entry.calls {
			b.Calls = append(b.Calls, protocol.Call{
				Value: b.Rows[i].Ordinal, Inputs: s.inputLists(&b, lists, sent.Inputs),
				Self: sent.Self, Key: sent.Key, Extras: sent.Extras,
			})
		}
		if b.Rows[i].Held != nil {
			continue
		}
		for _, offer := range entry.offers {
			ordinalsOf := func(numbers []uint64) (of []uint64) {
				for _, number := range numbers {
					require.Contains(s.t, ordinals, number, "a part of entry %d names entry %d", entry.number, number)
					of = append(of, uint64(ordinals[number]))
				}
				return of
			}
			value, chain := offer.Value, offer.Chain
			value.Services = ordinalsOf(value.Services)
			b.Outputs = append(b.Outputs, protocol.Output{
				Ordinal: b.Rows[i].Ordinal, Address: offer.Address, State: "completed", Value: &value, Chain: &chain,
				Owner: &protocol.PersistedOfferOwner{DependencyIDs: ordinalsOf(offer.Owner.DependencyIDs)},
			})
		}
	}
	b, err := protocol.ShareChainLayers(b)
	require.NoError(s.t, err)
	return b
}

// below are an entry's dependencies.
func (entry *testStoreEntry) below() []uint64 {
	below := slices.Clone(entry.more)
	for _, dep := range entry.deps {
		below = append(below, dep.entry)
	}
	return below
}

// inputLists gives a call's inputs their lists in the bundle: the digest that the call's
// term has, and the others that the store knows the same value by. lists has the places
// of those that the bundle has.
func (s *testStore) inputLists(b *protocol.Bundle[json.RawMessage], lists map[string]int, inputs []digest.Digest) []int {
	var places []int
	for _, input := range inputs {
		list := []string{input.String()}
		for _, other := range s.same[input] {
			if other != input {
				list = append(list, other.String())
			}
		}
		key := fmt.Sprint(list)
		if lists[key] == 0 {
			b.InputDigests = append(b.InputDigests, list)
			lists[key] = len(b.InputDigests)
		}
		places = append(places, lists[key])
	}
	return places
}

// bareTestCache is an engine's cache with no database, and the context of a call to it.
func bareTestCache(t testing.TB) (context.Context, *Cache) {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	return ctx, c
}

// captureTestPublish runs a call of field in session on c, whose result is value.
func captureTestPublish(t *testing.T, ctx context.Context, c *Cache, session, field string, value *captureTestValue) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&captureTestValue{}).Type()), FollowsFromInputs: true}
	res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame.clone())
	})
	require.NoError(t, err)
	return res
}

// heldRowTestV is the V of res's entry, by which an engine names a held row of it.
func heldRowTestV(t testing.TB, c *Cache, res AnyResult) digest.Digest {
	t.Helper()
	shared := res.cacheSharedResult()
	v, err := c.entryValue(shared, shared.loadResultCall())
	require.NoError(t, err)
	return v
}

// entryForTest returns c's entry of a number, or nil.
func entryForTest(c *Cache, number uint64) *sharedResult {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return c.resultsByID[sharedResultID(number)]
}

// storeTestPair is a store that has an engine's root, whose value is text, and the
// result that the root depends on, and the store's numbers of the two.
func storeTestPair(t testing.TB, text string) (store *testStore, root, dep uint64) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	r := persistedListTestResult(t, ctx, c, srv, "bundle-root", &transferTestValue{Text: text})
	p := persistedListTestResult(t, ctx, c, srv, "bundle-dep", &transferTestValue{Text: "dep"})
	transferTestDependency(c, ctx, r, p)
	store = newTestStore(t)
	store.merge(uploadTestBundle(t, ctx, c, r))
	return store, store.numberOf(c, r), store.numberOf(c, p)
}

// The shape of storeTestPool.
const (
	storeTestPoolRoots = 8
	storeTestPoolOwn   = 3
	storeTestPoolChain = 32
)

// storeTestPool is a store that has the results of an engine that a check's bundle has:
// storeTestPoolRoots roots, each over storeTestPoolOwn results of its own, which all
// stand on one chain of storeTestPoolChain results. A result's value names the one that
// it is over. The store has the layers of the roots and of every fourth of the chain.
// It returns the store's numbers of the roots.
func storeTestPool(t testing.TB) (*testStore, []uint64) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	var stored []AnyResult
	publish := func(field string, child AnyResult, store bool) AnyResult {
		value := &transferTestValue{Text: field, Fields: mergeBenchBody(field, 4)}
		if child != nil {
			value.Child = uint64(child.cacheSharedResult().id)
		}
		res := persistedListTestResult(t, ctx, c, srv, field, value)
		if child != nil {
			transferTestDependency(c, ctx, res, child)
		}
		if store {
			stored = append(stored, res)
		}
		return res
	}
	var top AnyResult
	for i := range storeTestPoolChain {
		top = publish(fmt.Sprintf("chain-%d", i), top, i%4 == 0)
	}
	var roots []AnyResult
	for i := range storeTestPoolRoots {
		prev := top
		for j := range storeTestPoolOwn {
			prev = publish(fmt.Sprintf("own-%d-%d", i, j), prev, false)
		}
		roots = append(roots, publish(fmt.Sprintf("root-%d", i), prev, true))
	}
	store := newTestStore(t)
	numbers := store.merge(uploadTestBundle(t, ctx, c, roots...))
	for i, res := range stored {
		store.setPart(store.numberOf(c, res), storeTestPart(uint64(i)))
	}
	return store, numbers
}

// storeTestPartLayers are the layers of storeTestPart's chain.
const storeTestPartLayers = 8

// storeTestPart is a part whose layers are seed's own, as an engine offers a
// container's root filesystem.
func storeTestPart(seed uint64) PersistedPartOffer {
	created := time.Unix(1_760_000_000, 0).UTC()
	part := PersistedPartOffer{
		Address: PersistedPartAddress{Part: "snapshot"},
		Value:   SnapshotValue{Kind: "directory", Path: "/"},
		Chain:   OfferedChain{Addresses: map[digest.Digest]BlobAddress{}, RenewalKey: fmt.Sprintf("renewal-%d", seed)},
	}
	for i := range storeTestPartLayers {
		blob := digest.FromString(fmt.Sprintf("stored-layer-%d-%d", seed, i))
		part.Chain.Layers = append(part.Chain.Layers, snapshots.ExportLayer{
			Descriptor: ocispecs.Descriptor{
				MediaType: ocispecs.MediaTypeImageLayerGzip,
				Digest:    blob,
				Size:      int64(1+i) << 20,
				Annotations: map[string]string{
					"containerd.io/uncompressed":        digest.FromString(fmt.Sprintf("uncompressed-%d-%d", seed, i)).String(),
					"buildkit/createdat":                created.Format(time.RFC3339Nano),
					"containerd.io/distribution.source": "registry.example/library/base",
				},
			},
			Description: fmt.Sprintf("layer %d of a container's root filesystem", i),
			CreatedAt:   &created,
		})
		part.Chain.Addresses[blob] = BlobAddress{URL: "https://blobs.example/sha256/" + blob.Encoded() + "?signature=0123456789abcdef", ExpiresAtUnix: created.Add(time.Hour).Unix()}
	}
	return part
}

// sentReadTest is what an engine sends of a call that read one file and answered name.
func sentReadTest(t *testing.T, name string) TransferredRead {
	t.Helper()
	h := newReadTransferTest(t)
	h.index(true, name)
	return exportTestBundle(t, h.ctx, h.a, h.value).Rows[0].Reads[0]
}

func testDigest(name string) digest.Digest { return digest.FromString(name) }
