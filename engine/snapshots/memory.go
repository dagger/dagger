package snapshots

import (
	"sync/atomic"
	"unsafe"

	digest "github.com/opencontainers/go-digest"
)

// The memory the snapshot manager holds in its own maps, which the engine adds
// to the dagql cache's estimate (SnapshotManager.MemoryBytes): the manager's
// records and metadata, its content, layer and lease indexes, and the content-hash
// trees kept in memory. A busy engine keeps one of each for every snapshot it
// has ever kept, so the total grows with the snapshots and not with the cache.
//
// Every map is counted exactly, by the code that writes it, as it writes it: the
// metadata store counts its maps (metadataStore.bytes), the content-hash files
// count theirs (contentHashFiles.bytes), and the manager counts its own through
// the helpers below (managerMemory), which every write to one of its maps goes
// through. A write adds or takes away the bytes of the entries it adds or takes
// away, so reading the total adds a few integers, and no reader walks a map or
// takes a lock that a write holds.
//
// Sizes are estimates of the heap each entry takes, not exact: a map entry takes
// its key, its value and the map's slack, and a string takes its length. The
// engine's memory test compares them to the live heap.

const (
	stringHeaderBytes = int64(unsafe.Sizeof(""))
	sliceHeaderBytes  = int64(unsafe.Sizeof([]byte(nil)))
	pointerBytes      = int64(unsafe.Sizeof(uintptr(0)))

	// mapHeaderBytes is what an empty map takes: its header.
	mapHeaderBytes = 48

	// firstGroupBytes is what a map of strings used as a set takes for its
	// first entry: a group of eight slots of a string header each, with a
	// control byte each. A set of a few members takes this and no more, so it
	// counts once for each set, and the members after it at their average.
	firstGroupBytes = 8 * (stringHeaderBytes + 1)

	// snapshotIDBytes is what a snapshot's or a lease's ID takes: the 25
	// characters of an identity, in the allocator's 32-byte class.
	snapshotIDBytes = 32
	// digestBytes is what a digest takes: 71 characters, in the allocator's
	// 80-byte class.
	digestBytes = 80
)

// mapEntryBytes is the memory one entry of a map takes, with a key of keyBytes
// and a value of valueBytes held in the map itself: the slots at the map's
// average load, and their control bytes.
func mapEntryBytes(keyBytes, valueBytes int64) int64 {
	return (keyBytes+valueBytes)*10/7 + 2
}

// metadataBaseBytes is what a snapshot's metadata takes before it holds any
// value: its struct, the empty maps it makes, its ID, and its entry in the
// store's map of them.
func metadataBaseBytes(id string) int64 {
	return int64(unsafe.Sizeof(cacheMetadata{})) + 3*mapHeaderBytes + int64(len(id)) +
		mapEntryBytes(stringHeaderBytes, pointerBytes)
}

// valueBytes is what a value takes in its metadata: its entries in the values
// and the indexes maps, the Value, its bytes and its index. The keys are
// constants, so only their headers count.
func valueBytes(v *Value) int64 {
	if v == nil {
		return 0
	}
	return mapEntryBytes(stringHeaderBytes, pointerBytes) +
		mapEntryBytes(stringHeaderBytes, stringHeaderBytes) +
		int64(unsafe.Sizeof(Value{})) + int64(cap(v.Value)) + int64(len(v.Index))
}

// externalBytes is what an in-memory external value takes in its metadata.
func externalBytes(dt []byte) int64 {
	return mapEntryBytes(stringHeaderBytes, sliceHeaderBytes) + int64(cap(dt))
}

// pendingHashBytes is what a loaded content-hash tree takes while it waits for
// its snapshot's metadata.
func pendingHashBytes(id string, dt []byte) int64 {
	return mapEntryBytes(stringHeaderBytes, sliceHeaderBytes) + int64(len(id)) + int64(cap(dt))
}

// indexSetBytes is what an index key takes in the store's index when it first
// has a member: its entry, its key, the set's map and its first group.
func indexSetBytes(idx string) int64 {
	return mapEntryBytes(stringHeaderBytes, pointerBytes) + int64(len(idx)) + mapHeaderBytes + firstGroupBytes
}

// indexMemberBytes is what a snapshot takes in an index's set: an entry with
// the ID's header, whose characters its metadata holds.
func indexMemberBytes(string) int64 {
	return mapEntryBytes(stringHeaderBytes, 0)
}

var (
	// recordBytes is what a cache record takes in the manager's map of them.
	recordBytes = mapEntryBytes(stringHeaderBytes, pointerBytes) + int64(unsafe.Sizeof(cacheRecord{}))

	// importedLayerBytes is what a layer takes in each of the two maps of
	// imported layers: its key, which holds the parent's ID and a digest, and
	// the snapshot's ID.
	importedLayerBytes = mapEntryBytes(2*stringHeaderBytes, stringHeaderBytes) + 2*snapshotIDBytes + digestBytes

	// setBytes is what a snapshot's or a lease's set takes in a map of sets
	// when it is made: the key's entry, the key, the set's map and its first
	// group. The key of a snapshot's owners' set is the string of the snapshot's
	// metadata when it has one (ownedID), which the metadata counts too, so that
	// set is counted 32 bytes over. When the snapshot has none, the first lease
	// inserts one string as the key and as its member, and the key's 32 bytes
	// cover it once; the copies that later leases retain of the same ID have no
	// allowance of their own. These sizes stay as they were until the manager is
	// fitted again to a profile of this layout.
	setBytes = mapEntryBytes(stringHeaderBytes, pointerBytes) + snapshotIDBytes + mapHeaderBytes + firstGroupBytes

	// blobMemberBytes and idMemberBytes are what a member of a set takes: a
	// blob's digest, or an ID whose characters are held elsewhere: a snapshot's
	// by its metadata when it has one (ownedID), a lease's by the key of the set
	// of what it owns. A snapshot with no metadata when a lease attaches is held
	// by the strings the attach gave: the key allowance of the owners' set covers
	// the first, and the copies that later leases retain have no allowance.
	blobMemberBytes = mapEntryBytes(stringHeaderBytes, 0) + digestBytes
	idMemberBytes   = mapEntryBytes(stringHeaderBytes, 0)

	// hashFileIDBytes is what a snapshot takes in a content-hash file's list:
	// of the trees on disk, or of the files to delete.
	hashFileIDBytes = mapEntryBytes(stringHeaderBytes, 0) + snapshotIDBytes
)

// managerMemory is the bytes of the manager's maps, one counter for each group of
// maps. A counter changes only by the helpers below, under the manager's lock,
// and any goroutine reads it without the lock.
type managerMemory struct {
	// records counts the records, imported the two maps of imported layers,
	// content the recorded blobs of each snapshot, owned those of them attached
	// to every owner, and leases the leases of each snapshot and the snapshots
	// of each lease.
	records, imported, content, owned, leases atomic.Int64
}

func (m *managerMemory) total() int64 {
	return m.records.Load() + m.imported.Load() + m.content.Load() + m.owned.Load() + m.leases.Load()
}

// addToSet adds member to the set of key, making the set if there is none, and
// returns the bytes that took.
func addToSet[M comparable](sets map[string]map[M]struct{}, key string, member M, memberBytes int64) int64 {
	var n int64
	set := sets[key]
	if set == nil {
		set = make(map[M]struct{})
		sets[key] = set
		n += setBytes
	}
	if _, ok := set[member]; !ok {
		set[member] = struct{}{}
		n += memberBytes
	}
	return n
}

// removeFromSet removes member from the set of key, and the set if that leaves
// it empty, and returns the bytes that gave back.
func removeFromSet[M comparable](sets map[string]map[M]struct{}, key string, member M, memberBytes int64) int64 {
	set := sets[key]
	if set == nil {
		return 0
	}
	var n int64
	if _, ok := set[member]; ok {
		delete(set, member)
		n -= memberBytes
	}
	if len(set) == 0 {
		delete(sets, key)
		n -= setBytes
	}
	return n
}

// removeSet removes the set of key and returns the bytes that gave back.
func removeSet[M comparable](sets map[string]map[M]struct{}, key string, memberBytes int64) int64 {
	set, ok := sets[key]
	if !ok {
		return 0
	}
	delete(sets, key)
	return -(setBytes + int64(len(set))*memberBytes)
}

// The helpers below make each write to a map of the manager, and count it.
// Each requires cm.mu.

func (cm *snapshotManager) setRecordLocked(id string, rec *cacheRecord) {
	if _, ok := cm.records[id]; !ok {
		cm.mem.records.Add(recordBytes)
	}
	cm.records[id] = rec
}

func (cm *snapshotManager) deleteRecordLocked(id string) {
	if _, ok := cm.records[id]; ok {
		delete(cm.records, id)
		cm.mem.records.Add(-recordBytes)
	}
}

func (cm *snapshotManager) setImportedByBlobLocked(key ImportedLayerBlobKey, snapshotID string) {
	if _, ok := cm.importedLayerByBlob[key]; !ok {
		cm.mem.imported.Add(importedLayerBytes)
	}
	cm.importedLayerByBlob[key] = snapshotID
}

func (cm *snapshotManager) deleteImportedByBlobLocked(key ImportedLayerBlobKey) {
	if _, ok := cm.importedLayerByBlob[key]; ok {
		delete(cm.importedLayerByBlob, key)
		cm.mem.imported.Add(-importedLayerBytes)
	}
}

func (cm *snapshotManager) setImportedByDiffLocked(key ImportedLayerDiffKey, snapshotID string) {
	if _, ok := cm.importedLayerByDiff[key]; !ok {
		cm.mem.imported.Add(importedLayerBytes)
	}
	cm.importedLayerByDiff[key] = snapshotID
}

func (cm *snapshotManager) deleteImportedByDiffLocked(key ImportedLayerDiffKey) {
	if _, ok := cm.importedLayerByDiff[key]; ok {
		delete(cm.importedLayerByDiff, key)
		cm.mem.imported.Add(-importedLayerBytes)
	}
}

// recordContentLocked records dgst as a blob of the snapshot.
func (cm *snapshotManager) recordContentLocked(snapshotID string, dgst digest.Digest) {
	cm.mem.content.Add(addToSet(cm.snapshotContentDigests, snapshotID, dgst, blobMemberBytes))
}

// forgetContentLocked drops the blobs recorded for the snapshot, and those
// attached to its owners.
func (cm *snapshotManager) forgetContentLocked(snapshotID string) {
	cm.mem.content.Add(removeSet(cm.snapshotContentDigests, snapshotID, blobMemberBytes))
	cm.mem.owned.Add(removeSet(cm.snapshotContentOwned, snapshotID, blobMemberBytes))
}

// markContentOwnedLocked records dgst as attached to every owner of the snapshot.
func (cm *snapshotManager) markContentOwnedLocked(snapshotID string, dgst digest.Digest) {
	cm.mem.owned.Add(addToSet(cm.snapshotContentOwned, snapshotID, dgst, blobMemberBytes))
}

// addOwnerLocked records leaseID as an owner of the snapshot. The sets hold the
// string that the snapshot's metadata holds for its ID (ownedID), and not the one
// the caller passed: AttachLease walks a chain of parents with a new string for
// each step, so a set that kept the caller's string would hold a copy of each ID
// for every lease that owns it.
func (cm *snapshotManager) addOwnerLocked(snapshotID, leaseID string) {
	if cm.snapshotOwnerLeases == nil {
		cm.snapshotOwnerLeases = make(map[string]map[string]struct{})
	}
	if cm.leaseOwnedSnapshots == nil {
		cm.leaseOwnedSnapshots = make(map[string]map[string]struct{})
	}
	snapshotID = cm.ownedID(snapshotID)
	cm.mem.leases.Add(addToSet(cm.snapshotOwnerLeases, snapshotID, leaseID, idMemberBytes))
	cm.mem.leases.Add(addToSet(cm.leaseOwnedSnapshots, leaseID, snapshotID, idMemberBytes))
}

// ownedID returns the string that the metadata of the snapshot holds for its ID,
// or id when the snapshot has no metadata, in which case the sets hold id itself.
func (cm *snapshotManager) ownedID(id string) string {
	if cm.metadataStore == nil {
		return id
	}
	if md, ok := cm.metadataStore.get(id); ok {
		return md.id
	}
	return id
}

// removeOwnerLeaseLocked drops the lease from the owners of the snapshots it
// owns.
func (cm *snapshotManager) removeOwnerLeaseLocked(leaseID string) {
	for snapshotID := range cm.leaseOwnedSnapshots[leaseID] {
		cm.mem.leases.Add(removeFromSet(cm.snapshotOwnerLeases, snapshotID, leaseID, idMemberBytes))
	}
	cm.mem.leases.Add(removeSet(cm.leaseOwnedSnapshots, leaseID, idMemberBytes))
}

// memoryBytes returns the bytes the store holds: the metadata, the index and the
// content-hash trees waiting for their metadata, and what the content-hash files
// keep. It takes no lock.
func (s *metadataStore) memoryBytes() int64 {
	n := s.bytes.Load()
	if s.hashFiles != nil {
		n += s.hashFiles.bytes.Load()
	}
	return n
}

// MemoryBytes returns the bytes the manager holds in its maps: see the top of
// this file. It takes no lock, so a reader that asks often waits for no writer.
func (cm *snapshotManager) MemoryBytes() int64 {
	return cm.mem.total() + cm.metadataStore.memoryBytes()
}

// MemoryPart is one group of the manager's maps and the bytes it counts.
type MemoryPart struct {
	Name  string
	Bytes int64
}

// MemoryParts returns the groups that MemoryBytes adds up, so that each can be
// set against the part of the heap that holds it: the records, the imported
// layers, the blobs recorded for each snapshot and those attached to every
// owner, the owner leases, the snapshots' metadata and the content-hash files.
// Like MemoryBytes it takes no lock, and each part is read once, so the parts of
// one call add up to the total of that reading.
func (cm *snapshotManager) MemoryParts() []MemoryPart {
	hashFiles := int64(0)
	if cm.metadataStore.hashFiles != nil {
		hashFiles = cm.metadataStore.hashFiles.bytes.Load()
	}
	return []MemoryPart{
		{"records", cm.mem.records.Load()},
		{"imported", cm.mem.imported.Load()},
		{"content", cm.mem.content.Load()},
		{"owned", cm.mem.owned.Load()},
		{"leases", cm.mem.leases.Load()},
		{"metadata", cm.metadataStore.bytes.Load()},
		{"hash_files", hashFiles},
	}
}
