package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencontainers/go-digest"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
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

// maxObservedCalls bounds the calls one result's record names. A result that
// many calls are answered with, such as an empty directory, would otherwise
// keep every one of them and what it read.
const maxObservedCalls = 1024

// ObservedRecord is what the run behind a result read of the directories it
// observed.
type ObservedRecord struct {
	// Key is the run's identity without the directories it observed
	// (ObservedKey). Empty when no lookup may find the record: no directory
	// is left out of the run's identity, the run didn't see every read of
	// one, or the call declined reuse of its result (DeclineReuse).
	Key digest.Digest `json:"key,omitempty"`
	// Reads is what the run read of each directory it observed.
	Reads []ObservedReads `json:"reads,omitempty"`
	// Also is what the work of the calls that returned the result read of the
	// observed directories they took (CollectObservedReads). A lookup doesn't
	// go by it.
	Also []ObservedReads `json:"also,omitempty"`
	// Run names the call whose own run Reads is of, and Of the calls whose reads
	// Also holds, each by its field and its inputs' content (observedRun). A
	// call that may read (ObservedRun), answered with a result that names it in
	// neither, may have read anything it took (covers).
	Run digest.Digest   `json:"run,omitempty"`
	Of  []digest.Digest `json:"of,omitempty"`
	// ReadsUnknown is set where a service of the session ran during the work
	// that returned the result, or made a result it took (ServiceStarted), or
	// where the work was told what no record holds, as by the user's answer to a
	// question it asked (MarkWorkTold). The work may then have learned anything
	// of any observed directory, so work that reaches the record counts as
	// having read all of every one it took.
	ReadsUnknown bool `json:"readsUnknown,omitempty"`
	// ReadsContext is set where the work that returned the result read what a
	// module's context holds through a call it made itself (MarkReadsContext),
	// as a contextual argument does, which neither the run's key nor the
	// directories it observed hold. No lookup finds such a record, whatever its
	// Key, so no later run takes it for its own, and work that is handed the
	// result read the context too (CollectObservedReads).
	ReadsContext bool `json:"readsContext,omitempty"`
	// Made is set where the module call that made the result executed in this
	// cache, and Executed names, each by its execution name
	// (Cache.executionName), the module calls that executed here and were
	// answered with it. A module call answered with a result that names it in
	// neither has no evidence here of how it ran: it may have read what a
	// module's context holds, as one that another cache ran, or that a cache
	// taught as another way to get the result, may have (CollectObservedReads).
	// A result that nothing but the calls' names says anything of (no reads, no
	// flags) has no key either.
	Made     bool            `json:"made,omitempty"`
	Executed []digest.Digest `json:"executed,omitempty"`
}

// indexed reports whether a lookup by the record's key may find it. A record
// with no key is not, and neither is one that says its run read what a module's
// context holds, which no other run's directories can stand for.
func (record *ObservedRecord) indexed() bool {
	return record.Key != "" && !record.ReadsContext
}

// hasFacts reports whether record says anything of what a run read, apart from
// which calls executed here.
func (record *ObservedRecord) hasFacts() bool {
	return record.Key != "" || len(record.Reads) > 0 || len(record.Also) > 0 ||
		record.Run != "" || len(record.Of) > 0 || record.ReadsUnknown || record.ReadsContext
}

// executedBy reports whether record has evidence that the module call with the
// execution name call executed in this cache and was answered with its result.
func (record *ObservedRecord) executedBy(call digest.Digest) bool {
	return record != nil && call != "" && slices.Contains(record.Executed, call)
}

// covers reports whether record holds what the call named call read.
func (record *ObservedRecord) covers(call digest.Digest) bool {
	return record != nil && (record.Run == call || slices.Contains(record.Of, call))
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
	// ByID is set where the directory is not one the call's own inputs hold
	// (the sources given to HandedObservedReads), but the work was handed it
	// another way: it loaded it by its ID, made it itself, or took a result
	// that depends on it or has a record that names it. No input of the call
	// tells of such a read, so the record keeps it past maxObservedCalls.
	ByID bool `json:"byID,omitempty"`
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
// read the same paths of their directories, where those held the same. One
// whose reads of a directory are not all known holds for that directory alone.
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
		if !reads.Complete {
			h = h.WithString(reads.Source.String())
		}
		h = h.WithDelim().WithString(reads.Digest.String()).WithDelim()
	}
	return digest.Digest(h.DigestAndClose())
}

// observedPaths are the paths of one ObservedReads. Many records have the same
// ones, as every check of one package does, so a saved record names them by
// their digest, and the cache and its database hold each list once.
type observedPaths struct {
	Looked []string `json:"looked,omitempty"`
	Listed []string `json:"listed,omitempty"`
	Absent []string `json:"absent,omitempty"`
}

func (paths observedPaths) empty() bool {
	return len(paths.Looked)+len(paths.Listed)+len(paths.Absent) == 0
}

// observedList is a list of paths the cache holds. Guarded by egraphMu.
type observedList struct {
	paths observedPaths
	// saved is the list as the database holds it.
	saved []byte
	// records counts the records of entries that name the list.
	records int
	// bytes is what the list took in the estimate when the cache made it
	// (observedListBytes), and what dropping it gives back.
	bytes int64
	// captured is set when the database may hold the list: it was read from
	// it, or a save has taken it. The save sets it, holding egraphMu only for
	// reading.
	captured atomic.Bool
}

type savedObservedReads struct {
	Mount    string        `json:"mount"`
	Source   digest.Digest `json:"source"`
	Complete bool          `json:"complete,omitempty"`
	ByID     bool          `json:"byID,omitempty"`
	List     digest.Digest `json:"list,omitempty"`
	Digest   digest.Digest `json:"digest,omitempty"`
}

type savedObservedRecord struct {
	Key          digest.Digest        `json:"key,omitempty"`
	Reads        []savedObservedReads `json:"reads,omitempty"`
	Also         []savedObservedReads `json:"also,omitempty"`
	Run          digest.Digest        `json:"run,omitempty"`
	Of           []digest.Digest      `json:"of,omitempty"`
	ReadsUnknown bool                 `json:"readsUnknown,omitempty"`
	ReadsContext bool                 `json:"readsContext,omitempty"`
	Made         bool                 `json:"made,omitempty"`
	Executed     []digest.Digest      `json:"executed,omitempty"`
}

// observedEntry is an entry's record. Immutable once the cache holds it
// (holdObservedLocked).
type observedEntry struct {
	record   *ObservedRecord
	identity digest.Digest
	// encoded is the record as it is saved.
	encoded []byte
	// lists names the paths of each of record's Reads and Also that has any, in
	// their order, and saved is each list's saved form until the cache holds
	// the entry.
	lists []digest.Digest
	saved [][]byte
	// bytes is what the entry took in the estimate when the cache held it
	// (observedEntryBytes), and what dropping it gives back. Set when the cache
	// holds the entry, and guarded by egraphMu.
	bytes int64
}

func newObservedEntry(record *ObservedRecord) (*observedEntry, error) {
	// The cache points the entry's paths at the lists it holds, so the entry
	// has its own copy of what names them.
	own := *record
	own.Reads, own.Also = slices.Clone(record.Reads), slices.Clone(record.Also)
	entry := &observedEntry{record: &own, identity: own.identity()}
	name := func(all []ObservedReads) ([]savedObservedReads, error) {
		var named []savedObservedReads
		for _, reads := range all {
			saved := savedObservedReads{Mount: reads.Mount, Source: reads.Source, Complete: reads.Complete, ByID: reads.ByID, Digest: reads.Digest}
			if paths := (observedPaths{reads.Looked, reads.Listed, reads.Absent}); !paths.empty() {
				list, err := json.Marshal(paths)
				if err != nil {
					return nil, err
				}
				saved.List = digest.FromBytes(list)
				entry.lists = append(entry.lists, saved.List)
				entry.saved = append(entry.saved, list)
			}
			named = append(named, saved)
		}
		return named, nil
	}
	saved := savedObservedRecord{Key: own.Key, Run: own.Run, Of: own.Of, ReadsUnknown: own.ReadsUnknown, ReadsContext: own.ReadsContext, Made: own.Made, Executed: own.Executed}
	var err error
	if saved.Reads, err = name(own.Reads); err != nil {
		return nil, err
	}
	if saved.Also, err = name(own.Also); err != nil {
		return nil, err
	}
	if entry.encoded, err = json.Marshal(saved); err != nil {
		return nil, err
	}
	return entry, nil
}

// decodeObservedEntry reads a saved record, whose paths are among lists.
func decodeObservedEntry(encoded []byte, lists map[digest.Digest]*observedList) (*observedEntry, error) {
	var saved savedObservedRecord
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return nil, err
	}
	record := &ObservedRecord{Key: saved.Key, Run: saved.Run, Of: saved.Of, ReadsUnknown: saved.ReadsUnknown, ReadsContext: saved.ReadsContext, Made: saved.Made, Executed: saved.Executed}
	entry := &observedEntry{record: record, encoded: encoded}
	read := func(named []savedObservedReads) ([]ObservedReads, error) {
		var all []ObservedReads
		for _, saved := range named {
			reads := ObservedReads{Mount: saved.Mount, Source: saved.Source, Complete: saved.Complete, ByID: saved.ByID, Digest: saved.Digest}
			if saved.List != "" {
				list := lists[saved.List]
				if list == nil {
					return nil, fmt.Errorf("list %s is missing", saved.List)
				}
				reads.Looked, reads.Listed, reads.Absent = list.paths.Looked, list.paths.Listed, list.paths.Absent
				entry.lists = append(entry.lists, saved.List)
				entry.saved = append(entry.saved, list.saved)
			}
			all = append(all, reads)
		}
		return all, nil
	}
	var err error
	if record.Reads, err = read(saved.Reads); err != nil {
		return nil, err
	}
	if record.Also, err = read(saved.Also); err != nil {
		return nil, err
	}
	entry.identity = record.identity()
	return entry, nil
}

// holdObservedListsLocked takes the lists a new entry names into the cache, and
// points the entry's paths at the ones it holds. Requires egraphMu for writing.
func (c *Cache) holdObservedListsLocked(entry *observedEntry) {
	if len(entry.lists) > 0 && c.observedLists == nil {
		c.observedLists = make(map[digest.Digest]*observedList)
	}
	n := 0
	for _, all := range [][]ObservedReads{entry.record.Reads, entry.record.Also} {
		for i := range all {
			reads := &all[i]
			paths := observedPaths{reads.Looked, reads.Listed, reads.Absent}
			if paths.empty() {
				continue
			}
			name := entry.lists[n]
			list := c.observedLists[name]
			if list == nil {
				list = &observedList{paths: paths, saved: entry.saved[n]}
				list.bytes = observedListBytes(list)
				c.observedBytes += list.bytes
				c.observedLists[name] = list
				// The database still holds a list the cache dropped since the
				// last save.
				if _, ok := c.observedListsDropped[name]; ok {
					list.captured.Store(true)
					deleteCounted(c.observedListsDropped, name, &c.graphSlack.observedListsDropped)
				}
			}
			list.records++
			reads.Looked, reads.Listed, reads.Absent = list.paths.Looked, list.paths.Listed, list.paths.Absent
			n++
		}
	}
	entry.saved = nil
}

// observedListRowsLocked returns the lists that the record of the result id
// names, as the database holds them. Requires egraphMu.
func (c *Cache) observedListRowsLocked(id sharedResultID) []persistdb.MirrorObservedList {
	entry := c.observedByResult[id]
	if entry == nil {
		return nil
	}
	var rows []persistdb.MirrorObservedList
	for _, name := range entry.lists {
		if list := c.observedLists[name]; list != nil {
			list.captured.Store(true)
			rows = append(rows, persistdb.MirrorObservedList{Digest: name.String(), Paths: list.saved})
		}
	}
	return rows
}

// dropObservedListLocked has the next save delete the list named name, which
// the database may hold and the cache no longer does. Requires egraphMu for
// writing.
func (c *Cache) dropObservedListLocked(name digest.Digest) {
	if c.observedListsDropped == nil {
		c.observedListsDropped = make(map[digest.Digest]uint64)
	}
	c.observedListDrops++
	c.observedListsDropped[name] = c.observedListDrops
}

// observedArgDigest stands for a replaced argument in an ObservedKey.
var observedArgDigest = digest.FromString("observed")

// leftOutOfRecords names the implicit inputs that the names of runs leave out
// (see LeaveOutOfRecords).
var leftOutOfRecords sync.Map

// LeaveOutOfRecords declares that the implicit input named name is in the cache
// key of a call, which says what the call's result is, but not in the names
// records know a run by (ObservedKey and CallDigestReplacing). A record says
// what a run read, and that does not depend on an input declared this way: two
// runs that differ only in it read the same, so the record of one holds for the
// other. The recipe comparison (dagql/recipediff) still reports the input as a
// difference, like any other input: only the cache says that two results are
// interchangeable.
//
// Call it from package initialization only: a name declared later would leave
// the records already made under names that count it, and the runs that look
// them up under names that don't.
func LeaveOutOfRecords(name string) {
	leftOutOfRecords.Store(name, struct{}{})
}

// LeftOutOfRecords reports whether the implicit input named name was declared
// by LeaveOutOfRecords.
func LeftOutOfRecords(name string) bool {
	_, ok := leftOutOfRecords.Load(name)
	return ok
}

// ObservedKey is call's identity without the directories that calls on its
// chain of receivers were given for the run only to observe: runs under one
// key differ at most in those. The chain is walked from call down to the first
// receiver follow rejects, and replaced names the argument of a call on it
// that takes such a directory, or is "". Everything else counts by its held
// digest (recordNames): by its content where it has one, so that an input made
// another way with the same content keeps the key, and by its run where it can
// differ from one run to the next. The implicit inputs that records leave out
// are left out of each (see LeaveOutOfRecords). It is "" when the chain has no
// replaced argument.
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

	// A walk of its own sees one state of the inputs.
	names := newRecordNames(c)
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
		next, err := names.digest(frame, func(ref *ResultCallRef) (digest.Digest, bool, error) {
			switch {
			case ref == swapped:
				return observedArgDigest, true, nil
			case i < deepest && ref == frame.Receiver:
				return below, true, nil
			}
			return "", false, nil
		})
		if err != nil {
			return "", fmt.Errorf("observed key of %s: %w", frame.Field, err)
		}
		below = next
	}
	return below, nil
}

// CallDigestReplacing is call's identity with each input counted by its held
// digest, but for those replace gives a digest for: what a caller keys a record
// by when it leaves out more than a whole argument (see ObservedKey). It leaves
// out the implicit inputs that records leave out (see LeaveOutOfRecords), in
// call and in the inputs it counts by their calls.
func (c *Cache) CallDigestReplacing(call *ResultCall, replace func(*ResultCallRef) (digest.Digest, bool, error)) (digest.Digest, error) {
	return newRecordNames(c).digest(call, replace)
}

// recordNames names the calls and inputs of a record's run. It counts each
// input by its held digest, as the cache counts what two values hold: an input
// that can differ from one run to the next is named by the run, so a record of
// a run over one never answers a call over another, though the two calls have
// one recipe, as when an input's value was replaced after it expired. It leaves
// out the implicit inputs that records leave out (see LeaveOutOfRecords).
type recordNames struct {
	c    *Cache
	held *HeldDigests
}

// newRecordNames starts a walk of its own, which sees one state of the inputs.
func newRecordNames(c *Cache) *recordNames {
	return &recordNames{c: c, held: &HeldDigests{leaveOut: LeftOutOfRecords}}
}

// digest is the digest of call with each input counted by its held digest, and
// the module it runs by its code's, but for the references replace gives a
// digest for.
func (names *recordNames) digest(call *ResultCall, replace func(*ResultCallRef) (digest.Digest, bool, error)) (digest.Digest, error) {
	ofRef, ofCode := names.held.refDigests(names.c)
	counted := func(of func(*ResultCallRef) (digest.Digest, error)) func(*ResultCallRef) (digest.Digest, error) {
		return func(ref *ResultCallRef) (digest.Digest, error) {
			if replace != nil {
				if dgst, ok, err := replace(ref); ok || err != nil {
					return dgst, err
				}
			}
			return of(ref)
		}
	}
	return call.digestInputsFor(counted(ofRef), counted(ofCode), names.held.leaveOut)
}

type observedSinkKey struct{}

// observedSink takes the record of the resolver or lazy body that runs under
// a context.
type observedSink struct {
	mu     sync.Mutex
	record *ObservedRecord
	also   []ObservedReads
	// ran names the call that ran, when the record of what it read has to
	// (noteObservedRun).
	ran digest.Digest
	// none says that the call reads no observed directory (ReadsNoObserved).
	none bool
	// unknown says that what the call's work read is not known
	// (MarkReadsUnknown).
	unknown bool
	// readsContext says that the call's work read what a module's context
	// holds (MarkResultReadsContext).
	readsContext bool
}

func (s *observedSink) load() (record *ObservedRecord, also []ObservedReads, ran digest.Digest, unknown, readsContext bool) {
	if s == nil {
		return nil, nil, "", false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record, s.also, s.ran,
		s.unknown || s.record != nil && s.record.ReadsUnknown,
		s.readsContext || s.record != nil && s.record.ReadsContext
}

// noteObservedRun records, for the publication of its result, that call ran:
// the record the result gets names it, if it may read and took an observed
// directory. Called with no lock held.
func (c *Cache) noteObservedRun(ctx context.Context, sink *observedSink, call *ResultCall) {
	if !isObservedRun(call) {
		return
	}
	ran, took, err := c.observedRun(ctx, call)
	if err != nil {
		slog.WarnContext(ctx, "call's reads of observed directories are not known", "field", call.Field, "error", err)
		return
	}
	if len(took) > 0 {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.ran = ran
	}
}

// observedRun returns the observed directories call took and, if it took any,
// the name records know it by: a digest of the call over its inputs' held
// digests. Not the call's content-preferred digest, which is its result's where
// it has one, and so the same for two calls that read differently.
func (c *Cache) observedRun(ctx context.Context, call *ResultCall) (digest.Digest, []digest.Digest, error) {
	took, err := c.ObservedInputs(ctx, call)
	if err != nil || len(took) == 0 {
		return "", nil, err
	}
	run, err := c.CallDigestReplacing(call, func(*ResultCallRef) (digest.Digest, bool, error) {
		return "", false, nil
	})
	return run, took, err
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

// ReadsNoObserved says that the call whose resolver runs under ctx reads no
// observed directory, now or when its result is evaluated, though it takes
// results that depend on one. Outside a resolver, it does nothing.
func ReadsNoObserved(ctx context.Context) {
	if sink, _ := ctx.Value(observedSinkKey{}).(*observedSink); sink != nil {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.none = true
	}
}

func (s *observedSink) readsNone() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.none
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

// MarkReadsUnknown says that what the work of the call whose resolver runs
// under ctx read is not known (ObservedRecord.ReadsUnknown). It is kept with
// the call's result once it succeeds. Outside a resolver, it does nothing.
func MarkReadsUnknown(ctx context.Context) {
	if sink, _ := ctx.Value(observedSinkKey{}).(*observedSink); sink != nil {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.unknown = true
	}
}

// MarkResultReadsContext says that the work of the call whose resolver runs
// under ctx read what a module's context holds (ObservedRecord.ReadsContext),
// as the collector of that work says when it was marked (MarkReadsContext) or
// was handed a result whose record says it. It is kept with the call's result
// once it succeeds. Outside a resolver, it does nothing.
func MarkResultReadsContext(ctx context.Context) {
	if sink, _ := ctx.Value(observedSinkKey{}).(*observedSink); sink != nil {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.readsContext = true
	}
}

// setObserved gives res the record of its own call's run, if any.
func (c *Cache) setObserved(ctx context.Context, res *sharedResult, record *ObservedRecord) {
	if res == nil || record == nil {
		return
	}
	named := *record
	if call := res.loadResultCall(); call != nil {
		run, _, err := c.observedRun(ctx, call)
		if err != nil {
			slog.WarnContext(ctx, "run's reads are not kept as its call's", "field", call.Field, "error", err)
		}
		named.Run = run
	}
	c.lockGraphForCtx(ctx, workPublication)
	defer c.egraphMu.Unlock()
	c.setObservedLocked(res, &named, nil, nil, named.ReadsUnknown, named.ReadsContext, nil, false)
}

// setObservedLocked gives res the record, or keeps the one it has when record
// is nil, and adds also to it, with the calls of that were read by. Past
// maxObservedCalls the record starts over from the new ones: a call it no
// longer names counts as having read all it took. The reads marked ByID stay,
// as do that reads are unknown, which unknown says, and that the work read a
// module's context, which readsContext says. executed are the module calls
// that executed in this cache and were answered with res, by execution name, and made
// says that the one that made res was among them; past maxObservedCalls the
// names start over too, and a call no longer named has no evidence.
// Requires egraphMu for writing.
func (c *Cache) setObservedLocked(res *sharedResult, record *ObservedRecord, also []ObservedReads, of []digest.Digest, unknown, readsContext bool, executed []digest.Digest, made bool) {
	if (record == nil && len(also) == 0 && len(of) == 0 && !unknown && !readsContext && len(executed) == 0 && !made) || c.resultsByID[res.id] != res {
		return
	}
	var next, held ObservedRecord
	if prior := c.observedByResult[res.id]; prior != nil {
		next, held = *prior.record, *prior.record
	}
	if record != nil {
		next = *record
		also = mergeObservedReads(record.Also, also)
		of = slices.Concat(record.Of, of)
	}
	all := slices.Concat(held.Of, of)
	slices.Sort(all)
	if all = slices.Compact(all); len(all) > maxObservedCalls {
		held.Also = byIDReads(held.Also)
		slices.Sort(of)
		all = slices.Compact(of)
	}
	next.Also, next.Of = mergeObservedReads(held.Also, also), all
	next.ReadsUnknown = unknown || next.ReadsUnknown || held.ReadsUnknown
	next.ReadsContext = readsContext || next.ReadsContext || held.ReadsContext
	heldMade := held.Made
	names := slices.Concat(held.Executed, executed)
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > maxObservedCalls {
		fresh := slices.Clone(executed)
		slices.Sort(fresh)
		names, heldMade = slices.Compact(fresh), false
	}
	next.Executed, next.Made = names, made || heldMade
	entry, err := newObservedEntry(&next)
	if err != nil {
		return
	}
	c.dropObservedLocked(res)
	c.holdObservedLocked(res, entry)
	c.noteSavedEntryLocked(res.id)
}

// observedIndexed is the result a lookup finds for one distinct record under a
// key. The others that hold the same record, which the lookup doesn't find, are
// its spares: the one used last of them takes its place when it goes.
type observedIndexed struct {
	res    *sharedResult
	spares []*sharedResult
}

// holdObservedLocked keeps the entry's record and, when it has a key, indexes
// it. The index holds, under a key, one result for each distinct record, the
// one used last, and at most maxObservedRecords of them. The other results of a
// record are its spares, at most maxObservedRecords of them, the ones used
// least recently going first: they keep the record found when the result
// indexed for it goes (dropObservedLocked). A result left out of the index
// keeps its record: what its run read is still true.
func (c *Cache) holdObservedLocked(res *sharedResult, entry *observedEntry) {
	if c.observedByResult == nil {
		c.observedByResult = make(map[sharedResultID]*observedEntry)
	}
	c.holdObservedListsLocked(entry)
	entry.bytes = observedEntryBytes(entry)
	c.observedBytes += entry.bytes
	c.observedByResult[res.id] = entry
	// A walk for records goes through every result that has one.
	c.cascadeObservedBelowLocked(res)
	key := entry.record.Key
	if !entry.record.indexed() {
		return
	}
	if c.observedByKey == nil {
		c.observedByKey = make(map[digest.Digest][]observedIndexed)
	}
	indexed := c.observedByKey[key]
	slot := observedIndexed{res: res}
	same := slices.IndexFunc(indexed, func(other observedIndexed) bool {
		return c.observedByResult[other.res.id].identity == entry.identity
	})
	if same >= 0 {
		held := indexed[same]
		if observedLastUsed(held.res) > observedLastUsed(res) {
			indexed[same].spares = addObservedSpare(held.spares, res)
			return
		}
		slot.spares = addObservedSpare(held.spares, held.res)
		indexed = slices.Delete(indexed, same, same+1)
	}
	indexed = append(indexed, slot)
	if len(indexed) > maxObservedRecords {
		oldest := 0
		for i, other := range indexed {
			if observedLastUsed(other.res) < observedLastUsed(indexed[oldest].res) {
				oldest = i
			}
		}
		indexed = slices.Delete(indexed, oldest, oldest+1)
	}
	c.observedByKey[key] = indexed
}

// observedLastUsed is when res was used last.
func observedLastUsed(res *sharedResult) int64 {
	return res.loadPayloadState().lastUsedAtUnixNano
}

// addObservedSpare returns spares with res among them, the one used least
// recently left out if they are more than maxObservedRecords.
func addObservedSpare(spares []*sharedResult, res *sharedResult) []*sharedResult {
	spares = append(spares, res)
	if len(spares) <= maxObservedRecords {
		return spares
	}
	oldest := 0
	for i, other := range spares {
		if observedLastUsed(other) < observedLastUsed(spares[oldest]) {
			oldest = i
		}
	}
	return slices.Delete(spares, oldest, oldest+1)
}

// releaseObservedIndexLocked takes res out of the index of its record's key.
// When res is the one a lookup finds, its most recently used spare takes its
// place, so the record is found for as long as a result holds it. A scan of the
// results under the key does it, at most maxObservedRecords of them, each with
// at most as many spares. Requires egraphMu for writing.
func (c *Cache) releaseObservedIndexLocked(res *sharedResult, key digest.Digest) {
	indexed := c.observedByKey[key]
	for i := range indexed {
		slot := &indexed[i]
		if at := slices.Index(slot.spares, res); at >= 0 {
			slot.spares = slices.Delete(slot.spares, at, at+1)
			return
		}
		if slot.res != res {
			continue
		}
		if len(slot.spares) > 0 {
			next := 0
			for j, spare := range slot.spares {
				if cmp.Or(
					cmp.Compare(observedLastUsed(spare), observedLastUsed(slot.spares[next])),
					cmp.Compare(spare.id, slot.spares[next].id),
				) > 0 {
					next = j
				}
			}
			slot.res = slot.spares[next]
			slot.spares = slices.Delete(slot.spares, next, next+1)
		} else if len(indexed) == 1 {
			deleteCounted(c.observedByKey, key, &c.graphSlack.observedByKey)
		} else {
			c.observedByKey[key] = slices.Delete(indexed, i, i+1)
		}
		return
	}
}

// dropObservedLocked takes res's record, as when its value goes. Requires
// egraphMu for writing.
func (c *Cache) dropObservedLocked(res *sharedResult) {
	entry := c.observedByResult[res.id]
	if entry == nil {
		return
	}
	deleteCounted(c.observedByResult, res.id, &c.graphSlack.observedByResult)
	c.observedBytes -= entry.bytes
	for _, name := range entry.lists {
		if list := c.observedLists[name]; list != nil {
			if list.records--; list.records == 0 {
				deleteCounted(c.observedLists, name, &c.graphSlack.observedLists)
				c.observedBytes -= list.bytes
				if list.captured.Load() {
					c.dropObservedListLocked(name)
				}
			}
		}
	}
	key := entry.record.Key
	if !entry.record.indexed() {
		return
	}
	c.releaseObservedIndexLocked(res, key)
}

// byIDReads returns those of reads that are marked ByID.
func byIDReads(reads []ObservedReads) []ObservedReads {
	return slices.DeleteFunc(slices.Clone(reads), func(reads ObservedReads) bool { return !reads.ByID })
}

// dropObservedRunLocked takes what the run of res's value recorded, as when the
// value goes and the entry stays. What the calls that returned the entry read
// stays: they still find it, as they do the reads marked ByID and that reads are
// unknown. The run's own call is named no more, as what it read may have been
// in the run's reads alone, as of a pass taken from an earlier run. Requires
// egraphMu for writing.
func (c *Cache) dropObservedRunLocked(res *sharedResult) {
	entry := c.observedByResult[res.id]
	if entry == nil {
		return
	}
	c.dropObservedLocked(res)
	of := slices.DeleteFunc(slices.Clone(entry.record.Of), func(call digest.Digest) bool { return call == entry.record.Run })
	also := entry.record.Also
	if len(of) == 0 {
		also = byIDReads(also)
	}
	if len(of) == 0 && len(also) == 0 && !entry.record.ReadsUnknown && !entry.record.ReadsContext {
		return
	}
	if left, err := newObservedEntry(&ObservedRecord{Also: also, Of: of, ReadsUnknown: entry.record.ReadsUnknown, ReadsContext: entry.record.ReadsContext}); err == nil {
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

// eligibleObservedLocked reports whether res holds a value a lookup may take: one
// that has not expired. Requires egraphMu.
func eligibleObservedLocked(res *sharedResult, now int64) bool {
	return res.expiresAtUnix == 0 || res.expiresAtUnix > now
}

// ObservedCandidates returns the results under key, one for each distinct
// record, the most recently used first.
func (c *Cache) ObservedCandidates(ctx context.Context, key digest.Digest) []ObservedCandidate {
	now := time.Now().Unix()
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	var results []*sharedResult
	for _, slot := range c.observedByKey[key] {
		if eligibleObservedLocked(slot.res, now) {
			results = append(results, slot.res)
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
// the session lacks a resource the result requires, or while a service of the
// session runs: it may answer this run otherwise than it did the earlier one,
// or one that had none to ask.
func (c *Cache) LoadObserved(ctx context.Context, sessionID string, dag *Server, candidate ObservedCandidate) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, fmt.Errorf("load observed result %d: no session to hold it", candidate.ResultID)
	}
	if c.MarkServices(sessionID).Overlapped() {
		return nil, false, nil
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
