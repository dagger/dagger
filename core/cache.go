package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/containerd/containerd/v2/core/mount"
	ctrdfs "github.com/containerd/continuity/fs"
	"github.com/dagger/dagger/engine/cachevolumedir"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	fscopy "github.com/dagger/dagger/internal/fsutil/copy"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// cacheVolumeDir is the engine's cache volume directory when it keeps cache
// volumes there instead of as snapshots (cacheVolumes.dir). One engine = one
// Server, so a process-global is sufficient, as for SetWorkspaceInvalidator.
var cacheVolumeDir atomic.Pointer[cachevolumedir.Store]

// SetCacheVolumeDir makes cache volumes directories in store; nil keeps them
// as snapshots.
func SetCacheVolumeDir(store *cachevolumedir.Store) {
	cacheVolumeDir.Store(store)
}

func currentCacheVolumeDir() *cachevolumedir.Store {
	return cacheVolumeDir.Load()
}

// CacheVolume is a persistent volume with a globally scoped identifier.
type CacheVolume struct {
	foreignUninitialized bool
	Key                  string
	Namespace            string
	Source               dagql.Nullable[dagql.ObjectResult[*Directory]]
	Sharing              CacheSharingMode
	Owner                string
	// Mergeable says that the pipeline marked the volume mergeable: a file of
	// one copy of it may be added to a volume that lacks it, when a volume is
	// filled from several copies. It names the volume as Sharing and Owner do:
	// the volume marked and the volume with the same key without the mark are
	// two volumes.
	Mergeable bool

	// backingMu is EnsureBackingSnapshot's lock; see backingSnapshotMu.
	backingMu       sync.Mutex
	mu              sync.Mutex
	snapshot        bkcache.MutableRef
	snapshotID      string
	selector        string
	releaseSnapshot func(context.Context) error
	// sourceEvaluated records that a directory-backed volume evaluated its
	// source; see evaluateSourceLocked.
	sourceEvaluated bool

	// origin is how this object got its current snapshot, as a
	// telemetryattrs.CacheVolumeState value, and mounts counts the exec mounts
	// prepared since. Both are reset with the snapshot.
	origin string
	mounts int
}

func (*CacheVolume) Type() *ast.Type {
	return &ast.Type{
		NamedType: "CacheVolume",
		NonNull:   true,
	}
}

func (*CacheVolume) TypeDescription() string {
	return "A directory whose contents persist across runs."
}

func NewCache(
	key string,
	namespace string,
	source dagql.Nullable[dagql.ObjectResult[*Directory]],
	sharing CacheSharingMode,
	owner string,
) *CacheVolume {
	return &CacheVolume{
		Key:       key,
		Namespace: namespace,
		Source:    source,
		Sharing:   sharing,
		Owner:     owner,
	}
}

var _ dagql.OnReleaser = (*CacheVolume)(nil)
var _ dagql.HasDependencyResults = (*CacheVolume)(nil)

func (cache *CacheVolume) AttachDependencyResults(
	ctx context.Context,
	self dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	_ = ctx
	_ = self
	if cache == nil || !cache.Source.Valid || cache.Source.Value.Self() == nil {
		return nil, nil
	}
	attached, err := attach(cache.Source.Value)
	if err != nil {
		return nil, fmt.Errorf("attach cache volume source: %w", err)
	}
	typed, ok := attached.(dagql.ObjectResult[*Directory])
	if !ok {
		return nil, fmt.Errorf("attach cache volume source: unexpected result %T", attached)
	}
	cache.Source = dagql.NonNull(typed)
	return []dagql.AnyResult{typed}, nil
}

func (cache *CacheVolume) OnRelease(ctx context.Context) error {
	cache.mu.Lock()
	snapshot := cache.snapshot
	releaseSnapshot := cache.releaseSnapshot
	cache.snapshot = nil
	cache.releaseSnapshot = nil
	cache.origin, cache.mounts = "", 0
	cache.mu.Unlock()

	if releaseSnapshot != nil {
		return releaseSnapshot(ctx)
	}
	if snapshot != nil {
		return snapshot.Release(ctx)
	}
	return nil
}

func (cache *CacheVolume) getSnapshot() bkcache.MutableRef {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.snapshot
}

func (cache *CacheVolume) getSnapshotSelector() string {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.selector == "" {
		return "/"
	}
	return cache.selector
}

func (cache *CacheVolume) CacheUsageSize(ctx context.Context, sizeProvider dagql.CacheUsageSizeProvider, identity string) (int64, bool, error) {
	cache.mu.Lock()
	snapshot := cache.snapshot
	snapshotID := cache.snapshotID
	cache.mu.Unlock()
	if snapshot != nil {
		if snapshot.SnapshotID() != identity {
			return 0, false, nil
		}
		size, err := snapshot.Size(ctx)
		if err != nil {
			return 0, false, err
		}
		return size, true, nil
	}
	if snapshotID == "" || snapshotID != identity {
		return 0, false, nil
	}
	if sizeProvider == nil {
		return 0, false, nil
	}
	size, err := sizeProvider.SnapshotSize(ctx, snapshotID)
	if err != nil {
		return 0, false, err
	}
	return size, true, nil
}

func (cache *CacheVolume) CacheUsageIdentities() []string {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.snapshot != nil {
		return []string{cache.snapshot.SnapshotID()}
	}
	if cache.snapshotID == "" {
		return nil
	}
	return []string{cache.snapshotID}
}

func (cache *CacheVolume) PersistedSnapshotRefLinks() []dagql.PersistedSnapshotRefLink {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	snapshotID := cache.snapshotID
	if cache.snapshot != nil {
		snapshotID = cache.snapshot.SnapshotID()
	}
	if snapshotID == "" {
		return nil
	}
	return []dagql.PersistedSnapshotRefLink{
		{
			RefKey: snapshotID,
			Role:   "snapshot",
		},
	}
}

type cacheVolumeStore struct {
	mu      sync.Mutex
	entries map[string]*cacheVolumeStoreEntry
}

type cacheVolumeStoreEntry struct {
	ref  bkcache.MutableRef
	refs int
}

type cacheVolumeStoreReleaser struct {
	store      *cacheVolumeStore
	snapshotID string
	once       sync.Once
	err        error
}

// cacheVolumes returns the client's store of open cache volumes. A shared
// root has none: ErrSharedRootClientState.
func (q *Query) cacheVolumes() (*cacheVolumeStore, error) {
	if err := q.clientState("cache volumes"); err != nil {
		return nil, err
	}
	q.cacheVolumeStoreMu.Lock()
	defer q.cacheVolumeStoreMu.Unlock()

	if q.cacheVolumeStore == nil {
		q.cacheVolumeStore = &cacheVolumeStore{
			entries: make(map[string]*cacheVolumeStoreEntry),
		}
	}
	return q.cacheVolumeStore, nil
}

func (s *cacheVolumeStore) acquire(
	ctx context.Context,
	snapshotID string,
	open func(context.Context) (bkcache.MutableRef, error),
) (bkcache.MutableRef, func(context.Context) error, error) {
	if snapshotID == "" {
		return nil, nil, fmt.Errorf("acquire cache volume snapshot: empty snapshot ID")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries == nil {
		s.entries = make(map[string]*cacheVolumeStoreEntry)
	}
	if entry, ok := s.entries[snapshotID]; ok {
		entry.refs++
		return entry.ref, (&cacheVolumeStoreReleaser{store: s, snapshotID: snapshotID}).release, nil
	}

	ref, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	if ref == nil {
		return nil, nil, fmt.Errorf("acquire cache volume snapshot %q: nil mutable ref", snapshotID)
	}
	if ref.SnapshotID() != snapshotID {
		_ = ref.Release(context.WithoutCancel(ctx))
		return nil, nil, fmt.Errorf("acquire cache volume snapshot %q: opened snapshot %q", snapshotID, ref.SnapshotID())
	}

	s.entries[snapshotID] = &cacheVolumeStoreEntry{
		ref:  ref,
		refs: 1,
	}
	return ref, (&cacheVolumeStoreReleaser{store: s, snapshotID: snapshotID}).release, nil
}

func (s *cacheVolumeStore) register(ctx context.Context, ref bkcache.MutableRef) (func(context.Context) error, error) {
	if ref == nil {
		return nil, fmt.Errorf("register cache volume snapshot: nil mutable ref")
	}
	snapshotID := ref.SnapshotID()
	if snapshotID == "" {
		_ = ref.Release(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("register cache volume snapshot: empty snapshot ID")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries == nil {
		s.entries = make(map[string]*cacheVolumeStoreEntry)
	}
	if _, ok := s.entries[snapshotID]; ok {
		_ = ref.Release(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("register cache volume snapshot %q: already registered", snapshotID)
	}

	s.entries[snapshotID] = &cacheVolumeStoreEntry{
		ref:  ref,
		refs: 1,
	}
	return (&cacheVolumeStoreReleaser{store: s, snapshotID: snapshotID}).release, nil
}

func (r *cacheVolumeStoreReleaser) release(ctx context.Context) error {
	r.once.Do(func() {
		r.err = r.store.release(ctx, r.snapshotID)
	})
	return r.err
}

func (s *cacheVolumeStore) release(ctx context.Context, snapshotID string) error {
	s.mu.Lock()
	entry, ok := s.entries[snapshotID]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	entry.refs--
	if entry.refs > 0 {
		s.mu.Unlock()
		return nil
	}
	delete(s.entries, snapshotID)
	ref := entry.ref
	s.mu.Unlock()

	return ref.Release(ctx)
}

type persistedCacheVolumePayload struct {
	Form           string           `json:"form"`
	Key            string           `json:"key"`
	Namespace      string           `json:"namespace,omitempty"`
	SourceResultID uint64           `json:"sourceResultID,omitempty"`
	Sharing        CacheSharingMode `json:"sharing,omitempty"`
	Owner          string           `json:"owner,omitempty"`
	Mergeable      bool             `json:"mergeable,omitempty"`
	Selector       string           `json:"selector,omitempty"`
}

func (cache *CacheVolume) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if cache == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted cache volume: nil cache volume")
	}
	var sourceResultID uint64
	if cache.Source.Valid {
		encoded, err := encodePersistedObjectRef(enc, cache.Source.Value, "cache volume source")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		sourceResultID = encoded
	}
	cache.mu.Lock()
	selector := cache.selector
	if selector == "" {
		selector = "/"
	}
	snapshotID := cache.snapshotID
	var snapshotLinks []dagql.PersistedSnapshotRefLink
	if cache.snapshot != nil {
		snapshotID = cache.snapshot.SnapshotID()
	}
	if snapshotID != "" {
		snapshotLinks = []dagql.PersistedSnapshotRefLink{{
			RefKey: snapshotID,
			Role:   "snapshot",
		}}
	}
	cache.mu.Unlock()
	payload, err := json.Marshal(persistedCacheVolumePayload{
		Form:           persistedBackingForm(cache.foreignUninitialized, len(snapshotLinks) != 0),
		Key:            cache.Key,
		Namespace:      cache.Namespace,
		SourceResultID: sourceResultID,
		Sharing:        cache.Sharing,
		Owner:          cache.Owner,
		Mergeable:      cache.Mergeable,
		Selector:       selector,
	})
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted cache volume payload: %w", err)
	}
	return dagql.PersistedObjectEncoding{
		JSON:          payload,
		SnapshotLinks: snapshotLinks,
	}, nil
}

func (cache *CacheVolume) lockKey() (string, error) {
	if cache == nil {
		return "", fmt.Errorf("cache volume lock key: nil cache volume")
	}
	sourceID := ""
	if cache.Source.Valid {
		id, err := cache.Source.Value.ID()
		if err != nil {
			return "", fmt.Errorf("cache volume lock key source ID: %w", err)
		}
		if id != nil {
			sourceID, err = id.Encode()
			if err != nil {
				return "", fmt.Errorf("cache volume lock key source ID: %w", err)
			}
		}
	}
	cache.mu.Lock()
	selector := cache.selector
	cache.mu.Unlock()
	if selector == "" {
		selector = "/"
	}
	payload, err := json.Marshal(struct {
		Key       string           `json:"key"`
		Namespace string           `json:"namespace,omitempty"`
		SourceID  string           `json:"sourceID,omitempty"`
		Sharing   CacheSharingMode `json:"sharing,omitempty"`
		Owner     string           `json:"owner,omitempty"`
		Mergeable bool             `json:"mergeable,omitempty"`
		Selector  string           `json:"selector,omitempty"`
	}{
		Key:       cache.Key,
		Namespace: cache.Namespace,
		SourceID:  sourceID,
		Sharing:   cache.Sharing,
		Owner:     cache.Owner,
		Mergeable: cache.Mergeable,
		Selector:  selector,
	})
	if err != nil {
		return "", fmt.Errorf("marshal cache volume lock key: %w", err)
	}
	return "cache-volume:" + string(payload), nil
}

func (*CacheVolume) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedCacheVolumePayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted cache volume payload: %w", err)
	}

	source := dagql.Nullable[dagql.ObjectResult[*Directory]]{}
	if persisted.SourceResultID != 0 {
		sourceRes, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.SourceResultID, "cache volume source")
		if err != nil {
			return nil, err
		}
		if sourceRes.Self() != nil {
			source = dagql.NonNull(sourceRes)
		}
	}

	cache := NewCache(
		persisted.Key,
		persisted.Namespace,
		source,
		persisted.Sharing,
		persisted.Owner,
	)
	cache.foreignUninitialized = persisted.Form == foreignUninitialized
	cache.Mergeable = persisted.Mergeable
	cache.selector = persisted.Selector
	if cache.selector == "" {
		cache.selector = "/"
	}
	if dec.ResultID() == 0 {
		return cache, nil
	}
	links, err := loadPersistedSnapshotLinksByResultID(ctx, dec, "cache volume")
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		if link.Role != "snapshot" {
			continue
		}
		cache.snapshotID = link.RefKey
		break
	}
	return cache, nil
}

func (cache *CacheVolume) CacheUsageMayChange() bool {
	return true
}

func (cache *CacheVolume) invalidateSnapshotSize(ctx context.Context) error {
	snapshot := cache.getSnapshot()
	if snapshot == nil {
		return nil
	}
	return snapshot.InvalidateSize(ctx)
}

func (cache *CacheVolume) Sync(ctx context.Context) error {
	return cache.InitializeSnapshot(ctx)
}

func (cache *CacheVolume) InitializeSnapshot(ctx context.Context) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.snapshot != nil {
		return nil
	}
	if currentCacheVolumeDir() != nil {
		// The volume is a directory, made and pinned when an exec mounts
		// it (lockMountedCaches). The source is still evaluated now, when
		// snapshot mode would create the snapshot from it.
		return cache.evaluateSourceLocked(ctx)
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cacheVolumes, err := query.cacheVolumes()
	if err != nil {
		return err
	}
	if cache.snapshotID != "" {
		// acquire opens the snapshot only when no volume of this client has it
		// open yet.
		origin := telemetryattrs.CacheVolumeStateOpen
		ref, releaseSnapshot, err := cacheVolumes.acquire(ctx, cache.snapshotID, func(ctx context.Context) (bkcache.MutableRef, error) {
			origin = telemetryattrs.CacheVolumeStateReopened
			ref, err := query.SnapshotManager().GetMutableBySnapshotID(
				ctx,
				cache.snapshotID,
				bkcache.NoUpdateLastUsed,
				bkcache.WithRecordType(bkclient.UsageRecordTypeCacheMount),
				bkcache.WithDescription(fmt.Sprintf("cache volume %q", cache.Key)),
			)
			if err != nil {
				return nil, fmt.Errorf("reopen persisted cache volume snapshot %q: %w", cache.snapshotID, err)
			}
			return ref, nil
		})
		if err != nil {
			return err
		}
		cache.snapshot = ref
		cache.releaseSnapshot = releaseSnapshot
		cache.origin, cache.mounts = origin, 0
		if cache.selector == "" {
			cache.selector = "/"
		}
		return nil
	}

	sourceRef, sourceSelector, err := cache.sourceSnapshot(ctx)
	if err != nil {
		return err
	}

	newRef, err := query.SnapshotManager().New(
		ctx,
		sourceRef,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeCacheMount),
		bkcache.WithDescription(fmt.Sprintf("cache volume %q", cache.Key)),
	)
	if err != nil {
		return fmt.Errorf("failed to initialize cache volume snapshot: %w", err)
	}
	releaseSnapshot, err := cacheVolumes.register(ctx, newRef)
	if err != nil {
		return err
	}

	cache.snapshot = newRef
	cache.snapshotID = newRef.SnapshotID()
	cache.releaseSnapshot = releaseSnapshot
	cache.origin, cache.mounts = telemetryattrs.CacheVolumeStateNew, 0
	if cache.Source.Valid {
		cache.origin = telemetryattrs.CacheVolumeStateSeeded
	}
	if sourceSelector == "" {
		sourceSelector = "/"
	}
	cache.selector = sourceSelector
	return nil
}

// sourceSnapshot is the snapshot a new volume starts from, and the selected
// path within it: the source directory, chowned to the owner if one is set
// (an empty directory chowned, for an owner with no source). It is nil when
// the volume has neither.
func (cache *CacheVolume) sourceSnapshot(ctx context.Context) (bkcache.ImmutableRef, string, error) {
	var source dagql.ObjectResult[*Directory]
	if cache.Source.Valid {
		source = cache.Source.Value
	}

	if cache.Owner != "" {
		if source.Self() == nil {
			srv, err := CurrentDagqlServer(ctx)
			if err != nil {
				return nil, "", err
			}
			if err := srv.Select(ctx, srv.Root(), &source, dagql.Selector{Field: "directory"}); err != nil {
				return nil, "", fmt.Errorf("failed to create scratch source directory for cache owner: %w", err)
			}
		}

		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, "", err
		}
		chowned := dagql.ObjectResult[*Directory]{}
		if err := srv.Select(ctx, source, &chowned, dagql.Selector{
			Field: "chown",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(".")},
				{Name: "owner", Value: dagql.String(cache.Owner)},
			},
		}); err != nil {
			return nil, "", fmt.Errorf("failed to chown cache source directory: %w", err)
		}
		source = chowned
	}

	sourceSelector := "/"
	var sourceRef bkcache.ImmutableRef
	if source.Self() != nil {
		dagCache, err := dagql.EngineCache(ctx)
		if err != nil {
			return nil, "", err
		}
		if err := dagCache.Evaluate(ctx, source); err != nil {
			return nil, "", fmt.Errorf("evaluate cache source directory: %w", err)
		}
		sourceSelector, err = source.Self().Dir.GetOrEval(ctx, source.Result)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get cache source selector: %w", err)
		}
		if sourceSelector == "" {
			sourceSelector = "/"
		}
		sourceRef, err = source.Self().Snapshot.GetOrEval(ctx, source.Result)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get cache source snapshot: %w", err)
		}
	}
	return sourceRef, sourceSelector, nil
}

// evaluateSourceLocked evaluates a directory-backed volume's source, once per
// value, at the points where a snapshot-backed volume creates its snapshot from
// it. Some sources, such as remote Git trees, become equivalent to the same
// content reached through another recipe only once evaluated, and an exec that
// mounts the volume looks itself up before it runs: evaluating the source only
// when the exec fills the directory would be too late for that lookup to hit.
// Requires cache.mu.
func (cache *CacheVolume) evaluateSourceLocked(ctx context.Context) error {
	if cache.sourceEvaluated || !cache.Source.Valid || cache.Source.Value.Self() == nil {
		return nil
	}
	dagCache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := dagCache.Evaluate(ctx, cache.Source.Value); err != nil {
		return fmt.Errorf("evaluate cache source directory: %w", err)
	}
	cache.sourceEvaluated = true
	return nil
}

// dirIdentity is the volume's identity in the cache volume directory: the same
// fields that name its lock, with the source as its recipe digest, which is
// the same in every engine, where its ID is an engine-local handle.
func (cache *CacheVolume) dirIdentity(ctx context.Context) (cachevolumedir.Identity, error) {
	ident := cachevolumedir.Identity{
		Namespace: cache.Namespace,
		Key:       cache.Key,
		Sharing:   string(cache.Sharing),
		Owner:     cache.Owner,
		Mergeable: cache.Mergeable,
	}
	if cache.Source.Valid && cache.Source.Value.Self() != nil {
		dgst, err := cache.Source.Value.RecipeDigest(ctx)
		if err != nil {
			return ident, fmt.Errorf("cache volume %q source recipe digest: %w", cache.Key, err)
		}
		ident.Source = dgst.String()
	}
	return ident, nil
}

// populateDir fills a new directory-backed volume as InitializeSnapshot starts
// a snapshot: with the selected subtree of its (chowned) source, the root
// taking that subtree's mode and owner. With neither source nor owner the
// directory stays empty.
func (cache *CacheVolume) populateDir(ctx context.Context, fsDir string) error {
	sourceRef, selector, err := cache.sourceSnapshot(ctx)
	if err != nil {
		return err
	}
	if sourceRef == nil {
		return nil
	}
	return MountRef(ctx, sourceRef, func(root string, _ *mount.Mount) error {
		src, err := ctrdfs.RootPath(root, selector)
		if err != nil {
			return fmt.Errorf("resolve cache volume source %q: %w", selector, err)
		}
		if err := fscopy.Copy(ctx, root, selector, fsDir, "/", fscopy.WithCopyInfo(fscopy.CopyInfo{
			CopyDirContents:                true,
			AlwaysReplaceExistingDestPaths: true,
		})); err != nil {
			return fmt.Errorf("copy cache volume source: %w", err)
		}
		info, err := os.Lstat(src)
		if err != nil {
			return fmt.Errorf("stat cache volume source: %w", err)
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if err := os.Lchown(fsDir, int(st.Uid), int(st.Gid)); err != nil {
				return fmt.Errorf("chown cache volume root: %w", err)
			}
		}
		if err := os.Chmod(fsDir, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
			return fmt.Errorf("chmod cache volume root: %w", err)
		}
		return nil
	}, mountRefAsReadOnly)
}

// cacheVolumeMount is what one mount preparation saw of a cache volume.
type cacheVolumeMount struct {
	snapshot string
	state    string
}

// noteMount counts a mount preparation of the volume's current snapshot and
// returns what it saw. The first preparation since the volume got its snapshot
// reports how it got it; later ones report it reused.
func (cache *CacheVolume) noteMount() cacheVolumeMount {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	mount := cacheVolumeMount{state: telemetryattrs.CacheVolumeStateReused}
	if cache.mounts == 0 {
		mount.state = cache.origin
	}
	cache.mounts++
	if cache.snapshot != nil {
		mount.snapshot = cache.snapshot.SnapshotID()
	}
	return mount
}

// mountCacheVolume readies a cache volume's backing snapshot for an exec or
// service mount at target, then reports the preparation (see
// reportCacheVolumeMount). The report starts only once the snapshot is ready,
// so a failure is attributed as before.
func mountCacheVolume(ctx context.Context, vol dagql.ObjectResult[*CacheVolume], target string) error {
	if err := EnsureBackingSnapshot(ctx, vol); err != nil {
		return err
	}
	cache := vol.Self()
	mount := cache.noteMount()
	reportCacheVolumeMount(ctx, cache, target, mount.state,
		telemetryattrs.CacheVolumeSnapshotAttr, mount.snapshot)
	return nil
}

// reportCacheVolumeDirMount reports a mount at target of a directory-backed
// cache volume, as pinned for it (see reportCacheVolumeMount). The first pin
// this engine takes on the volume reports how the engine got it: created,
// filled from a copy, or found in the directory.
func reportCacheVolumeDirMount(ctx context.Context, cache *CacheVolume, target, dirID string, pin *cachevolumedir.Pin) {
	state := telemetryattrs.CacheVolumeStateReused
	var extra []attribute.KeyValue
	from, filled := pin.FilledFrom()
	switch {
	case pin.Created() && cache.Source.Valid:
		state = telemetryattrs.CacheVolumeStateSeeded
	case pin.Created():
		state = telemetryattrs.CacheVolumeStateNew
	case filled:
		state = telemetryattrs.CacheVolumeStateFilled
		extra = append(extra, attribute.String(telemetryattrs.CacheVolumeFromAttr, from))
	case pin.FirstPin():
		state = telemetryattrs.CacheVolumeStateReopened
	}
	reportCacheVolumeMount(ctx, cache, target, state, telemetryattrs.CacheVolumeDirAttr, dirID, extra...)
}

// reportCacheVolumeMount reports a prepared mount of a cache volume at target
// as an event on the current span (see telemetryattrs.CacheVolumeMountEvent),
// with the volume's storage as idAttr: its snapshot or its directory, and any
// attributes the state adds.
func reportCacheVolumeMount(ctx context.Context, cache *CacheVolume, target, state, idAttr, id string, extra ...attribute.KeyValue) {
	trace.SpanFromContext(ctx).AddEvent(telemetryattrs.CacheVolumeMountEvent, trace.WithAttributes(append([]attribute.KeyValue{
		attribute.String(telemetryattrs.CacheVolumeKeyAttr, cache.Key),
		attribute.String(telemetryattrs.CacheVolumeNamespaceAttr, cache.Namespace),
		attribute.String(telemetryattrs.CacheVolumeSharingAttr, string(cache.Sharing)),
		attribute.String(telemetryattrs.CacheVolumeTargetAttr, target),
		attribute.String(idAttr, id),
		attribute.String(telemetryattrs.CacheVolumeStateAttr, state),
	}, extra...)...))
}

type CacheSharingMode string

var CacheSharingModes = dagql.NewEnum[CacheSharingMode]()

var (
	CacheSharingModeShared = CacheSharingModes.Register("SHARED",
		"Shares the cache volume amongst many build pipelines")
	CacheSharingModePrivate = CacheSharingModes.Register("PRIVATE",
		"Keeps a cache volume for a single build pipeline")
	CacheSharingModeLocked = CacheSharingModes.Register("LOCKED",
		"Shares the cache volume amongst many build pipelines, but will serialize the writes")
)

func (mode CacheSharingMode) Type() *ast.Type {
	return &ast.Type{
		NamedType: "CacheSharingMode",
		NonNull:   true,
	}
}

func (mode CacheSharingMode) TypeDescription() string {
	return "Sharing mode of the cache volume."
}

func (mode CacheSharingMode) Decoder() dagql.InputDecoder {
	return CacheSharingModes
}

func (mode CacheSharingMode) ToLiteral() call.Literal {
	return CacheSharingModes.Literal(mode)
}

// CacheSharingMode marshals to its lowercased value.
//
// NB: as far as I can recall this is purely for ~*aesthetic*~. GraphQL consts
// are so shouty!
func (mode CacheSharingMode) MarshalJSON() ([]byte, error) {
	return json.Marshal(strings.ToLower(string(mode)))
}

// CacheSharingMode marshals to its lowercased value.
//
// NB: as far as I can recall this is purely for ~*aesthetic*~. GraphQL consts
// are so shouty!
func (mode *CacheSharingMode) UnmarshalJSON(payload []byte) error {
	var str string
	if err := json.Unmarshal(payload, &str); err != nil {
		return err
	}

	*mode = CacheSharingMode(strings.ToUpper(str))

	return nil
}

// cacheMountCount is the number of cache volume mounts among mounts, read-only
// ones included.
func cacheMountCount(mounts []ContainerMount) int {
	n := 0
	for _, mnt := range mounts {
		if mnt.CacheSource != nil {
			n++
		}
	}
	return n
}
