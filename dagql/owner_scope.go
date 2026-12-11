package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// An owner scope names who, within a session, holds the results a context
// claims. The cache records a session's ownership of a result as an edge
// from the session to the result. By default the edge belongs to the session
// itself and lasts until the session is released. A context that names an
// owner scope (WithOwnerScope) records its edges under that scope instead,
// and ReleaseOwnerScope drops a scope's edges while the session lives on:
// what only that scope held is collected, as it would be at the session's
// release, and what another scope, the session itself, a persisted edge or a
// dependent result also holds stays.
//
// A scope is an opaque key of the caller's choosing. The cache gives it no
// meaning beyond grouping the edges released together.

type ownerScopeKey struct{}

// WithOwnerScope returns a context whose claims on results are held by the
// owner scope named scope, within whichever session makes them. An empty
// scope is the session's own, which is what a context that names none
// claims under: its edges are released only with the session.
func WithOwnerScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, ownerScopeKey{}, scope)
}

// WithSessionOwnerScope returns a context whose claims are held by the
// session itself, whatever owner scope ctx named: for a value that must
// outlive the scope computing it, such as one a session-wide registry keeps.
func WithSessionOwnerScope(ctx context.Context) context.Context {
	if ownerScope(ctx) == "" {
		return ctx
	}
	return WithOwnerScope(ctx, "")
}

// CurrentOwnerScope returns the owner scope ctx claims results under, empty
// for the session's own.
func CurrentOwnerScope(ctx context.Context) string {
	return ownerScope(ctx)
}

func ownerScope(ctx context.Context) string {
	scope, _ := ctx.Value(ownerScopeKey{}).(string)
	return scope
}

// sessionResultEdgesLocked returns the edge set of a session's owner scope,
// creating it. The caller holds sessionMu.
func (c *Cache) sessionResultEdgesLocked(sessionID, scope string) map[sharedResultID]struct{} {
	if scope == "" {
		if c.sessionResultIDsBySession == nil {
			c.sessionResultIDsBySession = make(map[string]map[sharedResultID]struct{})
		}
		edges := c.sessionResultIDsBySession[sessionID]
		if edges == nil {
			edges = make(map[sharedResultID]struct{})
			c.sessionResultIDsBySession[sessionID] = edges
		}
		return edges
	}
	if c.sessionScopedResultIDs == nil {
		c.sessionScopedResultIDs = make(map[string]map[string]map[sharedResultID]struct{})
	}
	scopes := c.sessionScopedResultIDs[sessionID]
	if scopes == nil {
		scopes = make(map[string]map[sharedResultID]struct{})
		c.sessionScopedResultIDs[sessionID] = scopes
	}
	edges := scopes[scope]
	if edges == nil {
		edges = make(map[sharedResultID]struct{})
		scopes[scope] = edges
	}
	return edges
}

// eachSessionResultEdgesLocked calls fn with every session's edge sets: the
// session's own, under an empty scope, and each of its owner scopes'. It
// stops when fn returns false. The caller holds sessionMu.
func (c *Cache) eachSessionResultEdgesLocked(fn func(sessionID, scope string, resultIDs map[sharedResultID]struct{}) bool) {
	for sessionID, resultIDs := range c.sessionResultIDsBySession {
		if !fn(sessionID, "", resultIDs) {
			return
		}
	}
	for sessionID, scopes := range c.sessionScopedResultIDs {
		for scope, resultIDs := range scopes {
			if !fn(sessionID, scope, resultIDs) {
				return
			}
		}
	}
}

// sessionHoldsResultLocked reports whether any owner scope of the session,
// its own included, has an edge to the result. The caller holds sessionMu.
func (c *Cache) sessionHoldsResultLocked(sessionID string, resultID sharedResultID) bool {
	if _, held := c.sessionResultIDsBySession[sessionID][resultID]; held {
		return true
	}
	for _, resultIDs := range c.sessionScopedResultIDs[sessionID] {
		if _, held := resultIDs[resultID]; held {
			return true
		}
	}
	return false
}

// maxSessionReachVisits bounds the results one scope release visits to tell
// which of the scope's results the session still reaches. A result low in a
// large graph has thousands of dependents; past the bound a result counts as
// reached, which only keeps its records longer.
const maxSessionReachVisits = 4096

// sessionReach answers, for the results of a scope being released, whether
// the session still reaches each: holds it, or holds a result that depends
// on it, however indirectly. It remembers the results it found out of reach,
// so the releases of a chain's results walk the chain once.
type sessionReach struct {
	cache     *Cache
	sessionID string
	budget    int
	// unreached are results the session doesn't reach.
	unreached map[sharedResultID]struct{}
	queue     []sharedResultID
}

// reachesLocked reports whether the session reaches the result. The caller
// holds egraphMu and sessionMu.
func (r *sessionReach) reachesLocked(resultID sharedResultID) bool {
	if _, known := r.unreached[resultID]; known {
		return false
	}
	// Walk up from the result through its dependents, nearest first. Each
	// one visited that the session doesn't hold is out of reach too if the
	// walk ends without finding one it holds: its dependents are among the
	// result's.
	visited := map[sharedResultID]struct{}{resultID: {}}
	r.queue = append(r.queue[:0], resultID)
	for i := 0; i < len(r.queue); i++ {
		id := r.queue[i]
		if r.cache.sessionHoldsResultLocked(r.sessionID, id) {
			return true
		}
		if r.budget--; r.budget < 0 {
			return true
		}
		res := r.cache.resultsByID[id]
		if res == nil {
			continue
		}
		for _, parentID := range res.depParents {
			if _, known := r.unreached[parentID]; known {
				continue
			}
			if _, seen := visited[parentID]; !seen {
				visited[parentID] = struct{}{}
				r.queue = append(r.queue, parentID)
			}
		}
	}
	if r.unreached == nil {
		r.unreached = make(map[sharedResultID]struct{}, len(visited))
	}
	for id := range visited {
		r.unreached[id] = struct{}{}
	}
	return false
}

// HoldSessionResult records that the owner scope ctx names, within the
// session, holds res: the edge a cache hit, a load by ID or an attachment
// records for whoever obtains a result through the cache. It is for a holder
// that keeps a result outside any other result's dependencies, such as a
// registry that outlives the call that produced the value, and it must be
// called while something else still holds res. A detached result has no
// entry to hold and is left alone.
func (c *Cache) HoldSessionResult(ctx context.Context, sessionID string, res AnyResult) error {
	if c == nil || res == nil {
		return nil
	}
	if sessionID == "" {
		return errors.New("hold session result: empty session ID")
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return fmt.Errorf("hold session result: %w", err)
	}
	defer op.finish(false)
	return c.trackSessionResult(ctx, sessionID, res, true)
}

// HoldSessionResultID is HoldSessionResult for a result known only by its
// number, as a handle-form ID carries it. It reports whether the result is
// in the cache; one that is not, having been collected, is left alone.
func (c *Cache) HoldSessionResultID(ctx context.Context, sessionID string, resultID uint64) (bool, error) {
	if c == nil || resultID == 0 {
		return false, nil
	}
	if sessionID == "" {
		return false, errors.New("hold session result: empty session ID")
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return false, fmt.Errorf("hold session result: %w", err)
	}
	defer op.finish(false)

	read := c.readGraph(ctx, workDependency)
	defer read.Unlock()
	shared := c.resultsByID[sharedResultID(resultID)]
	if shared == nil {
		return false, nil
	}
	if _, _, err := c.acquireSessionResultLocked(ctx, sessionID, shared); err != nil {
		return false, err
	}
	return true, nil
}

// ownerScopePin counts the work running under an owner scope that outlived
// what started it, and whether a release of the scope waits for that work.
type ownerScopePin struct {
	count          int
	releasePending bool
}

// PinOwnerScope keeps the owner scope ctx claims under, within the session,
// from being released while work that outlives its starter runs under it: a
// shared call's callback that other callers joined, a lazy evaluation, a
// service. A release asked for meanwhile happens once the last pin is gone,
// so what the work obtained under the scope is not collected from under it.
// The returned function unpins, once. The session's own scope is never
// released before the session, and pinning it does nothing.
func (c *Cache) PinOwnerScope(ctx context.Context, sessionID string) (unpin func()) {
	scope := ownerScope(ctx)
	if c == nil || sessionID == "" || scope == "" {
		return func() {}
	}
	c.sessionMu.Lock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		c.sessionMu.Unlock()
		return func() {}
	}
	if c.sessionScopePins == nil {
		c.sessionScopePins = make(map[string]map[string]*ownerScopePin)
	}
	pins := c.sessionScopePins[sessionID]
	if pins == nil {
		pins = make(map[string]*ownerScopePin)
		c.sessionScopePins[sessionID] = pins
	}
	pin := pins[scope]
	if pin == nil {
		pin = &ownerScopePin{}
		pins[scope] = pin
	}
	pin.count++
	c.sessionMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.sessionMu.Lock()
			// The session's release drops its pins: nothing is left to do.
			if c.sessionScopePins[sessionID][scope] != pin {
				c.sessionMu.Unlock()
				return
			}
			pin.count--
			if pin.count > 0 {
				c.sessionMu.Unlock()
				return
			}
			delete(c.sessionScopePins[sessionID], scope)
			if len(c.sessionScopePins[sessionID]) == 0 {
				delete(c.sessionScopePins, sessionID)
			}
			release := pin.releasePending
			c.sessionMu.Unlock()
			if !release {
				return
			}
			if err := c.ReleaseOwnerScope(context.WithoutCancel(ctx), sessionID, scope); err != nil {
				slog.Warn("dagql cache owner scope release failed", "sessionID", sessionID, "scope", scope, "err", err)
			}
		})
	}
}

// pinOwnerScopeOf is PinOwnerScope for the session ctx's client is in.
func (c *Cache) pinOwnerScopeOf(ctx context.Context) (unpin func()) {
	if ownerScope(ctx) == "" {
		return func() {}
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return func() {}
	}
	return c.PinOwnerScope(ctx, clientMetadata.SessionID)
}

// ReleaseOwnerScope drops every edge the session's owner scope holds, and
// collects what that leaves unowned, as ReleaseSession does for a whole
// session: a result another scope of the session, the session itself,
// another session, a persisted edge or a dependent result still holds stays.
// The session's per-result records (the spans that returned a result, its
// lazy evaluation spans) go with each result the session no longer holds.
//
// The scope may be claimed under again afterwards; a release only covers
// the edges recorded before it. The session's own scope, the empty one, is
// released with the session and not here. Releasing a scope of a session
// that is being released is a no-op: the session's release covers it.
//
// While work that outlived its starter runs under the scope (PinOwnerScope),
// the release waits: it returns at once and happens when that work is done.
// Otherwise cleanup hooks of the collected results run before it returns.
func (c *Cache) ReleaseOwnerScope(ctx context.Context, sessionID, scope string) error {
	if c == nil {
		return nil
	}
	if sessionID == "" {
		return errors.New("release owner scope: empty session ID")
	}
	if scope == "" {
		return errors.New("release owner scope: the session's own scope is released with the session")
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		if errors.Is(err, ErrCacheSessionReleased) {
			return nil
		}
		return fmt.Errorf("release owner scope: %w", err)
	}
	defer op.finish(false)
	ctx, freed := withCacheRemoval(context.WithoutCancel(ctx), removalOwnerScopeRelease)

	step := c.lockGraphAs(ctx, "dagql.releaseOwnerScope")
	// Taking the edges out of the session's records and checking its
	// tombstone are one step under sessionMu: ReleaseSession sets the
	// tombstone before it snapshots those records, so each edge is released
	// exactly once, here or by the session's release.
	c.sessionMu.Lock()
	state := c.sessionLifecycle(sessionID)
	if state.lifecycle.Load()&cacheSessionReleasedBit != 0 {
		c.sessionMu.Unlock()
		c.unlockGraphAs(step)
		return nil
	}
	if pin := c.sessionScopePins[sessionID][scope]; pin != nil {
		// Work that outlived its starter still runs under the scope
		// (PinOwnerScope): the release happens when the last of it is done.
		pin.releasePending = true
		c.sessionMu.Unlock()
		c.unlockGraphAs(step)
		return nil
	}
	resultIDs := c.sessionScopedResultIDs[sessionID][scope]
	delete(c.sessionScopedResultIDs[sessionID], scope)
	if len(c.sessionScopedResultIDs[sessionID]) == 0 {
		delete(c.sessionScopedResultIDs, sessionID)
	}
	delete(c.sessionResultInstallSpans[sessionID], scope)
	c.noteScopeReleasedLocked(&state.stats, len(resultIDs))
	c.sessionMu.Unlock()

	var (
		rerr      error
		collected []sharedResultID
	)
	queue := make([]*sharedResult, 0, len(resultIDs))
	for resultID := range resultIDs {
		var err error
		queue, err = c.removeSessionResultLocked(ctx, sessionID, resultID, len(resultIDs), queue)
		rerr = errors.Join(rerr, err)
	}
	onReleases, collectErr := c.collectUnownedResultsIntoLocked(ctx, queue, &collected)
	rerr = errors.Join(rerr, collectErr)

	// Drop the session's lazy evaluation records of the results it can no
	// longer evaluate: the collected ones, and those of the scope's that
	// live on, under a persisted edge say, out of the session's reach. The
	// session reaches such a result again only by a new claim, which
	// records them anew. A result that a result the session holds depends
	// on keeps its records: evaluating the dependent evaluates it, under the
	// span that returned it.
	c.sessionMu.Lock()
	forget := func(resultID sharedResultID) {
		delete(c.sessionLazySpansBySession[sessionID], resultID)
		delete(c.sessionLazySpansProvisional[sessionID], resultID)
		delete(c.sessionLazyAnchors[sessionID], resultID)
	}
	for _, resultID := range collected {
		forget(resultID)
	}
	reach := sessionReach{cache: c, sessionID: sessionID, budget: maxSessionReachVisits}
	for resultID := range resultIDs {
		if c.resultsByID[resultID] != nil && !reach.reachesLocked(resultID) {
			forget(resultID)
		}
	}
	c.sessionMu.Unlock()
	c.partReads.forgetSessionResults(sessionID, collected)
	c.unlockGraphAs(step)

	rerr = errors.Join(rerr, runOnReleaseFuncs(ctx, onReleases))
	state.stats.freedByScopeRelease.add(freed.results.Load(), freed.bytes.Load())
	return rerr
}
