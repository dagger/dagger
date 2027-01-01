package dagql

import (
	"context"
	"sync/atomic"
)

// persistDeclineKey carries the persistDecline of the call whose resolver
// runs under a context.
type persistDeclineKey struct{}

// persistDecline records that a call's resolver declined to persist its
// result, whether it also bound the result to its session (BindToSession),
// whether it declined to have the result reused (DeclineReuse), and whether
// it said a cache hit answered it (AnsweredBy).
type persistDecline struct {
	declined, bound, reuseDeclined, answeredFromCache atomic.Bool
	// raise runs once, when the resolver first declines reuse: it releases
	// the callers that joined the call, which can't be answered with a result
	// of its own. Set before the resolver runs.
	raise func()
	// bindRun runs once, when the call is first known to be bound to its
	// session, whether the resolver bound it (BindToSession) or a call it made
	// shows that it will (CallScopes): no other session can be served the
	// result, so the callers of other sessions that joined the call are
	// released. Set before the resolver runs.
	bindRun     func()
	bindRunOnce atomic.Bool
}

// announceBound runs bindRun, if it has not run.
func (d *persistDecline) announceBound() {
	if d != nil && d.bindRun != nil && d.bindRunOnce.CompareAndSwap(false, true) {
		d.bindRun()
	}
}

// announceBoundRun tells the call whose resolver runs under ctx that its result
// will be bound to its session (persistDecline.announceBound).
func announceBoundRun(ctx context.Context) {
	d, _ := ctx.Value(persistDeclineKey{}).(*persistDecline)
	d.announceBound()
}

func (d *persistDecline) isDeclined() bool { return d != nil && d.declined.Load() }

func (d *persistDecline) isReuseDeclined() bool { return d != nil && d.reuseDeclined.Load() }

func (d *persistDecline) isBound() bool { return d != nil && d.bound.Load() }

func (d *persistDecline) isAnsweredFromCache() bool {
	return d != nil && d.answeredFromCache.Load()
}

// AnsweredBy tells the call whose resolver runs under ctx that res, the result
// of a call the resolver made, did the call's work: when res was a cache hit
// with nothing left to run, the call is shown as cached. A hit inside a
// resolver marks nothing by itself, because only the resolver knows whether
// the rest of what it did was work too.
//
// Like DeclinePersistence, it must be called with the resolver's own context,
// and does nothing outside a resolver the cache runs.
func AnsweredBy(ctx context.Context, res AnyResult) {
	d, _ := ctx.Value(persistDeclineKey{}).(*persistDecline)
	if d == nil || res == nil || !res.HitCache() || HasPendingLazyComputation(res) {
		return
	}
	d.answeredFromCache.Store(true)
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
	if d, _ := ctx.Value(persistDeclineKey{}).(*persistDecline); d != nil {
		d.declined.Store(true)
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
// Like DeclinePersistence, it must be called with the resolver's own
// context, and does nothing outside a resolver the cache runs.
func BindToSession(ctx context.Context) {
	if d, _ := ctx.Value(persistDeclineKey{}).(*persistDecline); d != nil {
		d.declined.Store(true)
		d.bound.Store(true)
		d.announceBound()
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
// Like DeclinePersistence, it must be called with the resolver's own context,
// and does nothing outside a resolver the cache runs.
func DeclineReuse(ctx context.Context) {
	d, _ := ctx.Value(persistDeclineKey{}).(*persistDecline)
	if d == nil {
		return
	}
	d.declined.Store(true)
	if d.reuseDeclined.CompareAndSwap(false, true) && d.raise != nil {
		d.raise()
	}
}
