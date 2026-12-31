package snapshots

import (
	"cmp"
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/labels"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/snapshots/fsdiff"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/util/compressutil"
	"github.com/moby/locker"
	"github.com/moby/sys/userns"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
)

var (
	ErrLocked   = errors.New("locked")
	errNotFound = errors.New("not found")
	errInvalid  = errors.New("invalid")
)

type SnapshotManagerOpt struct {
	Snapshotter  Snapshotter
	ContentStore content.Store
	LeaseManager leases.Manager
	Applier      diff.Applier
	// ApplyFrom, when set, returns an applier like Applier that reads blobs
	// from provider instead of the content store. A chain import uses it to
	// apply a layer from its blob decompressed ahead; nil applies the stored
	// blob with Applier.
	ApplyFrom     func(provider content.Provider) diff.Applier
	Differ        diff.Comparer
	MountPoolRoot string
	// MetadataDB is the containerd metadata database behind LeaseManager.
	// When set, AttachLease makes its lease writes in one transaction.
	MetadataDB metadata.Transactor
	// InPlaceContent reports whether ContentStore holds a blob in place,
	// without disk of its own: the engine image's blobs. A snapshot's size
	// leaves such a blob out, since releasing the snapshot frees none of it.
	// Nil means none is.
	InPlaceContent func(digest.Digest) bool
	// LocalMounter mounts a snapshot's mounts on a local directory for
	// shared read-only mounts; nil means LocalMounterWithMounts. Tests use
	// one that needs no privileges.
	LocalMounter func([]mount.Mount) Mounter
	// SharedMountLinger and MaxIdleSharedMounts bound the shared read-only
	// mounts nobody is using that are kept; zero means
	// DefaultSharedMountLinger and DefaultMaxIdleSharedMounts.
	SharedMountLinger   time.Duration
	MaxIdleSharedMounts int
	// ContentHashDir, when set, is the directory the snapshots' content-hash
	// trees are kept under, instead of in memory; see contentHashFiles. The
	// manager keeps them in a fresh subdirectory of its own and deletes
	// nothing else: what earlier managers left there is the caller's to
	// sweep. When it can't make that subdirectory, it keeps the trees in
	// memory.
	ContentHashDir string
	// DecodeSlots is how many layers the manager applies at once, and how many
	// listings it reads the contents of at once, whatever the imports they
	// belong to; zero means compressutil.DecodeSlots.
	DecodeSlots int
}

type ImportedImage struct {
	Ref          string
	ManifestDesc ocispecs.Descriptor
	ConfigDesc   ocispecs.Descriptor
	Layers       []ocispecs.Descriptor
	Nonlayers    []ocispecs.Descriptor
}

// Blobs lists every blob of the image: manifest, config, layers and the
// non-layer descriptors.
func (img *ImportedImage) Blobs() []ocispecs.Descriptor {
	if img == nil {
		return nil
	}
	blobs := []ocispecs.Descriptor{img.ManifestDesc, img.ConfigDesc}
	blobs = append(blobs, img.Layers...)
	blobs = append(blobs, img.Nonlayers...)
	return blobs
}

type ImportImageOpts struct {
	ImageRef   string
	RecordType client.UsageRecordType
}

type Accessor interface {
	MetadataStore

	Get(ctx context.Context, id string, opts ...RefOption) (ImmutableRef, error)
	GetBySnapshotID(ctx context.Context, snapshotID string, opts ...RefOption) (ImmutableRef, error)
	Scratch(ctx context.Context) (ImmutableRef, error)

	New(ctx context.Context, parent ImmutableRef, opts ...RefOption) (MutableRef, error)
	GetMutable(ctx context.Context, id string, opts ...RefOption) (MutableRef, error) // Rebase?
	GetMutableBySnapshotID(ctx context.Context, snapshotID string, opts ...RefOption) (MutableRef, error)
	ImportImage(ctx context.Context, img *ImportedImage, opts ImportImageOpts) (ImmutableRef, error)
	ImportChain(ctx context.Context, chain *ExportChain) (ImmutableRef, error)
	ApplySnapshotDiff(ctx context.Context, lower, upper ImmutableRef, opts ...RefOption) (ImmutableRef, error)
	Merge(ctx context.Context, parents []ImmutableRef, opts ...RefOption) (ImmutableRef, error)
}

type SnapshotManager interface {
	Accessor
	PinSnapshot(context.Context, string) (ImmutableRef, error)
	LeaseExistingSnapshot(context.Context, string) (ImmutableRef, error)
	SnapshotSize(ctx context.Context, snapshotID string) (int64, error)
	// SnapshotParent returns the snapshot's parent ID, or "" for a base
	// snapshot. Owner leases retain the whole parent chain.
	SnapshotParent(ctx context.Context, snapshotID string) (string, error)
	// LayerHash returns the hash of the snapshot's layer (layer_hash.go),
	// and false where it isn't known.
	LayerHash(ctx context.Context, snapshotID string) (digest.Digest, bool, error)
	SnapshotRecordMetadata(ctx context.Context, snapshotID string) (SnapshotRecordMetadata, bool, error)
	AttachLease(ctx context.Context, leaseID, snapshotID string) error
	RemoveLease(ctx context.Context, leaseID string) error
	// LoadPersistentMetadata takes ownership of the content-hash data buffers.
	// Callers must not modify them after loading.
	LoadPersistentMetadata(rows PersistentMetadataRows) error
	PersistentMetadataRows() PersistentMetadataRows
	// MemoryBytes returns the bytes the manager holds in memory for its
	// snapshots: their records, metadata, indexes and content-hash trees held
	// in memory. See memory.go.
	MemoryBytes() int64
	// RestoreOwnerLeases and RemoveLeases make the owner leases match what
	// owns snapshots after a restart.
	RestoreOwnerLeases(ctx context.Context, owners []OwnerLease) (unheld []OwnerLease, stale []string, _ error)
	RemoveLeases(ctx context.Context, leaseIDs []string) error
	Close() error
}

type SnapshotRecordMetadata struct {
	RecordType  client.UsageRecordType
	Description string
}

type snapshotManager struct {
	records       map[string]*cacheRecord
	mu            sync.Mutex
	scratchMu     sync.Mutex
	Snapshotter   MergeSnapshotter
	ContentStore  content.Store
	LeaseManager  leases.Manager
	Applier       diff.Applier
	applyFrom     func(content.Provider) diff.Applier
	Differ        diff.Comparer
	metadataStore *metadataStore
	// metadataDB is SnapshotManagerOpt.MetadataDB.
	metadataDB metadata.Transactor
	// inPlaceContent is SnapshotManagerOpt.InPlaceContent.
	inPlaceContent func(digest.Digest) bool

	snapshotContentDigests map[string]map[digest.Digest]struct{}
	// snapshotContentOwned holds, of each snapshot's recorded blobs, those
	// attached to every lease that owns the snapshot: a blob is added once
	// recordSnapshotContent has attached it to each owner. A lease that
	// becomes an owner later has every recorded blob attached first
	// (addSnapshotOwner), and one that is removed owns nothing, so the blobs
	// stay attached to every owner. In memory only.
	snapshotContentOwned map[string]map[digest.Digest]struct{}
	importedLayerByBlob  map[ImportedLayerBlobKey]string
	importedLayerByDiff  map[ImportedLayerDiffKey]string
	snapshotOwnerLeases  map[string]map[string]struct{}
	// leaseOwnedSnapshots is snapshotOwnerLeases by lease: the snapshots
	// each lease owns, so that removing a lease visits only those.
	leaseOwnedSnapshots map[string]map[string]struct{}
	importLayerLocker   keyedLocker
	exportLayerLocker   keyedLocker
	exportFileLocker    keyedLocker
	rewriteLocker       keyedLocker
	ownerLeaseLocker    *locker.Locker
	// layerImported is closed, and replaced, whenever a layer is added to
	// the import indexes: chain imports waiting for a layer's blob look
	// again. Under mu.
	layerImported chan struct{}
	// fetches runs chain-content downloads, one per blob.
	fetches contentFetches
	// applyLayersApart says ImportChain may apply a chain's layers at once,
	// each into a snapshot of its own prepared with no parent, and rebase
	// them onto their parents in order: containerd's overlay snapshotter
	// keeps each snapshot's own directory apart from its parents' and
	// rebases on commit. A layer's whiteouts are written as overlay
	// whiteouts, whose device nodes can't be made in a user namespace.
	applyLayersApart bool
	// packs runs reads of packs, one per pack, and holds their members.
	packs packFetches
	// backgroundReleases releases read-only mounts off their callers' paths.
	backgroundReleases *backgroundReleases
	// sharedMounts keeps one read-only mount per snapshot for its readers.
	sharedMounts *sharedMounts

	// contentMemo finds the content blob that a file's bytes already have in
	// the content store, so that an export does not compress them again.
	contentMemo  *contentMemo
	localMounter func([]mount.Mount) Mounter

	mountPool sharableMountPool

	// scratchAttached is set once the scratch lease is attached; guarded by
	// scratchMu.
	scratchAttached bool

	// decodeSlots bounds the layers of chain imports decoding at once: each
	// holds a decoder, and the buffers of its apply, for as long as it takes
	// (acquireDecodeSlot).
	decodeSlots *semaphore.Weighted
	// farDecodeSlots are the places of the layers of chain imports that are
	// far ahead of their commit (farLayer), which bound the slots they hold.
	farDecodeSlots chan struct{}

	// mem counts the memory of the maps above (memory.go). Written by the
	// helpers of memory.go under mu, and read without it.
	mem managerMemory
}

func NewSnapshotManager(opt SnapshotManagerOpt) (SnapshotManager, error) {
	cm := &snapshotManager{
		Snapshotter:            NewMergeSnapshotter(context.TODO(), opt.Snapshotter, opt.LeaseManager),
		ContentStore:           opt.ContentStore,
		LeaseManager:           opt.LeaseManager,
		Applier:                opt.Applier,
		applyFrom:              opt.ApplyFrom,
		Differ:                 opt.Differ,
		metadataDB:             opt.MetadataDB,
		inPlaceContent:         opt.InPlaceContent,
		metadataStore:          newMetadataStore(),
		records:                make(map[string]*cacheRecord),
		snapshotContentDigests: make(map[string]map[digest.Digest]struct{}),
		snapshotContentOwned:   make(map[string]map[digest.Digest]struct{}),
		importedLayerByBlob:    make(map[ImportedLayerBlobKey]string),
		importedLayerByDiff:    make(map[ImportedLayerDiffKey]string),
		layerImported:          make(chan struct{}),
		snapshotOwnerLeases:    make(map[string]map[string]struct{}),
		leaseOwnedSnapshots:    make(map[string]map[string]struct{}),
		ownerLeaseLocker:       locker.New(),
		backgroundReleases:     newBackgroundReleases(maxPendingReleases),
		localMounter:           opt.LocalMounter,
		applyLayersApart:       opt.Snapshotter.Name() == "overlayfs" && !userns.RunningInUserNS(),
	}
	decodeSlots := cmp.Or(opt.DecodeSlots, compressutil.DecodeSlots)
	cm.decodeSlots = semaphore.NewWeighted(int64(decodeSlots))
	cm.farDecodeSlots = make(chan struct{}, max(1, decodeSlots/2))
	if cm.localMounter == nil {
		cm.localMounter = func(ms []mount.Mount) Mounter { return LocalMounterWithMounts(ms) }
	}
	if opt.ContentHashDir != "" {
		// Without a directory for them, the trees are kept in memory, as a
		// tree that can't be written is, rather than failing the start.
		files, err := newContentHashFiles(opt.ContentHashDir)
		if err != nil {
			bklog.G(context.TODO()).WithError(err).WithField("dir", opt.ContentHashDir).
				Error("failed to create content hash directory; keeping content hash records in memory")
		} else {
			cm.metadataStore.hashFiles = files
		}
	}
	cm.sharedMounts = newSharedMounts(opt.SharedMountLinger, opt.MaxIdleSharedMounts, cm.backgroundReleases.run)
	cm.contentMemo = newContentMemo(cm.pinContentSize)

	p, err := newSharableMountPool(opt.MountPoolRoot)
	if err != nil {
		return nil, err
	}
	cm.mountPool = p

	if err := cm.init(context.TODO()); err != nil {
		return nil, err
	}

	// cm.scheduleGC(5 * time.Minute)

	return cm, nil
}

// init loads all snapshots from metadata state and tries to load the records
// from the snapshotter. If snaphot can't be found, metadata is deleted as well.
func (cm *snapshotManager) init(ctx context.Context) error {
	_ = ctx
	// Snapshot metadata is in-memory only now; there is no persisted metadata DB to hydrate.
	return nil
}

// Close closes the manager and releases the metadata database lock. No other
// method should be called after Close.
func (cm *snapshotManager) Close() error {
	cm.WaitForBackgroundReleases()
	return cm.metadataStore.close()
}

// Get returns an immutable snapshot reference for ID
func (cm *snapshotManager) Get(ctx context.Context, id string, opts ...RefOption) (ImmutableRef, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.get(ctx, id, opts...)
}

func (cm *snapshotManager) GetBySnapshotID(ctx context.Context, snapshotID string, opts ...RefOption) (ImmutableRef, error) {
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()
	if err := cm.rehydrateSnapshotMetadataLocked(ctx, snapshotID, true); err != nil {
		return nil, err
	}
	return cm.get(ctx, snapshotID, opts...)
}

// contentSize is what a blob adds to the size of a snapshot that holds it:
// nothing for a blob the content store holds in place.
func (cm *snapshotManager) contentSize(info content.Info) int64 {
	if cm.inPlaceContent != nil && cm.inPlaceContent(info.Digest) {
		return 0
	}
	return info.Size
}

func (cm *snapshotManager) SnapshotSize(ctx context.Context, snapshotID string) (int64, error) {
	if snapshotID == "" {
		return 0, errors.New("snapshot size: empty snapshot ID")
	}

	usage, err := cm.Snapshotter.Usage(ctx, snapshotID)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return 0, errors.Wrap(errNotFound, snapshotID)
		}
		return 0, errors.Wrapf(err, "failed to get usage for %s", snapshotID)
	}

	cm.mu.Lock()
	contentDigests := make([]digest.Digest, 0, len(cm.snapshotContentDigests[snapshotID]))
	for dgst := range cm.snapshotContentDigests[snapshotID] {
		contentDigests = append(contentDigests, dgst)
	}
	cm.mu.Unlock()

	if cm.ContentStore == nil {
		return usage.Size, nil
	}

	added := make(map[digest.Digest]struct{}, len(contentDigests))
	for _, dgst := range contentDigests {
		if dgst == "" {
			continue
		}
		if _, ok := added[dgst]; !ok {
			if info, err := cm.ContentStore.Info(ctx, dgst); err == nil {
				usage.Size += cm.contentSize(info)
				added[dgst] = struct{}{}
			}
		}
		walkBlobVariantsOnly(ctx, cm.ContentStore, dgst, func(desc ocispecs.Descriptor) bool {
			if _, ok := added[desc.Digest]; ok {
				return true
			}
			if info, err := cm.ContentStore.Info(ctx, desc.Digest); err == nil {
				usage.Size += cm.contentSize(info)
				added[desc.Digest] = struct{}{}
			}
			return true
		}, nil)
	}

	return usage.Size, nil
}

// SnapshotUsage is the disk usage of the snapshot's own directory: what
// applying its layer wrote, without its parents or its content blobs.
func (cm *snapshotManager) SnapshotUsage(ctx context.Context, snapshotID string) (int64, error) {
	if snapshotID == "" {
		return 0, errors.New("snapshot usage: empty snapshot ID")
	}
	usage, err := cm.Snapshotter.Usage(ctx, snapshotID)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return 0, errors.Wrap(errNotFound, snapshotID)
		}
		return 0, errors.Wrapf(err, "failed to get usage for %s", snapshotID)
	}
	return usage.Size, nil
}

func (cm *snapshotManager) SnapshotParent(ctx context.Context, snapshotID string) (string, error) {
	if snapshotID == "" {
		return "", errors.New("snapshot parent: empty snapshot ID")
	}
	info, err := cm.Snapshotter.Stat(ctx, snapshotID)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", errors.Wrap(errNotFound, snapshotID)
		}
		return "", errors.Wrapf(err, "stat snapshot %s", snapshotID)
	}
	return info.Parent, nil
}

func (cm *snapshotManager) SnapshotRecordMetadata(ctx context.Context, snapshotID string) (SnapshotRecordMetadata, bool, error) {
	_ = ctx
	if snapshotID == "" {
		return SnapshotRecordMetadata{}, false, errors.New("snapshot record metadata: empty snapshot ID")
	}

	cm.mu.Lock()
	defer cm.mu.Unlock()

	md, ok := cm.getMetadata(snapshotID)
	if !ok {
		return SnapshotRecordMetadata{}, false, nil
	}
	return SnapshotRecordMetadata{
		RecordType:  md.GetRecordType(),
		Description: md.GetDescription(),
	}, true, nil
}

// get requires manager lock to be taken
func (cm *snapshotManager) get(ctx context.Context, id string, opts ...RefOption) (*immutableRef, error) {
	rec, err := cm.getRecord(ctx, id, opts...)
	if err != nil {
		return nil, err
	}

	triggerUpdate := true
	for _, o := range opts {
		if o == NoUpdateLastUsed {
			triggerUpdate = false
		}
	}

	if rec.mutable {
		return nil, errors.Wrapf(errInvalid, "%s is mutable", id)
	}
	ref := &immutableRef{
		cm:              cm,
		refMetadata:     refMetadata{snapshotID: rec.md.getSnapshotID(), md: rec.md},
		triggerLastUsed: triggerUpdate,
	}
	if logrus.IsLevelEnabled(logrus.TraceLevel) {
		bklog.G(context.TODO()).WithFields(ref.traceLogFields()).Trace("acquired cache ref")
	}
	return ref, nil
}

// getRecord returns record for id. Requires manager lock.
func (cm *snapshotManager) getRecord(ctx context.Context, id string, opts ...RefOption) (cr *cacheRecord, retErr error) {
	if rec, ok := cm.records[id]; ok {
		if rec.isDead() {
			return nil, errors.Wrapf(errNotFound, "failed to get dead record %s", id)
		}
		if !rec.mutable {
			if _, err := cm.Snapshotter.Stat(ctx, rec.md.getSnapshotID()); err != nil {
				if !cerrdefs.IsNotFound(err) {
					return nil, errors.Wrapf(err, "failed to check immutable ref snapshot %s", rec.md.getSnapshotID())
				}
				if err := rec.remove(ctx); err != nil {
					return nil, errors.Wrap(err, "failed to remove immutable rec with missing snapshot")
				}
				return nil, errors.Wrap(errNotFound, rec.md.getSnapshotID())
			}
		}
		return rec, nil
	}

	md, ok := cm.getMetadata(id)
	if !ok {
		return nil, errors.Wrap(errNotFound, id)
	}

	rec := &cacheRecord{
		mutable: !md.getCommitted(),
		cm:      cm,
		md:      md,
	}

	// the record was deleted but we crashed before data on disk was removed
	if md.getDeleted() {
		if err := rec.remove(ctx); err != nil {
			return nil, err
		}
		return nil, errors.Wrapf(errNotFound, "failed to get deleted record %s", id)
	}

	if rec.mutable {
		// If the record is mutable, then the snapshot must exist
		if _, err := cm.Snapshotter.Stat(ctx, rec.ID()); err != nil {
			if !cerrdefs.IsNotFound(err) {
				return nil, errors.Wrap(err, "failed to check mutable ref snapshot")
			}
			// the snapshot doesn't exist, clear this record
			if err := rec.remove(ctx); err != nil {
				return nil, errors.Wrap(err, "failed to remove mutable rec with missing snapshot")
			}
			return nil, errors.Wrap(errNotFound, rec.ID())
		}
		// check if the engine had a hard crash and left an overlay volatile dir over, in which
		// case we should just remove the cache record
		dirtyVolatile, err := rec.hasDirtyVolatile(ctx)
		if err != nil {
			return nil, err
		}
		if dirtyVolatile {
			if err := rec.remove(ctx); err != nil {
				return nil, err
			}
			return nil, errors.Wrapf(errNotFound, "failed to get record %s with dirty volatile overlay", id)
		}
	} else {
		if _, err := cm.Snapshotter.Stat(ctx, rec.md.getSnapshotID()); err != nil {
			if !cerrdefs.IsNotFound(err) {
				return nil, errors.Wrapf(err, "failed to check immutable ref snapshot %s", rec.md.getSnapshotID())
			}
			if err := rec.remove(ctx); err != nil {
				return nil, errors.Wrap(err, "failed to remove immutable rec with missing snapshot")
			}
			return nil, errors.Wrap(errNotFound, rec.md.getSnapshotID())
		}
	}

	if err := initializeMetadata(rec.md, opts...); err != nil {
		return nil, err
	}

	if err := setImageRefMetadata(rec.md, opts...); err != nil {
		return nil, errors.Wrapf(err, "failed to append image ref metadata to ref %s", rec.ID())
	}

	cm.setRecordLocked(id, rec)
	return rec, nil
}

func (cm *snapshotManager) New(ctx context.Context, s ImmutableRef, opts ...RefOption) (mr MutableRef, err error) {
	id := rand.Text()

	var parentSnapshotID string
	if s != nil {
		parentSnapshotID = s.SnapshotID()
	}

	snapshotID := id
	ctx, err = EnsureLease(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "ensure lease for snapshot prepare")
	}
	err = cm.Snapshotter.Prepare(ctx, snapshotID, parentSnapshotID)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to prepare %v as %s", parentSnapshotID, snapshotID)
	}

	// All metadataStore and records map mutations must happen under cm.mu.
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()

	md := cm.ensureMetadata(id)

	rec := &cacheRecord{
		mutable: true,
		cm:      cm,
		md:      md,
	}

	opts = append(opts, withSnapshotID(snapshotID))
	if err := initializeMetadata(rec.md, opts...); err != nil {
		return nil, err
	}

	if err := setImageRefMetadata(rec.md, opts...); err != nil {
		return nil, errors.Wrapf(err, "failed to append image ref metadata to ref %s", rec.ID())
	}

	cm.setRecordLocked(id, rec) // TODO: save to db
	rec.locked = true
	ref := &mutableRef{
		cm:              cm,
		refMetadata:     refMetadata{snapshotID: rec.md.getSnapshotID(), md: rec.md},
		triggerLastUsed: true,
		onScratch:       isScratchSnapshotID(parentSnapshotID),
	}
	if logrus.IsLevelEnabled(logrus.TraceLevel) {
		bklog.G(context.TODO()).WithFields(ref.traceLogFields()).Trace("acquired cache ref")
	}
	return ref, nil
}

func (cm *snapshotManager) GetMutable(ctx context.Context, id string, opts ...RefOption) (MutableRef, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	rec, err := cm.getRecord(ctx, id, opts...)
	if err != nil {
		return nil, err
	}

	if !rec.mutable {
		return nil, errors.Wrapf(errInvalid, "%s is not mutable", id)
	}

	if rec.locked {
		return nil, errors.Wrapf(ErrLocked, "%s is locked", id)
	}
	rec.locked = true
	ref := &mutableRef{
		cm:              cm,
		refMetadata:     refMetadata{snapshotID: rec.md.getSnapshotID(), md: rec.md},
		triggerLastUsed: true,
	}
	if logrus.IsLevelEnabled(logrus.TraceLevel) {
		bklog.G(context.TODO()).WithFields(ref.traceLogFields()).Trace("acquired cache ref")
	}
	return ref, nil
}

func (cm *snapshotManager) GetMutableBySnapshotID(ctx context.Context, snapshotID string, opts ...RefOption) (MutableRef, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if err := cm.rehydrateSnapshotMetadataLocked(ctx, snapshotID, false); err != nil {
		return nil, err
	}
	rec, err := cm.getRecord(ctx, snapshotID, opts...)
	if err != nil {
		return nil, err
	}

	if !rec.mutable {
		return nil, errors.Wrapf(errInvalid, "%s is not mutable", snapshotID)
	}
	if rec.locked {
		return nil, errors.Wrapf(ErrLocked, "%s is locked", snapshotID)
	}
	rec.locked = true
	ref := &mutableRef{
		cm:              cm,
		refMetadata:     refMetadata{snapshotID: rec.md.getSnapshotID(), md: rec.md},
		triggerLastUsed: true,
	}
	if logrus.IsLevelEnabled(logrus.TraceLevel) {
		bklog.G(context.TODO()).WithFields(ref.traceLogFields()).Trace("acquired cache ref")
	}
	return ref, nil
}

func (cm *snapshotManager) rehydrateSnapshotMetadataLocked(ctx context.Context, snapshotID string, committed bool) error {
	if snapshotID == "" {
		return errors.New("empty snapshot ID")
	}
	if _, ok := cm.records[snapshotID]; ok {
		return nil
	}
	if _, ok := cm.getMetadata(snapshotID); ok {
		return nil
	}
	if _, err := cm.Snapshotter.Stat(ctx, snapshotID); err != nil {
		if cerrdefs.IsNotFound(err) {
			return errors.Wrap(errNotFound, snapshotID)
		}
		return errors.Wrapf(err, "stat snapshot %s", snapshotID)
	}

	md := cm.ensureMetadata(snapshotID)
	if err := md.queueSnapshotID(snapshotID); err != nil {
		return err
	}
	if err := md.queueCommitted(committed); err != nil {
		return err
	}
	if err := md.queueDescription("rehydrated persisted snapshot"); err != nil {
		return err
	}
	if err := md.commitMetadata(); err != nil {
		return err
	}
	return nil
}

func (cm *snapshotManager) ApplySnapshotDiff(ctx context.Context, lower, upper ImmutableRef, opts ...RefOption) (ir ImmutableRef, rerr error) {
	switch {
	case lower == nil && upper == nil:
		return nil, nil
	case lower == nil:
		return cm.GetBySnapshotID(ctx, upper.SnapshotID(), append(opts, NoUpdateLastUsed)...)
	}

	snapshotID := rand.Text()

	var diffs []Diff
	if upper == nil || lower.SnapshotID() != upper.SnapshotID() {
		diff := Diff{
			Lower: lower.SnapshotID(),
			// A file both views resolve to one backing inode (snapshots
			// of one lineage share unchanged files) is unchanged: same
			// content and metadata. Without that shortcut, a double walk
			// reads every file of both trees whose stat matches.
			Comparison: fsdiff.CompareInodeThenContent,
		}
		if upper != nil {
			diff.Upper = upper.SnapshotID()
		}
		diffs = append(diffs, diff)
	}
	ctx, err := EnsureLease(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "ensure lease for snapshot diff")
	}
	if err := cm.Snapshotter.Merge(ctx, snapshotID, diffs); err != nil {
		return nil, errors.Wrap(err, "failed to apply snapshot diff")
	}

	return cm.publishMergedSnapshot(snapshotID, opts)
}

func (cm *snapshotManager) Merge(ctx context.Context, parents []ImmutableRef, opts ...RefOption) (ir ImmutableRef, rerr error) {
	normalized := make([]ImmutableRef, 0, len(parents))
	for _, parent := range parents {
		if parent != nil {
			normalized = append(normalized, parent)
		}
	}

	switch len(normalized) {
	case 0:
		return nil, nil
	case 1:
		return cm.GetBySnapshotID(ctx, normalized[0].SnapshotID(), append(opts, NoUpdateLastUsed)...)
	}

	snapshotID := rand.Text()

	diffs := make([]Diff, 0, len(normalized))
	for _, parent := range normalized {
		diffs = append(diffs, Diff{Upper: parent.SnapshotID()})
	}
	ctx, err := EnsureLease(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "ensure lease for snapshot merge")
	}
	if err := cm.Snapshotter.Merge(ctx, snapshotID, diffs); err != nil {
		return nil, errors.Wrap(err, "failed to merge snapshots")
	}

	return cm.publishMergedSnapshot(snapshotID, opts)
}

func (cm *snapshotManager) publishMergedSnapshot(snapshotID string, opts []RefOption) (ImmutableRef, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	md := cm.ensureMetadata(snapshotID)
	rec := &cacheRecord{
		mutable: false,
		cm:      cm,
		md:      md,
	}

	opts = append(opts, withSnapshotID(snapshotID))
	if err := initializeMetadata(rec.md, opts...); err != nil {
		return nil, err
	}
	if err := rec.md.queueSnapshotID(snapshotID); err != nil {
		return nil, err
	}
	if err := rec.md.queueCommitted(true); err != nil {
		return nil, err
	}
	if err := rec.md.commitMetadata(); err != nil {
		return nil, err
	}

	cm.setRecordLocked(snapshotID, rec)
	ref := &immutableRef{
		cm:              cm,
		refMetadata:     refMetadata{snapshotID: rec.md.getSnapshotID(), md: rec.md},
		triggerLastUsed: true,
	}
	if logrus.IsLevelEnabled(logrus.TraceLevel) {
		bklog.G(context.TODO()).WithFields(ref.traceLogFields()).Trace("acquired cache ref")
	}
	return ref, nil
}

func IsNotFound(err error) bool {
	return errors.Is(err, errNotFound)
}

type RefOption interface{}

type noUpdateLastUsed struct{}

var NoUpdateLastUsed noUpdateLastUsed

func WithDescription(descr string) RefOption {
	return func(m *cacheMetadata) error {
		return m.queueDescription(descr)
	}
}

func WithRecordType(t client.UsageRecordType) RefOption {
	return func(m *cacheMetadata) error {
		return m.queueRecordType(t)
	}
}

func WithCreationTime(tm time.Time) RefOption {
	return func(m *cacheMetadata) error {
		return m.queueCreatedAt(tm)
	}
}

// Need a separate type for imageRef because it needs to be called outside
// initializeMetadata while still being a RefOption, so wrapping it in a
// different type ensures initializeMetadata won't catch it too and duplicate
// setting the metadata.
type imageRefOption func(m *cacheMetadata) error

// WithImageRef appends the given imageRef to the cache ref's metadata
func WithImageRef(imageRef string) RefOption {
	return imageRefOption(func(m *cacheMetadata) error {
		return m.appendImageRef(imageRef)
	})
}

func setImageRefMetadata(m *cacheMetadata, opts ...RefOption) error {
	for _, opt := range opts {
		if fn, ok := opt.(imageRefOption); ok {
			if err := fn(m); err != nil {
				return err
			}
		}
	}
	return m.commitMetadata()
}

func withSnapshotID(id string) RefOption {
	return imageRefOption(func(m *cacheMetadata) error {
		return m.queueSnapshotID(id)
	})
}

func initializeMetadata(m *cacheMetadata, opts ...RefOption) error {
	if tm := m.GetCreatedAt(); !tm.IsZero() {
		return nil
	}

	if err := m.queueCreatedAt(time.Now()); err != nil {
		return err
	}

	for _, opt := range opts {
		if fn, ok := opt.(func(*cacheMetadata) error); ok {
			if err := fn(m); err != nil {
				return err
			}
		}
	}

	return m.commitMetadata()
}

func diffIDFromDescriptor(desc ocispecs.Descriptor) (digest.Digest, error) {
	diffIDStr, ok := desc.Annotations[labels.LabelUncompressed]
	if !ok {
		return "", errors.Errorf("missing uncompressed annotation for %s", desc.Digest)
	}
	diffID, err := digest.Parse(diffIDStr)
	if err != nil {
		return "", errors.Wrapf(err, "failed to parse diffID %q for %s", diffIDStr, desc.Digest)
	}
	return diffID, nil
}
