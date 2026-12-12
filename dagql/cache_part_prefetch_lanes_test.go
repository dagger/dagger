package dagql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// newSizedChainFixture builds a real two-layer chain whose files each hold
// size bytes, so its blobs are at least that large.
func newSizedChainFixture(t *testing.T, tag string, size int) chainFixture {
	t.Helper()
	ctx := context.Background()
	store := testutil.NewStore(t)
	lower, _ := store.Build(t, nil, "lower.txt", strings.Repeat("l", size))
	upper, _ := store.Build(t, lower, "upper.txt", strings.Repeat("u", size))
	export := func(ref snapshots.ImmutableRef) *snapshots.ExportChain {
		chain, err := ref.ExportChain(ctx, config.RefConfig{Compression: compression.New(compression.Uncompressed)})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
		return chain
	}
	fixture := chainFixture{tag: tag, chain: export(upper), lower: export(lower)}
	require.Len(t, fixture.chain.Layers, 2)
	for _, layer := range fixture.chain.Layers {
		data, err := content.ReadBlob(ctx, fixture.chain.Provider, layer.Descriptor)
		require.NoError(t, err)
		fixture.blobs = append(fixture.blobs, data)
	}
	return fixture
}

// An offer a merge attaches is prefetched as an offered one is: once the
// merge commits, its blobs are downloaded and held before any call demands
// the part.
func TestPartPrefetchMergedOffer(t *testing.T) {
	chain := newChainFixture(t, "merged")
	f := newExhaustionFixture(t, chain)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, budget: 1 << 30, ttl: time.Hour, queue: 8}
	t.Cleanup(f.cache.closePartPrefetch)
	bundle, _ := mergeTestSource(t, "merged-root", "pending")
	require.Len(t, bundle.Values, 1)
	bundle.Values[0].Record.Envelope.PendingOffers = []PersistedPartOffer{exhaustionOffer(chain, "", true)}
	reply, err := f.cache.MergeValues(f.ctx, cloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Eventually(t, func() bool {
		return f.transport.total() == len(chain.blobs)
	}, 10*time.Second, 10*time.Millisecond, "the merged offer's blobs are prefetched")
	require.Eventually(t, func() bool {
		p := f.cache.partPrefetcher.Load()
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.holds) == len(chain.blobs)
	}, 10*time.Second, 10*time.Millisecond, "the prefetched blobs are held for the merged offer")
}

// A blob below the large-blob size is prefetched in a lane of its own: a
// large download holding the large lane's only worker doesn't hold it up.
func TestPartPrefetchSmallBlobOwnLane(t *testing.T) {
	const largeBlob = 32 << 10
	large := newSizedChainFixture(t, "large", 64<<10)
	small := newChainFixture(t, "small")
	for _, blob := range large.blobs {
		require.GreaterOrEqual(t, len(blob), largeBlob)
	}
	for _, blob := range small.blobs {
		require.Less(t, len(blob), largeBlob)
	}
	f := newExhaustionFixture(t, large, small)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: largeBlob, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8}
	t.Cleanup(f.cache.closePartPrefetch)
	hold := make(chan struct{})
	defer close(hold)
	for i := range large.blobs {
		f.transport.fault(fmt.Sprintf("https://fixed.invalid/large/%d", i), contentTestFault{stallAfter: -1, hold: hold})
	}
	key, err := partAddressKey(f.address)
	require.NoError(t, err)
	accept := func(row AnyResult, chain chainFixture) {
		t.Helper()
		f.attach(t, row, exhaustionOffer(chain, "", true))
		f.cache.egraphMu.Lock()
		offer := row.cacheSharedResult().partOfferLocked(key)
		f.cache.egraphMu.Unlock()
		require.NotNil(t, offer)
		f.cache.partOfferAccepted(f.ctx, row.cacheSharedResult(), key, offer)
	}
	accept(f.receiver, large)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/large/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "the large download starts and holds the large lane")
	other := persistedListTestResult(t, f.ctx, f.cache, f.srv, "small-row", &transferTestValue{Text: "pending"})
	accept(other, small)
	require.Eventually(t, func() bool {
		for i := range small.blobs {
			if f.transport.count(fmt.Sprintf("https://fixed.invalid/small/%d", i)) == 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the small blobs are prefetched while the large download is held")
}

// stubPacks is a PackProvider over a table of the packs' blobs.
type stubPacks map[digest.Digest]digest.Digest

func (s stubPacks) PackOf(blob digest.Digest) (digest.Digest, bool) {
	id, ok := s[blob]
	return id, ok
}

func (stubPacks) OpenPack(context.Context, digest.Digest) (io.ReadCloser, error) {
	return nil, errors.New("not opened")
}

// A job starts the first blob of each pack before the second of any, and its
// loose blobs among the first ones; each part keeps the order it was given.
func TestPartPrefetchFirstOfEachRead(t *testing.T) {
	t.Parallel()
	descs := make([]ocispecs.Descriptor, 8)
	for i := range descs {
		descs[i] = ocispecs.Descriptor{Digest: digest.FromString(fmt.Sprint("blob", i))}
	}
	packA, packB := digest.FromString("pack a"), digest.FromString("pack b")
	// Blobs 0, 1 and 4 are in pack A, 2 and 5 in pack B, and 3, 6 and 7 are loose.
	packs := stubPacks{descs[0].Digest: packA, descs[1].Digest: packA, descs[4].Digest: packA, descs[2].Digest: packB, descs[5].Digest: packB}
	given := slices.Clone(descs)
	var order []int
	for _, d := range firstOfEachRead(descs, packs) {
		order = append(order, slices.IndexFunc(descs, func(o ocispecs.Descriptor) bool { return o.Digest == d.Digest }))
	}
	require.Equal(t, []int{0, 2, 3, 6, 7, 1, 4, 5}, order)
	require.Equal(t, given, descs, "the caller's list is not reordered")
}

// A large-lane job has at most largeRequests range requests in flight at
// once, however many streams its blob's reader has, and partStreams when the
// configuration gives none.
func TestPartPrefetchLargeRequestCap(t *testing.T) {
	// The blob's reader has more streams than partStreams and the blob has a
	// chunk for each, so that only the job's bound keeps the requests below
	// the reader's streams, as each case expects.
	const chunk = 256 << 10
	streams := partStreams + 4
	for _, tc := range []struct {
		name     string
		requests int
		want     int
	}{{"configured", 3, 3}, {"unset", 0, partStreams}, {"above the default", partStreams + 2, partStreams + 2}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			large := newSizedChainFixture(t, "large", streams*chunk)
			require.GreaterOrEqual(t, len(large.blobs[0])/chunk, streams, "a chunk for each of the reader's streams")
			f := newExhaustionFixture(t, large)
			ranges := &f.cache.partContentSource.ranges
			ranges.streams, ranges.minBlob, ranges.chunk = streams, chunk, chunk
			f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, largeRequests: tc.requests, budget: 1 << 30, ttl: time.Hour, queue: 8}
			t.Cleanup(f.cache.closePartPrefetch)
			hold := make(chan struct{})
			defer close(hold)
			for i := range large.blobs {
				f.transport.fault(fmt.Sprintf("https://fixed.invalid/large/%d", i), contentTestFault{stallAfter: -1, hold: hold})
			}
			f.acceptOffer(t, f.receiver, large)
			first := "https://fixed.invalid/large/0"
			require.Eventually(t, func() bool { return f.transport.count(first) == tc.want }, 10*time.Second, 10*time.Millisecond, "the job's requests are made")
			require.Never(t, func() bool { return f.transport.count(first) > tc.want }, 300*time.Millisecond, 10*time.Millisecond, "no request past the bound is made while they are held")
		})
	}
}

// acceptOffer attaches chain's offer to row and queues it for prefetch, as a
// merge's offer is accepted.
func (f *exhaustionFixture) acceptOffer(t *testing.T, row AnyResult, chain chainFixture) {
	t.Helper()
	key, err := partAddressKey(f.address)
	require.NoError(t, err)
	f.attach(t, row, exhaustionOffer(chain, "", true))
	f.cache.egraphMu.Lock()
	offer := row.cacheSharedResult().partOfferLocked(key)
	f.cache.egraphMu.Unlock()
	require.NotNil(t, offer)
	f.cache.partOfferAccepted(f.ctx, row.cacheSharedResult(), key, offer)
}

// A job starts the next blob of the large lane once the last chunk of a blob
// read on parallel ranges has its response: not before, when that chunk is
// only claimed, and without waiting for the bodies. Starting blobs at the
// claim lets a job start them all in a burst while their requests wait for
// the job's bound, each taking streams of the engine's pool.
func TestPartPrefetchNextBlobStartsAtTheLastResponse(t *testing.T) {
	t.Parallel()
	const chunk = 256 << 10
	// Blobs of three chunks, read on three streams.
	large := newSizedChainFixture(t, "large", 700<<10)
	size := len(large.blobs[0])
	require.Equal(t, 3, (size+chunk-1)/chunk)
	f := newExhaustionFixture(t, large)
	ranges := &f.cache.partContentSource.ranges
	ranges.streams, ranges.minBlob, ranges.chunk = 3, chunk, chunk
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, budget: 1 << 30, ttl: time.Hour, queue: 8}
	t.Cleanup(f.cache.closePartPrefetch)
	first, next := "https://fixed.invalid/large/0", "https://fixed.invalid/large/1"
	// The first blob's bodies never deliver, and the response to its last
	// chunk is held.
	f.transport.fault(first, contentTestFault{stallAfter: 0})
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	f.transport.holdRange(fmt.Sprintf("bytes=%d-%d", 2*chunk, size-1), hold)
	f.acceptOffer(t, f.receiver, large)
	require.Eventually(t, func() bool { return f.transport.count(first) == 3 }, 10*time.Second, 10*time.Millisecond, "the blob's three chunks are requested")
	require.Never(t, func() bool { return f.transport.count(next) > 0 }, 300*time.Millisecond, 10*time.Millisecond, "the next blob starts while the last chunk has no response")
	release()
	require.Eventually(t, func() bool { return f.transport.count(next) > 0 }, 10*time.Second, 10*time.Millisecond, "the next blob starts at the response, though the first blob's bodies are held")
}

// An offer whose chain is at least aheadOffer is never dropped to make room
// for later offers: with its lane's queue full and its worker held, the
// large offer's blobs are still prefetched once later offers have arrived.
func TestPartPrefetchAheadQueueKeepsALargeOffer(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	held := newChainFixture(t, "held")
	later := []chainFixture{newChainFixture(t, "later0"), newChainFixture(t, "later1"), newChainFixture(t, "later2")}
	f := newExhaustionFixture(t, append([]chainFixture{big, held}, later...)...)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 1, aheadOffer: 64 << 10}
	t.Cleanup(f.cache.closePartPrefetch)
	hold := make(chan struct{})
	defer close(hold)
	for i := range held.blobs {
		f.transport.fault(fmt.Sprintf("https://fixed.invalid/held/%d", i), contentTestFault{stallAfter: -1, hold: hold})
	}
	f.acceptOffer(t, f.receiver, held)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/held/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "the held download takes the lane's only worker")
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "big-row", &transferTestValue{Text: "pending"}), big)
	for i, chain := range later {
		f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, fmt.Sprintf("later-row-%d", i), &transferTestValue{Text: "pending"}), chain)
	}
	require.Eventually(t, func() bool {
		for i := range big.blobs {
			if f.transport.count(fmt.Sprintf("https://fixed.invalid/big/%d", i)) == 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the large offer's blobs are prefetched")
}

// The ahead queue runs its largest offer first: with its worker held on one
// offer, a larger offer queued after a smaller one is fetched before it.
func TestPartPrefetchAheadQueueRunsTheLargestFirst(t *testing.T) {
	first := newSizedChainFixture(t, "first", 48<<10)
	mid := newSizedChainFixture(t, "mid", 64<<10)
	big := newSizedChainFixture(t, "big", 128<<10)
	f := newExhaustionFixture(t, first, mid, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10}
	t.Cleanup(f.cache.closePartPrefetch)
	hold := make(chan struct{})
	for i := range first.blobs {
		f.transport.fault(fmt.Sprintf("https://fixed.invalid/first/%d", i), contentTestFault{stallAfter: -1, hold: hold})
	}
	f.acceptOffer(t, f.receiver, first)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/first/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "the first offer takes the ahead worker")
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "mid-row", &transferTestValue{Text: "pending"}), mid)
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "big-row", &transferTestValue{Text: "pending"}), big)
	require.Zero(t, f.transport.count("https://fixed.invalid/big/0"), "the ahead worker is held")
	close(hold)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/mid/0") > 0 && f.transport.count("https://fixed.invalid/big/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "both later offers are fetched")
	require.Less(t, f.transport.first("https://fixed.invalid/big/0"), f.transport.first("https://fixed.invalid/mid/0"), "the larger offer goes first")
}

// A large offer whose blobs are already in the content store is still
// applied ahead: its blobs are held, though nothing is downloaded, and its
// chain is imported.
func TestPartPrefetchAheadQueueAppliesStoredBlobs(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	f := newExhaustionFixture(t, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10}
	t.Cleanup(f.cache.closePartPrefetch)
	for i, layer := range big.chain.Layers {
		require.NoError(t, content.WriteBlob(f.ctx, f.store.Content, fmt.Sprintf("stored-%d", i), bytes.NewReader(big.blobs[i]), layer.Descriptor))
	}
	f.acceptOffer(t, f.receiver, big)
	require.Eventually(t, func() bool {
		p := f.cache.partPrefetcher.Load()
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, a := range p.aheads {
			if a.ref != nil {
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "the stored chain is applied ahead")
	require.Zero(t, f.transport.total(), "nothing is downloaded")
}

// newMixedChainFixture builds a real two-layer chain whose lower layer is
// small and whose upper one holds size bytes.
func newMixedChainFixture(t *testing.T, tag string, size int) chainFixture {
	t.Helper()
	ctx := context.Background()
	store := testutil.NewStore(t)
	lower, _ := store.Build(t, nil, "lower.txt", "small")
	upper, _ := store.Build(t, lower, "upper.txt", strings.Repeat("u", size))
	chain, err := upper.ExportChain(ctx, config.RefConfig{Compression: compression.New(compression.Uncompressed)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
	fixture := chainFixture{tag: tag, chain: chain}
	require.Len(t, fixture.chain.Layers, 2)
	for _, layer := range fixture.chain.Layers {
		data, err := content.ReadBlob(ctx, fixture.chain.Provider, layer.Descriptor)
		require.NoError(t, err)
		fixture.blobs = append(fixture.blobs, data)
	}
	return fixture
}

// A replacement that queues a job of the offer the ahead worker is waiting
// on doesn't stall it: the worker runs that job, the offer's import gets its
// blob, and the queue moves on to the next offer.
func TestPartPrefetchAheadQueueRunsAReplacementsJob(t *testing.T) {
	const largeBlob = 32 << 10
	mixed := newMixedChainFixture(t, "mixed", 64<<10)
	next := newChainFixture(t, "next")
	require.Less(t, len(mixed.blobs[0]), largeBlob)
	require.GreaterOrEqual(t, len(mixed.blobs[1]), largeBlob)
	f := newExhaustionFixture(t, mixed, next)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: largeBlob, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 1}
	t.Cleanup(f.cache.closePartPrefetch)
	hold := make(chan struct{})
	f.transport.fault("https://fixed.invalid/mixed/1", contentTestFault{status: 500, stallAfter: -1})
	f.transport.fault("https://fixed.invalid/mixed/0", contentTestFault{stallAfter: -1, hold: hold})
	key, err := partAddressKey(f.address)
	require.NoError(t, err)
	f.acceptOffer(t, f.receiver, mixed)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/mixed/0") > 0 && f.transport.count("https://fixed.invalid/mixed/1") > 0
	}, 10*time.Second, 10*time.Millisecond, "the large blob failed and the small one is downloading")
	// A replacement with the same meaning, the large blob at a new address.
	record := exhaustionOffer(mixed, "", true)
	record.Chain.Addresses[mixed.digest(1)] = BlobAddress{URL: "https://renewed.invalid/mixed/1"}
	row := f.receiver.cacheSharedResult()
	f.cache.egraphMu.Lock()
	owner, err := f.cache.newOfferOwnerLocked(f.ctx, record.Owner)
	var callbacks []OnReleaseFunc
	replacement := &partOffer{layeredOffer: f.cache.storedLayers.hold(record), owner: owner}
	if err == nil {
		var queue []*sharedResult
		queue, err = f.cache.testReplacePartOfferLocked(f.ctx, row, f.address, replacement)
		if err == nil {
			callbacks, err = f.cache.collectUnownedResultsLocked(f.ctx, queue)
		}
	}
	f.cache.egraphMu.Unlock()
	require.NoError(t, err)
	require.NoError(t, runOnReleaseFuncs(f.ctx, callbacks))
	f.cache.partOfferAccepted(f.ctx, row, key, replacement)
	close(hold)
	require.Eventually(t, func() bool {
		return f.transport.count("https://renewed.invalid/mixed/1") > 0
	}, 10*time.Second, 10*time.Millisecond, "the replacement's large blob is fetched")
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "next-row", &transferTestValue{Text: "pending"}), next)
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/next/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "the queue moves on to the next offer")
}

// aheadImports returns how many offers have an import ahead.
func (f *exhaustionFixture) aheadImports() int {
	p := f.cache.partPrefetcher.Load()
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.aheads)
}

// With the ahead queue on, an offer below its size is downloaded in its
// lane and held, and nothing imports it ahead.
func TestPartPrefetchAheadQueueLanesImportNothing(t *testing.T) {
	small := newChainFixture(t, "small")
	f := newExhaustionFixture(t, small)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 1 << 30, aheadMax: 4}
	t.Cleanup(f.cache.closePartPrefetch)
	f.acceptOffer(t, f.receiver, small)
	require.Eventually(t, func() bool {
		p := f.cache.partPrefetcher.Load()
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.holds) == len(small.blobs)
	}, 10*time.Second, 10*time.Millisecond, "the lane downloads and holds the blobs")
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, f.aheadImports(), "no lane offer is imported ahead")
}

// The ahead worker takes at most aheadMax offers: a later large offer is
// downloaded in its lanes, and not imported ahead.
func TestPartPrefetchAheadQueueTakesAtMostItsCap(t *testing.T) {
	first := newSizedChainFixture(t, "first", 64<<10)
	// Another size, so that its blobs are its own.
	second := newSizedChainFixture(t, "second", 72<<10)
	f := newExhaustionFixture(t, first, second)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 1}
	t.Cleanup(f.cache.closePartPrefetch)
	f.acceptOffer(t, f.receiver, first)
	require.Eventually(t, func() bool { return f.aheadImports() == 1 }, 10*time.Second, 10*time.Millisecond, "the first large offer is imported ahead")
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "second-row", &transferTestValue{Text: "pending"}), second)
	require.Eventually(t, func() bool {
		for i := range second.blobs {
			if f.transport.count(fmt.Sprintf("https://fixed.invalid/second/%d", i)) == 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the second large offer is downloaded in its lanes")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, f.aheadImports(), "the second large offer is not imported ahead")
}

// The ahead worker takes an offer only while no install runs.
func TestPartPrefetchAheadQueueWaitsForInstalls(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	f := newExhaustionFixture(t, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 4}
	t.Cleanup(f.cache.closePartPrefetch)
	f.cache.partInstallStarted()
	f.acceptOffer(t, f.receiver, big)
	time.Sleep(300 * time.Millisecond)
	require.Zero(t, f.transport.total(), "nothing starts while an install runs")
	f.cache.partInstallEnded()
	require.Eventually(t, func() bool { return f.aheadImports() == 1 }, 10*time.Second, 10*time.Millisecond, "the offer is taken once the install ends")
}

// A large offer that reaches the ahead queue after the worker took its last
// offer, as an acceptance racing the worker can, isn't taken: it goes to its
// lanes, to be downloaded only.
func TestPartPrefetchAheadQueueCapHoldsForALateOffer(t *testing.T) {
	first := newSizedChainFixture(t, "first", 64<<10)
	late := newSizedChainFixture(t, "late", 72<<10)
	f := newExhaustionFixture(t, first, late)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 1}
	t.Cleanup(f.cache.closePartPrefetch)
	f.acceptOffer(t, f.receiver, first)
	require.Eventually(t, func() bool { return f.aheadImports() == 1 }, 10*time.Second, 10*time.Millisecond, "the first offer is imported ahead")
	// An install holds the worker while the late offer is accepted as one
	// that saw the cap not yet reached: into the ahead queue.
	f.cache.partInstallStarted()
	p := f.cache.partPrefetcher.Load()
	p.mu.Lock()
	taken := p.aheadTaken
	p.aheadTaken = 0
	p.mu.Unlock()
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "late-row", &transferTestValue{Text: "pending"}), late)
	p.mu.Lock()
	p.aheadTaken = taken
	require.Len(t, p.ahead, 1, "the late offer waits in the ahead queue")
	p.mu.Unlock()
	f.cache.partInstallEnded()
	require.Eventually(t, func() bool {
		return f.transport.count("https://fixed.invalid/late/0") > 0
	}, 10*time.Second, 10*time.Millisecond, "the late offer is downloaded")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, f.aheadImports(), "the late offer is not imported ahead")
}

// aheadOf reports whether a chain with chain's layers is imported or
// importing ahead.
func (f *exhaustionFixture) aheadOf(chain chainFixture) bool {
	p := f.cache.partPrefetcher.Load()
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.aheads {
		if len(a.layers) != len(chain.chain.Layers) {
			continue
		}
		same := true
		for i, layer := range chain.chain.Layers {
			if a.layers[i] != layer.Descriptor.Digest {
				same = false
			}
		}
		if same {
			return true
		}
	}
	return false
}

// An offer whose chain is already imported ahead under another offer is
// skipped, not counted against aheadMax: the worker's next place goes to
// another chain.
func TestPartPrefetchAheadQueueSkipsAChainAlreadyAhead(t *testing.T) {
	a := newSizedChainFixture(t, "a", 96<<10)
	b := newSizedChainFixture(t, "b", 64<<10)
	f := newExhaustionFixture(t, a, b)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 2}
	t.Cleanup(f.cache.closePartPrefetch)
	f.acceptOffer(t, f.receiver, a)
	require.Eventually(t, func() bool { return f.aheadOf(a) }, 10*time.Second, 10*time.Millisecond, "the first chain is imported ahead")
	// Both later offers wait for the worker together: the duplicate of the
	// first chain, larger, and another chain.
	f.cache.partInstallStarted()
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "a-again", &transferTestValue{Text: "pending"}), a)
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "b-row", &transferTestValue{Text: "pending"}), b)
	f.cache.partInstallEnded()
	require.Eventually(t, func() bool { return f.aheadOf(b) }, 10*time.Second, 10*time.Millisecond, "the other chain takes the worker's second place")
}

// An ahead offer whose import ends without importing anything, as when its
// blobs fail to download, gives its place back: the next large offer is
// still imported ahead under a cap of one.
func TestPartPrefetchAheadQueueFailedImportGivesItsPlaceBack(t *testing.T) {
	failed := newSizedChainFixture(t, "failed", 64<<10)
	next := newSizedChainFixture(t, "next", 72<<10)
	f := newExhaustionFixture(t, failed, next)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 1}
	t.Cleanup(f.cache.closePartPrefetch)
	for i := range failed.blobs {
		f.transport.fault(fmt.Sprintf("https://fixed.invalid/failed/%d", i), contentTestFault{status: 500, stallAfter: -1})
	}
	f.acceptOffer(t, f.receiver, failed)
	require.Eventually(t, func() bool {
		lines := f.logs.lines(t, "remote cache part prefetched")
		return len(lines) > 0 && lines[len(lines)-1].fields["outcome"] == "error"
	}, 10*time.Second, 10*time.Millisecond, "the first offer's download fails")
	require.Eventually(t, func() bool {
		p := f.cache.partPrefetcher.Load()
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.aheadCurrent == nil && p.aheadTaken == 0
	}, 10*time.Second, 10*time.Millisecond, "the first offer's place is given back")
	f.acceptOffer(t, persistedListTestResult(t, f.ctx, f.cache, f.srv, "next-row", &transferTestValue{Text: "pending"}), next)
	require.Eventually(t, func() bool { return f.aheadOf(next) }, 10*time.Second, 10*time.Millisecond, "the next large offer is imported ahead")
}

// An ahead offer whose blobs' addresses have expired is renewed, not
// skipped: the job downloads from the renewed addresses and the chain is
// imported ahead.
func TestPartPrefetchAheadQueueRenewsExpiredAddresses(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	f := newExhaustionFixture(t, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallWorkers: 1, smallStreams: 8, budget: 1 << 30, ttl: time.Hour, queue: 8, aheadOffer: 64 << 10, aheadMax: 4}
	t.Cleanup(f.cache.closePartPrefetch)
	bridge := attachTestBridge(t, f.cache.PartContentSource())
	taken := renewalConsumer(t, bridge, func(request *RenewalRequest) RenewalReply {
		addresses := map[digest.Digest]BlobAddress{}
		for i := range big.blobs {
			addresses[big.digest(i)] = BlobAddress{URL: fmt.Sprintf("https://renewed.invalid/big/%d", i)}
		}
		return RenewalReply{ID: request.ID, Chain: request.Chain, Addresses: addresses}
	})
	key, err := partAddressKey(f.address)
	require.NoError(t, err)
	f.attach(t, f.receiver, exhaustionOffer(big, "renewal-key", false))
	f.cache.egraphMu.Lock()
	offer := f.receiver.cacheSharedResult().partOfferLocked(key)
	f.cache.egraphMu.Unlock()
	require.NotNil(t, offer)
	f.cache.partOfferAccepted(f.ctx, f.receiver.cacheSharedResult(), key, offer)
	require.Eventually(t, func() bool { return f.aheadOf(big) }, 10*time.Second, 10*time.Millisecond, "the chain is imported ahead from renewed addresses")
	require.NotEmpty(t, taken(), "the job renewed the addresses")
	require.Positive(t, f.transport.count("https://renewed.invalid/big/0"))
}
