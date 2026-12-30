package dagql

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/opencontainers/go-digest"
)

// A remote lookup asks the remote cache service for the Cloud's value of a
// call the cache missed. The miss only queues the call: the lookup that
// missed never waits, and the call runs as it would without the service.
// The integration takes the queued misses in batches; the service's answer
// sends what it has as merges and offers, which later calls can use.

// Accepted starting values for remote lookups.
const (
	// remoteLookupQueueCapacity bounds the misses waiting to be taken;
	// past it a miss is dropped and counted.
	remoteLookupQueueCapacity = 4096
	// remoteLookupAskedCapacity bounds the calls a connection remembers
	// asking for; past it the memory starts afresh.
	remoteLookupAskedCapacity = 1 << 16
	// remoteLookupMaxExtras bounds the extra digests a miss names.
	remoteLookupMaxExtras = 8
	// remoteLookupLogCapacity bounds the misses a connection keeps for
	// LateRemoteMisses. A full log drops the misses LateRemoteMisses has
	// returned, and then its oldest quarter: a merge that lands now is
	// late for recent misses far more than for old ones.
	remoteLookupLogCapacity = 1 << 14
)

// RemoteMiss is a call the cache missed, as a remote lookup names it: its K,
// then the extra digests the cache's own lookup tries, then its term, the self
// digest and input digests its structural lookup tries.
type RemoteMiss struct {
	Recipe digest.Digest
	// Key is what the service is asked by where that isn't Recipe: the call's
	// K, or its O where it takes an unbound input (cache_unbound.go).
	Key   digest.Digest
	Extra []digest.Digest
	Field string
	Self  digest.Digest
	// Inputs are the input digests of the term as this cache's own lookup
	// tried them.
	Inputs []digest.Digest
	// Named are the inputs as the service is asked by them.
	Named []LookupInput
	// At is when the lookup missed.
	At time.Time
	// OpID is the profile op of the call that missed, or 0 when the call isn't
	// recorded. The service's answer for the miss is recorded as a fact of it
	// (RecordRemoteLookupAnswer).
	OpID uint64
}

// Asked is what the service is asked the call by.
func (m RemoteMiss) Asked() digest.Digest {
	return cmp.Or(m.Key, m.Recipe)
}

// LookupInput is one input of a missed call, as the service matches it
// (deriveRemoteMiss).
type LookupInput = protocol.LookupInput

// remoteLookups is one bridge's lookup state. Its mutex is a leaf: it is
// never held while taking another lock.
type remoteLookups struct {
	// on is set while a connection serves lookups; a miss reads it without
	// the lock.
	on atomic.Bool

	mu     sync.Mutex
	closed bool
	// asked are the calls queued on this connection, by what they are asked
	// by (RemoteMiss.Asked), so a call is asked for once.
	asked   map[digest.Digest]struct{}
	queue   []RemoteMiss
	dropped uint64
	// missed are the misses queued on this connection, kept for
	// LateRemoteMisses in the order they were queued, each numbered by
	// missedSeq; generation counts the connections, so that a mark is never
	// made on a later connection's misses.
	missed     []loggedMiss
	missedSeq  uint64
	generation uint64
	// missedByDigest and missedBySelf index missed by what a lookup finds a
	// miss by: each miss's number under its recipe and extra digests, and
	// under its term's self digest. A part's late count asks them for the
	// misses its own entries can be found by (LateRemoteMisses). A trim
	// indexes the misses it keeps again.
	missedByDigest map[string][]uint64
	missedBySelf   map[digest.Digest][]uint64
	// trimmed counts the misses a full log dropped before any call returned
	// them, over every connection.
	trimmed uint64
	// notify holds a signal when misses were queued since the last take.
	notify chan struct{}
	// done closes when the bridge detaches.
	done chan struct{}
}

func (l *remoteLookups) init() {
	l.notify = make(chan struct{}, 1)
	l.done = make(chan struct{})
}

// StartRemoteLookups starts queuing the cache's misses for a connection that
// serves lookups, with nothing asked yet.
func (b *RemoteCacheBridge) StartRemoteLookups() {
	l := &b.lookups
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.asked = map[digest.Digest]struct{}{}
	l.queue, l.dropped = nil, 0
	l.missed, l.missedByDigest, l.missedBySelf = nil, nil, nil
	l.generation++
	l.on.Store(true)
}

// StopRemoteLookups stops queuing misses and drops the queued ones.
func (b *RemoteCacheBridge) StopRemoteLookups() {
	l := &b.lookups
	l.mu.Lock()
	defer l.mu.Unlock()
	l.on.Store(false)
	l.asked, l.queue, l.dropped = nil, nil, 0
	l.missed, l.missedByDigest, l.missedBySelf = nil, nil, nil
	l.generation++
}

// noteRemoteMiss queues a miss, unless its call was asked for already on this
// connection. A full queue drops it, and counts it. It returns what it did
// (telemetryattrs.CacheMissRemoteLookupAttr), or "" when no connection serves
// lookups.
func (b *RemoteCacheBridge) noteRemoteMiss(miss RemoteMiss) string {
	l := &b.lookups
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || !l.on.Load() {
		return ""
	}
	asked := miss.Asked()
	if _, ok := l.asked[asked]; ok {
		return telemetryattrs.CacheMissRemoteLookupAsked
	}
	if len(l.queue) >= remoteLookupQueueCapacity {
		l.dropped++
		return telemetryattrs.CacheMissRemoteLookupDropped
	}
	if len(l.asked) >= remoteLookupAskedCapacity {
		clear(l.asked)
	}
	l.asked[asked] = struct{}{}
	l.queue = append(l.queue, miss)
	if len(l.missed) >= remoteLookupLogCapacity {
		l.trimMissedLocked()
	}
	l.missedSeq++
	l.missed = append(l.missed, loggedMiss{miss: miss, seq: l.missedSeq})
	l.indexMissLocked(miss, l.missedSeq)
	select {
	case l.notify <- struct{}{}:
	default:
	}
	return telemetryattrs.CacheMissRemoteLookupQueued
}

// TakeRemoteMisses waits for queued misses and takes at most limit of them.
// Once one is queued, it waits up to linger for limit to be. dropped counts the
// misses the full queue refused since the last take. Only the integration's
// consumer takes.
func (b *RemoteCacheBridge) TakeRemoteMisses(ctx context.Context, limit int, linger time.Duration) (misses []RemoteMiss, dropped uint64, err error) {
	l := &b.lookups
	// A limit below 1 takes one miss.
	if limit < 1 {
		limit = 1
	}
	// until is when the lingering for the queued misses ends; zero while
	// none is queued.
	var until time.Time
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, 0, ErrRemoteCacheBridgeClosed
		}
		n := len(l.queue)
		switch {
		case n == 0:
			until = time.Time{}
		case until.IsZero():
			until = time.Now().Add(linger)
		}
		if n >= limit || (n > 0 && !time.Now().Before(until)) {
			misses = slices.Clone(l.queue[:min(limit, n)])
			l.queue = slices.Delete(l.queue, 0, len(misses))
			dropped, l.dropped = l.dropped, 0
			l.mu.Unlock()
			return misses, dropped, nil
		}
		l.mu.Unlock()
		stop := func() bool { return false }
		var lingered <-chan time.Time
		if n > 0 {
			timer := time.NewTimer(time.Until(until))
			lingered = timer.C
			stop = timer.Stop
		}
		select {
		case <-l.notify:
		case <-lingered:
		case <-l.done:
			err = ErrRemoteCacheBridgeClosed
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
		stop()
		if err != nil {
			return nil, 0, err
		}
	}
}

// close refuses later use, and wakes the consumer.
func (l *remoteLookups) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	l.on.Store(false)
	l.asked, l.queue = nil, nil
	close(l.done)
}

// remoteMissBridge returns the bridge a miss of req is queued on, or nil when
// it is asked of no one: no connection serves lookups, or telemetry doesn't
// report the call (CacheReported). The service learns calls only from what
// telemetry reports, so it can't know any other.
func (c *Cache) remoteMissBridge(req *CallRequest) *RemoteCacheBridge {
	b := c.partContentSource.attachedBridge()
	if b == nil || !b.lookups.on.Load() || req.ListItem || !req.CacheReported {
		return nil
	}
	return b
}

// missInputDigestsLocked returns digests of the class of each input of a missed
// call's term: the input's own first, then the labeled digests of the class,
// such as a content digest, at most maxClassDigests. A call made over a
// value whose recipe no other engine has, such as a directory of a changed
// tree, is still found by the content the value shares with theirs. Requires
// egraphMu.
func (c *Cache) missInputDigestsLocked(inputs []digest.Digest) [][]digest.Digest {
	out := make([][]digest.Digest, len(inputs))
	// The inputs' names share one array, sized for all of them before it is
	// filled, so a call over a thousand inputs misses under the graph lock
	// with a few allocations rather than thousands.
	extras := make([][]call.ExtraDigest, len(inputs))
	size := len(inputs)
	for i, input := range inputs {
		if class := c.classOfDigestLocked(input.String()); class != 0 {
			extras[i] = c.labeledDigestsOfClassLocked(class)
			size += min(len(extras[i]), maxClassDigests-1)
		}
	}
	all := make([]digest.Digest, 0, size)
	for i, input := range inputs {
		first := len(all)
		all = append(all, input)
		for _, extra := range rankedExtraDigests(extras[i]) {
			if len(all)-first == maxClassDigests {
				break
			}
			if extra.Digest != "" && !slices.Contains(all[first:], extra.Digest) {
				all = append(all, extra.Digest)
			}
		}
		out[i] = all[first:len(all):len(all)]
	}
	return out
}

// nameMissLocked puts into out the class digests of the inputs of a missed
// call's term (missInputDigestsLocked), when out isn't nil and the miss is asked
// of the service (remoteMissBridge). Requires egraphMu.
func (c *Cache) nameMissLocked(req *CallRequest, inputs []digest.Digest, out *[][]digest.Digest) {
	if out != nil && c.remoteMissBridge(req) != nil {
		*out = c.missInputDigestsLocked(inputs)
	}
}

// noteRemoteMiss queues a call's lookup miss for the remote cache service
// (remoteMissBridge). It returns what it did (RemoteLookup*), or "". self and
// inputs are the term the lookup tried, over refs, and classes the class
// digests of the inputs, as the lookup that missed read them (nameMissLocked),
// or nil, as for a hit that turned into a miss after its lookup. It runs after
// the call joined or started a run, with no lock held. opID is the call's
// profile op, 0 when it isn't recorded.
//
// A call keyed to its session, one of its clients or itself
// (ResultCall.SessionBound) names that key in its recipe and in its term,
// so no other session can have it by either, and no other engine. Only an
// extra digest, such as the content digest of a call loaded from its ID,
// can find another engine's value of it: without one, nothing is asked
// (ResultCall.onlyItsSessionMatches).
func (c *Cache) noteRemoteMiss(ctx context.Context, req *CallRequest, recipe, self digest.Digest, inputs []digest.Digest, refs []ResultCallStructuralInputRef, classes [][]digest.Digest, opID uint64) string {
	b := c.remoteMissBridge(req)
	if b == nil || recipe == "" {
		return ""
	}
	if req.ResultCall.onlyItsSessionMatches() {
		return ""
	}
	miss := RemoteMiss{Recipe: recipe, Field: req.ResultCall.Field, Self: self, Inputs: inputs, At: time.Now(), OpID: opID}
	for _, extra := range req.ResultCall.ExtraDigests {
		if len(miss.Extra) == remoteLookupMaxExtras {
			break
		}
		if extra.Digest != "" {
			miss.Extra = append(miss.Extra, extra.Digest)
		}
	}
	// A call that can't be named so is still asked for, by its recipe and
	// extra digests. Its term goes with its inputs or not at all.
	if err := c.nameRemoteMiss(ctx, req.ResultCall, refs, classes, &miss); err != nil {
		slog.WarnContext(ctx, "name a missed call for the remote cache", "field", miss.Field, "error", err)
		miss.Key, miss.Named, miss.Self = "", nil, ""
	}
	return b.noteRemoteMiss(miss)
}

// nameRemoteMiss names miss as the service is asked by it: the call frame by
// its K, or by its O where it takes an unbound input, and each of its inputs,
// refs, by its V or O and then the other digests of its class, from
// classes. All are derived in one walk, so that they name the same runs, and
// over renamed steps (whileRenamed): an entry can have taken a run since the
// lookup derived its key.
func (c *Cache) nameRemoteMiss(ctx context.Context, frame *ResultCall, refs []ResultCallStructuralInputRef, classes [][]digest.Digest, miss *RemoteMiss) error {
	return c.whileRenamed(ctx, func() error {
		return c.deriveRemoteMiss(frame, refs, classes, miss)
	})
}

// deriveRemoteMiss is one naming of miss (nameRemoteMiss).
func (c *Cache) deriveRemoteMiss(frame *ResultCall, refs []ResultCallStructuralInputRef, classes [][]digest.Digest, miss *RemoteMiss) error {
	walk := c.newOpenWalk()
	miss.Key, miss.Named = "", nil
	call := &keyDerivation{c: c, open: true, walk: walk}
	named, err := call.of(frame)
	if err != nil {
		return err
	}
	if named != miss.Recipe {
		miss.Key = named
	}
	if len(refs) == 0 {
		return nil
	}
	miss.Named = make([]LookupInput, len(refs))
	for i, ref := range refs {
		derivation := &keyDerivation{c: c, open: true, walk: walk}
		resolve := derivation.ofRef
		if ref.Code {
			resolve = derivation.codeOfRef
		}
		name, err := ref.digestBy(resolve)
		if err != nil {
			return err
		}
		digests := []digest.Digest{name}
		if i < len(classes) {
			// The class's own digest of the input, first, is this cache's.
			for _, other := range classes[i][1:] {
				if other != name {
					digests = append(digests, other)
				}
			}
		}
		miss.Named[i] = LookupInput{Digests: digests, Unbound: derivation.unbound}
	}
	return nil
}

// loggedMiss is a miss kept for LateRemoteMisses: its number on the
// connection, and whether a call has returned it.
type loggedMiss struct {
	miss  RemoteMiss
	seq   uint64
	found bool
}

// trimMissedLocked makes room in a full miss log: it drops the misses
// already returned, then, while the log is still over three quarters full,
// its oldest quarter, and indexes the misses it keeps again.
func (l *remoteLookups) trimMissedLocked() {
	kept := slices.DeleteFunc(l.missed, func(m loggedMiss) bool { return m.found })
	if len(kept) > remoteLookupLogCapacity*3/4 {
		kept = slices.Delete(kept, 0, remoteLookupLogCapacity/4)
		l.trimmed += remoteLookupLogCapacity / 4
	}
	l.missed = kept
	clear(l.missedByDigest)
	clear(l.missedBySelf)
	for _, m := range l.missed {
		l.indexMissLocked(m.miss, m.seq)
	}
}

// indexMissLocked indexes the logged miss numbered seq by its recipe and
// extra digests, and by its term's self digest when it names one.
func (l *remoteLookups) indexMissLocked(miss RemoteMiss, seq uint64) {
	if l.missedByDigest == nil {
		l.missedByDigest = map[string][]uint64{}
		l.missedBySelf = map[digest.Digest][]uint64{}
	}
	l.missedByDigest[miss.Recipe.String()] = append(l.missedByDigest[miss.Recipe.String()], seq)
	for _, extra := range miss.Extra {
		l.missedByDigest[extra.String()] = append(l.missedByDigest[extra.String()], seq)
	}
	if miss.Self != "" {
		l.missedBySelf[miss.Self] = append(l.missedBySelf[miss.Self], seq)
	}
}

// loggedLocked returns the logged miss numbered seq, or nil once a trim has
// dropped it.
func (l *remoteLookups) loggedLocked(seq uint64) *loggedMiss {
	i, ok := slices.BinarySearchFunc(l.missed, seq, func(e loggedMiss, seq uint64) int { return cmp.Compare(e.seq, seq) })
	if !ok {
		return nil
	}
	return &l.missed[i]
}

// LateRemoteMisses returns the misses queued on the current connection
// before before, that no earlier call returned, whose lookup now finds one
// of entries, by the cache's entry numbers: by the class of its recipe or of
// one of its extra digests, or by its term, as the service resolves a
// lookup. It is how a merge that landed late is counted: the entries are the
// ones it landed on, and a miss it returns is a call that missed before the
// merge would have served it. A miss whose recipe the connection had already
// asked for, or that a full queue dropped, isn't kept, and a full log drops
// the oldest (remoteLookupLogCapacity), so misses older than the log are
// never counted. Of the misses kept it is an upper bound: an entry found by
// digest or term is counted without the session checks a real lookup makes,
// so a result the missed session couldn't have used, such as one needing a
// secret it lacks, still counts.
//
// It asks for the misses entries can be found by, not every miss for every
// entry. It notes the log's last miss, then, in one hold of the graph lock,
// walks the classes of the entries and takes from the log's indexes the
// misses under their digests and their terms' self digests, and makes again
// the term of each miss that only its term could find (lateMissCandidates).
// So a count costs what its part costs, however many misses the connection
// logged.
func (c *Cache) LateRemoteMisses(before time.Time, entries map[uint64]struct{}) []RemoteMiss {
	b := c.partContentSource.attachedBridge()
	if b == nil || len(entries) == 0 {
		return nil
	}
	l := &b.lookups
	l.mu.Lock()
	generation, last, logged := l.generation, l.missedSeq, len(l.missed)
	l.mu.Unlock()
	if logged == 0 {
		return nil
	}
	late := c.lateMissCandidates(l, before, generation, last, entries)
	if len(late) == 0 {
		return nil
	}
	if c.testBetweenLateMissHolds != nil {
		c.testBetweenLateMissHolds()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.generation != generation {
		return nil
	}
	// The log may have been trimmed meanwhile, and a call made meanwhile
	// may have returned some of them: each is found by its number.
	var returned []RemoteMiss
	for _, m := range late {
		if logged := l.loggedLocked(m.seq); logged != nil && !logged.found {
			logged.found = true
			returned = append(returned, m.miss)
		}
	}
	return returned
}

// lateMissCandidates returns, in the order they were logged, the misses of
// the log's connection generation, numbered up to last, queued before
// before and not yet returned, whose lookup finds one of entries: read in
// one hold of the graph lock. A lookup by a digest finds the entries of its
// class (EquivalentEntries), and a lookup by a term the entries of the
// classes its terms are outputs of (TermEntries), so it walks the classes of
// the live ones of entries, taking from the log's indexes, in a hold of the
// log's lock, the misses under those classes' digests and under their
// terms' self digests. A miss found by a self digest is found if its term,
// made again from its inputs' classes, is one of those terms.
func (c *Cache) lateMissCandidates(l *remoteLookups, before time.Time, generation, last uint64, entries map[uint64]struct{}) []loggedMiss {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	classes := make(map[eqClassID]struct{}, len(entries))
	for number := range entries {
		id := sharedResultID(number)
		if c.resultsByID[id] == nil {
			continue
		}
		if class := c.classOfEntryLocked(id); class != 0 {
			classes[class] = struct{}{}
		}
	}
	if len(classes) == 0 {
		return nil
	}
	var late, byTerm []loggedMiss
	// terms are the digests of the classes' terms whose self digest some
	// logged miss names, and selves those self digests.
	terms := map[string]struct{}{}
	selves := map[digest.Digest]struct{}{}
	l.mu.Lock()
	if l.generation == generation {
		open := func(seq uint64) (loggedMiss, bool) {
			if seq > last {
				return loggedMiss{}, false
			}
			if m := l.loggedLocked(seq); m != nil && !m.found && m.miss.At.Before(before) {
				return *m, true
			}
			return loggedMiss{}, false
		}
		for class := range classes {
			for dig := range c.digestsOfClassLocked(class) {
				for _, seq := range l.missedByDigest[dig] {
					if m, ok := open(seq); ok {
						late = append(late, m)
					}
				}
			}
			for term := range c.termsOfClassLocked(class) {
				seqs := l.missedBySelf[term.Self]
				if len(seqs) == 0 {
					continue
				}
				terms[termDigest(term)] = struct{}{}
				if _, ok := selves[term.Self]; ok {
					continue
				}
				selves[term.Self] = struct{}{}
				for _, seq := range seqs {
					if m, ok := open(seq); ok {
						byTerm = append(byTerm, m)
					}
				}
			}
		}
	}
	l.mu.Unlock()
	for _, m := range byTerm {
		ids, missing := c.termInputClassesLocked(m.miss.Inputs)
		if missing >= 0 {
			continue
		}
		if _, ok := terms[calcEgraphTermDigest(m.miss.Self, ids)]; ok {
			late = append(late, m)
		}
	}
	// A miss can be found by more than one digest, term or both.
	slices.SortFunc(late, func(a, b loggedMiss) int { return cmp.Compare(a.seq, b.seq) })
	return slices.CompactFunc(late, func(a, b loggedMiss) bool { return a.seq == b.seq })
}

// TrimmedRemoteMisses returns how many misses a full log dropped before
// LateRemoteMisses could count them, over the bridge's connections: the
// misses the late count never saw.
func (c *Cache) TrimmedRemoteMisses() uint64 {
	b := c.partContentSource.attachedBridge()
	if b == nil {
		return 0
	}
	b.lookups.mu.Lock()
	defer b.lookups.mu.Unlock()
	return b.lookups.trimmed
}
