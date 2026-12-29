package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
)

type PartReadiness uint8

const (
	PartRunnable PartReadiness = iota
	PartDownloadable
	PartReady
)

type PartDescriptor struct {
	Family        string
	Address       PersistedPartAddress
	Value         *SnapshotValue
	Absent        bool
	SnapshotID    string
	DependencyIDs []uint64
}
type PartProbe struct {
	Descriptor                                         PartDescriptor
	LocalComplete, RestoreOnly, HasLazyOperation, Busy bool
	// Copies marks a part the value's step doesn't make: the group that
	// fills it runs none of the step (LazyOperationRoute.Copies), or it is
	// its receiver's (PartDelegation).
	Copies        bool
	DescriptorRev uint64
	OutputRev     OutputRevision
	OfferRev      uint64
}

// PersistedPartDescriber is pure: it neither loads references nor opens storage.
type PersistedPartDescriber interface {
	DescribeParts(PersistedPayloadVisit) ([]PartProbe, error)
}

// PersistedPartsDescriber is implemented by persisted objects that describe
// their parts from their live value, without encoding it. ok is false when the
// value can't be described without its encoding; the encoding is then
// described instead. An error is the error encoding or describing the
// encoding would return.
type PersistedPartsDescriber interface {
	DescribePersistedParts(context.Context, *PersistEncodeContext) (desc PersistedPartsDescription, ok bool, err error)
}

// PersistedPartsDescription is what an object's encoding says of its parts:
// the descriptors of the parts its family's PersistedPartDescriber reports
// locally complete, and the snapshot links the encoding carries.
type PersistedPartsDescription struct {
	Complete      []PartDescriptor
	SnapshotLinks []PersistedSnapshotRefLink
}
type PartSourceLease struct {
	cache      *Cache
	source     *sharedResult
	sourceID   uint64
	offerOwner *offerOwner
	descriptor PartDescriptor
	target     PersistedPartAddress
	offer      *PersistedPartOffer
	readiness  PartReadiness
	route      CacheHitRoute
	offerRev   uint64
	delegation *partDelegationProof
	record     PersistedRecord
	version    capturedRowRevision
	facts      partSourceFacts
	lookup     partLookup
	sessionID  string
	// outside marks a source that held no value of the receiver's class when
	// it was selected, for a receiver that can differ: its part is another
	// execution's (cache_mixed_run.go).
	outside bool
	// admitted is the cache's offer the scan copied into offer, which
	// identifies it to the prefetcher. It holds nothing of the offer.
	admitted   *partOffer
	once       sync.Once
	releaseErr error
}

func (s *PartSourceLease) Descriptor() PartDescriptor {
	if s == nil {
		return PartDescriptor{}
	}
	raw, _ := json.Marshal(s.descriptor)
	var out PartDescriptor
	_ = json.Unmarshal(raw, &out)
	return out
}
func (s *PartSourceLease) Readiness() PartReadiness { return s.readiness }
func (s *PartSourceLease) Release(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		ctx = context.WithoutCancel(ctx)
		c := s.cache
		c.lockGraphForCtx(ctx, workPart)
		var queue collectionQueue
		if s.source != nil {
			queue, s.releaseErr = c.decrementIncomingOwnershipLocked(ctx, s.source, queue)
		}
		if s.offerOwner != nil {
			q, err := c.releaseOfferOwnerLocked(ctx, s.offerOwner)
			queue = append(queue, q...)
			s.releaseErr = errors.Join(s.releaseErr, err)
		}
		callbacks, err := c.collectUnownedResultsLocked(ctx, queue)
		c.egraphMu.Unlock()
		s.releaseErr = errors.Join(s.releaseErr, err, runOnReleaseFuncs(ctx, callbacks))
	})
	return s.releaseErr
}

type partLookup struct {
	frame     *ResultCall
	key, self digest.Digest
	inputs    []digest.Digest
	extras    []call.ExtraDigest
}

func (c *Cache) partLookupFor(row *sharedResult) (partLookup, error) {
	l := partLookup{frame: row.loadResultCall()}
	if l.frame == nil {
		return l, nil
	}
	var err error
	l.key, err = c.callKey(l.frame)
	if err != nil {
		return l, err
	}
	var refs []ResultCallStructuralInputRef
	l.self, refs, err = l.frame.selfDigestAndInputRefs(c)
	if err != nil {
		return l, err
	}
	for _, ref := range refs {
		d, err := ref.inputValue(c)
		if err != nil {
			return l, err
		}
		l.inputs = append(l.inputs, d)
	}
	l.extras = slices.Clone(l.frame.ExtraDigests)
	return l, nil
}

type partCandidate struct {
	row     *sharedResult
	route   CacheHitRoute
	facts   partSourceFacts
	record  PersistedRecord
	version capturedRowRevision
	probe   *PartProbe
	offer   *PersistedPartOffer
	owner   *offerOwner
	// unready is set when the row could not be captured in this scan. It has
	// no validated record, so nothing about it may be selected, its offer
	// included.
	unready bool
}
type partSourceFacts struct {
	payload, gate, offers, resources, ownership uint64
	expires                                     int64
}

func (c *Cache) partFactsLocked(row *sharedResult) partSourceFacts {
	f := partSourceFacts{offers: row.offerRevisionLocked(), resources: row.requiredSessionResourcesGen.Load(), ownership: row.dependencyOwnershipRevision, expires: row.expiresAtUnix}
	if gate := row.writerGate(); gate != nil {
		gate.mu.Lock()
		f.gate = gate.revision
		gate.mu.Unlock()
	}
	row.payloadMu.RLock()
	f.payload = row.payloadRevision
	row.payloadMu.RUnlock()
	return f
}

// This collector deliberately does not call or change ordinary early-return
// lookup helpers. Every route is collected before availability is ranked.
func (c *Cache) collectPartCandidatesLocked(receiver *sharedResult, l partLookup, sessionID string) []partCandidate {
	// The rows the receiver keeps (cache_row_holds.go) stay its sources past
	// their expiry.
	return c.collectPartCandidatesWithAdmissionLocked(receiver, l, func(row *sharedResult) bool {
		return c.sessionSatisfiesResourceRequirementsLocked(sessionID, row)
	}, receiver.keepsLocked()...)
}

// collectPartCandidatesWithAdmissionLocked returns the rows that may supply
// receiver's parts, of those allowed. kept are sources whose expiry doesn't
// count.
func (c *Cache) collectPartCandidatesWithAdmissionLocked(receiver *sharedResult, l partLookup, allowed func(*sharedResult) bool, kept ...*sharedResult) []partCandidate {
	now := c.clockNow().Unix()
	seen := map[sharedResultID]bool{}
	out := []partCandidate{}
	// Another run of a call that can differ holds another value, whose parts
	// are not the receiver's: only an entry of the receiver's value supplies
	// one. A receiver whose call was run again for a part no source of its
	// value has (runCallForPart) takes it from that run, and is closed for it
	// (cache_mixed_run.go). A closed entry lends a part only to what is closed
	// with it.
	sameValueOnly := len(receiver.unavailableParts) == 0 && receiver.loadResultCall().canDiffer()
	add := func(row *sharedResult, route CacheHitRoute) {
		if row == nil || seen[row.id] || c.resultsByID[row.id] != row {
			return
		}
		if row != receiver && sameValueOnly && !c.sharesClassLocked(receiver.id, row.id) {
			return
		}
		if row != receiver && !slices.Contains(kept, row) && row.expiresAtUnix != 0 && row.expiresAtUnix <= now {
			return
		}
		if row != receiver && mixedBeyond(row, receiver) {
			return
		}
		if !allowed(row) {
			return
		}
		seen[row.id] = true
		out = append(out, partCandidate{row: row, route: route})
	}
	add(receiver, CacheHitRouteRecipe)
	for _, row := range kept {
		add(row, CacheHitRouteDigest)
	}
	// An entry that took a run (cache_run_adoption.go) has its parts from the
	// entries of that value, which no digest or term of its own call need
	// reach.
	if receiver.runState == entryAdopted {
		var taken []*sharedResult
		for id := range c.classMembersLocked(receiver.id) {
			if row := c.servableCandidateLocked(id, now, nil); row != nil {
				taken = append(taken, row)
			}
		}
		slices.SortFunc(taken, compareSharedResults)
		for _, row := range taken {
			add(row, CacheHitRouteDigest)
		}
	}
	for _, row := range c.foundByDigestsLocked(now, l.key) {
		add(row, CacheHitRouteRecipe)
	}
	var extras []digest.Digest
	for _, extra := range l.extras {
		// A digest that only finds a result says nothing of what it holds, so
		// a result posted under it has no part of the receiver's.
		if !findsOnly(l.extras, extra.Digest) {
			extras = append(extras, extra.Digest)
		}
	}
	for _, row := range c.foundByDigestsLocked(now, extras...) {
		add(row, CacheHitRouteDigest)
	}
	if l.frame != nil {
		classes, _ := c.graph.Term(l.self, l.inputs, now)
		var structural []*sharedResult
		for _, class := range classes {
			for id := range c.entriesOfClassLocked(class) {
				if row := c.servableCandidateLocked(id, now, nil); row != nil {
					structural = append(structural, row)
				}
			}
		}
		slices.SortFunc(structural, compareSharedResults)
		for _, row := range structural {
			add(row, CacheHitRouteStructural)
		}
	}
	return out
}
func partSession(ctx context.Context) (string, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return "", err
	}
	if md.SessionID == "" {
		return "", fmt.Errorf("part acquisition requires a requesting session")
	}
	return md.SessionID, nil
}
func (c *Cache) offerAllowedLocked(session string, owner *offerOwner) bool {
	if session == "" || owner == nil || c.offerOwners[owner.id] != owner {
		return false
	}
	for _, dep := range owner.deps {
		if c.resultsByID[dep.id] != dep || !c.sessionSatisfiesResourceRequirementsLocked(session, dep) {
			return false
		}
	}
	return true
}
func (c *Cache) partResourceLeavesLocked(row *sharedResult) []uint64 {
	seen := map[sharedResultID]bool{}
	var ids []uint64
	var walk func(*sharedResult)
	walk = func(r *sharedResult) {
		if r == nil || seen[r.id] {
			return
		}
		seen[r.id] = true
		if r.sessionResourceHandle != "" {
			ids = append(ids, uint64(r.id))
		}
		for _, id := range r.deps {
			walk(c.resultsByID[id])
		}
	}
	walk(row)
	slices.Sort(ids)
	return ids
}
func (c *Cache) probePart(ctx context.Context, row *sharedResult, address PersistedPartAddress) (PersistedRecord, capturedRowRevision, *PartProbe, error) {
	var version capturedRowRevision
	record, err := c.capturePartRecord(ctx, row, row.imported, nil, &version)
	if err != nil {
		return record, version, nil, err
	}
	var probe *PartProbe
	key, _ := partAddressKey(address)
	err = walkTransferPayloads(&record.Envelope, record.Call, record.SnapshotLinks, func(f PersistedObjectFamily, v PersistedPayloadVisit) (json.RawMessage, error) {
		d, ok := f.Transfer.(PersistedPartDescriber)
		if !ok {
			return v.Payload, nil
		}
		probes, err := d.DescribeParts(v)
		if err != nil {
			return nil, err
		}
		for _, p := range probes {
			k, _ := partAddressKey(p.Descriptor.Address)
			if k == key {
				p.Descriptor.Family = f.Name
				p.DescriptorRev = version.payload.payloadRevision
				probe = &p
				break
			}
		}
		return v.Payload, nil
	})
	if err != nil {
		return record, version, nil, err
	}
	if err = version.check(row); err != nil {
		return record, version, nil, err
	}
	if gate := row.writerGate(); gate != nil {
		gate.mu.Lock()
		if probe != nil {
			state := gate.outputs.get(key)
			probe.Busy = state.phase == PartOutputInstalled
			for _, entry := range gate.groups {
				if group := entry.state; group.phase == LazyEvaluationRunning && containsPart(group.writeSet, address) {
					probe.Busy = true
				}
			}
			for _, writer := range gate.writers {
				if containsPart([]PersistedPartAddress{writer.address}, address) {
					probe.Busy = true
				}
			}
		}
		gate.mu.Unlock()
	}
	return record, version, probe, nil
}

func (c *Cache) AcquireEquivalentPartSource(ctx context.Context, receiver AnyResult, address PersistedPartAddress) (*PartSourceLease, error) {
	source, _, err := c.scanPartSources(ctx, receiver, address, partDemandFromContext(ctx))
	return source, err
}

// scanPartSources holds every candidate only for the metadata scan. A Ready
// selection retains its donor; an admitted chain retains only its offer owner.
//
//nolint:gocyclo // Candidate ranking interleaved with the graph lock; one pass keeps the facts it checks consistent.
func (c *Cache) scanPartSources(ctx context.Context, receiver AnyResult, address PersistedPartAddress, demand *PartDemandState) (source *PartSourceLease, _ []partCandidate, rerr error) {
	if _, err := partAddressKey(address); err != nil {
		return nil, nil, err
	}
	if receiver == nil || receiver.cacheSharedResult() == nil {
		return nil, nil, fmt.Errorf("part source: detached receiver")
	}
	session, err := partSession(ctx)
	if err != nil {
		return nil, nil, err
	}
	row := receiver.cacheSharedResult()
	lookup, err := c.partLookupFor(row)
	if err != nil {
		return nil, nil, err
	}
	key, _ := partAddressKey(address)
	wcprof.Lock(ctx, &row.partGateCell().scanMu, "dagql.partGate.scanMu")
	defer row.partGateCell().scanMu.Unlock()
	c.lockGraphForCtx(ctx, workPart)
	candidates := c.collectPartCandidatesLocked(row, lookup, session)
	held := 0
	defer func() {
		for i := range candidates[:held] {
			candidate := &candidates[i]
			s := &PartSourceLease{cache: c, source: candidate.row, offerOwner: candidate.owner}
			rerr = errors.Join(rerr, s.Release(ctx))
		}
		// On error no ownership escapes, including a winner selected before
		// an unselected candidate's final-release callback failed.
		if rerr != nil {
			rerr = errors.Join(rerr, source.Release(ctx))
			source = nil
		}
	}()
	for i := range candidates {
		candidate := &candidates[i]
		candidate.facts = c.partFactsLocked(candidate.row)
		c.incrementIncomingOwnershipLocked(ctx, candidate.row)
		held++
		if offer := candidate.row.partOfferLocked(key); offer != nil && c.offerAllowedLocked(session, offer.owner) {
			copies, err := clonePartOffers([]PersistedPartOffer{offer.record()})
			if err != nil {
				c.egraphMu.Unlock()
				return nil, nil, err
			}
			candidate.offer = &copies[0]
			candidate.owner = offer.owner
			c.retainOfferOwnerLocked(offer.owner)
		}
	}
	c.egraphMu.Unlock()
	for i := range candidates {
		candidate := &candidates[i]
		candidate.record, candidate.version, candidate.probe, err = c.probePart(ctx, candidate.row, address)
		if errors.Is(err, ErrPersistStateNotReady) {
			// What holds the receiver is another capture or a sibling part's
			// publication, which concurrent demands of one row make ordinary
			// and which ends soon: scan again. Another row can stay unready
			// for as long as its own evaluation runs, so it is passed over.
			if candidate.row == row {
				return nil, nil, partRefusedBy("scan: receiver not ready", err)
			}
			candidate.record, candidate.version, candidate.probe, candidate.unready = PersistedRecord{}, capturedRowRevision{}, nil, true
			continue
		}
		if err != nil {
			return nil, nil, err
		}
	}
	// An own completed descriptor is final even if its storage has disappeared.
	best := -1
	rank := PartRunnable
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.unready {
			continue
		}
		p := candidate.probe
		r := PartRunnable
		if p != nil && p.LocalComplete && !p.Busy {
			r = PartReady
		} else if candidate.offer != nil && (candidate.row == row || c.PartContentSource().Available(*candidate.offer, time.Now())) && (demand == nil || !demand.exhausted(candidate.row.id, address, candidate.offer, candidate.facts.offers)) {
			r = PartDownloadable
		}
		if p != nil && candidate.row == row && p.LocalComplete {
			if p.Busy {
				return nil, candidates, partRefused("scan: own part complete but busy")
			}
			best = i
			rank = PartReady
			break
		}
		if r > rank {
			best = i
			rank = r
		}
	}
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.probe != nil {
			if err := candidate.version.check(candidate.row); err != nil {
				return nil, candidates, candidate.version.changed("scan: candidate version", candidate.row)
			}
		}
	}
	c.lockGraphForCtx(ctx, workPart)
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.facts != c.partFactsLocked(candidate.row) || !c.sessionSatisfiesResourceRequirementsLocked(session, candidate.row) {
			c.egraphMu.Unlock()
			return nil, candidates, partRefused("scan: candidate facts or session")
		}
	}
	demand.noteBusyDonor(best < 0 && demand != nil && c.passedBusyDonorLocked(row, candidates))
	if best < 0 {
		c.egraphMu.Unlock()
		return nil, candidates, nil
	}
	selected := &candidates[best]
	eligible := false
	for _, current := range c.collectPartCandidatesLocked(row, lookup, session) {
		if current.row == selected.row {
			eligible = true
			break
		}
	}
	if !eligible {
		c.egraphMu.Unlock()
		return nil, candidates, partRefused("scan: selected row no longer a candidate")
	}
	source = &PartSourceLease{cache: c, sourceID: uint64(selected.row.id), target: clonePartAddress(address), readiness: rank, route: selected.route, record: selected.record, version: selected.version, facts: selected.facts, lookup: lookup, sessionID: session, offerRev: selected.facts.offers}
	// Entries of a step that follows from its inputs hold one value by that
	// declaration, whatever their classes say.
	source.outside = selected.row != row && row.loadResultCall().canDiffer() && !c.sharesClassLocked(row.id, selected.row.id)
	if rank == PartReady {
		source.source = selected.row
		selected.row = nil
		source.descriptor = selected.probe.Descriptor
		source.descriptor.DependencyIDs = append(source.descriptor.DependencyIDs, c.partResourceLeavesLocked(source.source)...)
		slices.Sort(source.descriptor.DependencyIDs)
		source.descriptor.DependencyIDs = slices.Compact(source.descriptor.DependencyIDs)
	} else {
		if !c.offerAllowedLocked(session, selected.owner) {
			c.egraphMu.Unlock()
			return nil, candidates, partRefused("scan: offer owner not allowed")
		}
		source.offerOwner = selected.owner
		selected.owner = nil
		source.offer = selected.offer
		source.admitted = selected.row.partOfferLocked(key)
		source.descriptor = PartDescriptor{Address: clonePartAddress(selected.offer.Address), Value: &selected.offer.Value, DependencyIDs: nil}
		if selected.probe != nil {
			source.descriptor.Family = selected.probe.Descriptor.Family
		}
		for _, svc := range selected.offer.Value.Services {
			source.descriptor.DependencyIDs = append(source.descriptor.DependencyIDs, svc.ServiceResultID)
		}
		for _, dep := range source.offerOwner.deps {
			source.descriptor.DependencyIDs = append(source.descriptor.DependencyIDs, c.partResourceLeavesLocked(dep)...)
		}
		slices.Sort(source.descriptor.DependencyIDs)
		source.descriptor.DependencyIDs = slices.Compact(source.descriptor.DependencyIDs)
	}
	c.egraphMu.Unlock()
	return source, candidates, nil
}

var ErrPartReselect = errors.New("part sources changed; reselect")

// PartDemandState is one demand's runtime state. Its two sets have distinct
// keys: exhaustion by source, full address, content and admitted offer
// revision; renewal episodes by the demand's target address and blob digests.
type PartDemandState struct {
	mu               sync.Mutex
	target           PersistedPartAddress
	exhaustedContent map[string]struct{}
	failures         []partContentFailure
	// revision changes only on exhaustion; SourceCheck treats a change as stale.
	revision uint64
	renewals map[renewalEpisodeKey]*renewalEpisode
	// progress is what the progress rule has recorded for this demand.
	progress map[partProgressKey]partProgressSeen
	// started is when the demand began; an install logs its wait from here.
	started time.Time
	// busyDonor is set while the demand's last scan passed over a busy donor
	// (passedBusyDonorLocked), and donorWaits counts the times the demand has
	// waited for one.
	busyDonor  bool
	donorWaits uint64
}

// waitsForDonor reports whether the demand, about to run a step or a call for
// its receiver, should select a source again instead: its last scan passed over
// a busy donor. It waits for donors as many times as a reselect loop goes round
// before it warns, and then runs.
func (d *PartDemandState) waitsForDonor() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.busyDonor || d.donorWaits >= partReselectWarnAfter {
		return false
	}
	d.donorWaits++
	return true
}

func (d *PartDemandState) noteBusyDonor(busy bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.busyDonor = busy
}

// passedBusyDonorLocked reports whether a scan of candidates, which found
// receiver no source, passed over a row that holds its value and is busy for a
// moment, while receiver's own step has run: waiting for the row can spare
// running the step again (rerunsStepLocked). A row running its own step is not
// waited for: it is making another run. Requires egraphMu for writing.
func (c *Cache) passedBusyDonorLocked(receiver *sharedResult, candidates []partCandidate) bool {
	if !rerunsStepLocked(receiver) {
		return false
	}
	for _, candidate := range candidates {
		busy := candidate.unready || candidate.probe != nil && candidate.probe.LocalComplete && candidate.probe.Busy
		if busy && candidate.row != receiver && c.sharesClassLocked(receiver.id, candidate.row.id) && !candidate.row.writerGate().runningOwnStep() {
			return true
		}
	}
	return false
}

func partContentKey(id sharedResultID, address PersistedPartAddress, offer *PersistedPartOffer, revision uint64) string {
	raw, _ := json.Marshal(struct {
		ID       sharedResultID
		Address  PersistedPartAddress
		Value    SnapshotValue
		Layers   any
		Revision uint64
	}{id, address, offer.Value, offer.Chain.Layers, revision})
	return string(raw)
}
func (d *PartDemandState) exhausted(id sharedResultID, address PersistedPartAddress, offer *PersistedPartOffer, revision uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.exhaustedContent[partContentKey(id, address, offer, revision)]
	return ok
}

func (c *Cache) partSourceDependenciesLocked(source *PartSourceLease) []uint64 {
	ids := slices.Clone(source.descriptor.DependencyIDs)
	if source.offerOwner != nil {
		for _, dep := range source.offerOwner.deps {
			ids = append(ids, c.partResourceLeavesLocked(dep)...)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// Retry only a pure stale-observation result. A cleanup failure joined to a
// stale observation must reach the caller instead of being lost in a retry.
func partCanReselect(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !partCanReselect(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return partCanReselect(wrapped.Unwrap())
	}
	return err == ErrPartReselect || err == ErrPersistStateNotReady
}

func (c *Cache) partSourceReferenceAllowedLocked(source *PartSourceLease, dep *sharedResult) bool {
	return source.sessionID != "" && c.sessionSatisfiesResourceRequirementsLocked(source.sessionID, dep)
}
