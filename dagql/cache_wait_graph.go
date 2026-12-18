package dagql

import (
	"context"
	"log/slog"
)

// The cache's wait graph records which running work waits on which: its nodes
// are the runs of calls and the attempts of lazy evaluations, and an edge says
// that the work of one node waits on another while the wait lasts. A call or a
// lazy evaluation that would wait on work that waits on it, directly or through
// others, would wait forever, so each join looks for the cycle it would close.
//
// A wait is made from a context: the node it belongs to is the one the context
// runs the work of (CurrentWaitNode). A request that a module function's
// runtime, or a process in an exec, makes through its nested client is a new
// request that carries nothing of the context it was started from, so the
// engine hands the node over beside the call's recipe (ContextWithWaitNode),
// and the request's waits are recorded under it.
//
// Every edge is guarded by callsMu, as the graph of runs always was.

// waitNode is a node of the wait graph.
type waitNode interface {
	// waitSet returns the node's edges. callsMu guards them.
	waitSet() *waitSet
	// waitEnded reports whether the node's work is over, so that it waits for
	// nothing any more. callsMu must be held.
	waitEnded() bool
}

// waitSet is the edges that go out of a node: the work it waits on.
type waitSet struct {
	edges map[waitNode]*waitEdge
}

// waitEdge is the waits of one node on another. A wait that is a call of
// another session joining a run (a foreign call join) is a breakable one: the
// engine can release its waiter to run its call itself. Every other wait is
// not.
type waitEdge struct {
	// local counts the waits that cannot be broken.
	local int
	// foreign are the foreign call joins that wait now, oldest first.
	foreign []*foreignWaiter
}

func (s *waitSet) add(to waitNode, fw *foreignWaiter) {
	if s.edges == nil {
		s.edges = map[waitNode]*waitEdge{}
	}
	e := s.edges[to]
	if e == nil {
		e = &waitEdge{}
		s.edges[to] = e
	}
	if fw == nil {
		e.local++
		return
	}
	e.foreign = append(e.foreign, fw)
}

func (s *waitSet) remove(to waitNode, fw *foreignWaiter) {
	e := s.edges[to]
	if e == nil {
		return
	}
	if fw == nil {
		e.local--
	} else {
		for i, waiter := range e.foreign {
			if waiter == fw {
				e.foreign = append(e.foreign[:i], e.foreign[i+1:]...)
				break
			}
		}
	}
	if e.local <= 0 && len(e.foreign) == 0 {
		delete(s.edges, to)
	}
}

// activeForeign reports whether the foreign waiter still waits, and the run has
// not released it.
func activeForeign(fw *foreignWaiter) bool {
	return !fw.left && fw.excludedBy == ""
}

// active reports whether any wait on the edge still holds.
func (e *waitEdge) active() bool {
	if e.local > 0 {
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
	if e.local > 0 {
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

// WaitNode is the run of a call or the attempt of a lazy evaluation whose work
// a context runs, for the cache's wait graph. The engine hands it from a call
// to the requests of the nested client the call starts, which carry nothing of
// its context otherwise. Its zero value is no node.
type WaitNode struct {
	node waitNode
}

// IsZero reports whether the value is no node.
func (w WaitNode) IsZero() bool { return w.node == nil }

type waitNodeContextKey struct{}

// CurrentWaitNode returns the node whose work ctx runs, or the zero value for a
// context that runs no cached work.
func CurrentWaitNode(ctx context.Context) WaitNode {
	node, _ := ctx.Value(waitNodeContextKey{}).(waitNode)
	return WaitNode{node: node}
}

// ContextWithWaitNode returns ctx running the work of the node, as a context
// that does not belong to the work itself, such as a nested client's request,
// is made to. A zero node leaves ctx as it is.
func ContextWithWaitNode(ctx context.Context, w WaitNode) context.Context {
	if w.node == nil {
		return ctx
	}
	return context.WithValue(ctx, waitNodeContextKey{}, w.node)
}

func withWaitNode(ctx context.Context, node waitNode) context.Context {
	return context.WithValue(ctx, waitNodeContextKey{}, node)
}

func waitNodeOf(ctx context.Context) waitNode {
	node, _ := ctx.Value(waitNodeContextKey{}).(waitNode)
	return node
}

// addWaitLocked records that the work ctx runs under, if any, waits on to. The
// wait of a node whose work is over holds nothing up, so it is not recorded: a
// service that a run started, and that outlives it, makes its requests under
// the run's ended node. fw is the waiter when the wait is a foreign call join.
// callsMu must be held.
func addWaitLocked(ctx context.Context, to waitNode, fw *foreignWaiter) {
	from := waitNodeOf(ctx)
	if from == nil || from.waitEnded() {
		return
	}
	from.waitSet().add(to, fw)
}

// removeWait undoes addWaitLocked once the wait on to ends.
func (c *Cache) removeWait(ctx context.Context, to waitNode, fw *foreignWaiter) {
	from := waitNodeOf(ctx)
	if from == nil {
		return
	}
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	from.waitSet().remove(to, fw)
}

// sharedReleaseCycle is the reason a foreign waiter is released to break a cycle
// between runs of different sessions.
const sharedReleaseCycle = "cycle"

// checkJoinCycleLocked decides whether the work ctx runs under may join the run
// target, which would make it wait on it. A join that closes no cycle goes on.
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
func (c *Cache) checkJoinCycleLocked(ctx context.Context, target *ongoingCall, foreign bool) error {
	waiter := waitNodeOf(ctx)
	if waiter == nil || waiter.waitEnded() {
		return nil
	}
	if foreign {
		if _, found := waitPathLocked(target, waiter, (*waitEdge).active); found {
			c.sharedCycleRefusals.Add(1)
			slog.InfoContext(ctx, "a call of another session would close a cycle by joining a run, so it runs itself",
				"key", target.callConcurrencyKeys.callKey,
				"producerSession", target.producerSession,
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
	from.waitSet().add(attempt, nil)
	c.checkLazyJoinCycleLocked(ctx, attempt)
	c.callsMu.Unlock()
	return func() {
		c.callsMu.Lock()
		from.waitSet().remove(attempt, nil)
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
