package snapshots

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	ctdsnapshots "github.com/containerd/containerd/v2/core/snapshots"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// recountMetadataBytes counts what the store holds from its contents, as the
// store's counters should have counted it by each write, and fails unless
// each metadata's own count and the store's pending count match it too.
func recountMetadataBytes(t *testing.T, s *metadataStore) int64 {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var total int64
	for id, md := range s.refs {
		var own int64
		for _, v := range md.values {
			own += valueBytes(v)
		}
		for _, dt := range md.external {
			own += externalBytes(dt)
		}
		require.Equal(t, own, md.bytes, "the bytes %q's metadata holds", id)
		total += metadataBaseBytes(id) + own
	}
	for idx, set := range s.index {
		require.NotEmpty(t, set, "an empty set of index %q is kept", idx)
		total += indexSetBytes(idx)
		for id := range set {
			total += indexMemberBytes(id)
		}
	}
	var pending int64
	for id, dt := range s.pendingContentHashes {
		pending += pendingHashBytes(id, dt)
	}
	require.Equal(t, pending, s.pendingBytes, "the bytes the pending trees hold")
	return total + pending
}

// The store's byte count follows its contents through every write to its maps:
// creating and forgetting metadata, setting, replacing and clearing values and
// their indexes, in-memory external values, and loading hash records that
// wait for metadata or replace a loaded tree.
func TestMetadataStoreBytesFollowItsContentsThroughRandomWrites(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 11))
	s := newMetadataStore()
	cm := &snapshotManager{metadataStore: s, records: map[string]*cacheRecord{}}
	ids := make([]string, 12)
	for i := range ids {
		ids[i] = fmt.Sprintf("snapshot-%02d", i)
	}
	keys := []string{keyDiffID, keyBlob, keyDescription, keyImageRefs, keyMediaType}
	indexes := []string{"", "", "index:a", "index:b", "index:c"}
	externalKeys := []string{ContentHashMetadataKey, "other.external"}

	for step := range 3000 {
		id := ids[rng.IntN(len(ids))]
		key := keys[rng.IntN(len(keys))]
		index := indexes[rng.IntN(len(indexes))]
		value := strings.Repeat("v", rng.IntN(200))
		switch op := rng.IntN(8); op {
		case 0:
			s.getOrCreate(id)
		case 1, 2:
			require.NoError(t, s.getOrCreate(id).SetString(key, value, index))
		case 3:
			require.NoError(t, s.getOrCreate(id).ClearValueAndIndex(key, index))
		case 4:
			md := s.getOrCreate(id)
			require.NoError(t, md.queueValue(key, value, index))
			require.NoError(t, md.commitMetadata())
		case 5:
			dt := []byte(strings.Repeat("e", rng.IntN(300)))
			require.NoError(t, s.getOrCreate(id).SetExternal(externalKeys[rng.IntN(len(externalKeys))], dt))
		case 6:
			// A forget of metadata, or of a tree waiting for it.
			s.forget(id)
		case 7:
			// A load replaces what waits for metadata, and the tree of
			// metadata that exists.
			var rows []SnapshotContentHashRow
			for range rng.IntN(5) {
				rows = append(rows, SnapshotContentHashRow{
					SnapshotID: ids[rng.IntN(len(ids))],
					Data:       []byte(strings.Repeat("h", 1+rng.IntN(100))),
				})
			}
			require.NoError(t, cm.LoadPersistentMetadata(PersistentMetadataRows{ContentHashes: rows}))
		}
		require.Equal(t, recountMetadataBytes(t, s), s.bytes.Load(), "after step %d", step)
	}
	for _, id := range ids {
		s.forget(id)
	}
	require.Equal(t, int64(0), s.bytes.Load())
	require.Equal(t, int64(0), recountMetadataBytes(t, s))
}

// A value that gets bigger makes the store count more, and the count falls
// back when the value goes: what the count measures is what the value holds.
func TestMetadataStoreBytesGrowWithValuesAndExternalData(t *testing.T) {
	t.Parallel()

	s := newMetadataStore()
	md := s.getOrCreate("snapshot-a")
	base := s.memoryBytes()
	require.Greater(t, base, int64(0))

	require.NoError(t, md.SetString(keyDescription, strings.Repeat("d", 1000), "index:d"))
	withValue := s.memoryBytes()
	require.GreaterOrEqual(t, withValue-base, int64(1000+len("index:d")))

	require.NoError(t, md.SetExternal("other.external", make([]byte, 5000)))
	withExternal := s.memoryBytes()
	require.GreaterOrEqual(t, withExternal-withValue, int64(5000))

	require.NoError(t, md.ClearValueAndIndex(keyDescription, "index:"))
	require.Equal(t, withExternal-(withValue-base), s.memoryBytes(), "clearing the value gives back exactly what it took")

	s.forget("snapshot-a")
	require.Equal(t, int64(0), s.memoryBytes())
}

// groupBytes is the bytes of each group of the manager's maps (managerMemory).
type groupBytes struct{ records, imported, content, owned, leases int64 }

func setsBytes[M comparable](sets map[string]map[M]struct{}, memberBytes int64) int64 {
	var n int64
	for _, set := range sets {
		n += setBytes + int64(len(set))*memberBytes
	}
	return n
}

// recountManagerMaps counts what the manager's maps hold from their contents, as
// the counters of the helpers that write them should have counted it.
func recountManagerMaps(cm *snapshotManager) groupBytes {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return groupBytes{
		records:  int64(len(cm.records)) * recordBytes,
		imported: int64(len(cm.importedLayerByBlob)+len(cm.importedLayerByDiff)) * importedLayerBytes,
		content:  setsBytes(cm.snapshotContentDigests, blobMemberBytes),
		owned:    setsBytes(cm.snapshotContentOwned, blobMemberBytes),
		leases: setsBytes(cm.snapshotOwnerLeases, idMemberBytes) +
			setsBytes(cm.leaseOwnedSnapshots, idMemberBytes),
	}
}

func countedManagerMaps(cm *snapshotManager) groupBytes {
	return groupBytes{
		records:  cm.mem.records.Load(),
		imported: cm.mem.imported.Load(),
		content:  cm.mem.content.Load(),
		owned:    cm.mem.owned.Load(),
		leases:   cm.mem.leases.Load(),
	}
}

// The manager's byte count follows its maps through every write to them: records
// made and deleted, imported layers set again and deleted, blobs recorded,
// attached to owners and forgotten, owners added and a lease removed, and a load
// that replaces what was there. The maps that nothing wrote to yet start nil.
func TestManagerMapBytesFollowTheirContentsThroughRandomWrites(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 5))
	cm := &snapshotManager{
		metadataStore:          newMetadataStore(),
		records:                map[string]*cacheRecord{},
		snapshotContentDigests: map[string]map[digest.Digest]struct{}{},
		snapshotContentOwned:   map[string]map[digest.Digest]struct{}{},
		importedLayerByBlob:    map[ImportedLayerBlobKey]string{},
		importedLayerByDiff:    map[ImportedLayerDiffKey]string{},
	}
	snapshots := make([]string, 6)
	leases := make([]string, 4)
	digests := make([]digest.Digest, 5)
	for i := range snapshots {
		snapshots[i] = fmt.Sprintf("snapshot-%02d", i)
	}
	for i := range leases {
		leases[i] = fmt.Sprintf("lease-%d", i)
	}
	for i := range digests {
		digests[i] = digest.FromString(fmt.Sprintf("blob-%d", i))
	}
	pick := func(xs []string) string { return xs[rng.IntN(len(xs))] }
	blobKey := func() ImportedLayerBlobKey {
		return ImportedLayerBlobKey{ParentSnapshotID: pick(snapshots), BlobDigest: digests[rng.IntN(len(digests))]}
	}
	diffKey := func() ImportedLayerDiffKey {
		return ImportedLayerDiffKey{ParentSnapshotID: pick(snapshots), DiffID: digests[rng.IntN(len(digests))]}
	}

	for step := range 4000 {
		op := rng.IntN(12)
		if op == 11 {
			// A load starts every map again from its rows.
			var rows PersistentMetadataRows
			for range rng.IntN(6) {
				rows.SnapshotContent = append(rows.SnapshotContent, SnapshotContentRow{SnapshotID: pick(snapshots), Digest: digests[rng.IntN(len(digests))]})
				rows.ImportedByBlob = append(rows.ImportedByBlob, ImportedLayerBlobRow{ParentSnapshotID: pick(snapshots), BlobDigest: digests[rng.IntN(len(digests))], SnapshotID: pick(snapshots)})
				rows.ImportedByDiff = append(rows.ImportedByDiff, ImportedLayerDiffRow{ParentSnapshotID: pick(snapshots), DiffID: digests[rng.IntN(len(digests))], SnapshotID: pick(snapshots)})
			}
			require.NoError(t, cm.LoadPersistentMetadata(rows))
		} else {
			cm.mu.Lock()
			switch op {
			case 0:
				cm.setRecordLocked(pick(snapshots), &cacheRecord{})
			case 1:
				cm.deleteRecordLocked(pick(snapshots))
			case 2:
				cm.setImportedByBlobLocked(blobKey(), pick(snapshots))
			case 3:
				cm.deleteImportedByBlobLocked(blobKey())
			case 4:
				cm.setImportedByDiffLocked(diffKey(), pick(snapshots))
			case 5:
				cm.deleteImportedByDiffLocked(diffKey())
			case 6:
				cm.recordContentLocked(pick(snapshots), digests[rng.IntN(len(digests))])
			case 7:
				cm.markContentOwnedLocked(pick(snapshots), digests[rng.IntN(len(digests))])
			case 8:
				cm.forgetContentLocked(pick(snapshots))
			case 9:
				cm.addOwnerLocked(pick(snapshots), pick(leases))
			case 10:
				cm.removeOwnerLeaseLocked(pick(leases))
			}
			cm.mu.Unlock()
		}
		require.Equal(t, recountManagerMaps(cm), countedManagerMaps(cm), "after step %d (op %d)", step, op)
	}
	for _, lease := range leases {
		cm.mu.Lock()
		cm.removeOwnerLeaseLocked(lease)
		cm.mu.Unlock()
	}
	require.Empty(t, cm.snapshotOwnerLeases)
	require.Empty(t, cm.leaseOwnedSnapshots)
	require.Equal(t, int64(0), cm.mem.leases.Load(), "no lease, no bytes of owners")
}

// The content-hash files' byte count follows the trees they keep on disk, in
// memory when a write fails, and the files left to delete.
func TestContentHashFilesBytesFollowTheirContentsThroughRandomWrites(t *testing.T) {
	t.Parallel()

	files, err := newContentHashFiles(t.TempDir())
	require.NoError(t, err)
	fail := failWrites(files)
	rng := rand.New(rand.NewPCG(9, 2))
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("snapshot-%02d", i)
	}
	recount := func() int64 {
		files.mu.Lock()
		defer files.mu.Unlock()
		n := int64(len(files.ids)+len(files.orphans)) * hashFileIDBytes
		for id, dt := range files.mem {
			n += memTreeBytes(id, dt)
		}
		return n
	}

	for step := range 600 {
		id := ids[rng.IntN(len(ids))]
		tree := []byte(strings.Repeat("t", rng.IntN(400)))
		switch op := rng.IntN(6); op {
		case 0, 1:
			require.NoError(t, files.store(id, tree, nil))
		case 2:
			// A write that fails keeps the tree in memory.
			fail.Store(true)
			require.Error(t, files.store(id, tree, nil))
			fail.Store(false)
		case 3:
			files.remove(id, nil)
		case 4:
			require.NoError(t, files.purge())
		case 5:
			files.mu.Lock()
			require.NoError(t, files.unlinkLocked(id))
			files.mu.Unlock()
		}
		require.Equal(t, recount(), files.bytes.Load(), "after step %d", step)
	}
	for _, id := range ids {
		files.remove(id, nil)
	}
	require.NoError(t, files.purge())
	require.Equal(t, int64(0), files.bytes.Load())
}

// The manager's byte count is its maps' and the store's and the files', and a
// reader gets it while a writer holds every lock a write takes.
func TestMemoryBytesSumsTheManagersMapsAndWaitsForNoLock(t *testing.T) {
	t.Parallel()

	cm := &snapshotManager{
		metadataStore:          newMetadataStore(),
		records:                map[string]*cacheRecord{},
		snapshotContentDigests: map[string]map[digest.Digest]struct{}{},
		snapshotContentOwned:   map[string]map[digest.Digest]struct{}{},
		importedLayerByBlob:    map[ImportedLayerBlobKey]string{},
		importedLayerByDiff:    map[ImportedLayerDiffKey]string{},
		snapshotOwnerLeases:    map[string]map[string]struct{}{},
		leaseOwnedSnapshots:    map[string]map[string]struct{}{},
	}
	files, err := newContentHashFiles(t.TempDir())
	require.NoError(t, err)
	cm.metadataStore.hashFiles = files
	empty := cm.MemoryBytes()

	cm.mu.Lock()
	for i := range 100 {
		id := fmt.Sprintf("snapshot-%d", i)
		cm.setRecordLocked(id, &cacheRecord{})
		for j := range 4 {
			cm.recordContentLocked(id, digest.FromString(fmt.Sprintf("%d-%d", i, j)))
		}
	}
	cm.mu.Unlock()
	withMaps := cm.MemoryBytes()
	require.Equal(t, 100*recordBytes+100*(setBytes+4*blobMemberBytes), withMaps-empty)

	// A tree in memory counts, and so does a snapshot's metadata.
	files.mu.Lock()
	files.setMemLocked("snapshot-x", make([]byte, 4096))
	files.mu.Unlock()
	require.NoError(t, cm.metadataStore.getOrCreate("snapshot-y").SetString(keyDescription, strings.Repeat("d", 1000), ""))
	withFiles := cm.MemoryBytes()
	require.GreaterOrEqual(t, withFiles-withMaps, int64(4096+1000))

	// Holding the manager's lock, the store's and the files' doesn't stop a
	// reader.
	cm.mu.Lock()
	cm.metadataStore.mu.Lock()
	files.mu.Lock()
	got := make(chan int64, 1)
	go func() { got <- cm.MemoryBytes() }()
	select {
	case n := <-got:
		require.Equal(t, withFiles, n)
	case <-time.After(5 * time.Second):
		t.Error("MemoryBytes waited for a lock")
	}
	files.mu.Unlock()
	cm.metadataStore.mu.Unlock()
	cm.mu.Unlock()
}

// liveHeapBytes is the heap the program holds after two collections.
func liveHeapBytes() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// The parts of the manager's byte count are the groups of its maps, each grows
// with the writes to the maps it counts, and they add up to the total.
func TestMemoryPartsAddUpToMemoryBytes(t *testing.T) {
	t.Parallel()

	cm := &snapshotManager{
		metadataStore:          newMetadataStore(),
		records:                map[string]*cacheRecord{},
		snapshotContentDigests: map[string]map[digest.Digest]struct{}{},
		snapshotContentOwned:   map[string]map[digest.Digest]struct{}{},
		importedLayerByBlob:    map[ImportedLayerBlobKey]string{},
		importedLayerByDiff:    map[ImportedLayerDiffKey]string{},
		snapshotOwnerLeases:    map[string]map[string]struct{}{},
		leaseOwnedSnapshots:    map[string]map[string]struct{}{},
	}
	files, err := newContentHashFiles(t.TempDir())
	require.NoError(t, err)
	cm.metadataStore.hashFiles = files

	parts := func() map[string]int64 {
		got := map[string]int64{}
		var sum int64
		for _, part := range cm.MemoryParts() {
			_, dup := got[part.Name]
			require.False(t, dup, part.Name)
			got[part.Name] = part.Bytes
			sum += part.Bytes
		}
		require.Equal(t, cm.MemoryBytes(), sum, "the parts add up to the total")
		return got
	}
	empty := parts()
	require.Len(t, empty, 7)

	cm.mu.Lock()
	cm.setRecordLocked("snapshot-1", &cacheRecord{})
	cm.recordContentLocked("snapshot-1", digest.FromString("a"))
	cm.markContentOwnedLocked("snapshot-1", digest.FromString("a"))
	cm.addOwnerLocked("snapshot-1", "lease-1")
	cm.setImportedByBlobLocked(ImportedLayerBlobKey{}, "snapshot-1")
	cm.mu.Unlock()
	files.mu.Lock()
	files.setMemLocked("snapshot-1", make([]byte, 4096))
	files.mu.Unlock()
	require.NoError(t, cm.metadataStore.getOrCreate("snapshot-1").SetString(keyDescription, "described", ""))

	after := parts()
	for _, name := range []string{"records", "imported", "content", "owned", "leases", "metadata", "hash_files"} {
		require.Greater(t, after[name], empty[name], "%s grows with its writes", name)
	}
	require.Equal(t, recordBytes, after["records"]-empty["records"])
	require.Equal(t, 2*(setBytes+idMemberBytes), after["leases"]-empty["leases"], "an owner is a member of two sets")
}

// A manager that holds many snapshots counts about the heap they take. Each
// snapshot has the metadata of a layer, a record, an imported layer, the blob it
// was made from, and the leases that own it; the counted bytes are compared with
// the heap a collection finds live, which is what the engine's memory limit
// meets. The count is meant to sit within a band of the heap, not to be equal:
// the allocator rounds, and a map's slack moves with its size.
func TestMemoryBytesTracksTheHeapOfALoadedManager(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const (
		snapshots = 20000
		owners    = 8
	)
	cm := &snapshotManager{
		metadataStore:          newMetadataStore(),
		records:                map[string]*cacheRecord{},
		snapshotContentDigests: map[string]map[digest.Digest]struct{}{},
		snapshotContentOwned:   map[string]map[digest.Digest]struct{}{},
		importedLayerByBlob:    map[ImportedLayerBlobKey]string{},
		importedLayerByDiff:    map[ImportedLayerDiffKey]string{},
		snapshotOwnerLeases:    map[string]map[string]struct{}{},
		leaseOwnedSnapshots:    map[string]map[string]struct{}{},
	}
	leaseIDs := make([]string, owners)
	for i := range leaseIDs {
		leaseIDs[i] = fmt.Sprintf("lease-%020d", i)
	}
	// The setup's own garbage is collected before the base is taken.
	base := liveHeapBytes()
	var parent string
	for i := range snapshots {
		id := fmt.Sprintf("%025d", i)
		blob := digest.FromString(id + "-blob")
		diff := digest.FromString(id + "-diff")
		md := cm.metadataStore.getOrCreate(id)
		for _, set := range []struct{ key, value, index string }{
			{keySnapshot, id, "snapshot:" + id},
			{keyBlob, string(blob), "blob:" + string(blob)},
			{keyDiffID, string(diff), "diffid:" + string(diff)},
			{keyMediaType, "application/vnd.oci.image.layer.v1.tar+gzip", ""},
			{keyLayerType, "unknown", ""},
			{keyRecordType, "regular", ""},
			{keyDescription, "pulled from docker.io/library/example:" + id[10:], ""},
			{keyImageRefs, "docker.io/library/example:" + id[10:], ""},
			{keyCreatedAt, "2026-12-09T08:00:00.123456789Z", ""},
			{keyUsageCount, "12", ""},
		} {
			require.NoError(t, md.SetString(set.key, set.value, set.index))
		}
		cm.mu.Lock()
		cm.setRecordLocked(id, &cacheRecord{md: md})
		cm.setImportedByBlobLocked(ImportedLayerBlobKey{ParentSnapshotID: parent, BlobDigest: blob}, id)
		cm.setImportedByDiffLocked(ImportedLayerDiffKey{ParentSnapshotID: parent, DiffID: diff}, id)
		cm.recordContentLocked(id, blob)
		if i%2 == 0 {
			cm.markContentOwnedLocked(id, blob)
		}
		// AttachLease passes a new string for each snapshot of a chain it walks.
		cm.addOwnerLocked(strings.Clone(id), leaseIDs[i%owners])
		cm.addOwnerLocked(strings.Clone(id), leaseIDs[(i+3)%owners])
		cm.mu.Unlock()
		parent = id
	}
	heap := liveHeapBytes() - base
	counted := cm.MemoryBytes()
	runtime.KeepAlive(cm)
	ratio := float64(counted) / float64(heap)
	t.Logf("%d snapshots: counted %d bytes, the heap holds %d, ratio %.2f (%d bytes a snapshot counted, %d held)",
		snapshots, counted, heap, ratio, counted/snapshots, heap/snapshots)
	require.InDelta(t, 1.1, ratio, 0.3, "counted bytes against live heap")
}

// The sets of owners hold the string of the snapshot's metadata for its ID, and
// not the one a caller passes: AttachLease walks a chain of parents with a new
// string for each step, so a set that kept it would hold a copy of each ID for every
// lease that owns the snapshot. Every key of the owners' set and every member of a
// lease's set share their characters with the metadata's ID, however many leases
// attach, and the counted bytes are what the sets hold. A snapshot with no
// metadata is held by the string it is given.
func TestOwnerSetsHoldTheIDStringOfTheirSnapshotsMetadata(t *testing.T) {
	t.Parallel()

	cm := &snapshotManager{
		metadataStore:       newMetadataStore(),
		records:             map[string]*cacheRecord{},
		snapshotOwnerLeases: map[string]map[string]struct{}{},
		leaseOwnedSnapshots: map[string]map[string]struct{}{},
	}
	const snapshots, leases = 40, 6
	ids := make([]string, snapshots)
	for i := range ids {
		ids[i] = fmt.Sprintf("%025d", i)
		cm.metadataStore.getOrCreate(ids[i])
	}

	// Each lease owns a chain of the snapshots below some top, as AttachLease
	// records it: a new string for each snapshot, and the lease's own string.
	for l := range leases {
		leaseID := fmt.Sprintf("lease-%d", l)
		cm.mu.Lock()
		for i := range ids[:snapshots-l*5] {
			fresh := strings.Clone(ids[i])
			require.False(t, sameStringBytes(fresh, ids[i]), "the string passed is a copy")
			cm.addOwnerLocked(fresh, leaseID)
		}
		cm.mu.Unlock()
	}

	cm.mu.Lock()
	require.Len(t, cm.snapshotOwnerLeases, snapshots)
	require.Len(t, cm.leaseOwnedSnapshots, leases)
	requireOwnersShareMetadataIDs(t, cm)

	// A snapshot with no metadata is in both sets under the string it is given.
	loose := strings.Clone("loose-snapshot")
	cm.addOwnerLocked(loose, "lease-0")
	require.Contains(t, cm.snapshotOwnerLeases["loose-snapshot"], "lease-0")
	require.Contains(t, cm.leaseOwnedSnapshots["lease-0"], "loose-snapshot")
	var heldKey, heldMember bool
	for key := range cm.snapshotOwnerLeases {
		if key == "loose-snapshot" {
			heldKey = sameStringBytes(key, loose)
		}
	}
	for member := range cm.leaseOwnedSnapshots["lease-0"] {
		if member == "loose-snapshot" {
			heldMember = sameStringBytes(member, loose)
		}
	}
	require.True(t, heldKey, "the key is the string given")
	require.True(t, heldMember, "the member is the string given")
	cm.mu.Unlock()
	require.Equal(t, recountManagerMaps(cm).leases, cm.mem.leases.Load(), "the counted bytes are what the sets hold")

	// Removing the leases gives back every byte the sets took.
	cm.mu.Lock()
	for l := range leases {
		cm.removeOwnerLeaseLocked(fmt.Sprintf("lease-%d", l))
	}
	cm.mu.Unlock()
	require.Empty(t, cm.snapshotOwnerLeases)
	require.Empty(t, cm.leaseOwnedSnapshots)
	require.Equal(t, int64(0), cm.mem.leases.Load())
}

func sameStringBytes(a, b string) bool { return unsafe.StringData(a) == unsafe.StringData(b) }

// requireOwnersShareMetadataIDs fails unless every key of the owners' sets and every
// member of a lease's set is the string that the metadata of its snapshot holds.
// Requires cm.mu.
func requireOwnersShareMetadataIDs(t *testing.T, cm *snapshotManager) {
	t.Helper()
	for key, owners := range cm.snapshotOwnerLeases {
		md, ok := cm.metadataStore.get(key)
		require.True(t, ok, "metadata of %s", key)
		require.True(t, sameStringBytes(key, md.ID()), "the key of the owners of %s", key)
		require.NotEmpty(t, owners)
	}
	for leaseID, owned := range cm.leaseOwnedSnapshots {
		for member := range owned {
			md, ok := cm.metadataStore.get(member)
			require.True(t, ok, "metadata of %s", member)
			require.True(t, sameStringBytes(member, md.ID()), "the member %s of %s", member, leaseID)
		}
	}
}

// freshStatSnapshotter gives back new strings for the name and the parent of a
// snapshot each time it is asked, as containerd's snapshotter does when it reads
// them from its database.
type freshStatSnapshotter struct{ MergeSnapshotter }

func (sn freshStatSnapshotter) Stat(ctx context.Context, key string) (ctdsnapshots.Info, error) {
	info, err := sn.MergeSnapshotter.Stat(ctx, key)
	info.Name = strings.Clone(info.Name)
	info.Parent = strings.Clone(info.Parent)
	return info, err
}

// AttachLease walks the chain of the snapshot it is given, a new string for each
// step from each Stat, and records the lease as an owner of each snapshot. The
// owners' sets hold the strings of the snapshots' metadata and not the ones the
// walk made, however many leases attach to the chain. For a chain whose snapshots
// have no metadata the sets hold the strings of the walk, and a lease's removal
// takes it from both.
func TestAttachLeaseOwnerSetsShareTheMetadataIDsOfTheChain(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cm := newApplySnapshotDiffTestManager(t)
	cm.Snapshotter = freshStatSnapshotter{cm.Snapshotter}
	chain := func(prefix string, depth int, metadata bool) []string {
		ids := make([]string, depth)
		parent := ""
		for i := range ids {
			ids[i] = fmt.Sprintf("%s%020d", prefix, i)
			if metadata {
				cm.metadataStore.getOrCreate(ids[i])
			}
			require.NoError(t, cm.Snapshotter.Prepare(ctx, ids[i], parent))
			parent = ids[i]
		}
		return ids
	}
	const depth, leases = 12, 4
	ids := chain("with-metadata-", depth, true)
	for l := range leases {
		require.NoError(t, cm.AttachLease(ctx, fmt.Sprintf("lease-%d", l), strings.Clone(ids[depth-1])))
	}

	cm.mu.Lock()
	require.Len(t, cm.snapshotOwnerLeases, depth)
	require.Len(t, cm.leaseOwnedSnapshots, leases)
	for _, owned := range cm.leaseOwnedSnapshots {
		require.Len(t, owned, depth)
	}
	for _, id := range ids {
		md, ok := cm.metadataStore.get(id)
		require.True(t, ok)
		require.Len(t, cm.snapshotOwnerLeases[md.ID()], leases)
	}
	requireOwnersShareMetadataIDs(t, cm)
	cm.mu.Unlock()

	// A chain with no metadata: both sets list each snapshot and lease, under
	// the strings the walk gave, and removing the leases takes them out.
	loose := chain("no-metadata-", 3, false)
	for l := range 2 {
		require.NoError(t, cm.AttachLease(ctx, fmt.Sprintf("loose-lease-%d", l), loose[2]))
	}
	cm.mu.Lock()
	for _, id := range loose {
		require.Len(t, cm.snapshotOwnerLeases[id], 2, "owners of %s", id)
		for l := range 2 {
			require.Contains(t, cm.leaseOwnedSnapshots[fmt.Sprintf("loose-lease-%d", l)], id)
		}
	}
	cm.mu.Unlock()
	for l := range 2 {
		require.NoError(t, cm.RemoveLease(ctx, fmt.Sprintf("loose-lease-%d", l)))
	}
	cm.mu.Lock()
	for _, id := range loose {
		require.NotContains(t, cm.snapshotOwnerLeases, id)
	}
	require.Len(t, cm.snapshotOwnerLeases, depth)
	requireOwnersShareMetadataIDs(t, cm)
	cm.mu.Unlock()
	for l := range leases {
		require.NoError(t, cm.RemoveLease(ctx, fmt.Sprintf("lease-%d", l)))
	}
	require.Empty(t, cm.snapshotOwnerLeases)
	require.Empty(t, cm.leaseOwnedSnapshots)
	require.Equal(t, int64(0), cm.mem.leases.Load())
}
