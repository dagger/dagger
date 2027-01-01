package dagql

import "context"

// executionScope is where a call runs: its session, and its world there.
//
// A resolver can read more than its call's key names, such as the workspace
// that is bound into the context it runs in, or the files of the client that
// the workspace is on. That is the world of the call. Calls of one session with
// one key can have different worlds, as the checks of two workspaces that share
// a body do.
//
// A call may join a run of another scope, since most runs read nothing of their
// world. Once a run's resolver reads something of it (runFacts.observe), the run
// is for the callers of its own scope alone: it releases the others at once, each
// to make the call itself in a run of its own scope, and takes no more of them
// (keepRunToItsScope). What the workspace's lock says is the exception: it can be the
// same in two scopes, and the callers find out (cache_lock_waiters.go).
type executionScope struct {
	session string
	// world is the name of the call's world: what the engine says of it
	// (WithExecutionWorld), and the cache scope its context names
	// (WithPerClientCacheScope), as the work that resolves lookups with another
	// lock than the workspace's does. It is empty where there is neither. A name
	// means something only within its session.
	world string
}

// WithExecutionWorld sets what names the world of a call that is made under a
// context: whatever the call can read that neither its key nor its session names.
// Two calls of one session have the same name only if they would read the same.
//
// The cache asks for the name of each call that misses, between the call's lookup
// and its look for a run to join, so it must be cheap, and it must take no lock
// that a run's indexing holds (getOrInitCallInner). The context has no read
// state, since naming a world reads nothing of it.
func WithExecutionWorld(world func(context.Context) string) CacheOption {
	return func(c *Cache) { c.executionWorld = world }
}

// scopeOfCall is the scope of a call that the session makes under ctx.
func (c *Cache) scopeOfCall(ctx context.Context, sessionID string) executionScope {
	scope := executionScope{session: sessionID}
	if c.executionWorld != nil {
		scope.world = c.executionWorld(WithoutReadState(ctx))
	}
	if cacheScope, _ := ctx.Value(perClientCacheScopeKey{}).(string); cacheScope != "" {
		scope.world += " scope=" + cacheScope
	}
	return scope
}

// scope is the scope of the call that started the run.
func (oc *ongoingCall) scope() executionScope {
	return executionScope{session: oc.producerSession, world: oc.producerWorld}
}

// takesLocked reports whether oc, a run with the key and the concurrency key of
// a call, takes a join from the call, which runs in the scope. A run takes every
// call of its own scope. It takes one of another scope until its resolver reads
// something of its world, but not one that was sent to run itself after it waited
// for a run of another scope (ownRun): a run could send it back each time it
// asked, as a run does whose own work waits on the call. callsMu must be held.
func (oc *ongoingCall) takesLocked(scope executionScope, ownRun bool) bool {
	return oc.scope() == scope || !ownRun && !oc.ownScopeOnly
}

// keepRunToItsScope is what a run does when its resolver first reads something
// of its world: no call of another scope joins it from now on, and the callers of
// other scopes that joined it are released at once, to make the call themselves.
// Callers of its own scope keep joining it.
func (c *Cache) keepRunToItsScope(oc *ongoingCall) {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if oc.workEnded {
		// The resolver has returned, so what still runs under it, such as a
		// service it left, reads nothing that the result came from.
		return
	}
	oc.ownScopeOnly = true
	c.unindexSharedRunLocked(oc)
	for _, fw := range oc.foreignWaitersLocked() {
		excludeForeignLocked(fw, sharedReleaseObserved)
	}
}
