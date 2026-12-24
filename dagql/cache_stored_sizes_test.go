package dagql

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// storedSizesTestMeasure measures a bundle's roots as the service does: the
// values up to each root's ordinal, beyond those before it, each encoded.
func storedSizesTestMeasure(t *testing.T, bundle ValueBundle) []StoredSize {
	t.Helper()
	var sizes []StoredSize
	counted := 0
	for _, root := range bundle.Roots {
		var size StoredSize
		for ; counted < int(root.Ordinal); counted++ {
			data, err := json.Marshal(bundle.Values[counted])
			require.NoError(t, err)
			size.Records++
			size.Bytes += int64(len(data))
		}
		sizes = append(sizes, size)
	}
	return sizes
}

// storedSizesTestClose requires got to have want's records, and bytes within
// a few bytes a record of want's: a bundle numbers references by ordinal,
// StoredSizes by entry number.
func storedSizesTestClose(t *testing.T, want, got []StoredSize) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Records, got[i].Records, "root %d records", i)
		require.InDelta(t, want[i].Bytes, got[i].Bytes, float64(8*want[i].Records), "root %d bytes", i)
	}
}

// StoredSizes measures what a stored bundle of the roots carries, root by
// root, without building it: P alone, then what R adds beyond it; the same
// roots in one bundle; and nothing for a root it lacks or one already
// measured.
func TestStoredSizesMeasureWhatTheBundleCarries(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloud(t, "root")

	built, err := cloud.StoredBundle(ctx, []uint64{p, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	got, err := cloud.StoredSizes(ctx, []uint64{p, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, built.Bundle), got)
	require.Equal(t, 1, got[0].Records)
	require.Equal(t, 1, got[1].Records)

	built, err = cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	got, err = cloud.StoredSizes(ctx, []uint64{r, 12345, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	want := storedSizesTestMeasure(t, built.Bundle)
	storedSizesTestClose(t, append(want, StoredSize{}, StoredSize{}), got)
	require.Equal(t, 2, got[0].Records)

	entry := storedBundleTestEntry(cloud, r)
	cloud.egraphMu.RLock()
	size := storedTestSize(entry)
	cloud.egraphMu.RUnlock()
	require.NotNil(t, size, "the record's size is kept with it")
}

// With a recipient that holds P, R's closure is R and P's held row, as the
// bundle StoredBundle builds with the same HeldBy.
func TestStoredSizesPriceHeldEntriesAsHeldRows(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloud(t, "root")
	heldTestHold(t, ctx, cloud, "cache-b", 7, p, 0)
	held := &HeldBy{Cache: "cache-b"}

	built, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Equal(t, []uint64{p}, built.Held)
	got, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), held)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, built.Bundle), got)

	full, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, full[0].Records, got[0].Records)
	require.Less(t, got[0].Bytes, full[0].Bytes, "a held row costs less than P's record")
}

// A stored part that names another entry adds a dependency to its entry
// without replacing the record: the entry's size is measured again.
func TestStoredSizesMeasureAgainAfterAPartAddsADependency(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloudIn(t, "root", true)
	_, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)

	source, _ := mergeTestSource(t, "sizes-owner", "owner")
	reply, err := cloud.MergeValues(ctx, "cache-b", source)
	require.NoError(t, err)
	q := reply.Imported()[0].ResultID
	part := testLiveOffer()
	part.Owner.DependencyIDs = []uint64{q}
	stored, _, err := cloud.SetStoredPart(ctx, r, part, 0)
	require.NoError(t, err)
	require.True(t, stored)

	built, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	got, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, built.Bundle), got)
	require.Equal(t, 3, got[0].Records, "R, P and the part's owner")

	entry := storedBundleTestEntry(cloud, r)
	cloud.egraphMu.RLock()
	kept, ok := storedValueMeasuredLocked(entry)
	miss := storedSizeMissLocked(entry)
	cloud.egraphMu.RUnlock()
	require.True(t, ok, "R's size is kept for its current state")
	cloud.egraphMu.RLock()
	if entry.stored != nil {
		entry.stored.size.Store(nil)
	} else {
		entry.storedTransfer.Load().size.Store(nil)
	}
	cloud.egraphMu.RUnlock()
	fresh, err := cloud.measureStoredValue(miss)
	require.NoError(t, err)
	// A size is measured without the change stamp, whose encoding a read adds.
	require.Equal(t, fresh.size.bytes+senderStampBytes(miss.changedAt), kept, "the kept size is R's with its new dependency")
}

// StoredSizes normalizes and encodes an unmeasured value with the graph lock
// free: a measure never holds egraphMu, and each first measurement counts. A
// measure proves the lock free the way a writer finds it: a write lock taken
// within ten seconds. The cache's own background work may hold the lock for
// a moment, which a bare TryLock would take for the measure's. The Cloud's
// body worker is stopped: a body installed while a measure is in flight
// drops that measure (publishStoredSizes), and the second call would measure
// again.
func TestStoredSizesMeasureOutsideTheLock(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloudIn(t, "root", true)
	var free, held int
	cloud.testStoredSizeMeasure = func() {
		locked := make(chan struct{})
		go func() {
			// Taking the write lock is the check: it is empty on purpose.
			cloud.egraphMu.Lock()
			cloud.egraphMu.Unlock() //nolint:staticcheck // SA2001: the lock taken is the check
			close(locked)
		}()
		select {
		case <-locked:
			free++
		case <-time.After(10 * time.Second):
			held++
		}
	}
	before := cloud.StoredSizeEncodes()
	got, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, 2, got[0].Records)
	require.Equal(t, 2, free, "R and P are measured with the lock free")
	require.Zero(t, held)
	require.Equal(t, before+2, cloud.StoredSizeEncodes())

	again, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, got, again)
	require.Equal(t, 2, free, "measured sizes are kept")
	require.Equal(t, before+2, cloud.StoredSizeEncodes())
}

// MeasuredStoredSizes never measures: a root whose closure has an unmeasured
// value is answered unmeasured, with nothing normalized or encoded, and
// later roots are measured as if it weren't there.
func TestMeasuredStoredSizesNeverMeasure(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloudIn(t, "root", true)
	before := cloud.StoredSizeEncodes()
	got, err := cloud.MeasuredStoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, []StoredSize{{Unmeasured: true}}, got)
	require.Equal(t, before, cloud.StoredSizeEncodes(), "nothing encoded")
	require.Nil(t, storedBundleTestEntry(cloud, r).storedTransfer.Load(), "nothing normalized")

	alone, err := cloud.StoredSizes(ctx, []uint64{p}, time.Now().Unix(), nil)
	require.NoError(t, err)
	encodes := cloud.StoredSizeEncodes()
	got, err = cloud.MeasuredStoredSizes(ctx, []uint64{r, p}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, []StoredSize{{Unmeasured: true}, alone[0]}, got, "P is measured beyond the measured roots before it")
	require.Equal(t, encodes, cloud.StoredSizeEncodes())

	measured, err := cloud.StoredSizes(ctx, []uint64{p, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	got, err = cloud.MeasuredStoredSizes(ctx, []uint64{p, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, measured, got, "once measured, the sizes are StoredSizes'")
}

// StoredSizesUntil measures as StoredSizes does and stops after the root its
// caller's check ends at: it normalizes and encodes nothing of the roots
// after it. A check that never ends it measures every root.
func TestStoredSizesUntilMeasureNothingPastTheirEnd(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloudIn(t, "root", true)
	var checked [][]StoredSize
	got, err := cloud.StoredSizesUntil(ctx, []uint64{p, r}, time.Now().Unix(), nil, func(sizes []StoredSize) bool {
		checked = append(checked, slices.Clone(sizes))
		return true
	})
	require.NoError(t, err)
	require.Len(t, got, 1, "the check ends it at P")
	require.Equal(t, [][]StoredSize{got}, checked, "the check sees each size as it is measured")
	require.Nil(t, storedBundleTestEntry(cloud, r).storedTransfer.Load(), "nothing of R normalized")

	all, err := cloud.StoredSizes(ctx, []uint64{p, r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, all[:1], got, "P's size is StoredSizes'")
	got, err = cloud.StoredSizesUntil(ctx, []uint64{p, r}, time.Now().Unix(), nil, func([]StoredSize) bool { return false })
	require.NoError(t, err)
	require.Equal(t, all, got)
}

// A measure that ends after the cache dropped the value it measured keeps
// nothing: the dropped record isn't brought back onto the entry.
func TestStoredSizesKeepNothingOfADroppedValue(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloud(t, "root")
	entry := storedBundleTestEntry(cloud, r)
	dropped := false
	cloud.testStoredSizeMeasure = func() {
		if dropped {
			return
		}
		dropped = true
		cloud.egraphMu.Lock()
		defer cloud.egraphMu.Unlock()
		_, err := cloud.dropValueLocked(ctx, entry)
		require.NoError(t, err)
	}
	_, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.True(t, dropped)
	require.Nil(t, entry.storedTransfer.Load(), "the dropped value's record isn't kept")
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	require.Nil(t, entry.stored, "nor its compressed record")
}

// A held row's size is computed, not encoded, and is its encoding's length.
func TestHeldRowSizeIsItsEncodingLength(t *testing.T) {
	t.Parallel()
	for _, number := range []uint64{1, 9, 10, 12345, 1<<64 - 1} {
		for _, replacements := range []uint64{0, 1, 77, 1<<64 - 1} {
			for _, expires := range []int64{0, 1, -5, 1_760_000_000, -1 << 63} {
				for _, recipe := range []digest.Digest{"xxh3:2d06800538d394c2", heldRowSizeDigest, digest.FromString("x")} {
					data, err := json.Marshal(TransferredValue{Ordinal: TransferOrdinal(number), SenderNumber: number, SenderReplacements: replacements, Record: PersistedRecord{ResultID: number}, ExpiresAtUnix: expires, Held: recipe})
					require.NoError(t, err)
					require.Equal(t, int64(len(data)), heldRowSize(number, replacements, expires, recipe), "number %d, replacements %d, expiry %d, recipe %s", number, replacements, expires, recipe)
				}
			}
		}
	}
}

// A build and a measure that normalize the same record at once leave its one
// kept record measured: the build, publishing after the measure, keeps the
// measured record rather than replacing it with its own.
func TestStoredSizesSurviveABuildNormalizingAtOnce(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloudIn(t, "root", true)
	normalized, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	cloud.testStoredTransferNormalized = func() {
		once.Do(func() {
			close(normalized)
			<-release
		})
	}
	built := make(chan error, 1)
	go func() {
		_, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
		built <- err
	}()
	<-normalized
	_, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	close(release)
	require.NoError(t, <-built)

	encodes := cloud.StoredSizeEncodes()
	got, err := cloud.MeasuredStoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.False(t, got[0].Unmeasured, "the build kept the measured record")
	require.Equal(t, 2, got[0].Records)
	require.Equal(t, encodes, cloud.StoredSizeEncodes())
}

// A measure of a value whose dependencies changed while it measured keeps
// nothing, so it can't replace the size measured for the new dependencies.
func TestStoredSizesKeepNoMeasureOfAnOlderState(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloudIn(t, "root", true)
	source, _ := mergeTestSource(t, "sizes-later-owner", "owner")
	reply, err := cloud.MergeValues(ctx, "cache-b", source)
	require.NoError(t, err)
	q := reply.Imported()[0].ResultID
	_, err = cloud.StoredSizes(ctx, []uint64{q}, time.Now().Unix(), nil)
	require.NoError(t, err)

	// The newer measure calls the hook too, so it is guarded before it nests.
	changed := false
	cloud.testStoredSizeMeasure = func() {
		if changed {
			return
		}
		changed = true
		part := testLiveOffer()
		part.Owner.DependencyIDs = []uint64{q}
		stored, _, err := cloud.SetStoredPart(ctx, r, part, 0)
		require.NoError(t, err)
		require.True(t, stored)
		_, err = cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
		require.NoError(t, err)
	}
	_, err = cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.True(t, changed)

	encodes := cloud.StoredSizeEncodes()
	got, err := cloud.MeasuredStoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.False(t, got[0].Unmeasured, "the size measured for the new dependencies stays")
	require.Equal(t, 3, got[0].Records, "R, P and the part's owner")
	require.Equal(t, encodes, cloud.StoredSizeEncodes())
}

// A root's price counts what its outputs add to a merge's message as the
// wire carries them (ShareChainLayers): each stored part without its layers,
// each layer the bundle lists once, and an allowance for each blob's
// download address, which the bundle gets when it is sent. Before addresses,
// that is never less than the bundle's outputs and layers encode to, and more
// only by each output's renewal key, which signing adds too, and the digits
// of its references.
func TestStoredSizesPriceOutputsAsTheWireCarriesThem(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloud(t, "root")
	base := []snapshots.ExportLayer{storedLayersTestLayer("price-base-0", "the base"), storedLayersTestLayer("price-base-1", "the base")}
	for i, number := range []uint64{r, p} {
		chain := append(slices.Clone(base), storedLayersTestLayer(fmt.Sprint("price-top-", i), "the part's own"))
		packs := map[digest.Digest]digest.Digest{base[0].Descriptor.Digest: testDigest("price-pack")}
		stored, _, err := cloud.SetStoredPart(ctx, number, storedLayersTestPart("snapshot", chain, packs), 0)
		require.NoError(t, err)
		require.True(t, stored)
	}
	sizes, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	built, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Outputs, 2)
	shared, err := ShareChainLayers(built.Bundle)
	require.NoError(t, err)
	outputs, err := json.Marshal(shared.Outputs)
	require.NoError(t, err)
	layers, err := json.Marshal(shared.Layers)
	require.NoError(t, err)
	carried := int64(len(outputs) + len(layers))
	addresses := int64(4) * storedBlobAddressAllowance // two base layers and two tops
	priced := sizes[0].OutputBytes - addresses
	require.GreaterOrEqual(t, priced, carried, "never less than the wire carries")
	require.LessOrEqual(t, priced, carried+2*storedOutputReferenceSlack, "more only by renewal keys and the digits of references")
}

// A cut counts the calls a root's bundle sends and the lists of digests they
// name their inputs by, and little more: the root's own merge after a split
// is never over the message limit for them. It holds for many calls that share
// one list, which gives no room for what one call's price leaves out.
func TestStoredLowerPartPricesACallWithItsInputsList(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	// More calls that returned inner's entry, over the same receiver.
	const more = 200
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	for i := range more {
		frame := callRecordTestFrame("outer")
		frame.Receiver = &ResultCallRef{Call: receiverTestFrame("a")}
		frame.Args = []*ResultCallArg{{Name: "n", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindInt, IntValue: int64(i)}}}
		request, err := frame.deriveRecipeDigest(test.producer)
		require.NoError(t, err)
		self, _, err := frame.selfDigestAndInputRefs(test.producer)
		require.NoError(t, err)
		pb, err := frame.callPB(test.producer)
		require.NoError(t, err)
		encoded, err := pb.Encode()
		require.NoError(t, err)
		_, err = test.cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-a", Number: uint64(1000 + i)},
			RemoteHolding{Recipe: inner, Request: request, Field: "outer", Call: encoded, Term: &RemoteTerm{Self: self}})
		require.NoError(t, err)
	}
	now := time.Now().Unix()
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, now, nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, more+1)
	calls, err := json.Marshal(built.Bundle.Calls)
	require.NoError(t, err)
	lists, err := json.Marshal(built.Bundle.InputDigests)
	require.NoError(t, err)
	carried := int64(len(calls) + len(lists))

	lower, err := test.cloud.StoredLowerPart(test.ctx, test.number, now, nil, 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, lower.CallBytes, carried, "never less than the wire carries")
	require.LessOrEqual(t, lower.CallBytes, carried+100+12*int64(len(built.Bundle.Calls)), "more only by the fields' names and the digits of references")
}

// A root's price counts each packed layer's pack once, with the layer, as the
// wire lists them (ShareChainLayers): parts that store shared layers in a
// pack add only their references to them, however many parts name them.
func TestStoredSizesPriceEachPackOnce(t *testing.T) {
	t.Parallel()
	const baseLayers = 20
	pack := testDigest("pack-once-pack")
	price := func(packed bool) int64 {
		ctx, cloud, r, p := storedBundleTestCloud(t, "root")
		var base []snapshots.ExportLayer
		packs := map[digest.Digest]digest.Digest{}
		for i := range baseLayers {
			layer := storedLayersTestLayer(fmt.Sprint("pack-once-base-", i), "the base")
			base = append(base, layer)
			if packed {
				packs[layer.Descriptor.Digest] = pack
			}
		}
		for _, number := range []uint64{r, p} {
			for i := range 5 {
				stored, _, err := cloud.SetStoredPart(ctx, number, storedLayersTestPart(fmt.Sprint("part-", i), slices.Clone(base), maps.Clone(packs)), 0)
				require.NoError(t, err)
				require.True(t, stored)
			}
		}
		sizes, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
		require.NoError(t, err)
		return sizes[0].OutputBytes
	}
	more := price(true) - price(false)
	entry := int64(len(`,"pack":""`) + len(pack.String()))
	require.LessOrEqual(t, more, baseLayers*entry, "each layer's pack once, not once a part: %d bytes more for packs", more)
}

// A root's lower part is what a merge over the message limit sends ahead of
// it: the entries below the root but for the last ones, whose records fit
// within the limit with the root's, those of them that no other of them
// depends on; never the root, and never an entry the recipient holds. It
// also says how many records, but held rows, the root's closure carries.
func TestStoredLowerPartLeavesTheRootWhatFitsTheLimit(t *testing.T) {
	t.Parallel()
	actx, a, asrv := transferTestCache(t)
	root := persistedListTestResult(t, actx, a, asrv, "half-root", &transferTestValue{Text: "root"})
	var chain []AnyResult
	for i := range 8 {
		dep := persistedListTestResult(t, actx, a, asrv, fmt.Sprint("half-dep-", i), &transferTestValue{Text: fmt.Sprint("dep ", i)})
		if i > 0 {
			transferTestDependency(a, actx, dep, chain[i-1])
		}
		chain = append(chain, dep)
	}
	transferTestDependency(a, actx, root, chain[7])
	bundle := exportTestBundle(t, actx, a, root)
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	reply, err := cloud.MergeValues(ctx, "cache-a", bundle)
	require.NoError(t, err)
	number := map[sharedResultID]uint64{}
	for _, value := range reply.Values {
		for _, sent := range bundle.Values {
			if sent.Ordinal == value.Ordinal {
				number[sharedResultID(sent.SenderNumber)] = value.Number
			}
		}
	}
	cloudOf := func(res AnyResult) uint64 { return number[res.cacheSharedResult().id] }

	// Each record's size is what StoredSizes adds for it, the chain's from
	// the bottom up: a limit that fits the root and the chain's top three,
	// and the held row of the next, which the lowest of them names.
	now := time.Now().Unix()
	var order []uint64
	for _, res := range append(slices.Clone(chain), root) {
		order = append(order, cloudOf(res))
	}
	sizes, err := cloud.StoredSizes(ctx, order, now, nil)
	require.NoError(t, err)
	var limit int64
	for _, i := range []int{8, 7, 6, 5} {
		limit += sizes[i].Bytes + sizes[i].OutputBytes
	}
	cloud.egraphMu.RLock()
	limit += heldRowSizeLocked(storedBundleTestEntryLocked(cloud, cloudOf(chain[4])))
	cloud.egraphMu.RUnlock()
	lower, err := cloud.StoredLowerPart(ctx, cloudOf(root), now, nil, limit)
	require.NoError(t, err)
	require.Equal(t, []uint64{cloudOf(chain[4])}, lower.Lower, "the top of the chain's lower five")
	require.Equal(t, 5, lower.Records)
	require.Equal(t, 9, lower.Carried)
	all, err := cloud.StoredLowerPart(ctx, cloudOf(root), now, nil, 0)
	require.NoError(t, err)
	require.Equal(t, []uint64{cloudOf(chain[7])}, all.Lower, "within no limit, all below the root goes ahead")
	none, err := cloud.StoredLowerPart(ctx, cloudOf(root), now, nil, 1<<40)
	require.NoError(t, err)
	require.Empty(t, none.Lower, "within the limit, nothing goes ahead")
	require.Zero(t, none.Records)

	// The recipient holds the chain's lowest two: what's below the root is
	// the six above them, and with room for the held row the root's merge
	// carries for the second, their lower part is the next three.
	held := &HeldBy{Cache: "cache-b"}
	for i, res := range chain[:2] {
		heldTestHold(t, ctx, cloud, "cache-b", uint64(100+i), cloudOf(res), 0)
	}
	cloud.egraphMu.RLock()
	row := heldRowSizeLocked(storedBundleTestEntryLocked(cloud, cloudOf(chain[1])))
	cloud.egraphMu.RUnlock()
	lower, err = cloud.StoredLowerPart(ctx, cloudOf(root), now, held, limit+row)
	require.NoError(t, err)
	require.Equal(t, []uint64{cloudOf(chain[4])}, lower.Lower)
	require.Equal(t, 3, lower.Records)
	require.Equal(t, 7, lower.Carried, "the root and the six above the held rows")
}

// The merge a split root keeps carries what its lower part leaves within the
// limit, outputs counted as that merge lists them: here the chain's records
// share a chain of layers, which the first of them in the bundle lists, and
// a cut that sends it ahead leaves a later one in the root's merge to list it
// again; and the first packs the layers apart, so which pack's address the
// merge names first depends on what it keeps.
// For every limit under the root's whole price, the root's merge, once the
// recipient holds the part, is priced within it with the bundle's calls.
func TestStoredLowerPartLeavesTheRootsMergeWithinTheLimit(t *testing.T) {
	t.Parallel()
	actx, a, asrv := transferTestCache(t)
	root := persistedListTestResult(t, actx, a, asrv, "within-root", &transferTestValue{Text: "root"})
	var chain []AnyResult
	for i := range 8 {
		dep := persistedListTestResult(t, actx, a, asrv, fmt.Sprint("within-dep-", i), &transferTestValue{Text: fmt.Sprint("dep ", i)})
		if i > 0 {
			transferTestDependency(a, actx, dep, chain[i-1])
		}
		chain = append(chain, dep)
	}
	transferTestDependency(a, actx, root, chain[7])
	bundle := exportTestBundle(t, actx, a, root)
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	reply, err := cloud.MergeValues(ctx, "cache-a", bundle)
	require.NoError(t, err)
	number := map[sharedResultID]uint64{}
	for _, value := range reply.Values {
		for _, sent := range bundle.Values {
			if sent.Ordinal == value.Ordinal {
				number[sharedResultID(sent.SenderNumber)] = value.Number
			}
		}
	}
	cloudOf := func(res AnyResult) uint64 { return number[res.cacheSharedResult().id] }
	shared := make([]snapshots.ExportLayer, 6)
	for i := range shared {
		shared[i] = storedLayersTestLayer(fmt.Sprint("within-shared-", i), fmt.Sprint("shared layer ", i))
	}
	// The first of them packs the layers apart from the others: the merge
	// that lists it first names each blob's address in its pack, and gives
	// each later output another.
	for k, i := range []int{1, 3, 5, 6} {
		pack := testDigest("within-pack-b")
		if k == 0 {
			pack = testDigest("within-pack-a")
		}
		packs := map[digest.Digest]digest.Digest{}
		for _, layer := range shared {
			packs[layer.Descriptor.Digest] = pack
		}
		stored, _, err := cloud.SetStoredPart(ctx, cloudOf(chain[i]), storedLayersTestPart("snapshot", shared, packs), 0)
		require.NoError(t, err)
		require.True(t, stored)
	}
	now := time.Now().Unix()
	whole, err := cloud.StoredSizes(ctx, []uint64{cloudOf(root)}, now, nil)
	require.NoError(t, err)
	price := whole[0].Bytes + whole[0].OutputBytes
	split := 0
	for limit := price / 8; limit < price; limit += price / 64 {
		lower, err := cloud.StoredLowerPart(ctx, cloudOf(root), now, nil, limit)
		require.NoError(t, err)
		if len(lower.Lower) == 0 {
			continue
		}
		split++
		// The part of a chain is its bottom.
		require.Equal(t, []uint64{cloudOf(chain[lower.Records-1])}, lower.Lower)
		part := map[uint64]bool{}
		for _, dep := range chain[:lower.Records] {
			part[cloudOf(dep)] = true
		}
		resume := &HeldBy{Cache: "cache-b", Also: func(n uint64) (uint64, bool) { return math.MaxUint64, part[n] }}
		kept, err := cloud.StoredSizes(ctx, []uint64{cloudOf(root)}, now, resume)
		require.NoError(t, err)
		require.LessOrEqual(t, kept[0].Bytes+kept[0].OutputBytes+lower.CallBytes, limit, "the root's merge within %d bytes, %d of the chain ahead", limit, lower.Records)
	}
	require.NotZero(t, split, "some limits split the root")
}

// A root's lower part counts the records a bundle of the root carries, as
// the split of a merge refused as over the message limit counts them from the
// bundle: a merge split before it was built and refused after is then judged
// against the same count. Here inner has a call kept on the receiver A, which
// its bundle doesn't carry.
func TestStoredLowerPartCountsWhatABundleOfTheRootCarries(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1, "the bundle carries inner's call")
	require.Len(t, built.Bundle.Values, 1, "and no record of its input")
	lower, err := test.cloud.StoredLowerPart(test.ctx, test.number, time.Now().Unix(), nil, 0)
	require.NoError(t, err)
	require.Equal(t, len(built.Bundle.Values), lower.Carried)
}

// A blob that two parts hold in different packs has two download addresses,
// each its pack's (or its own), and the message carries each part's that
// isn't the bundle's own as an address of its chain (ShareChainLayers): the
// price allows for every address the message carries.
func TestStoredSizesAllowForEachAddressOfABlobInDifferentPacks(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, p := storedBundleTestCloud(t, "root")
	shared := storedLayersTestLayer("packs-shared", "in two packs")
	for i, number := range []uint64{r, p} {
		packs := map[digest.Digest]digest.Digest{}
		if i == 0 {
			packs[shared.Descriptor.Digest] = testDigest("packs-pack")
		}
		stored, _, err := cloud.SetStoredPart(ctx, number, storedLayersTestPart("snapshot", []snapshots.ExportLayer{shared}, packs), 0)
		require.NoError(t, err)
		require.True(t, stored)
	}
	sizes, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	built, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Outputs, 2)
	unsigned, err := ShareChainLayers(built.Bundle)
	require.NoError(t, err)
	outputs, err := json.Marshal(unsigned.Outputs)
	require.NoError(t, err)
	layers, err := json.Marshal(unsigned.Layers)
	require.NoError(t, err)
	addresses := storedSizesTestAddresses(t, built.Bundle)
	require.Equal(t, 2, addresses, "the bundle's and one chain's own")
	require.GreaterOrEqual(t, sizes[0].OutputBytes-int64(len(outputs)+len(layers)), int64(addresses)*storedBlobAddressAllowance)
}

// storedSizesTestAddresses counts the download addresses a merge's message
// carries for the bundle once signed as the service signs it, a packed
// layer's address its pack's and an unpacked one's its own, and its chains'
// layers shared (ShareChainLayers): the bundle's, and its chains' own. The
// bundle's outputs name their layers by place: each is signed as its full
// chain.
func storedSizesTestAddresses(t *testing.T, bundle ValueBundle) int {
	t.Helper()
	signed := bundle
	signed.Outputs = slices.Clone(signed.Outputs)
	require.NoError(t, ResolveChainPrefixes(&signed))
	for i := range signed.Outputs {
		chain := *signed.Outputs[i].Chain
		chain.Addresses = map[digest.Digest]BlobAddress{}
		for _, layer := range chain.Layers {
			object := layer.Descriptor.Digest
			if pack, ok := chain.Packs[object]; ok {
				object = pack
			}
			chain.Addresses[layer.Descriptor.Digest] = BlobAddress{URL: "https://store.test/" + object.String()}
		}
		signed.Outputs[i].Chain = &chain
	}
	wire, err := ShareChainLayers(signed)
	require.NoError(t, err)
	addresses := len(wire.Addresses)
	for _, out := range wire.Outputs {
		addresses += len(out.Chain.Addresses)
	}
	return addresses
}

// The address a bundle shares for a blob is the first its outputs name, in
// the bundle's order, each entry's parts by key (storedBundleOutputsLocked):
// the price follows that order. Here one entry's parts a and b name a blob in
// packs A and B, and the next entry's part c names it in B: the bundle shares
// A's address and carries B's on b and on c, three in all, whichever order
// the entry keeps its parts in.
func TestStoredSizesAllowForAddressesInTheBundlesPartOrder(t *testing.T) {
	t.Parallel()
	blob := testDigest("order-blob")
	in := func(part, pack string) storedPart {
		return storedPart{layeredOffer: layeredOffer{
			held:   PersistedPartOffer{Address: PersistedPartAddress{Part: PartKey(part)}},
			layers: []*storedLayer{{layer: snapshots.ExportLayer{Descriptor: ocispecs.Descriptor{Digest: blob}}, pack: testDigest(pack)}},
		}}
	}
	first := &sharedResult{storedParts: storedPartList{}.with("a", in("a", "pack-a")).with("b", in("b", "pack-b"))}
	next := &sharedResult{storedParts: storedPartList{}.with("c", in("c", "pack-b"))}
	// The walk is in the parts' keys' order: walk it many times.
	for range 50 {
		walk := &storedSizeWalk{outputs: &storedOutputsSeen{layers: map[*storedLayer]bool{}, blobs: map[digest.Digest]digest.Digest{}}}
		walk.addOutputs(first)
		walk.addOutputs(next)
		require.Equal(t, int64(3)*storedBlobAddressAllowance, walk.size.OutputBytes, "A's address shared, B's on b and on c")
	}
}

// A compressed record's kept size goes with its call: once a taught digest
// replaces the call, pricing measures what the bundle now carries.
func TestStoredSizesOfACompressedRecordFollowItsCall(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloud(t, "root")
	storedTestCompress(cloud)
	_, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.NoError(t, cloud.TeachContentDigest(ctx, Result[Typed]{shared: storedBundleTestEntry(cloud, r)}, testDigest("compressed-size-content")))
	built, err := cloud.StoredBundle(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	got, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, built.Bundle), got)
}

// A stored-size walk is a read in pieces (readInPieces): it lets egraphMu
// go between entries, every readPieceSteps of them, and takes it again, so a
// writer waiting for the lock gets in, and a walk of a large closure is many
// short holds, not one. It doesn't restart when a write lands between two
// pieces: the rest of the walk reads each entry again, by its number, as the
// write left it, so it may count a closure that grew between two of its
// pieces. Here, with a piece of one entry, a part stored on R between two
// pieces, before R is read, adds its owner to R's closure, and the walk
// counts it. The write takes egraphMu for writing, so it gets in only if the
// walk let the lock go; it is given ten seconds, and the walk goes on either
// way.
func TestStoredSizesGiveUpTheLockBetweenEntries(t *testing.T) {
	t.Parallel()
	ctx, cloud, r, _ := storedBundleTestCloud(t, "root")
	source, _ := mergeTestSource(t, "sizes-owner", "owner")
	reply, err := cloud.MergeValues(ctx, "cache-b", source)
	require.NoError(t, err)
	q := reply.Imported()[0].ResultID

	type stored struct {
		ok  bool
		err error
	}
	written := make(chan stored, 1)
	var yields, holds int
	var late bool
	cloud.readPieceSize = 1
	cloud.testStoredSizesHold = func(time.Duration) { holds++ }
	cloud.testReadPieceYielded = func() {
		yields++
		if yields != 1 {
			return
		}
		go func() {
			part := testLiveOffer()
			part.Owner.DependencyIDs = []uint64{q}
			ok, _, err := cloud.SetStoredPart(ctx, r, part, 0)
			written <- stored{ok, err}
		}()
		select {
		case w := <-written:
			written <- w
		case <-time.After(10 * time.Second):
			late = true
		}
	}
	got, err := cloud.StoredSizes(ctx, []uint64{r}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Positive(t, yields, "the walk let the lock go")
	w := <-written
	require.NoError(t, w.err)
	require.True(t, w.ok)
	require.False(t, late, "the write got the lock between two pieces")
	require.Equal(t, 3, got[0].Records, "R, P, and the owner the part stored between two pieces added")
	require.Greater(t, holds, yields, "a hold for each piece, and the measures' publish")
}

// A stored-size walk lets egraphMu go on the way back up a closure as well
// as on the way down: an entry's own reading after its dependencies, its
// outputs and its size, is a step too. A chain several pieces deep would
// otherwise read every entry of it on the way back up in one hold, with a
// writer waiting for all of it. Here a chain of twelve entries, with pieces
// of four steps, lets the lock go for each four of the walk's steps down and
// back up.
func TestStoredSizesLetTheLockGoUpADeepChain(t *testing.T) {
	t.Parallel()
	actx, a, asrv := transferTestCache(t)
	const depth = 12
	prev := persistedListTestResult(t, actx, a, asrv, "chain-0", &transferTestValue{Text: "0"})
	for i := 1; i < depth; i++ {
		next := persistedListTestResult(t, actx, a, asrv, fmt.Sprintf("chain-%d", i), &transferTestValue{Text: fmt.Sprint(i)})
		transferTestDependency(a, actx, next, prev)
		prev = next
	}
	bundle := exportTestBundle(t, actx, a, prev)
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	reply, err := cloud.MergeValues(ctx, "cache-a", bundle)
	require.NoError(t, err)
	var top uint64
	for _, value := range reply.Values {
		if value.Ordinal == bundle.Roots[0].Ordinal {
			top = value.Number
		}
	}
	require.NotZero(t, top)

	cloud.readPieceSize = 4
	yields := 0
	cloud.testReadPieceYielded = func() { yields++ }
	got, err := cloud.StoredSizes(ctx, []uint64{top}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, depth, got[0].Records)
	require.GreaterOrEqual(t, yields, 2*depth/4, "a piece for each four steps down and back up")
}

// A price counts the calls kept on what a bundle carries, with their inputs'
// lists, but none for a held row whose calls the recipient was sent, unless
// the entry expires.
func TestStoredSizesCountTheCallsKept(t *testing.T) {
	t.Parallel()
	for name, expires := range map[string]int64{"an entry that lasts": 0, "an entry that expires": time.Now().Add(time.Hour).Unix()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			test.attach(t, ctx, test.span(t, true, expires))
			roots, now := []uint64{test.number}, time.Now().Unix()

			built, err := cloud.StoredBundle(ctx, roots, now, nil)
			require.NoError(t, err)
			require.Len(t, built.Bundle.Calls, 1)
			call, err := json.Marshal(built.Bundle.Calls[0])
			require.NoError(t, err)

			price := func(held *HeldBy) StoredSize {
				t.Helper()
				sizes, err := cloud.StoredSizes(ctx, roots, now, held)
				require.NoError(t, err)
				alone, err := cloud.StoredSizesAlone(ctx, roots, now, held)
				require.NoError(t, err)
				require.Equal(t, sizes, alone)
				return sizes[0]
			}
			full := price(nil)
			require.GreaterOrEqual(t, full.CallBytes, int64(len(call)))

			holds := func(uint64) (uint64, bool) { return math.MaxUint64, true }
			held := price(&HeldBy{Also: holds})
			require.Equal(t, full.CallBytes, held.CallBytes, "a held row carries the calls")
			// What a build sends a recipient that was sent none, sent since
			// under the recipient's holding of the entry.
			unsent, err := cloud.StoredBundle(ctx, roots, now, &HeldBy{Cache: "cache-a", CallsSent: func(uint64) (SentCalls, bool) { return SentCalls{}, false }})
			require.NoError(t, err)
			record := SentCalls{Hashes: unsent.CallHashes[test.number].Hashes, Holder: uint64(test.inner.cacheSharedResult().id)}
			sent := price(&HeldBy{Cache: "cache-a", Also: holds, CallsSent: func(uint64) (SentCalls, bool) { return record, true }})
			if expires == 0 {
				require.Zero(t, sent.CallBytes, "the recipient was sent them")
			} else {
				require.Equal(t, full.CallBytes, sent.CallBytes, "an entry that expires sends them again")
			}
		})
	}
}
