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

	"github.com/dagger/dagger/util/heapmodel"
)

// recountMetadataBytes counts what the store holds from its contents, as the
// store's counters should have counted it by each write, and fails unless
// each metadata's own count and the store's pending count match it too.
func recountMetadataBytes(t *testing.T, s *metadataStore) int64 {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Each map is counted by the entries it holds: what its layout takes of
	// the heap for them, less the header that the base of its owner counts.
	total := pointerMapLayout.Bytes(len(s.refs)) - mapHeaderBytes
	for id, md := range s.refs {
		// The base of the metadata counts the header of the values map, and the
		// external map's header is counted when it is made.
		own := pointerMapLayout.Bytes(len(md.values)) - mapHeaderBytes
		if md.external != nil {
			own += bytesMapLayout.Bytes(len(md.external))
		}
		for _, v := range md.values {
			own += valueBytes(v)
		}
		for _, dt := range md.external {
			own += externalBytes(dt)
		}
		require.Equal(t, own, md.bytes, "the bytes %q's metadata holds", id)
		total += metadataBaseBytes(id) + own
	}
	total += pointerMapLayout.Bytes(len(s.index)) - mapHeaderBytes
	for idx, set := range s.index {
		require.NotEmpty(t, set, "an empty set of index %q is kept", idx)
		total += stringBytes(len(idx)) + setMapLayout.Bytes(len(set))
	}
	pending := bytesMapLayout.Bytes(len(s.pendingContentHashes)) - mapHeaderBytes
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

// setsBytes is what a map of sets takes by its layout: the entries of the map,
// and for each set its key and its members, whose extra bytes are memberExtra.
func setsBytes[M comparable](sets map[string]map[M]struct{}, memberExtra int64) int64 {
	n := pointerMapLayout.Bytes(len(sets)) - mapHeaderBytes
	for _, set := range sets {
		n += snapshotIDBytes + setMapLayout.Bytes(len(set)) + int64(len(set))*memberExtra
	}
	return n
}

// mapBytes is what a map of n entries takes by its layout, less its header, with
// the bytes the entries take besides their slots.
func mapBytes(layout heapmodel.MapLayout, n int, extra int64) int64 {
	return layout.Bytes(n) - mapHeaderBytes + int64(n)*extra
}

// recountManagerMaps counts what the manager's maps hold from their contents, as
// the counters of the helpers that write them should have counted it.
func recountManagerMaps(cm *snapshotManager) groupBytes {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return groupBytes{
		records: mapBytes(pointerMapLayout, len(cm.records), recordBytes),
		imported: mapBytes(importedMapLayout, len(cm.importedLayerByBlob), importedLayerBytes) +
			mapBytes(importedMapLayout, len(cm.importedLayerByDiff), importedLayerBytes),
		content: setsBytes(cm.snapshotContentDigests, blobMemberBytes),
		owned:   setsBytes(cm.snapshotContentOwned, blobMemberBytes),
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
		n := mapBytes(setMapLayout, len(files.ids), hashFileIDBytes) +
			mapBytes(setMapLayout, len(files.orphans), hashFileIDBytes) +
			mapBytes(bytesMapLayout, len(files.mem), 0)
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
	require.Equal(t,
		mapBytes(pointerMapLayout, 100, recordBytes)+
			mapBytes(pointerMapLayout, 100, snapshotIDBytes+setMapLayout.Bytes(4)+4*blobMemberBytes),
		withMaps-empty)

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

// The records that Merge and ApplySnapshotDiff make are counted like every other
// record: after each call, the count of the records' map is what recounting the
// map gives.
func TestRecordsOfMergesAndDiffsAreCounted(t *testing.T) {
	t.Parallel()

	cm := newApplySnapshotDiffTestManager(t)
	lower := addApplySnapshotDiffTestImmutable(t, cm, "lower-snapshot")
	upper := addApplySnapshotDiffTestImmutable(t, cm, "upper-snapshot")
	require.Equal(t, recountManagerMaps(cm).records, cm.mem.records.Load(), "before")

	_, err := cm.Merge(context.Background(), []ImmutableRef{lower, upper})
	require.NoError(t, err)
	require.Equal(t, recountManagerMaps(cm).records, cm.mem.records.Load(), "after Merge")

	_, err = cm.ApplySnapshotDiff(context.Background(), lower, upper)
	require.NoError(t, err)
	require.Equal(t, recountManagerMaps(cm).records, cm.mem.records.Load(), "after ApplySnapshotDiff")
	require.Len(t, cm.records, 4)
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
	require.Equal(t, pointerMapLayout.Step(1)+recordBytes, after["records"]-empty["records"])
	require.Equal(t, 2*(setEntryBytes(1)+setMapLayout.Step(1)+idMemberBytes), after["leases"]-empty["leases"], "an owner is a member of two sets")
}

// A manager that holds many snapshots counts about the heap they take. Each
// snapshot has the metadata of a layer, a record, an imported layer, the blob it
// was made from, and the leases that own it; the counted bytes are compared with
// the heap a collection finds live, which is what the engine's memory limit
// meets. The count is a model of the runtime's layout and not the heap, so it is
// meant to sit within a band of the heap and not to be equal: it takes a map
// at the length it holds, and the allocator's classes for each object, and it
// does not know what a string shares with another.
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
		// Each map gets strings of its own, as a manager that was loaded from its
		// database has them: the count takes each string it holds at its size
		// class, so strings that the maps shared would be counted again.
		own := strings.Clone
		ownDigest := func(d digest.Digest) digest.Digest { return digest.Digest(strings.Clone(string(d))) }
		cm.mu.Lock()
		cm.setRecordLocked(id, &cacheRecord{md: md})
		cm.setImportedByBlobLocked(ImportedLayerBlobKey{ParentSnapshotID: own(parent), BlobDigest: ownDigest(blob)}, own(id))
		cm.setImportedByDiffLocked(ImportedLayerDiffKey{ParentSnapshotID: own(parent), DiffID: ownDigest(diff)}, own(id))
		cm.recordContentLocked(own(id), ownDigest(blob))
		if i%2 == 0 {
			cm.markContentOwnedLocked(own(id), ownDigest(blob))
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
	require.InDelta(t, 1.0, ratio, 0.15, "counted bytes against live heap")
}

// restoredHeap loads rows into a manager that has metadata for snapshots
// snapshots, and returns it with the bytes that the load added to its count and to
// the live heap. The rows are made after the heap is read, as a load of rows
// from the database makes them, each with strings of its own.
func restoredHeap(t *testing.T, snapshots int, rows func(ids []string) PersistentMetadataRows) (cm *snapshotManager, counted, heap int64) {
	t.Helper()
	cm = &snapshotManager{
		metadataStore:       newMetadataStore(),
		records:             map[string]*cacheRecord{},
		snapshotOwnerLeases: map[string]map[string]struct{}{},
		leaseOwnedSnapshots: map[string]map[string]struct{}{},
	}
	ids := make([]string, snapshots)
	for i := range ids {
		ids[i] = fmt.Sprintf("%025d", i)
		cm.metadataStore.getOrCreate(ids[i])
	}
	base := liveHeapBytes()
	before := cm.MemoryBytes()

	require.NoError(t, cm.LoadPersistentMetadata(rows(ids)))

	heap = int64(liveHeapBytes() - base)
	counted = cm.MemoryBytes() - before
	// The array of the ids is part of the base, so it is live at both readings.
	runtime.KeepAlive(ids)
	runtime.KeepAlive(cm)
	return cm, counted, heap
}

// A restore loads rows that are not one to one with the entries of the maps they
// make: a snapshot has a row for each of its blobs, so the map of its blobs has an
// entry for every few rows. The bytes counted for a restore are compared with the
// heap it leaves. A map made at the size of its rows would keep the tables of all
// of them, though the count follows its entries.
func TestLoadPersistentMetadataCountsTheBlobsItRetains(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const (
		snapshots = 4000
		blobs     = 5
	)
	_, counted, heap := restoredHeap(t, snapshots, func(ids []string) PersistentMetadataRows {
		var rows PersistentMetadataRows
		for i, id := range ids {
			for j := range blobs {
				rows.SnapshotContent = append(rows.SnapshotContent, SnapshotContentRow{
					SnapshotID: strings.Clone(id),
					Digest:     digest.FromString(fmt.Sprintf("blob-%d-%d", i, j)),
				})
			}
		}
		return rows
	})
	ratio := float64(counted) / float64(heap)
	t.Logf("a restore of %d snapshots with %d blobs each: counted %d bytes, the heap holds %d, ratio %.2f", snapshots, blobs, counted, heap, ratio)
	require.InDelta(t, 1.0, ratio, 0.1, "counted bytes against live heap")
}

// The hash of a snapshot whose metadata exists is kept by that metadata, and the
// map of hashes that wait for metadata stays empty: the database keeps one hash
// for each snapshot, so a restore's rows are as many as the snapshots, and all of
// them are for metadata that exists. A map made at the size of its rows would keep
// the tables of every row, though the count of the map is none.
func TestLoadPersistentMetadataCountsTheHashesOfExistingMetadata(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const snapshots = 4000
	cm, counted, heap := restoredHeap(t, snapshots, func(ids []string) PersistentMetadataRows {
		var rows PersistentMetadataRows
		for _, id := range ids {
			rows.ContentHashes = append(rows.ContentHashes, SnapshotContentHashRow{
				SnapshotID: strings.Clone(id),
				Data:       make([]byte, 8),
			})
		}
		return rows
	})
	require.Empty(t, cm.metadataStore.pendingContentHashes, "every hash is of metadata that exists")
	ratio := float64(counted) / float64(heap)
	t.Logf("a restore of the hashes of %d snapshots with metadata: counted %d bytes, the heap holds %d, ratio %.2f", snapshots, counted, heap, ratio)
	require.InDelta(t, 1.0, ratio, 0.1, "counted bytes against live heap")
}

// A set of a few members takes a whole group of its map, whose slots are padded to
// a word as the runtime lays them out (heapmodel's set layout), and each of the sets
// is a header, a key and an entry of the map of the sets. The count of sets of
// three members, made by the manager's own helper, is compared with their heap.
func TestSetsOfAFewMembersAreCountedAtTheHeapTheyTake(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const sets = 20000
	base := liveHeapBytes()
	byID := map[string]map[digest.Digest]struct{}{}
	var counted int64
	for i := range sets {
		id := fmt.Sprintf("%025d", i)
		for j := range 3 {
			counted += addToSet(byID, id, digest.Digest(fmt.Sprintf("sha256:%064d", i*3+j)), blobMemberBytes)
		}
	}
	heap := liveHeapBytes() - base
	runtime.KeepAlive(byID)
	ratio := float64(counted) / float64(heap)
	t.Logf("%d sets of 3 members: counted %d bytes, the heap holds %d, ratio %.2f", sets, counted, heap, ratio)
	require.InDelta(t, 1.0, ratio, 0.1, "counted bytes against live heap")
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
