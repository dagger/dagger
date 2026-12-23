package dagql

import (
	"encoding/binary"
	"hash/maphash"
	"slices"

	"github.com/opencontainers/go-digest"
)

// A merge carries an entry the engine holds as a held row, with calls kept on
// it, the lists their inputs are named by and records of what the calls that
// returned it read. The identity a call teaches, and a record, stay with the
// engine's entry, so a held row carries only the calls and records the engine
// has something new to learn from: the hash of each, taken as a bundle is
// built, is looked for among those of what the recipient was sent
// (HeldBy.CallsSent).

// SentCalls is what a recipient was sent of one entry's calls and returned
// reads.
type SentCalls struct {
	// Hashes are, sorted, the hashes of each of them
	// (StoredBundleResult.CallHashes).
	Hashes []uint64
	// Holder is the number of the recipient's holding of the entry that has
	// them.
	Holder uint64
}

func (s SentCalls) has(hash uint64) bool {
	_, found := slices.BinarySearch(s.Hashes, hash)
	return found
}

// callsSent decides, for one walk of a recipient's bundle, which entries'
// calls and returned reads the recipient was sent. It is nil for a recipient
// that keeps no account of them (HeldBy.CallsSent).
type callsSent struct {
	c   *Cache
	h   *HeldBy
	now int64
	// holds and carries report whether the recipient holds an entry, and
	// whether the walk's bundle carries it. carries is nil for StoredCalls,
	// which answers for a bundle that carries no more of a class than the
	// recipient holds.
	holds   func(*sharedResult) bool
	carries func(sharedResultID) bool
	classes map[eqClassID]classHash
}

// classHash is the hash a walk took of a class (callsSent.classLocked). It
// stands while by, the digest it was taken under, is in the class of that
// number.
type classHash struct {
	by   digest.Digest
	hash uint64
}

func (c *Cache) newCallsSent(h *HeldBy, now int64, carries func(sharedResultID) bool) *callsSent {
	if h == nil || h.CallsSent == nil {
		return nil
	}
	holds := func(res *sharedResult) bool { return h.heldLocked(res, now) }
	return &callsSent{c: c, h: h, now: now, holds: holds, carries: carries, classes: map[eqClassID]classHash{}}
}

// callHashSeed seeds every hash of calls, which are compared within one
// process.
var callHashSeed = maphash.MakeSeed()

// sentLocked returns what h says the recipient was sent of res's calls and
// returned reads (CallsSent), if it may still have them: its holding they were
// sent under hasn't expired, and res doesn't expire. An entry that expires is
// sent them with every merge: a value the engine replaces in place loses its
// expiry, and only the merge of a call gives it back. A build leaves out those
// of them that still hash as something sent, and a price counts them all out
// whatever they hash as: it takes no hash, so it misses those a held row
// sends. Requires egraphMu.
func (h *HeldBy) sentLocked(res *sharedResult, nowUnix int64) (SentCalls, bool) {
	if h == nil || h.CallsSent == nil || res.expiresAtUnix != 0 {
		return SentCalls{}, false
	}
	sent, ok := h.CallsSent(uint64(res.id))
	// The engine may have replaced an entry whose holding expired: it keeps
	// the number on the Cloud until the new entry under it is reported.
	if !ok || !slices.ContainsFunc(res.cacheHolderRefsLocked(h.Cache), func(ref holderRef) bool {
		return ref.key.Number == sent.Holder && (ref.h.expiresAtUnix == 0 || ref.h.expiresAtUnix > nowUnix)
	}) {
		return SentCalls{}, false
	}
	return sent, true
}

// hadCallsLocked reports whether the recipient was sent every call res's held
// row would carry, as each hashes now. Requires egraphMu.
func (s *callsSent) hadCallsLocked(terms *namedTerms, res *sharedResult) bool {
	if s == nil {
		return false
	}
	sent, ok := s.h.sentLocked(res, s.now)
	if !ok {
		return false
	}
	hashes := s.hashesLocked(s.c.sendableKeptLocked(s.h, terms, res), nil)
	return !slices.ContainsFunc(hashes, func(hash uint64) bool { return !sent.has(hash) })
}

// chosenReads are the returned reads an entry's row carries, chosen as the walk
// hashed them: the row is copied later, when others may be kept, and carries
// those that were hashed. They are of the value the entry had then, which had
// been replaced replacements times.
type chosenReads struct {
	reads        []*keptRead
	replacements uint64
}

// leaveOutSentLocked returns those of calls, the calls res's row would carry,
// that the build sends: all of them, but for a held row those the recipient
// wasn't sent. It notes what the recipient has of res's calls and returned
// reads once it takes the bundle (callHashes), the returned reads res's row
// carries (rowReads) and whether it leaves anything out (leftOut). Requires
// egraphMu.
func (build *storedBundleBuild) leaveOutSentLocked(res *sharedResult, calls []*keptCall) []*keptCall {
	reads := res.returnedReadsLocked()
	if len(calls) == 0 && len(reads) == 0 {
		return calls
	}
	hashes := build.callsSent.hashesLocked(calls, reads)
	var record SentCalls
	if build.held[res.id] {
		if sent, ok := build.heldBy.sentLocked(res, build.now); ok {
			var newCalls []*keptCall
			for i, call := range calls {
				if !sent.has(hashes[i]) {
					newCalls = append(newCalls, call)
				}
			}
			var newReads []*keptRead
			for i, read := range reads {
				if !sent.has(hashes[len(calls)+i]) {
					newReads = append(newReads, read)
				}
			}
			if len(newCalls) < len(calls) || len(newReads) < len(reads) {
				if build.leftOut == nil {
					build.leftOut = map[sharedResultID]bool{}
				}
				build.leftOut[res.id] = true
				build.callsLeftOut += len(calls) - len(newCalls)
				// The reply must name the entry these were sent to, or the
				// engine replaced it and what it has is unknown. That is so
				// of a row left with nothing to carry too, so it keeps a
				// record like any other.
				record.Holder = sent.Holder
				calls, reads = newCalls, newReads
			}
		}
	}
	if build.rowReads == nil {
		build.rowReads = map[sharedResultID]chosenReads{}
	}
	build.rowReads[res.id] = chosenReads{reads: reads, replacements: res.replacements}
	slices.Sort(hashes)
	record.Hashes = hashes
	if build.callHashes == nil {
		build.callHashes = map[uint64]SentCalls{}
	}
	build.callHashes[uint64(res.id)] = record
	return calls
}

// hashesLocked hashes what the recipient learns of each call of calls and of
// each returned read of reads: of a call, the call and what it can know each
// input's class by, and of a record, its key. It returns one hash of each, the
// calls' first. Requires egraphMu.
func (s *callsSent) hashesLocked(calls []*keptCall, reads []*keptRead) []uint64 {
	hashes := make([]uint64, 0, len(calls)+len(reads))
	var h maphash.Hash
	h.SetSeed(callHashSeed)
	for _, call := range calls {
		h.Reset()
		// The recipe stands for the field, the self digest and the inputs' own
		// digests.
		writeHashed(&h, "call")
		writeHashed(&h, call.id.recipe.String())
		for _, extra := range call.id.extras {
			writeHashed(&h, extra.Label)
			writeHashed(&h, extra.Digest.String())
		}
		for i := range call.id.inputs {
			writeNumber(&h, s.classLocked(call.inputDigest(i)).hash)
		}
		hashes = append(hashes, h.Sum64())
	}
	for _, read := range reads {
		h.Reset()
		// A record is fixed once it is kept, so its key stands for it.
		writeHashed(&h, "read")
		writeHashed(&h, read.key.String())
		hashes = append(hashes, h.Sum64())
	}
	return hashes
}

// classLocked is the hash of what a list of the class of input tells the
// recipient: its labeled digests, its digests if no entry holds it, and its
// entries' recipes (classEntriesLocked). A list takes only maxClassDigests, so
// where the class has more, the order it takes the recipes in counts too.
// Requires egraphMu.
func (s *callsSent) classLocked(input digest.Digest) classHash {
	c := s.c
	class := c.eqClassRootLocked(c.egraphDigestToClass[input.String()])
	if class == 0 {
		return classHash{}
	}
	if seen, ok := s.classes[class]; ok && c.eqClassRootLocked(c.egraphDigestToClass[seen.by.String()]) == class {
		return seen
	}
	out := classHash{by: input}
	captured := c.captureReadClassLocked(class, s.now)
	anchor, has := c.classEntriesLocked(class, s.now, s.holds, s.carries)
	// Before the recipes go the input's own digest, the frame's and the anchor.
	if len(captured.labeled)+len(captured.others)+len(has)+3 <= maxClassDigests {
		slices.Sort(has)
	}
	var h maphash.Hash
	h.SetSeed(callHashSeed)
	writeHashed(&h, anchor)
	for _, digests := range [][]string{captured.labeled, captured.others, has} {
		writeNumber(&h, uint64(len(digests)))
		for _, dig := range digests {
			writeHashed(&h, dig)
		}
	}
	out.hash = h.Sum64()
	s.classes[class] = out
	return out
}

func writeHashed(h *maphash.Hash, s string) {
	writeNumber(h, uint64(len(s)))
	_, _ = h.WriteString(s)
}

func writeNumber(h *maphash.Hash, n uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	_, _ = h.Write(b[:])
}
