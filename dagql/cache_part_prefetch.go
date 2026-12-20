package dagql

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/semaphore"
)

// partPrefetchLane is how a planned offer's blobs download. A blob of at least
// the config's largeBlob takes the large lane; any smaller blob, the small
// one. An offer has a job for each lane its blobs take, which a worker runs
// one after another, the large lane's first.
type partPrefetchLane int

const (
	// partPrefetchLarge downloads a job's blobs one at a time: their bytes
	// are what it bounds.
	partPrefetchLarge partPrefetchLane = iota
	// partPrefetchSmall downloads a job's blobs at once, up to smallStreams:
	// their requests' latency, not their bytes, is what an install would
	// wait on.
	partPrefetchSmall
	partPrefetchLanes
)

func (l partPrefetchLane) String() string {
	if l == partPrefetchSmall {
		return "small"
	}
	return "large"
}

// partPrefetchConfig bounds prefetching the parts the service plans: the size
// from which a blob takes the large lane, how many workers run planned
// offers, how many requests a large job has in flight and how many of a small
// job's blobs download at once, and how long it holds the blobs unconsumed.
type partPrefetchConfig struct {
	largeBlob int64
	workers   int
	// largeRequests bounds the requests a large-lane job has in flight at
	// once, across its blobs: those of the blob being read, and of the next
	// one, which starts once the blob's last range has its response. Each
	// blob's own requests are bounded by partRangeConfig's streams. Zero is
	// partStreams.
	largeRequests int
	smallStreams  int
	ttl           time.Duration
}

func defaultPartPrefetchConfig() partPrefetchConfig {
	return partPrefetchConfig{
		largeBlob:     8 << 20,
		workers:       2,
		largeRequests: partStreams,
		smallStreams:  8,
		ttl:           30 * time.Minute,
	}
}

// lane is the lane a blob of size takes.
func (cfg partPrefetchConfig) lane(size int64) partPrefetchLane {
	if size >= cfg.largeBlob {
		return partPrefetchLarge
	}
	return partPrefetchSmall
}

// contentPrefetcher is the snapshot manager's prefetch: it downloads a blob
// into the content store under a lease of its own.
type contentPrefetcher interface {
	PrefetchContent(ctx context.Context, desc ocispecs.Descriptor, provider content.Provider, ttl time.Duration) (func(context.Context) error, bool, error)
	// HoldContent holds a blob already in the content store, as
	// PrefetchContent holds one it downloads.
	HoldContent(ctx context.Context, desc ocispecs.Descriptor, ttl time.Duration) (func(context.Context) error, bool, error)
}

// chainAheadImporter is the snapshot manager's chain import, with which
// prefetching unpacks an offered part's layers as their blobs land, and its
// snapshots' own usage, which counts what that unpacked.
type chainAheadImporter interface {
	ImportChain(ctx context.Context, chain *snapshots.ExportChain) (snapshots.ImmutableRef, error)
	SnapshotUsage(ctx context.Context, snapshotID string) (int64, error)
}

// WithPartPrefetchRoom sets the check prefetching asks before holding more
// bytes on disk: whether need more bytes leave the engine's disk the free
// space its garbage collection keeps. A cache built without it has no disk
// to guard, and its check always passes.
func WithPartPrefetchRoom(room func(need int64) bool) CacheOption {
	return func(c *Cache) {
		c.partPrefetchRoom = room
	}
}

// partPrefetcher downloads the blobs of the offers the service's plan names
// (Cache.PlanPartFetch) in the background, before a call demands the part, so
// that its install finds them in the content store or joins their download.
// It fetches content only: it takes no permit and changes no row. Each blob is held by a lease
// of its own until the offers naming it are gone, which an install's
// settlement retires, until its TTL passes, or until the cache closes.
//
// Once a blob of a planned offer's chain is held for it, the chain is imported
// into snapshots too, ahead of demand, each layer as prefetching lands its blob:
// the part's install then finds each layer imported already and unpacks
// nothing. The import is held like a blob, until the offer is gone, its TTL
// passes or the cache closes.
type partPrefetcher struct {
	cache    *Cache
	cfg      partPrefetchConfig
	snapshot contentPrefetcher
	// importer imports chains ahead of demand; nil when the snapshot
	// manager can't.
	importer chainAheadImporter
	ctx      context.Context
	cancel   context.CancelFunc
	logger   *slog.Logger
	wg       sync.WaitGroup
	// wake asks for idle holds to be released now.
	wake chan struct{}
	// testRunStart, when set, runs as a job starts, before it is validated;
	// testAfterValidate between its validation and its registration.
	testRunStart      func()
	testAfterValidate func()

	mu     sync.Mutex
	cond   *sync.Cond
	closed bool
	// planned are the jobs of planned offers (Cache.PlanPartFetch) not yet
	// run, in the order they were planned; plannedOffers are the offers
	// planned, whose chains are imported ahead as their blobs land.
	planned       []*partPrefetchJob
	plannedOffers map[*partOffer]bool
	// jobs are the queued and running jobs, by offer and lane.
	jobs  map[partPrefetchJobKey]*partPrefetchJob
	holds map[digest.Digest]*partPrefetchHold
	// fetching are the blobs running jobs download.
	fetching map[digest.Digest]*partPrefetchDownload
	// changed is closed, and replaced, whenever a blob is held, a download
	// ends or a job's downloads may no longer come: imports ahead waiting
	// for a blob look again.
	changed chan struct{}
	// dropped are holds taken out of holds, for the janitor to release.
	dropped []*partPrefetchHold
	// consumed are the blobs an install has pinned since, by when: a hold
	// made for one after that is released at once.
	consumed map[digest.Digest]time.Time
	// pending is the bytes running jobs reserve and have yet to write,
	// against the disk.
	pending int64
	// aheads are the offers whose chains are imported, or importing, ahead
	// of demand; droppedAheads those taken out of aheads, for the janitor to
	// release.
	aheads        map[*partOffer]*partPrefetchAhead
	droppedAheads []*partPrefetchAhead
	// rows are the entries of planned offers, which name them in logs.
	rows map[*partOffer]sharedResultID
	// aheadBytes is the unpacked size of each layer an import ahead
	// unpacked that no install has used yet.
	aheadBytes map[digest.Digest]int64
	// aheadLayers counts, for each layer, the chains in aheads that name it.
	aheadLayers map[digest.Digest]int
	// used and unread are the bytes of downloaded blobs that an install
	// then used, and that were released unread.
	used, unread int64

	// countMu guards outcomes and fetched, which log counts outside mu.
	countMu sync.Mutex
	// outcomes counts the jobs by outcome, which is logged but for "held",
	// and fetched the bytes they downloaded.
	outcomes map[string]int64
	fetched  int64
}

// partPrefetchAhead is an offer's chain imported ahead of demand: ref holds
// its snapshots once the import is done; cancel stops the import.
type partPrefetchAhead struct {
	ref     snapshots.ImmutableRef
	cancel  context.CancelFunc
	expires time.Time
	// offer is the offer it is under in aheads, which a replacement with
	// the same meaning takes over.
	offer *partOffer
	// layers are its chain's blobs.
	layers []digest.Digest
	// gone is set once it is taken out of aheads: its import, if still
	// running, then releases what it imported.
	gone bool
}

// partPrefetchJobKey names a job: an offer has one in each lane its blobs
// take.
type partPrefetchJobKey struct {
	offer *partOffer
	lane  partPrefetchLane
}

// partPrefetchJob is one planned offer's blobs of one lane to prefetch.
type partPrefetchJob struct {
	row sharedResultID
	key string
	// offer is the job's offer, which a replacement of the same meaning
	// swaps under p.mu; the job reads its chain as it runs. address is the
	// offer's, the same for every offer of the part.
	offer   *partOffer
	address PersistedPartAddress
	lane    partPrefetchLane
	// planned is when the plan named the offer.
	planned time.Time
	// size is the offer's chain size.
	size int64
	// demand holds the job's renewals, one for all of its offer's jobs the
	// worker runs together.
	demand *PartDemandState
	// gone is set once the offer is retired; cancel stops a running job;
	// digests are the blobs a running job downloads, set once it registers
	// them.
	gone    bool
	cancel  context.CancelFunc
	digests []digest.Digest
}

// partPrefetchDownload is one blob a running job downloads: the job, and
// the offers that want the blob, which its hold will be for.
type partPrefetchDownload struct {
	job    *partPrefetchJob
	offers map[*partOffer]struct{}
}

// partPrefetchHold is one prefetched blob, held for the offers naming it.
type partPrefetchHold struct {
	bytes   int64
	release func(context.Context) error
	offers  map[*partOffer]struct{}
	expires time.Time
	// downloaded is set when prefetching downloaded the blob, rather than
	// holding one already in the content store.
	downloaded bool
}

// jobKey is the job's current key. Requires p.mu: a replacement passes the
// job to its new offer.
func (job *partPrefetchJob) jobKey() partPrefetchJobKey {
	return partPrefetchJobKey{offer: job.offer, lane: job.lane}
}

// partPrefetch returns the cache's prefetcher, starting it on first use, or
// nil when the cache is closing or its snapshot manager can't prefetch.
func (c *Cache) partPrefetch(ctx context.Context) *partPrefetcher {
	if p := c.partPrefetcher.Load(); p != nil {
		return p
	}
	snapshot, ok := c.snapshotManager.(contentPrefetcher)
	if !ok {
		return nil
	}
	importer, _ := c.snapshotManager.(chainAheadImporter)
	c.partPrefetchMu.Lock()
	defer c.partPrefetchMu.Unlock()
	if p := c.partPrefetcher.Load(); p != nil {
		return p
	}
	if c.closing.Load() {
		return nil
	}
	cfg := defaultPartPrefetchConfig()
	if c.partPrefetchConfig != nil {
		cfg = *c.partPrefetchConfig
	}
	// The prefetcher's work is the parts': a first use it makes, or a hold of
	// the graph lock, is named so (withCacheWork).
	base, cancel := context.WithCancel(withCacheWork(context.Background(), workPart))
	p := &partPrefetcher{cache: c, cfg: cfg, snapshot: snapshot, importer: importer, ctx: base, cancel: cancel, logger: slog.FromContext(ctx), wake: make(chan struct{}, 1), jobs: map[partPrefetchJobKey]*partPrefetchJob{}, outcomes: map[string]int64{}, holds: map[digest.Digest]*partPrefetchHold{}, fetching: map[digest.Digest]*partPrefetchDownload{}, changed: make(chan struct{}), consumed: map[digest.Digest]time.Time{}, aheads: map[*partOffer]*partPrefetchAhead{}, rows: map[*partOffer]sharedResultID{}, aheadBytes: map[digest.Digest]int64{}, aheadLayers: map[digest.Digest]int{}, plannedOffers: map[*partOffer]bool{}}
	p.cond = sync.NewCond(&p.mu)
	// The workers run planned offers; the janitor is the one more.
	p.wg.Add(cfg.workers + 1)
	for range cfg.workers {
		go p.workPlanned()
	}
	go p.expire()
	c.partPrefetcher.Store(p)
	return p
}

// closePartPrefetch stops prefetching and releases every hold.
func (c *Cache) closePartPrefetch() {
	c.partPrefetchMu.Lock()
	p := c.partPrefetcher.Load()
	c.partPrefetchMu.Unlock()
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
	p.mu.Lock()
	// A dropped hold was consumed, and counted as used already.
	for _, h := range p.holds {
		if h.downloaded {
			p.unread += h.bytes
		}
	}
	holds := append(slices.Collect(maps.Values(p.holds)), p.dropped...)
	p.holds, p.dropped = map[digest.Digest]*partPrefetchHold{}, nil
	p.pending = 0
	aheads := append(slices.Collect(maps.Values(p.aheads)), p.droppedAheads...)
	p.aheads, p.droppedAheads = map[*partOffer]*partPrefetchAhead{}, nil
	p.aheadLayers = map[digest.Digest]int{}
	p.mu.Unlock()
	for _, h := range holds {
		_ = h.release(context.Background())
	}
	for _, a := range aheads {
		a.release(context.Background())
	}
}

// release lets go of an import ahead's snapshots, if it finished.
func (a *partPrefetchAhead) release(ctx context.Context) {
	if a.ref != nil {
		_ = a.ref.Release(ctx)
		a.ref = nil
	}
}

// partOfferPlanned queues a planned offer (PlanPartFetch) in the prefetcher's
// planned queue: its blobs download in the order the plan fires, and its chain
// is imported as they land, so that its install finds its layers unpacked.
// It never blocks.
func (c *Cache) partOfferPlanned(ctx context.Context, row *sharedResult, key string, offer *partOffer) {
	p := c.partPrefetch(ctx)
	if p == nil || offer == nil || offer.imageLayers() {
		return
	}
	var wanted [partPrefetchLanes]bool
	var size int64
	for _, layer := range offer.layers {
		wanted[p.cfg.lane(layer.layer.Descriptor.Size)] = true
		size += layer.layer.Descriptor.Size
	}
	var jobs []*partPrefetchJob
	now := time.Now()
	for lane := range partPrefetchLanes {
		if !wanted[lane] {
			continue
		}
		jobs = append(jobs, &partPrefetchJob{row: row.id, key: key, offer: offer, address: offer.held.Address, lane: lane, planned: now, size: size})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.plannedOffers[offer] {
		return
	}
	p.plannedOffers[offer] = true
	p.rows[offer] = row.id
	for _, job := range jobs {
		p.jobs[job.jobKey()] = job
		p.planned = append(p.planned, job)
	}
	// A blob already held for the offer starts its import now.
	p.checkAheadLocked(offer)
	p.changedLocked()
	p.cond.Broadcast()
}

// workPlanned runs the planned queue until the prefetcher closes: each time,
// every queued job of the first planned offer, without waiting for the
// offer's import, which runs as its blobs land.
func (p *partPrefetcher) workPlanned() {
	defer p.wg.Done()
	_, unlabel := wcprof.WithCPUKind(p.ctx, wcprof.CPUKindFetch)
	defer unlabel()
	for {
		p.mu.Lock()
		for !p.closed && len(p.planned) == 0 {
			p.cond.Wait()
		}
		if p.closed {
			p.mu.Unlock()
			return
		}
		offer := p.planned[0].offer
		var jobs, rest []*partPrefetchJob
		for _, job := range p.planned {
			if job.offer == offer {
				jobs = append(jobs, job)
			} else {
				rest = append(rest, job)
			}
		}
		p.planned = rest
		p.mu.Unlock()
		p.runAhead(jobs)
	}
}

// partOfferGone notes that the cache retired offer: the blobs held or
// downloading only for it are released, and its job stops unless another
// offer wants one of its downloads. Requires egraphMu; never blocks.
func (c *Cache) partOfferGone(offer *partOffer) {
	p := c.partPrefetcher.Load()
	if p == nil || offer == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.goneLocked(offer, nil)
}

// goneLocked drops offer's interest in every blob, except those keep names,
// which next inherits instead, and stops its job unless another offer still
// wants one of its downloads.
func (p *partPrefetcher) goneLocked(offer *partOffer, next *partOffer, keep ...digest.Digest) {
	kept := func(d digest.Digest) bool {
		return next != nil && slices.Contains(keep, d)
	}
	idle := false
	for d, h := range p.holds {
		if _, ok := h.offers[offer]; !ok {
			continue
		}
		delete(h.offers, offer)
		if kept(d) {
			h.offers[next] = struct{}{}
		}
		idle = idle || len(h.offers) == 0
	}
	// The jobs whose downloads may have lost their last interest.
	affected := map[*partPrefetchJob]struct{}{}
	for d, download := range p.fetching {
		if _, ok := download.offers[offer]; !ok {
			continue
		}
		delete(download.offers, offer)
		if kept(d) {
			download.offers[next] = struct{}{}
		}
		affected[download.job] = struct{}{}
	}
	for lane := range partPrefetchLanes {
		if job := p.jobs[partPrefetchJobKey{offer: offer, lane: lane}]; job != nil {
			job.gone = true
			affected[job] = struct{}{}
		}
	}
	for job := range affected {
		p.cancelUnwantedLocked(job)
	}
	p.changedLocked()
	delete(p.rows, offer)
	delete(p.plannedOffers, offer)
	if a := p.aheads[offer]; a != nil {
		p.dropAheadLocked(a)
		idle = true
	}
	if idle {
		p.wakeLocked()
	}
}

// dropAheadLocked takes a out of aheads, for the janitor to release.
func (p *partPrefetcher) dropAheadLocked(a *partPrefetchAhead) {
	p.removeAheadLocked(a)
	a.gone = true
	a.cancel()
	p.droppedAheads = append(p.droppedAheads, a)
}

// addAheadLocked puts a in aheads under offer.
func (p *partPrefetcher) addAheadLocked(offer *partOffer, a *partPrefetchAhead) {
	a.offer = offer
	p.aheads[offer] = a
	for _, d := range a.layers {
		p.aheadLayers[d]++
	}
}

// removeAheadLocked takes a out of aheads, if it is there, and stops
// counting the layers of its chain that no other import ahead holds,
// whichever import unpacked them: an install of them later unpacks them
// again.
func (p *partPrefetcher) removeAheadLocked(a *partPrefetchAhead) {
	if p.aheads[a.offer] != a {
		return
	}
	delete(p.aheads, a.offer)
	for _, d := range a.layers {
		if p.aheadLayers[d]--; p.aheadLayers[d] == 0 {
			delete(p.aheadLayers, d)
			delete(p.aheadBytes, d)
		}
	}
}

// cancelUnwantedLocked stops a running job none of whose downloads any
// offer still wants. The coordinator keeps a download an install joined.
func (p *partPrefetcher) cancelUnwantedLocked(job *partPrefetchJob) {
	if job.cancel == nil {
		return
	}
	for _, d := range job.digests {
		if download := p.fetching[d]; download != nil && download.job == job && len(download.offers) > 0 {
			return
		}
	}
	job.cancel()
}

// changedLocked lets the imports ahead waiting for a blob look again.
func (p *partPrefetcher) changedLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *partPrefetcher) wakeLocked() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// partOfferReplaced notes that next replaced old. With the same meaning,
// only the addresses changed: old's job, its interests and its holds pass to
// next, and a queued job takes next's addresses. Otherwise old is gone, and
// next inherits only its interest in the blobs both chains name; a plan of
// next queues its job. Requires egraphMu; never blocks.
func (c *Cache) partOfferReplaced(old, next *partOffer) {
	p := c.partPrefetcher.Load()
	if p == nil || old == nil || next == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !old.sameMeaning(next.layeredOffer) {
		var shared []digest.Digest
		for _, layer := range next.layers {
			shared = append(shared, layer.layer.Descriptor.Digest)
		}
		p.goneLocked(old, next, shared...)
		return
	}
	for lane := range partPrefetchLanes {
		oldKey, nextKey := partPrefetchJobKey{offer: old, lane: lane}, partPrefetchJobKey{offer: next, lane: lane}
		if job := p.jobs[oldKey]; job != nil && p.jobs[nextKey] == nil {
			delete(p.jobs, oldKey)
			// A queued job runs with the replacement's fresh addresses.
			job.offer = next
			p.jobs[nextKey] = job
		}
	}
	for _, h := range p.holds {
		if _, ok := h.offers[old]; ok {
			delete(h.offers, old)
			h.offers[next] = struct{}{}
		}
	}
	if row, ok := p.rows[old]; ok {
		delete(p.rows, old)
		p.rows[next] = row
	}
	if a := p.aheads[old]; a != nil && p.aheads[next] == nil {
		delete(p.aheads, old)
		a.offer = next
		p.aheads[next] = a
	}
	if p.plannedOffers[old] {
		delete(p.plannedOffers, old)
		p.plannedOffers[next] = true
	}
	for _, download := range p.fetching {
		if _, ok := download.offers[old]; ok {
			delete(download.offers, old)
			download.offers[next] = struct{}{}
		}
	}
}

// PartPrefetchCounts is what prefetching has done since the cache started:
// its jobs by outcome, and the bytes of the blobs it downloaded by what
// became of them. A blob counts in Used, Unread or Held as it lands, and in
// Fetched once its job ends.
type PartPrefetchCounts struct {
	// Jobs counts the jobs by outcome, as their lines log it, and the jobs
	// that found every blob of their lane held already ("held"), which log
	// no line.
	Jobs map[string]int64
	// Fetched is the bytes prefetching downloaded.
	Fetched int64
	// Used is the part of them an install then used.
	Used int64
	// Unread is the part released without an install using it: no offer
	// wanted it any more, or its time to be held passed.
	Unread int64
	// Held is the part still held, unread so far.
	Held int64
	// Demand is the bytes installs downloaded themselves, which no
	// prefetch had brought. It counts with or without prefetching, and
	// counts no image offer's layers, which an install reads from the
	// engine's image store.
	//
	// Used / (Used + Demand) estimates the share of the bytes installs
	// needed that prefetching had brought. It is an estimate for two
	// reasons: a blob an install downloads and a planned job then joins
	// can count in both Demand and Used, and Demand counts the bytes the
	// provider read, which for a pack is the pack's, while Used counts the
	// blobs' sizes.
	Demand int64
}

// PartPrefetchCounts returns what prefetching has done since the cache
// started, and the bytes its installs downloaded themselves; the prefetch
// counts are zero when it never started.
func (c *Cache) PartPrefetchCounts() PartPrefetchCounts {
	counts := PartPrefetchCounts{Jobs: map[string]int64{}, Demand: c.partDemandBytes.Load()}
	p := c.partPrefetcher.Load()
	if p == nil {
		return counts
	}
	p.countMu.Lock()
	maps.Copy(counts.Jobs, p.outcomes)
	counts.Fetched = p.fetched
	p.countMu.Unlock()
	p.mu.Lock()
	counts.Used, counts.Unread = p.used, p.unread
	for _, h := range p.holds {
		if h.downloaded {
			counts.Held += h.bytes
		}
	}
	p.mu.Unlock()
	return counts
}

// partPrefetcherLockIdent names the prefetcher's lock in profiles.
const partPrefetcherLockIdent = "dagql.partPrefetcher.mu"

// partPrefetchConsumed notes that an install pinned layers' blobs: their
// holds are released, whichever offers they were for, since the installed
// snapshot owns the content now.
func (c *Cache) partPrefetchConsumed(ctx context.Context, layers []snapshots.ExportLayer) {
	p := c.partPrefetcher.Load()
	if p == nil {
		return
	}
	wcprof.Lock(ctx, &p.mu, partPrefetcherLockIdent)
	now := time.Now()
	idle := false
	var used int64
	usedLayers := 0
	for _, layer := range layers {
		d := layer.Descriptor.Digest
		if b, ok := p.aheadBytes[d]; ok {
			delete(p.aheadBytes, d)
			used += b
			usedLayers++
		}
		if h := p.holds[d]; h != nil {
			// Out of holds at once, so no job can take it up again; the
			// janitor releases its lease outside the mutex.
			delete(p.holds, d)
			if h.downloaded {
				p.used += h.bytes
			}
			p.dropped = append(p.dropped, h)
			idle = true
		} else if _, ok := p.fetching[d]; ok {
			p.consumed[d] = now
		}
	}
	if idle {
		p.wakeLocked()
	}
	p.mu.Unlock()
	if usedLayers > 0 {
		p.logger.Info("remote cache part ahead used", "layers", usedLayers, "unpacked", used)
	}
}

// partPrefetchHeld counts the layers whose blob prefetching holds or is
// fetching, and reports whether the plan names admitted, the offer an install
// was admitted with. A cache that never prefetched planned nothing. An offer
// replaced or retired since its admission is no longer named.
func (c *Cache) partPrefetchHeld(ctx context.Context, layers []snapshots.ExportLayer, admitted *partOffer) (n int, planned bool) {
	p := c.partPrefetcher.Load()
	if p == nil {
		return 0, false
	}
	wcprof.Lock(ctx, &p.mu, partPrefetcherLockIdent)
	defer p.mu.Unlock()
	planned = admitted != nil && p.plannedOffers[admitted]
	for _, layer := range layers {
		d := layer.Descriptor.Digest
		_, fetching := p.fetching[d]
		if p.holds[d] != nil || fetching {
			n++
		}
	}
	return n, planned
}

// runAhead runs a planned offer's jobs, one after another. They share one
// demand, so that the offer's expired addresses renew once.
func (p *partPrefetcher) runAhead(jobs []*partPrefetchJob) {
	if len(jobs) > 0 {
		target := clonePartAddress(jobs[0].address)
		demand := &PartDemandState{target: target, started: time.Now()}
		for _, job := range jobs {
			job.demand = demand
		}
	}
	for _, job := range jobs {
		p.mu.Lock()
		if job.gone {
			delete(p.jobs, job.jobKey())
			p.mu.Unlock()
			continue
		}
		ctx, cancel := context.WithCancel(p.ctx)
		job.cancel = cancel
		p.mu.Unlock()
		p.run(ctx, job)
		cancel()
		p.mu.Lock()
		if key := job.jobKey(); p.jobs[key] == job {
			delete(p.jobs, key)
		}
		p.changedLocked()
		p.mu.Unlock()
	}
}

// run prefetches the blobs of one job's lane that no hold has yet.
func (p *partPrefetcher) run(ctx context.Context, job *partPrefetchJob) {
	start := time.Now()
	c := p.cache
	if p.testRunStart != nil {
		p.testRunStart()
	}
	// The job's offer is read under egraphMu, which a replacement holds to
	// pass the job on, so the row and the job agree.
	readHold := c.readGraphAs(workPart)
	p.mu.Lock()
	offer := job.offer
	p.mu.Unlock()
	row := c.resultsByID[job.row]
	current := row != nil && row.partOfferLocked(job.key) == offer
	installed := false
	if current {
		if gate := row.writerGate(); gate != nil {
			gate.mu.Lock()
			installed = gate.outputs.get(job.key).phase != PartPending
			gate.mu.Unlock()
		}
	}
	readHold.Unlock()
	switch {
	case !current:
		p.log(job, "offer_gone", 0, 0, nil, time.Since(start), nil)
		return
	case installed:
		p.log(job, "installed", 0, 0, nil, time.Since(start), nil)
		return
	}

	if p.testAfterValidate != nil {
		p.testAfterValidate()
	}
	now := time.Now()
	var wanted []ocispecs.Descriptor
	var need int64
	// expired is set when a blob's address cannot be used; coming, when
	// another job is downloading a blob the job would otherwise hold.
	expired, coming := false, false
	p.mu.Lock()
	// A retirement since the validation registers nothing: interests are
	// registered under the mutex goneLocked takes, after this check.
	if job.gone {
		p.mu.Unlock()
		p.log(job, "offer_gone", 0, 0, nil, time.Since(start), nil)
		return
	}
	offer = job.offer
	// A job renews a blob's expired address as it reads the blob, when the
	// offer has a renewal key; it says which blobs it skips.
	renews := offer.held.Chain.RenewalKey != ""
	var skipped []string
	for _, layer := range offer.layers {
		desc := layer.layer.Descriptor
		if p.cfg.lane(desc.Size) != job.lane {
			continue
		}
		address, ok := offer.held.Chain.Addresses[desc.Digest]
		switch use := blobAddressUsability(address, ok, now); {
		case use == blobAddressMissing && renews:
		case use != blobAddressUsable:
			expired = true
			why := "its address is not HTTP(S)"
			if use == blobAddressMissing {
				why = "its address is expired or missing, and the offer has no renewal key"
			}
			skipped = append(skipped, fmt.Sprintf("blob %s: %s", desc.Digest, why))
			continue
		}
		if h := p.holds[desc.Digest]; h != nil {
			h.offers[offer] = struct{}{}
			continue
		}
		if download := p.fetching[desc.Digest]; download != nil {
			// Another job downloads it: its hold will be for this offer too.
			download.offers[offer] = struct{}{}
			coming = true
			continue
		}
		wanted = append(wanted, desc)
		need += desc.Size
	}
	// Logged outside the mutex, once the job's outcome is known or not.
	defer func() {
		for _, why := range skipped {
			p.log(job, "skipped_expired", 0, 0, nil, 0, errors.New(why))
		}
	}()
	if len(wanted) == 0 {
		p.checkAheadLocked(offer)
		p.mu.Unlock()
		switch {
		case expired:
			p.log(job, "skipped_expired", 0, 0, nil, time.Since(start), nil)
		case !coming:
			// Every blob of the lane is held already: no line, but counted.
			p.count("held", 0)
		}
		// Otherwise another job downloads the blobs not held: nothing to
		// log or count for this one.
		return
	}
	p.pending += need
	// The disk check counts every running job's unwritten bytes, not only
	// this one's: they all fill the same disk.
	pending := p.pending
	for _, desc := range wanted {
		p.fetching[desc.Digest] = &partPrefetchDownload{job: job, offers: map[*partOffer]struct{}{offer: {}}}
		job.digests = append(job.digests, desc.Digest)
	}
	// A blob it skipped, its address expired, is no longer coming.
	p.changedLocked()
	p.mu.Unlock()
	if !c.partPrefetchRoom(pending) {
		p.mu.Lock()
		p.pending -= need
		for _, desc := range wanted {
			delete(p.fetching, desc.Digest)
		}
		p.changedLocked()
		p.mu.Unlock()
		p.log(job, "skipped_room", 0, 0, nil, time.Since(start), nil)
		return
	}

	blobs, bytes, stats, failure := p.fetch(ctx, job, offer.record(), wanted)
	outcome := "done"
	if failure != nil {
		outcome = "error"
		p.mu.Lock()
		if job.gone || p.closed {
			outcome, failure = "offer_gone", nil
		}
		p.mu.Unlock()
	}
	p.log(job, outcome, blobs, bytes, stats, time.Since(start), failure)
}

// fetch downloads job's wanted blobs, which run registered, and settles
// each. The large lane downloads the blobs in order, each starting once the
// one before it has made its last request (a blob on parallel ranges: once
// that request has its response), with the job's requests in flight bounded
// by largeRequests, or partStreams when none is set: a slow body at a blob's
// end leaves the other streams to the next blob. The small lane downloads up to
// smallStreams at once. After a failure, no blob starts, nor does one that
// no offer wants any more. stats counts the job's requests and their time to
// first byte, as an install's do; nil for a provider that isn't HTTP's. A
// canceled job can leave a download an install joined running on, so its
// line can miss requests, those still awaiting headers when it was logged
// among them: only a done job's counts are complete.
func (p *partPrefetcher) fetch(ctx context.Context, job *partPrefetchJob, record PersistedPartOffer, wanted []ocispecs.Descriptor) (blobs int, bytes int64, stats *partInstallStats, failure error) {
	// A job's reads may renew an expired address, which takes a demand to
	// hold the renewal: its offer's, set by runAhead.
	provider := p.cache.PartContentSource().Provider(ctx, record, job.demand)
	if parts, ok := provider.(*partContentProvider); ok {
		stats = &partInstallStats{}
		parts.stats = stats
	}
	streams := 1
	if job.lane == partPrefetchSmall && p.cfg.smallStreams > 1 {
		streams = p.cfg.smallStreams
	}
	if packs, ok := provider.(snapshots.PackProvider); ok && streams > 1 {
		wanted = firstOfEachRead(wanted, packs)
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
		// frees lets the next blob start, by blob.
		frees = map[digest.Digest]func(){}
	)
	if parts, ok := provider.(*partContentProvider); ok && job.lane == partPrefetchLarge {
		requests := p.cfg.largeRequests
		if requests <= 0 {
			requests = partStreams
		}
		parts.requests = semaphore.NewWeighted(int64(requests))
		parts.claimed = func(d digest.Digest) {
			mu.Lock()
			free := frees[d]
			mu.Unlock()
			if free != nil {
				free()
			}
		}
	}
	slots := make(chan struct{}, streams)
	for _, desc := range wanted {
		slots <- struct{}{}
		free := sync.OnceFunc(func() { <-slots })
		mu.Lock()
		frees[desc.Digest] = free
		mu.Unlock()
		wg.Go(func() {
			defer free()
			mu.Lock()
			failed := failure != nil
			mu.Unlock()
			var release func(context.Context) error
			fetched, held := false, false
			var err error
			if !failed && p.wanted(job, desc.Digest) {
				release, fetched, err = p.snapshot.PrefetchContent(ctx, desc, provider, p.cfg.ttl)
				// A job's chain is imported ahead from holds: a blob already
				// stored is held too, so that its import ahead finds it.
				if err == nil && !fetched {
					release, held, err = p.snapshot.HoldContent(ctx, desc, p.cfg.ttl)
				}
			}
			mu.Lock()
			if err != nil && failure == nil {
				failure = err
			}
			if fetched {
				blobs++
				bytes += desc.Size
			}
			mu.Unlock()
			if release = p.settle(job, desc, release, fetched || held, fetched); release != nil {
				_ = release(context.WithoutCancel(ctx))
			}
		})
	}
	wg.Wait()
	return blobs, bytes, stats, failure
}

// firstOfEachRead orders descs so that the first blob of each read of the
// blob store comes before the second of any, each part in the order given. A
// blob in a pack comes with the pack's other blobs, one read, so a job that
// starts a pack's blobs one after another has few reads in flight, and the
// engine's pack reads sit idle: with the first blob of each pack first, the
// blobs in flight are different reads, and the later blobs of a pack find it
// read already.
func firstOfEachRead(descs []ocispecs.Descriptor, packs snapshots.PackProvider) []ocispecs.Descriptor {
	read := map[digest.Digest]bool{}
	first := make([]ocispecs.Descriptor, 0, len(descs))
	var later []ocispecs.Descriptor
	for _, desc := range descs {
		if id, ok := packs.PackOf(desc.Digest); ok {
			if read[id] {
				later = append(later, desc)
				continue
			}
			read[id] = true
		}
		first = append(first, desc)
	}
	return append(first, later...)
}

// wanted reports whether an offer still wants job's download of d.
func (p *partPrefetcher) wanted(job *partPrefetchJob, d digest.Digest) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	download := p.fetching[d]
	return download != nil && download.job == job && len(download.offers) > 0
}

// settle ends desc's download for job: a fetched blob becomes a hold for the
// offers that still want it, unless none does, it was consumed meanwhile or
// prefetching closed. It returns the release to run, outside the mutex, for
// a blob that isn't held. downloaded says whether the job downloaded the
// blob, which the counts take as used if an install consumed it meanwhile,
// and as unread if it isn't held.
func (p *partPrefetcher) settle(job *partPrefetchJob, desc ocispecs.Descriptor, release func(context.Context) error, fetched, downloaded bool) func(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending -= desc.Size
	var offers map[*partOffer]struct{}
	if download := p.fetching[desc.Digest]; download != nil {
		offers = download.offers
	}
	delete(p.fetching, desc.Digest)
	p.changedLocked()
	// The settled download may have been the last one an offer wanted.
	p.cancelUnwantedLocked(job)
	_, consumed := p.consumed[desc.Digest]
	delete(p.consumed, desc.Digest)
	if !fetched || len(offers) == 0 || consumed || p.closed {
		switch {
		case downloaded && consumed:
			p.used += desc.Size
		case downloaded:
			p.unread += desc.Size
		}
		return release
	}
	p.holds[desc.Digest] = &partPrefetchHold{bytes: desc.Size, release: release, offers: offers, expires: job.planned.Add(p.cfg.ttl), downloaded: downloaded}
	for offer := range offers {
		p.checkAheadLocked(offer)
	}
	return nil
}

// checkAheadLocked starts importing offer's chain ahead of demand once one
// of its blobs is held for it, unless it is imported or importing already, or
// no plan named it: only a planned offer is imported ahead. Requires p.mu.
func (p *partPrefetcher) checkAheadLocked(offer *partOffer) {
	if p.importer == nil || p.closed || p.aheads[offer] != nil || !p.plannedOffers[offer] {
		return
	}
	layers := offer.layers
	expires := time.Time{}
	for _, layer := range layers {
		h := p.holds[layer.layer.Descriptor.Digest]
		if h == nil {
			continue
		}
		if _, ok := h.offers[offer]; !ok {
			continue
		}
		if expires.IsZero() || h.expires.Before(expires) {
			expires = h.expires
		}
	}
	if expires.IsZero() {
		return
	}
	ctx, cancel := context.WithCancel(p.ctx)
	a := &partPrefetchAhead{cancel: cancel, expires: expires}
	for _, layer := range layers {
		a.layers = append(a.layers, layer.layer.Descriptor.Digest)
	}
	p.addAheadLocked(offer, a)
	p.wg.Add(1)
	go p.importAhead(ctx, offer, p.rows[offer], a)
}

// importAhead imports offer's chain, which unpacks each layer the engine
// doesn't have yet as soon as its blob is held, and keeps the import until a
// is dropped. It downloads nothing itself: a blob whose download isn't coming
// for the offer leaves the chain to its install. The engine's disk must have
// room for at least the chain's compressed bytes, beyond the bytes running
// jobs have yet to write.
func (p *partPrefetcher) importAhead(ctx context.Context, offer *partOffer, row sharedResultID, a *partPrefetchAhead) {
	defer p.wg.Done()
	ctx, unlabel := wcprof.WithCPUKind(ctx, wcprof.CPUKindFetch)
	defer unlabel()
	start := time.Now()
	var size int64
	for _, layer := range offer.layers {
		size += layer.layer.Descriptor.Size
	}
	var (
		ref     snapshots.ImmutableRef
		err     error
		timing  snapshots.ImportTiming
		outcome = "done"
		// unpacked and applied count the layers this import applied
		// itself, each recorded before another import can reuse it.
		mu       sync.Mutex
		unpacked int64
		applied  int
	)
	chain := &snapshots.ExportChain{
		Layers: offer.chainLayers(),
		Await: func(ctx context.Context, desc ocispecs.Descriptor) error {
			return p.awaitBlob(ctx, a, desc)
		},
		Timing: &timing,
		Applied: func(ctx context.Context, desc ocispecs.Descriptor, snapshotID string) {
			size, err := p.importer.SnapshotUsage(ctx, snapshotID)
			if err != nil {
				return
			}
			p.mu.Lock()
			if !a.gone {
				p.aheadBytes[desc.Digest] = size
			}
			p.mu.Unlock()
			mu.Lock()
			unpacked += size
			applied++
			mu.Unlock()
		},
	}
	p.mu.Lock()
	need := p.pending + size
	p.mu.Unlock()
	if !p.cache.partPrefetchRoom(need) {
		outcome = "skipped_room"
	} else {
		if ref, err = p.importer.ImportChain(ctx, chain); errors.Is(err, errPartPrefetchNotComing) {
			outcome = "not_prefetched"
		} else if err != nil {
			outcome = "error"
		}
	}
	p.mu.Lock()
	keep := ref != nil && !a.gone && !p.closed
	if keep {
		a.ref = ref
	} else {
		p.removeAheadLocked(a)
	}
	if a.gone && outcome != "skipped_room" {
		outcome, err = "offer_gone", nil
	}
	p.mu.Unlock()
	if ref != nil && !keep {
		_ = ref.Release(context.WithoutCancel(ctx))
	}
	mu.Lock()
	defer mu.Unlock()
	args := []any{
		"entry", uint64(row),
		"output", offer.held.Address.OutputPath.String(),
		"part", string(offer.held.Address.Part),
		"outcome", outcome,
		"layers", len(offer.layers),
		"unpacked_layers", applied,
		"unpacked", unpacked,
		"apply", timing.Apply,
		"duration", time.Since(start),
	}
	if err != nil {
		args = append(args, "error", err.Error())
	}
	p.logger.Info("remote cache part applied ahead", args...)
}

// aheadComingLocked reports whether a download of desc's blob is coming for
// a's import ahead, while it is in aheads. Requires p.mu.
func (p *partPrefetcher) aheadComingLocked(a *partPrefetchAhead, desc ocispecs.Descriptor) bool {
	return p.aheads[a.offer] == a && p.comingLocked(a.offer, desc)
}

// errPartPrefetchNotComing stops an import ahead that needs a blob no
// download is coming for.
var errPartPrefetchNotComing = errors.New("no prefetch of the blob is coming")

// awaitBlob waits until desc's blob is held, which puts it in the content
// store, for a's import. It gives up once no download of it is coming for
// a's offer: none runs for the offer, and the offer's job in desc's lane is
// neither queued nor yet to register its downloads.
func (p *partPrefetcher) awaitBlob(ctx context.Context, a *partPrefetchAhead, desc ocispecs.Descriptor) error {
	for {
		p.mu.Lock()
		if p.holds[desc.Digest] != nil {
			p.mu.Unlock()
			return nil
		}
		coming := p.aheadComingLocked(a, desc)
		var why string
		if !coming {
			why = p.notComingLocked(a.offer, desc)
		}
		changed := p.changed
		p.mu.Unlock()
		if !coming {
			return fmt.Errorf("%w: %s (%s)", errPartPrefetchNotComing, desc.Digest, why)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// notComingLocked says why no download of desc's blob is coming for offer,
// for the import ahead's line: whether a download of it runs and for whom,
// and the state of offer's job in its lane. Requires p.mu.
func (p *partPrefetcher) notComingLocked(offer *partOffer, desc ocispecs.Descriptor) string {
	download := "no download"
	if d := p.fetching[desc.Digest]; d != nil {
		_, ours := d.offers[offer]
		download = fmt.Sprintf("a download for %d offers, this one's: %t", len(d.offers), ours)
	}
	job := "no job"
	if j := p.jobs[partPrefetchJobKey{offer: offer, lane: p.cfg.lane(desc.Size)}]; j != nil {
		job = fmt.Sprintf("job gone %t, registered %t", j.gone, j.digests != nil)
	}
	return download + "; " + job
}

// comingLocked reports whether a download of desc's blob is coming for
// offer. Requires p.mu.
func (p *partPrefetcher) comingLocked(offer *partOffer, desc ocispecs.Descriptor) bool {
	if download := p.fetching[desc.Digest]; download != nil {
		if _, ok := download.offers[offer]; ok {
			return true
		}
	}
	job := p.jobs[partPrefetchJobKey{offer: offer, lane: p.cfg.lane(desc.Size)}]
	return job != nil && !job.gone && job.digests == nil
}

// expire releases the holds whose offers are all gone or whose TTL passed.
func (p *partPrefetcher) expire() {
	defer p.wg.Done()
	interval := p.cfg.ttl / 4
	if interval < time.Second {
		interval = time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-tick.C:
		case <-p.wake:
		}
		p.releaseIdle(time.Now())
	}
}

// releaseIdle releases the holds no live offer names, or whose TTL passed.
func (p *partPrefetcher) releaseIdle(now time.Time) {
	p.mu.Lock()
	idle := p.dropped
	p.dropped = nil
	for d, h := range p.holds {
		if len(h.offers) == 0 || !now.Before(h.expires) {
			idle = append(idle, h)
			delete(p.holds, d)
			if h.downloaded {
				p.unread += h.bytes
			}
		}
	}
	for d, at := range p.consumed {
		if now.Sub(at) > p.cfg.ttl {
			delete(p.consumed, d)
		}
	}
	for _, a := range p.aheads {
		if !now.Before(a.expires) {
			p.dropAheadLocked(a)
		}
	}
	aheads := p.droppedAheads
	p.droppedAheads = nil
	p.mu.Unlock()
	for _, h := range idle {
		_ = h.release(context.WithoutCancel(p.ctx))
	}
	for _, a := range aheads {
		a.release(context.WithoutCancel(p.ctx))
	}
}

// count counts a job's outcome and the bytes it downloaded.
func (p *partPrefetcher) count(outcome string, bytes int64) {
	p.countMu.Lock()
	p.outcomes[outcome]++
	p.fetched += bytes
	p.countMu.Unlock()
}

func (p *partPrefetcher) log(job *partPrefetchJob, outcome string, blobs int, bytes int64, stats *partInstallStats, duration time.Duration, err error) {
	// requests and ttfb are the job's content requests and their summed wait
	// for response headers, and idle_max the longest any of them waited
	// without progress, as an install's line gives them: with bytes and the
	// lane, the store's time to first byte by blob size.
	p.count(outcome, bytes)
	var requests int64
	var ttfb, idleMax time.Duration
	if stats != nil {
		requests, ttfb, idleMax = stats.requests.Load(), time.Duration(stats.ttfb.Load()), time.Duration(stats.idleMax.Load())
	}
	args := []any{
		"entry", uint64(job.row),
		"output", job.address.OutputPath.String(),
		"part", string(job.address.Part),
		"lane", job.lane.String(),
		"chain_bytes", job.size,
		"outcome", outcome,
		"blobs", blobs,
		"bytes", bytes,
		"requests", requests,
		"ttfb", ttfb,
		"idle_max", idleMax,
		"duration", duration,
		"lead", time.Since(job.planned),
	}
	if err != nil {
		args = append(args, "error", err.Error())
	}
	p.logger.Info("remote cache part prefetched", args...)
}
