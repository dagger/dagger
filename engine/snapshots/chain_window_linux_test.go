//go:build linux

package snapshots_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/compressutil"
)

// windowFiles is more content blobs than a chain import applied apart looks
// entries ahead, so that a chain's listings are further apart than that.
const windowFiles = 17

// windowLayer builds a layer of windowFiles large files on parent.
func windowLayer(t *testing.T, store *testutil.Store, parent bkcache.ImmutableRef, name string) bkcache.ImmutableRef {
	t.Helper()
	ref, _ := store.BuildWith(t, parent, func(root string) {
		for file := range windowFiles {
			writeExportFile(t, root, fmt.Sprintf("%s/%d.bin", name, file),
				listingBody(fmt.Sprintf("%s file %d", name, file), bkcache.ListingInlineMax+file<<10))
		}
	})
	return ref
}

// listingDigests are the digests of chain's listings, in chain order.
func listingDigests(t *testing.T, chain *bkcache.ExportChain, layers int) []digest.Digest {
	t.Helper()
	var listings []digest.Digest
	for _, layer := range chain.Layers {
		if bkcache.IsListing(layer.Descriptor) {
			listings = append(listings, layer.Descriptor.Digest)
		}
	}
	require.Len(t, listings, layers)
	require.Len(t, chain.Layers, layers*(windowFiles+1))
	return listings
}

// A layer's content blobs don't count against how far ahead a chain import
// applies layers, so listings with many blobs between them apply at once. The
// ones that far ahead hold at most half the decode slots.
func TestImportChainAppliesListingsPastTheirContentsAtOnce(t *testing.T) {
	t.Parallel()
	const layers, slots = 5, 4
	producer := testutil.NewStore(t)
	var top bkcache.ImmutableRef
	for layer := range layers {
		top = windowLayer(t, producer, top, fmt.Sprintf("apart-%d", layer))
	}
	chain := exportChains(t, []bkcache.ImmutableRef{top}, listingsConfig(compression.New(compression.Zstd)))[0]
	listings := listingDigests(t, chain, layers)

	consumer := newDecodeStore(t, true, slots)
	var applying atomic.Int64
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	consumer.BeforeApply = func(ctx context.Context, desc ocispecs.Descriptor) error {
		for _, listing := range listings {
			if desc.Digest == listing {
				applying.Add(1)
				<-release
			}
		}
		return nil
	}
	done := importInBackground(t.Context(), t, consumer, chain, chain.Provider)
	// The layer next to commit, and two of those further ahead: half the
	// slots.
	const want = 1 + slots/2
	require.Eventually(t, func() bool { return applying.Load() >= want }, 30*time.Second, 10*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	require.EqualValues(t, want, applying.Load())
	unblock()
	require.NoError(t, awaitImport(t, done).err)
}

// A chain import applied apart fetches no more blobs at once than it did
// when it looked only chainAheadWindow entries ahead, however many content
// blobs its window now holds.
func TestImportChainBoundsTheContentBlobsFetchedAtOnce(t *testing.T) {
	t.Parallel()
	// The entries fetching their own blobs, and the downloads ahead of them.
	const own, ahead = 17, 16
	producer := testutil.NewStore(t)
	var top bkcache.ImmutableRef
	for layer := range 4 {
		top = windowLayer(t, producer, top, fmt.Sprintf("bound-%d", layer))
	}
	chain := exportChains(t, []bkcache.ImmutableRef{top}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Greater(t, len(chain.Layers), own+ahead+windowFiles)

	consumer := newDecodeStore(t, true, compressutil.DecodeSlots)
	var reading atomic.Int64
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	provider := &testutil.Provider{InfoReaderProvider: chain.Provider}
	provider.BeforeRead = func(ctx context.Context, _ ocispecs.Descriptor) error {
		reading.Add(1)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	done := importInBackground(t.Context(), t, consumer, chain, provider)
	require.Eventually(t, func() bool { return reading.Load() >= own }, 30*time.Second, 10*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	require.LessOrEqual(t, reading.Load(), int64(own+ahead))
	unblock()
	require.NoError(t, awaitImport(t, done).err)
}

// Two imports of chains that share a long prefix take its layers' locks in
// turn. Entries of one that wait for the other's locks hold places to fetch
// with, and neither import stops the other: the second applies its own layer
// while the first is held in the prefix's first.
func TestImportChainsSharingALongPrefixBothFinish(t *testing.T) {
	t.Parallel()
	producer := testutil.NewStore(t)
	lower := windowLayer(t, producer, nil, "shared-0")
	shared := windowLayer(t, producer, lower, "shared-1")
	a := windowLayer(t, producer, shared, "only-a")
	b := windowLayer(t, producer, shared, "only-b")
	chains := exportChains(t, []bkcache.ImmutableRef{a, b}, listingsConfig(compression.New(compression.Zstd)))
	listingsA := listingDigests(t, chains[0], 3)
	listingsB := listingDigests(t, chains[1], 3)

	consumer := newDecodeStore(t, true, 16)
	held, appliedB := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var first, second sync.Once
	consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
		switch desc.Digest {
		case listingsA[0]:
			first.Do(func() { close(held) })
			<-release
		case listingsB[2]:
			second.Do(func() { close(appliedB) })
		}
		return nil
	}
	doneA := importInBackground(t.Context(), t, consumer, chains[0], chains[0].Provider)
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the first import applied nothing")
	}
	doneB := importInBackground(t.Context(), t, consumer, chains[1], chains[1].Provider)
	select {
	case <-appliedB:
	case <-time.After(30 * time.Second):
		t.Error("the second import didn't apply its own layer")
	}
	unblock()
	require.NoError(t, awaitImport(t, doneA).err)
	require.NoError(t, awaitImport(t, doneB).err)
}
