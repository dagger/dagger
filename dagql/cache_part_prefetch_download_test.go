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
// size bytes, so its blobs are at least that large, and the tag's: chains of
// other tags share none of its blobs.
func newSizedChainFixture(t *testing.T, tag string, size int) chainFixture {
	t.Helper()
	ctx := context.Background()
	store := testutil.NewStore(t)
	lower, _ := store.Build(t, nil, "lower.txt", tag+strings.Repeat("l", size))
	upper, _ := store.Build(t, lower, "upper.txt", tag+strings.Repeat("u", size))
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

// A job of the large lane has at most largeRequests range requests in flight
// at once, however many streams its blob's reader has, and partStreams when
// the configuration gives none.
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
			f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, largeRequests: tc.requests, ttl: time.Hour}
			t.Cleanup(f.cache.closePartPrefetch)
			hold := make(chan struct{})
			defer close(hold)
			for i := range large.blobs {
				f.transport.fault(fmt.Sprintf("https://fixed.invalid/large/%d", i), contentTestFault{stallAfter: -1, hold: hold})
			}
			f.planOffer(t, f.receiver, large)
			first := "https://fixed.invalid/large/0"
			require.Eventually(t, func() bool { return f.transport.count(first) == tc.want }, 10*time.Second, 10*time.Millisecond, "the job's requests are made")
			require.Never(t, func() bool { return f.transport.count(first) > tc.want }, 300*time.Millisecond, 10*time.Millisecond, "no request past the bound is made while they are held")
		})
	}
}

// planOffer attaches chain's offer to row and plans it, as the plan names
// a part that an offer serves.
func (f *exhaustionFixture) planOffer(t *testing.T, row AnyResult, chain chainFixture) {
	t.Helper()
	key, err := partAddressKey(f.address)
	require.NoError(t, err)
	f.attach(t, row, exhaustionOffer(chain, "", true))
	f.cache.egraphMu.Lock()
	offer := row.cacheSharedResult().partOfferLocked(key)
	f.cache.egraphMu.Unlock()
	require.NotNil(t, offer)
	f.cache.partOfferPlanned(f.ctx, row.cacheSharedResult(), key, offer)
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
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, ttl: time.Hour}
	t.Cleanup(f.cache.closePartPrefetch)
	first, next := "https://fixed.invalid/large/0", "https://fixed.invalid/large/1"
	// The first blob's bodies never deliver, and the response to its last
	// chunk is held.
	f.transport.fault(first, contentTestFault{stallAfter: 0})
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	f.transport.holdRange(fmt.Sprintf("bytes=%d-%d", 2*chunk, size-1), hold)
	f.planOffer(t, f.receiver, large)
	require.Eventually(t, func() bool { return f.transport.count(first) == 3 }, 10*time.Second, 10*time.Millisecond, "the blob's three chunks are requested")
	require.Never(t, func() bool { return f.transport.count(next) > 0 }, 300*time.Millisecond, 10*time.Millisecond, "the next blob starts while the last chunk has no response")
	release()
	require.Eventually(t, func() bool { return f.transport.count(next) > 0 }, 10*time.Second, 10*time.Millisecond, "the next blob starts at the response, though the first blob's bodies are held")
}

// A planned offer whose blobs are already in the content store is still
// applied ahead: its blobs are held, though nothing is downloaded, and its
// chain is imported.
func TestPlannedPartAppliesStoredBlobs(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	f := newExhaustionFixture(t, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallStreams: 8, ttl: time.Hour}
	t.Cleanup(f.cache.closePartPrefetch)
	for i, layer := range big.chain.Layers {
		require.NoError(t, content.WriteBlob(f.ctx, f.store.Content, fmt.Sprintf("stored-%d", i), bytes.NewReader(big.blobs[i]), layer.Descriptor))
	}
	f.planOffer(t, f.receiver, big)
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

// A planned offer whose blobs' addresses have expired is renewed, not
// skipped: the job downloads from the renewed addresses and the chain is
// imported ahead.
func TestPlannedPartRenewsExpiredAddresses(t *testing.T) {
	big := newSizedChainFixture(t, "big", 64<<10)
	f := newExhaustionFixture(t, big)
	f.cache.partPrefetchConfig = &partPrefetchConfig{largeBlob: 1, workers: 1, smallStreams: 8, ttl: time.Hour}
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
	f.cache.partOfferPlanned(f.ctx, f.receiver.cacheSharedResult(), key, offer)
	require.Eventually(t, func() bool { return f.aheadOf(big) }, 10*time.Second, 10*time.Millisecond, "the chain is imported ahead from renewed addresses")
	require.NotEmpty(t, taken(), "the job renewed the addresses")
	require.Positive(t, f.transport.count("https://renewed.invalid/big/0"))
}
