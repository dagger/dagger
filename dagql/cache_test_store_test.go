package dagql

import (
	"context"
	"encoding/json"
	"fmt"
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
// and decides nothing that the tests are about: it keeps the first record of a recipe until
// that expires, and each part and each call that it is given.
type testStore struct {
	t       testing.TB
	id      string
	entries map[uint64]*testStoreEntry
	// numbers has the entry of each recipe.
	numbers map[digest.Digest]uint64
	// same has, of each digest, the digests that are known to be of the same value,
	// itself among them.
	same   map[digest.Digest][]digest.Digest
	writes uint64
}

type testStoreEntry struct {
	number, replacements uint64
	// stamp counts the store's writes at the entry's last change.
	stamp  uint64
	about  protocol.About
	record json.RawMessage
	parts  protocol.RecordParts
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
	// Recipe is the recipe of the entry, and Request that of the call.
	Recipe, Request digest.Digest
	// Call is the call, or nil if the span has none for a store to keep.
	Call *testStoreCall
	// Reads is what the call read, as the span has it (protocol.EncodeCallReads).
	Reads string
	// ExpiresAtUnix is the expiry that the call gave the entry (0: none).
	ExpiresAtUnix int64
}

// testStoreCall is a call that returned the entry of another, as a store keeps it on the
// entry: its recipe, its term and the extra digests of its request.
type testStoreCall struct {
	Recipe, Self digest.Digest
	Inputs       []digest.Digest
	Extras       []call.ExtraDigest
}

// testStoreRowOf is the row of the call of frame on c, which returned the entry of recipe.
func testStoreRowOf(t testing.TB, c *Cache, recipe digest.Digest, frame *ResultCall) testStoreRow {
	t.Helper()
	request, err := frame.deriveRecipeDigest(c)
	require.NoError(t, err)
	self, refs, err := frame.selfDigestAndInputRefs(c)
	require.NoError(t, err)
	kept := &testStoreCall{Recipe: request, Self: self, Extras: frame.ExtraDigests}
	for _, ref := range refs {
		input, err := ref.inputDigest(c)
		require.NoError(t, err)
		kept.Inputs = append(kept.Inputs, input)
	}
	return testStoreRow{Recipe: recipe, Request: request, Call: kept}
}

func newTestStore(t testing.TB) *testStore {
	return &testStore{
		t: t, id: "test-store/1", entries: map[uint64]*testStoreEntry{},
		numbers: map[digest.Digest]uint64{}, same: map[digest.Digest][]digest.Digest{},
	}
}

// merge keeps the values of a bundle that an engine sent, and returns the store's
// numbers of its roots.
func (s *testStore) merge(bundle ValueBundle) []uint64 {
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
		if row.Held != "" {
			had := s.entries[s.numbers[row.Held]]
			require.NotNil(s.t, had, "the store has the value of held row %d", row.Ordinal)
			require.Empty(s.t, protocol.CheckHeldOutputs(outputs[row.Ordinal], had.parts), "the outputs on held row %d", row.Ordinal)
			require.Empty(s.t, row.Record, "held row %d", row.Ordinal)
			require.Nil(s.t, row.About, "held row %d", row.Ordinal)
			require.Nil(s.t, row.Parts, "held row %d", row.Ordinal)
			entries[row.Ordinal] = had.number
			continue
		}
		require.NotNil(s.t, row.About, "row %d", row.Ordinal)
		require.NotNil(s.t, row.Parts, "row %d", row.Ordinal)
		recipe := row.About.Recipe
		s.join(append([]digest.Digest{recipe}, extraDigestsOf(row.About.Extras)...)...)
		had := s.entries[s.numbers[recipe]]
		if had != nil && (had.expiresAtUnix == 0 || had.expiresAtUnix > now) {
			entries[row.Ordinal] = had.number
			continue
		}
		entry := &testStoreEntry{number: 1_000_001 + uint64(len(s.entries))}
		if had != nil {
			entry.number, entry.replacements, entry.offers, entry.more = had.number, had.replacements+1, had.offers, had.more
		}
		entry.about, entry.record, entry.parts = *row.About, row.Record, *row.Parts
		entry.reads, entry.expiresAtUnix = row.Reads, row.ExpiresAtUnix
		s.numbers[recipe], s.entries[entry.number] = entry.number, entry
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

func extraDigestsOf(extras []call.ExtraDigest) []digest.Digest {
	var out []digest.Digest
	for _, extra := range extras {
		out = append(out, extra.Digest)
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
	recipe, err := res.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(s.t, err)
	require.Contains(s.t, s.numbers, recipe)
	return s.numbers[recipe]
}

// observe keeps what the row of an engine's call says of the entry of its recipe: the
// call, if it was another entry's own, what that read, and when the value expires.
func (s *testStore) observe(row testStoreRow) *testStoreEntry {
	s.t.Helper()
	require.Contains(s.t, s.numbers, row.Recipe)
	return s.keep(s.numbers[row.Recipe], row)
}

// keep is observe for a call whose value is kept by another entry than that of its
// recipe, as is a call that made an equal value of its own.
func (s *testStore) keep(number uint64, row testStoreRow) *testStoreEntry {
	s.t.Helper()
	entry := s.entry(number)
	s.join(entry.about.Recipe, row.Recipe, row.Request)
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

// state says what the store has: the dependencies of each entry, all by their recipes.
func (s *testStore) state() map[digest.Digest][]digest.Digest {
	state := map[digest.Digest][]digest.Digest{}
	for _, entry := range s.entries {
		deps := []digest.Digest{}
		for _, dep := range entry.below() {
			deps = append(deps, s.entries[dep].about.Recipe)
		}
		slices.Sort(deps)
		state[entry.about.Recipe] = slices.Compact(deps)
	}
	return state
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
	s.join(entry.about.Recipe, content)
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
	s.numbers[s.entry(gone).about.Recipe] = kept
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
// held row.
func (s *testStore) bundleFor(held []uint64, roots ...uint64) ValueBundle {
	s.t.Helper()
	raw, err := json.Marshal(s.built(held, roots...))
	require.NoError(s.t, err)
	var got ValueBundle
	require.NoError(s.t, json.Unmarshal(raw, &got))
	return got
}

// built is the bundle of bundleFor before it is encoded.
func (s *testStore) built(held []uint64, roots ...uint64) protocol.Bundle[json.RawMessage] {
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
		if slices.Contains(held, number) {
			row.Held = entry.about.Recipe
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
				Self: sent.Self, Recipe: sent.Recipe, Extras: sent.Extras,
			})
		}
		if b.Rows[i].Held != "" {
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
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&captureTestValue{}).Type())}
	res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame.clone())
	})
	require.NoError(t, err)
	return res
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
