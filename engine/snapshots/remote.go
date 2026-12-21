package snapshots

import (
	"context"
	stderrors "errors"
	"slices"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

func (sr *immutableRef) ExportChain(ctx context.Context, refCfg config.RefConfig) (*ExportChain, error) {
	if sr == nil {
		return &ExportChain{}, nil
	}
	chains, err := sr.cm.exportChains(ctx, []*immutableRef{sr}, nil, refCfg)
	if err != nil {
		return nil, err
	}
	return chains[0], nil
}

// ChainSnapshotIDs are the snapshots ExportChain walks for the ref, root
// first, as exportChains plans them (chainSnapshotIDs), but for a scratch
// root, which the chain maps to no layers at all and many parts hold.
func (sr *immutableRef) ChainSnapshotIDs(ctx context.Context) ([]string, error) {
	if sr == nil {
		return nil, nil
	}
	ids, _, err := sr.cm.chainSnapshotIDs(ctx, sr.SnapshotID())
	if len(ids) > 0 && isScratchSnapshotID(ids[0]) {
		ids = ids[1:]
	}
	return ids, err
}

// chainSnapshotIDs are the snapshots a chain of snapshotID walks, root first:
// snapshotID and its parents. merged marks those that carry the merge-usage
// label. It builds and pins nothing, as the snapshots of a ref that is held
// keep their parents.
func (cm *snapshotManager) chainSnapshotIDs(ctx context.Context, snapshotID string) (ids []string, merged map[string]bool, _ error) {
	merged = map[string]bool{}
	for snapshotID != "" {
		ids = append(ids, snapshotID)
		info, err := cm.Snapshotter.Stat(ctx, snapshotID)
		if err != nil {
			return nil, nil, err
		}
		_, merged[snapshotID], _ = mergeUsageOf(info)
		snapshotID = info.Parent
	}
	slices.Reverse(ids)
	return ids, merged, nil
}

// ChainWork marks the span of each chain's own work in an export, for a
// profile: the builds of the layers the chain is the first to have. Begin
// is called when chain i's first build starts and returns the context its
// builds run under; End is called when its last build ends, with the bytes
// of the blobs they computed and the first error. A chain with no layer of
// its own begins and ends once the export is planned. The export's planning
// and its pinning of the built blobs into each chain belong to the export,
// not to a chain.
type ChainWork struct {
	Begin func(ctx context.Context, i int) context.Context
	End   func(i int, blobBytes int64, err error)
}

// ExportChains exports refs' chains as one export, as ExportChain exports
// each: the layers they lack blobs for build up to refCfg.Builds at once, and
// a layer the chains share builds once. work, when not nil, marks each
// chain's own work. It returns the chains in refs' order; on error it
// returns none, and every chain it opened is released.
func ExportChains(ctx context.Context, refs []ImmutableRef, work *ChainWork, refCfg config.RefConfig) (_ []*ExportChain, rerr error) {
	var cm *snapshotManager
	own := make([]*immutableRef, 0, len(refs))
	for _, ref := range refs {
		sr, ok := ref.(*immutableRef)
		if !ok || sr == nil || (cm != nil && sr.cm != cm) {
			own = nil
			break
		}
		cm = sr.cm
		own = append(own, sr)
	}
	if len(own) > 0 {
		return cm.exportChains(ctx, own, work, refCfg)
	}
	// Refs of other kinds, or of several managers, export one at a time.
	chains := make([]*ExportChain, 0, len(refs))
	defer func() {
		if rerr != nil {
			for _, chain := range chains {
				rerr = stderrors.Join(rerr, chain.Release(ctx))
			}
		}
	}()
	for i, ref := range refs {
		chainCtx := ctx
		if work != nil {
			chainCtx = work.Begin(ctx, i)
		}
		chain, err := ref.ExportChain(chainCtx, refCfg)
		if work != nil {
			var blobBytes int64
			if chain != nil {
				blobBytes = chain.Stats.BlobBytes
			}
			work.End(i, blobBytes, err)
		}
		if err != nil {
			return nil, err
		}
		chains = append(chains, chain)
	}
	return chains, nil
}

// chainExport is one chain of an export while it is opened.
type chainExport struct {
	chain *ExportChain
	// ctx carries the chain's pin, which leases what exporting it writes.
	ctx context.Context
	// index is the chain's place in the export, for its ChainWork.
	index int
	// snapshotIDs are the chain's snapshots, root first, and merged marks
	// those carrying the merge-usage label, for the export's stats: a merge,
	// a diff application, or a copy committed with its usage.
	snapshotIDs []string
	merged      map[string]bool

	// The chain's own builds: how many are still to end, the context they
	// run under once the first has begun, the bytes of the blobs they
	// computed and their first error.
	mu        sync.Mutex
	pending   int
	workCtx   context.Context
	blobBytes int64
	workErr   error
}

// beginBuild returns the context one of the chain's builds runs under,
// beginning the chain's work with its first build.
func (export *chainExport) beginBuild(ctx context.Context, work *ChainWork) context.Context {
	export.mu.Lock()
	defer export.mu.Unlock()
	if export.workCtx == nil {
		export.workCtx = ctx
		if work != nil {
			export.workCtx = work.Begin(ctx, export.index)
		}
	}
	return export.workCtx
}

// endBuild records one of the chain's builds as ended, ending the chain's
// work with its last.
func (export *chainExport) endBuild(work *ChainWork, blobBytes int64, err error) {
	export.mu.Lock()
	defer export.mu.Unlock()
	export.blobBytes += blobBytes
	if export.workErr == nil {
		export.workErr = err
	}
	export.pending--
	if export.pending == 0 && work != nil {
		work.End(export.index, export.blobBytes, export.workErr)
	}
}

// layerBuild is ensuring one layer's blob, for the first chain of the export
// that has the layer.
type layerBuild struct {
	snapshotID string
	// parentSnapshotID is the snapshot the layer is diffed against, "" for
	// a chain's root.
	parentSnapshotID string
	owner            *chainExport

	desc ocispecs.Descriptor
	// contents are the listing's content blobs when desc is a listing.
	contents []ocispecs.Descriptor
	// compressed holds those of contents that the build compressed, as
	// ExportLayer.Computed is for a content blob.
	compressed map[digest.Digest]bool
	hasLayer   bool
	// computed is set when the build computed the layer's blob, as
	// ExportLayer.Computed is: diffed it, or converted a stored blob.
	computed    bool
	description string
	createdAt   time.Time
	stats       ExportStats
}

// exportChains exports refs' chains in three steps. It pins and walks each
// chain, planning one build per distinct layer; a layer's blob depends only
// on the layer and its parent, never on the parent's blob. It runs the
// builds, up to refCfg.Builds.Workers at once. Then, chain by chain and root
// first, it pins each layer's blob into the chain and records the chain's
// layers and stats, as exporting the chains one after another would: a
// layer an earlier chain built counts as reused.
func (cm *snapshotManager) exportChains(ctx context.Context, refs []*immutableRef, work *ChainWork, refCfg config.RefConfig) (_ []*ExportChain, rerr error) {
	exports := make([]*chainExport, 0, len(refs))
	defer func() {
		if rerr != nil {
			for _, export := range exports {
				_ = export.chain.pin.release(export.ctx)
			}
		}
	}()
	builds := map[string]*layerBuild{}
	var planned []*layerBuild
	for i, sr := range refs {
		pin, pinCtx, err := cm.newResourcePin(ctx)
		if err != nil {
			return nil, err
		}
		export := &chainExport{
			chain: &ExportChain{Provider: cm.ContentStore, pin: pin},
			ctx:   pinCtx,
			index: i,
		}
		exports = append(exports, export)
		if err := cm.AttachLease(pinCtx, pin.id, sr.SnapshotID()); err != nil {
			return nil, err
		}
		if export.snapshotIDs, export.merged, err = cm.chainSnapshotIDs(pinCtx, sr.SnapshotID()); err != nil {
			return nil, err
		}
		export.chain.Layers = make([]ExportLayer, 0, len(export.snapshotIDs))
		export.chain.Prefixes = make(map[string]int, len(export.snapshotIDs))
		for i, snapshotID := range export.snapshotIDs {
			if i == 0 && isScratchSnapshotID(snapshotID) {
				continue
			}
			if builds[snapshotID] != nil {
				continue
			}
			build := &layerBuild{snapshotID: snapshotID, owner: export}
			if i > 0 {
				// Only a root actually omitted from the chain has the empty
				// reuse parent key. Keep its real ID for diffing the
				// following snapshot.
				build.parentSnapshotID = export.snapshotIDs[i-1]
			}
			builds[snapshotID] = build
			planned = append(planned, build)
			export.pending++
		}
	}

	if work != nil {
		for _, export := range exports {
			if export.pending == 0 {
				work.Begin(ctx, export.index)
				work.End(export.index, 0, nil)
			}
		}
	}
	if err := cm.buildExportLayers(ctx, planned, work, refCfg); err != nil {
		return nil, err
	}

	chains := make([]*ExportChain, 0, len(exports))
	for _, export := range exports {
		if err := cm.assembleExportChain(export, builds, refCfg); err != nil {
			return nil, err
		}
		chains = append(chains, export.chain)
	}
	return chains, nil
}

// assembleExportChain pins each built layer's blob into the chain, root
// first, and records the chain's layers, prefixes and stats. The layers a
// chain built itself add their stats; one an earlier chain built counts as
// reused.
func (cm *snapshotManager) assembleExportChain(export *chainExport, builds map[string]*layerBuild, refCfg config.RefConfig) error {
	chain := export.chain
	var reuseParentID string
	// A listing's content blobs go just before it, each once in the chain:
	// a content a later listing names again is already in every prefix that
	// listing ends.
	// carried holds where each content went in chain.Layers: a content that
	// a later layer compressed again is computed, whichever layer named it
	// first.
	carried := map[digest.Digest]int{}
	for i, snapshotID := range export.snapshotIDs {
		if i == 0 && isScratchSnapshotID(snapshotID) {
			chain.Prefixes[snapshotID] = 0
			continue
		}
		build := builds[snapshotID]
		switch {
		case build.owner == export:
			chain.Stats.Add(build.stats)
			if export.merged[snapshotID] && build.stats.LayersDiffed > 0 {
				chain.Stats.LayersMerged += build.stats.LayersDiffed
				chain.Stats.MergedRawBytes += build.stats.RawBytes
				chain.Stats.MergedBlobBytes += build.stats.BlobBytes
				chain.Stats.MergedDiffTime += build.stats.DiffTime
			}
		case build.hasLayer:
			chain.Stats.LayersReused++
		}
		if build.hasLayer {
			desc := exportDescriptor(build.desc, refCfg.PreferNonDistributable)
			present, err := cm.pinContent(export.ctx, desc)
			if err != nil {
				return err
			}
			if !present {
				return errors.Wrapf(cerrdefs.ErrNotFound, "exported content %s disappeared", desc.Digest)
			}
			for _, c := range build.contents {
				compressed := build.owner == export && build.compressed[c.Digest]
				if at, ok := carried[c.Digest]; ok {
					chain.Layers[at].Computed = chain.Layers[at].Computed || compressed
					continue
				}
				carried[c.Digest] = len(chain.Layers)
				present, err := cm.pinContent(export.ctx, c)
				if err != nil {
					return err
				}
				if !present {
					return errors.Wrapf(cerrdefs.ErrNotFound, "exported content %s disappeared", c.Digest)
				}
				chain.Layers = append(chain.Layers, ExportLayer{Descriptor: c, Computed: compressed})
				chain.layerSnapshots = append(chain.layerSnapshots, snapshotID)
				chain.Stats.Contents++
			}
			if IsListing(desc) {
				chain.Stats.Listings++
			}
			if err := cm.registerExportLayer(reuseParentID, snapshotID, desc); err != nil {
				return err
			}
			reuseParentID = snapshotID
			chain.Stats.Layers++
			createdAt := build.createdAt
			// The chain that built the layer computed its blob; for a later
			// chain it is reused, as for its stats.
			chain.Layers = append(chain.Layers, ExportLayer{
				Descriptor:  desc,
				Description: build.description,
				CreatedAt:   &createdAt,
				Computed:    build.computed && build.owner == export,
			})
			chain.layerSnapshots = append(chain.layerSnapshots, snapshotID)
		}
		chain.Prefixes[snapshotID] = len(chain.Layers)
	}
	return nil
}

// buildExportLayers ensures the planned layers' blobs, up to
// refCfg.Builds.Workers at once, each in its chain's work and under its
// chain's pin. The first failure cancels the others.
func (cm *snapshotManager) buildExportLayers(ctx context.Context, planned []*layerBuild, work *ChainWork, refCfg config.RefConfig) error {
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(max(refCfg.Builds.Workers, 1))
	for _, build := range planned {
		eg.Go(func() (err error) {
			// A layer's diff and compression is an export's own kind of
			// work, apart from the capture that plans it.
			_, unlabel := wcprof.WithCPUKind(ctx, wcprof.CPUKindExportLayers)
			defer unlabel()
			owner := build.owner
			workCtx := owner.beginBuild(ctx, work)
			defer func() { owner.endBuild(work, build.stats.BlobBytes, err) }()
			if err := egCtx.Err(); err != nil {
				return err
			}
			buildCtx, cancel := context.WithCancelCause(leases.WithLease(workCtx, owner.chain.pin.id))
			defer cancel(nil)
			// A failed build cancels this one. When ctx itself ends, that
			// reaches buildCtx directly with ctx's error; canceling here
			// as well could get there first and turn a deadline into a
			// cancel.
			stop := context.AfterFunc(egCtx, func() {
				if ctx.Err() == nil {
					cancel(context.Cause(egCtx))
				}
			})
			defer stop()
			return cm.buildExportLayer(buildCtx, build, refCfg)
		})
	}
	return eg.Wait()
}

func (cm *snapshotManager) buildExportLayer(ctx context.Context, build *layerBuild, refCfg config.RefConfig) error {
	opened, err := cm.GetBySnapshotID(ctx, build.snapshotID, NoUpdateLastUsed)
	if err != nil {
		return err
	}
	layer := opened.(*immutableRef)
	result, err := cm.ensureExportBlob(ctx, build.parentSnapshotID, layer, refCfg.Compression, refCfg.Listings, refCfg.Builds.Gate, &build.stats)
	build.description = layer.GetDescription()
	build.createdAt = layer.GetCreatedAt()
	if releaseErr := layer.Release(context.WithoutCancel(ctx)); releaseErr != nil && err == nil {
		err = releaseErr
	}
	if err != nil {
		return err
	}
	build.desc, build.contents, build.compressed, build.hasLayer, build.computed = result.desc, result.contents, result.compressed, result.hasLayer, result.computed
	return nil
}

func exportDescriptor(desc ocispecs.Descriptor, preferNonDist bool) ocispecs.Descriptor {
	if preferNonDist && len(desc.URLs) > 0 {
		desc.MediaType = layerToNonDistributable(desc.MediaType)
		return desc
	}
	if len(desc.URLs) == 0 {
		desc.MediaType = layerToDistributable(desc.MediaType)
	}
	return desc
}

// getBlobWithCompressionWithRetry returns ref's blob in comp's compression, and
// reports whether it converted the stored blob to get it: a variant that is
// already present is returned as it is.
func getBlobWithCompressionWithRetry(ctx context.Context, ref *immutableRef, comp compression.Config) (_ ocispecs.Descriptor, converted bool, _ error) {
	if blobDesc, err := ref.getBlobWithCompression(ctx, comp.Type); err == nil {
		present, err := ref.cm.pinContent(ctx, blobDesc)
		if err != nil {
			return ocispecs.Descriptor{}, false, err
		}
		if present {
			return blobDesc, false, nil
		}
	} else if !cerrdefs.IsNotFound(err) {
		return ocispecs.Descriptor{}, false, err
	}
	converted, err := ensureCompression(ctx, ref, comp)
	if err != nil {
		return ocispecs.Descriptor{}, false, errors.Wrapf(err, "failed to ensure compression type %q", comp.Type)
	}
	desc, err := ref.getBlobWithCompression(ctx, comp.Type)
	return desc, converted, err
}

func (cm *snapshotManager) registerExportLayer(parentSnapshotID, snapshotID string, desc ocispecs.Descriptor) error {
	diffID, err := diffIDFromDescriptor(desc)
	if err != nil {
		return err
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.setImportedByBlobLocked(ImportedLayerBlobKey{ParentSnapshotID: parentSnapshotID, BlobDigest: desc.Digest}, snapshotID)
	cm.setImportedByDiffLocked(ImportedLayerDiffKey{ParentSnapshotID: parentSnapshotID, DiffID: diffID}, snapshotID)
	cm.layerImportedLocked()
	return nil
}
