package snapshots

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"fmt"
	"hash"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/contenthash/tarsum"
	digest "github.com/opencontainers/go-digest"
)

// A layer's hash names the changes its layer makes: of each entry of the
// layer's tar, in the tar's order, the headers a content hash takes, which
// leave out the modification time (tarsum.WriteV1TarsumHeaders), and the bytes
// of a file. Two layers of one hash made the same changes, whenever they were
// made. The split of a layer into its listing takes the hash from the bytes it
// reads anyway (splitLayerTar), and the layer's snapshot keeps it, so a layer
// built as a listing is read once for it.
//
// The hash is the snapshot's and not the listing blob's. Two snapshots can have
// one listing though only one of them had a change left out of it, by a differ
// that doesn't read every file it could have to (ensureExportBlob).

// layerHashLabel labels a snapshot with its layer's hash. A hash made any
// other way takes another label: hashes of two schemes must not be compared.
const layerHashLabel = "dagger.io/snapshot.layer-hash.v1"

// layerHasher takes a layer's hash from its entries, in the tar's order.
type layerHasher struct{ sum hash.Hash }

func newLayerHasher() *layerHasher { return &layerHasher{sum: sha256.New()} }

// add takes the next entry of the layer: its header, and the SHA-256 of its
// bytes, those of no bytes for an entry that has none.
func (h *layerHasher) add(hdr *tar.Header, body contentSum) {
	entry := sha256.New()
	tarsum.WriteV1TarsumHeaders(hdr, entry)
	entry.Write(body[:])
	h.sum.Write(entry.Sum(nil))
}

func (h *layerHasher) digest() digest.Digest {
	return digest.NewDigest(digest.SHA256, h.sum)
}

// LayerHash returns the hash of the layer of a snapshot, and false where it
// isn't known: the layer hasn't been built as a listing here, by a differ that
// leaves no change out. A root snapshot that holds nothing has no layer to
// build, and the hash of a layer of no entries.
func (cm *snapshotManager) LayerHash(ctx context.Context, snapshotID string) (digest.Digest, bool, error) {
	info, err := cm.Snapshotter.Stat(ctx, snapshotID)
	if err != nil {
		return "", false, fmt.Errorf("layer hash of snapshot %s: %w", snapshotID, err)
	}
	if sum := digest.Digest(info.Labels[layerHashLabel]); sum != "" {
		return sum, true, nil
	}
	if info.Parent != "" || info.Labels[snapshotBlobGCLabel] != "" {
		return "", false, nil
	}
	usage, err := cm.Snapshotter.Usage(ctx, snapshotID)
	if cerrdefs.IsNotFound(err) || (err == nil && usage.Size == 0 && usage.Inodes == 0) {
		return newLayerHasher().digest(), true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("layer hash of snapshot %s: %w", snapshotID, err)
	}
	return "", false, nil
}
