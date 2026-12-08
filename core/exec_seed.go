package core

import (
	"container/list"
	"context"
	"sync"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/internal/buildkit/identity"
	"github.com/dagger/dagger/util/layercopy"
)

const (
	// maxExecSeeds bounds how many distinct seed keys an engine retains at once.
	// Only the latest successful snapshot per key is kept; older ones have their
	// owner lease removed immediately so seed snapshots never form unbounded
	// retention chains.
	maxExecSeeds = 512

	// maxExecSeedBytes caps the total measured snapshot bytes retained across
	// all volatile exec seeds per SnapshotManager before evicting LRU entries.
	maxExecSeedBytes = 4 << 30 // 4 GiB

	// maxExecSeedDepth bounds the overlayfs parent chain length of a seed
	// snapshot. Once reached, the next exec flattens the seed into a fresh base
	// snapshot so Linux's overlayfs lowerdir limit is never approached and older
	// diff layers become eligible for garbage collection.
	maxExecSeedDepth = 16
)

type execSeedEntry struct {
	key        string
	snapshotID string
	leaseID    string
	sizeBytes  int64
	depth      int
	elem       *list.Element
}

type execSeedBucket struct {
	entries    map[string]*execSeedEntry
	lru        *list.List
	totalBytes int64
}

type execSeedStore struct {
	mu         sync.Mutex
	maxSeeds   int
	maxBytes   int64
	buckets    map[bkcache.SnapshotManager]*execSeedBucket
	bgWG       sync.WaitGroup
	remoteOnce sync.Once
	remote     *execSeedRemoteClient
}

func (s *execSeedStore) remoteClient() *execSeedRemoteClient {
	if s == globalExecSeeds {
		s.remoteOnce.Do(func() {
			if s.remote == nil {
				s.remote = newExecSeedRemoteFromEnv()
			}
		})
	}
	return s.remote
}

func (s *execSeedStore) waitAsync() {
	s.bgWG.Wait()
}

func newExecSeedStore(maxSeeds int, maxBytes int64) *execSeedStore {
	return &execSeedStore{
		maxSeeds: maxSeeds,
		maxBytes: maxBytes,
		buckets:  map[bkcache.SnapshotManager]*execSeedBucket{},
	}
}

var globalExecSeeds = newExecSeedStore(maxExecSeeds, maxExecSeedBytes)

func (s *execSeedStore) Get(ctx context.Context, cache bkcache.SnapshotManager, key string) (bkcache.ImmutableRef, int) {
	if cache == nil || key == "" {
		return nil, 0
	}
	s.mu.Lock()
	bucket := s.buckets[cache]
	if bucket == nil {
		s.mu.Unlock()
		return nil, 0
	}
	entry, ok := bucket.entries[key]
	if !ok {
		s.mu.Unlock()
		return nil, 0
	}
	snapshotID := entry.snapshotID
	depth := entry.depth
	bucket.lru.MoveToFront(entry.elem)
	s.mu.Unlock()

	ref, err := cache.GetBySnapshotID(ctx, snapshotID, bkcache.NoUpdateLastUsed)
	if err != nil {
		// The snapshot may have been pruned or evicted; drop the stale entry
		// and let the caller start from an empty directory.
		s.deleteIfSnapshot(cache, key, snapshotID)
		return nil, 0
	}
	return ref, depth
}

func (s *execSeedStore) deleteIfSnapshot(cache bkcache.SnapshotManager, key, snapshotID string) {
	var staleLeaseID string
	s.mu.Lock()
	if bucket := s.buckets[cache]; bucket != nil {
		if entry, ok := bucket.entries[key]; ok && entry.snapshotID == snapshotID {
			bucket.lru.Remove(entry.elem)
			delete(bucket.entries, key)
			bucket.totalBytes -= entry.sizeBytes
			staleLeaseID = entry.leaseID
		}
	}
	s.mu.Unlock()
	if staleLeaseID != "" {
		_ = cache.RemoveLease(context.Background(), staleLeaseID)
	}
}

// Put adopts ref under a dedicated volatile owner lease and stores it as the
// latest seed for key, releasing ref immediately after attaching the lease.
// Snapshot size measurement, byte-budget eviction, and old lease removal run
// asynchronously so withExec never blocks on disk walks during output commit.
func (s *execSeedStore) Put(ctx context.Context, cache bkcache.SnapshotManager, key string, ref bkcache.ImmutableRef, depth int) {
	if ref == nil {
		return
	}
	defer func() {
		_ = ref.Release(context.WithoutCancel(ctx))
	}()
	if cache == nil || key == "" {
		return
	}
	snapshotID := ref.SnapshotID()
	leaseID := bkcache.ExecSeedLeasePrefix + identity.NewID()
	if err := cache.AttachLease(context.WithoutCancel(ctx), leaseID, snapshotID); err != nil {
		slog.Warn("exec seed attach lease failed; skipping seed update", "seedKey", key, "error", err)
		return
	}

	limit := s.maxSeeds
	if limit <= 0 {
		limit = maxExecSeeds
	}
	byteLimit := s.maxBytes
	if byteLimit <= 0 {
		byteLimit = maxExecSeedBytes
	}
	var leasesToRemove []string
	s.mu.Lock()
	bucket := s.buckets[cache]
	if bucket == nil {
		bucket = &execSeedBucket{
			entries: map[string]*execSeedEntry{},
			lru:     list.New(),
		}
		s.buckets[cache] = bucket
	}
	if existing, ok := bucket.entries[key]; ok {
		if existing.leaseID != "" {
			leasesToRemove = append(leasesToRemove, existing.leaseID)
		}
		bucket.totalBytes -= existing.sizeBytes
		existing.snapshotID = snapshotID
		existing.leaseID = leaseID
		existing.sizeBytes = 0
		existing.depth = depth
		bucket.lru.MoveToFront(existing.elem)
	} else {
		entry := &execSeedEntry{
			key:        key,
			snapshotID: snapshotID,
			leaseID:    leaseID,
			depth:      depth,
		}
		entry.elem = bucket.lru.PushFront(entry)
		bucket.entries[key] = entry
	}
	for bucket.lru.Len() > limit {
		tail := bucket.lru.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(*execSeedEntry)
		bucket.lru.Remove(tail)
		delete(bucket.entries, evicted.key)
		bucket.totalBytes -= evicted.sizeBytes
		if evicted.leaseID != "" {
			leasesToRemove = append(leasesToRemove, evicted.leaseID)
		}
	}
	s.mu.Unlock()

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		bgCtx := context.Background()
		for _, oldLease := range leasesToRemove {
			_ = cache.RemoveLease(bgCtx, oldLease)
		}
		sizeBytes, err := cache.SnapshotSize(bgCtx, snapshotID)
		if err != nil || sizeBytes < 0 {
			return
		}
		var byteEvictedLeases []string
		s.mu.Lock()
		if bucket := s.buckets[cache]; bucket != nil {
			if cur, ok := bucket.entries[key]; ok && cur.snapshotID == snapshotID {
				bucket.totalBytes += sizeBytes - cur.sizeBytes
				cur.sizeBytes = sizeBytes
				for bucket.lru.Len() > 1 && bucket.totalBytes > byteLimit {
					tail := bucket.lru.Back()
					if tail == nil {
						break
					}
					evicted := tail.Value.(*execSeedEntry)
					bucket.lru.Remove(tail)
					delete(bucket.entries, evicted.key)
					bucket.totalBytes -= evicted.sizeBytes
					if evicted.leaseID != "" {
						byteEvictedLeases = append(byteEvictedLeases, evicted.leaseID)
					}
				}
			}
		}
		s.mu.Unlock()
		for _, oldLease := range byteEvictedLeases {
			_ = cache.RemoveLease(bgCtx, oldLease)
		}
	}()
	s.publishRemoteAsync(cache, key, snapshotID)
}

// Prune removes volatile exec seed leases for cache. When targetBytes < 0, all
// seeds for cache are evicted; otherwise LRU entries are evicted until at least
// targetBytes have been released (or no entries remain). Returns bytes evicted.
func (s *execSeedStore) Prune(ctx context.Context, cache bkcache.SnapshotManager, targetBytes int64) int64 {
	if cache == nil || targetBytes == 0 {
		return 0
	}
	var leasesToRemove []string
	var reclaimed int64
	s.mu.Lock()
	if bucket := s.buckets[cache]; bucket != nil {
		for bucket.lru.Len() > 0 {
			if targetBytes > 0 && reclaimed >= targetBytes {
				break
			}
			tail := bucket.lru.Back()
			if tail == nil {
				break
			}
			evicted := tail.Value.(*execSeedEntry)
			bucket.lru.Remove(tail)
			delete(bucket.entries, evicted.key)
			bucket.totalBytes -= evicted.sizeBytes
			reclaimed += evicted.sizeBytes
			if evicted.leaseID != "" {
				leasesToRemove = append(leasesToRemove, evicted.leaseID)
			}
		}
	}
	s.mu.Unlock()

	for _, leaseID := range leasesToRemove {
		_ = cache.RemoveLease(context.WithoutCancel(ctx), leaseID)
	}
	return reclaimed
}

// PruneExecSeeds evicts volatile exec seeds for cache under GC pressure or
// explicit cache prune. targetBytes < 0 evicts all seeds.
func PruneExecSeeds(ctx context.Context, cache bkcache.SnapshotManager, targetBytes int64) int64 {
	return globalExecSeeds.Prune(ctx, cache, targetBytes)
}

// prepareExecSeedMount creates an isolated writable snapshot for an exec's
// seedPath, initialized copy-on-write from the latest local snapshot matching
// seedKey (or empty when none exists). Concurrent execs with the same seedKey
// each receive their own private mutable snapshot and never lock or race.
func prepareExecSeedMount(
	ctx context.Context,
	cache bkcache.SnapshotManager,
	seedKey string,
	desc string,
) (bkcache.MutableRef, int, error) {
	prior, depth := globalExecSeeds.Get(ctx, cache, seedKey)
	if prior == nil {
		if hydrated, err := globalExecSeeds.hydrateFromRemote(ctx, cache, seedKey, desc); err != nil {
			slog.Warn("exec seed remote hydrate failed; starting empty", "seedKey", seedKey, "error", err)
		} else if hydrated != nil {
			return hydrated, 0, nil
		}
		m, err := cache.New(ctx, nil, bkcache.WithDescription(desc))
		return m, 0, err
	}
	defer func() {
		_ = prior.Release(context.WithoutCancel(ctx))
	}()

	if depth < maxExecSeedDepth {
		m, err := cache.New(ctx, prior, bkcache.WithDescription(desc))
		if err == nil {
			return m, depth + 1, nil
		}
		slog.Warn("exec seed CoW fork failed; starting empty", "seedKey", seedKey, "error", err)
		m, err = cache.New(ctx, nil, bkcache.WithDescription(desc))
		return m, 0, err
	}

	// Flatten into a fresh base snapshot to cap overlayfs parent depth.
	flat, err := cache.New(ctx, nil, bkcache.WithDescription(desc))
	if err != nil {
		return nil, 0, err
	}
	copyErr := MountRef(ctx, flat, func(destRoot string, destMnt *mount.Mount) error {
		copier, err := layercopy.NewCopier(layercopy.Mount{Root: destRoot, Mount: destMnt})
		if err != nil {
			return err
		}
		defer copier.Close()
		return MountRef(ctx, prior, func(srcRoot string, srcMnt *mount.Mount) error {
			return copier.Copy(ctx, layercopy.Mount{Root: srcRoot, Mount: srcMnt}, "/", "/", layercopy.CopyOptions{
				CopyDirContents: true,
				ReplaceExisting: true,
			})
		}, mountRefAsReadOnly)
	})
	if copyErr != nil {
		slog.Warn("exec seed flatten failed; starting empty", "seedKey", seedKey, "error", copyErr)
		_ = flat.Release(context.WithoutCancel(ctx))
		m, err := cache.New(ctx, nil, bkcache.WithDescription(desc))
		return m, 0, err
	}
	return flat, 0, nil
}
