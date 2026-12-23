package snapshots

import (
	"context"
	"encoding/json"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// blobRewriteLabelPrefix starts the labels on a layer's blob that record what
// rewrites of it made; the rest of a label's key is the rewrite's variant. It
// is not a GC reference, so it neither keeps the rewritten blob nor offers it
// as the layer's blob in another compression.
const blobRewriteLabelPrefix = "buildkit.io/blob/rewrite."

// rewrittenBlob is such a label's value.
type rewrittenBlob struct {
	Digest      digest.Digest     `json:"digest"`
	Size        int64             `json:"size"`
	MediaType   string            `json:"mediaType"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// RewrittenLayer returns the blob that rewrite makes of layer i's blob.
// variant names the rewrite: calls with one blob and variant must make the
// same blob. What rewrite makes is recorded on layer i's blob, and a later
// call returns it without calling rewrite, which reused reports. A concurrent
// call waits for the one rewriting.
//
// The chain holds the returned blob until it is released, and after that the
// blob lasts as long as layer i's snapshot is owned. It never stands for the
// snapshot in an import or in an export of its chain. The context rewrite is
// given leases what it writes to the chain.
//
// The blob is nil, and nothing is recorded, when rewrite returns nil.
func (c *ExportChain) RewrittenLayer(
	ctx context.Context,
	i int,
	variant string,
	rewrite func(context.Context) (*ocispecs.Descriptor, error),
) (_ *ocispecs.Descriptor, reused bool, _ error) {
	// A chain put together by hand has no snapshots to keep a blob with.
	if c.pin == nil {
		desc, err := rewrite(ctx)
		return desc, false, err
	}
	cm := c.pin.cm
	ctx = leases.WithLease(ctx, c.pin.id)
	source := c.Layers[i].Descriptor

	release, err := cm.rewriteLocker.acquire(ctx, rewriteKey(source.Digest, variant))
	if err != nil {
		return nil, false, err
	}
	defer release()

	label := blobRewriteLabelPrefix + variant
	desc, reused := cm.recordedRewrite(ctx, source, label)
	if !reused {
		desc, err = rewrite(ctx)
		if err != nil || desc == nil {
			return nil, false, err
		}
		if err := cm.recordRewrite(ctx, source.Digest, label, *desc); err != nil {
			bklog.G(ctx).WithError(err).Warnf("failed to record the rewrite of layer blob %s", source.Digest)
		}
	}
	if err := cm.recordSnapshotContent(ctx, c.layerSnapshots[i], *desc); err != nil {
		bklog.G(ctx).WithError(err).Warnf("failed to keep the rewrite of layer blob %s with its snapshot", source.Digest)
	}
	return desc, reused, nil
}

func rewriteKey(source digest.Digest, variant string) string {
	return source.String() + " " + variant
}

// recordedRewrite returns the blob that source's label records, pinned to
// ctx's lease. It returns none when nothing is recorded, the record can't be
// read or its blob is gone, so that the caller rewrites source again.
func (cm *snapshotManager) recordedRewrite(ctx context.Context, source ocispecs.Descriptor, label string) (*ocispecs.Descriptor, bool) {
	info, err := cm.ContentStore.Info(ctx, source.Digest)
	if err != nil {
		if !cerrdefs.IsNotFound(err) {
			bklog.G(ctx).WithError(err).Warnf("failed to look up a rewrite of layer blob %s", source.Digest)
		}
		return nil, false
	}
	value, ok := info.Labels[label]
	if !ok {
		return nil, false
	}
	var record rewrittenBlob
	if err := json.Unmarshal([]byte(value), &record); err != nil {
		bklog.G(ctx).WithError(err).Warnf("failed to read the rewrite of layer blob %s", source.Digest)
		return nil, false
	}
	desc := source
	desc.Digest = record.Digest
	desc.Size = record.Size
	desc.MediaType = record.MediaType
	desc.Annotations = record.Annotations
	// Attached before it is looked up, so the collector can't take it between
	// the two.
	present, err := cm.pinContent(ctx, desc)
	if err != nil {
		bklog.G(ctx).WithError(err).Warnf("failed to reuse the rewrite of layer blob %s", source.Digest)
		return nil, false
	}
	if !present {
		return nil, false
	}
	return &desc, true
}

// recordRewrite records on source's blob that the label's rewrite made desc.
func (cm *snapshotManager) recordRewrite(ctx context.Context, source digest.Digest, label string, desc ocispecs.Descriptor) error {
	value, err := json.Marshal(rewrittenBlob{
		Digest:      desc.Digest,
		Size:        desc.Size,
		MediaType:   desc.MediaType,
		Annotations: desc.Annotations,
	})
	if err != nil {
		return err
	}
	_, err = cm.ContentStore.Update(ctx, content.Info{
		Digest: source,
		Labels: map[string]string{label: string(value)},
	}, "labels."+label)
	return err
}
