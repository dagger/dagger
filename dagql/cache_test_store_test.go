package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// testStore keeps what engines send it and sends it on, as the remote cache's store
// does, for the tests of what an engine sends to one and merges from one. It isn't a
// Cache: it reads and writes with what this package has for such a store
// (cache_value_sent.go), and numbers its entries itself. It decides nothing that the
// tests are about: it keeps the first record of a recipe until that expires, and each
// part and each call that it is given.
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
	stamp         uint64
	identity      SentIdentity
	record        StoredRecord
	parts         TransferredRecordParts
	deps          []uint64
	expiresAtUnix int64
	// offers are the parts that the store has the layers of. They name entries by
	// the store's numbers.
	offers          []PersistedPartOffer
	reads, returned []TransferredRead
	calls           []*SentCall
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
	bundle = ValueBundle{}
	require.NoError(s.t, json.Unmarshal(raw, &bundle))
	sent, err := ReadSentValues(bundle)
	require.NoError(s.t, err)
	outputs := map[TransferOrdinal][]TransferredOutput{}
	for _, output := range sent.Bundle.Outputs {
		outputs[output.Ordinal] = append(outputs[output.Ordinal], output)
	}
	now := time.Now().Unix()
	number := func(ordinal TransferOrdinal) uint64 { return s.numbers[sent.Identities[sent.Place(ordinal)].Recipe] }
	for _, place := range sent.Order {
		row, id := sent.Bundle.Values[place], sent.Identities[place]
		had := s.entries[s.numbers[id.Recipe]]
		if row.Held != "" {
			require.NotNil(s.t, had, "the store has the value of held row %d", row.Ordinal)
			require.Empty(s.t, CheckHeldOutputs(outputs[row.Ordinal], had.parts), "the outputs on held row %d", row.Ordinal)
			continue
		}
		s.join(append([]digest.Digest{id.Recipe}, extraDigestsOf(id)...)...)
		if had != nil && (had.expiresAtUnix == 0 || had.expiresAtUnix > now) {
			continue
		}
		entry := &testStoreEntry{number: 1001 + uint64(len(s.entries)), identity: id, expiresAtUnix: row.ExpiresAtUnix}
		if had != nil {
			entry.number, entry.replacements, entry.offers = had.number, had.replacements+1, had.offers
		}
		s.numbers[id.Recipe], s.entries[entry.number] = entry.number, entry
		record, err := sent.Record(place, number)
		require.NoError(s.t, err)
		entry.record, entry.parts = record.StoredRecord, record.Parts
		for _, dep := range row.DependencyIDs {
			entry.deps = append(entry.deps, number(TransferOrdinal(dep)))
		}
		entry.reads, err = CheckTransferredReads(row.Reads, map[digest.Digest]*ReadPlan{})
		require.NoError(s.t, err)
		s.changed(entry)
	}
	var roots []uint64
	for _, root := range sent.Bundle.Roots {
		roots = append(roots, number(root.Ordinal))
	}
	return roots
}

func extraDigestsOf(id SentIdentity) []digest.Digest {
	var out []digest.Digest
	for _, extra := range id.Extras {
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
func (s *testStore) observe(row Observation) *testStoreEntry {
	s.t.Helper()
	require.Contains(s.t, s.numbers, row.Recipe)
	return s.keep(s.numbers[row.Recipe], row)
}

// keep is observe for a call whose value is kept by another entry than that of its
// recipe, as is a call that made an equal value of its own.
func (s *testStore) keep(number uint64, row Observation) *testStoreEntry {
	s.t.Helper()
	entry := s.entry(number)
	digests := []digest.Digest{entry.identity.Recipe, row.Recipe, row.Request}
	if row.ContentDigest != "" {
		digests = append(digests, row.ContentDigest)
	}
	s.join(digests...)
	sent, read := ReadSentCall(row)
	if sent != nil && sent.Recipe != entry.identity.Recipe {
		entry.calls = append(entry.calls, sent)
	}
	if read != nil {
		entry.returned = append(entry.returned, *read)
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
		for _, dep := range entry.deps {
			deps = append(deps, s.entries[dep].identity.Recipe)
		}
		slices.Sort(deps)
		state[entry.identity.Recipe] = deps
	}
	return state
}

// setPart gives an entry the layers of one of its parts. The part names entries by the
// store's numbers.
func (s *testStore) setPart(number uint64, part PersistedPartOffer) {
	s.t.Helper()
	entry := s.entry(number)
	entry.offers = append(slices.DeleteFunc(entry.offers, func(other PersistedPartOffer) bool {
		return other.Address.Part == part.Address.Part && slices.Equal(other.Address.OutputPath, part.Address.OutputPath)
	}), part)
	s.changed(entry)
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

// built is the bundle of bundleFor before it is encoded: its records are compressed, as
// the store has them.
func (s *testStore) built(held []uint64, roots ...uint64) ValueBundle {
	s.t.Helper()
	b := ValueBundle{Version: ValueBundleVersion, SenderCache: s.id}
	ordinals := map[uint64]TransferOrdinal{}
	var visit func(number uint64)
	visit = func(number uint64) {
		if ordinals[number] != 0 {
			return
		}
		entry := s.entry(number)
		value := TransferredValue{SenderNumber: number, SenderReplacements: entry.replacements, ExpiresAtUnix: entry.expiresAtUnix, ReturnedReads: entry.returned}
		if slices.Contains(held, number) {
			value.Held, value.Record.ResultID = entry.identity.Recipe, number
		} else {
			for _, below := range entry.below() {
				visit(below)
			}
			value.SetStored(number, entry.record)
			value.SenderStamp, value.Parts, value.Reads = entry.stamp, &entry.parts, entry.reads
			for _, dep := range entry.deps {
				value.DependencyIDs = append(value.DependencyIDs, uint64(ordinals[dep]))
			}
			slices.Sort(value.DependencyIDs)
		}
		value.Ordinal = TransferOrdinal(len(b.Values) + 1)
		ordinals[number] = value.Ordinal
		b.Values = append(b.Values, value)
	}
	for _, root := range roots {
		visit(root)
		b.Roots = append(b.Roots, TransferredRoot{Ordinal: ordinals[root], ExpiresAtUnix: s.entry(root).expiresAtUnix})
	}
	lists := map[string]int{}
	for i := range b.Values {
		entry := s.entry(b.Values[i].SenderNumber)
		for _, sent := range entry.calls {
			b.Calls = append(b.Calls, TransferredCall{
				Value: b.Values[i].Ordinal, Inputs: s.inputLists(&b, lists, sent.Inputs),
				Self: sent.Self, Recipe: sent.Recipe, Extras: sent.Extras, Field: sent.Field,
			})
		}
		if b.Values[i].Held != "" {
			continue
		}
		for _, part := range entry.offers {
			part, err := clonePartOffer(part)
			require.NoError(s.t, err)
			require.NoError(s.t, visitPersistedPartOffer(&part, nil, func(ref *PersistedRef) error {
				ordinal, ok := ordinals[ref.ResultID]
				if !ok {
					return fmt.Errorf("part of entry %d names entry %d", entry.number, ref.ResultID)
				}
				ref.ResultID = uint64(ordinal)
				return nil
			}))
			b.Outputs = append(b.Outputs, TransferredOutput{Ordinal: b.Values[i].Ordinal, Address: part.Address, State: "completed", Value: &part.Value, Chain: &part.Chain, Owner: &part.Owner})
		}
	}
	b, err := ShareChainLayers(b)
	require.NoError(s.t, err)
	return b
}

// below are the entries that go with an entry: its dependencies, and those that its
// parts name.
func (entry *testStoreEntry) below() []uint64 {
	below := slices.Clone(entry.deps)
	for _, part := range entry.offers {
		below = append(below, part.Owner.DependencyIDs...)
		for _, service := range part.Value.Services {
			below = append(below, service.ServiceResultID)
		}
	}
	return below
}

// inputLists gives a call's inputs their lists in the bundle: the digest that the call's
// term has, and the others that the store knows the same value by. lists has the places
// of those that the bundle has.
func (s *testStore) inputLists(b *ValueBundle, lists map[string]int, inputs []digest.Digest) []int {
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

// mergeTestRecords is an engine's export of unrelated values, each about the size of a
// module's type definitions.
func mergeTestRecords(t testing.TB, records int) ValueBundle {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	var roots []AnyResult
	for i := range records {
		field := fmt.Sprintf("body-%d", i)
		roots = append(roots, persistedListTestResult(t, ctx, c, srv, field, &transferTestValue{Text: field, Fields: mergeBenchBody(field, 64)}))
	}
	return exportTestBundle(t, ctx, c, roots...)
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
	store.merge(exportTestBundle(t, ctx, c, r))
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
	numbers := store.merge(exportTestBundle(t, ctx, c, roots...))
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
	return exportTestBundle(t, h.ctx, h.a, h.value).Values[0].Reads[0]
}

func testDigest(name string) digest.Digest { return digest.FromString(name) }
