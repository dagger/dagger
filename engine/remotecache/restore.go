package remotecache

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/wcprof"
)

// A restore merges the files the service published of a check's set
// (protocol.Restore): the head, the check's own results and what its runs
// used before them, and the whole set. Each file is a chain of segments
// (protocol.SetFile), all downloaded at once as soon as its restore
// arrives, each checked against its digest, and its parts, segment after
// segment, are merged one at a time through the path a merge takes
// (Adapter.RestorePart). A file's
// parts are decoded and checked for their merge (Adapter.CheckRestorePart)
// ahead of it, each stage on a goroutine of its own, as far as a budget of
// their encoded bytes allows (decodeAhead, checkAhead, restoreAheadBytes), so
// that a merge waits for neither after the first. Heads merge on a lane of
// their own, part by part in turn, so a head never waits for a whole, even
// another check's that started first, nor for another head's later parts or
// its download; a head's lead (protocol.SetFileLead) merges in the turn of
// the part before it, so that its first part lands in its first turns;
// each whole merges on a lane of its own,
// so a whole never waits for another check's either. Nothing in a restore
// fails it, nor anything else: a file that can't be fetched, read or merged
// leaves the engine with what merged of it, and the reply says where it
// stopped. A part the cache refuses whole, for held rows it doesn't hold
// (RefusedError), commits nothing and doesn't stop its file: the parts after
// it still merge, and the reply names the part refused.

const (
	// restoreIdleTimeout bounds the time a file's download goes without a
	// byte, as a part's content read's is bounded (dagql's
	// partContentIdleTimeout). It is not a bound on the whole download.
	restoreIdleTimeout = 30 * time.Second

	// restoreAheadBytes bounds how far a file's parts are decoded and
	// checked ahead of its merge: the encoded bytes of the parts decoded or
	// checked and not yet taken by the merge, with the next part's, stay
	// within it, and a part larger than it goes once none waits. A checked
	// part holds 25 to 50 times its encoded bytes, so the parts waiting
	// beside a merge hold at most about 150 MB, or one larger part alone
	// (a large whole part: 3.1 MB encoded, 117 MB checked).
	// Room for a few large parts keeps a run of small parts from leaving the
	// merge waiting for the large part after it.
	restoreAheadBytes = 3 << 20
)

// errRestoreConnectionEnded stops a restore whose connection ended.
var errRestoreConnectionEnded = errors.New("the connection ended")

// restoredFiles are the files this engine process merged whole, by digest,
// across its connections: each hello lists them (protocol.Hello.Restored),
// and a restore of one merges nothing and is answered already, with where
// the file's merge answered its records landed. The service offers such a
// file again only when it never read that answer, as when the connection
// dropped first: without it, it can't hold the file's records by file.
type restoredFiles struct {
	mu   sync.Mutex
	done []digest.Digest
	// answers are each file's entries and complete parts as its merge
	// answered them (protocol.RestoredFile.Entries), kept as that answer
	// carries them on the wire: two to five bytes a record.
	answers map[digest.Digest][]byte
}

// answer returns the answer to a restore of a file this process merged
// whole: already, with the entries and complete parts its merge answered.
// It reports false for a file it didn't merge whole.
func (r *restoredFiles) answer(dgst digest.Digest) (protocol.RestoredFile, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.done, dgst) {
		return protocol.RestoredFile{}, false
	}
	answer := protocol.RestoredFile{Digest: dgst, Complete: true, Already: true}
	var noted protocol.RestoredFile
	if err := json.Unmarshal(r.answers[dgst], &noted); err == nil {
		answer.Entries, answer.PartsTable, answer.CompleteParts, answer.Adopted, answer.Others = noted.Entries, noted.PartsTable, noted.CompleteParts, noted.Adopted, noted.Others
	}
	return answer, true
}

// add records a file this process merged whole, with its merge's answer,
// and returns how many bytes it keeps of that answer.
func (r *restoredFiles) add(answer protocol.RestoredFile) int {
	kept, err := json.Marshal(protocol.RestoredFile{Entries: answer.Entries, PartsTable: answer.PartsTable, CompleteParts: answer.CompleteParts, Adopted: answer.Adopted, Others: answer.Others})
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.done, answer.Digest) {
		r.done = append(r.done, answer.Digest)
	}
	if err != nil {
		// Answered again without entries: the service covers the file by
		// placement, as it would without them.
		return 0
	}
	if r.answers == nil {
		r.answers = map[digest.Digest][]byte{}
	}
	r.answers[answer.Digest] = kept
	return len(kept)
}

func (r *restoredFiles) list() []digest.Digest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.done)
}

// RestoreReport is what a restore did with one file, for the engine's stop
// event: the file, when its restore arrived and its download began and
// ended, each part that merged, and how it ended. PeakBefore and PeakAfter
// are the engine process's peak resident memory, in bytes, before its first
// part was decoded and after its last merged, or 0 when unknown: a peak that
// grew between them is the restore's.
type RestoreReport struct {
	Check   string
	Kind    string
	Digest  digest.Digest
	Bytes   int64
	Arrived time.Time
	// FetchStarted and Fetched are zero for a file not fetched.
	FetchStarted time.Time
	Fetched      time.Time
	Parts        []RestoredPartReport
	Complete     bool
	Already      bool
	Error        string
	PeakBefore   int64
	PeakAfter    int64

	// GoneOutputs is how many of the file's outputs named a layer its table
	// lists as gone, and were left with no offer.
	GoneOutputs int

	// Decode, Precheck, Prepare and Commit are the wall time its parts took
	// to decode, to check for their merges ahead of them, to prepare the rest
	// of their merges and to commit them, in all.
	Decode, Precheck, Prepare, Commit time.Duration
	// FirstPart is when the last part of a head's first part committed, its
	// segments of the roles protocol.SetFileFirst and SetFileLead; zero for a
	// file with none, or one that stopped before.
	FirstPart time.Time
	// Ended is when the file's restore ended; zero for one answered at once.
	// Window is what the engine did from the file's arrival to its end, for
	// a file that was downloaded and ended; nil for one answered at once or
	// left when its connection ended.
	Ended  time.Time
	Window *RestoreWindow
}

// RestoredPartReport is one merged part: its records, when it committed on
// the engine's clock, and the misses it would have served: lookups that
// missed before it committed and now find an entry its merge landed on
// (Adapter.LateMisses), each counted once on a connection, by the first
// part that lands it. It is an upper bound: the lookup is redone without
// the missed session's own checks (dagql.Cache.LateRemoteMisses). WorstLate and LeastLate are the longest and the
// shortest of those misses' times from the miss to the commit: the earliest
// miss's and the latest's.
//
// LockWait is how long its commit waited for the cache's lock, and
// CommitHold how long the commit held it (dagql.MergeReply). Decode,
// Precheck, Prepare and Commit are the part's own decode, its check for its
// merge (Adapter.CheckRestorePart), the rest of its merge's preparation and the
// merge's commit, and PriorityWait how long its merge waited
// behind the merges that answer lookups before it began (Adapter.RestorePart).
// PrepareLockWait is how long the preparation waited for the cache's lock,
// and PrepareLockWaits that time by the kind of writer that let each wait in
// (dagql.MergeReply). DecodeWait is how long its merge waited for its decode
// and check, which run while the parts before it merge (decodeAhead,
// checkAhead): Decode and Precheck are their own time, most of which a merge
// doesn't wait for.
type RestoredPartReport struct {
	Records          int
	Committed        time.Time
	Late             int
	WorstLate        time.Duration
	LeastLate        time.Duration
	LockWait         time.Duration
	CommitHold       time.Duration
	Decode           time.Duration
	Precheck         time.Duration
	Prepare          time.Duration
	Commit           time.Duration
	PriorityWait     time.Duration
	PrepareLockWait  time.Duration
	PrepareLockWaits map[string]time.Duration
	DecodeWait       time.Duration
}

// restoreFile is one file of a restore: queued, being fetched, being merged,
// or done.
type restoreFile struct {
	req   *restoreRequest
	index int
	head  bool
	check string
	file  protocol.SetFile
	// set names the file's set (protocol.RestoreSet.Set), and build is what
	// the restore's files of the set record their answers as of; both are
	// zero for a set with no name.
	set   string
	build *setBuild

	// fetched closes once segments or err is set; nothing else writes them.
	fetched      chan struct{}
	segments     [][]byte
	err          error
	fetchStarted time.Time
	fetchEnded   time.Time
	timing       fetchTiming
	// windowStart is the engine's counters as the file arrived, read beside
	// its download (RestoreReport.Window); set before fetched closes.
	windowStart restoreReading
	// decoded delivers its parts decoded and checked, in order, from its
	// checker (checkAhead), once it is opened; taken tells its decoder
	// (decodeAhead) of each part its merge takes from decoded; stopDecode,
	// closed when the file ends, stops its decoder and its checker.
	decoded    chan decodedPart
	taken      chan struct{}
	stopDecode chan struct{}
	// landed ends the cache's mark of a whole landing (Adapter.Landing),
	// from its arrival to its end; nil for a head.
	landed func()

	// started is set, under the restorer's lock, once a lane of its own
	// takes a whole.
	started bool

	// The rest is its lane's alone. unretained are each part's roots to
	// merge with no retention edge, and releases the holds each committed
	// part's merge took on what it landed, kept until the file ends.
	// entries are the entries the file's records landed on, in the file's
	// order (protocol.RestoredFile.Entries), and placed the place of each
	// record already among them, by Cloud number.
	// lead is, for each part, whether it is of the file's lead
	// (protocol.SetFileLead), which merges in the turn of the part before
	// it; firstParts counts the file's first parts that are its first part,
	// those of its leading segments of the roles SetFileFirst and SetFileLead;
	// and turns counts the head lane's turns the file has had.
	opened     bool
	parts      [][]byte
	unretained [][]dagql.TransferOrdinal
	lead       []bool
	firstParts int
	turns      int
	next       int
	result     protocol.RestoredFile
	report     RestoreReport
	releases   []func(context.Context) error
	entries    protocol.EntryNumbers
	complete   [][]dagql.PersistedPartAddress
	// replacements are, by place, the replacement count of each entry of
	// entries, with which a held row of a later part names it (heldAs).
	replacements []uint64
	placed       map[uint64]int
	// other are, by place, the records whose entry may not hold their value
	// (dagql.MergedValue.Other).
	other map[int]protocol.OtherValue
	// fetch are each part's parts to fetch ahead once it commits.
	fetch [][]protocol.SetFileFetch
	// kept is how many bytes of its answer the process keeps, for a later
	// connection's restore of it (restoredFiles).
	kept int
	// refused counts the parts the cache refused whole, which the file went
	// on past, and firstRefusal is the first, with its part's number.
	refused      int
	firstRefusal error
}

// setBuild is the build that a restore's files of one set record their answers
// as of (Adapter.RecordAnswers): that of the first of them to be opened. So a
// set's head and whole count as one build, in which the first answer stands.
type setBuild struct {
	once  sync.Once
	built time.Time
}

// restoreRequest is one Restore, answered once its files are done. left
// counts the files not done, under the restorer's lock.
type restoreRequest struct {
	env   protocol.Envelope
	files []*restoreFile
	left  int
}

// restorer is a connection's restores: its files waiting or in progress,
// heads and wholes.
type restorer struct {
	s *session

	mu sync.Mutex
	// heads and wholes are the heads and the wholes not done, each in
	// arrival order: the head lane's queue, and the wholes that have a lane
	// of their own (started) or wait for one.
	heads, wholes []*restoreFile
	// abandoned is set once the connection's end has abandoned the files
	// left (abandon): a restore that arrives after is queued no more.
	abandoned bool
	// pending counts the files queued and not yet ended, by finish or by
	// abandon, under mu. The restorer is idle when none is.
	pending int
	// headFetched holds a signal when a head's download ended, and
	// wholeQueued when a whole was queued.
	headFetched, wholeQueued chan struct{}
}

func newRestorer(s *session) *restorer {
	return &restorer{s: s, headFetched: make(chan struct{}, 1), wholeQueued: make(chan struct{}, 1)}
}

// handleRestore queues a restore's files, and starts fetching each at once.
// A file this engine process merged whole is answered at once.
func (r *restorer) handleRestore(env protocol.Envelope) {
	var restore protocol.Restore
	if err := env.Decode(&restore); err != nil {
		r.s.go_(func() { r.s.replyError(env, err) })
		return
	}
	arrived := time.Now()
	req := &restoreRequest{env: env}
	var queue []*restoreFile
	builds := map[string]*setBuild{}
	add := func(set protocol.RestoreSet, file *protocol.SetFile, head bool) {
		if file == nil {
			return
		}
		f := &restoreFile{req: req, index: len(req.files), head: head, check: set.Check, file: *file, fetched: make(chan struct{})}
		f.result = protocol.RestoredFile{Digest: file.Digest}
		f.report = RestoreReport{Check: set.Check, Kind: fileKind(head), Digest: file.Digest, Bytes: file.Size, Arrived: arrived}
		if set.Set != "" {
			if builds[set.Set] == nil {
				builds[set.Set] = &setBuild{}
			}
			f.set, f.build = set.Set, builds[set.Set]
		}
		req.files = append(req.files, f)
		if answer, ok := r.s.cfg.restored.answer(file.Digest); ok {
			f.result = answer
			f.report.Complete, f.report.Already = true, true
			r.s.adapter.Restored(f.report)
			return
		}
		queue = append(queue, f)
	}
	if len(restore.Claims) > 0 {
		r.s.adapter.PreferSets(restore.Claims)
	}
	for _, set := range restore.Sets {
		add(set, set.Head, true)
	}
	for _, set := range restore.Sets {
		add(set, set.Whole, false)
	}
	req.left = len(queue)
	if req.left == 0 {
		r.s.go_(func() { r.reply(req) })
		return
	}
	r.mu.Lock()
	if r.abandoned {
		// The connection ended as the restore arrived: nothing would merge
		// its files or answer it.
		r.mu.Unlock()
		return
	}
	r.pending += len(queue)
	for _, f := range queue {
		if f.head {
			r.heads = append(r.heads, f)
		} else {
			f.landed = r.s.adapter.Landing()
			r.wholes = append(r.wholes, f)
		}
	}
	r.mu.Unlock()
	for _, f := range queue {
		r.s.go_(func() { r.fetch(f) })
		if !f.head {
			signal(r.wholeQueued)
		}
	}
}

func fileKind(head bool) string {
	if head {
		return "head"
	}
	return "whole"
}

// source names the file, for the log of a record of it whose payload fails
// at its first use: its check, its kind and its digest.
func (f *restoreFile) source() string {
	return f.check + " " + fileKind(f.head) + " " + f.file.Digest.String()
}

// run merges the queued files until the connection ends: heads on a lane of
// their own, so a head never waits for a whole, and each whole on a lane of
// its own, so a whole never waits for another check's.
func (r *restorer) run() {
	var lanes sync.WaitGroup
	lanes.Go(r.headLane)
	r.wholeLanes(&lanes)
	lanes.Wait()
	r.abandon()
}

// headLane merges the heads' parts until the connection ends, a turn at a
// time: the next part of the downloaded head that has had the fewest turns
// (nextHead), with the lead's parts after it, if they come next. A head's parts carry what its check's run asks for first in
// its first part, so heads downloaded by the time the lane turns to them,
// as an engine's first claims' heads mostly are, each land their first part
// before any lands its second; and a head still downloading holds up no
// other.
func (r *restorer) headLane() {
	ctx, unlabel := wcprof.WithCPUKind(r.s.ctx, wcprof.CPUKindMerge)
	defer unlabel()
	for ctx.Err() == nil {
		f := r.nextHead()
		if f == nil {
			select {
			case <-r.headFetched:
				continue
			case <-ctx.Done():
				return
			}
		}
		r.merge(ctx, f, false)
	}
}

// nextHead returns, of the heads not done whose download has ended, the one
// that has had the fewest turns, the earliest to arrive among those; nil
// when no such head is left. Only the head lane merges a head's parts, so
// its count of turns is the lane's own.
func (r *restorer) nextHead() *restoreFile {
	r.mu.Lock()
	defer r.mu.Unlock()
	var head *restoreFile
	for _, f := range r.heads {
		select {
		case <-f.fetched:
		default:
			continue
		}
		if head == nil || f.turns < head.turns {
			head = f
		}
	}
	return head
}

// signal leaves a signal in ch, whose buffer holds one, unless one waits.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// wholeLanes starts a lane for each whole as it is queued, until the
// connection ends, each lane on lanes.
func (r *restorer) wholeLanes(lanes *sync.WaitGroup) {
	for {
		r.mu.Lock()
		var start []*restoreFile
		for _, f := range r.wholes {
			if !f.started {
				f.started = true
				start = append(start, f)
			}
		}
		r.mu.Unlock()
		for _, f := range start {
			lanes.Go(func() {
				ctx, unlabel := wcprof.WithCPUKind(r.s.ctx, wcprof.CPUKindMerge)
				defer unlabel()
				r.merge(ctx, f, true)
			})
		}
		select {
		case <-r.wholeQueued:
		case <-r.s.ctx.Done():
			return
		}
	}
}

// merge merges a file's parts once it is downloaded, one at a time: all of
// them, or a head lane's turn of them, its next part and the lead's parts
// that come after it; until it is done or the connection ends.
func (r *restorer) merge(ctx context.Context, f *restoreFile, all bool) {
	select {
	case <-f.fetched:
	case <-ctx.Done():
		return
	}
	for ctx.Err() == nil {
		if r.step(ctx, f) {
			return
		}
		if !all && !f.lead[f.next] {
			f.turns++
			return
		}
	}
}

// step opens a fetched file, or merges its next part, and finishes it once
// it has no part left or something stopped it. It reports whether the file
// is done.
func (r *restorer) step(ctx context.Context, f *restoreFile) bool {
	if !f.opened {
		if err := r.open(f); err != nil {
			r.finish(f, err)
			return true
		}
		if len(f.parts) == 0 {
			r.finish(f, nil)
			return true
		}
	}
	if err := r.mergePart(ctx, f); err != nil {
		r.finish(f, f.stoppedBy(err))
		return true
	}
	if f.next == len(f.parts) {
		r.finish(f, f.refusal())
		return true
	}
	return false
}

// open reads each of a fetched file's segments' header and splits its
// parts, the file's parts in the chain's order, and refuses a file with a
// segment of another pool before decoding any part.
func (r *restorer) open(f *restoreFile) error {
	f.opened = true
	f.report.FetchStarted, f.report.Fetched = f.fetchStarted, f.fetchEnded
	if f.err != nil {
		return f.err
	}
	var parts [][]byte
	// A file built again starts with the segments of the builds before it.
	var built time.Time
	for i, segment := range f.segments {
		header, segmentParts, err := protocol.ReadSetFile(segment)
		if err != nil {
			return err
		}
		if header.Pool != dagql.Pool() {
			return fmt.Errorf("set file of cache pool %q, this engine's is %q", header.Pool, dagql.Pool())
		}
		if header.Built.After(built) {
			built = header.Built
		}
		role := f.file.Segments[i].Role
		if (role == protocol.SetFileFirst || role == protocol.SetFileLead) && f.firstParts == len(parts) {
			f.firstParts = len(parts) + len(segmentParts)
		}
		parts = append(parts, segmentParts...)
		for _, part := range header.Parts {
			f.unretained = append(f.unretained, part.Unretained)
			f.fetch = append(f.fetch, part.Fetch)
			f.lead = append(f.lead, role == protocol.SetFileLead)
		}
	}
	f.parts = parts
	if f.build != nil {
		f.build.once.Do(func() { f.build.built = built })
	}
	f.report.PeakBefore = r.s.cfg.peakRSS()
	if len(parts) > 0 {
		f.decoded, f.taken, f.stopDecode = make(chan decodedPart, len(parts)), make(chan struct{}, len(parts)), make(chan struct{})
		decode, check, table, budget, taken, checked, stop := r.s.cfg.decode, r.s.adapter.CheckRestorePart, f.file.Table, r.s.cfg.aheadBytes, f.taken, f.decoded, f.stopDecode
		gone := newGoneSet(table.Gone)
		decodeNext := func(data []byte) decodedPart {
			began := time.Now()
			bundle, err := decode(data)
			next := decodedPart{bundle: bundle, took: time.Since(began), err: err}
			if err == nil {
				fillAddresses(&next.bundle, table)
				next.gone = leaveGoneUnoffered(&next.bundle, gone)
			}
			return next
		}
		checkNext := func(next *decodedPart) {
			began := time.Now()
			next.checked, next.err = check(next.bundle)
			next.check = time.Since(began)
		}
		decoded := make(chan decodedPart, len(parts))
		r.s.go_(func() {
			ctx, unlabel := wcprof.WithCPUKind(r.s.ctx, wcprof.CPUKindMerge)
			defer unlabel()
			decodeAhead(ctx, decodeNext, parts, budget, taken, decoded, stop)
		})
		r.s.go_(func() {
			ctx, unlabel := wcprof.WithCPUKind(r.s.ctx, wcprof.CPUKindMerge)
			defer unlabel()
			checkAhead(ctx, checkNext, len(parts), decoded, checked, stop)
		})
	}
	return nil
}

// decodedPart is a part as its decoder and its checker deliver it: decoded,
// its download addresses filled in from the file's table, and checked for
// its merge, with the time its decode and its check took; or the error that
// stopped it.
type decodedPart struct {
	bundle  dagql.ValueBundle
	checked *dagql.CheckedValues
	took    time.Duration
	check   time.Duration
	err     error
	// gone is how many of the part's outputs were left with no offer
	// (leaveGoneUnoffered).
	gone int
}

// decodeAhead decodes a file's parts in order with decode and delivers each
// on out, which checkAhead receives from. It decodes a part only while the
// encoded bytes of the parts it decoded that the merge hasn't taken, which
// taken tells it of one by one, with the part's own, are within budget, or
// none waits. Each part's bytes are dropped once it is decoded. It stops
// after the first part that fails to decode, once stop closes, or once ctx
// ends.
func decodeAhead(ctx context.Context, decode func([]byte) decodedPart, parts [][]byte, budget int, taken <-chan struct{}, out chan<- decodedPart, stop <-chan struct{}) {
	sizes := make([]int, len(parts))
	oldest, waiting := 0, 0
	for i := range parts {
		sizes[i] = len(parts[i])
		for waiting > 0 && waiting+sizes[i] > budget {
			select {
			case <-taken:
				waiting -= sizes[oldest]
				oldest++
			case <-stop:
				return
			case <-ctx.Done():
				return
			}
		}
		next := decode(parts[i])
		parts[i] = nil
		waiting += sizes[i]
		select {
		case out <- next:
		case <-stop:
			return
		case <-ctx.Done():
			return
		}
		if next.err != nil {
			return
		}
	}
}

// checkAhead checks the n parts decodeAhead delivers on in, in order, with
// check, and delivers each on out, which its merge receives from, while the
// parts before it merge: how far it runs ahead is decodeAhead's budget. A
// part whose decode failed passes on as it came. It stops after the first
// part that fails, once stop closes, or once ctx ends.
func checkAhead(ctx context.Context, check func(*decodedPart), n int, in <-chan decodedPart, out chan<- decodedPart, stop <-chan struct{}) {
	for range n {
		var next decodedPart
		select {
		case next = <-in:
		case <-stop:
			return
		case <-ctx.Done():
			return
		}
		if next.err == nil {
			check(&next)
		}
		select {
		case out <- next:
		case <-stop:
			return
		case <-ctx.Done():
			return
		}
		if next.err != nil {
			return
		}
	}
}

// mergePart takes the file's next part from its checker, decoded and
// checked, merges it, and counts the misses it would have served. A part the
// cache refuses whole (RefusedError) committed nothing: it is skipped, and
// the file goes on with the part after it. Any other error stops the file.
func (r *restorer) mergePart(ctx context.Context, f *restoreFile) error {
	began := time.Now()
	var next decodedPart
	select {
	case next = <-f.decoded:
	case <-ctx.Done():
		return errRestoreConnectionEnded
	}
	f.taken <- struct{}{}
	decodeWait := time.Since(began)
	bundle, decoded, err := next.bundle, next.took, next.err
	f.report.Decode += decoded
	f.report.GoneOutputs += next.gone
	f.report.Precheck += next.check
	if err != nil {
		return fmt.Errorf("part %d: %w", f.next, err)
	}
	records := len(bundle.Rows)
	next.checked.NameHeldRows(f.heldAs)
	if f.build != nil {
		r.s.adapter.RecordAnswers(next.checked, f.set, f.build.built)
	}
	reply, priorityWait, err := r.s.adapter.RestorePart(ctx, bundle, next.checked, f.unretained[f.next], r.s.known, f.source())
	f.report.Prepare += reply.Prepare
	f.report.Commit += reply.Commit
	// A merge that failed after it committed had entries take runs all
	// the same.
	f.result.Adopted = append(f.result.Adopted, reply.Adopted...)
	if reply.Release != nil {
		f.releases = append(f.releases, reply.Release)
	}
	var refused *RefusedError
	if errors.As(err, &refused) {
		f.refuse(err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("part %d: %w", f.next, err)
	}
	f.noteEntries(bundle, reply)
	r.planFetches(ctx, f.fetch[f.next], reply)
	committed := time.Unix(0, reply.EngineTimeUnixNano)
	f.next++
	if f.next == f.firstParts {
		f.result.FirstPart = reply.EngineTimeUnixNano
		f.report.FirstPart = committed
	}
	f.result.Parts++
	f.result.Records += records
	addRows(&f.result.Rows, reply.Rows)
	if f.result.FirstCommit == 0 {
		f.result.FirstCommit = reply.EngineTimeUnixNano
	}
	part := RestoredPartReport{
		Records:          records,
		Committed:        committed,
		LockWait:         reply.LockWait,
		CommitHold:       reply.CommitHold,
		Decode:           decoded,
		Precheck:         next.check,
		Prepare:          reply.Prepare,
		Commit:           reply.Commit,
		PriorityWait:     priorityWait,
		PrepareLockWait:  reply.PrepareLockWait,
		PrepareLockWaits: reply.PrepareLockWaits,
		DecodeWait:       decodeWait,
	}
	r.lateMisses(reply, &part)
	f.report.Parts = append(f.report.Parts, part)
	return nil
}

// refuse skips the file's next part, which the cache refused whole.
func (f *restoreFile) refuse(err error) {
	f.refused++
	if f.firstRefusal == nil {
		f.firstRefusal = fmt.Errorf("part %d: %w", f.next, err)
	}
	f.next++
}

// refusal is why a file that merged every part it could isn't complete: the
// first part refused, and how many more were. It is nil when none was.
func (f *restoreFile) refusal() error {
	switch f.refused {
	case 0:
		return nil
	case 1:
		return f.firstRefusal
	}
	return fmt.Errorf("%w; and %d more parts refused", f.firstRefusal, f.refused-1)
}

// stoppedBy is the error that ends a file at err, naming the parts refused
// before it, if any.
func (f *restoreFile) stoppedBy(err error) error {
	if f.refused == 0 {
		return err
	}
	return fmt.Errorf("%w (after %w)", err, f.refusal())
}

// planFetches plans, for a committed part, the fetches ahead its header
// names, on the entries its records landed on.
func (r *restorer) planFetches(ctx context.Context, fetches []protocol.SetFileFetch, reply dagql.MergeReply) {
	if len(fetches) == 0 {
		return
	}
	numbers := make(map[dagql.TransferOrdinal]uint64, len(reply.Values))
	for _, value := range reply.Values {
		numbers[value.Ordinal] = value.Number
	}
	for _, fetch := range fetches {
		if number, ok := numbers[fetch.Ordinal]; ok {
			r.s.adapter.PlanPartFetch(ctx, number, fetch.Part)
		}
	}
}

// noteEntries records, for a committed part, the entry each record it
// carries in full landed on, in the place of the record's first appearance
// in the file, and 0 for one its merge landed nowhere, with the parts that
// entry had complete as the merge left it. A record carried again takes
// what its later copy landed as, unless that landed nowhere.
func (f *restoreFile) noteEntries(part dagql.ValueBundle, reply dagql.MergeReply) {
	if f.placed == nil {
		f.placed = map[uint64]int{}
	}
	landed := make(map[dagql.TransferOrdinal]dagql.MergedValue, len(reply.Values))
	for _, value := range reply.Values {
		landed[value.Ordinal] = value
	}
	for _, value := range part.Rows {
		if value.Held != nil {
			continue
		}
		merged := landed[value.Ordinal]
		if i, ok := f.placed[value.Number]; ok {
			// Carried again, as a later segment carries a record that
			// changed: its place stays, and what its later copy landed as
			// stands for it.
			if merged.Number != 0 {
				f.entries[i], f.complete[i], f.replacements[i] = merged.Number, merged.Parts, merged.Replacements
				f.noteOther(i, merged)
			}
			continue
		}
		f.placed[value.Number] = len(f.entries)
		f.entries = append(f.entries, merged.Number)
		f.complete = append(f.complete, merged.Parts)
		f.replacements = append(f.replacements, merged.Replacements)
		f.noteOther(len(f.entries)-1, merged)
	}
}

// noteOther records what the record at place i landed on, where that may not
// hold the record's value.
func (f *restoreFile) noteOther(i int, merged dagql.MergedValue) {
	if !merged.Other || merged.Number == 0 {
		delete(f.other, i)
		return
	}
	if f.other == nil {
		f.other = map[int]protocol.OtherValue{}
	}
	name := merged.Name.EntryName
	name.Value = merged.V
	f.other[i] = protocol.OtherValue{Number: merged.Number, Replacements: merged.Replacements, EntryName: name}
}

// others are what noteOther recorded, in the order of their places.
func (f *restoreFile) others() []protocol.OtherValue {
	var others []protocol.OtherValue
	for _, i := range slices.Sorted(maps.Keys(f.other)) {
		others = append(others, f.other[i])
	}
	return others
}

// heldAs is the entry that the record of the Cloud's entry sender landed on,
// as an earlier part of the file carried it, if one did.
func (f *restoreFile) heldAs(sender uint64) (dagql.PlacedRow, bool) {
	i, ok := f.placed[sender]
	if !ok || f.entries[i] == 0 {
		return dagql.PlacedRow{}, false
	}
	_, other := f.other[i]
	return dagql.PlacedRow{Number: f.entries[i], Replacements: f.replacements[i], Other: other}, true
}

// decodePart decodes one part of a set file with a decoder of its own,
// closed once the part is decoded: a decoder kept from one part to the next
// keeps the last part's decompressed bytes, hundreds of megabytes for a
// large whole set.
func decodePart(part []byte) (dagql.ValueBundle, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return dagql.ValueBundle{}, err
	}
	defer dec.Close()
	return protocol.DecodeSetFilePart[dagql.PersistedRecord](dec, part)
}

// lateMisses counts, for a committed part, the misses before its commit
// that a lookup now finds on an entry its merge landed on, and that no
// earlier part found (Adapter.LateMisses).
func (r *restorer) lateMisses(reply dagql.MergeReply, part *RestoredPartReport) {
	entries := make(map[uint64]struct{}, len(reply.Values))
	for _, value := range reply.Values {
		entries[value.Number] = struct{}{}
	}
	for _, miss := range r.s.adapter.LateMisses(part.Committed, entries) {
		late := part.Committed.Sub(miss.At)
		if part.Late == 0 {
			part.WorstLate, part.LeastLate = late, late
		}
		part.WorstLate, part.LeastLate = max(part.WorstLate, late), min(part.LeastLate, late)
		part.Late++
	}
}

// finish ends a file's restore, with the error that stopped it if any, and
// answers its restore once its last file is done.
func (r *restorer) finish(f *restoreFile, err error) {
	ended := time.Now()
	f.endDecode()
	if f.landed != nil {
		f.landed()
	}
	// The window's end is read beside the restore, from its end on, before
	// the file's cleanup can wait for the cache's lock; the file is reported
	// once both its report and its window are ready.
	reported := make(chan RestoreReport, 1)
	start := f.windowStart
	r.s.go_(func() {
		end := readRestoreWindow(ended, r.s.adapter.CacheWork)
		report := <-reported
		report.Window = end.since(start)
		r.s.adapter.Restored(report)
	})
	r.mu.Lock()
	r.heads = slices.DeleteFunc(r.heads, func(g *restoreFile) bool { return g == f })
	r.wholes = slices.DeleteFunc(r.wholes, func(g *restoreFile) bool { return g == f })
	r.mu.Unlock()
	if err == nil && f.next == len(f.parts) {
		f.result.Complete = true
		f.result.Entries, f.result.Others = f.entries, f.others()
		f.result.PartsTable, f.result.CompleteParts = protocol.PackCompleteParts(f.complete)
		f.kept = r.s.cfg.restored.add(f.result)
	}
	if err != nil {
		f.result.Error = err.Error()
	}
	if f.opened && f.report.PeakBefore != 0 {
		f.report.PeakAfter = r.s.cfg.peakRSS()
	}
	f.report.Complete, f.report.Error = f.result.Complete, f.result.Error
	f.segments, f.parts, f.placed, f.complete, f.replacements = nil, nil, nil, nil, nil
	r.release(f)
	f.report.Ended = ended
	reported <- f.report
	level := "info"
	if err != nil {
		level = "warn"
	}
	r.logFile(f, level)
	r.mu.Lock()
	f.req.left--
	last := f.req.left == 0
	r.mu.Unlock()
	if last {
		r.reply(f.req)
	}
	r.filesEnded(1)
}

// filesEnded counts n files, ended by finish or by abandon, out of the files
// pending, and tells the adapter when the last one has ended: the engine can
// then give back the memory the restores held. A restore with no file queued,
// since each was merged whole already, started nothing that ends. The
// adapter's RestoresIdle returns at once, so no lane waits for it.
func (r *restorer) filesEnded(n int) {
	r.mu.Lock()
	r.pending -= n
	idle := n > 0 && r.pending == 0
	r.mu.Unlock()
	if idle {
		r.s.adapter.RestoresIdle()
	}
}

// release releases the holds a file's parts took on what they landed, once
// the file is done: what its roots retain stays, and the rest, such as the
// closure of a root no part of it landed, goes as unowned values do.
func (r *restorer) release(f *restoreFile) {
	for _, release := range f.releases {
		if err := release(context.WithoutCancel(r.s.ctx)); err != nil {
			r.s.cfg.Logger.Warn("remote cache restore: releasing a part's hold failed", "digest", f.file.Digest.String(), "error", err)
		}
	}
	f.releases = nil
}

// abandon ends the files left when the connection ends: what merged of
// them stays, and no reply goes.
func (r *restorer) abandon() {
	r.mu.Lock()
	left := slices.Concat(r.heads, r.wholes)
	r.heads, r.wholes = nil, nil
	r.abandoned = true
	r.mu.Unlock()
	for _, f := range left {
		f.endDecode()
		if f.landed != nil {
			f.landed()
		}
		f.result.Error = f.stoppedBy(errRestoreConnectionEnded).Error()
		f.report.Error = f.result.Error
		// A download still running is the session's, and is dropped with it.
		select {
		case <-f.fetched:
			f.report.FetchStarted, f.report.Fetched = f.fetchStarted, f.fetchEnded
		default:
		}
		f.parts = nil
		r.release(f)
		f.report.Ended = time.Now()
		r.s.adapter.Restored(f.report)
		r.logFile(f, "warn")
	}
	r.filesEnded(len(left))
}

// endDecode stops the file's decoder and checker, if it has them, once the
// file ends, and lets go of the parts they left waiting for its merge.
// Only the file's lane, or the restorer's end once the lanes have ended,
// calls it.
func (f *restoreFile) endDecode() {
	if f.stopDecode != nil {
		close(f.stopDecode)
		f.stopDecode = nil
	}
	f.decoded, f.taken = nil, nil
}

func (r *restorer) logFile(f *restoreFile, level string) {
	args := []any{
		"check", f.check,
		"kind", f.report.Kind,
		"digest", f.file.Digest.String(),
		"bytes", f.file.Size,
		"parts", f.result.Parts,
		"records", f.result.Records,
		"kept", f.result.Rows.Kept,
		"created", f.result.Rows.Created,
		"complete", f.result.Complete,
	}
	if f.refused > 0 {
		args = append(args, "refused", f.refused)
	}
	if f.report.GoneOutputs > 0 {
		args = append(args, "gone_outputs", f.report.GoneOutputs)
	}
	if !f.report.Fetched.IsZero() {
		args = append(args, "fetch", f.report.Fetched.Sub(f.report.FetchStarted))
		if t := f.timing; t.connected {
			args = append(args, "fetch_conn", t.conn, "fetch_new_conn", t.newConn)
		}
		if t := f.timing; t.firstByte {
			args = append(args, "fetch_ttfb", t.ttfb)
		}
	}
	if f.result.FirstCommit != 0 {
		args = append(args, "first_commit", time.Unix(0, f.result.FirstCommit).Sub(f.report.Arrived))
	}
	if !f.report.FirstPart.IsZero() {
		args = append(args, "first_part", f.report.FirstPart.Sub(f.report.Arrived))
	}
	late := 0
	for _, part := range f.report.Parts {
		late += part.Late
	}
	args = append(args, "late_misses", late)
	if f.kept > 0 {
		args = append(args, "kept_answer_bytes", f.kept)
	}
	if f.result.Error != "" {
		args = append(args, "error", f.result.Error)
	}
	if level == "warn" {
		r.s.cfg.Logger.Warn("remote cache restore", args...)
		return
	}
	r.s.cfg.Logger.Info("remote cache restore", args...)
}

// reply answers a restore with its files, as the restore named them, heads
// first, unless the connection has ended.
func (r *restorer) reply(req *restoreRequest) {
	if r.s.ctx.Err() != nil {
		return
	}
	files := make([]protocol.RestoredFile, len(req.files))
	for i, f := range req.files {
		files[i] = f.result
	}
	_, generation := r.s.adapter.CacheIdentity()
	_ = r.s.reply(req.env, protocol.TypeRestored, protocol.Restored{Generation: generation, EngineTime: time.Now().UnixNano(), Files: files})
}

// fetch downloads a file whole, and checks its size and digest. Beside the
// download, it reads the engine's counters at the file's arrival, for its
// window (RestoreReport.Window).
func (r *restorer) fetch(f *restoreFile) {
	arrived := time.Now()
	read := make(chan restoreReading, 1)
	r.s.go_(func() { read <- readRestoreWindow(arrived, r.s.adapter.CacheWork) })
	f.fetchStarted = time.Now()
	f.segments, f.timing, f.err = fetchSegments(r.s.ctx, r.s.cfg.getFile, f.file)
	f.fetchEnded = time.Now()
	f.windowStart = <-read
	close(f.fetched)
	if f.head {
		signal(r.headFetched)
	}
}

// fetchSegments downloads a file's segments with get, all at once, and
// returns their bytes in the chain's order, with the first segment's
// timing. It refuses a file whose digest isn't its segments' chain, and
// fails with the first segment that fails.
func fetchSegments(ctx context.Context, get func(context.Context, protocol.SetFileSegment) ([]byte, fetchTiming, error), file protocol.SetFile) ([][]byte, fetchTiming, error) {
	digests := make([]digest.Digest, len(file.Segments))
	for i, segment := range file.Segments {
		digests[i] = segment.Digest
	}
	if len(digests) == 0 || protocol.SetFileChain(digests...) != file.Digest {
		return nil, fetchTiming{}, errors.New("fetch: the file's digest isn't its segments' chain")
	}
	segments := make([][]byte, len(file.Segments))
	timings := make([]fetchTiming, len(file.Segments))
	errs := make([]error, len(file.Segments))
	var fetching sync.WaitGroup
	for i, segment := range file.Segments {
		fetching.Go(func() { segments[i], timings[i], errs[i] = get(ctx, segment) })
	}
	fetching.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, timings[0], err
		}
	}
	return segments, timings[0], nil
}

// getSetFile downloads a set file's segment, failing when the store goes
// idle longer than idle, when it isn't file.Size bytes, or when its bytes
// aren't the ones file.Digest names. Its errors never include the address,
// which carries a signature.
func getSetFile(client *http.Client, idle time.Duration) func(context.Context, protocol.SetFileSegment) ([]byte, fetchTiming, error) {
	return func(ctx context.Context, file protocol.SetFileSegment) ([]byte, fetchTiming, error) {
		// The transport may call the trace from its own goroutines.
		var mu sync.Mutex
		var traced fetchTiming
		timing := func() fetchTiming {
			mu.Lock()
			defer mu.Unlock()
			return traced
		}
		if err := file.Digest.Validate(); err != nil {
			return nil, timing(), fmt.Errorf("fetch: %w", err)
		}
		if file.Size < 0 {
			return nil, timing(), fmt.Errorf("fetch: a size of %d bytes", file.Size)
		}
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		stalled := time.AfterFunc(idle, func() { cancel(errFetchStalled) })
		defer stalled.Stop()
		began := time.Now()
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				mu.Lock()
				defer mu.Unlock()
				traced.conn, traced.newConn, traced.connected = time.Since(began), !info.Reused, true
			},
			GotFirstResponseByte: func() {
				mu.Lock()
				defer mu.Unlock()
				traced.ttfb, traced.firstByte = time.Since(began), true
			},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.Address.URL, nil)
		if err != nil {
			return nil, timing(), errors.New("fetch: invalid address")
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, timing(), fetchError(ctx, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, timing(), fmt.Errorf("fetch: %s", resp.Status)
		}
		buf := bytes.NewBuffer(make([]byte, 0, file.Size))
		verifier := file.Digest.Verifier()
		body := &idleBody{Reader: io.LimitReader(resp.Body, file.Size+1), timer: stalled, idle: idle}
		if _, err := io.Copy(io.MultiWriter(buf, verifier), body); err != nil {
			return nil, timing(), fetchError(ctx, err)
		}
		if int64(buf.Len()) != file.Size {
			return nil, timing(), fmt.Errorf("fetch: %d bytes, the restore says %d", buf.Len(), file.Size)
		}
		if !verifier.Verified() {
			return nil, timing(), errors.New("fetch: the bytes don't match the segment's digest")
		}
		return buf.Bytes(), timing(), nil
	}
}

// fetchTiming is how a file's download began, for its restore's line: its
// GET's wait for a connection and whether that connection was new, once it
// had one (connected), and its time to the response's first byte, once that
// came (firstByte), each from the GET's start.
type fetchTiming struct {
	conn, ttfb           time.Duration
	newConn              bool
	connected, firstByte bool
}

// errFetchStalled is the error of a download the store stopped sending.
var errFetchStalled = errors.New("the blob store stopped sending the file")

func fetchError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); errors.Is(cause, errFetchStalled) {
		return fmt.Errorf("fetch: %w", cause)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return fmt.Errorf("fetch: %w", err)
}

// fillAddresses gives a part's outputs the download addresses of their
// layers from the file's table, where the part names them by place
// (protocol.ShareChainLayers): a layer its chain stores in a pack, as its chain
// or its listed layer says, gets the pack's address on that chain, since
// another chain may store the same layer alone, and any other layer its
// blob's address in the bundle's. An address the table lacks is left out,
// for a read to renew.
func fillAddresses(bundle *dagql.ValueBundle, table protocol.AddressTable) {
	for i := range bundle.Outputs {
		out := &bundle.Outputs[i]
		if out.Chain == nil {
			continue
		}
		blobs := make([]digest.Digest, 0, len(out.Chain.Layers)+len(out.Layers))
		packs := maps.Clone(out.Chain.Packs)
		for _, layer := range out.Chain.Layers {
			blobs = append(blobs, layer.Descriptor.Digest)
		}
		for _, place := range out.Layers {
			if place >= 0 && place < len(bundle.Layers) {
				listed := bundle.Layers[place]
				blob := listed.Layer.Descriptor.Digest
				blobs = append(blobs, blob)
				if listed.Pack != "" {
					if packs == nil {
						packs = map[digest.Digest]digest.Digest{}
					}
					packs[blob] = listed.Pack
				}
			}
		}
		for _, blob := range blobs {
			if pack, ok := packs[blob]; ok {
				if address, ok := table.Packs[pack]; ok {
					if out.Chain.Addresses == nil {
						out.Chain.Addresses = map[digest.Digest]dagql.BlobAddress{}
					}
					out.Chain.Addresses[blob] = address
				}
				continue
			}
			if address, ok := table.Blobs[blob]; ok {
				if bundle.Addresses == nil {
					bundle.Addresses = map[digest.Digest]dagql.BlobAddress{}
				}
				bundle.Addresses[blob] = address
			}
		}
	}
}

// goneSet is a table's gone objects, for lookup.
type goneSet struct {
	blobs, packs map[digest.Digest]struct{}
}

func newGoneSet(gone protocol.GoneObjects) goneSet {
	var set goneSet
	if len(gone.Blobs) > 0 {
		set.blobs = make(map[digest.Digest]struct{}, len(gone.Blobs))
		for _, blob := range gone.Blobs {
			set.blobs[blob] = struct{}{}
		}
	}
	if len(gone.Packs) > 0 {
		set.packs = make(map[digest.Digest]struct{}, len(gone.Packs))
		for _, pack := range gone.Packs {
			set.packs[pack] = struct{}{}
		}
	}
	return set
}

func (g goneSet) empty() bool {
	return len(g.blobs) == 0 && len(g.packs) == 0
}

// names reports whether a layer of the chain is gone: its blob, when the
// chain stores the layer alone, or its pack, when the chain stores it in one.
func (g goneSet) names(chain *dagql.OfferedChain) bool {
	for _, layer := range chain.Layers {
		blob := layer.Descriptor.Digest
		if pack, packed := chain.Packs[blob]; packed {
			if _, gone := g.packs[pack]; gone {
				return true
			}
			continue
		}
		if _, gone := g.blobs[blob]; gone {
			return true
		}
	}
	return false
}

// leaveGoneUnoffered turns each output of the part whose chain names a gone
// layer (goneSet.names) into a pending output with no chain, and returns how
// many it turned. That is the representation of a part its producer knows has
// no source: the merge attaches no offer to the row, so a read of the part has
// nothing to download, nothing to renew and no provider for other reads to
// join, and the engine makes the part itself, as it does for a value its cache
// lost. Otherwise the read would ask the service to renew a layer the service
// has said is gone. The output stays in the part, with its owner, so that the
// rows its owner names keep their place in the records' closure, which
// dropping the output would break.
//
// An output that names a prefix of another output's chain is judged by the
// layers it names, as a merge reads them (protocol.ResolveChainPrefixes). When
// none of those layers is gone, it becomes a chain of its own and keeps the
// renewal key and the addresses of the chain it names, even when that chain
// is gone. It runs after fillAddresses, which gives the table's addresses to
// the chains that stay.
func leaveGoneUnoffered(bundle *dagql.ValueBundle, gone goneSet) int {
	if gone.empty() || len(bundle.Outputs) == 0 {
		return 0
	}
	resolved := *bundle
	resolved.Outputs = slices.Clone(bundle.Outputs)
	if err := protocol.ResolveChainPrefixes(&resolved); err != nil {
		// The part's check says what is wrong with it.
		return 0
	}
	goneOutputs := make([]bool, len(resolved.Outputs))
	left := 0
	for i, out := range resolved.Outputs {
		if out.Chain != nil && gone.names(out.Chain) {
			goneOutputs[i] = true
			left++
		}
	}
	if left == 0 {
		return 0
	}
	for i := range bundle.Outputs {
		out := &bundle.Outputs[i]
		switch {
		case goneOutputs[i]:
			out.State, out.Value, out.Chain, out.Layers, out.Prefix = "pending", nil, nil, nil, nil
		case out.Prefix != nil:
			out.Chain, out.Layers, out.Prefix = resolved.Outputs[i].Chain, nil, nil
		}
	}
	return left
}

func addRows(rows *protocol.RowCounts, counts dagql.MergeRowCounts) {
	rows.Held += counts.Held
	rows.Kept += counts.Kept
	rows.Created += counts.Created
	rows.Replaced += counts.Replaced
	rows.Retired += counts.Retired
}

// PeakResident is the process's peak resident memory, in bytes (VmHWM),
// or 0 when it can't be read.
func PeakResident() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		rest, ok := bytes.CutPrefix([]byte(line), []byte("VmHWM:"))
		if !ok {
			continue
		}
		fields := bytes.Fields(rest)
		if len(fields) != 2 || string(fields[1]) != "kB" {
			return 0
		}
		kb, err := strconv.ParseInt(string(fields[0]), 10, 64)
		if err != nil {
			return 0
		}
		return kb << 10
	}
	return 0
}
