package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	set "github.com/hashicorp/go-set/v3"
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/slog"
)

// This file is how a call joins a run of another execution scope: another
// session, or another world of its own session (executionScope). It says foreign
// of a caller of either.
//
// A call of another world of the run's session joins it as a call of the run's own
// scope does: it finds the run by its key and its concurrency key, and has the
// run's result or its failure. It differs in that the run can release it: once
// the run's resolver reads something of its world, or to break a cycle of waits.
// The rest of this comment is about the calls of other sessions.
//
// A call that misses the cache and finds no run of its own session to join can
// wait on a running call of another session that is the same call: the one with
// its key, or the one whose term is its term. A run is found by its key or by
// its self digest, which is its call's field and arguments without the results
// it takes as inputs, and a call that finds a run by its self digest joins it
// only if its term is the run's term, as both stand when the call looks. The
// join is the cache's own decision, made early. The waiter checks what a cache
// hit would check, as far as it can be known before the run ends, and the run
// makes the rest of the decision for it, with the ordinary selection and claim
// of a hit, when its result is published.
//
// A run takes callers of other sessions only if it is a shared run: the caller
// that started it set CallRequest.CrossSessionJoin, and its concurrency key is
// its session, so nothing narrower than the session decides who may share it.
// Other runs keep joining only the calls that have their exact concurrency key.

// errRunOwnCall tells a caller that waited on a run of another scope that the
// run has no result for it. The caller runs the call itself, in a run of its
// own scope (getOrInitCallTakingOver).
var errRunOwnCall = errors.New("the run it joined has no result for it")

// maxSharedJoinChecks bounds how often one call looks for a shared run to
// join. A look releases callsMu to check the run under the graph lock, and the
// runs can change meanwhile.
const maxSharedJoinChecks = 3

// The reasons a foreign waiter is released to run its call itself, as the
// engine counts them.
const (
	sharedReleaseRunFailed         = "run_failed"
	sharedReleaseProducerClosed    = "producer_closed"
	sharedReleasePublicationFailed = "publication_failed"
	sharedReleaseNotUsable         = "not_usable"
	sharedReleaseRecheckFailed     = "recheck_failed"
	// The reasons a foreign waiter is released while the run goes on: the run's
	// resolver read something of its world, which is not the waiter's, the run's
	// result became its producer's session's own, the run borrowed session
	// resources the waiter's session lacks, or the run's resolver declined reuse
	// of its result.
	sharedReleaseObserved      = "observed"
	sharedReleaseSessionBound  = "session_bound"
	sharedReleaseBorrowed      = "borrowed"
	sharedReleaseReuseDeclined = "reuse_declined"
)

// requestIdentity is what a call's cache lookup derived from its request.
type requestIdentity struct {
	// key is the call's K, and ownKey its key over the names its inputs were
	// made with, where it has one (callKeys).
	key       digest.Digest
	ownKey    digest.Digest
	self      digest.Digest
	inputs    []digest.Digest
	inputRefs []ResultCallStructuralInputRef
}

// foreignWaiter is a caller of another execution scope that waits on a run.
type foreignWaiter struct {
	sessionID string
	// otherSession is whether the waiter's session is not the run's. The run then
	// decides for the waiter when it publishes, and the waiter follows the run's
	// telemetry: ctx, req, identity, deciding, decision and runCopy are for that,
	// and unset in any other waiter.
	otherSession bool
	// ctx is the context of the waiter's call, which the run reads only to see
	// that the waiter is still there before it decides for it.
	ctx context.Context
	// req is the waiter's request as the run reads it to decide for the waiter: a
	// copy, with a copy of the cache evidence carrier, so that the run never
	// touches what the waiter's own caller owns.
	req      *CallRequest
	identity requestIdentity
	// compared is how many of the run's lookups the waiter has compared with its
	// workspace's lock (compareLookups). Only the waiter's own goroutine reads it.
	compared int
	joinedAt time.Time
	// waited is how long the waiter waited on the run: from joinedAt to the end of
	// its wait, which is before it stops its copy of the run's telemetry. The
	// waiter's own goroutine sets it, once, before it reads it.
	waited time.Duration

	// left is set under callsMu when the waiter stops waiting.
	left bool

	// releasedByDecline is set under callsMu when the run's resolver declines reuse
	// of its result (DeclineReuse), in the hold that wakes the waiter through
	// reuseDeclinedCh. From then the waiter waits on nothing that the run does, so
	// it counts for nothing in the wait graph (activeForeign), and no exclusion
	// claims it and closes excluded (excludeForeignLocked): the waiter then has one
	// reason to stop, and runs its call itself as every caller the decline released
	// does.
	releasedByDecline bool

	// excluded is closed, and excludedBy says why, when the run learns while it
	// goes on that its result is not for the waiter's scope: the waiter stops
	// waiting and runs its call itself. Both are set under callsMu, by
	// excludeForeignLocked, and not once the run has begun to decide for the waiter
	// (deciding): the decision, which is the cache's own, is then the waiter's
	// outcome.
	excluded   chan struct{}
	excludedBy string
	deciding   bool

	// joinSeq orders the joins of the cache, so that the newest of several waits
	// can be told (checkJoinCycleLocked). Set under callsMu.
	joinSeq uint64

	// decision is made by the run before it wakes its waiters, and read by the
	// waiter once it is woken.
	decision foreignDecision

	// runCopy is the waiter's copy of the run's telemetry, which the run cuts
	// when it excludes the waiter. Set under callsMu, once the waiter follows
	// the run.
	runCopy RunTelemetryCopy
}

// foreignDecision is what a run decided for a foreign waiter when it published.
type foreignDecision struct {
	// hit is the entry the waiter may use, claimed for its session, if found. It
	// is not found when the cache holds nothing the waiter may use.
	hit   claimedHit
	found bool
	// joined is whether hit is the run's own result. Otherwise another entry won
	// the selection, and the waiter has an ordinary hit.
	joined bool
	// err is why the waiter's own claim failed, which is the waiter's to return.
	err error
}

// sharedCandidate is a shared run that a call may join.
type sharedCandidate struct {
	oc *ongoingCall
	// bySelf is whether the run was found by its self digest and not its key. Its
	// term then has to be the call's term.
	bySelf bool
	// borrowed is how many results the run's resolver had borrowed session
	// resources through when the candidate was checked. A join made after more
	// are borrowed is checked again.
	borrowed int
}

// unionRequiredResources adds what res requires to the set into, which it may
// return as it is or as a new set.
func unionRequiredResources(into *set.TreeSet[SessionResourceHandle], res *sharedResult) *set.TreeSet[SessionResourceHandle] {
	if res == nil || res.requiredSessionResources == nil || res.requiredSessionResources.Empty() {
		return into
	}
	if into == nil {
		return res.requiredSessionResources.Copy()
	}
	return into.Union(res.requiredSessionResources).(*set.TreeSet[SessionResourceHandle])
}

// frameResultIDs returns the ids of the cached results that a call's frame
// refers to: its receiver, its module, and the results in its arguments and
// implicit inputs, following the recipes that those carry inline.
func frameResultIDs(frame *ResultCall) []sharedResultID {
	var (
		ids        []sharedResultID
		seenIDs    = map[sharedResultID]struct{}{}
		seenFrames = map[*ResultCall]struct{}{}
		walkFrame  func(*ResultCall)
		walkRef    func(*ResultCallRef)
		walkLit    func(*ResultCallLiteral)
	)
	walkRef = func(ref *ResultCallRef) {
		switch {
		case ref == nil:
		case ref.Call != nil:
			walkFrame(ref.Call)
		case ref.ResultID != 0:
			id := sharedResultID(ref.ResultID)
			if _, seen := seenIDs[id]; !seen {
				seenIDs[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	walkLit = func(lit *ResultCallLiteral) {
		if lit == nil {
			return
		}
		switch lit.Kind {
		case ResultCallLiteralKindResultRef:
			walkRef(lit.ResultRef)
		case ResultCallLiteralKindList:
			for _, item := range lit.ListItems {
				walkLit(item)
			}
		case ResultCallLiteralKindObject:
			for _, field := range lit.ObjectFields {
				if field != nil {
					walkLit(field.Value)
				}
			}
		}
	}
	walkFrame = func(f *ResultCall) {
		if f == nil {
			return
		}
		if _, seen := seenFrames[f]; seen {
			return
		}
		seenFrames[f] = struct{}{}
		walkRef(f.Receiver)
		if f.Module != nil {
			walkRef(f.Module.ResultRef)
		}
		for _, arg := range f.Args {
			if arg != nil {
				walkLit(arg.Value)
			}
		}
		for _, input := range f.ImplicitInputs {
			if input != nil {
				walkLit(input.Value)
			}
		}
	}
	walkFrame(frame)
	return ids
}

// sessionHoldsAll reports whether the session holds every session resource
// handle in required.
func (c *Cache) sessionHoldsAll(sessionID string, required *set.TreeSet[SessionResourceHandle]) bool {
	if required == nil || required.Empty() {
		return true
	}
	// The set is immutable once published (BindSessionResource replaces it), so
	// it can be read after sessionMu is dropped.
	c.sessionMu.Lock()
	available := c.sessionHandlesBySession[sessionID]
	c.sessionMu.Unlock()
	if available == nil {
		return false
	}
	return available.Subset(required)
}

// indexSharedRunLocked makes oc, the run of a call that takes callers of other
// sessions, findable by its key and by its self digest. The first run to take a
// key keeps it while it takes joins, and a run that finds its key taken stays
// findable by its self digest alone. A run takes over the key of a run that is
// its session's alone (sessionsAloneLocked). The runs of a self digest are in the
// order they started. callsMu must be held.
func (c *Cache) indexSharedRunLocked(oc *ongoingCall, id requestIdentity) {
	oc.sharedKey = id.key
	oc.termSelf = id.self
	oc.termInputs = id.inputs
	if c.sharedRunsByKey == nil {
		c.sharedRunsByKey = make(map[digest.Digest]*ongoingCall)
	}
	if c.sharedRunsBySelf == nil {
		c.sharedRunsBySelf = make(map[digest.Digest][]*ongoingCall)
	}
	if holder, taken := c.sharedRunsByKey[id.key]; !taken || c.sessionsAloneLocked(holder) {
		c.sharedRunsByKey[id.key] = oc
	}
	c.sharedRunsBySelf[id.self] = append(c.sharedRunsBySelf[id.self], oc)
}

// unindexSharedRunLocked takes oc out of the indexes of shared runs. callsMu
// must be held.
func (c *Cache) unindexSharedRunLocked(oc *ongoingCall) {
	if oc.sharedKey == "" {
		// The run was never indexed.
		return
	}
	if c.sharedRunsByKey[oc.sharedKey] == oc {
		delete(c.sharedRunsByKey, oc.sharedKey)
	}
	runs := c.sharedRunsBySelf[oc.termSelf]
	at := slices.Index(runs, oc)
	switch {
	case at < 0:
	case len(runs) == 1:
		delete(c.sharedRunsBySelf, oc.termSelf)
	default:
		c.sharedRunsBySelf[oc.termSelf] = slices.Delete(runs, at, at+1)
	}
}

// sessionsAloneLocked reports whether oc, a run of a call that takes callers of
// other sessions, takes no more of them. Its producer's session is closing: the
// work that needs that session stops, so a call that joined the run would wait
// for one that is likely to end in a failure. Or the session was tainted since
// the run started, and what it makes is its own (cache_mixed_run.go). Callers
// that joined before keep waiting. callsMu must be held.
func (c *Cache) sessionsAloneLocked(oc *ongoingCall) bool {
	return oc.clientScopeLease.SessionClosing() || c.sessionTainted(oc.producerSession)
}

// sharedRunIndexedLocked reports whether oc is findable in the indexes of
// shared runs, and takes joins: a run that is its session's alone stays in them
// until another run takes its key or it ends, but takes none. callsMu must be
// held.
func (c *Cache) sharedRunIndexedLocked(oc *ongoingCall) bool {
	return oc.sharedKey != "" && !c.sessionsAloneLocked(oc) &&
		slices.Contains(c.sharedRunsBySelf[oc.termSelf], oc)
}

// sharedCandidatesLocked returns the shared runs of other sessions that a call
// of the session may join: the one with its key first, then the runs with its
// self digest, oldest first. A call with no run of its self digest finds none
// and takes no lock but callsMu. callsMu must be held.
func (c *Cache) sharedCandidatesLocked(sessionID string, key, self digest.Digest) []sharedCandidate {
	var cands []sharedCandidate
	byKey := c.sharedRunsByKey[key]
	if c.takesJoinLocked(byKey, sessionID) {
		cands = append(cands, sharedCandidate{oc: byKey})
	}
	// Joins by the self digest are only across sessions: within one session, such
	// a join could make a call wait on itself where today it can't.
	for _, oc := range c.sharedRunsBySelf[self] {
		if oc != byKey && c.takesJoinLocked(oc, sessionID) {
			cands = append(cands, sharedCandidate{oc: oc, bySelf: true})
		}
	}
	return cands
}

// takesJoinLocked reports whether oc takes a join from a call of the session: it
// has not stopped taking joins, it is another session's, and it is not that
// session's alone. A nil run takes none. callsMu must be held.
func (c *Cache) takesJoinLocked(oc *ongoingCall, sessionID string) bool {
	return oc != nil && !oc.joinClosed && oc.producerSession != sessionID && !c.sessionsAloneLocked(oc)
}

// sharedCandidateUsableLocked reports whether a candidate that was checked is
// still one the call may join: the run still takes joins, which it does not once
// it is its session's alone, and it is still indexed. callsMu must be held.
func (c *Cache) sharedCandidateUsableLocked(sessionID string, cand *sharedCandidate, key, self digest.Digest) bool {
	oc := cand.oc
	if !c.takesJoinLocked(oc, sessionID) {
		return false
	}
	if cand.bySelf {
		if !slices.Contains(c.sharedRunsBySelf[self], oc) {
			return false
		}
	} else if c.sharedRunsByKey[key] != oc {
		return false
	}
	return len(oc.borrowed.load()) == cand.borrowed
}

// confirmSharedCandidates checks, with the graph read lock held for all of it,
// each run the call may join, and returns the first it may. It checks what a
// cache hit would check, as far as it can be known before the run ends:
//
//   - the session holds every session resource handle that the run's input
//     results require now, and that the results the run's resolver borrowed
//     session resources through require;
//   - a run found by its self digest is the call's own: its term and the call's
//     are the same as the classes of their inputs stand now
//     (termJoinHoldsLocked). No term is kept from the time the run started,
//     because joining classes moves an input to another class, and the cache
//     reuses the number of a freed class for a new one, so a kept term could
//     name no call, or other inputs. The call's own lookup would also have
//     stopped earlier, at an entry under its key or one of its extra digests, so
//     a call that has one does not join by its self digest.
//
// The classes of the call's inputs are read once, and only when a run found by
// its self digest is reached.
func (c *Cache) confirmSharedCandidates(ctx context.Context, sessionID string, req *CallRequest, id requestIdentity, cands []sharedCandidate) *sharedCandidate {
	read := c.lookupReadLockGraph(ctx)
	defer read.Unlock()
	nowUnix := c.clockNow().Unix()
	var (
		classes       []eqClassID
		mayJoinByTerm bool
		formed        bool
	)
	for i := range cands {
		cand := &cands[i]
		oc := cand.oc
		if cand.bySelf {
			if !formed {
				classes, mayJoinByTerm = c.callJoinClassesLocked(sessionID, req, id, nowUnix)
				formed = true
			}
			if !mayJoinByTerm || !c.termJoinHoldsLocked(classes, oc) {
				continue
			}
		}
		borrowed := oc.borrowed.load()
		cand.borrowed = len(borrowed)
		if !c.sessionHoldsAll(sessionID, c.requiredByRunLocked(oc, borrowed)) {
			continue
		}
		return cand
	}
	return nil
}

// callJoinClassesLocked is the classes that the inputs of a call that looks for
// a run to join by its self digest are in now: the call's term, with its self
// digest, which a run found by it has too. ok is false when the call may not
// join by its self digest, because its own digests find an entry or one of its
// inputs has no equivalence class. The caller holds the graph lock.
func (c *Cache) callJoinClassesLocked(sessionID string, req *CallRequest, id requestIdentity, nowUnix int64) (classes []eqClassID, ok bool) {
	if _, byOwnKey := c.lookupMatchByOwnKeyLocked(sessionID, id.ownKey, nowUnix); byOwnKey {
		return nil, false
	}
	// Whether a digest finds a result, for whichever session.
	if match := c.lookupMatchForDigestsLocked("", id.key, req.ResultCall.ExtraDigests, nowUnix); match.hit != nil || len(match.passed) > 0 {
		return nil, false
	}
	classes, missing := c.termInputClassesLocked(id.inputs)
	return classes, missing < 0
}

// termJoinHoldsLocked reports whether the term of the run's call is the term of
// a call whose inputs are in classes, as both stand now. A run found by the self
// digest of a call has that self digest, so the terms are the same exactly when
// the inputs are in the same classes. The caller holds the graph lock.
func (c *Cache) termJoinHoldsLocked(classes []eqClassID, oc *ongoingCall) bool {
	if len(oc.termInputs) != len(classes) {
		return false
	}
	for i, input := range oc.termInputs {
		if c.graph.Find(input) != classes[i] {
			return false
		}
	}
	return true
}

// joinRunLocked admits a call of the scope as a waiter of oc. A caller of
// another scope than the run's is a foreign waiter, which the run can release,
// and which is returned. The run decides for one of another session when it
// publishes. callsMu must be held.
func (c *Cache) joinRunLocked(ctx context.Context, oc *ongoingCall, scope executionScope, req *CallRequest, id requestIdentity) (*foreignWaiter, error) {
	// Calls can reach each other, each through the other's work: joining oc,
	// whose work waits on this call's, would leave both waiting forever. The
	// wait graph tells, and a cycle is broken, or refused, or fails the call
	// (checkJoinCycleLocked).
	if err := c.checkJoinCycleLocked(ctx, oc, scope); err != nil {
		return nil, err
	}
	oc.waiters++
	otherSession := scope.session != oc.producerSession
	if !otherSession && req.IsPersistable {
		oc.isPersistable.Store(true)
	}
	if scope == oc.scope() {
		addWaitLocked(ctx, oc, true, nil)
		return nil, nil
	}
	c.waitSeq++
	fw := &foreignWaiter{
		sessionID:    scope.session,
		otherSession: otherSession,
		excluded:     make(chan struct{}),
		joinedAt:     time.Now(),
		joinSeq:      c.waitSeq,
	}
	if otherSession {
		// A waiter of another session never marks the run persistable: it might be
		// cancelled or released, and the producer's result would then be persisted
		// for nobody. Its own claim applies its own persistence request, as a cache
		// hit does.
		scratch := *req
		if ev := req.CacheEvidence; ev != nil {
			own := *ev
			scratch.CacheEvidence = &own
		}
		fw.ctx, fw.req, fw.identity = ctx, &scratch, id
		oc.foreignActive.Add(1)
		c.sharedJoins.Add(1)
	}
	addWaitLocked(ctx, oc, true, fw)
	oc.foreign = append(oc.foreign, fw)
	return fw, nil
}

// leaveRunLocked ends a waiter's wait on oc. callsMu must be held.
func (c *Cache) leaveRunLocked(oc *ongoingCall, fw *foreignWaiter) {
	oc.waiters--
	if fw != nil && !fw.left {
		fw.left = true
		if fw.otherSession {
			oc.foreignActive.Add(-1)
		}
	}
}

// foreignWaitersLocked returns the foreign waiters of oc that are still
// waiting. callsMu must be held.
func (oc *ongoingCall) foreignWaitersLocked() []*foreignWaiter {
	var waiting []*foreignWaiter
	for _, fw := range oc.foreign {
		if !fw.left {
			waiting = append(waiting, fw)
		}
	}
	return waiting
}

// otherSessionWaitersLocked returns the foreign waiters of oc whose session is
// not the run's, and that are still waiting. callsMu must be held.
func (oc *ongoingCall) otherSessionWaitersLocked() []*foreignWaiter {
	return slices.DeleteFunc(oc.foreignWaitersLocked(), func(fw *foreignWaiter) bool { return !fw.otherSession })
}

// excludeForeignLocked releases a foreign waiter from the run it waits on, for
// the reason: the run has learned that its result is not for the waiter's
// scope, or that the waiter closes a cycle between runs, so the waiter need
// not wait for the end to run its call itself. A waiter that left, that was
// excluded already, that the run released by declining reuse, or that the run
// has begun to decide for stays as it is. callsMu must be held.
func excludeForeignLocked(fw *foreignWaiter, reason string) {
	if fw.deciding || !activeForeign(fw) {
		return
	}
	fw.excludedBy = reason
	// The run goes on to use what the waiter's session lacks, or to wait on what
	// the waiter's own call reaches, and the waiter wakes after that: its copy
	// of the run's telemetry ends here, so nothing the run does after this point
	// reaches the waiter's trace.
	cutCopyLocked(fw)
	close(fw.excluded)
}

// excludedReason is why the run excluded the foreign waiter, or "" if it did
// not.
func (c *Cache) excludedReason(fw *foreignWaiter) string {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	return fw.excludedBy
}

// bindRunToProducer is what a run does when its call is known to be bound to
// the producer's session: no other session is served its result, so no call of
// another session joins it from now on, and the callers of other sessions that
// joined are released at once, to run their calls themselves. Callers of the
// producer's own session keep joining it.
func (c *Cache) bindRunToProducer(oc *ongoingCall) {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	c.unindexSharedRunLocked(oc)
	for _, fw := range oc.otherSessionWaitersLocked() {
		excludeForeignLocked(fw, sharedReleaseSessionBound)
	}
}

// resultInputIDs are the cached results the run's call refers to in its frame,
// including those its inline recipes refer to. What they require of a session is
// read when a call joins the run, not when the run starts, since an equivalent
// input can carry other requirements and they can grow while the run goes. The
// frame is read on first use, not when the run starts: a run no other session
// asks to join never needs it.
func (oc *ongoingCall) resultInputIDs() []sharedResultID {
	oc.inputIDsOnce.Do(func() { oc.inputIDs = frameResultIDs(oc.producerReq.ResultCall) })
	return oc.inputIDs
}

// requiredByRunLocked is the session resource handles that the run's result
// requires so far: what its input results require now, and what the results its
// resolver borrowed session resources through require. The caller holds the
// graph lock.
func (c *Cache) requiredByRunLocked(oc *ongoingCall, borrowed []*sharedResult) *set.TreeSet[SessionResourceHandle] {
	var required *set.TreeSet[SessionResourceHandle]
	for _, inputID := range oc.resultInputIDs() {
		required = unionRequiredResources(required, c.resultsByID[inputID])
	}
	for _, res := range borrowed {
		required = unionRequiredResources(required, res)
	}
	return required
}

// releaseWaitersLackingBorrowed is what a run does when its resolver borrowed
// session resources through more results: the callers of other sessions that
// joined and whose sessions lack a handle that the run's result now requires
// are released at once, to run their calls themselves. The others keep
// waiting. A call that joins later is checked against the same requirements
// (confirmSharedCandidates).
func (c *Cache) releaseWaitersLackingBorrowed(oc *ongoingCall) {
	c.callsMu.Lock()
	waiters := oc.otherSessionWaitersLocked()
	c.callsMu.Unlock()
	if len(waiters) == 0 {
		return
	}
	read := c.lookupReadLockGraph(oc.sharedWorkCtx)
	required := c.requiredByRunLocked(oc, oc.borrowed.load())
	read.Unlock()
	var lacking []*foreignWaiter
	for _, fw := range waiters {
		if !c.sessionHoldsAll(fw.sessionID, required) {
			lacking = append(lacking, fw)
		}
	}
	if len(lacking) == 0 {
		return
	}
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	for _, fw := range lacking {
		excludeForeignLocked(fw, sharedReleaseBorrowed)
	}
}

// decideForeignWaiters makes the cache's ordinary decision for each waiter of
// another session on a run whose result is published, before the waiters are
// woken: the same candidate gathering, selection and claim as a hit, with the
// waiter's own session, request and persistence request. The handoff hold pins
// the run's result meanwhile. A waiter woken after it can't turn into a miss, and an
// entry another waiter's decision or the cache's own preference chooses over the
// run's is an ordinary hit.
//
// A waiter that left before its turn, whose caller was cancelled, or whose
// session was released gets no decision, so a departure never shortens an
// entry's expiry or teaches it a recipe afterwards. The decision of a waiter
// that is still there runs inside an operation of its session, so releasing the
// session waits for it, as it does for any call of the session.
//
// The operation ends with the decision, before any waiter is woken, so that a
// waiter that returns and releases its session finds nothing of the run on it
// and its release cleans the session up itself, as it does for the producer's.
// An operation whose session was released meanwhile ends after the waiters are
// woken (finishForeignOperations), because ending it starts the cleanup of the
// session, which can take long.
func (c *Cache) decideForeignWaiters(ctx context.Context, oc *ongoingCall, waiters []*foreignWaiter) {
	for _, fw := range waiters {
		if !c.foreignWaiterStillWaiting(fw) {
			continue
		}
		op, err := c.beginSessionOperation(fw.sessionID)
		if err != nil {
			fw.decision = foreignDecision{err: err}
			continue
		}
		if c.testBeforeForeignDecision != nil {
			c.testBeforeForeignDecision(fw.sessionID)
		}
		hit, found, err := c.selectAndClaim(ctx, fw.sessionID, fw.req, fw.identity.key, fw.identity.ownKey, fw.identity.self, fw.identity.inputs, fw.identity.inputRefs, nil)
		switch {
		case err != nil:
			fw.decision = foreignDecision{err: err}
		case !found:
			// The cache holds nothing the waiter's session may use.
		default:
			joined := hit.shared == oc.res
			if joined && !oc.readHit {
				// The run's own result is not a hit: the waiter waited for it.
				// A run that a read record answered ran nothing: its result is
				// a hit for the waiters of other sessions as it is for those of
				// its own (Cache.wait).
				hit.res = Result[Typed]{shared: hit.shared}
			}
			fw.decision = foreignDecision{hit: hit, found: true, joined: joined}
		}
		if op.sessionReleased() {
			oc.foreignOperations = append(oc.foreignOperations, op)
		} else {
			op.finish(false)
		}
	}
}

// foreignWaiterStillWaiting reports whether a foreign waiter is still waiting:
// it has not left, the run has neither excluded it nor released it by declining
// reuse, its caller is not cancelled, and its session is not released. A waiter
// that is still waiting is then one the run decides for.
func (c *Cache) foreignWaiterStillWaiting(fw *foreignWaiter) bool {
	c.callsMu.Lock()
	waiting := activeForeign(fw)
	if waiting {
		// From here the run's decision is the waiter's outcome: an exclusion that
		// comes after it changes nothing (excludeForeignLocked).
		fw.deciding = true
	}
	c.callsMu.Unlock()
	return waiting && fw.ctx.Err() == nil && !c.sessionIsReleased(fw.sessionID)
}

// sessionIsReleased reports whether the session's release has begun.
func (c *Cache) sessionIsReleased(sessionID string) bool {
	state := c.sessionLifecycle(sessionID)
	return state != nil && state.lifecycle.Load()&cacheSessionReleasedBit != 0
}

// finishForeignOperations ends the operations that the run began on the sessions
// of its foreign waiters and that outlasted the decisions.
func (oc *ongoingCall) finishForeignOperations() {
	for _, op := range oc.foreignOperations {
		op.finish(false)
	}
	oc.foreignOperations = nil
}

// finishForeignWait ends the wait of a waiter of another session once its run is
// over, unless the run excluded it before (Cache.wait). The run's failure is
// never passed on to it, since nothing in a failure says whether the waiter's own
// session would have failed too: it runs its call itself. So does a waiter that
// the cache has nothing for, or whose hit fails its recheck. An error of its own
// claim or load is returned. Nothing the run owns, such as the release of its
// value, is the waiter's error.
func (c *Cache) finishForeignWait(ctx context.Context, sessionID string, resolver TypeResolver, oc *ongoingCall, req *CallRequest, fw *foreignWaiter, cr *callReads) (AnyResult, error) {
	var reason string
	switch {
	case oc.err != nil:
		reason = sharedReleaseRunFailed
		if oc.producerClosed {
			reason = sharedReleaseProducerClosed
		}
	case oc.initCompletedResultErr != nil:
		reason = sharedReleasePublicationFailed
		if oc.producerClosed {
			reason = sharedReleaseProducerClosed
		}
	case oc.res == nil:
		reason = sharedReleaseRunFailed
	case fw.decision.err != nil:
		// The waiter's own claim failed: that is the waiter's error, whatever the
		// run did.
		c.leaveForeign(oc, fw, nil)
		return nil, fw.decision.err
	case !fw.decision.found:
		reason = sharedReleaseNotUsable
	}
	if reason != "" {
		// The failed run's last waiter ends what is left of it, as it does within
		// a session.
		c.leaveForeign(oc, fw, oc.err)
		c.noteSharedRelease(ctx, oc, fw, reason)
		return nil, errRunOwnCall
	}

	hit := fw.decision.hit
	if ev := req.CacheEvidence; ev != nil && fw.req.CacheEvidence != nil {
		// The facts of the decision the run made for this waiter.
		*ev = *fw.req.CacheEvidence
		if fw.decision.joined {
			ev.Outcome = CacheOutcomeJoined
			c.noteRunOutcome(ev, oc)
		} else {
			ev.Outcome = CacheOutcomeHit
		}
	}
	res, ok, err := c.finishHit(ctx, sessionID, resolver, req, hit, cr)
	c.leaveForeign(oc, fw, nil)
	switch {
	case err != nil:
		// The waiter's own load failed: that is the waiter's error, and it never
		// starts another run.
		return nil, err
	case !ok:
		// The hit can't be served: the call runs instead, as for any hit.
		c.noteSharedRelease(ctx, oc, fw, sharedReleaseRecheckFailed)
		return nil, errRunOwnCall
	}
	c.captureSessionLazySpanContext(ctx, sessionID, res)
	c.captureSessionResultInstallSpan(ctx, sessionID, res)
	return res, nil
}

// noteRunOutcome says on ev, of a call that oc answers, what the publication of oc came
// to, and what the reads of its function did. The cost of the work is not among it: that
// is the caller's that did it.
func (c *Cache) noteRunOutcome(ev *CacheDecision, oc *ongoingCall) {
	ev.Adopted = oc.adopted
	ev.AdoptedRemote = oc.adoptedRemote
	ev.AdoptedMergedAtUnixNano = oc.adoptedMergedAt
	ev.AdoptedMergedRoute = oc.adoptedRoute
	c.noteReadOutcome(ev, oc)
}

// leaveForeign ends a foreign waiter's wait on a run that is over. If it is the
// last waiter and the run failed, it cancels what is left of the run, and if the
// run holds a result, it releases the hold on it. Releasing the hold can
// collect the producer's value and run its release hook, and what that hook
// returns is the producer's, not the waiter's: it is recorded against the
// producer's session.
func (c *Cache) leaveForeign(oc *ongoingCall, fw *foreignWaiter, failure error) {
	c.callsMu.Lock()
	c.leaveRunLocked(oc, fw)
	lastWaiter := oc.waiters == 0
	if lastWaiter && failure != nil {
		c.retireOngoingCallLocked(oc)
		oc.cancel(failure)
	}
	c.callsMu.Unlock()
	if lastWaiter && oc.handoffHoldActive {
		c.releaseHandoffForForeignWaiter(oc)
	}
}

// releaseHandoffForForeignWaiter releases the hold on the run's published
// result for a foreign waiter that was the last to leave. The release runs in
// the run's own context, since the hooks it runs are the producer's.
func (c *Cache) releaseHandoffForForeignWaiter(oc *ongoingCall) {
	if err := c.releaseOngoingCallHandoff(context.WithoutCancel(oc.sharedWorkCtx), oc); err != nil {
		c.recordReleaseCleanupError(oc.producerSession, false, fmt.Errorf("release the published result's hold: %w", err))
	}
}

// SharedCallStats are the engine's counts of how calls shared runs across
// sessions.
type SharedCallStats struct {
	// Joins is how many calls waited on a run of another session.
	Joins uint64
	// Releases is how many of those had to run their call themselves, by reason,
	// and ReleaseWait is how long they had waited in all.
	Releases    map[string]uint64
	ReleaseWait time.Duration
	// Running is how many shared runs are taking joins now.
	Running int
	// CycleRefusals is how many calls of other sessions were refused a join
	// because it would have closed a cycle between runs, and ran their calls
	// themselves without waiting.
	CycleRefusals uint64
}

// SharedCallStats returns the counts of shared calls so far.
func (c *Cache) SharedCallStats() SharedCallStats {
	stats := SharedCallStats{Joins: c.sharedJoins.Load(), CycleRefusals: c.sharedCycleRefusals.Load()}
	c.sharedReleaseMu.Lock()
	stats.Releases = make(map[string]uint64, len(c.sharedReleases))
	for reason, n := range c.sharedReleases {
		stats.Releases[reason] = n
	}
	stats.ReleaseWait = c.sharedReleaseWait
	c.sharedReleaseMu.Unlock()
	c.callsMu.Lock()
	for _, runs := range c.sharedRunsBySelf {
		for _, oc := range runs {
			if !c.sessionsAloneLocked(oc) {
				stats.Running++
			}
		}
	}
	c.callsMu.Unlock()
	return stats
}

// noteSharedRelease logs once that a foreign waiter was released to run its call
// itself, with how long it had waited, and counts it if it waited on a run of
// another session (SharedCallStats).
func (c *Cache) noteSharedRelease(ctx context.Context, oc *ongoingCall, fw *foreignWaiter, reason string) {
	if fw.otherSession {
		c.sharedReleaseMu.Lock()
		if c.sharedReleases == nil {
			c.sharedReleases = make(map[string]uint64)
		}
		c.sharedReleases[reason]++
		c.sharedReleaseWait += fw.waited
		c.sharedReleaseMu.Unlock()
	}
	slog.InfoContext(ctx, "a call that joined a run of another execution scope runs the call itself",
		"reason", reason,
		"waited", fw.waited,
		"key", oc.callConcurrencyKeys.callKey,
		"producerSession", oc.producerSession,
		"session", fw.sessionID,
	)
}
