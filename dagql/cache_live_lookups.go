package dagql

import "context"

// The lookups that are made live, although the workspace's lock can pin them.
//
// The work that finds the value of an entry of the lock can make lookups that the lock has
// entries of its own for, as one that names a container's tag does. The value must stand for
// the world as it is, and not for those entries, and what the work looks up is no entry of
// the workspace's own. So the lock says nothing of the lookups made under such work, and none
// is recorded in it, whoever makes them: the work itself, the functions and execs it runs, or
// those that they run (RunContext).

type liveLookupsKey struct{}

// WithLiveLookups is ctx for work whose lookups are made live. The calls keyed to a cache
// scope (WithNamedPerClientCacheScope) are the scope's: the calls made under one scope share
// what a lookup found, and no call outside of it is answered with that.
func WithLiveLookups(ctx context.Context, scope string) context.Context {
	ctx = context.WithValue(ctx, liveLookupsKey{}, scope)
	return context.WithValue(ctx, perClientCacheScopeKey{}, scope)
}

// WithoutLiveLookups is ctx for work that finds in the lock what it looks up, whatever it is
// done for, as what starts a function does: it is of how the function's module runs.
func WithoutLiveLookups(ctx context.Context) context.Context {
	if !LiveLookups(ctx) {
		return ctx
	}
	return WithLiveLookups(ctx, "")
}

// LiveLookups reports whether the lookups made under ctx are live.
func LiveLookups(ctx context.Context) bool { return liveLookupsScope(ctx) != "" }

func liveLookupsScope(ctx context.Context) string {
	scope, _ := ctx.Value(liveLookupsKey{}).(string)
	return scope
}

// liveLookupsInput is the name of the input that KeyByLiveLookups sets.
const liveLookupsInput = "liveLookups"

// KeyByLiveLookups puts the scope of the lookups that are made live under ctx, if they are, into
// the cache identity of req, and leaves req as it is where they are not. It is for a call that
// runs code. The run of such a call isn't told of all that the code looks up: an exec doesn't
// say what its command looked up, nor a call with a TTL what its run did. So only the key keeps
// what was found live from the calls that the lock pins lookups for, and what the lock pinned
// from the live ones.
//
// The work under ctx, which makes the call, is noted to have read the lock. That keeps its own
// result to the scope where its key doesn't.
func KeyByLiveLookups(ctx context.Context, req *CallRequest) error {
	scope := liveLookupsScope(ctx)
	if scope == "" {
		return nil
	}
	MarkWorkspaceLockRead(ctx)
	return req.SetImplicitInput(ctx, liveLookupsInput, NewString(scope))
}
