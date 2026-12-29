package dagql

import (
	"context"
	"fmt"
	"testing"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

// A part whose chain the Cloud says is gone is sent as a pending output with
// no chain and its owner, which attaches no offer. Its row is made by its own
// operation, with no source to read and nothing to exhaust, so it takes no
// part in the fetches of the layers it shares with a healthy row: the healthy
// row installs from its own offer, reading each blob once.
//
// Here two rows' chains share their base layer, and the bundle sends the first
// with its offer and the second as gone. Both are demanded together.
func TestAGoneRowWithNoOfferLeavesAHealthyRowSharingItsBaseLayerItsInstall(t *testing.T) {
	fixtures := newSharingChainFixtures(t, "healthy", "gone")
	healthy, gone := fixtures[0], fixtures[1]
	require.Equal(t, healthy.digest(0), gone.digest(0), "the chains share their base layer")

	// The sender holds an offer of each chain on a row of its own, as the
	// Cloud does. The gone row's owner holds a row that nothing else reaches.
	actx, a, asrv := transferTestCache(t)
	healthyRow := persistedListTestResult(t, actx, a, asrv, "healthy", &transferTestValue{Text: "pending"})
	goneRow := persistedListTestResult(t, actx, a, asrv, "gone", &transferTestValue{Text: "pending"})
	explicit := persistedListTestResult(t, actx, a, asrv, "explicit", String("explicit"))
	for _, sent := range []struct {
		row   AnyResult
		chain chainFixture
	}{{healthyRow, healthy}, {goneRow, gone}} {
		offer := exhaustionOffer(sent.chain, "key-"+sent.chain.tag, true)
		if sent.chain.tag == gone.tag {
			offer.Owner.DependencyIDs = []uint64{uint64(explicit.cacheSharedResult().id)}
		}
		out, err := a.testOfferParts(actx, sent.row, []PersistedPartOffer{offer})
		require.NoError(t, err)
		require.Equal(t, OfferAccepted, out[0].Outcome)
	}
	bundle := cloudTestBundle(t, actx, a, healthyRow, goneRow)

	// What a restore does with a gone chain: its output is pending, with no
	// chain, and keeps its owner.
	var goneOrdinal TransferOrdinal
	for _, value := range bundle.Rows {
		if value.Number == uint64(goneRow.cacheSharedResult().id) {
			goneOrdinal = value.Ordinal
		}
	}
	require.NotZero(t, goneOrdinal)
	left := 0
	for i := range bundle.Outputs {
		if out := &bundle.Outputs[i]; out.Ordinal == goneOrdinal {
			require.NotEmpty(t, out.Owner.DependencyIDs, "the owner holds the explicit row")
			out.State, out.Value, out.Chain, out.Layers, out.Prefix = "pending", nil, nil, nil, nil
			left++
		}
	}
	require.Equal(t, 1, left)

	// The receiver has nothing of either chain, and the transport serves both
	// chains' blobs, the shared base layer at each chain's address.
	bctx, b, _ := transferTestCache(t)
	transport := newContentTestTransport()
	for _, chain := range fixtures {
		for i, blob := range chain.blobs {
			transport.serve(fmt.Sprintf("https://fixed.invalid/%s/%d", chain.tag, i), blob)
		}
	}
	b.snapshotManager = testutil.NewStore(t).Manager
	b.partContentSource = NewPartContentSource(transport)
	taken := renewalConsumer(t, attachTestBridge(t, b.PartContentSource()), renewChain(healthy))
	reply, err := b.MergeValues(bctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err, "a gone part's output with its owner and no chain is a valid output")
	numbers := map[TransferOrdinal]uint64{}
	for _, merged := range reply.Values {
		numbers[merged.Ordinal] = merged.Number
	}
	var healthyOrdinal TransferOrdinal
	for _, value := range bundle.Rows {
		if value.Number == uint64(healthyRow.cacheSharedResult().id) {
			healthyOrdinal = value.Ordinal
		}
	}
	rowOf := func(ordinal TransferOrdinal) *sharedResult {
		b.egraphMu.RLock()
		defer b.egraphMu.RUnlock()
		return b.resultsByID[sharedResultID(numbers[ordinal])]
	}
	offersOf := func(ordinal TransferOrdinal) int {
		b.egraphMu.RLock()
		defer b.egraphMu.RUnlock()
		return len(rowOf(ordinal).testPartOffers())
	}
	require.Equal(t, 1, offersOf(healthyOrdinal), "the healthy row has its offer")
	require.Zero(t, offersOf(goneOrdinal), "the gone row has none")

	demand := func(ordinal TransferOrdinal) *exhaustionFixture {
		f := &exhaustionFixture{ctx: bctx, cache: b, transport: transport, receiver: Result[Typed]{shared: rowOf(ordinal)}, operation: new(renewalFallbackOperation), address: PersistedPartAddress{Part: "snapshot"}}
		f.demand = &PartDemandState{target: f.address}
		id := numbers[ordinal]
		partLazyPreparationHooks.Store(id, func(context.Context) (LazyOperationInvocation, error) { return f.operation, nil })
		t.Cleanup(func() { partLazyPreparationHooks.Delete(id) })
		return f
	}
	healthyDemand, goneDemand := demand(healthyOrdinal), demand(goneOrdinal)
	start := make(chan struct{})
	healthyDone, goneDone := make(chan error, 1), make(chan error, 1)
	go func() { <-start; healthyDone <- healthyDemand.run() }()
	go func() { <-start; goneDone <- goneDemand.run() }()
	close(start)
	require.NoError(t, <-healthyDone)
	require.ErrorIs(t, <-goneDone, errRenewalFallbackRan)

	require.True(t, healthyDemand.installed(), "the healthy part installed from its own offer")
	require.Zero(t, healthyDemand.operation.runs.Load(), "its operation didn't run")
	require.EqualValues(t, 0, healthyDemand.demand.revision, "none of its sources was exhausted")
	require.False(t, goneDemand.installed())
	require.EqualValues(t, 1, goneDemand.operation.runs.Load(), "the gone part is made by its own operation")
	require.EqualValues(t, 0, goneDemand.demand.revision, "with no source to exhaust")
	for i := range healthy.blobs {
		require.Equal(t, 1, transport.count(fmt.Sprintf("https://fixed.invalid/%s/%d", healthy.tag, i)), "the healthy chain's blob %d, read once", i)
		require.Zero(t, transport.count(fmt.Sprintf("https://fixed.invalid/%s/%d", gone.tag, i)), "no blob of the gone chain is read")
	}
	require.Empty(t, taken(), "no renewal request")
}
