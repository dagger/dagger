package dagql

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	set "github.com/hashicorp/go-set/v3"
	"github.com/opencontainers/go-digest"
)

// A mixed run is a cached answer computed from one execution of a step, served
// beside files from another execution of that step. Two things would make one of
// an entry, beside what else it holds and what was computed from it. A part is
// installed from outside its class: its call ran again (runCallForPart), and the
// new run's part stands in for the lost one. Or its own step runs again for a
// part no source of its value has (rerunsStepLocked).
//
// The sessions that hold the receiver, or anything computed from it, already
// have its answers, so they go on, and so does a session that is being answered
// with one and claims it only after (giveMixedHandles). No other session is
// served any of them: each requires a handle that only those sessions hold,
// as it requires a session resource, and none is kept, exported, or lends a
// part to another.
//
// What a session computes over one of them after that is its own. A call's run
// computes over one when it is an input of the call, when its result depends on
// it or holds it, when its resolver borrowed through it
// (RequireSessionResourcesOf), or when a call its resolver made computed over
// one. A new result of such a run is bound to the session, by a handle that is
// itself a mixed handle (bindOverMixed). A result the cache already held, which
// such a run returned or adopted, stays as it was for its own calls, and
// nothing says that it answers this one: no term or key, no retention edge and
// no read record. Nor does the content digest of such a run's new result, or of
// an entry closed for a mixed run, say that another entry answers its call: the
// digest stays in the frame. And a call whose run gave a new result of another
// call finds that one entry, and no other of the same value (callAlone). Any new
// result says these things only once it has attached what it holds, which can
// show that its run computed over a mixed one.
//
// That a call computed over a mixed run is a fact about the call, whatever it
// returned, and what made the call learns it (noteOverMixedCaller): the
// resolver it was made in and, through the hook the engine sets
// (WithOverMixedRunHook), the module function whose code made it.
//
// A session can hold an answer over an entry whose files are not on the engine,
// which are fetched when something reads them. So when an entry closes for a
// mixed run, what a session given its handle did with the files can't be told,
// and the session is tainted: everything it computes from then on is bound to
// it, nothing it says of an entry is taught, and its calls are reported as
// declining reuse. A step it runs for an entry that others can be served closes
// that entry. Cache volumes it writes are saved as any session's are.
//
// A download that fails for good is remembered only by the demand that met it
// (PartDemandState.exhausted), with or without any of this: a later session that
// needs the same file tries the download again, and can fail, run the step and
// be tainted in its turn.
//
// Two runs are not covered, both of a withExec that calls the engine as a
// nested client. Its process runs after withExec was published, so when one of
// its calls computes over a mixed run, the exec's own entry does not learn it,
// and another session that hits the exec is given its files. To cover it, the
// exec's entry would close, by closeMixedLocked, when its run reports the fact.
// And where a tainted session runs the step of an entry that other sessions
// already hold, they read the files its run made. The step's inputs are the
// entry's own, and none of them stands on a closed entry, or its holders would
// be tainted too, so only a nested client's calls take what that session alone
// has into the files.

const mixedHandlePrefix = "dagql.mixed:"

// mixedSessionHandlePrefix starts the handle of the results one session
// computed over a mixed run, which only that session holds. It is a mixed
// handle, so what is computed over such a result, or is answered with it, is
// known to be computed over a mixed run.
const mixedSessionHandlePrefix = mixedHandlePrefix + "session:"

// mixedHandle is the handle the entry numbered id requires once it has been
// closed, and so does everything computed from it.
func mixedHandle(id sharedResultID) SessionResourceHandle {
	return SessionResourceHandle(mixedHandlePrefix + strconv.FormatUint(uint64(id), 10))
}

// ownMixedHandle is res's mixed handle once res has been closed, and ""
// before. An entry closed that way requires its own handle,
// and that is the whole mark: the entry has no byte left for a flag
// (TestAnEntryFitsGosSizeClassOf480Bytes). Requires egraphMu.
func (res *sharedResult) ownMixedHandle() SessionResourceHandle {
	if res.requiredSessionResources == nil {
		return ""
	}
	handle := mixedHandle(res.id)
	if !res.requiredSessionResources.Contains(handle) {
		return ""
	}
	return handle
}

// mixedBeyond reports whether row requires a mixed handle that receiver doesn't
// (none, for a nil receiver): row holds, or was computed from, another
// execution's files than what receiver already stands beside. Requires
// egraphMu.
func mixedBeyond(row, receiver *sharedResult) bool {
	if row.requiredSessionResources == nil {
		return false
	}
	for handle := range row.requiredSessionResources.Items() {
		if !strings.HasPrefix(string(handle), mixedHandlePrefix) {
			continue
		}
		if receiver == nil || receiver.requiredSessionResources == nil || !receiver.requiredSessionResources.Contains(handle) {
			return true
		}
	}
	return false
}

// closedOrAboveLocked reports whether the entry numbered id is closed for a
// mixed run, or was computed from one that is. Requires egraphMu.
func (c *Cache) closedOrAboveLocked(id sharedResultID) bool {
	row := c.resultsByID[id]
	return row != nil && mixedBeyond(row, nil)
}

// computedOverMixedLocked reports whether a run of a call over inputs, whose
// result depends on deps and whose resolver borrowed through borrowed, computed
// over an entry closed for a mixed run, or over one computed from such an
// entry. Requires egraphMu.
func (c *Cache) computedOverMixedLocked(inputs []ResultCallStructuralInputRef, deps []resultCallDep, borrowed []*sharedResult) bool {
	overDep := func(dep resultCallDep) bool { return c.closedOrAboveLocked(dep.resultID) }
	for _, input := range inputs {
		switch ref := input.Result; {
		case ref == nil:
		case ref.Call != nil:
			if slices.ContainsFunc(frameResultRefs(ref.Call, 0), overDep) {
				return true
			}
		case c.closedOrAboveLocked(sharedResultID(ref.ResultID)):
			return true
		}
	}
	return slices.ContainsFunc(deps, overDep) ||
		slices.ContainsFunc(borrowed, func(res *sharedResult) bool { return mixedBeyond(res, nil) })
}

// bindOverMixed binds a new entry to the session that made it where its run
// computed over an entry closed for a mixed run: where it requires a mixed
// handle, now that what it depends on, borrowed through and holds is attached,
// or where an input of its call does (oc.overMixed). It runs before the entry's
// attachment barrier opens, until which no lookup is served the entry: one that
// found it sees afterwards that it requires more. It takes the graph lock.
func (c *Cache) bindOverMixed(ctx context.Context, oc *ongoingCall, sessionID string) error {
	res := oc.res
	read := c.readGraph(ctx, workPublication)
	// The session can have been tainted while the entry attached.
	over := oc.overMixed || c.sessionTainted(sessionID) || mixedBeyond(res, nil)
	read.Unlock()
	if !over {
		return nil
	}

	oc.overMixed, oc.resDeclined = true, true
	// A result that can't be bound, as when its session was released while it
	// attached, is nobody's: the publication fails, and a session waiting on
	// the barrier makes its own.
	handle, err := c.holdOwnHandle(mixedSessionHandlePrefix, sessionID)
	if err != nil {
		return fmt.Errorf("bind a result over a mixed run to its session: %w", err)
	}
	c.lockGraphFor(ctx, workPublication)
	res.payloadMu.Lock()
	res.boundSession = handle
	res.payloadMu.Unlock()
	c.noteSavedEntryLocked(res.id)
	err = c.recomputeRequiredUpwardLocked(res)
	// An entry replaced in place keeps the retention edge of the value before.
	_, retained := c.persistedEdgesByResult[res.id]
	c.egraphMu.Unlock()
	if retained {
		if _, _, removeErr := c.removePersistedEdge(context.WithoutCancel(ctx), res.id); removeErr != nil {
			slog.WarnContext(ctx, "dropping the retention edge of a session's own entry failed", "entry", uint64(res.id), "error", removeErr)
		}
	}
	return err
}

// NoteOverMixedRun tells the call whose resolver runs under ctx that it
// computed over a mixed run, as a call it makes would: a resolver calls it for
// work that did so where the cache can't see it, as a module function's code
// does. It does nothing outside a resolver the cache runs.
func NoteOverMixedRun(ctx context.Context) {
	if b, _ := ctx.Value(borrowedResultsKey{}).(*borrowedResults); b != nil {
		b.overMixed.Store(true)
	}
}

// WithOverMixedRunHook sets what is told of each call that computed over a
// mixed run, under the context the call was made in. The engine notes it on the
// module function call whose work made the call: the requests of a function's
// code carry nothing of the resolver that runs it. An error fails the call.
func WithOverMixedRunHook(hook func(context.Context) error) CacheOption {
	return func(c *Cache) { c.overMixedRunHook = hook }
}

// callOverMixed reports whether a call, as one caller made it, computed over an
// entry closed for a mixed run: its run did (ran), its result is such an entry
// or was computed from one, or one of its inputs is. It takes the graph lock.
func (c *Cache) callOverMixed(ctx context.Context, req *CallRequest, res AnyResult, ran bool) bool {
	if ran {
		return true
	}
	var inputs []resultCallDep
	if req != nil && req.ResultCall != nil {
		inputs = frameResultRefs(req.ResultCall, 0)
	}
	read := c.readGraph(ctx, workLookup)
	defer read.Unlock()
	if res != nil {
		if shared := res.cacheSharedResult(); shared != nil && mixedBeyond(shared, nil) {
			return true
		}
	}
	return slices.ContainsFunc(inputs, func(input resultCallDep) bool { return c.closedOrAboveLocked(input.resultID) })
}

// noteOverMixedCaller tells what made a call under ctx that the call computed
// over a mixed run.
func (c *Cache) noteOverMixedCaller(ctx context.Context) error {
	NoteOverMixedRun(ctx)
	if c.overMixedRunHook == nil {
		return nil
	}
	return c.overMixedRunHook(ctx)
}

// mayRetainLocked reports whether res may take a retention edge for a call: its
// call didn't decline persistence, it is not one session's own, and it requires
// no mixed handle, which no later session holds. An entry can come to require
// one, or be bound, after its call asked, so this is asked as an edge is
// written. Requires egraphMu.
func mayRetainLocked(res *sharedResult) bool {
	return !res.persistDeclined && res.boundSession == "" && !mixedBeyond(res, nil)
}

// savedBoundSession is the handle a save binds res to: its own session's, or
// for an entry closed for a mixed run its mixed handle, which no session of a
// later engine holds. Requires egraphMu.
func savedBoundSession(res *sharedResult) SessionResourceHandle {
	return cmp.Or(res.boundSession, res.ownMixedHandle())
}

// rerunsStepLocked reports whether running res's own step now runs it again:
// res's V names a run that has happened, its own or the one it took
// (cache_run_adoption.go), and what was answered under that V came from it. An
// entry that hasn't completed its step runs the rest of it for the first time.
// Requires egraphMu.
func rerunsStepLocked(res *sharedResult) bool {
	return res.runState == entryRan || res.runState == entryAdopted
}

// mixedCause is what made a mixed run of a closed entry, or else what tainted a
// session, as a log line says.
type mixedCause string

const (
	mixedByPart  mixedCause = "part_from_another_run"
	mixedByRerun mixedCause = "step_run_again"
	// mixedByTaint is a tainted session running a step for an entry others can
	// be served (sessionTainted).
	mixedByTaint mixedCause = "tainted_session"
	// mixedByClaim is a session that claimed an entry after it closed
	// (giveMixedHandles). It made no mixed run.
	mixedByClaim mixedCause = "claimed_after_closing"
)

// closedForMix is what was closed at once for a mixed run.
type closedForMix struct {
	cause mixedCause
	// entry is the entry whose parts mix, and source the one its part came
	// from, when it came from another.
	entry, source uint64
	// count is how many entries it closed, and retained those of them with a
	// retention edge.
	count    int
	retained []sharedResultID
	// row and field name the entry whose parts mix, and tainted is the sessions
	// this closing tainted (sessionTainted).
	tainted []string
	row     *sharedResult
	field   string
}

// finishClosing drops the retention edges of the entries closed: no session
// without their handle is ever served them again. It takes the graph lock.
func (c *Cache) finishClosing(ctx context.Context, closed closedForMix) {
	if closed.count == 0 {
		return
	}
	slog.InfoContext(ctx, "remote cache entry closed to new sessions for a mixed run",
		"cache", c.ReportedIdentity().ID,
		"cause", string(closed.cause),
		"entry", closed.entry,
		"field", closed.field,
		"source", closed.source,
		"closed", closed.count)
	if len(closed.tainted) > 0 {
		c.logTaintedSessions(ctx, closed.cause, closed.row, closed.tainted)
	}
	for _, id := range closed.retained {
		if _, _, err := c.removePersistedEdge(context.WithoutCancel(ctx), id); err != nil {
			slog.WarnContext(ctx, "dropping the retention edge of a closed entry failed", "entry", uint64(id), "error", err)
		}
	}
}

// logTaintedSessions logs the sessions tainted over row, the entry that closed
// or the one claimed. It takes the graph lock.
func (c *Cache) logTaintedSessions(ctx context.Context, cause mixedCause, row *sharedResult, sessions []string) {
	var (
		field  string
		recipe digest.Digest
	)
	if frame := row.loadResultCall(); frame != nil {
		field = frame.Field
		recipe, _ = frame.deriveRecipeDigest(c)
	}
	for _, session := range sessions {
		slog.InfoContext(ctx, "remote cache session tainted by a mixed run",
			"cache", c.ReportedIdentity().ID,
			"cause", string(cause),
			"entry", uint64(row.id),
			"field", field,
			"recipe", recipe.String(),
			"session", session)
	}
}

// closeMixedLocked closes row, whose parts come of more than one run for cause,
// and everything computed from it, to the sessions that don't hold any of them.
// sessionID is the session whose demand made it so. It gives row's handle to
// that session and to each with a claim on an entry it closes; a caller that
// claims the result of its call only after is given it then
// (giveMixedHandles). Where row's files mix, each session given its handle is
// tainted. The caller finishes with finishClosing once it has unlocked.
// Requires egraphMu for writing; nests sessionMu.
func (c *Cache) closeMixedLocked(row *sharedResult, sessionID string, cause mixedCause) closedForMix {
	if row.ownMixedHandle() != "" {
		return closedForMix{}
	}
	c.anyClosedForMix.Store(true)
	// Every entry here is taken as already read. One that nothing has read
	// could instead take the new run whole, which needs a record of what was
	// read.
	handle := mixedHandle(row.id)
	closed := map[sharedResultID]struct{}{}
	out := closedForMix{cause: cause, entry: uint64(row.id)}
	queue := []*sharedResult{row}
	for len(queue) > 0 {
		res := queue[0]
		queue = queue[1:]
		if _, seen := closed[res.id]; seen {
			continue
		}
		closed[res.id] = struct{}{}
		// A published set is never modified.
		requirements := set.NewTreeSet(compareSessionResourceHandles)
		if res.requiredSessionResources != nil {
			requirements = res.requiredSessionResources.Copy()
		}
		requirements.Insert(handle)
		res.requiredSessionResources = requirements
		res.requiredSessionResourcesGen.Add(1)
		// It stops being its calls' current entry, so that the next run of
		// one takes the place. This notes the entry for the next save.
		c.retireResultLocked(res)
		if _, found := c.persistedEdgesByResult[res.id]; found {
			out.retained = append(out.retained, res.id)
		}
		for _, id := range res.depParents {
			if parent := c.resultsByID[id]; parent != nil {
				queue = append(queue, parent)
			}
		}
	}

	// A tainted session's first run of a step mixes nothing: the entry closes so
	// that no other session is served what such a session made.
	taints := cause != mixedByTaint
	out.row = row
	if frame := row.loadResultCall(); frame != nil {
		out.field = frame.Field
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	give := func(session string) {
		c.addSessionHandleLocked(session, handle)
		if state := c.sessionLifecycle(session); taints && state != nil && state.tainted.CompareAndSwap(false, true) {
			out.tainted = append(out.tainted, session)
		}
	}
	if state := c.sessionLifecycle(sessionID); state != nil && state.lifecycle.Load()&cacheSessionReleasedBit == 0 {
		give(sessionID)
	}
	for session, held := range c.sessionResultIDsBySession {
		for id := range closed {
			if _, found := held[id]; found {
				give(session)
				break
			}
		}
	}
	out.count = len(closed)
	return out
}

// giveMixedHandles gives sessionID, which has claimed res, the handles of the
// closed entries that res is or was computed from, and reports whether that
// tainted the session. A closing gives its handle to the sessions whose claim it
// finds, and this to a claim made after: a caller claims the result of the run
// it waited for only once it wakes, and another session can have closed it by
// then. Only trackSessionResult calls it. A load of a call frame
// (ResultCallByResultID) claims too, without checking the handles and without
// serving the value, so a claim on its own gives none.
//
// A new handle taints. A client can read a value from the closed result and put
// it in a call that doesn't depend on the result, which the cache can't see, so
// all the session computes from here on stays its own. It taints whatever closed
// the entry: closeMixedLocked spares the sessions when a tainted session's run
// was the cause, but the entry doesn't record its cause, and to taint all the
// same only costs caching.
//
// The handle of one session's own results goes to no other, and a released
// session is given nothing. Requires egraphMu; takes sessionMu.
func (c *Cache) giveMixedHandles(sessionID string, res *sharedResult) bool {
	if !c.anyClosedForMix.Load() || !mixedBeyond(res, nil) {
		return false
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	state := c.sessionLifecycle(sessionID)
	if state.lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return false
	}
	held := c.sessionHandlesBySession[sessionID]
	given := false
	for handle := range res.requiredSessionResources.Items() {
		name := string(handle)
		if !strings.HasPrefix(name, mixedHandlePrefix) || strings.HasPrefix(name, mixedSessionHandlePrefix) {
			continue
		}
		if held == nil || !held.Contains(handle) {
			c.addSessionHandleLocked(sessionID, handle)
			given = true
		}
	}
	return given && state.tainted.CompareAndSwap(false, true)
}

// sessionTainted reports whether sessionID was given the handle of an entry that
// closed for a mixed run (closeMixedLocked, giveMixedHandles).
func (c *Cache) sessionTainted(sessionID string) bool {
	if sessionID == "" || !c.anyClosedForMix.Load() {
		return false
	}
	state, found := c.sessionLifecycles.Load(sessionID)
	return found && state.(*cacheSessionLifecycle).tainted.Load()
}

// taintClosesLocked reports whether a run of row's own step by sessionID has to
// close row first: the session is tainted, and others can be served row.
// Requires egraphMu.
func (c *Cache) taintClosesLocked(row *sharedResult, sessionID string) bool {
	return c.sessionTainted(sessionID) && row.boundSession == "" && !mixedBeyond(row, nil)
}
