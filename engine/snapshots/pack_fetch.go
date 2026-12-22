package snapshots

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/wcprof"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// packLeaseTTL is how long a read's lease keeps the pack's members, from
	// before the read, for the imports that need them; packReadLimit bounds
	// the read itself, waiting for a slot to read a pack whole included, so
	// that the lease always outlives it.
	packLeaseTTL = 10 * time.Minute
	// packReads is how many packs the engine reads whole at once, and
	// packMaxBytes the largest pack it reads whole: as large as the service
	// packs, 16 MiB, so that a chain's content blobs and listings, most far
	// smaller than a layer's tar, travel in as few objects as today's layers.
	// Reads of a pack's header and spans, which are far smaller, are not
	// bounded across packs.
	packReads    = 8
	packMaxBytes = 16 << 20
	// packFetchMisses bounds the reads one import makes for a member a read
	// stored that is gone again before the import links it.
	packFetchMisses = 3
)

// MaxPackResumes is the most times one response of a provider's to a request
// for a pack's bytes resumes after it ends early, from the byte where it broke.
// A pack is at most packMaxBytes, and packSpanGap is the distance below which
// the engine already judges that reading on through bytes it drops is cheaper
// than another request, so a read that needs more than one request for each
// packSpanGap of the largest pack is not making usable progress. Whether
// resumes read anything is the other bound: the provider gives an early end up
// after it has resumed three times in a row without reading a byte, as
// containerd's registry fetcher does (maxRetry in
// core/remotes/docker/httpreadseeker.go). Neither number comes from how a
// particular store ends its responses, which is not known.
const MaxPackResumes = packMaxBytes / packSpanGap

// packReadLimit is half the lease's time; tests shorten it.
var packReadLimit = packLeaseTTL / 2

// resumer is a body that resumes after its response ends early, and counts
// its resumes.
type resumer interface {
	Resumes() int
}

// bodyResumes is how many times body resumed, if it counts them.
func bodyResumes(body io.Closer) int {
	if r, ok := body.(resumer); ok {
		return r.Resumes()
	}
	return 0
}

// PackProvider is a content provider some of whose blobs are stored in
// packs: one object holding several small blobs.
type PackProvider interface {
	// PackOf returns the ID of the pack that holds blob, if one does.
	PackOf(blob digest.Digest) (digest.Digest, bool)
	// OpenPack opens the whole pack that holds blob.
	OpenPack(ctx context.Context, blob digest.Digest) (io.ReadCloser, error)
}

// PackRangeProvider is a PackProvider that also reads part of a pack, so that
// imports that need a small share of a pack read only their members of it
// (planPackSpans).
type PackRangeProvider interface {
	PackProvider
	// OpenPackRange opens size bytes of the pack that holds blob, from off.
	// A range past the pack's end is cut at its end.
	OpenPackRange(ctx context.Context, blob digest.Digest, off, size int64) (io.ReadCloser, error)
}

// ErrNoPackRanges is a PackRangeProvider's answer when what it serves reads
// no ranges: the pack is then read whole.
var ErrNoPackRanges = errors.New("the provider reads no pack ranges")

const (
	// packHeaderRange is the first range of a pack read for its header:
	// room for about 800 members' lines. A longer header is read again,
	// up to the format's limit.
	packHeaderRange = 64 << 10
	// packSpanGap merges a chain's members of a pack read by ranges: two
	// closer than this are read in one range, the bytes between them read
	// and dropped.
	packSpanGap = 1 << 20
	// packHeaderMembers bounds the members of the headers an engine keeps
	// (packHeaders), at about 100 bytes each in memory: about 25 MiB. An engine
	// can read over a thousand packs in a run, with about a dozen members a
	// pack.
	packHeaderMembers = 1 << 18
)

// packHeaders are the headers of the packs an engine has read, by pack ID, so
// that an import that reads a pack by ranges plans them from a header another
// import already read rather than read it again. A pack's ID is its header's
// digest, and only a header checked against its ID is kept, so a kept header
// is the pack's for as long as anything names the pack: it can't go stale.
// Whether the pack can still be read is the read's question, as without the
// header. A pack its header's read holds whole isn't kept: that one request
// reads and stores every member (headerReadHolds). The least recently used go
// first once the kept headers' members pass packHeaderMembers.
type packHeaders struct {
	mu      sync.Mutex
	byID    map[digest.Digest]*list.Element
	order   list.List // of *packHeader, the most recently used first
	members int
}

// packHeader is a kept header: its members and its own size in bytes.
type packHeader struct {
	id      digest.Digest
	members []pack.Member
	size    int64
}

// get returns the kept header of the pack id, if there is one.
func (h *packHeaders) get(id digest.Digest) ([]pack.Member, int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.byID[id]
	if e == nil {
		return nil, 0, false
	}
	h.order.MoveToFront(e)
	kept := e.Value.(*packHeader)
	return kept.members, kept.size, true
}

// keep keeps the header of the pack id, which lists members and is size
// bytes, as checked against id.
func (h *packHeaders) keep(id digest.Digest, members []pack.Member, size int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.byID[id]; e != nil {
		h.order.MoveToFront(e)
		return
	}
	if h.byID == nil {
		h.byID = map[digest.Digest]*list.Element{}
	}
	h.byID[id] = h.order.PushFront(&packHeader{id: id, members: members, size: size})
	h.members += len(members)
	for h.members > packHeaderMembers && h.order.Len() > 1 {
		oldest := h.order.Back()
		kept := h.order.Remove(oldest).(*packHeader)
		delete(h.byID, kept.id)
		h.members -= len(kept.members)
	}
}

// packFetches reads each pack once for all the imports of an engine that need
// it. The reads of one pack are rounds, one after another. A round reads what
// the imports that joined it before it began reading need, together: the
// union of the members their chains need of the pack, whole when that is at
// least half the pack's bytes, else by spans of those members. An import that
// needs the pack while a round reads joins that round if its read covers the
// import's blob, and else the round after it. A round writes the members it
// reads into the content store under a lease created before it, which expires
// packLeaseTTL later: the imports waiting for the round link their members to
// their own leases once it ends, and the imports that need the other members
// within that time find them in the store. The lease is labeled as a
// transfer, so an engine start drops it.
//
// The imports of one chain need a pack through different blobs, and so do the
// chains that share one, each from its own provider. Without a shared round,
// each reads the pack's header and its own members of it: an engine that
// imports hundreds of chains at once sends the object store hundreds of
// requests for one pack.
type packFetches struct {
	mu     sync.Mutex
	queues map[digest.Digest]*packQueue
	// slots bounds the rounds that read a pack whole at once, packReads.
	slots chan struct{}
	// headers are the headers of the packs read, kept for later reads.
	headers packHeaders
}

// packQueue is the rounds of one pack that have not ended: the one that reads,
// once it has claimed the imports that joined it, and the one that follows,
// which collects the imports that need the pack until its read begins. One
// goroutine runs them in turn (runPackQueue). Under packFetches.mu.
type packQueue struct {
	running *packRound
	filling *packRound
}

// packRound is one read of a pack, for the imports that joined it.
type packRound struct {
	id     digest.Digest
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}

	// provider and blob are what the round reads the pack through: the
	// provider of the oldest import still waiting when the round begins to
	// read, and the member that import needs, whose address is the pack's.
	// Only the round's own goroutine uses them.
	provider PackProvider
	blob     digest.Digest

	// Set before done is closed: the round's error, and the members the
	// pack's header listed, which stays nil when the round found every blob
	// it was to read stored already.
	err    error
	listed map[digest.Digest]bool

	// Under packFetches.mu. waiters are the imports that joined, oldest first,
	// those that left included. refs counts the imports waiting on the round
	// and joined every one that ever did. What the round reads is set once,
	// when it claims, from the waiters that still wait then: needs is their
	// blobs and their chains' other blobs of the pack, and wantWhole is whether
	// one of them needs the pack whole, as a prefetch does, which relies on the
	// first blob it downloads to bring the pack's others. whole is set once
	// the round reads every member of the pack, which then covers any blob. An
	// import that joins after the claim is covered by what the round reads, and
	// is a waiter the round may read through until its first request. Once
	// abandoned, no import joins the round, and once finished it has ended.
	waiters      []*packWaiter
	refs, joined int
	needs        map[digest.Digest]struct{}
	wantWhole    bool
	whole        bool
	abandoned    bool
	finished     bool
}

// packWaiter is one import's hold of a round: the provider it reads the pack
// through, the member it needs, and the chain it needs it for, whose other
// members of the pack it needs too (need), or no chain for a prefetch. Under
// packFetches.mu, left is set once the import stops waiting.
type packWaiter struct {
	round    *packRound
	provider PackProvider
	blob     digest.Digest
	owner    *ExportChain
	need     []digest.Digest
	left     bool
}

// packContentError is a read's failure that is the pack's content: its
// provider, its bytes, or a member's digest. Other failures, of the local
// store or leases, are the engine's own and are returned as they are.
type packContentError struct {
	stage string
	err   error
}

func (e *packContentError) Error() string { return e.err.Error() }
func (e *packContentError) Unwrap() error { return e.err }

// providerError is err, a failure of the provider's request for the pack, as
// the pack's content failure. The provider names the layer of the import whose
// blob it was asked for in the failure it returns, and the imports that share
// the round each name their own, so the round keeps the stage and the cause.
func providerError(err error) *packContentError {
	var contentErr *ChainContentError
	if errors.As(err, &contentErr) {
		return &packContentError{stage: contentErr.Stage, err: contentErr.Err}
	}
	return &packContentError{stage: "provider", err: err}
}

// beforeJoinPackFetch runs as a download of a packed blob looks for a round of
// its pack to join; tests set it to hold the download there.
var beforeJoinPackFetch = func() {}

// downloadPackedContent puts desc's blob, a member of the pack id, in the
// content store, linked to ctx's lease, by joining a round of the pack's reads
// or by finding it stored by a round that ended (joinPackRound). owner is the
// chain import the download is for, whose other blobs in the pack the round
// reads with it. After each round it links the blob and checks for it,
// whoever read it. A round that fails fails every import that joined it,
// whoever started it, and none of them reads the pack again: an import that
// joined while the round read what it needs, and that the round failed, has
// the round's error, as it would have if it had read the pack itself.
func (cm *snapshotManager) downloadPackedContent(ctx context.Context, desc ocispecs.Descriptor, provider PackProvider, id digest.Digest, owner *ExportChain) error {
	need := packNeeds(provider, id, desc.Digest, owner)
	misses := 0
	for {
		w := cm.joinPackRound(ctx, id, provider, desc.Digest, owner, need)
		if w == nil {
			// A read of the pack that ended stored the blob: link it.
			if ok, err := cm.pinContent(ctx, desc); err != nil || ok {
				return err
			}
			continue
		}
		r := w.round
		select {
		case <-r.done:
		case <-ctx.Done():
			cm.leavePackRound(w)
			return context.Cause(ctx)
		}
		cm.leavePackRound(w)
		// Linked first, then checked, whichever round stored it.
		if ok, err := cm.pinContent(ctx, desc); err != nil || ok {
			return err
		}
		var err error
		switch {
		case r.err != nil:
			err = r.err
		case r.listed != nil && !r.listed[desc.Digest]:
			err = &packContentError{stage: "provider", err: fmt.Errorf("pack %s does not hold blob %s", id, desc.Digest)}
		default:
			// The round stored it, or found it stored, and it went before
			// this import linked it.
			if misses++; misses < packFetchMisses {
				continue
			}
			err = &packContentError{stage: "provider", err: fmt.Errorf("pack %s's blob %s is gone after %d reads", id, desc.Digest, misses)}
		}
		var contentErr *packContentError
		if errors.As(err, &contentErr) {
			return chainError(ctx, true, desc, contentErr.stage, contentErr.err)
		}
		return err
	}
}

// chainPackNeeds is the blobs of each pack that one chain import needs, found
// once however many of the chain's blobs of a pack are downloaded together: a
// chain with N members in a pack has N downloads, which would each scan the
// chain.
type chainPackNeeds struct {
	mu     sync.Mutex
	byPack map[digest.Digest]*packNeeded
}

type packNeeded struct {
	once  sync.Once
	blobs []digest.Digest
}

// of returns the blobs of the pack id that owner needs, which scan finds the
// first time.
func (c *chainPackNeeds) of(id digest.Digest, scan func() []digest.Digest) []digest.Digest {
	c.mu.Lock()
	needed := c.byPack[id]
	if needed == nil {
		if c.byPack == nil {
			c.byPack = map[digest.Digest]*packNeeded{}
		}
		needed = &packNeeded{}
		c.byPack[id] = needed
	}
	c.mu.Unlock()
	needed.once.Do(func() { needed.blobs = scan() })
	return needed.blobs
}

// packNeeds is the blobs a round reads for a download of blob, a member of the
// pack id: blob, and owner's other members of the pack when provider reads
// ranges, so that the round plans one read of what the chain needs. A
// download with no owner needs the pack whole.
func packNeeds(provider PackProvider, id, blob digest.Digest, owner *ExportChain) []digest.Digest {
	if _, ranges := provider.(PackRangeProvider); !ranges || owner == nil {
		return []digest.Digest{blob}
	}
	scan := func() []digest.Digest {
		var need []digest.Digest
		for _, layer := range owner.Layers {
			if at, ok := provider.PackOf(layer.Descriptor.Digest); ok && at == id {
				need = append(need, layer.Descriptor.Digest)
			}
		}
		return need
	}
	if owner.packNeeds == nil {
		return scan()
	}
	return owner.packNeeds.of(id, scan)
}

// joinPackRound holds a place for a download of blob, a member of the pack id,
// in the round that reads the pack now when that round covers it, else in the
// round that follows, which it starts when the pack has none. The download is
// served by the first read that holds it. With no round to join it returns nil
// instead when the content store has blob: a round that ended stored it.
func (cm *snapshotManager) joinPackRound(ctx context.Context, id digest.Digest, provider PackProvider, blob digest.Digest, owner *ExportChain, need []digest.Digest) *packWaiter {
	beforeJoinPackFetch()
	ps := &cm.packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	q := ps.queues[id]
	if q == nil || (q.running == nil && q.filling == nil) {
		// A round writes its members before it ends under this lock, so a
		// pack with no round to join has stored what its rounds read, though
		// its queue may stay until the goroutine that runs it takes the lock.
		if cm.storedLocked(ctx, blob) {
			return nil
		}
	}
	if q == nil {
		if ps.queues == nil {
			ps.queues = map[digest.Digest]*packQueue{}
			ps.slots = make(chan struct{}, packReads)
		}
		q = &packQueue{}
		ps.queues[id] = q
		go cm.runPackQueue(id, q, ps.slots)
	}
	// An import with no chain needs the pack whole.
	wantWhole := owner == nil
	r := q.running
	if r == nil || !r.covers(blob, wantWhole) {
		if q.filling == nil {
			// The round runs detached from the import that started it, while
			// others may wait for it.
			rctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
			q.filling = &packRound{
				id:     id,
				ctx:    rctx,
				cancel: cancel,
				done:   make(chan struct{}),
			}
		}
		r = q.filling
	}
	w := &packWaiter{round: r, provider: provider, blob: blob, owner: owner, need: need}
	r.refs++
	r.joined++
	r.waiters = append(r.waiters, w)
	return w
}

// covers reports whether a download of blob that joins the round, which has
// claimed its needs, is served by it: the round reads blob, or finds it
// stored, or reads the whole pack. A download that needs the pack whole is
// served only by a round that reads it whole. Under packFetches.mu.
func (r *packRound) covers(blob digest.Digest, wantWhole bool) bool {
	if r.abandoned || r.finished {
		return false
	}
	if r.whole {
		return true
	}
	if wantWhole {
		return false
	}
	_, ok := r.needs[blob]
	return ok
}

// storedLocked reports whether the content store has blob. Requires the
// packs' lock: a round writes its members before it ends under that lock, so
// a pack with no round to join has stored what its rounds read.
func (cm *snapshotManager) storedLocked(ctx context.Context, blob digest.Digest) bool {
	_, err := cm.ContentStore.Info(ctx, blob)
	return err == nil
}

// leavePackRound drops one import's hold of its round. The last hold of a
// round still running abandons it: no import joins it after, and it's
// canceled.
func (cm *snapshotManager) leavePackRound(w *packWaiter) {
	ps := &cm.packs
	r := w.round
	ps.mu.Lock()
	w.left = true
	r.refs--
	abandon := r.refs == 0 && !r.finished
	if abandon {
		r.abandoned = true
		if q := ps.queues[r.id]; q != nil && q.filling == r {
			q.filling = nil
		}
	}
	ps.mu.Unlock()
	if abandon {
		r.cancel(errFetchAbandoned)
	}
}

// chooseProvider sets the provider and the blob r reads the pack through, the
// oldest import's that still waits, one that joined after the round claimed
// included: a round does not read through an import that left while it queued,
// whose address may have expired. The read does not change providers once its
// first request has begun.
func (cm *snapshotManager) chooseProvider(r *packRound) {
	ps := &cm.packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, w := range r.waiters {
		if !w.left {
			r.provider, r.blob = w.provider, w.blob
			return
		}
	}
	// Every import left: the round is canceled, and reads nothing.
	r.provider, r.blob = r.waiters[0].provider, r.waiters[0].blob
}

// wholeWanted reports whether an import that needs the pack whole waits for r.
func (cm *snapshotManager) wholeWanted(r *packRound) bool {
	ps := &cm.packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, w := range r.waiters {
		if !w.left && w.owner == nil {
			return true
		}
	}
	return false
}

// runPackQueue runs the rounds of the pack id, one after another, until none
// is left to read.
func (cm *snapshotManager) runPackQueue(id digest.Digest, q *packQueue, slots chan struct{}) {
	ps := &cm.packs
	for {
		ps.mu.Lock()
		r := q.filling
		if r == nil {
			delete(ps.queues, id)
			ps.mu.Unlock()
			return
		}
		ps.mu.Unlock()
		cm.runPackRound(q, r, slots)
	}
}

// claimPackRound ends the joining of what r reads: the blobs the imports
// still waiting need, which it returns, and whether one needs the pack whole.
// The imports that join after cover only the blobs the round reads, and the
// round that follows collects the others.
func (cm *snapshotManager) claimPackRound(q *packQueue, r *packRound) map[digest.Digest]struct{} {
	ps := &cm.packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if q.filling == r {
		q.filling = nil
	}
	q.running = r
	r.needs = map[digest.Digest]struct{}{}
	r.wantWhole = false
	owners := map[*ExportChain]struct{}{}
	for _, w := range r.waiters {
		if w.left {
			continue
		}
		r.needs[w.blob] = struct{}{}
		if w.owner == nil {
			r.wantWhole = true
			continue
		}
		// A chain's blobs of the pack are all in each of its imports' needs.
		if _, seen := owners[w.owner]; !seen {
			owners[w.owner] = struct{}{}
			for _, d := range w.need {
				r.needs[d] = struct{}{}
			}
		}
	}
	return r.needs
}

// publishWholePack tells the imports that look for a round to join that r
// reads the whole pack, whichever blob they need of it.
func (cm *snapshotManager) publishWholePack(r *packRound) {
	ps := &cm.packs
	ps.mu.Lock()
	r.whole = true
	ps.mu.Unlock()
}

// packSpan is a range of a pack holding some of the blobs a round reads.
type packSpan struct {
	off, end int64
	members  []spanMember
}

type spanMember struct {
	pack.Member
	off int64
}

// planPackSpans decides how a pack is read for the members in want: whole when
// they are at least half its bytes, else by spans of them, merged across gaps
// under packSpanGap. members is the pack's header, headerSize its length and
// size the pack's, in bytes.
func planPackSpans(members []pack.Member, headerSize, size int64, want map[digest.Digest]struct{}) (spans []*packSpan, whole bool) {
	var needed int64
	var span *packSpan
	off := headerSize
	for _, m := range members {
		if _, ok := want[m.Digest]; ok {
			needed += m.Size
			if span == nil || off-span.end >= packSpanGap {
				span = &packSpan{off: off}
				spans = append(spans, span)
			}
			span.members = append(span.members, spanMember{Member: m, off: off})
			span.end = off + m.Size
		}
		off += m.Size
	}
	return spans, 2*needed >= size
}

// packHeader returns the pack id's header as readPackHeader does: the one the
// engine keeps from an earlier read, with no bytes read, or one read now by
// range, which it keeps.
func (cm *snapshotManager) packHeader(ctx context.Context, provider PackRangeProvider, id, blob digest.Digest, st *packRoundStats) ([]pack.Member, int64, []byte, error) {
	if members, size, ok := cm.packs.headers.get(id); ok {
		return members, size, nil, nil
	}
	members, size, data, err := readPackHeader(ctx, provider, id, blob, st)
	if err == nil {
		if total, err := pack.Size(members); err == nil && !headerReadHolds(size, total) {
			cm.packs.headers.keep(id, members, size)
		}
	}
	return members, size, data, err
}

// headerReadHolds reports whether readPackHeader's read of a pack of total
// bytes, whose header is headerSize bytes, holds the whole pack: its first
// range, or the format's largest header when the header is longer.
func headerReadHolds(headerSize, total int64) bool {
	n := int64(packHeaderRange)
	if headerSize > n {
		n = pack.MaxHeaderBytes
	}
	return total <= n
}

// readPackHeader reads a pack's header by range, checked against its ID,
// and returns its members, its size in bytes, and the bytes the range read,
// which hold the whole pack when it is no larger than the range. Each request
// it makes counts in st.
func readPackHeader(ctx context.Context, provider PackRangeProvider, id, blob digest.Digest, st *packRoundStats) ([]pack.Member, int64, []byte, error) {
	for _, n := range []int64{packHeaderRange, pack.MaxHeaderBytes} {
		body, err := provider.OpenPackRange(ctx, blob, 0, n)
		if errors.Is(err, ErrNoPackRanges) {
			return nil, 0, nil, err
		}
		st.opened++
		if err != nil {
			return nil, 0, nil, providerError(err)
		}
		data, err := io.ReadAll(io.LimitReader(body, n))
		st.bytes += int64(len(data))
		st.resumes += bodyResumes(body)
		_ = body.Close()
		if err != nil {
			return nil, 0, nil, providerError(err)
		}
		// The bytes are in memory, and ReadHeader needs no more of a buffer
		// than holds one line, which is under 100 bytes.
		list, err := pack.ReadHeader(bufio.NewReader(bytes.NewReader(data)), id)
		if errors.Is(err, io.ErrUnexpectedEOF) && int64(len(data)) == n && n < pack.MaxHeaderBytes {
			continue
		}
		if err != nil {
			return nil, 0, nil, &packContentError{stage: "provider", err: err}
		}
		// The bytes read are this header, as ReadHeader checked.
		header, err := pack.Header(list)
		if err != nil {
			return nil, 0, nil, &packContentError{stage: "provider", err: err}
		}
		return list, int64(len(header)), data, nil
	}
	return nil, 0, nil, &packContentError{stage: "provider", err: fmt.Errorf("pack %s header is over %d bytes", id, pack.MaxHeaderBytes)}
}

// packRoundStats is what one round did, for its log line.
type packRoundStats struct {
	// plan is how the round read the pack: "stored" when every blob it was to
	// read was in the store already, "header" when the range its header was
	// read by held the whole pack, "whole", or "spans".
	plan  string
	spans int
	// queued is how long the round waited for a slot to read the pack whole.
	queued  time.Duration
	members int
	// stored counts the members the round wrote or found in the store, and
	// written those it wrote.
	stored, written int
	// opened counts the requests the round made for the pack's bytes, those
	// that failed included, bytes what they read, and resumes the requests
	// that asked for the rest of a response that ended early.
	opened  int
	bytes   int64
	resumes int
}

func (st *packRoundStats) addMember(wrote bool) {
	st.stored++
	if wrote {
		st.written++
	}
}

// runPackRound reads the pack of r with its provider, within the round's
// deadline, and writes what it reads into the content store under a lease of
// its own. It ends the round: the imports waiting on it go on once it has.
func (cm *snapshotManager) runPackRound(q *packQueue, r *packRound, slots chan struct{}) {
	ctx, unlabel := wcprof.WithCPUKind(r.ctx, wcprof.CPUKindFetch)
	defer unlabel()
	start := time.Now()
	st := &packRoundStats{}
	err := func() error {
		// The read's own deadline is the source's: too slow to answer. Waiting
		// for a slot to read the pack whole is part of it, so that the lease the
		// round's members are written under always outlives it.
		ctx, cancel := context.WithDeadline(ctx, start.Add(packReadLimit))
		defer cancel()
		return cm.readPackRound(ctx, q, r, slots, st)
	}()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	r.err = err

	outcome := "done"
	switch {
	case errors.Is(err, errFetchAbandoned):
		outcome = "abandoned"
	case err != nil:
		outcome = "error"
	}
	ps := &cm.packs
	ps.mu.Lock()
	r.finished = true
	if q.running == r {
		q.running = nil
	}
	if q.filling == r {
		q.filling = nil
	}
	joined := r.joined
	ps.mu.Unlock()
	args := []any{"pack", r.id.String(), "plan", st.plan, "waiters", joined, "members", st.members, "spans", st.spans, "written", st.written, "present", st.stored - st.written, "opens", st.opened, "bytes", st.bytes, "resumes", st.resumes, "duration", time.Since(start), "queued", st.queued, "outcome", outcome}
	level := slog.LevelInfo
	if outcome == "error" {
		level = slog.LevelWarn
	}
	if err != nil {
		args = append(args, "error", err.Error())
	}
	slog.FromContext(ctx).Log(ctx, level, "remote cache pack fetched", args...)
	r.cancel(nil)
	close(r.done)
}

// readPackRound is the round's read. It takes the pack's header (the engine's
// kept one, or one read by range), then claims the imports that joined
// meanwhile, and reads what they need and the store lacks: the whole pack,
// which takes one of the engine's slots for whole reads, or its spans of those
// blobs, which take none.
func (cm *snapshotManager) readPackRound(ctx context.Context, q *packQueue, r *packRound, slots chan struct{}, st *packRoundStats) error {
	// The lease is made before the read and expires after it: the imports that
	// wait for the round link what they need before it does.
	l, err := cm.LeaseManager.Create(ctx, leases.WithRandomID(), leases.WithExpiration(packLeaseTTL), leases.WithLabels(map[string]string{snapshotTransferLeaseLabel: "true"}))
	if err != nil {
		return err
	}
	defer func() {
		if st.stored == 0 {
			_ = cm.LeaseManager.Delete(context.WithoutCancel(ctx), l)
		}
	}()
	ctx = leases.WithLease(ctx, l.ID)

	cm.chooseProvider(r)
	ranges, _ := r.provider.(PackRangeProvider)
	var (
		members    []pack.Member
		headerSize int64
		data       []byte
		haveHeader bool
	)
	readHeader := func() error {
		var err error
		members, headerSize, data, err = cm.packHeader(ctx, ranges, r.id, r.blob, st)
		if errors.Is(err, ErrNoPackRanges) {
			ranges = nil
			return nil
		}
		haveHeader = err == nil
		return err
	}
	// An import that needs the pack whole has no use for its header.
	if ranges != nil && !cm.wholeWanted(r) {
		if err := readHeader(); err != nil {
			return err
		}
	}
	// The imports that joined while the header was read are in the round.
	missing := cm.missingPackBlobs(ctx, cm.claimPackRound(q, r))
	if len(missing) == 0 {
		st.plan = "stored"
		return nil
	}
	if ranges != nil && !haveHeader && !r.wantWhole {
		// The import that needed the pack whole left before the round claimed.
		if err := readHeader(); err != nil {
			return err
		}
	}
	if haveHeader {
		size, err := pack.Size(members)
		if err != nil {
			return &packContentError{stage: "provider", err: err}
		}
		st.members = len(members)
		r.listed = listedMembers(members)
		if int64(len(data)) >= size {
			// The header's range held the whole pack, whatever the round
			// reads for.
			cm.publishWholePack(r)
			st.plan = "header"
			return cm.storePackMembers(ctx, members, bytes.NewReader(data[headerSize:size]), st)
		}
		if !r.wantWhole {
			spans, whole := planPackSpans(members, headerSize, size, missing)
			if !whole {
				return cm.readPackSpans(ctx, r, slots, ranges, spans, st)
			}
		}
	}
	return cm.readWholePack(ctx, r, slots, st)
}

// readPackSpans reads the spans of r's pack, one request at a time, and writes
// their members into the content store. A provider that reads no ranges, which
// a kept header spared asking, has the pack read whole.
func (cm *snapshotManager) readPackSpans(ctx context.Context, r *packRound, slots chan struct{}, ranges PackRangeProvider, spans []*packSpan, st *packRoundStats) error {
	st.plan, st.spans = "spans", len(spans)
	for _, span := range spans {
		err := cm.readPackSpan(ctx, span, ranges, r.id, r.blob, st)
		if errors.Is(err, ErrNoPackRanges) {
			return cm.readWholePack(ctx, r, slots, st)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// missingPackBlobs returns the blobs of need that the content store lacks.
func (cm *snapshotManager) missingPackBlobs(ctx context.Context, need map[digest.Digest]struct{}) map[digest.Digest]struct{} {
	missing := map[digest.Digest]struct{}{}
	for blob := range need {
		if _, err := cm.ContentStore.Info(ctx, blob); err != nil {
			missing[blob] = struct{}{}
		}
	}
	return missing
}

func listedMembers(members []pack.Member) map[digest.Digest]bool {
	listed := make(map[digest.Digest]bool, len(members))
	for _, m := range members {
		listed[m.Digest] = true
	}
	return listed
}

// readWholePack reads the whole pack of r, checks its header against the
// pack's ID, and writes every member into the content store. It reads once one
// of the engine's slots for whole reads is free, which it holds until the pack
// is stored. Reads by range take no slot: the reads that sharing saves are the
// requests for one pack, and the packs an engine reads at once stay as many as
// they were.
func (cm *snapshotManager) readWholePack(ctx context.Context, r *packRound, slots chan struct{}, st *packRoundStats) error {
	cm.publishWholePack(r)
	st.plan = "whole"
	waited := time.Now()
	select {
	case slots <- struct{}{}:
		st.queued = time.Since(waited)
		defer func() { <-slots }()
	case <-ctx.Done():
		st.queued = time.Since(waited)
		return &packContentError{stage: "provider", err: context.Cause(ctx)}
	}
	if st.opened == 0 {
		// The imports that waited for the round while it waited for the slot
		// are the ones it reads for: not through one that left meanwhile, whose
		// address may have expired.
		cm.chooseProvider(r)
	}
	st.opened++
	body, err := r.provider.OpenPack(ctx, r.blob)
	if err != nil {
		return providerError(err)
	}
	read := &countingReader{r: body}
	defer func() {
		st.bytes += read.n
		st.resumes += bodyResumes(body)
		body.Close()
	}()
	br := bufio.NewReaderSize(read, 64<<10)
	members, err := pack.ReadHeader(br, r.id)
	if err != nil {
		return &packContentError{stage: "provider", err: err}
	}
	size, err := pack.Size(members)
	if err != nil || size > packMaxBytes {
		return &packContentError{stage: "provider", err: fmt.Errorf("pack %s is over %d bytes", r.id, packMaxBytes)}
	}
	// The header, checked against the ID, is kept for later reads by range, as
	// one read by range is.
	if header, err := pack.Header(members); err == nil && !headerReadHolds(int64(len(header)), size) {
		cm.packs.headers.keep(r.id, members, int64(len(header)))
	}
	st.members = len(members)
	r.listed = listedMembers(members)
	return cm.storePackMembers(ctx, members, br, st)
}

// storePackMembers writes every member of a pack, read in order from r, into
// the content store, each checked against its digest, under ctx's lease.
func (cm *snapshotManager) storePackMembers(ctx context.Context, members []pack.Member, r io.Reader, st *packRoundStats) error {
	for _, m := range members {
		wrote, err := cm.writePackMember(ctx, r, m)
		if err != nil {
			return err
		}
		st.addMember(wrote)
	}
	return nil
}

// packSpanReaders keeps the buffered readers of pack spans.
var packSpanReaders = sync.Pool{New: func() any {
	return bufio.NewReaderSize(nil, 64<<10)
}}

// readPackSpan reads a span of the pack id by range and writes its members
// into the content store, each checked against its digest, under ctx's lease.
func (cm *snapshotManager) readPackSpan(ctx context.Context, span *packSpan, provider PackRangeProvider, id, blob digest.Digest, st *packRoundStats) (rerr error) {
	start := time.Now()
	read := &countingReader{}
	stored := 0
	var body io.ReadCloser
	defer func() {
		if errors.Is(rerr, ErrNoPackRanges) {
			// The provider reads no ranges: the pack is read whole.
			return
		}
		resumes := bodyResumes(body)
		st.bytes += read.n
		st.resumes += resumes
		args := []any{"pack", id.String(), "members", len(span.members), "stored", stored, "bytes", read.n, "resumes", resumes, "duration", time.Since(start)}
		level := slog.LevelInfo
		if rerr != nil {
			level = slog.LevelWarn
			args = append(args, "error", rerr.Error())
		}
		slog.FromContext(ctx).Log(ctx, level, "remote cache pack range fetched", args...)
	}()
	body, err := provider.OpenPackRange(ctx, blob, span.off, span.end-span.off)
	if errors.Is(err, ErrNoPackRanges) {
		return err
	}
	st.opened++
	if err != nil {
		return providerError(err)
	}
	defer body.Close()
	read.r = body
	r := packSpanReaders.Get().(*bufio.Reader)
	r.Reset(read)
	defer func() {
		r.Reset(nil)
		packSpanReaders.Put(r)
	}()
	at := span.off
	for _, m := range span.members {
		if _, err := io.CopyN(io.Discard, r, m.off-at); err != nil {
			return packReadError(err)
		}
		wrote, err := cm.writePackMember(ctx, r, m.Member)
		if err != nil {
			return err
		}
		st.addMember(wrote)
		stored++
		at = m.off + m.Size
	}
	return nil
}

// writePackMember writes the member m, read from r, into the content store
// under ctx's lease, or holds it there when the store has it already, and
// reads past its bytes. It reports whether it wrote the member. A short read
// or a digest that doesn't match is the pack's content; any other failure is
// the store's.
func (cm *snapshotManager) writePackMember(ctx context.Context, r io.Reader, m pack.Member) (_ bool, rerr error) {
	desc := ocispecs.Descriptor{Digest: m.Digest, Size: m.Size}
	// Held before the presence check, so that present content can't go.
	if err := cm.linkContentToContextLease(ctx, desc); err != nil {
		return false, err
	}
	skip := func() (bool, error) {
		if _, err := io.CopyN(io.Discard, r, m.Size); err != nil {
			return false, packReadError(err)
		}
		return false, nil
	}
	if _, err := cm.ContentStore.Info(ctx, m.Digest); err == nil {
		return skip()
	}
	ref := "snapshot-pack-" + rand.Text()
	writer, err := content.OpenWriter(ctx, cm.ContentStore, content.WithRef(ref), content.WithDescriptor(desc))
	if cerrdefs.IsAlreadyExists(err) {
		return skip()
	}
	if err != nil {
		return false, err
	}
	defer func() {
		_ = writer.Close()
		if rerr != nil {
			_ = cm.ContentStore.Abort(context.WithoutCancel(ctx), ref)
		}
	}()
	// The store can hold the member's bytes without a record of it here, as
	// it holds the engine image's blobs in place. Its writer then starts with
	// all of them written, and a write would copy them before the new bytes:
	// the member is only recorded.
	status, err := writer.Status()
	if err != nil {
		return false, err
	}
	if status.Offset == m.Size {
		if _, err := io.CopyN(io.Discard, r, m.Size); err != nil {
			return false, packReadError(err)
		}
		if err := writer.Commit(ctx, m.Size, m.Digest); err != nil && !cerrdefs.IsAlreadyExists(err) {
			return false, fmt.Errorf("commit pack member %s: %w", m.Digest, err)
		}
		return false, nil
	}
	source := &packMemberReader{r: r, digester: digest.SHA256.Digester()}
	buf := fileCopyBuffers.Get().(*[]byte)
	defer fileCopyBuffers.Put(buf)
	if err := copyN(writer, source, m.Size, *buf); err != nil {
		if source.err != nil {
			return false, packReadError(source.err)
		}
		return false, err
	}
	if got := source.digester.Digest(); got != m.Digest {
		return false, &packContentError{stage: "copy", err: fmt.Errorf("pack member checksum mismatch: expected %s, got %s", m.Digest, got)}
	}
	if err := writer.Commit(ctx, m.Size, m.Digest); err != nil && !cerrdefs.IsAlreadyExists(err) {
		return false, fmt.Errorf("commit pack member %s: %w", m.Digest, err)
	}
	return true, nil
}

// packMemberReader reads a member's bytes from the pack, digesting them and
// keeping the pack's own read error apart from the store's.
type packMemberReader struct {
	r        io.Reader
	digester digest.Digester
	err      error
}

func (p *packMemberReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.digester.Hash().Write(b[:n])
	if err != nil {
		p.err = err
	}
	return n, err
}

// packReadError is a failure reading the pack's bytes: its content. The pack
// ending early is a short read.
func packReadError(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return &packContentError{stage: "copy", err: err}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
