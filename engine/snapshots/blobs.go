package snapshots

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/internal/buildkit/util/converter"
	"github.com/dagger/dagger/internal/buildkit/util/winlayers"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"golang.org/x/sync/semaphore"
)

var ErrNoBlobs = errors.Errorf("no blobs for snapshot")

type ensureExportBlobResult struct {
	desc ocispecs.Descriptor
	// contents are a listing's content blobs, in the order it first names
	// them: a layer the remote cache carries goes as its contents, then its
	// listing.
	contents []ocispecs.Descriptor
	// compressed holds those of contents that the export compressed, as
	// ExportLayer.Computed is for a content blob.
	compressed map[digest.Digest]bool
	hasLayer   bool
	// computed is set when the export computed the layer's blob.
	computed bool
}

// snapshotBlobGCLabel is the label on a layer snapshot that names the blob
// its content was applied from, or was last diffed into. It is the durable
// record of which blob belongs to a snapshot: AttachLease reads it when a
// lease takes a snapshot chain, and adds the blob as a content resource of
// that lease, so every lease that names a snapshot names its blob too,
// including after a restart. The label alone protects the blob only from a
// non-flat lease, since containerd's collector skips label references of
// snapshots held by flat leases, which the engine's owner leases and pins
// are; that is why the content resource is added. A snapshot has one blob
// at a time; a new diff replaces the label.
const snapshotBlobGCLabel = "containerd.io/gc.ref.content.blob"

// labelSnapshotBlob binds blob to the snapshot for garbage collection, and
// keeps the hash of the snapshot's layer where it is given one.
func (cm *snapshotManager) labelSnapshotBlob(ctx context.Context, snapshotID string, blob, layerHash digest.Digest) error {
	if snapshotID == "" || blob == "" {
		return nil
	}
	info := snapshots.Info{
		Name:   snapshotID,
		Labels: map[string]string{snapshotBlobGCLabel: blob.String()},
	}
	fields := []string{"labels." + snapshotBlobGCLabel}
	if layerHash != "" {
		info.Labels[layerHashLabel] = layerHash.String()
		fields = append(fields, "labels."+layerHashLabel)
	}
	if _, err := cm.Snapshotter.Update(ctx, info, fields...); err != nil {
		return errors.Wrapf(err, "label snapshot %s with blob %s", snapshotID, blob)
	}
	return nil
}

// restoreRecordedBlobFromLabel reads the snapshot's blob label and, when
// the blob is still in the content store with its stored descriptor,
// re-queues the ref's blob metadata from it and returns the digest. An
// unlabeled snapshot, or one whose blob is gone, returns "" so the caller
// diffs as before.
func (cm *snapshotManager) restoreRecordedBlobFromLabel(ctx context.Context, ref *immutableRef) (digest.Digest, error) {
	info, err := cm.Snapshotter.Stat(ctx, ref.SnapshotID())
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", nil
		}
		return "", errors.Wrapf(err, "stat snapshot %s for its blob label", ref.SnapshotID())
	}
	labeled := info.Labels[snapshotBlobGCLabel]
	if labeled == "" {
		return "", nil
	}
	blob := digest.Digest(labeled)
	if err := blob.Validate(); err != nil {
		return "", errors.Wrapf(err, "blob label of snapshot %s", ref.SnapshotID())
	}
	desc, err := getBlobDesc(ctx, cm.ContentStore, blob)
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	diffID, err := diffIDFromDescriptor(desc)
	if err != nil {
		return "", err
	}
	ref.mu.Lock()
	defer ref.mu.Unlock()
	for _, queue := range []error{
		ref.md.queueDiffID(diffID),
		ref.md.queueBlob(desc.Digest),
		ref.md.queueMediaType(desc.MediaType),
		ref.md.queueBlobSize(desc.Size),
		ref.md.queueBlobOnly(false),
		ref.md.appendURLs(desc.URLs),
		ref.md.commitMetadata(),
	} {
		if queue != nil {
			return "", queue
		}
	}
	return desc.Digest, nil
}

//nolint:gocyclo // Keep blob reuse, diff computation and metadata commit in one export flow.
func (cm *snapshotManager) ensureExportBlob(
	ctx context.Context,
	parentSnapshotID string,
	ref *immutableRef,
	refCfg compression.Config,
	listings bool,
	gate *semaphore.Weighted,
	stats *ExportStats,
) (_ ensureExportBlobResult, rerr error) {
	if ref == nil {
		return ensureExportBlobResult{}, errors.New("ensure export blob: nil ref")
	}

	// A caller owns its own pins while waiting and doing I/O. Serializing by
	// snapshot avoids sharing a canceled caller's ref or lease with waiters.
	waitStart := time.Now()
	unlock, err := cm.exportLayerLocker.acquire(ctx, ref.SnapshotID())
	waited := time.Now()
	stats.LockWait += waited.Sub(waitStart)
	wcprof.RecordWaitAt(ctx, "snapshots.exportLayer", wcprof.WaitReasonLock, waitStart, waited)
	if err != nil {
		return ensureExportBlobResult{}, err
	}
	defer unlock()
	result, err := func() (_ ensureExportBlobResult, err error) {
		// diffOp is the profile op of computing the layer's blob, when it is
		// computed: the digest and size it produced, under the export. It
		// ends where the diff's time does, or with the export's error.
		var diffOp *wcprof.Op
		defer func() { diffOp.EndErr(err) }()
		blobDigest := ref.md.getBlob()
		if blobDigest == "" {
			// A ref reopened after a restart is rehydrated with no blob
			// record; the snapshot's label is the durable record. Restore
			// the metadata from it and the blob's stored descriptor.
			restored, err := cm.restoreRecordedBlobFromLabel(ctx, ref)
			if err != nil {
				return ensureExportBlobResult{}, err
			}
			blobDigest = restored
		}
		if blobDigest != "" {
			present, err := cm.pinContent(ctx, ocispecs.Descriptor{Digest: blobDigest})
			if err != nil {
				return ensureExportBlobResult{}, err
			}
			var desc ocispecs.Descriptor
			if present {
				if desc, err = ref.ociDesc(ctx, false); err != nil {
					return ensureExportBlobResult{}, err
				}
			}
			// A layer recorded as a listing goes as one only to an export of
			// listings, with every content blob it names still in the store:
			// an image's export builds the layer's tar, which then becomes the
			// layer's recorded blob.
			var contents []ocispecs.Descriptor
			if present && IsListing(desc) {
				if listings {
					contents, present, err = cm.pinListingContents(ctx, ref.SnapshotID(), desc)
					if err != nil {
						return ensureExportBlobResult{}, err
					}
				} else {
					present = false
				}
			}
			if present {
				converted := false
				if refCfg.Force {
					desc, converted, err = getBlobWithCompressionWithRetry(ctx, ref, refCfg)
					if err != nil {
						return ensureExportBlobResult{}, err
					}
				}
				// Reuse repairs the label, so an update that failed after the
				// metadata was committed is not left missing. The label names
				// the recorded blob, not the compression variant a forced
				// export may have returned: the variant is a separate blob
				// linked to the recorded one, and the next ordinary export
				// asks for the recorded one.
				if err := cm.labelSnapshotBlob(ctx, ref.SnapshotID(), blobDigest, ""); err != nil {
					return ensureExportBlobResult{}, err
				}
				if err := cm.recordSnapshotContent(ctx, ref.SnapshotID(), desc); err != nil {
					return ensureExportBlobResult{}, err
				}
				stats.LayersReused++
				return ensureExportBlobResult{desc: desc, contents: contents, hasLayer: true, computed: converted}, nil
			}
		}

		// Building the blob reads the layer and compresses it: a gate shared
		// by exports bounds how many build at once, engine-wide. It is held
		// until the blob is recorded, and never while waiting above.
		if gate != nil {
			gateStart := time.Now()
			acquireErr := gate.Acquire(ctx, 1)
			gated := time.Now()
			stats.BuildWait += gated.Sub(gateStart)
			wcprof.RecordWaitAt(ctx, "snapshots.exportBuild", wcprof.WaitReasonLock, gateStart, gated)
			if acquireErr != nil {
				return ensureExportBlobResult{}, acquireErr
			}
			defer gate.Release(1)
		}

		usage, err := cm.Snapshotter.Usage(ctx, ref.SnapshotID())
		if err != nil && !cerrdefs.IsNotFound(err) {
			return ensureExportBlobResult{}, err
		}
		if parentSnapshotID == "" && usage.Size == 0 && usage.Inodes == 0 {
			return ensureExportBlobResult{}, nil
		}

		if isTypeWindows(ref) {
			ctx = winlayers.UseWindowsLayerMode(ctx)
		}

		compressorFunc, finalize := refCfg.Type.Compress(ctx, refCfg)
		// The diff's time in the compressor, against the rest of it: reading
		// and archiving the layer, hashing the archive and committing the
		// blob (ExportStats.CompressTime). A stopping engine's export can wait
		// seconds on one large layer, with no record of which.
		var compressSpent atomic.Int64
		compressorFunc = timedCompressor(compressorFunc, &compressSpent)
		mediaType := refCfg.Type.MediaType()
		// An export of listings diffs the layer as any export does, through a
		// compressor that writes the listing in place of the tar.
		var split func() splitResult
		if listings {
			if listingType, contentType, ok := listingMediaType(refCfg.Type); ok {
				mediaType = listingType
				// A file the split streams is hashed from the layer's
				// snapshot, mounted when the first is.
				files := &snapshotFiles{mount: func(ctx context.Context) (string, func(), error) {
					root, _, release, err := ref.MountShared(ctx)
					return root, release, err
				}}
				defer files.close()
				compressorFunc, split = listingCompressor(ctx, compressorFunc, listingSink{
					cs: cm.ContentStore, contentType: contentType, ref: ref.ID(), memo: cm.contentMemo, files: files,
				})
			}
		}

		var lower []mount.Mount
		if parentSnapshotID != "" {
			parentRef, err := cm.GetBySnapshotID(ctx, parentSnapshotID, NoUpdateLastUsed)
			if err != nil {
				return ensureExportBlobResult{}, err
			}
			defer func() {
				_ = parentRef.Release(context.WithoutCancel(ctx))
			}()

			mountable, err := parentRef.Mount(ctx, true)
			if err != nil {
				return ensureExportBlobResult{}, err
			}
			var release func() error
			lower, release, err = mountable.Mount()
			if err != nil {
				return ensureExportBlobResult{}, err
			}
			if release != nil {
				defer release()
			}
		}

		mountable, err := ref.Mount(ctx, true)
		if err != nil {
			return ensureExportBlobResult{}, err
		}
		upper, releaseUpper, err := mountable.Mount()
		if err != nil {
			return ensureExportBlobResult{}, err
		}
		if releaseUpper != nil {
			defer releaseUpper()
		}

		diffStart := time.Now()
		diffCtx, op := wcprof.BeginOp(ctx, wcprof.OpKindIO, "snapshot.export.diff", wcprof.OpOpts{Start: diffStart})
		diffOp = op
		if op != nil {
			// The snapshot diffed: its blob is the op's ident, once known.
			wcprof.Fact(diffCtx, op.ID(), "snapshot:"+ref.SnapshotID(), 0)
		}
		var desc ocispecs.Descriptor
		var enableOverlay, fallback, logWarnOnErr bool
		// byOverlay is set when the overlay differ made the blob.
		byOverlay := false
		if forceOvlStr := os.Getenv("BUILDKIT_DEBUG_FORCE_OVERLAY_DIFF"); forceOvlStr != "" {
			enableOverlay, err = strconv.ParseBool(forceOvlStr)
			if err != nil {
				return ensureExportBlobResult{}, errors.Wrapf(err, "invalid boolean in BUILDKIT_DEBUG_FORCE_OVERLAY_DIFF")
			}
			fallback = false
		} else if !isTypeWindows(ref) {
			enableOverlay, fallback = true, true
			switch cm.Snapshotter.Name() {
			case "overlayfs", "stargz":
				logWarnOnErr = true
			case "native":
				enableOverlay = false
			}
		}
		if enableOverlay {
			computed, ok, err := ref.tryComputeOverlayBlob(diffCtx, lower, upper, mediaType, ref.ID(), compressorFunc)
			if !ok || err != nil {
				if !fallback {
					if !ok {
						return ensureExportBlobResult{}, errors.Errorf("overlay mounts not detected (lower=%+v,upper=%+v)", lower, upper)
					}
					return ensureExportBlobResult{}, errors.Wrapf(err, "failed to compute overlay diff")
				}
				if logWarnOnErr {
					bklog.G(diffCtx).Warnf("failed to compute blob by overlay differ (ok=%v): %v", ok, err)
				}
			} else {
				desc, byOverlay = computed, true
			}
		}

		if desc.Digest == "" && !isTypeWindows(ref) && refCfg.Type.NeedsComputeDiffBySelf(refCfg) {
			desc, err = walking.NewWalkingDiff(cm.ContentStore).Compare(diffCtx, lower, upper,
				diff.WithMediaType(mediaType),
				diff.WithReference(ref.ID()),
				diff.WithCompressor(compressorFunc),
			)
			if err != nil {
				bklog.G(diffCtx).WithError(err).Warnf("failed to compute blob by buildkit differ")
			}
		}

		if desc.Digest == "" {
			desc, err = cm.Differ.Compare(diffCtx, lower, upper,
				diff.WithMediaType(mediaType),
				diff.WithReference(ref.ID()),
				diff.WithCompressor(compressorFunc),
			)
			if err != nil {
				return ensureExportBlobResult{}, err
			}
		}

		if desc.Annotations == nil {
			desc.Annotations = map[string]string{}
		}
		var splitRes splitResult
		if split != nil {
			splitRes = split()
		}
		contents := splitRes.contents
		if finalize != nil {
			annotations, err := finalize(diffCtx, cm.ContentStore)
			if err != nil {
				return ensureExportBlobResult{}, errors.Wrapf(err, "failed to finalize compression")
			}
			maps.Copy(desc.Annotations, annotations)
		}
		diffEnd := time.Now()
		diffTime := diffEnd.Sub(diffStart)
		diffOp.SetIdent(desc.Digest.String())
		diffOp.SetBytes(desc.Size)
		diffOp.EndAt(wcprof.OutcomeOK, 0, diffEnd)
		diffOp = nil
		info, err := cm.ContentStore.Info(ctx, desc.Digest)
		if err != nil {
			return ensureExportBlobResult{}, err
		}
		if diffID, ok := info.Labels[labels.LabelUncompressed]; ok {
			desc.Annotations[labels.LabelUncompressed] = diffID
		} else if mediaType == ocispecs.MediaTypeImageLayer {
			desc.Annotations[labels.LabelUncompressed] = desc.Digest.String()
		} else {
			return ensureExportBlobResult{}, errors.Errorf("unknown layer compression type")
		}
		info = addBlobDescToInfo(desc, info)
		if _, err := cm.ContentStore.Update(ctx, info, fieldsFromLabels(info.Labels)...); err != nil {
			return ensureExportBlobResult{}, err
		}

		diffID, err := diffIDFromDescriptor(desc)
		if err != nil {
			return ensureExportBlobResult{}, err
		}
		// Before the blob metadata is committed: a failed label leaves no
		// reusable blob behind, and the next export diffs again.
		// The hash says what the layer changed, so only a diff that leaves no
		// change out gives one: the overlay differ, or any differ on a layer
		// with nothing below it. The walking differs take a file with its base
		// file's size and modification time for unchanged without reading it.
		var layerHash digest.Digest
		if byOverlay || parentSnapshotID == "" {
			layerHash = splitRes.hash
		}
		if err := cm.labelSnapshotBlob(ctx, ref.SnapshotID(), desc.Digest, layerHash); err != nil {
			return ensureExportBlobResult{}, err
		}
		ref.mu.Lock()
		if err := ref.md.queueDiffID(diffID); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.queueBlob(desc.Digest); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.queueMediaType(desc.MediaType); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.queueBlobSize(desc.Size); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.queueBlobOnly(false); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.appendURLs(desc.URLs); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		if err := ref.md.commitMetadata(); err != nil {
			ref.mu.Unlock()
			return ensureExportBlobResult{}, err
		}
		ref.mu.Unlock()
		if err := cm.recordSnapshotContent(ctx, ref.SnapshotID(), desc); err != nil {
			return ensureExportBlobResult{}, err
		}
		for _, c := range contents {
			if err := cm.recordSnapshotContent(ctx, ref.SnapshotID(), c); err != nil {
				return ensureExportBlobResult{}, err
			}
			stats.BlobBytes += c.Size
		}
		stats.LayersDiffed++
		stats.RawBytes += usage.Size
		stats.BlobBytes += desc.Size
		stats.RecompressedContents += splitRes.recompressed.Contents
		stats.RecompressedBlobBytes += splitRes.recompressed.BlobBytes
		stats.RecompressedRawBytes += splitRes.recompressed.RawBytes
		stats.MemoHitContents += splitRes.memoized.Contents
		stats.MemoHitBlobBytes += splitRes.memoized.BlobBytes
		stats.MemoHitRawBytes += splitRes.memoized.RawBytes
		stats.MemoUnopened += splitRes.memoized.Unopened
		stats.MemoChecked += splitRes.memoized.Checked
		stats.MemoMismatch += splitRes.memoized.Mismatch
		stats.DiffTime += diffTime
		compressTime := time.Duration(compressSpent.Load())
		stats.CompressTime += compressTime
		// When the blob was ready, against when its upload starts: at an
		// engine's stop, what could have gone up while the export's other
		// layers still built. One line a layer built, at debug.
		slog.Debug("export layer built", "blob", desc.Digest, "bytes", desc.Size, "raw_bytes", usage.Size,
			"diff_start", diffStart, "ready", time.Now(), "diff_time", diffTime, "compress_time", compressTime)
		return ensureExportBlobResult{
			desc:       desc,
			contents:   contents,
			compressed: splitRes.compressed,
			hasLayer:   true,
			computed:   true,
		}, nil
	}()
	if err != nil {
		return ensureExportBlobResult{}, err
	}
	return result, nil
}

// pinListingContents pins every content blob a listing names into ctx's
// lease and records each as content of the snapshot, and reports whether the
// store still has them all: a listing whose content went is built again.
func (cm *snapshotManager) pinListingContents(ctx context.Context, snapshotID string, listing ocispecs.Descriptor) ([]ocispecs.Descriptor, bool, error) {
	contents, err := listingContents(ctx, cm.ContentStore, listing)
	if err != nil {
		return nil, false, err
	}
	for _, c := range contents {
		present, err := cm.pinContent(ctx, c)
		if err != nil {
			return nil, false, err
		}
		if !present {
			return nil, false, nil
		}
		if err := cm.recordSnapshotContent(ctx, snapshotID, c); err != nil {
			return nil, false, err
		}
	}
	cm.contentMemo.noteAll(contents)
	return contents, true, nil
}

func isTypeWindows(sr *immutableRef) bool {
	return sr.GetLayerType() == "windows"
}

// ensureCompression ensures the specified ref has the blob of the specified compression Type,
// and reports whether it converted the stored blob to get it.
// The caller holds exportLayerLocker and a private resource lease. Both the
// source blob and the result remain pinned through later provider consumption.
func ensureCompression(ctx context.Context, ref *immutableRef, comp compression.Config) (converted bool, _ error) {
	desc, err := ref.ociDesc(ctx, true)
	if err != nil {
		return false, err
	}
	layerConvertFunc, err := converter.New(ctx, ref.cm.ContentStore, desc, comp)
	if err != nil {
		return false, err
	}
	if layerConvertFunc == nil {
		return false, ref.linkBlob(ctx, desc)
	}
	newDesc, err := layerConvertFunc(ctx, ref.cm.ContentStore, desc)
	if err != nil {
		return false, errors.Wrapf(err, "failed to convert")
	}
	return true, ref.linkBlob(ctx, *newDesc)
}

// timedCompressor wraps compress so that the time its writer takes, each
// write of a layer's archive into it and its close, adds to spent: a diff's
// time in compressing and writing the blob, apart from the rest of the diff
// (ExportStats.CompressTime). Two clock reads a write; the blob is
// compress's.
func timedCompressor(compress compression.Compressor, spent *atomic.Int64) compression.Compressor {
	return func(dest io.Writer, mediaType string) (io.WriteCloser, error) {
		start := time.Now()
		w, err := compress(dest, mediaType)
		spent.Add(int64(time.Since(start)))
		if err != nil {
			return nil, err
		}
		return &timedWriter{w: w, spent: spent}, nil
	}
}

// timedWriter is a compressor's writer whose calls add their time to spent.
type timedWriter struct {
	w     io.WriteCloser
	spent *atomic.Int64
}

func (t *timedWriter) Write(p []byte) (int, error) {
	start := time.Now()
	n, err := t.w.Write(p)
	t.spent.Add(int64(time.Since(start)))
	return n, err
}

func (t *timedWriter) Close() error {
	start := time.Now()
	err := t.w.Close()
	t.spent.Add(int64(time.Since(start)))
	return err
}
