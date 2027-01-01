package dagql

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/dagger/dagger/util/hashutil"
)

// What a function read of the lock of the workspace that its client is served.
//
// The lock pins what a lookup returns, as the image that a tag names. A function is
// answered by its record under another lock too, as long as each of its lookups finds
// there what it did. So the plan has a step for each lookup, which names it, and the
// answer is what the lookup returned (MarkWorkspaceLookup). A plan that is made again asks
// what the lock pins for the name now, and looks nothing up (ReadPlanCall.WorkspaceLockPin).
// The whole lock is a step only where the work took all of it, as a key that holds its
// digest does (MarkWorkspaceLockRead).
//
// A lookup that the lock doesn't pin is made, and what it returns is the pin that a later
// session can find in the lock. So a function that made one has two records: one for the
// calls that find what its lookups returned in the lock, and one for those that find no more
// of them there than it did (recordedReadStep.unpinned). Neither answers a call that finds
// another pin, and a function whose lookups were all pinned answers none that misses one.
// A pin that the session itself added is none that the function was given: which of its
// functions made the lookup first says nothing of what a later session finds.

// commitReads is what some work read, of the commit that its caller runs at, that no step
// of a plan expresses: its marks, and its lookups that the workspace's lock can pin, by
// name. The map is never changed.
type commitReads struct {
	bits    uint32
	lookups map[string]lockLookup
}

// lockLookup is what a lookup returned that the workspace's lock can pin, or "" if it
// returned nothing that one pins, and whether the lock did.
type lockLookup struct {
	value  string
	pinned bool
}

func (r commitReads) none() bool { return r.bits == 0 && len(r.lookups) == 0 }

// ofLock is whether the work read the workspace's lock, or a part of it.
func (r commitReads) ofLock() bool {
	return r.bits&readMarkWorkspaceLock != 0 || len(r.lookups) != 0
}

// ofLockOnly is what of r the work read of the workspace's lock.
func (r commitReads) ofLockOnly() commitReads {
	r.bits &= readMarkWorkspaceLock
	return r
}

// without is r less the marks. The lookups go with the mark of the whole lock.
func (r commitReads) without(marks uint32) commitReads {
	r.bits &^= marks
	if marks&readMarkWorkspaceLock != 0 {
		r.lookups = nil
	}
	return r
}

// and is what r and more read. A lookup that returned two things is a read that no plan
// can compare, unless one of them is nothing, as where it failed first.
func (r commitReads) and(more commitReads) commitReads {
	r.bits |= more.bits
	if len(r.lookups) == 0 {
		r.lookups = more.lookups
		return r
	}
	own := false
	for name, lookup := range more.lookups {
		had, ok := r.lookups[name]
		switch {
		case ok && lookup == lockLookup{}:
		case ok && had != lookup && had != lockLookup{}:
			r.bits |= readMarkUncheckable
		case !ok || had != lookup:
			if !own {
				r.lookups, own = maps.Clone(r.lookups), true
			}
			r.lookups[name] = lookup
		}
	}
	return r
}

// MarkWorkspaceLookup notes that the work under ctx looked up what the lock of the
// workspace its client is served can pin, as a container's tag or a Git ref. name says
// what it looked up, for ReadPlanCall.WorkspaceLockPin to find it again. value is what
// that was, or "" if it is nothing that the lock would pin, and pinned whether the lock
// said so when the session read it. The key of the function names none of it, so the read
// is one of the world as well (readLock).
func MarkWorkspaceLookup(ctx context.Context, name, value string, pinned bool) {
	markLockRead(ctx, commitReads{lookups: map[string]lockLookup{name: {value: value, pinned: pinned}}})
}

// MarkWorkspaceLockRead notes that the work under ctx read all of the lock of the
// workspace its client is served: which lock it is, and not only what it pins for one
// lookup (MarkWorkspaceLookup). The plan of the function that makes the call has a step
// that compares it (ReadPlanCall.WorkspaceLockIdentity).
func MarkWorkspaceLockRead(ctx context.Context) {
	markLockRead(ctx, commitReads{bits: readMarkWorkspaceLock})
}

func markLockRead(ctx context.Context, reads commitReads) {
	st := readStateFrom(ctx)
	if st.world.given&readLock != 0 {
		// The run's key names what the lock says, so its planning read it for the caller.
		return
	}
	st.marks.add(reads)
	if st.marks == nil && st.collector != nil {
		// A function's own work reads the lock, and not a call that the function makes, whose
		// marks tell the collector of it.
		st.collector.noteLockReads(ctx, st.collector.field, reads)
	}
	st.world.observe(ctx, readLock, false, "")
}

// lookupAnswer is the answer of the step of a lookup that the lock pins at value.
func lookupAnswer(name, value string) string {
	return hashutil.HashStrings("WorkspaceLookup", name, value).String()
}

// unpinnedAnswer is the answer of the step of a lookup that the lock doesn't pin.
func unpinnedAnswer(name string) string {
	return hashutil.HashStrings("WorkspaceLookupNotPinned", name).String()
}

// noteLockReads keeps the steps that read what the call read of the workspace's lock:
// one for each lookup, and one for the whole lock if it read that. The function has no
// record where the hook gives no way to tell what the lock says, or fails to.
func (rc *ReadCollector) noteLockReads(ctx context.Context, call string, reads commitReads) {
	if rc.call.WorkspaceLockIdentity == nil || rc.call.WorkspaceLockPin == nil {
		rc.pin(ReadUnrecordedAmbientRevision, "a call read the workspace lock, and the function's hook gives no way to tell it", call)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(reads.lookups)) {
		lookup := reads.lookups[name]
		answer, unpinned := lookupAnswer(name, lookup.value), ""
		switch {
		case lookup.pinned:
		case lookup.value == "":
			answer = unpinnedAnswer(name)
		default:
			unpinned = unpinnedAnswer(name)
		}
		rc.noteLockStep(call, name, answer, unpinned)
	}
	if reads.bits&readMarkWorkspaceLock == 0 {
		return
	}
	rc.mu.Lock()
	_, seen := rc.keys[lockStepKey("")]
	done := seen || rc.closed || rc.pinned != ""
	rc.mu.Unlock()
	if done {
		return
	}
	// The step stands for the lock and for nothing else of the call's world.
	answer, err := rc.call.WorkspaceLockIdentity(WithoutWorldReads(ctx))
	if err != nil || answer == "" {
		rc.pin(ReadUnrecordedUncheckableRead, fmt.Sprintf("the workspace lock a call read cannot be told apart (%q): %v", answer, err), call)
		return
	}
	rc.noteLockStep(call, "", answer, "")
}

// lockStepKey is the key of the step of a lookup, or of the whole lock for no name.
func lockStepKey(name string) string { return "ReadStepWorkspaceLock:" + name }

// noteLockStep keeps the step that reads what the lock says of the lookup with the name,
// or the whole lock for no name, once for the function.
func (rc *ReadCollector) noteLockStep(call, name, answer, unpinned string) {
	step := ReadStep{Kind: ReadStepWorkspaceLock, Field: name, Frontier: true}
	var scratch int64
	h, err := hashReadStep(hashutil.NewHasher().WithString("ReadStep"), step, maxCollectedSteps, false, nil, &scratch)
	if err != nil {
		h.Close()
		rc.pin(ReadUnrecordedUnkeyableStep, fmt.Sprintf("the step that reads the workspace lock cannot be keyed: %v", err), call)
		return
	}
	base := h.DigestAndClose()

	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed || rc.pinned != "" {
		return
	}
	key := lockStepKey(name)
	if at, seen := rc.keys[key]; seen {
		if had := rc.steps[at]; had.answer != answer || had.unpinned != unpinned {
			rc.pinLocked(ReadUnrecordedReadDiffersWhenRepeated, "a lookup returned differently when made twice", call)
		}
		return
	}
	if len(rc.steps) >= maxCollectedSteps {
		rc.pinLocked(ReadUnrecordedPlanTooLarge, ErrReadPlanTooLarge.Error(), call)
		return
	}
	rc.keys[key] = len(rc.steps)
	read := recordedReadStep{step: step, base: base, ofLock: true, answer: answer, unpinned: unpinned}
	rc.steps = append(rc.steps, read)
	rc.lookups.add(read)
}

// uncompared is what of the reads no step of the plan that reads the lock compares.
func (p *ReadPlan) uncompared(reads commitReads) commitReads {
	if p.lock {
		return reads.without(readMarkWorkspaceLock)
	}
	var left map[string]lockLookup
	for name, lookup := range reads.lookups {
		if _, ok := p.lookups[name]; ok {
			continue
		}
		if left == nil {
			left = map[string]lockLookup{}
		}
		left[name] = lookup
	}
	reads.lookups = left
	return reads
}

// lockAnswer is the answer of a step that reads the workspace's lock at the commit of the
// call, as the hook tells it.
func (call *ReadPlanCall) lockAnswer(ctx context.Context, step ReadStep) (string, error) {
	if call.WorkspaceLockIdentity == nil || call.WorkspaceLockPin == nil {
		return "", errors.New("the call has no way to tell the workspace lock")
	}
	if step.Field != "" {
		pin, pinned, err := call.WorkspaceLockPin(ctx, step.Field)
		switch {
		case err != nil:
			return "", fmt.Errorf("what the workspace lock pins cannot be told: %w", err)
		case !pinned:
			return unpinnedAnswer(step.Field), nil
		}
		return lookupAnswer(step.Field, pin), nil
	}
	answer, err := call.WorkspaceLockIdentity(ctx)
	switch {
	case err != nil:
		return "", fmt.Errorf("the workspace lock cannot be told apart: %w", err)
	case answer == "":
		return "", errors.New("the workspace lock has no identity")
	}
	return answer, nil
}
