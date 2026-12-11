package dagql

import (
	"cmp"
	"context"
	"encoding/json"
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
// is not. A caller finds the records of a key (ObservedCandidates), decides
// whether one holds, and loads its result (LoadResultByResultID).

// maxObservedRecords bounds the distinct records a lookup finds under one key.
// A run whose reads vary would otherwise add one each time, and a lookup tries
// each.
const maxObservedRecords = 8

// ObservedRecord is what the run behind a result read of the directories it
// observed.
type ObservedRecord struct {
	// Key is the run's identity without the directories that Reads marks as
	// replaced. Empty when no lookup may find the record: no directory is
	// left out of the run's identity, or the run didn't see every read of one
	// that is.
	Key digest.Digest `json:"key,omitempty"`
	// Reads is what the run read of each directory it observed.
	Reads []ObservedReads `json:"reads"`
}

// ObservedReads is what a run read of one directory, as paths in it.
type ObservedReads struct {
	// Mount tells the run's directories apart: where it had this one.
	Mount string `json:"mount"`
	// Source is the content digest of the directory.
	Source digest.Digest `json:"source"`
	// Replaced is set when the record's Key leaves this directory out, so that
	// a lookup has to find that Digest holds in the one it has.
	Replaced bool `json:"replaced,omitempty"`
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
// read the same paths of the directories their key leaves out, where those
// held the same.
func (record *ObservedRecord) identity() digest.Digest {
	h := hashutil.NewHasher()
	for _, reads := range record.Reads {
		if !reads.Replaced {
			continue
		}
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

type observedSinkKey struct{}

// observedSink takes the record of the resolver or lazy body that runs under
// a context.
type observedSink struct {
	mu     sync.Mutex
	record *ObservedRecord
}

func (s *observedSink) load() *ObservedRecord {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record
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

// setObserved gives res the record, if any.
func (c *Cache) setObserved(ctx context.Context, res *sharedResult, record *ObservedRecord) {
	if res == nil || record == nil {
		return
	}
	c.lockGraphForCtx(ctx, workPublication)
	defer c.egraphMu.Unlock()
	c.setObservedLocked(res, record)
}

// setObservedLocked gives res the record. Requires egraphMu for writing.
func (c *Cache) setObservedLocked(res *sharedResult, record *ObservedRecord) {
	if record == nil || c.resultsByID[res.id] != res {
		return
	}
	entry, err := newObservedEntry(record)
	if err != nil {
		return
	}
	c.dropObservedLocked(res)
	c.holdObservedLocked(res, entry)
	c.noteSavedEntryLocked(res.id)
}

// holdObservedLocked keeps the entry's record and, when it has a key, indexes
// it, taking from the index the records least recently used past the key's
// bound. The entries keep those: what their runs read is still true.
func (c *Cache) holdObservedLocked(res *sharedResult, entry *observedEntry) {
	if c.observedByResult == nil {
		c.observedByResult = make(map[sharedResultID]*observedEntry)
	}
	c.observedByResult[res.id] = entry
	key := entry.record.Key
	if key == "" {
		return
	}
	if c.observedByKey == nil {
		c.observedByKey = make(map[digest.Digest][]*sharedResult)
	}
	c.observedByKey[key] = append(c.observedByKey[key], res)
	for {
		used := map[digest.Digest]int64{}
		for _, other := range c.observedByKey[key] {
			identity := c.observedByResult[other.id].identity
			used[identity] = max(used[identity], other.loadPayloadState().lastUsedAtUnixNano)
		}
		if len(used) <= maxObservedRecords {
			return
		}
		var oldest digest.Digest
		for identity, at := range used {
			if oldest == "" || at < used[oldest] || at == used[oldest] && identity < oldest {
				oldest = identity
			}
		}
		c.observedByKey[key] = slices.DeleteFunc(c.observedByKey[key], func(other *sharedResult) bool {
			return c.observedByResult[other.id].identity == oldest
		})
	}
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

// ObservedCandidate is an entry whose record a lookup may find holds.
type ObservedCandidate struct {
	ResultID uint64
	Record   *ObservedRecord
}

// ObservedCandidates returns the distinct records under key, each with the
// entry that used it last, the most recently used first.
func (c *Cache) ObservedCandidates(ctx context.Context, key digest.Digest) []ObservedCandidate {
	now := time.Now().Unix()
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	type held struct {
		res  *sharedResult
		used int64
	}
	var entries []held
	for _, res := range c.observedByKey[key] {
		if res.noValueLocked() || res.expiresAtUnix != 0 && res.expiresAtUnix <= now {
			continue
		}
		entries = append(entries, held{res: res, used: res.loadPayloadState().lastUsedAtUnixNano})
	}
	slices.SortFunc(entries, func(a, b held) int {
		return cmp.Or(cmp.Compare(b.used, a.used), cmp.Compare(b.res.id, a.res.id))
	})
	seen := map[digest.Digest]bool{}
	var out []ObservedCandidate
	for _, entry := range entries {
		observed := c.observedByResult[entry.res.id]
		if seen[observed.identity] {
			continue
		}
		seen[observed.identity] = true
		out = append(out, ObservedCandidate{ResultID: uint64(entry.res.id), Record: observed.record})
	}
	return out
}

// UseObserved counts the entry numbered resultID used by a lookup that found
// its record holds, so the key's bound keeps it.
func (c *Cache) UseObserved(ctx context.Context, resultID uint64) {
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	if res := c.resultsByID[sharedResultID(resultID)]; res != nil {
		touchSharedResultLastUsed(res, time.Now().UnixNano())
	}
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
