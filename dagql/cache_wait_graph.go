package dagql

import (
	"context"
	"log/slog"
	"slices"

	"github.com/dagger/dagger/engine/wcprof"
)

// The cache's wait graph records which running work waits on which: its nodes
// are the runs of calls and the attempts of lazy evaluations, and an edge says
// that the work of one node waits on another while the wait lasts. A call or a
// lazy evaluation that would wait on work that waits on it, directly or through
// others, would wait forever, so each join looks for the cycle it would close.
//
// A wait is made from a context: the node it belongs to is the one the context
// runs the work of (waitNodeOf). A request that a module function's runtime, or
// a process in an exec, makes through its nested client is a new request that
// carries nothing of the context it was started from, so the engine hands the
// node over beside the call's recipe (RunContext), and the request's waits are
// recorded under it.
//
// Every edge is guarded by callsMu, as the graph of runs always was.

// waitNode is a node of the wait graph.
type waitNode interface {
	// waitSet returns the node's edges. callsMu guards them.
	waitSet() *waitSet
	// waitEnded reports whether the node's work is over, so that it waits for
	// nothing any more. callsMu must be held.
	waitEnded() bool
	// waitReuseDeclined reports whether the node is a run whose resolver declined
	// reuse of its result (DeclineReuse), which releases the callers that joined
	// it: they make the call themselves, so their waits on it hold nothing up,
	// though each is recorded until its caller has unwound. The resolver's flag
	// turns true just before the release takes callsMu, which changes no outcome:
	// a decline cannot be undone. callsMu must be held.
	waitReuseDeclined() bool
}

// waitSet is the edges that go out of a node: the work it waits on.
type waitSet struct {
	edges map[waitNode]*waitEdge
}

// waitEdge is the waits of one node on another. A wait that is a call of
// another execution scope joining a run (a foreign call join) is a breakable
// one: the engine can release its waiter to run its call itself. Every other
// wait is not.
type waitEdge struct {
	// to is the node the edge goes to.
	to waitNode
	// local counts the waits that cannot be broken and that nothing releases: the
	// call that started a run waiting on it, and the waits on lazy evaluations.
	local int
	// joins counts the waits of callers of the run's own scope that joined it.
	// They cannot be broken either, but the run releases them when it declines
	// reuse of its result, and they count for nothing from then (held).
	joins int
	// foreign are the foreign call joins that wait now, oldest first.
	foreign []*foreignWaiter
}

// add records a wait of the set's node on to. joined is whether the wait is that
// of a call that joined the run to, which is not the call that started it, and
// fw is the waiter when the join is a foreign call join.
func (s *waitSet) add(to waitNode, joined bool, fw *foreignWaiter) {
	if s.edges == nil {
		s.edges = map[waitNode]*waitEdge{}
	}
	e := s.edges[to]
	if e == nil {
		e = &waitEdge{to: to}
		s.edges[to] = e
	}
	switch {
	case fw != nil:
		e.foreign = append(e.foreign, fw)
	case joined:
		e.joins++
	default:
		e.local++
	}
}

// remove undoes add, with the same joined and fw.
func (s *waitSet) remove(to waitNode, joined bool, fw *foreignWaiter) {
	e := s.edges[to]
	if e == nil {
		return
	}
	switch {
	case fw != nil:
		for i, waiter := range e.foreign {
			if waiter == fw {
				e.foreign = append(e.foreign[:i], e.foreign[i+1:]...)
				break
			}
		}
	case joined:
		e.joins--
	default:
		e.local--
	}
	if e.local <= 0 && e.joins <= 0 && len(e.foreign) == 0 {
		delete(s.edges, to)
	}
}

// activeForeign reports whether the foreign waiter still waits, and the run has
// not released it: not by excluding it, and not by declining reuse of its result.
func activeForeign(fw *foreignWaiter) bool {
	return !fw.left && !fw.releasedByDecline && fw.excludedBy == ""
}

// held reports whether a wait that the engine cannot break still holds on the
// edge. The creator's wait and the waits on lazy evaluations hold until they
// end. A joiner's wait holds until it ends too, unless the run declined reuse of
// its result and released its joiners: the call that joined it then runs its call
// itself, so it waits on nothing, though its wait is recorded until it has
// unwound.
func (e *waitEdge) held() bool {
	return e.local > 0 || (e.joins > 0 && !e.to.waitReuseDeclined())
}

// active reports whether any wait on the edge still holds.
func (e *waitEdge) active() bool {
	if e.held() {
		return true
	}
	for _, fw := range e.foreign {
		if activeForeign(fw) {
			return true
		}
	}
	return false
}

// breakable reports whether the engine can end the edge: none of its waits is
// one it cannot release, and at least one foreign waiter is one the run has not
// begun to decide for.
func (e *waitEdge) breakable() bool {
	if e.held() {
		return false
	}
	for _, fw := range e.foreign {
		if activeForeign(fw) && !fw.deciding {
			return true
		}
	}
	return false
}

// unbreakable reports whether the edge holds and the engine cannot end it.
func (e *waitEdge) unbreakable() bool {
	return e.active() && !e.breakable()
}

// newest is the order in which the newest breakable waiter of the edge joined.
func (e *waitEdge) newest() uint64 {
	var seq uint64
	for _, fw := range e.foreign {
		if activeForeign(fw) && !fw.deciding && fw.joinSeq > seq {
			seq = fw.joinSeq
		}
	}
	return seq
}

// waitStep is one edge on a path of the wait graph.
type waitStep struct {
	to   waitNode
	edge *waitEdge
}

// waitPathLocked finds a path along the edges that usable accepts, from one node
// to another, and whether there is one. A node's path to itself is empty. The
// path follows no edge out of a node whose work is over: such a node waits on
// nothing, whatever a wait recorded before its end still waits on, as a run that
// is publishing after its callback returned. callsMu must be held.
func waitPathLocked(from, to waitNode, usable func(*waitEdge) bool) ([]waitStep, bool) {
	if from == to {
		return nil, true
	}
	if len(from.waitSet().edges) == 0 || from.waitEnded() {
		return nil, false
	}
	type hop struct {
		from waitNode
		step waitStep
	}
	prev := map[waitNode]hop{}
	seen := map[waitNode]struct{}{from: {}}
	queue := []waitNode{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for next, edge := range cur.waitSet().edges {
			if _, ok := seen[next]; ok || !usable(edge) {
				continue
			}
			seen[next] = struct{}{}
			prev[next] = hop{from: cur, step: waitStep{to: next, edge: edge}}
			if next != to {
				if !next.waitEnded() {
					queue = append(queue, next)
				}
				continue
			}
			var path []waitStep
			for node := to; node != from; node = prev[node].from {
				path = append(path, prev[node].step)
			}
			return path, true
		}
	}
	return nil, false
}

type waitNodeContextKey struct{}

func withWaitNode(ctx context.Context, node waitNode) context.Context {
	return context.WithValue(ctx, waitNodeContextKey{}, node)
}

// waitNodeOf returns the node whose work ctx runs, or nil for a context that
// runs no cached work.
func waitNodeOf(ctx context.Context) waitNode {
	node, _ := ctx.Value(waitNodeContextKey{}).(waitNode)
	return node
}

// addWaitLocked records that the work ctx runs under, if any, waits on to. The
// wait of a node whose work is over holds nothing up, so it is not recorded: a
// service that a run started, and that outlives it, makes its requests under
// the run's ended node. joined is whether the wait is that of a call that joined
// the run to, and fw the waiter when the join is a foreign call join. The wait of
// the call that started the run is not a join. callsMu must be held.
func addWaitLocked(ctx context.Context, to waitNode, joined bool, fw *foreignWaiter) {
	from := waitNodeOf(ctx)
	if from == nil || from.waitEnded() {
		return
	}
	from.waitSet().add(to, joined, fw)
}

// removeWait undoes addWaitLocked once the wait on to ends, with the same joined
// and fw.
func (c *Cache) removeWait(ctx context.Context, to waitNode, joined bool, fw *foreignWaiter) {
	from := waitNodeOf(ctx)
	if from == nil {
		return
	}
	wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
	defer c.callsMu.Unlock()
	from.waitSet().remove(to, joined, fw)
}

// sharedReleaseCycle is the reason a foreign waiter is released to break a cycle
// between runs of different scopes.
const sharedReleaseCycle = "cycle"

// checkJoinCycleLocked decides whether the work ctx runs under may join the run
// target with a call of the scope, which would make it wait on it. A join that
// closes no cycle goes on.
//
//   - A foreign call join that would close one is refused whole, whatever else
//     the cycle holds: the caller runs its call itself (errRunOwnCall) and waits
//     on nothing.
//   - Another join that closes a cycle no foreign call join can end fails with
//     ErrCacheRecursiveCall, as it always did, before any waiter is released for
//     a cycle that would not be broken.
//   - Otherwise it breaks every cycle it closes, at foreign call joins, and goes
//     on.
//
// callsMu must be held.
func (c *Cache) checkJoinCycleLocked(ctx context.Context, target *ongoingCall, scope executionScope) error {
	waiter := waitNodeOf(ctx)
	if waiter == nil || waiter.waitEnded() {
		return nil
	}
	if scope != target.scope() {
		if _, found := waitPathLocked(target, waiter, (*waitEdge).active); found {
			if scope.session != target.producerSession {
				c.sharedCycleRefusals.Add(1)
			}
			slog.InfoContext(ctx, "a call of another execution scope would close a cycle by joining a run, so it runs itself",
				"key", target.callConcurrencyKeys.callKey,
				"producerSession", target.producerSession,
				"session", scope.session,
			)
			return errRunOwnCall
		}
		return nil
	}
	if _, found := waitPathLocked(target, waiter, (*waitEdge).unbreakable); found {
		return ErrCacheRecursiveCall
	}
	c.breakCyclesLocked(target, waiter)
	return nil
}

// sessionCall names a call of a session by its key, whichever scope and concurrency key
// its runs have.
type sessionCall struct {
	session, callKey string
}

// beginWorkLocked and endWorkLocked keep oc among the runs of its call while its resolver
// runs, for recursesLocked. A run that takes no more joins, as one that read what has
// another answer for each call, is one of them all the same. callsMu must be held.
func (c *Cache) beginWorkLocked(oc *ongoingCall) {
	if c.workingCalls == nil {
		c.workingCalls = make(map[sessionCall][]*ongoingCall)
	}
	call := sessionCall{session: oc.producerSession, callKey: oc.callConcurrencyKeys.callKey}
	c.workingCalls[call] = append(c.workingCalls[call], oc)
}

func (c *Cache) endWorkLocked(oc *ongoingCall) {
	oc.workEnded = true
	call := sessionCall{session: oc.producerSession, callKey: oc.callConcurrencyKeys.callKey}
	runs := slices.DeleteFunc(c.workingCalls[call], func(run *ongoingCall) bool { return run == oc })
	if len(runs) == 0 {
		delete(c.workingCalls, call)
		return
	}
	c.workingCalls[call] = runs
}

// recursesLocked reports whether the call that the work under ctx makes is one that this
// work is itself part of: whether a run of the call in the session waits for the work, by
// waits that the engine can't end. Another run of the call would make the call again, and
// so on, each time in another world, as a function does whose exec calls it: the process in
// each exec is a client of its own. So the session fails such a call, as it does one made
// in the run's own world. Several runs of the call can be there, each for a world of its
// own, and any of them can be the one. callsMu must be held.
func (c *Cache) recursesLocked(ctx context.Context, call sessionCall) bool {
	waiter := waitNodeOf(ctx)
	if waiter == nil || waiter.waitEnded() {
		return false
	}
	return slices.ContainsFunc(c.workingCalls[call], func(run *ongoingCall) bool {
		_, found := waitPathLocked(run, waiter, (*waitEdge).unbreakable)
		return found
	})
}

// checkLazyJoinCycleLocked is checkJoinCycleLocked for the wait of the work ctx
// runs under on a lazy evaluation attempt, which the engine never refuses and
// whose cycle with no foreign call join keeps today's handling: the wait goes
// on.
func (c *Cache) checkLazyJoinCycleLocked(ctx context.Context, attempt *lazyEvalAttempt) {
	waiter := waitNodeOf(ctx)
	if waiter == nil || waiter.waitEnded() {
		return
	}
	if _, found := waitPathLocked(attempt, waiter, (*waitEdge).unbreakable); found {
		return
	}
	c.breakCyclesLocked(attempt, waiter)
}

// breakCyclesLocked releases foreign waiters until the waiter can no longer be
// reached from the target: while a path leads from the target to the waiter, it
// ends the newest edge of the path that the engine can end, by releasing every
// foreign waiter on it, since the node waits on the target through each of them.
// The loop ends when no path is left. A path with no edge the engine can end is
// all of unbreakable edges, which the caller looked for first, so the return for
// it only guarantees that the loop ends. callsMu must be held.
func (c *Cache) breakCyclesLocked(target, waiter waitNode) {
	for {
		path, found := waitPathLocked(target, waiter, (*waitEdge).active)
		if !found {
			return
		}
		var best *waitEdge
		var bestSeq uint64
		for _, step := range path {
			if !step.edge.breakable() {
				continue
			}
			if seq := step.edge.newest(); best == nil || seq > bestSeq {
				best, bestSeq = step.edge, seq
			}
		}
		if best == nil {
			return
		}
		for _, fw := range best.foreign {
			if activeForeign(fw) && !fw.deciding {
				excludeForeignLocked(fw, sharedReleaseCycle)
			}
		}
	}
}

// beginLazyWait records that the work ctx runs under, if any, waits on a lazy
// evaluation attempt, and breaks the cycles the wait closes at foreign call
// joins. It returns the function that ends the record. The wait is recorded
// after the attempt is published and the lazy state's lock released, so that the
// two locks never nest, and the cycle is looked for in the same hold of callsMu
// that records the edge: of two waits that close a cycle, the later finds the
// earlier's edge.
func (c *Cache) beginLazyWait(ctx context.Context, attempt *lazyEvalAttempt) (end func()) {
	from := waitNodeOf(ctx)
	if from == nil {
		return func() {}
	}
	c.callsMu.Lock()
	if from.waitEnded() {
		// The wait holds nothing up, so no edge is recorded, and none is removed.
		c.callsMu.Unlock()
		return func() {}
	}
	from.waitSet().add(attempt, false, nil)
	c.checkLazyJoinCycleLocked(ctx, attempt)
	c.callsMu.Unlock()
	return func() {
		c.callsMu.Lock()
		from.waitSet().remove(attempt, false, nil)
		c.callsMu.Unlock()
	}
}

// endLazyAttempt marks the attempt's work over, so that what it left running
// waits for nothing it depends on.
func (c *Cache) endLazyAttempt(attempt *lazyEvalAttempt) {
	c.callsMu.Lock()
	attempt.ended = true
	c.callsMu.Unlock()
}
