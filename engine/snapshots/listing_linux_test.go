package snapshots_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// listingsConfig exports listings, compressed as comp.
func listingsConfig(comp compression.Config) config.RefConfig {
	return config.RefConfig{Compression: comp, Listings: true}
}

// listingBody is n bytes of text that compresses, different for each seed.
func listingBody(seed string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%s line %d of a file that is long enough to keep\n", seed, i*7919%104729)
	}
	return b.String()[:n]
}

// randomBody is n bytes that don't compress, different for each seed.
func randomBody(seed byte, n int) string {
	var key [32]byte
	key[0] = seed
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(key).Read(b)
	return string(b)
}

// chainKinds names each of a chain's entries: a listing, a content blob or
// a tar.
func chainKinds(chain *bkcache.ExportChain) []string {
	kinds := make([]string, len(chain.Layers))
	for i, layer := range chain.Layers {
		switch {
		case bkcache.IsListing(layer.Descriptor):
			kinds[i] = "listing"
		case bkcache.IsContent(layer.Descriptor):
			kinds[i] = "content"
		default:
			kinds[i] = "tar"
		}
	}
	return kinds
}

// listingsTree builds two layers whose large files share one body three
// times over, across both layers, beside one large file of its own and
// small files.
func listingsTree(t *testing.T, store *testutil.Store, shared, own string) (a, ab bkcache.ImmutableRef) {
	t.Helper()
	a, _ = store.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "a/shared-1.bin", shared)
		writeExportFile(t, root, "a/shared-2.bin", shared)
		writeExportFile(t, root, "a/small.txt", "small a")
	})
	ab, _ = store.BuildWith(t, a, func(root string) {
		writeExportFile(t, root, "b/own.bin", own)
		writeExportFile(t, root, "b/shared-3.bin", shared)
		writeExportFile(t, root, "b/small.txt", "small b")
	})
	return a, ab
}

// An export of listings carries each large file's bytes once in a chain,
// however many files and layers hold them: each content blob goes before the
// first listing that names it, so the chain's prefix for each snapshot holds
// everything its layers need, and the chain imports back whole and by
// prefix. An export of tars carries the same layers as tars.
func TestExportChainListingsCarryEachContentOnce(t *testing.T) {
	t.Parallel()
	shared, own := listingBody("shared", bkcache.ListingInlineMax+36<<10), listingBody("own", bkcache.ListingInlineMax+26<<10)
	for _, comp := range []compression.Type{compression.Uncompressed, compression.Zstd} {
		t.Run(comp.String(), func(t *testing.T) {
			t.Parallel()
			producer := testutil.NewStore(t)
			a, ab := listingsTree(t, producer, shared, own)
			chain := exportChains(t, []bkcache.ImmutableRef{ab}, listingsConfig(compression.New(comp)))[0]
			require.Equal(t, []string{"content", "listing", "content", "listing"}, chainKinds(chain))
			require.Equal(t, 2, chain.Prefixes[a.SnapshotID()])
			require.Equal(t, 4, chain.Prefixes[ab.SnapshotID()])
			require.Equal(t, 2, chain.Stats.Layers)
			require.Equal(t, 2, chain.Stats.Listings)
			require.Equal(t, 2, chain.Stats.Contents)
			var carried int64
			for _, layer := range chain.Layers {
				carried += layer.Descriptor.Size
			}
			if comp == compression.Uncompressed {
				require.Less(t, carried, int64(len(shared)+len(own)+64<<10), "the shared body is carried once")
			}

			imported := importChain(t, testutil.NewStore(t), supplied(chain, chain.Provider))
			for name, want := range map[string]string{
				"a/shared-1.bin": shared, "a/shared-2.bin": shared, "a/small.txt": "small a",
				"b/own.bin": own, "b/shared-3.bin": shared, "b/small.txt": "small b",
			} {
				testutil.CheckFile(t, imported, name, want)
			}

			prefix := importChain(t, testutil.NewStore(t), &bkcache.ExportChain{Layers: chain.Layers[:chain.Prefixes[a.SnapshotID()]], Provider: chain.Provider})
			testutil.CheckFile(t, prefix, "a/shared-1.bin", shared)
			testutil.CheckFile(t, prefix, "a/small.txt", "small a")

			tars := exportChains(t, []bkcache.ImmutableRef{ab}, config.RefConfig{Compression: compression.New(comp)})[0]
			require.Equal(t, []string{"tar", "tar"}, chainKinds(tars), "an export of tars builds the layers' tars")
		})
	}
}

// A content blob that the store already holds, because an earlier export of
// the layers below put it there, is compressed again and committed as the blob
// it already was, unless the engine knows the blob by its file's digest, as it
// does a zstd blob. The export that compresses again counts those blobs, with
// the size of their blobs and of the files they hold, and counts none of the
// blobs it made new. An export that finds the blob counts it as a memo hit,
// and its blob is not computed: the layer below carried it, and the export
// that compressed it again computed it.
func TestExportChainCountsContentsItCompressedAgain(t *testing.T) {
	t.Parallel()
	shared, own := listingBody("shared", bkcache.ListingInlineMax+36<<10), listingBody("own", bkcache.ListingInlineMax+26<<10)
	for _, comp := range []compression.Type{compression.Uncompressed, compression.Zstd} {
		t.Run(comp.String(), func(t *testing.T) {
			t.Parallel()
			producer := testutil.NewStore(t)
			a, _ := producer.BuildWith(t, nil, func(root string) {
				writeExportFile(t, root, "a/shared.bin", shared)
			})
			ab, _ := producer.BuildWith(t, a, func(root string) {
				writeExportFile(t, root, "b/shared.bin", shared)
				writeExportFile(t, root, "b/own.bin", own)
			})
			cfg := listingsConfig(compression.New(comp))

			first := exportChains(t, []bkcache.ImmutableRef{a}, cfg)[0]
			require.Equal(t, []string{"content", "listing"}, chainKinds(first))
			require.Equal(t, 1, first.Stats.LayersDiffed)
			require.Zero(t, first.Stats.RecompressedContents, "every blob of the first export is new")
			require.Zero(t, first.Stats.RecompressedBlobBytes)
			require.Zero(t, first.Stats.RecompressedRawBytes)

			second := exportChains(t, []bkcache.ImmutableRef{ab}, cfg)[0]
			require.Equal(t, 1, second.Stats.LayersReused, "the layer below is the first export's")
			require.Equal(t, 1, second.Stats.LayersDiffed)
			require.Equal(t, []string{"content", "listing", "content", "listing"}, chainKinds(second))
			require.Equal(t, first.Layers[0].Descriptor.Digest, second.Layers[0].Descriptor.Digest)
			require.False(t, second.Layers[1].Computed, "the layer below is the first export's")
			require.True(t, second.Layers[2].Computed, "the layer's own content was compressed")
			require.True(t, second.Layers[3].Computed)
			if comp == compression.Zstd {
				require.Zero(t, second.Stats.RecompressedContents, "the shared content's blob was found")
				require.Equal(t, 1, second.Stats.MemoHitContents)
				require.Equal(t, first.Layers[0].Descriptor.Size, second.Stats.MemoHitBlobBytes, "the size of the shared content's blob")
				require.EqualValues(t, len(shared), second.Stats.MemoHitRawBytes, "the size of the shared file")
				require.False(t, second.Layers[0].Computed, "the layer that held the shared file did not compress it again")
				return
			}
			require.Zero(t, second.Stats.MemoHitContents, "a blob that is not zstd is not found by its file's digest")
			require.Equal(t, 1, second.Stats.RecompressedContents, "the shared content was compressed again, the layer's own was not")
			require.Equal(t, first.Layers[0].Descriptor.Size, second.Stats.RecompressedBlobBytes, "the size of the shared content's blob")
			require.EqualValues(t, len(shared), second.Stats.RecompressedRawBytes, "the size of the shared file")
			require.True(t, second.Layers[0].Computed, "the layer that held the shared file did not compress it again, the layer above did")
		})
	}
}

// An engine that imported a chain from the remote cache doesn't compress a
// file the chain's layers hold again: a layer it builds with the same file, one
// small enough to be held in memory and one large enough to be read as a
// stream, names the blobs it imported, and the export writes nothing for them
// to the content store but the layer's listing.
func TestExportChainDoesNotCompressContentTheEngineImported(t *testing.T) {
	t.Parallel()
	small, large := randomBody(1, bkcache.ListingInlineMax+44<<10), randomBody(2, 9<<20)
	cfg := listingsConfig(compression.New(compression.Zstd))

	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	a, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "a/small.bin", small)
		writeExportFile(t, root, "a/large.bin", large)
	})
	first := exportChains(t, []bkcache.ImmutableRef{a}, cfg)[0]
	require.Equal(t, []string{"content", "content", "listing"}, chainKinds(first))
	require.Zero(t, first.Stats.RecompressedContents)
	importChain(t, consumer, supplied(first, first.Provider))

	b, _ := consumer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "b/large.bin", large)
		writeExportFile(t, root, "b/small.bin", small)
		writeExportFile(t, root, "b/note.txt", "a file of its own")
	})
	var written atomic.Int64
	consumer.BeforeWrite = func(p []byte) error {
		written.Add(int64(len(p)))
		return nil
	}
	second := exportChains(t, []bkcache.ImmutableRef{b}, cfg)[0]
	require.Equal(t, []string{"content", "content", "listing"}, chainKinds(second))
	require.ElementsMatch(t, []digest.Digest{first.Layers[0].Descriptor.Digest, first.Layers[1].Descriptor.Digest},
		[]digest.Digest{second.Layers[0].Descriptor.Digest, second.Layers[1].Descriptor.Digest}, "the blobs it imported")
	require.Zero(t, second.Stats.RecompressedContents, "no content the store held was compressed")
	require.Less(t, written.Load(), int64(1<<20), "the export wrote its listing, and no content")
	require.False(t, second.Layers[0].Computed || second.Layers[1].Computed, "no content blob was computed")
	require.True(t, second.Layers[2].Computed, "the listing was")
	require.Equal(t, 2, second.Stats.MemoHitContents)
	require.Equal(t, first.Layers[0].Descriptor.Size+first.Layers[1].Descriptor.Size, second.Stats.MemoHitBlobBytes)
	require.EqualValues(t, len(small)+len(large), second.Stats.MemoHitRawBytes)
	require.Zero(t, second.Stats.MemoUnopened, "the streamed file was hashed from its snapshot")
	require.Zero(t, second.Stats.MemoMismatch)
	testutil.CheckFile(t, importChain(t, testutil.NewStore(t), supplied(second, second.Provider)), "b/note.txt", "a file of its own")
}

// trackListingWriters makes each listing writer that the store opens wait, up
// to wait, until want of them have been open at once, and returns the most
// that were. A layer's diff opens its listing before it writes the layer's tar,
// whichever differ computes it, so this sees the layers build at once where
// trackDiffs does not.
func trackListingWriters(store *testutil.Store, want int64, wait time.Duration) *atomic.Int64 {
	hook, peak := overlapHook(want, wait)
	store.BeforeWriter = func(ctx context.Context, desc ocispecs.Descriptor) error {
		if desc.MediaType != bkcache.MediaTypeListingZstd {
			return nil
		}
		return hook(ctx)
	}
	return peak
}

// One file in two layers of an export is compressed once, whether it is held
// in memory or streamed, when the export builds both layers at once: the layer
// that reaches the file second takes the blob the first makes.
func TestExportChainCompressesAFileOnceAcrossItsLayers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		size    int
		checked int
	}{
		{"held", bkcache.ListingInlineMax + 44<<10, 0},
		{"streamed", 9 << 20, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			body := randomBody(3, c.size)
			producer := testutil.NewStore(t)
			a, _ := producer.BuildWith(t, nil, func(root string) {
				writeExportFile(t, root, "a/x.bin", body)
			})
			ab, _ := producer.BuildWith(t, a, func(root string) {
				writeExportFile(t, root, "b/x.bin", body)
			})
			var written atomic.Int64
			producer.BeforeWrite = func(p []byte) error {
				written.Add(int64(len(p)))
				return nil
			}
			cfg := listingsConfig(compression.New(compression.Zstd))
			cfg.Builds = config.LayerBuilds{Workers: 2}
			peak := trackListingWriters(producer, 2, 5*time.Second)
			chain := exportChains(t, []bkcache.ImmutableRef{ab}, cfg)[0]
			require.EqualValues(t, 2, peak.Load(), "the two layers were built at once")
			require.Equal(t, []string{"content", "listing", "listing"}, chainKinds(chain))
			require.Equal(t, 2, chain.Stats.LayersDiffed)
			require.Equal(t, 1, chain.Stats.MemoHitContents, "one of the layers found the blob the other made")
			require.EqualValues(t, c.size, chain.Stats.MemoHitRawBytes)
			require.Zero(t, chain.Stats.RecompressedContents)
			require.Equal(t, c.checked, chain.Stats.MemoChecked, "a streamed file is compressed once, and checked once")
			require.Zero(t, chain.Stats.MemoMismatch)
			require.Less(t, written.Load(), int64(c.size)+1<<20, "the file's blob was written once")
			require.True(t, chain.Layers[0].Computed, "the export compressed the blob")
			testutil.CheckFile(t, importChain(t, testutil.NewStore(t), supplied(chain, chain.Provider)), "b/x.bin", body)
		})
	}
}

// A blob that the engine remembers by its file's digest, and that its store no
// longer holds, is compressed again: the export that wants it does not name a
// blob that is not there, and does not fail.
func TestExportChainCompressesAFileWhoseBlobWasCollected(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		size int
	}{
		{"held", bkcache.ListingInlineMax + 44<<10},
		{"streamed", 9 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			body := randomBody(4, c.size)
			cfg := listingsConfig(compression.New(compression.Zstd))
			producer := testutil.NewStore(t)
			a, _ := producer.BuildWith(t, nil, func(root string) {
				writeExportFile(t, root, "a/x.bin", body)
			})
			other, _ := producer.BuildWith(t, nil, func(root string) {
				writeExportFile(t, root, "c/x.bin", body)
			})
			first, err := bkcache.ExportChains(ctx, []bkcache.ImmutableRef{a}, nil, cfg)
			require.NoError(t, err)
			blob := first[0].Layers[0].Descriptor.Digest
			require.NoError(t, first[0].Release(ctx))
			require.NoError(t, producer.DB.ContentStore().Delete(namespaces.WithNamespace(ctx, testutil.Namespace), blob))
			_, err = producer.Content.Info(ctx, blob)
			require.Error(t, err, "the blob is collected")

			second := exportChains(t, []bkcache.ImmutableRef{other}, cfg)[0]
			require.Equal(t, []string{"content", "listing"}, chainKinds(second))
			require.Equal(t, blob, second.Layers[0].Descriptor.Digest, "the blob is the one it was")
			require.Zero(t, second.Stats.MemoHitContents)
			require.Zero(t, second.Stats.RecompressedContents)
			require.True(t, second.Layers[0].Computed)
			testutil.CheckFile(t, importChain(t, testutil.NewStore(t), supplied(second, second.Provider)), "c/x.bin", body)
		})
	}
}

// A file under 256 KiB stays in its layer's listing, and only a larger one
// gets a content blob of its own: a content blob costs an engine a content
// commit and a lease entry, under its metadata store's one writer, and on
// real layers files under 256 KiB were four fifths of chains' content blobs
// for a tenth of what storing each file once saved.
func TestExportChainListingKeepsFilesUnder256KiB(t *testing.T) {
	t.Parallel()
	producer := testutil.NewStore(t)
	ref, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "data/mid.bin", listingBody("mid", 200<<10))
		writeExportFile(t, root, "data/large.bin", listingBody("large", 300<<10))
	})
	chain := exportChains(t, []bkcache.ImmutableRef{ref}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Equal(t, []string{"content", "listing"}, chainKinds(chain), "only the file of 256 KiB or more has a content blob")
	imported := importChain(t, testutil.NewStore(t), supplied(chain, chain.Provider))
	testutil.CheckFile(t, imported, "data/mid.bin", listingBody("mid", 200<<10))
	testutil.CheckFile(t, imported, "data/large.bin", listingBody("large", 300<<10))
}

// An import says how many regular files the listings it applied held, and
// their bytes, whether a file's body was in the listing or a content blob:
// what the apply created, beside the time it took. A directory or a symlink
// is no file.
func TestImportChainCountsTheFilesItsListingsHeld(t *testing.T) {
	t.Parallel()
	large := listingBody("large", bkcache.ListingInlineMax+10<<10)
	producer := testutil.NewStore(t)
	a, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "d/one.txt", "one")
		writeExportFile(t, root, "d/e/two.txt", "two!")
		require.NoError(t, os.Symlink("one.txt", filepath.Join(root, "d/link")))
	})
	ab, _ := producer.BuildWith(t, a, func(root string) {
		writeExportFile(t, root, "f/large.bin", large)
	})
	chain := exportChains(t, []bkcache.ImmutableRef{ab}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Equal(t, []string{"listing", "content", "listing"}, chainKinds(chain))
	for _, engineApplier := range []bool{false, true} {
		t.Run(fmt.Sprintf("engine applier %t", engineApplier), func(t *testing.T) {
			t.Parallel()
			consumer := testutil.NewOverlayStore(t)
			if engineApplier {
				consumer.UseEngineApplier(t)
			}
			timing := &bkcache.ImportTiming{}
			imported := &bkcache.ExportChain{Layers: chain.Layers, Provider: chain.Provider, Timing: timing}
			importChain(t, consumer, imported)
			require.EqualValues(t, 3, timing.Files, "one.txt, two.txt and large.bin")
			require.EqualValues(t, len("one")+len("two!")+len(large), timing.FileBytes)
		})
	}
}

// Correctness never rests on two engines compressing a file to the same
// bytes: one file's bytes, compressed two ways, are two content blobs and
// two listings, and both chains install, into one store or each into its
// own. All that is lost is that the store keeps the bytes twice.
func TestImportChainListingsOfOneFileCompressedTwoWays(t *testing.T) {
	t.Parallel()
	body := listingBody("one file", bkcache.ListingInlineMax+136<<10)
	build := func(level *int) *bkcache.ExportChain {
		producer := testutil.NewStore(t)
		ref, _ := producer.BuildWith(t, nil, func(root string) {
			writeExportFile(t, root, "data/one.bin", body)
			writeExportFile(t, root, "data/small.txt", "small")
		})
		comp := compression.New(compression.Zstd)
		if level != nil {
			comp = comp.SetLevel(*level)
		}
		return exportChains(t, []bkcache.ImmutableRef{ref}, listingsConfig(comp))[0]
	}
	fastest := 1
	first, second := build(nil), build(&fastest)
	require.Equal(t, []string{"content", "listing"}, chainKinds(first))
	require.Equal(t, []string{"content", "listing"}, chainKinds(second))
	require.NotEqual(t, first.Layers[0].Descriptor.Digest, second.Layers[0].Descriptor.Digest, "the file is two content blobs")
	require.NotEqual(t, first.Layers[1].Descriptor.Digest, second.Layers[1].Descriptor.Digest, "and two listings")

	shared := testutil.NewStore(t)
	for _, chain := range []*bkcache.ExportChain{first, second} {
		ref := importChain(t, shared, supplied(chain, chain.Provider))
		testutil.CheckFile(t, ref, "data/one.bin", body)
		testutil.CheckFile(t, ref, "data/small.txt", "small")
		alone := importChain(t, testutil.NewStore(t), supplied(chain, chain.Provider))
		testutil.CheckFile(t, alone, "data/one.bin", body)
	}
}

// On overlayfs a chain of listings applies its layers at once, each rebuilt
// from its listing and contents, by containerd's applier and the engine's,
// whether the chain's blobs come from a provider or arrive by Await.
func TestImportChainOverlayListings(t *testing.T) {
	t.Parallel()
	shared, own := listingBody("shared", bkcache.ListingInlineMax+36<<10), listingBody("own", bkcache.ListingInlineMax+26<<10)
	producer := testutil.NewStore(t)
	_, ab := listingsTree(t, producer, shared, own)
	chain := exportChains(t, []bkcache.ImmutableRef{ab}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Equal(t, []string{"content", "listing", "content", "listing"}, chainKinds(chain))
	want := map[string]string{
		"a":              "dir 755",
		"a/shared-1.bin": "file 640 " + shared,
		"a/shared-2.bin": "file 640 " + shared,
		"a/small.txt":    "file 640 small a",
		"b":              "dir 755",
		"b/own.bin":      "file 640 " + own,
		"b/shared-3.bin": "file 640 " + shared,
		"b/small.txt":    "file 640 small b",
	}
	for _, engineApplier := range []bool{false, true} {
		for _, await := range []bool{false, true} {
			t.Run(fmt.Sprintf("engine applier %t, await %t", engineApplier, await), func(t *testing.T) {
				t.Parallel()
				consumer := testutil.NewOverlayStore(t)
				if engineApplier {
					consumer.UseEngineApplier(t)
				}
				imported := supplied(chain, chain.Provider)
				if await {
					imported = &bkcache.ExportChain{Layers: chain.Layers, Await: func(ctx context.Context, desc ocispecs.Descriptor) error {
						data, err := content.ReadBlob(ctx, chain.Provider, desc)
						if err != nil {
							return err
						}
						return content.WriteBlob(ctx, consumer.Content, "awaited-"+desc.Digest.Encoded(), bytes.NewReader(data), desc)
					}}
				}
				ref := importChain(t, consumer, imported)
				tree := testutil.OverlayTree(t, ref)
				for name, entry := range want {
					require.Equal(t, entry, tree[name], name)
				}
				requireParents(t, consumer, ref, 2)
			})
		}
	}
}

// countOpens counts the content readers store's manager opens from now on,
// and returns how many it has opened for a layer's blob.
func countOpens(store *testutil.Store) func(bkcache.ExportLayer) int {
	var mu sync.Mutex
	opens := map[digest.Digest]int{}
	store.BeforeReaderAt = func(_ context.Context, desc ocispecs.Descriptor) {
		mu.Lock()
		defer mu.Unlock()
		opens[desc.Digest]++
	}
	return func(layer bkcache.ExportLayer) int {
		mu.Lock()
		defer mu.Unlock()
		return opens[layer.Descriptor.Digest]
	}
}

// A layer applied apart reads its listing once, for its apply, when the import
// has fetched every content blob the chain carries before it. A layer imported
// in order reads it first for the blobs it names, as does one the chain
// carries a blob before that the import didn't fetch, such as one before a
// layer the engine had already: it fetches that blob then.
func TestImportChainReadsAListingTwiceOnlyForABlobItMayMiss(t *testing.T) {
	t.Parallel()
	shared, own := listingBody("read once shared", bkcache.ListingInlineMax+36<<10), listingBody("read once own", bkcache.ListingInlineMax+26<<10)
	producer := testutil.NewStore(t)
	a, ab := listingsTree(t, producer, shared, own)
	chain := exportChains(t, []bkcache.ImmutableRef{ab}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Equal(t, []string{"content", "listing", "content", "listing"}, chainKinds(chain))
	files := map[string]string{"a/shared-1.bin": shared, "b/own.bin": own, "b/shared-3.bin": shared}
	for _, mode := range decodeStores {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			reads := 2
			if mode.apart {
				reads = 1
			}
			t.Run("every blob fetched", func(t *testing.T) {
				t.Parallel()
				consumer := newDecodeStore(t, mode.apart, 2)
				opens := countOpens(consumer)
				// The upper layer's own blob arrives once the lower listing
				// applies, and so once the blob the two share is in: the
				// upper listing doesn't wait for that one.
				lower := make(chan struct{})
				var once sync.Once
				consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
					if desc.Digest == chain.Layers[1].Descriptor.Digest {
						once.Do(func() { close(lower) })
					}
					return nil
				}
				provider := newGatedProvider(chain, chain.Layers[2].Descriptor.Digest.String(), nil, lower)
				ref := importChain(t, consumer, supplied(chain, provider))
				require.Equal(t, reads, opens(chain.Layers[1]), "reads of the lower listing")
				require.Equal(t, reads, opens(chain.Layers[3]), "reads of the upper listing")
				requireDecodeTree(t, mode.apart, ref, files)
			})
			t.Run("a blob before a held layer", func(t *testing.T) {
				t.Parallel()
				consumer := newDecodeStore(t, mode.apart, 2)
				// The layer the engine has came as a tar, so the blob the
				// chain carries before its listing was never fetched.
				held := exportChain(t, a)
				importChain(t, consumer, supplied(held, held.Provider))
				opens := countOpens(consumer)
				ref := importChain(t, consumer, supplied(chain, chain.Provider))
				require.Equal(t, 2, opens(chain.Layers[3]), "reads of the upper listing")
				requireDecodeTree(t, mode.apart, ref, files)
			})
		})
	}
}

// A listing naming a blob its chain never carried, which no exporter writes,
// is read first where its layer imports in order, and the blob fetched. A
// layer applied apart finds it missing in its apply, which fails as the
// chain's content: the chain is unusable, and no more than that.
func TestImportChainListingOfABlobItsChainNeverCarried(t *testing.T) {
	t.Parallel()
	body := listingBody("never carried", bkcache.ListingInlineMax+46<<10)
	producer := testutil.NewStore(t)
	ref, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "data.bin", body)
	})
	whole := exportChains(t, []bkcache.ImmutableRef{ref}, listingsConfig(compression.New(compression.Zstd)))[0]
	require.Equal(t, []string{"content", "listing"}, chainKinds(whole))
	chain := &bkcache.ExportChain{Layers: whole.Layers[1:]}
	for _, mode := range decodeStores {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			consumer := newDecodeStore(t, mode.apart, 2)
			imported, err := consumer.Manager.ImportChain(context.Background(), supplied(chain, whole.Provider))
			if !mode.apart {
				require.NoError(t, err)
				require.NoError(t, imported.Release(context.Background()))
				return
			}
			var contentErr *bkcache.ChainContentError
			require.ErrorAs(t, err, &contentErr)
			require.Equal(t, "apply", contentErr.Stage)
			require.Equal(t, chain.Layers[0].Descriptor.Digest, contentErr.Layer)
		})
	}
}

// A listing doesn't wait for a blob only an earlier listing names: it is read
// for the ones it does name, and applies while the other's download is held.
func TestImportChainAppliesAListingWhileAnEarlierOnesBlobDownloads(t *testing.T) {
	t.Parallel()
	producer := testutil.NewStore(t)
	chain, files := decodeChain(t, producer, "held-blob", 2)
	consumer := newDecodeStore(t, true, 2)
	upper := chain.Layers[len(chain.Layers)-1].Descriptor.Digest
	applied := make(chan struct{})
	var once sync.Once
	consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == upper {
			once.Do(func() { close(applied) })
		}
		return nil
	}
	release := make(chan struct{})
	provider := newGatedProvider(chain, chain.Layers[0].Descriptor.Digest.String(), nil, release)
	var ref bkcache.ImmutableRef
	var err error
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(done)
		ref, err = consumer.Manager.ImportChain(ctx, supplied(chain, provider))
	}()
	select {
	case <-applied:
	case <-time.After(30 * time.Second):
		t.Error("the upper listing waited for the lower one's blob")
	}
	close(release)
	<-done
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ref.Release(context.Background())) })
	requireDecodeTree(t, true, ref, files)
}
