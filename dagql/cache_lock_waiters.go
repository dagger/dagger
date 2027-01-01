package dagql

import (
	"context"
	"sync"

	"github.com/dagger/dagger/engine/slog"
)

// The callers of other scopes that wait on a run which reads the workspace's lock.
//
// A run releases them as it reads something of its world (keepRunToItsScope), since that
// is not theirs. The lock is, where it says the same: the sessions of one checkout have
// one lock, and what it pins for a function of the one it pins for that of the other. So a
// run of a module function keeps the callers of other scopes when it reads the lock, and
// each of them compares its own:
//
//   - One whose lock says something else of a lookup than what the run found is released
//     then, to run the call itself while the run goes on (compareLookups).
//   - Any other has the result of the run once the run ends, if the run's record answers
//     its call too (takeByReads). It runs the call itself if not.

// runLookups are what a run looked up that the workspace's lock can pin, for the callers
// that compare them with their own locks while they wait on it.
type runLookups struct {
	mu   sync.Mutex
	call *ReadPlanCall
	// steps are the steps of the lookups, and next is closed when there is another.
	steps []recordedReadStep
	next  chan struct{}
}

// compareLocks has the callers of other scopes compare what the run, one whose collector
// is made and whose resolver has yet to run, reads of the workspace's lock. The run
// releases them as it reads it, as anything else of its world, where they have no way to.
//
// A TTL says that the result stands whatever the run reads, so nobody compares anything.
func (oc *ongoingCall) compareLocks() {
	rc := oc.readCollector
	if oc.ttlSeconds > 0 || rc == nil || rc.call.WorkspaceLockIdentity == nil || rc.call.WorkspaceLockPin == nil {
		return
	}
	oc.facts.compared = readLock
	oc.lookups.mu.Lock()
	oc.lookups.call = rc.call
	oc.lookups.mu.Unlock()
	rc.lookups = &oc.lookups
}

func (l *runLookups) add(step recordedReadStep) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, step)
	if l.next != nil {
		close(l.next)
		l.next = nil
	}
}

// after returns the steps after the first n, and what is closed when there is another.
func (l *runLookups) after(n int) (*ReadPlanCall, []recordedReadStep, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.next == nil {
		l.next = make(chan struct{})
	}
	return l.call, l.steps[n:], l.next
}

// compareLookups compares what oc looked up, since the foreign waiter fw last did, with
// what the waiter's lock says of it, and releases the waiter from the run if that is
// something else. ctx is that of the waiter's call. It returns what is closed when there is
// more to compare, or nil if there is nothing to wait for.
func (c *Cache) compareLookups(ctx context.Context, oc *ongoingCall, fw *foreignWaiter) <-chan struct{} {
	call, steps, next := oc.lookups.after(fw.compared)
	for _, step := range steps {
		answer, err := call.lockAnswer(WithoutReadState(ctx), step.step)
		if err == nil && step.answers(answer) {
			continue
		}
		slog.Debug("a call runs itself: its workspace's lock says something else than what the run it waited on looked up",
			"field", readCallName(oc.producerReq), "lookup", step.step.Field, "err", err)
		c.callsMu.Lock()
		excludeForeignLocked(fw, sharedReleaseObserved)
		c.callsMu.Unlock()
		return nil
	}
	fw.compared += len(steps)
	return next
}

// answers is whether the step, one that reads the workspace's lock, is answered by a lock
// that says what answer is of.
func (step recordedReadStep) answers(answer string) bool {
	return answer == step.answer || step.unpinned != "" && answer == step.unpinned
}

// takenByReads is what a foreign waiter has for its call by what the run it waited on read
// (takeByReads): nothing, or a result, whose value is the run's if joined.
type takenByReads struct {
	res    AnyResult
	joined bool
}

// gave reports whether answeredBy, the entry whose value a record gave a call if one did, is
// what oc made, or was given by a record itself.
func (oc *ongoingCall) gave(answeredBy *sharedResult) bool {
	return answeredBy != nil && (answeredBy == oc.res || answeredBy == oc.answeredBy())
}

// takeByReads answers the call of the foreign waiter fw of oc, a run that ended with a
// result for its own scope, if what the run read is the same for the waiter: the run's
// record has to answer the call as if the waiter made it now, with nothing run for it
// (CallRequest.ReadVerifyNoExec). Comparing which lock each has is not enough. Two sessions
// that read the same lock can have pinned different things since, and the lookups that
// count are also those of the functions that the run called.
//
// It returns nothing for a waiter that has its outcome already, or that has left. Where the
// record doesn't answer the call, the waiter runs it: one of the run's session is released
// from the run here, and for one of another session the run decided that it has nothing for
// it (decideForeignWaiters). With a result, what the call read is in cr.
func (c *Cache) takeByReads(ctx context.Context, sessionID string, resolver TypeResolver, oc *ongoingCall, req *CallRequest, fw *foreignWaiter, cr *callReads) takenByReads {
	if !oc.scoped || oc.err != nil || oc.initCompletedResultErr != nil || oc.res == nil || oc.facts.apart.Load() ||
		fw.decision.found || fw.decision.err != nil || c.excludedReason(fw) != "" ||
		ctx.Err() != nil || c.sessionIsReleased(sessionID) {
		return takenByReads{}
	}
	own, reads := *req, *cr
	own.ReadVerifyNoExec = true
	if ev := req.CacheEvidence; ev != nil {
		own.CacheEvidence = NewCacheDecision()
		own.CacheEvidence.unreported = ev.unreported
	}
	res, err := c.getOrInitCallInner(ctx, sessionID, resolver, &own, nil, nil, true, &reads)
	var (
		entry  *sharedResult
		joined bool
	)
	if err == nil {
		entry = res.cacheSharedResult()
		joined = entry == oc.res || oc.gave(reads.answeredBy)
	}
	if joined {
		// It waited for the result of the run: that is no hit, unless a record answered
		// the run too.
		res, err = c.ensurePersistedHitValueLoaded(ctx, resolver, Result[Typed]{shared: entry, hitCache: oc.readHit})
	}
	if err != nil {
		slog.Debug("a call runs itself: what the run it waited on read doesn't answer it", "field", readCallName(oc.producerReq), "err", err)
		if !fw.otherSession {
			c.callsMu.Lock()
			excludeForeignLocked(fw, sharedReleaseObserved)
			c.callsMu.Unlock()
		}
		return takenByReads{}
	}
	*cr = reads
	if ev := req.CacheEvidence; ev != nil {
		made := own.CacheEvidence
		if entry == oc.res {
			ev.Persisted, ev.pendingEdge = made.Persisted, made.pendingEdge
			ev.ReadPlansChecked, ev.ReadStepsChecked = made.ReadPlansChecked, made.ReadStepsChecked
			ev.ReadStepsByManifest = made.ReadStepsByManifest
			c.noteRunOutcome(ev, oc)
		} else {
			// The call was made again below itself, so ctx names it as its own caller.
			made.Caller = ev.Caller
			*ev = *made
			if joined {
				// Another caller of the waiter's scope can have made the comparison.
				ev.ReuseRecorded = true
			}
			if joined && !oc.readHit {
				ev.Outcome, ev.HitRoute = CacheOutcomeJoined, ""
			}
		}
	}
	return takenByReads{res: res, joined: joined}
}
