package snapshots_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/pkg/labels"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
)

// writeLayerBlob stores an uncompressed one-file layer under the lease in ctx.
func writeLayerBlob(t *testing.T, ctx context.Context, store *testutil.Store, name, data string) ocispecs.Descriptor {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0640, Size: int64(len(data)), ModTime: testutil.FileTime, Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	dgst := digest.FromBytes(buf.Bytes())
	desc := ocispecs.Descriptor{
		MediaType:   ocispecs.MediaTypeImageLayer,
		Digest:      dgst,
		Size:        int64(buf.Len()),
		Annotations: map[string]string{labels.LabelUncompressed: dgst.String()},
	}
	require.NoError(t, content.WriteBlob(ctx, store.Content, dgst.String(), bytes.NewReader(buf.Bytes()), desc))
	return desc
}

// An import that reuses the layer an earlier import made must own it: once
// the earlier import's owner and the layer's blob are released and garbage is
// collected, the reused layer and the blob an export of it reuses stay until
// the later import's own lease goes.
func TestImportImageReusedLayerSurvivesEarlierOwnerRelease(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)

	blobs, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	layer := writeLayerBlob(t, leases.WithLease(ctx, blobs.ID), store, "file", "content")
	img := &bkcache.ImportedImage{Layers: []ocispecs.Descriptor{layer}}

	earlierOwner, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	earlier, err := store.Manager.ImportImage(leases.WithLease(ctx, earlierOwner.ID), img, bkcache.ImportImageOpts{})
	require.NoError(t, err)

	opCtx, releaseOp, err := bkcache.WithLazyLease(ctx, store.Leases, bkcache.MakeTemporary)
	require.NoError(t, err)
	later, err := store.Manager.ImportImage(opCtx, img, bkcache.ImportImageOpts{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, later.Release(context.Background())) })
	require.Equal(t, earlier.SnapshotID(), later.SnapshotID(), "the later import reuses the layer")

	require.NoError(t, earlier.Release(ctx))
	require.NoError(t, store.Leases.Delete(ctx, earlierOwner))
	require.NoError(t, store.Leases.Delete(ctx, blobs))
	store.GC(t)
	_, err = store.Snapshots.Stat(ctx, later.SnapshotID())
	require.NoError(t, err, "the reused layer was collected while the later import still used it")
	_, err = store.Content.Info(ctx, layer.Digest)
	require.NoError(t, err, "the reused layer's blob was collected while the later import still used it")
	testutil.CheckFile(t, later, "file", "content")

	require.NoError(t, releaseOp(ctx))
	store.GC(t)
	requireSnapshotGone(t, store, later.SnapshotID())
}

// writeGzipLayerBlob stores the same layer as writeLayerBlob, gzip-compressed:
// a different blob with the same diff ID.
func writeGzipLayerBlob(t *testing.T, ctx context.Context, store *testutil.Store, uncompressed ocispecs.Descriptor) ocispecs.Descriptor {
	t.Helper()
	ra, err := store.Content.ReaderAt(ctx, uncompressed)
	require.NoError(t, err)
	defer ra.Close()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = io.Copy(zw, content.NewReader(ra))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	dgst := digest.FromBytes(buf.Bytes())
	desc := ocispecs.Descriptor{
		MediaType:   ocispecs.MediaTypeImageLayerGzip,
		Digest:      dgst,
		Size:        int64(buf.Len()),
		Annotations: map[string]string{labels.LabelUncompressed: uncompressed.Annotations[labels.LabelUncompressed]},
	}
	require.NoError(t, content.WriteBlob(ctx, store.Content, dgst.String(), bytes.NewReader(buf.Bytes()), desc))
	return desc
}

// An image with another encoding of a layer reuses the snapshot an earlier
// import made from the first encoding. If the earlier import's owner goes
// and garbage is collected while the reuse is attaching, the snapshot
// survives but the blob recorded for it doesn't, so the import applies its
// own blob instead of returning a snapshot whose export blob is gone.
func TestImportImageReuseSkipsLayerWhoseBlobWasCollected(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)

	blobsA, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	layerA := writeLayerBlob(t, leases.WithLease(ctx, blobsA.ID), store, "file", "content")
	blobsB, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Leases.Delete(context.Background(), blobsB)) })
	layerB := writeGzipLayerBlob(t, leases.WithLease(ctx, blobsB.ID), store, layerA)
	require.NotEqual(t, layerA.Digest, layerB.Digest)

	ownerA, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	imageA, err := store.Manager.ImportImage(leases.WithLease(ctx, ownerA.ID), &bkcache.ImportedImage{Layers: []ocispecs.Descriptor{layerA}}, bkcache.ImportImageOpts{})
	require.NoError(t, err)
	snapshotA := imageA.SnapshotID()
	require.NoError(t, imageA.Release(ctx))

	// Once image B's import has leased A's snapshot, A's owner and blob go.
	var collected atomic.Bool
	store.AfterAdd = func(_ context.Context, _ leases.Lease, resource leases.Resource) {
		if resource.ID != snapshotA || !collected.CompareAndSwap(false, true) {
			return
		}
		require.NoError(t, store.Leases.Delete(context.Background(), ownerA))
		require.NoError(t, store.Leases.Delete(context.Background(), blobsA))
		store.GC(t)
	}

	opCtx, releaseOp, err := bkcache.WithLazyLease(ctx, store.Leases, bkcache.MakeTemporary)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, releaseOp(context.Background())) })
	imageB, err := store.Manager.ImportImage(opCtx, &bkcache.ImportedImage{Layers: []ocispecs.Descriptor{layerB}}, bkcache.ImportImageOpts{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, imageB.Release(context.Background())) })
	require.True(t, collected.Load(), "image B's import tried to reuse A's snapshot")

	_, err = store.Content.Info(ctx, layerA.Digest)
	require.Error(t, err, "A's blob was collected")
	require.NotEqual(t, snapshotA, imageB.SnapshotID(), "B applied its own layer instead of reusing a snapshot whose blob is gone")
	testutil.CheckFile(t, imageB, "file", "content")
}
