package snapshots

import (
	"sync/atomic"
	"unsafe"

	digest "github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/heapmodel"
)

// The memory the snapshot manager holds in its own maps, which the engine adds
// to the dagql cache's estimate (SnapshotManager.MemoryBytes): the manager's
// records and metadata, its content, layer and lease indexes, and the content-hash
// trees kept in memory. A busy engine keeps one of each for every snapshot it
// has ever kept, so the total grows with the snapshots and not with the cache.
//
// Every map is counted by the code that writes it, as it writes it: the
// metadata store counts its maps (metadataStore.bytes), the content-hash files
// count theirs (contentHashFiles.bytes), and the manager counts its own through
// the helpers below (managerMemory), which every write to one of its maps goes
// through. A write adds or takes away the bytes of the entry it adds or takes
// away, so reading the total adds a few integers, and no reader walks a map or
// takes a lock that a write holds.
//
// What an entry takes is what the allocator gives the objects it adds, from the
// layout of the runtime's maps and its size classes (util/heapmodel): the step
// that the insert makes a map take, which is a whole group for the first entry
// of a map and the difference of two tables for the entry that grows one, and
// each struct, string and slice at the size of the class that holds it. A map's
// count is a function of its length alone, as the layout is, so a map that
// has held more than it holds is counted at what it holds now, and the runtime
// does not give a map's memory back as it shrinks.

const (
	stringHeaderBytes = int64(unsafe.Sizeof(""))
	sliceHeaderBytes  = int64(unsafe.Sizeof([]byte(nil)))
	pointerBytes      = int64(unsafe.Sizeof(uintptr(0)))

	// mapHeaderBytes is what a map takes before it holds an entry: its header.
	mapHeaderBytes = heapmodel.MapHeaderBytes

	// snapshotIDBytes is what a snapshot's or a lease's ID takes: the 25
	// characters of an identity, in the allocator's 32-byte class.
	snapshotIDBytes = 32
	// digestBytes is what a digest takes: 71 characters, in the allocator's
	// 80-byte class.
	digestBytes = 80
)

var (
	// pointerMapLayout is a map of a string to a pointer: the store's metadata,
	// the manager's records, a metadata's values, and the map of each map of
	// sets.
	pointerMapLayout = heapmodel.MapLayout{SlotBytes: stringHeaderBytes + pointerBytes}
	// bytesMapLayout is a map of a string to a slice of bytes: a metadata's
	// external values, the content-hash trees that wait for their metadata, and
	// those kept in memory.
	bytesMapLayout = heapmodel.MapLayout{SlotBytes: stringHeaderBytes + sliceHeaderBytes}
	// setMapLayout is a set of strings or of digests. The element takes no
	// bytes, but the compiler pads a slot that ends in a field of no size by a
	// word, so a slot is 24 bytes and not the 16 of its key.
	setMapLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key  string
		elem struct{}
	}{}))}
	// importedMapLayout is each of the two maps of imported layers, the key of
	// which holds a snapshot's ID and a digest.
	importedMapLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(ImportedLayerBlobKey{})) + stringHeaderBytes}
)

// structBytes is what an object of the given size takes: the size class the
// allocator gives a struct, which holds pointers.
func structBytes(size uintptr) int64 { return heapmodel.AllocBytes(int64(size), true) }

// stringBytes is what a string of n bytes takes.
func stringBytes(n int) int64 { return heapmodel.AllocBytes(int64(n), false) }

// metadataBaseBytes is what a snapshot's metadata takes before it holds any
// value: its struct, the empty map of its values and its ID. Its external map
// is made with its first external value (setExternalLocked), which counts the
// header. Its entry in the store's map of metadata is counted where the store
// makes it (getOrCreate).
func metadataBaseBytes(id string) int64 {
	return structBytes(unsafe.Sizeof(cacheMetadata{})) + mapHeaderBytes + stringBytes(len(id))
}

// valueBytes is what a value takes in its metadata besides its entry in the
// values map (valueEntryBytes): the Value, its bytes and its index. The keys are
// constants, so they count nothing.
func valueBytes(v *Value) int64 {
	if v == nil {
		return 0
	}
	return structBytes(unsafe.Sizeof(Value{})) + heapmodel.AllocBytes(int64(cap(v.Value)), false) + stringBytes(len(v.Index))
}

// valueEntryBytes is what the entry of a value takes in the values map when it
// holds n entries.
func valueEntryBytes(n int) int64 {
	return pointerMapLayout.Step(n)
}

// externalBytes is what an in-memory external value takes in its metadata
// besides its entry in the external map (bytesMapLayout).
func externalBytes(dt []byte) int64 {
	return heapmodel.AllocBytes(int64(cap(dt)), false)
}

// pendingHashBytes is what a content-hash tree takes while it waits for its
// snapshot's metadata, besides its entry in the map of them (bytesMapLayout):
// its ID and its bytes.
func pendingHashBytes(id string, dt []byte) int64 {
	return stringBytes(len(id)) + heapmodel.AllocBytes(int64(cap(dt)), false)
}

// indexSetBytes is what the set of an index key takes in the store's index when
// it is made, when the index then holds n sets: its entry, its key and the
// set's header. Its members take their own entries (setMapLayout).
func indexSetBytes(idx string, n int) int64 {
	return pointerMapLayout.Step(n) + stringBytes(len(idx)) + mapHeaderBytes
}

// indexAddLocked adds id to the set of the index key idx, making the set if
// there is none, and counts what that took. The set holds the ID's header, whose
// characters the snapshot's metadata holds. Requires s.mu.
func (s *metadataStore) indexAddLocked(idx, id string) {
	set, ok := s.index[idx]
	if !ok {
		set = make(map[string]struct{})
		s.index[idx] = set
		s.bytes.Add(indexSetBytes(idx, len(s.index)))
	}
	if _, member := set[id]; !member {
		set[id] = struct{}{}
		s.bytes.Add(setMapLayout.Step(len(set)))
	}
}

// indexRemoveLocked removes id from the set of idx, and the set if that leaves
// it empty, and counts what that gave back. Requires s.mu.
func (s *metadataStore) indexRemoveLocked(idx, id string) {
	set, ok := s.index[idx]
	if !ok {
		return
	}
	if _, member := set[id]; member {
		s.bytes.Add(-setMapLayout.Step(len(set)))
		delete(set, id)
	}
	if len(set) == 0 {
		s.bytes.Add(-indexSetBytes(idx, len(s.index)))
		delete(s.index, idx)
	}
}

// setPendingLocked keeps the content-hash tree dt of id until its metadata is
// made, in place of the one that waits, and counts the change. Requires s.mu.
func (s *metadataStore) setPendingLocked(id string, dt []byte) {
	old, had := s.pendingContentHashes[id]
	var n int64
	if had {
		n -= pendingHashBytes(id, old)
	}
	s.pendingContentHashes[id] = dt
	if !had {
		n += bytesMapLayout.Step(len(s.pendingContentHashes))
	}
	n += pendingHashBytes(id, dt)
	s.pendingBytes += n
	s.bytes.Add(n)
}

// deletePendingLocked drops the tree that waits for the metadata of id, and
// counts what that gave back. Requires s.mu.
func (s *metadataStore) deletePendingLocked(id string) {
	data, ok := s.pendingContentHashes[id]
	if !ok {
		return
	}
	n := bytesMapLayout.Step(len(s.pendingContentHashes)) + pendingHashBytes(id, data)
	delete(s.pendingContentHashes, id)
	s.pendingBytes -= n
	s.bytes.Add(-n)
}

// recordBytes is what a cache record takes besides its entry in the manager's
// map of them (pointerMapLayout).
var recordBytes = structBytes(unsafe.Sizeof(cacheRecord{}))

const (
	// importedLayerBytes is what a layer takes besides its entry in each of the
	// two maps of imported layers (importedMapLayout): the strings of its key,
	// which holds the parent's ID and a digest, and of the snapshot's ID.
	importedLayerBytes = 2*snapshotIDBytes + digestBytes

	// hashFileIDBytes is what a snapshot takes in a content-hash file's list
	// besides its entry (setMapLayout): the ID.
	hashFileIDBytes = snapshotIDBytes
)

// blobMemberBytes and idMemberBytes are what a member of a set takes besides its
// entry in the set: a blob's digest, or nothing for an ID whose characters are
// held elsewhere: a snapshot's by its metadata when it has one (ownedID), a
// lease's by the key of the set of what it owns. A snapshot with no metadata
// when a lease attaches is held by the strings the attach gave: the key
// allowance of the owners' set covers the first, and the copies that later
// leases retain have no allowance.
const (
	blobMemberBytes = digestBytes
	idMemberBytes   = 0
)

// managerMemory is the bytes of the manager's maps, one counter for each group of
// maps. A counter changes only by the helpers below, under the manager's lock,
// and any goroutine reads it without the lock.
type managerMemory struct {
	// records counts the records, imported the two maps of imported layers,
	// content the recorded blobs of each snapshot, owned those of them attached
	// to every owner, and leases the leases of each snapshot and the snapshots
	// of each lease.
	records, imported, content, owned, leases, descriptions atomic.Int64
}

func (m *managerMemory) total() int64 {
	return m.records.Load() + m.imported.Load() + m.content.Load() + m.owned.Load() + m.leases.Load() + m.descriptions.Load()
}

var descriptionMapLayout = heapmodel.MapLayout{SlotBytes: 2 * stringHeaderBytes}

func (cm *snapshotManager) setPendingDescriptionLocked(id, description string) {
	old, had := cm.pendingDescriptions[id]
	cm.pendingDescriptions[id] = description
	n := stringBytes(len(description)) - stringBytes(len(old))
	if !had {
		n += descriptionMapLayout.Step(len(cm.pendingDescriptions)) + stringBytes(len(id))
	}
	cm.mem.descriptions.Add(n)
}

func (cm *snapshotManager) deletePendingDescriptionLocked(id string) {
	if description, ok := cm.pendingDescriptions[id]; ok {
		n := descriptionMapLayout.Step(len(cm.pendingDescriptions)) + stringBytes(len(id)) + stringBytes(len(description))
		delete(cm.pendingDescriptions, id)
		cm.mem.descriptions.Add(-n)
	}
}

// setEntryBytes is what a set takes in its map of sets when it is made, when
// the map then holds n sets: its entry, its key, which is an ID, and the set's
// header. Its members take their own entries (setMapLayout).
func setEntryBytes(n int) int64 {
	return pointerMapLayout.Step(n) + snapshotIDBytes + mapHeaderBytes
}

// addToSet adds member to the set of key, making the set if there is none, and
// returns the bytes that took. memberExtra is what the member takes besides its
// entry in the set.
func addToSet[M comparable](sets map[string]map[M]struct{}, key string, member M, memberExtra int64) int64 {
	var n int64
	set := sets[key]
	if set == nil {
		set = make(map[M]struct{})
		sets[key] = set
		n += setEntryBytes(len(sets))
	}
	if _, ok := set[member]; !ok {
		set[member] = struct{}{}
		n += setMapLayout.Step(len(set)) + memberExtra
	}
	return n
}

// removeFromSet removes member from the set of key, and the set if that leaves
// it empty, and returns the bytes that gave back.
func removeFromSet[M comparable](sets map[string]map[M]struct{}, key string, member M, memberExtra int64) int64 {
	set := sets[key]
	if set == nil {
		return 0
	}
	var n int64
	if _, ok := set[member]; ok {
		n -= setMapLayout.Step(len(set)) + memberExtra
		delete(set, member)
	}
	if len(set) == 0 {
		n -= setEntryBytes(len(sets))
		delete(sets, key)
	}
	return n
}

// removeSet removes the set of key and returns the bytes that gave back.
func removeSet[M comparable](sets map[string]map[M]struct{}, key string, memberExtra int64) int64 {
	set, ok := sets[key]
	if !ok {
		return 0
	}
	n := setEntryBytes(len(sets)) + setMapLayout.Bytes(len(set)) - mapHeaderBytes + int64(len(set))*memberExtra
	delete(sets, key)
	return -n
}

// The helpers below make each write to a map of the manager, and count it.
// Each requires cm.mu.

func (cm *snapshotManager) setRecordLocked(id string, rec *cacheRecord) {
	_, had := cm.records[id]
	cm.records[id] = rec
	if !had {
		cm.mem.records.Add(pointerMapLayout.Step(len(cm.records)) + recordBytes)
	}
}

func (cm *snapshotManager) deleteRecordLocked(id string) {
	if _, ok := cm.records[id]; ok {
		cm.mem.records.Add(-(pointerMapLayout.Step(len(cm.records)) + recordBytes))
		delete(cm.records, id)
	}
}

func (cm *snapshotManager) setImportedByBlobLocked(key ImportedLayerBlobKey, snapshotID string) {
	_, had := cm.importedLayerByBlob[key]
	cm.importedLayerByBlob[key] = snapshotID
	if !had {
		cm.mem.imported.Add(importedMapLayout.Step(len(cm.importedLayerByBlob)) + importedLayerBytes)
	}
}

func (cm *snapshotManager) deleteImportedByBlobLocked(key ImportedLayerBlobKey) {
	if _, ok := cm.importedLayerByBlob[key]; ok {
		cm.mem.imported.Add(-(importedMapLayout.Step(len(cm.importedLayerByBlob)) + importedLayerBytes))
		delete(cm.importedLayerByBlob, key)
	}
}

func (cm *snapshotManager) setImportedByDiffLocked(key ImportedLayerDiffKey, snapshotID string) {
	_, had := cm.importedLayerByDiff[key]
	cm.importedLayerByDiff[key] = snapshotID
	if !had {
		cm.mem.imported.Add(importedMapLayout.Step(len(cm.importedLayerByDiff)) + importedLayerBytes)
	}
}

func (cm *snapshotManager) deleteImportedByDiffLocked(key ImportedLayerDiffKey) {
	if _, ok := cm.importedLayerByDiff[key]; ok {
		cm.mem.imported.Add(-(importedMapLayout.Step(len(cm.importedLayerByDiff)) + importedLayerBytes))
		delete(cm.importedLayerByDiff, key)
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
