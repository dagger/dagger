package dagql

import (
	"context"
	"sync/atomic"

	"github.com/dagger/dagger/engine/slog"
)

// runFacts are what a run learns of its own result while its resolver runs:
// what the resolver's calls read, and how far the result can be reused. There
// is one per run (ongoingCall.facts), which only the start of a run puts in a
// context, so a call that isn't cached tells the run above it. The run's
// publication reads them once the resolver has returned.
type runFacts struct {
	// marks are what the resolver read of the commit its caller runs at, when
	// the call is keyed to its session (cachedReadContext), and the latest
	// expiry it allows the result (ExpireBy).
	marks readMarks
	// noPersist is whether the result gets no retention edge
	// (DeclinePersistence).
	noPersist atomic.Bool
	// bound is whether only the session of the run is served the result
	// (BindToSession).
	bound atomic.Bool
	// alone is whether no other call is answered with the result (DeclineReuse,
	// KeepToCaller).
	alone atomic.Bool
	// standsForCalls is whether the result is reused only as far as those of the
	// calls the resolver makes (StandForCalls). The run clears it when the
	// resolver returns: a call made after that is not the resolver's.
	standsForCalls atomic.Bool
	// world is what the resolver read of the world it runs in (worldReads).
	world atomic.Uint32
	// externalReads and bindingReads count its reads (worldReadCount).
	externalReads, bindingReads atomic.Uint32
	// releaseScopes releases the callers of other execution scopes that joined
	// the run, once world has anything, releaseSessions those of other sessions,
	// once bound is set, and releaseAll every caller, once alone is. Each runs at
	// most once, and is set before the resolver runs, where the run has it.
	releaseScopes, releaseSessions, releaseAll func()
}

// runFactsKey carries the runFacts of the run whose resolver runs under a
// context.
type runFactsKey struct{}

func withRunFacts(ctx context.Context, f *runFacts) context.Context {
	return context.WithValue(ctx, runFactsKey{}, f)
}

// runFactsFrom returns the facts of the run whose resolver runs under ctx, or
// nil outside a resolver the cache runs.
func runFactsFrom(ctx context.Context) *runFacts {
	f, _ := ctx.Value(runFactsKey{}).(*runFacts)
	return f
}

// bind is BindToSession for the run, and reports whether nothing had bound it.
func (f *runFacts) bind() bool {
	f.noPersist.Store(true)
	if !f.bound.CompareAndSwap(false, true) {
		return false
	}
	if f.releaseSessions != nil {
		f.releaseSessions()
	}
	return true
}

// standAlone is KeepToCaller for the run.
func (f *runFacts) standAlone() {
	f.noPersist.Store(true)
	if f.alone.CompareAndSwap(false, true) && f.releaseAll != nil {
		f.releaseAll()
	}
}

// observe notes what the resolver read of the world it runs in, which its call's
// key does not name (executionScope). The callers of other scopes that joined the
// run are released the first time, so a read is noted as it is made and not once
// the resolver returns. A run that uses a result which stands alone does too. It
// must not be called with the graph lock held. It returns the kinds of read that are
// the run's first.
func (f *runFacts) observe(reads worldReads) (first worldReads) {
	if reads == 0 {
		return 0
	}
	if reads&readStandsAlone != 0 {
		f.standAlone()
	}
	had := worldReads(f.world.Or(uint32(reads)))
	if had == 0 && f.releaseScopes != nil {
		f.releaseScopes()
	}
	return reads &^ had
}

// worldReads is what the resolver has read of its world so far.
func (f *runFacts) worldReads() worldReads {
	return worldReads(f.world.Load())
}

// worldReadCount is how many reads of its world the resolver has made so far.
func (f *runFacts) worldReadCount() worldReadCount {
	return worldReadCount{external: f.externalReads.Load(), binding: f.bindingReads.Load()}
}

// DeclinePersistence asks the cache not to persist the result of the call
// whose resolver runs under ctx, as if its field weren't persistable: the
// result gets no retention edge, so it isn't kept after the sessions using
// it end, and a later hit on it doesn't persist it either. A resolver of a
// persistable field calls it when only its result shows that keeping it
// would cost more than it saves, such as a large read. It must be called
// with the resolver's own context: a callback or lazy body the resolver
// starts shares its caller's mark, so a call there would decline for that
// caller. Outside a resolver the cache runs, it does nothing.
func DeclinePersistence(ctx context.Context) {
	if f := runFactsFrom(ctx); f != nil {
		f.noPersist.Store(true)
	}
}

// BindToSession makes the result of the call whose resolver runs under ctx
// usable only by the session that computed it, and declines to persist it.
// A resolver calls it when its result must not outlive its session though
// the call's key doesn't name the session: it stands for calls another
// session would make with another outcome, or for an outcome another session
// must make again. Other sessions are never served the result, whether its
// session still uses it or anything else still holds it: each computes its
// own. The cache gates the hit as it gates one on a session resource the
// session hasn't loaded, so what is built on the result is bound with it.
//
// The callers of other sessions that joined the call are released at once, to
// run it themselves, so the earliest moment the resolver knows is the right
// one. Like DeclinePersistence, it must be called with the resolver's own
// context, and does nothing outside a resolver the cache runs.
func BindToSession(ctx context.Context) {
	if f := runFactsFrom(ctx); f != nil {
		f.bind()
	}
}

// DeclineReuse makes the call whose resolver runs under ctx stand alone: no
// other call, in this session or another, is answered with its result or reads
// what is computed from it, and what the call returns is no one's but its
// caller's. A resolver calls it when its result depends on something the
// call's key doesn't name, such as an answer the user gave. It implies
// DeclinePersistence.
//
// Unlike a result that expires at once (ExpireBy), the result stays alive, so
// the calls made on it are cached as any call is, under the result's own
// recipe, which no other result shares: the recipe of a result that declined
// reuse is its call's recipe with an input of its own, as PerCallInput gives
// one to a call before it runs. A result the cache already holds (CacheBacked)
// keeps its own expiry and recipe for every other caller, and this call isn't
// taught to it.
//
// The callers that joined the call before it was made are released at once:
// each runs the call itself, with its own resolver, as a caller that arrives
// later does. The earliest moment the resolver knows is the right one: a
// resolver that waits for an answer declines before it asks, so the callers
// don't wait for an answer that isn't theirs.
//
// The call that made it uses a result that no other call may, and so may none use its
// own (readStandsAlone).
//
// Like DeclinePersistence, it must be called with the resolver's own context,
// and does nothing outside a resolver the cache runs.
func DeclineReuse(ctx context.Context) {
	if f := runFactsFrom(ctx); f != nil {
		f.world.Or(uint32(readStandsAlone))
		f.standAlone()
	}
}

// KeepToCaller keeps the result of the call whose resolver runs under ctx to the
// call that made it. No other call is answered with it, as DeclineReuse has it, but
// the reason is nothing to that one: it is something that the key of the resolver's
// call doesn't name and the key of its caller does, as the commit is at which the
// runtime of a module was built for one call of its functions.
func KeepToCaller(ctx context.Context) {
	if f := runFactsFrom(ctx); f != nil {
		f.standAlone()
	}
}

// ExpireBy keeps the result of the call whose resolver runs under ctx from
// being reused after expiresAtUnix, as a TTL would, when the result stands
// for others that expire then. Zero sets no limit. Like DeclinePersistence,
// it must be called with the resolver's own context, and does nothing
// outside a resolver the cache runs.
//
// A resolver returning a result the cache already holds (see CacheBacked)
// publishes that very result as its own: the limit then applies to it, for
// every call reaching it.
func ExpireBy(ctx context.Context, expiresAtUnix int64) {
	if f := runFactsFrom(ctx); f != nil {
		f.marks.expireBy(expiresAtUnix)
	}
}

// StandForCalls declares that the result of the call whose resolver runs under
// ctx stands for the calls the resolver makes from here on, and is reused only
// as far as their results are:
//
//   - in its own session only, once the resolver makes a call that is keyed per
//     call, session or client, since another session would make it again
//     (BindToSession);
//   - not past the earliest expiry of their results (ExpireBy);
//   - by no other call, once one of them declined reuse of its result, even if
//     that call then failed (DeclineReuse).
//
// Only the calls the resolver makes itself count. A cached call's result stands
// for the calls its own resolver makes. An uncached call runs again each time,
// so it counts for nothing, and the calls it makes are the resolver's.
//
// Like DeclinePersistence, it must be called with the resolver's own context,
// and does nothing outside a resolver the cache runs.
func StandForCalls(ctx context.Context) {
	if f := runFactsFrom(ctx); f != nil {
		f.standsForCalls.Store(true)
	}
}

// standsFor reports whether the run's result stands for the call of req, which
// its resolver makes (StandForCalls).
func (f *runFacts) standsFor(req *CallRequest) bool {
	return f != nil && f.standsForCalls.Load() && req != nil && req.ResultCall != nil && !req.DoNotCache
}

// takeCallBinding binds a run that stands for the call of req to its session
// when the call is keyed to it. It is told as its resolver, running under ctx,
// makes the call, and not once the call returns, so that the callers of other
// sessions that joined the run don't wait for a result that is not for them.
func (f *runFacts) takeCallBinding(ctx context.Context, req *CallRequest) {
	if !f.standsFor(req) || !req.ResultCall.SessionBound() || !f.bind() {
		return
	}
	boundBy := req.Field
	if req.ReceiverTypeName != "" {
		boundBy = req.ReceiverTypeName + "." + req.Field
	}
	slog.Debug("result bound to its session", "caller", CallerRecipe(ctx), "boundBy", boundBy)
}

// takeCallDecline makes a run that stands for the call of req stand alone when
// the call declined reuse of its result, which its resolver decides while it
// runs, and whether or not the call then failed.
func (f *runFacts) takeCallDecline(req *CallRequest, declined bool) {
	if declined && f.standsFor(req) {
		f.standAlone()
	}
}

// takeCallExpiry limits the result of a run that stands for the call of req to
// the expiry of res, which the call returned.
func (c *Cache) takeCallExpiry(ctx context.Context, f *runFacts, req *CallRequest, res AnyResult) {
	if res == nil || !f.standsFor(req) {
		return
	}
	shared := res.cacheSharedResult()
	if shared == nil {
		return
	}
	read := c.readLockGraphGathered(ctx, workPublication)
	expiresAt := shared.expiresAtUnix
	read.Unlock()
	f.marks.expireBy(expiresAt)
}
