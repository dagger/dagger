package dagql

import (
	"fmt"
	"maps"
	"slices"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
)

// EquivalentEntries returns the numbers of the entries in the class that dig
// names, sorted, read under one hold. It is nil when no class has the digest.
// An entry's number stays its own while its class changes or is freed, so
// the numbers are safe to keep past the call.
func (c *Cache) EquivalentEntries(dig string) []uint64 {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.equivalentEntriesLocked(dig)
}

// equivalentEntriesLocked is EquivalentEntries. Requires egraphMu.
func (c *Cache) equivalentEntriesLocked(dig string) []uint64 {
	classID, ok := c.egraphDigestToClass[dig]
	if !ok {
		return nil
	}
	var numbers []uint64
	for id := range c.outputEqClassResults.All(c.eqClassRootLocked(classID)) {
		if c.resultsByID[id] != nil {
			numbers = append(numbers, uint64(id))
		}
	}
	slices.Sort(numbers)
	return numbers
}

// HasEquivalentEntries reports whether EquivalentEntries would name an entry,
// at a cost that doesn't grow with the class's entries, for a caller that asks
// of each input of a term.
func (c *Cache) HasEquivalentEntries(dig string) bool {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.hasEquivalentEntriesLocked(dig)
}

// hasEquivalentEntriesLocked is HasEquivalentEntries. Requires egraphMu.
func (c *Cache) hasEquivalentEntriesLocked(dig string) bool {
	classID, ok := c.egraphDigestToClass[dig]
	if !ok {
		return false
	}
	for id := range c.outputEqClassResults.All(c.eqClassRootLocked(classID)) {
		if c.resultsByID[id] != nil {
			return true
		}
	}
	return false
}

// TermEntries returns the numbers of the entries a call's term matches, as
// the structural lookup matches it: its self digest over its inputs'
// classes. They are the entries of the matching terms' output classes,
// sorted, read under one hold, as EquivalentEntries names a class's. It is
// nil when an input has no class or no term matches.
func (c *Cache) TermEntries(self digest.Digest, inputs []digest.Digest) []uint64 {
	if self == "" {
		return nil
	}
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.termEntriesLocked(self, inputs)
}

// TermOutput is TermEntries, with a digest of the class the matching term
// returns, by which a later term can name that output as one of its inputs:
// the lowest digest of the class that has the lowest of the entries. It is ""
// with no entry.
func (c *Cache) TermOutput(self digest.Digest, inputs []digest.Digest) ([]uint64, digest.Digest) {
	if self == "" {
		return nil, ""
	}
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.termOutputLocked(self, inputs)
}

// termOutputLocked is TermOutput. Requires egraphMu.
func (c *Cache) termOutputLocked(self digest.Digest, inputs []digest.Digest) ([]uint64, digest.Digest) {
	numbers, class := c.termMatchesLocked(self, inputs)
	low := ""
	for dig := range c.eqClassToDigests[class].All() {
		if low == "" || dig < low {
			low = dig
		}
	}
	return numbers, digest.Digest(low)
}

// termEntriesLocked is TermEntries. Requires egraphMu.
func (c *Cache) termEntriesLocked(self digest.Digest, inputs []digest.Digest) []uint64 {
	numbers, _ := c.termMatchesLocked(self, inputs)
	return numbers
}

// termMatchesLocked returns TermEntries' entries, and the class that has the
// lowest of them, 0 with no entry. Requires egraphMu.
func (c *Cache) termMatchesLocked(self digest.Digest, inputs []digest.Digest) ([]uint64, eqClassID) {
	if self == "" {
		return nil, 0
	}
	ids, missing := c.termInputClassesLocked(inputs)
	if missing >= 0 {
		return nil, 0
	}
	termSet := c.egraphTermsByTermDigest.Members(calcEgraphTermDigest(self, ids))
	if termSet.Size() == 0 {
		return nil, 0
	}
	seen := map[eqClassID]struct{}{}
	var numbers []uint64
	var lowest sharedResultID
	var lowestClass eqClassID
	for termID := range termSet.Items() {
		term := c.egraphTerms[termID]
		if term == nil {
			continue
		}
		root := c.eqClassRootLocked(term.outputEqID)
		if _, ok := seen[root]; ok || root == 0 {
			continue
		}
		seen[root] = struct{}{}
		for id := range c.outputEqClassResults.All(root) {
			if c.resultsByID[id] != nil {
				numbers = append(numbers, uint64(id))
				if lowest == 0 || id < lowest {
					lowest, lowestClass = id, root
				}
			}
		}
	}
	slices.Sort(numbers)
	return slices.Compact(numbers), lowestClass
}

// PartAvailabilityState is what a blob-backed cache has of an entry's part.
type PartAvailabilityState uint8

const (
	// PartUnavailable: the cache has neither the part's bytes nor a record
	// that shows the part carries none.
	PartUnavailable PartAvailabilityState = iota
	// PartStored: the part's layer chain is in the cache's blob store.
	PartStored
	// PartAbsent: a stored record maps the part as absent, a part with no
	// bytes, so it is never stored.
	PartAbsent
	// PartUploading: neither stored nor absent, and an upload of the part is
	// in progress for the entry or an entry of its class (StartPartUploads).
	PartUploading
)

// PartAvailability is AvailablePart's answer. Donor is the number of the
// entry whose stored part or record it is: the entry itself if it holds the
// part in the answer's state, and else the lowest-numbered entry of its class
// that does, as of the read. ValidUntilUnix is the moment, after the clock it
// was read at, from which time alone can lower the answer: when the last of
// the entries that hold the part in its state expires, the latest of their
// expiries. It is 0 when none does: a holder that never expires, the entry's
// own record that marks the part absent, which answers whether or not the
// entry has expired, an answer that is unavailable or uploading. Before it,
// only a write changes the state, and the write's change names the entry
// (RemoteChange.Entries) when it can raise or lower the state or bring that
// moment sooner. The donor, and the moment when another holder expires, can
// change with no write that names the entry.
//
// It carries no part: its readers read what the cache has, from whom and
// until when, and a stored part's contents reach a reader in a stored bundle
// (StoredBundle).
type PartAvailability struct {
	State          PartAvailabilityState
	Donor          uint64
	ValidUntilUnix int64
}

// AvailablePart reports what the cache has of a part of the entry numbered
// number at nowUnix, the reader's clock, read under one hold. A reader that
// judges other facts of the cache by its own clock asks at that same moment,
// so its answers agree with each other:
//   - stored: the entry, while its value has not expired, or else an
//     unexpired entry of its class, has the part in its blob store: a stored
//     part is available only while the value it belongs to is;
//   - absent: the stored record of the entry, expired or not, or of an
//     unexpired entry of its class, maps the part as absent through the
//     transfer codec, read from the stored envelope, never a decoded value.
//     Absence is a property of the value's structure, not of its freshness;
//   - uploading: an upload of the part is in progress for the entry or an
//     entry of its class, whether or not that entry stores a value or has
//     expired (StartPartUploads), as its reader's claim counts it. The
//     lowest-numbered such entry is the donor. An upload's start and end
//     move no ValidUntilUnix: its reader names the class at each
//     (StartPartUploads, EndPartUploads);
//   - otherwise unavailable.
//
// Among the class's other entries, the lowest number answers first. Only a
// blob-backed cache answers.
func (c *Cache) AvailablePart(number uint64, address PersistedPartAddress, nowUnix int64) (PartAvailability, error) {
	if !c.blobBacked {
		return PartAvailability{}, fmt.Errorf("available part: the cache has no blob store")
	}
	key, err := partAddressKey(address)
	if err != nil {
		return PartAvailability{}, fmt.Errorf("available part: %w", err)
	}
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.availablePartLocked(number, key, nowUnix)
}

// PartQuery is a part of an entry a reader asks about (AvailableParts).
type PartQuery struct {
	Number  uint64
	Address PersistedPartAddress
}

// PartAnswer is AvailablePart's answer for one PartQuery, or the error it
// answered with.
type PartAnswer struct {
	PartAvailability
	Err error
}

// AvailableParts is AvailablePart for each of queries at nowUnix, in their
// order, read under one hold. A reader asking about many parts waits for the
// cache's lock once, not once a part, as EntriesFacts does for entries'
// facts: a writer waiting for the lock stops every new reader, so a reader
// that took it once a part waited for every writer queued between two of its
// parts. A writer that comes during the read waits for the answer in
// progress, not the read: the read gives way between two answers when
// someone waits (giveWayLocked), and each answer stands whole in one hold.
func (c *Cache) AvailableParts(queries []PartQuery, nowUnix int64) []PartAnswer {
	out := make([]PartAnswer, len(queries))
	if !c.blobBacked {
		for i := range out {
			out[i].Err = fmt.Errorf("available part: the cache has no blob store")
		}
		return out
	}
	keys := make([]string, len(queries))
	for i, q := range queries {
		key, err := partAddressKey(q.Address)
		if err != nil {
			out[i].Err = fmt.Errorf("available part: %w", err)
			continue
		}
		keys[i] = key
	}
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	for i, q := range queries {
		if out[i].Err == nil {
			out[i].PartAvailability, out[i].Err = c.availablePartLocked(q.Number, keys[i], nowUnix)
		}
		if c.testBatchAnswered != nil {
			c.testBatchAnswered(i)
		}
		if i+1 < len(queries) {
			c.giveWayLocked(&read)
		}
	}
	return out
}

// giveWayLocked lets egraphMu, held once for reading by a batch read as
// read, go and takes it again when another acquisition waits for it,
// between two of the batch's answers, as RemoteWrites lets its hold go
// between two writes: a writer that comes during the batch then waits for
// the answer in progress, not the batch, and so do the readers queued
// behind it. With nobody waiting, the batch keeps its one hold; under
// steady writers it takes one hold an answer. It gives way at once, however long its take waited: a
// read that held the lock as long as its take waited kept a writer pending,
// and a pending writer keeps every new reader out, which cost stopping
// engines far more than it saved a pass. The cache can change between two
// answers, so a batch carries no pointer across one.
func (c *Cache) giveWayLocked(read *wcprof.ReadHold) {
	if !c.egraphMu.Waiting() {
		return
	}
	read.Again(c.testBatchGaveWay)
}

// availablePartLocked is AvailablePart's answer for the part key of the
// entry numbered number. Requires egraphMu.
func (c *Cache) availablePartLocked(number uint64, key string, nowUnix int64) (PartAvailability, error) {
	res := c.resultsByID[sharedResultID(number)]
	if res == nil {
		return PartAvailability{}, fmt.Errorf("available part of %d: %w", number, ErrUnknownEntry)
	}
	av, held := c.heldPartLocked(res, key, nowUnix)
	if held {
		return av, nil
	}
	// An upload in progress answers after stored and absent: a reader needs
	// neither, whatever uploads. The count is read a part at a time, so a
	// reader counting an upload never waits for a batch of answers.
	c.uploadsMu.Lock()
	donor, uploading := c.classUploadLocked(res, key)
	c.uploadsMu.Unlock()
	if uploading {
		av.State, av.Donor = PartUploading, uint64(donor)
	}
	return av, nil
}

// heldPartLocked is the answer for the part key of res from its class's
// holders alone, a stored copy or a record that marks it absent, and whether
// one answered: when none does, the answer is unavailable, and an upload in
// progress is the caller's to count (classUploadLocked). It reads the class
// once, keeping for each state only what the answer takes of its holders: the
// donor, the lowest-numbered holder, res first, and the end, the latest
// expiry among them (partHolders). Requires egraphMu.
func (c *Cache) heldPartLocked(res *sharedResult, key string, nowUnix int64) (PartAvailability, bool) {
	var stored, absent partHolders
	// res answers for itself first: its own copy while it has not expired, and
	// its own record's mark whether or not it has, so that mark never ends.
	if res.storedParts.has(key) && !c.resultExpiredAtLocked(res, nowUnix) {
		stored.add(res.id, res.expiresAtUnix, true)
	}
	if res.marksAbsentLocked(func(k string) bool { return k == key }) {
		absent.add(res.id, 0, true)
	}
	// Only the part's holders in the class answer for it: the members that
	// store it, or whose stored record marks it absent. Whether a member holds
	// it is asked first: most members of a large class hold nothing, and the
	// checks after it walk a member's holdings. A member of two of res's
	// classes is read twice, which changes nothing.
	for root := range c.outputEqClassRootsLocked(res.id) {
		for id := range c.outputEqClassResults.All(root) {
			other := c.resultsByID[id]
			if other == nil || other == res {
				continue
			}
			isStored := other.storedParts.has(key)
			isAbsent := other.marksAbsentLocked(func(k string) bool { return k == key })
			if !isStored && !isAbsent || other.noValueLocked() || c.resultExpiredAtLocked(other, nowUnix) {
				continue
			}
			if isStored {
				stored.add(other.id, other.expiresAtUnix, false)
			}
			if isAbsent {
				absent.add(other.id, other.expiresAtUnix, false)
			}
		}
	}
	switch {
	case stored.found():
		return PartAvailability{State: PartStored, Donor: uint64(stored.donor), ValidUntilUnix: stored.until()}, true
	case absent.found():
		return PartAvailability{State: PartAbsent, Donor: uint64(absent.donor), ValidUntilUnix: absent.until()}, true
	}
	return PartAvailability{}, false
}

// partHolders are the holders of one part in one state that a read of a
// class found, as the answer for that state takes them (heldPartLocked).
type partHolders struct {
	// donor is the lowest-numbered holder, the entry asked itself first: 0
	// when none holds.
	donor sharedResultID
	asked bool
	// end is the latest expiry among the holders that expire, and forever
	// whether one never does.
	end     int64
	forever bool
}

// add notes the holder id, which expires at expiresAtUnix (0: never), and is
// the entry asked if asked.
func (h *partHolders) add(id sharedResultID, expiresAtUnix int64, asked bool) {
	switch {
	case asked:
		h.donor, h.asked = id, true
	case !h.asked && (h.donor == 0 || id < h.donor):
		h.donor = id
	}
	if expiresAtUnix == 0 {
		h.forever = true
	} else {
		h.end = max(h.end, expiresAtUnix)
	}
}

func (h *partHolders) found() bool { return h.donor != 0 }

// until is the moment the state stands to by time alone: when its last holder
// expires, or 0 if one never does.
func (h *partHolders) until() int64 {
	if h.forever {
		return 0
	}
	return h.end
}

// classUploadLocked is the lowest-numbered entry of res's class, res
// included, with an upload of the part whose address key is key in progress
// (StartPartUploads), whether or not it stores a value or has expired: an
// upload counts for its class as its reader's claim does. A caller that
// decides by the answer, as a start that counts an upload only where none is
// in progress (StartPartUploads), decides under the same take of uploadsMu. Requires egraphMu
// and uploadsMu.
func (c *Cache) classUploadLocked(res *sharedResult, key string) (sharedResultID, bool) {
	if len(c.uploads) == 0 {
		return 0, false
	}
	var donor sharedResultID
	found := false
	consider := func(id sharedResultID) {
		if c.uploads[id][key] > 0 && (!found || id < donor) {
			donor, found = id, true
		}
	}
	consider(res.id)
	for root := range c.outputEqClassRootsLocked(res.id) {
		for id := range c.outputEqClassResults.All(root) {
			if c.resultsByID[id] != nil {
				consider(id)
			}
		}
	}
	return donor, found
}

// StoredState is what a blob-backed cache stores: its stored roots, and each
// entry's stored parts, by entry number. The service rebuilds its own maps of
// them from it, after a restore or a prune.
type StoredState struct {
	Roots []uint64
	Parts map[uint64][]PersistedPartAddress
}

// StoredState returns what the cache stores, read under one hold. Only a
// blob-backed cache answers.
func (c *Cache) StoredState() (StoredState, error) {
	if !c.blobBacked {
		return StoredState{}, fmt.Errorf("stored state: the cache has no blob store")
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	state := StoredState{Parts: map[uint64][]PersistedPartAddress{}}
	for id := range c.persistedEdgesByResult {
		if res := c.resultsByID[id]; res != nil && res.hasOwnValueLocked() {
			state.Roots = append(state.Roots, uint64(id))
		}
	}
	slices.Sort(state.Roots)
	for id, res := range c.resultsByID {
		for _, part := range res.storedPartsLocked() {
			state.Parts[uint64(id)] = append(state.Parts[uint64(id)], part.address())
		}
	}
	return state, nil
}

// StoredParts returns the parts the cache stores for the entry numbered
// number, as StoredState names them, sorted by their address keys: none for
// an entry that stores none or that the cache doesn't have. It reads that
// entry alone, so a reader asks for one entry's parts without walking the
// cache, and without keeping a copy of every entry's that has to change with
// it.
func (c *Cache) StoredParts(number uint64) []PersistedPartAddress {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	res := c.resultsByID[sharedResultID(number)]
	if res == nil {
		return nil
	}
	var parts []PersistedPartAddress
	for _, part := range res.storedPartsLocked() {
		parts = append(parts, part.address())
	}
	return parts
}

// LiveBlobs returns every layer blob a stored part names, in the pool or
// not, and every blob a write left named by no entry of the pool that no
// change has reported yet (RemoteChange.UnnamedBlobs), sorted: the blobs a
// sweep of the blob store keeps. A blob that the marks of a write still hold
// is kept until the change that reports it has been handed back, so that a
// sweep never reads a blob as free before its caller has the change that
// tells it to hold the blob. Only a blob-backed cache answers.
func (c *Cache) LiveBlobs() ([]digest.Digest, error) {
	if !c.blobBacked {
		return nil, fmt.Errorf("live blobs: the cache has no blob store")
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	live := map[digest.Digest]struct{}{}
	for _, res := range c.resultsByID {
		for _, part := range res.storedParts {
			for _, layer := range part.layers {
				live[layer.layer.Descriptor.Digest] = struct{}{}
			}
		}
	}
	if c.changes != nil {
		maps.Copy(live, c.changes.unnamedBlobs)
	}
	return slices.Sorted(maps.Keys(live)), nil
}

// LivePacks returns every pack a stored part's chain names, in the pool or
// not, and every pack a write left named by no entry of the pool that no
// change has reported yet (RemoteChange.UnnamedPacks), sorted: the packs a
// sweep of the blob store keeps, for the reason LiveBlobs keeps the blobs of
// such a write. Only a blob-backed cache answers.
func (c *Cache) LivePacks() ([]digest.Digest, error) {
	if !c.blobBacked {
		return nil, fmt.Errorf("live packs: the cache has no blob store")
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	live := map[digest.Digest]struct{}{}
	for _, res := range c.resultsByID {
		for _, part := range res.storedParts {
			for _, layer := range part.layers {
				if layer.pack != "" {
					live[layer.pack] = struct{}{}
				}
			}
		}
	}
	if c.changes != nil {
		maps.Copy(live, c.changes.unnamedPacks)
	}
	return slices.Sorted(maps.Keys(live)), nil
}

// LivePackMembers maps every layer a stored part's chain stores in a pack,
// in the pool or not, to that pack: the members the service knows to be
// present through their packs. A layer that stored parts name in more than
// one pack maps to the lowest pack ID. Only a blob-backed cache answers.
func (c *Cache) LivePackMembers() (map[digest.Digest]digest.Digest, error) {
	if !c.blobBacked {
		return nil, fmt.Errorf("live pack members: the cache has no blob store")
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	members := map[digest.Digest]digest.Digest{}
	for _, res := range c.resultsByID {
		for _, part := range res.storedParts {
			for _, layer := range part.layers {
				blob, pack := layer.layer.Descriptor.Digest, layer.pack
				if pack == "" {
					continue
				}
				if current, ok := members[blob]; !ok || pack < current {
					members[blob] = pack
				}
			}
		}
	}
	return members, nil
}

// BlobCacheUsage is what a blob-backed cache holds, as its limits count it.
type BlobCacheUsage struct {
	// PoolValues and PoolBytes are the pool as the memory stage measures
	// it: the values in the closure of the stored roots, each counted as its
	// record's bytes plus an entry's estimate.
	PoolValues int
	PoolBytes  int64
	// PoolBlobs and PoolBlobBytes are the distinct layer blobs the pool's
	// stored parts name, each at the largest size they give it, as the disk
	// stage measures them.
	PoolBlobs     int
	PoolBlobBytes int64
	// Entries, Terms, ClassSlots and Holdings are the counts the service's
	// memory estimate weighs.
	Entries    int
	Terms      int
	ClassSlots int
	Holdings   int
	// ReadIndexBytes is what the cache keeps of the records of what calls
	// read (CacheMetadataEstimate.ReadIndexBytes).
	ReadIndexBytes int64
}

// BlobCacheUsage reads what the cache holds, as its limits count it, under
// one hold of egraphMu for reading: the pool's measure as the cache keeps it
// (cache_pool_measure.go), and the counts beside it. It walks nothing. Only
// a blob-backed cache answers.
func (c *Cache) BlobCacheUsage() (BlobCacheUsage, error) {
	if !c.blobBacked {
		return BlobCacheUsage{}, fmt.Errorf("blob cache usage: the cache has no blob store")
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	usage := BlobCacheUsage{
		PoolValues:     c.pool.values,
		PoolBytes:      c.pool.bytes,
		PoolBlobs:      len(c.pool.blobs),
		PoolBlobBytes:  c.pool.blobBytes,
		Entries:        len(c.resultsByID),
		Terms:          len(c.egraphTerms),
		ClassSlots:     c.eqClassSlotsLocked(),
		ReadIndexBytes: c.reads.bytes + c.keptReadBytes,
	}
	for _, state := range c.remoteCaches {
		usage.Holdings += state.holdings
	}
	return usage, nil
}
