package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/hashutil"
)

// An observed record lets a result serve a call that isn't its own: one whose
// inputs are the same but for directories the run only read in part, where
// what it read holds in the new ones too. The cache never takes the two calls
// for each other, as equivalence is transitive and "one record holds for both"
// is not. A caller makes the key its call shares with such others
// (ObservedKey), finds the records under it (ObservedCandidates), decides
// whether one holds, and loads its result (LoadObserved).

// maxObservedRecords bounds the results a lookup finds under one key, one for
// each distinct record. A run whose reads vary would otherwise add one each
// time, and a lookup tries each.
const maxObservedRecords = 8

// ObservedRecord is what the run behind a result read of the directories it
// observed.
type ObservedRecord struct {
	// Key is the run's identity without the directories it observed
	// (ObservedKey). Empty when no lookup may find the record: no directory
	// is left out of the run's identity, or the run didn't see every read of
	// one.
	Key digest.Digest `json:"key,omitempty"`
	// Reads is what the run read of each directory it observed.
	Reads []ObservedReads `json:"reads,omitempty"`
	// Also is what the work of the calls that returned the result read of the
	// observed directories they took (CollectObservedReads). A lookup doesn't
	// go by it.
	Also []ObservedReads `json:"also,omitempty"`
	// Ran is set once the run of the result's own call, one that may read
	// (ObservedRun), has recorded: what it read is in Reads and Also.
	Ran bool `json:"ran,omitempty"`
}

// ObservedReads is what a run read of one directory, as paths in it.
type ObservedReads struct {
	// Mount tells the run's directories apart: where it had this one.
	Mount string `json:"mount"`
	// Source is the content digest of the directory.
	Source digest.Digest `json:"source"`
	// Complete is set when the run saw every read of the directory. Without
	// it, the run may have read anything in it.
	Complete bool `json:"complete,omitempty"`
	// Looked are the paths found: files and symlinks read or looked up, and
	// directories looked up.
	Looked []string `json:"looked,omitempty"`
	// Listed are the directories whose names were read.
	Listed []string `json:"listed,omitempty"`
	// Absent are the paths found missing.
	Absent []string `json:"absent,omitempty"`
	// Digest is what those paths held.
	Digest digest.Digest `json:"digest,omitempty"`
}

// identity is the same for two records that a lookup can't tell apart: they
// read the same paths of their directories, where those held the same.
func (record *ObservedRecord) identity() digest.Digest {
	h := hashutil.NewHasher()
	for _, reads := range record.Reads {
		h = h.WithString(reads.Mount).WithDelim()
		for _, paths := range [][]string{reads.Looked, reads.Listed, reads.Absent} {
			for _, p := range paths {
				h = h.WithString(p).WithDelim()
			}
			h = h.WithDelim()
		}
		h = h.WithString(reads.Digest.String()).WithDelim()
	}
	return digest.Digest(h.DigestAndClose())
}

// observedEntry is an entry's record. Immutable.
type observedEntry struct {
	record   *ObservedRecord
	identity digest.Digest
	encoded  []byte
}

func newObservedEntry(record *ObservedRecord) (*observedEntry, error) {
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return &observedEntry{record: record, identity: record.identity(), encoded: encoded}, nil
}

func decodeObservedEntry(encoded []byte) (*observedEntry, error) {
	record := &ObservedRecord{}
	if err := json.Unmarshal(encoded, record); err != nil {
		return nil, err
	}
	return &observedEntry{record: record, identity: record.identity(), encoded: encoded}, nil
}

// observedArgDigest stands for a replaced argument in an ObservedKey.
var observedArgDigest = digest.FromString("observed")

// ObservedKey is call's identity without the directories that calls on its
// chain of receivers were given for the run only to observe: runs under one
// key differ at most in those. The chain is walked from call down to the first
// receiver follow rejects, and replaced names the argument of a call on it
// that takes such a directory, or is "". Everything else counts by its content
// where that is known, so that an input made another way with the same content
// keeps the key. It is "" when the chain has no replaced argument.
func (c *Cache) ObservedKey(call *ResultCall, follow func(*ResultCall) bool, replaced func(*ResultCall) string) (digest.Digest, error) {
	chain := []*ResultCall{call}
	deepest := -1
	for ref := call.Receiver; ref != nil; ref = chain[len(chain)-1].Receiver {
		frame := ref.Call
		if frame == nil {
			frame = ref.loadSharedCall()
		}
		if frame == nil {
			frame = c.resultCallByResultID(sharedResultID(ref.ResultID))
		}
		if frame == nil {
			return "", fmt.Errorf("missing the call of result %d", ref.ResultID)
		}
		if !follow(frame) {
			break
		}
		if replaced(frame) != "" {
			deepest = len(chain)
		}
		chain = append(chain, frame)
	}
	if deepest < 0 {
		return "", nil
	}

	// A walk of its own, with no frame's memo, sees one state of the inputs.
	walk := &contentPreferredDigestTraversal{cache: c, noMemos: true}
	var below digest.Digest
	for i := deepest; i >= 0; i-- {
		frame := chain[i]
		var swapped *ResultCallRef
		if name := replaced(frame); name != "" {
			for _, arg := range frame.Args {
				if arg.Name == name && arg.Value != nil {
					swapped = arg.Value.ResultRef
				}
			}
		}
		next, err := frame.digestWithInputs(func(ref *ResultCallRef) (digest.Digest, error) {
			switch {
			case ref == swapped:
				return observedArgDigest, nil
			case i < deepest && ref == frame.Receiver:
				return below, nil
			}
			return walk.refDigest(ref)
		})
		if err != nil {
			return "", fmt.Errorf("observed key of %s: %w", frame.Field, err)
		}
		below = next
	}
	return below, nil
}

// CallDigestReplacing is call's identity with each input counted by its
// content where that is known, but for those replace gives a digest for: what
// a caller keys a record by when it leaves out more than a whole argument
// (see ObservedKey).
func (c *Cache) CallDigestReplacing(call *ResultCall, replace func(*ResultCallRef) (digest.Digest, bool, error)) (digest.Digest, error) {
	walk := &contentPreferredDigestTraversal{cache: c, noMemos: true}
	return call.digestWithInputs(func(ref *ResultCallRef) (digest.Digest, error) {
		if d, ok, err := replace(ref); ok || err != nil {
			return d, err
		}
		return walk.refDigest(ref)
	})
}

type observedSinkKey struct{}

// observedSink takes the record of the resolver or lazy body that runs under
// a context.
type observedSink struct {
	mu     sync.Mutex
	record *ObservedRecord
	also   []ObservedReads
}

func (s *observedSink) load() (record *ObservedRecord, also []ObservedReads) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record, s.also
}

func withObservedSink(ctx context.Context) (context.Context, *observedSink) {
	sink := &observedSink{}
	return context.WithValue(ctx, observedSinkKey{}, sink), sink
}

// SetObservedRecord gives the result of the resolver or lazy body that runs
// under ctx its observed record, once it succeeds. Outside one, it does
// nothing.
func SetObservedRecord(ctx context.Context, record *ObservedRecord) {
	if sink, _ := ctx.Value(observedSinkKey{}).(*observedSink); sink != nil {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.record = record
	}
}

// AddObservedReads adds to what is kept with the result of the call whose
// resolver runs under ctx, once it succeeds: what the call's work read, which
// holds of a result the call took from the cache too. Outside a resolver, it
// does nothing.
func AddObservedReads(ctx context.Context, reads []ObservedReads) {
	if sink, _ := ctx.Value(observedSinkKey{}).(*observedSink); sink != nil {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.also = mergeObservedReads(sink.also, reads)
	}
}

// setObserved gives res the record, if any.
func (c *Cache) setObserved(ctx context.Context, res *sharedResult, record *ObservedRecord) {
	if res == nil || record == nil {
		return
	}
	c.lockGraphForCtx(ctx, workPublication)
	defer c.egraphMu.Unlock()
	c.setObservedLocked(res, record, nil)
}

// setObservedLocked gives res the record, or keeps the one it has when record
// is nil, and adds also to it. Requires egraphMu for writing.
func (c *Cache) setObservedLocked(res *sharedResult, record *ObservedRecord, also []ObservedReads) {
	if (record == nil && len(also) == 0) || c.resultsByID[res.id] != res {
		return
	}
	next := ObservedRecord{}
	if prior := c.observedByResult[res.id]; prior != nil {
		next = *prior.record
		also = mergeObservedReads(prior.record.Also, also)
	}
	if record != nil {
		next = *record
		next.Ran = true
		also = mergeObservedReads(record.Also, also)
	}
	next.Also = also
	entry, err := newObservedEntry(&next)
	if err != nil {
		return
	}
	c.dropObservedLocked(res)
	c.holdObservedLocked(res, entry)
	c.noteSavedEntryLocked(res.id)
}

// holdObservedLocked keeps the entry's record and, when it has a key, indexes
// it. The index holds, under a key, one result for each distinct record, the
// one used last, and at most maxObservedRecords of them. A result left out of
// it keeps its record: what its run read is still true.
func (c *Cache) holdObservedLocked(res *sharedResult, entry *observedEntry) {
	if c.observedByResult == nil {
		c.observedByResult = make(map[sharedResultID]*observedEntry)
	}
	c.observedByResult[res.id] = entry
	// A walk for records goes through every result that has one.
	c.cascadeObservedBelowLocked(res)
	key := entry.record.Key
	if key == "" {
		return
	}
	if c.observedByKey == nil {
		c.observedByKey = make(map[digest.Digest][]*sharedResult)
	}
	lastUsed := func(res *sharedResult) int64 { return res.loadPayloadState().lastUsedAtUnixNano }
	indexed := c.observedByKey[key]
	same := slices.IndexFunc(indexed, func(other *sharedResult) bool {
		return c.observedByResult[other.id].identity == entry.identity
	})
	if same >= 0 {
		if lastUsed(indexed[same]) > lastUsed(res) {
			return
		}
		indexed = slices.Delete(indexed, same, same+1)
	}
	indexed = append(indexed, res)
	if len(indexed) > maxObservedRecords {
		oldest := 0
		for i, other := range indexed {
			if lastUsed(other) < lastUsed(indexed[oldest]) {
				oldest = i
			}
		}
		indexed = slices.Delete(indexed, oldest, oldest+1)
	}
	c.observedByKey[key] = indexed
}

// dropObservedLocked takes res's record, as when its value goes. Requires
// egraphMu for writing.
func (c *Cache) dropObservedLocked(res *sharedResult) {
	entry := c.observedByResult[res.id]
	if entry == nil {
		return
	}
	delete(c.observedByResult, res.id)
	key := entry.record.Key
	if key == "" {
		return
	}
	left := slices.DeleteFunc(c.observedByKey[key], func(other *sharedResult) bool { return other == res })
	if len(left) == 0 {
		delete(c.observedByKey, key)
	} else {
		c.observedByKey[key] = left
	}
}

// dropObservedRunLocked takes what the run of res's value recorded, as when the
// value goes and the entry stays. What the calls that returned the entry read
// stays: they still find it. Requires egraphMu for writing.
func (c *Cache) dropObservedRunLocked(res *sharedResult) {
	entry := c.observedByResult[res.id]
	if entry == nil {
		return
	}
	c.dropObservedLocked(res)
	if len(entry.record.Also) == 0 {
		return
	}
	if left, err := newObservedEntry(&ObservedRecord{Also: entry.record.Also}); err == nil {
		c.holdObservedLocked(res, left)
	}
}

// ObservedCandidate is a result whose record a lookup may find holds.
type ObservedCandidate struct {
	ResultID uint64
	Record   *ObservedRecord
	// ExpiresAtUnix is when the result expires, or 0, and PersistDeclined
	// whether the call that computed it declined to persist it. A result that
	// stands for it keeps to both (ExpireBy, DeclinePersistence).
	ExpiresAtUnix   int64
	PersistDeclined bool
	// entry is the record as it was listed.
	entry *observedEntry
}

// eligibleObservedLocked reports whether res holds a value a lookup may take.
// Requires egraphMu.
func eligibleObservedLocked(res *sharedResult, now int64) bool {
	return !res.noValueLocked() && (res.expiresAtUnix == 0 || res.expiresAtUnix > now)
}

// ObservedCandidates returns the results under key, one for each distinct
// record, the most recently used first.
func (c *Cache) ObservedCandidates(ctx context.Context, key digest.Digest) []ObservedCandidate {
	now := time.Now().Unix()
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	var results []*sharedResult
	for _, res := range c.observedByKey[key] {
		if eligibleObservedLocked(res, now) {
			results = append(results, res)
		}
	}
	slices.SortFunc(results, func(a, b *sharedResult) int {
		return cmp.Or(
			cmp.Compare(b.loadPayloadState().lastUsedAtUnixNano, a.loadPayloadState().lastUsedAtUnixNano),
			cmp.Compare(b.id, a.id),
		)
	})
	out := make([]ObservedCandidate, 0, len(results))
	for _, res := range results {
		entry := c.observedByResult[res.id]
		out = append(out, ObservedCandidate{
			ResultID:        uint64(res.id),
			Record:          entry.record,
			ExpiresAtUnix:   res.expiresAtUnix,
			PersistDeclined: res.persistDeclined,
			entry:           entry,
		})
	}
	return out
}

// LoadObserved loads for the session the result candidate was listed with, and
// counts it used. It reports false when the result's value is no longer the
// one the candidate's record is of, as after an expired value was replaced, or
// the session lacks a resource the result requires.
func (c *Cache) LoadObserved(ctx context.Context, sessionID string, dag *Server, candidate ObservedCandidate) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, fmt.Errorf("load observed result %d: no session to hold it", candidate.ResultID)
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, false, fmt.Errorf("load observed result %d: %w", candidate.ResultID, err)
	}
	res, loadErr := c.loadObserved(ctx, sessionID, dag, candidate)
	if op.finish(loadErr == nil && res != nil) {
		return nil, false, fmt.Errorf("load observed result %d: %w: %q", candidate.ResultID, ErrCacheSessionReleased, sessionID)
	}
	return res, res != nil, loadErr
}

func (c *Cache) loadObserved(ctx context.Context, sessionID string, dag *Server, candidate ObservedCandidate) (AnyResult, error) {
	lookup, err := c.holdObservedCandidate(ctx, sessionID, candidate)
	if err != nil || lookup.res == nil {
		return nil, err
	}
	touchSharedResultLastUsed(lookup.res, time.Now().UnixNano())
	return c.loadSelectedResultByResultID(ctx, sessionID, dag, candidate.ResultID, lookup)
}

// holdObservedCandidate gives the session the candidate's result, when it is
// still the one listed. A result a session holds keeps its value, so the check
// and the hold share one critical section.
func (c *Cache) holdObservedCandidate(ctx context.Context, sessionID string, candidate ObservedCandidate) (sharedResultLookup, error) {
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	res := c.resultsByID[sharedResultID(candidate.ResultID)]
	if res == nil || c.observedByResult[res.id] != candidate.entry ||
		!eligibleObservedLocked(res, time.Now().Unix()) ||
		!c.sessionSatisfiesResourceRequirementsLocked(sessionID, res) {
		return sharedResultLookup{}, nil
	}
	requiredGenAtCheck := res.requiredSessionResourcesGen.Load()
	alreadyTracked, trackedCount, err := c.acquireSessionResultLocked(ctx, sessionID, res)
	if err != nil {
		return sharedResultLookup{}, err
	}
	return sharedResultLookup{
		res:                res,
		requiredGenAtCheck: requiredGenAtCheck,
		alreadyTracked:     alreadyTracked,
		trackedCount:       trackedCount,
	}, nil
}

// ObservedRecordOf returns the record of res's entry, if it has one.
func (c *Cache) ObservedRecordOf(ctx context.Context, res AnyResult) *ObservedRecord {
	if res == nil {
		return nil
	}
	shared := res.cacheSharedResult()
	if shared == nil {
		return nil
	}
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	if entry := c.observedByResult[shared.id]; entry != nil {
		return entry.record
	}
	return nil
}
