package snapshots_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/labels"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/klauspost/compress/zstd"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// fileBytes is n bytes that no other file of the test holds.
func fileBytes(chain, layer, file, n int) string {
	var key [32]byte
	binary.LittleEndian.PutUint32(key[0:], uint32(chain))
	binary.LittleEndian.PutUint32(key[4:], uint32(layer))
	binary.LittleEndian.PutUint32(key[8:], uint32(file))
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(key).Read(b)
	return string(b)
}

// layerFiles is the files of one layer of one chain, by path: many small ones,
// on both sides of the pooled buffer sizes, and two large ones, of the sizes
// around what a listing inlines and what a worker writes.
func layerFiles(chain, layer int) map[string]string {
	small := []int{0, 1, 100, 4095, 4096, 4097, 8191, 8193, 16<<10 + 1, 32<<10 - 1, 32<<10 + 1}
	large := []int{64<<10 + 1, 128<<10 + 1, bkcache.ListingInlineMax - 1, bkcache.ListingInlineMax, bkcache.ListingInlineMax + 1, 512<<10 + 1, 1<<20 - 1, 1 << 20, 1<<20 + 1}
	files := map[string]string{}
	for i := range 20 * len(small) {
		files[fmt.Sprintf("layer%d/small%03d", layer, i)] = fileBytes(chain, layer, i, small[i%len(small)])
	}
	for i := range 2 {
		n := large[(chain*3+layer*2+i)%len(large)]
		files[fmt.Sprintf("layer%d/large%d", layer, i)] = fileBytes(chain, layer, 1000+i, n)
	}
	return files
}

// truncatedZstdLayer writes to store a zstd layer whose blob ends halfway.
func truncatedZstdLayer(t *testing.T, store *testutil.Store) *bkcache.ExportChain {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for name, body := range layerFiles(100, 0) {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, ModTime: testutil.FileTime, Typeflag: tar.TypeReg, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	var whole bytes.Buffer
	zw, err := zstd.NewWriter(&whole)
	require.NoError(t, err)
	_, err = zw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	blob := whole.Bytes()[:whole.Len()/2]
	desc := ocispecs.Descriptor{
		MediaType:   ocispecs.MediaTypeImageLayerZstd,
		Digest:      digest.FromBytes(blob),
		Size:        int64(len(blob)),
		Annotations: map[string]string{labels.LabelUncompressed: digest.FromBytes(raw.Bytes()).String()},
	}
	require.NoError(t, content.WriteBlob(context.Background(), store.Content, "cut-layer", bytes.NewReader(blob), desc))
	return &bkcache.ExportChain{Layers: []bkcache.ExportLayer{{Descriptor: desc}}}
}

// Chains import at once, their layers applied apart, from tars, from listings
// and from packs read by ranges, beside a layer whose blob ends halfway. An
// import reads files into reused buffers and copies them through others, so
// every file must hold its own bytes and no other's. The layer file workers
// are slowed, so that files wait in their buffers while the next are read: a
// buffer given back before its file is written is then read over. The test
// does not run in parallel, as the workers it slows are every test's.
func TestImportChainsAtOnceKeepEveryFile(t *testing.T) {
	bkcache.SlowWorkers(t)
	ctx := context.Background()
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	// The engine's applier is what reads files into the reused buffers.
	consumer.UseEngineApplier(t)
	const chains, layers = 6, 3
	zstdTars := config.RefConfig{Compression: compression.New(compression.Zstd)}

	imports := make([]*bkcache.ExportChain, chains)
	want := make([]map[string][32]byte, chains)
	var packs []*packProvider
	for c := range chains {
		want[c] = map[string][32]byte{}
		var top bkcache.ImmutableRef
		for l := range layers {
			top, _ = producer.BuildWith(t, top, func(root string) {
				for name, body := range layerFiles(c, l) {
					writeExportFile(t, root, name, body)
					want[c][name] = sha256.Sum256([]byte(body))
				}
			})
		}
		cfg := zstdTars
		if c%2 == 1 {
			cfg = listingsConfig(compression.New(compression.Zstd))
		}
		chain, err := top.ExportChain(ctx, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
		imports[c] = chain
		if c < 4 {
			continue
		}
		// The last two come from a pack read by ranges: in the middle of the
		// chain's blobs is one larger than all of them, so that the chain's
		// are read in two spans rather than the pack whole.
		var total int64
		for _, layer := range chain.Layers {
			total += layer.Descriptor.Size
		}
		var members []any
		for i, layer := range chain.Layers {
			if i == len(chain.Layers)/2 {
				members = append(members, []byte(fileBytes(c, 0, 2000, int(total)+2<<20)))
			}
			members = append(members, layer.Descriptor)
		}
		pack := newMixedPackProvider(t, chain.Provider, members...)
		pack.ranged = true
		packs = append(packs, pack)
		imports[c] = supplied(chain, pack)
	}

	cut := truncatedZstdLayer(t, consumer)
	refs := make([]bkcache.ImmutableRef, chains)
	errs := make([]error, chains)
	var cutErr error
	var wg sync.WaitGroup
	wg.Go(func() { _, cutErr = consumer.Manager.ImportChain(ctx, cut) })
	for c := range chains {
		wg.Go(func() { refs[c], errs[c] = consumer.Manager.ImportChain(ctx, imports[c]) })
	}
	wg.Wait()

	var contentErr *bkcache.ChainContentError
	require.ErrorAs(t, cutErr, &contentErr)
	for _, pack := range packs {
		_, reads := pack.rangeBytes()
		require.Equal(t, 3, reads, "the pack's header and two spans were read")
	}
	for c := range chains {
		require.NoError(t, errs[c], "chain %d", c)
		t.Cleanup(func() { require.NoError(t, refs[c].Release(context.Background())) })
		got := map[string][32]byte{}
		for name, entry := range testutil.OverlayTree(t, refs[c]) {
			// "file <mode> <bytes>"
			if kind, rest, _ := strings.Cut(entry, " "); kind == "file" {
				_, body, _ := strings.Cut(rest, " ")
				got[name] = sha256.Sum256([]byte(body))
			}
		}
		require.Len(t, got, len(want[c]), "chain %d", c)
		for name, sum := range want[c] {
			require.Equal(t, sum, got[name], "chain %d holds other bytes in %s", c, name)
		}
	}
}
