package dagql

import (
	"context"
	"errors"
	"fmt"

	"github.com/dagger/dagger/engine"
)

func ArbitraryValueFunc(v any) func(context.Context) (any, error) {
	return func(context.Context) (any, error) {
		return v, nil
	}
}

type ArbitraryCachedResult interface {
	Value() any
	HitCache() bool
}

// sharedArbitraryResult is the in-memory-only cache entry for GetOrInitArbitrary values.
type sharedArbitraryResult struct {
	// id is the engine-lifetime-unique identity of this entry. A call key can
	// be legitimately reused after its entry is removed, so removal paths
	// compare ids to confirm a map entry is the one they hold.
	id      uint64
	callKey string

	value any
	err   error

	onRelease OnReleaseFunc

	waitCh chan struct{}
	// cancel is live only while the initializer callback is running. It must be
	// cleared at callback completion because the cancel closure retains the
	// detached context and all of its Query/server/engine capabilities.
	cancel  context.CancelCauseFunc
	waiters int

	ownerSessionCount int
}

type arbitraryResult struct {
	shared   *sharedArbitraryResult
	hitCache bool
}

var _ ArbitraryCachedResult = arbitraryResult{}

func (r arbitraryResult) Value() any {
	if r.shared == nil {
		return nil
	}
	return r.shared.value
}

func (r arbitraryResult) HitCache() bool {
	return r.hitCache
}

type arbitraryCacheContextKey struct {
	callKey string
}

func (c *Cache) GetOrInitArbitrary(
	ctx context.Context,
	sessionID string,
	callKey string,
	fn func(context.Context) (any, error),
) (ArbitraryCachedResult, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("get or init arbitrary %q: empty session ID", callKey)
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("get or init arbitrary %q: %w", callKey, err)
	}
	res, callErr := c.getOrInitArbitrary(ctx, sessionID, callKey, fn)
	if op.finish(callErr == nil && res != nil) {
		return nil, fmt.Errorf("get or init arbitrary %q: %w: %q", callKey, ErrCacheSessionReleased, sessionID)
	}
	return res, callErr
}

func (c *Cache) getOrInitArbitrary(
	ctx context.Context,
	sessionID string,
	callKey string,
	fn func(context.Context) (any, error),
) (ArbitraryCachedResult, error) {
	if callKey == "" {
		return nil, fmt.Errorf("cache call key is empty")
	}

	if ctx.Value(arbitraryCacheContextKey{callKey: callKey}) != nil {
		return nil, ErrCacheRecursiveCall
	}

	c.callsMu.Lock()
	if c.ongoingArbitraryCalls == nil {
		c.ongoingArbitraryCalls = make(map[string]*sharedArbitraryResult)
	}
	if c.completedArbitraryCalls == nil {
		c.completedArbitraryCalls = make(map[string]*sharedArbitraryResult)
	}

	if res := c.completedArbitraryCalls[callKey]; res != nil {
		ret := arbitraryResult{
			shared:   res,
			hitCache: true,
		}
		err := c.acquireSessionArbitraryLocked(sessionID, res)
		var onRelease OnReleaseFunc
		if err != nil {
			onRelease = c.removeUnownedArbitraryLocked(res)
		}
		c.callsMu.Unlock()
		if err != nil {
			return nil, errors.Join(err, runArbitraryOnRelease(ctx, onRelease))
		}
		return ret, nil
	}

	if res := c.ongoingArbitraryCalls[callKey]; res != nil {
		res.waiters++
		c.callsMu.Unlock()
		return c.waitArbitrary(ctx, sessionID, res, false)
	}

	// Arbitrary initializers are detached executable callbacks. Production
	// callers capture runtime-backed Query and engine capabilities, so one
	// shared-work scope must cover the callback regardless of how many waiters
	// join it. DetachClientScope preserves the existing last-waiter cancellation
	// semantics by removing caller cancellation before cancel is installed below.
	//
	// The value belongs to the sessions that ask for it, whichever of their
	// owner scopes asked first, and lasts as long as they do. So what its
	// initializer claims, and may keep a reference to in the value, the
	// session holds: not the asking scope, which may be released first.
	callCtx := context.WithValue(WithSessionOwnerScope(ctx), arbitraryCacheContextKey{callKey: callKey}, struct{}{})
	sharedWorkCtx, clientScopeLease, err := engine.DetachClientScope(
		callCtx,
		engine.ClientLeaseSharedWork,
		"arbitrary/"+callKey,
	)
	if err != nil {
		c.callsMu.Unlock()
		return nil, fmt.Errorf("acquire arbitrary client scope: %w", err)
	}
	callCtx, cancel := context.WithCancelCause(sharedWorkCtx)
	// The initializer can finish after every waiter leaves. Keep its value
	// handoff and any late release visible to Close independently of waiters.
	callbackOp, err := c.beginCacheOperation()
	if err != nil {
		cancel(err)
		clientScopeLease.Release()
		c.callsMu.Unlock()
		return nil, err
	}
	c.nextArbitraryResultID++
	res := &sharedArbitraryResult{
		id:      c.nextArbitraryResultID,
		callKey: callKey,

		waitCh:  make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	c.ongoingArbitraryCalls[callKey] = res

	go func() {
		defer callbackOp.finish(false)
		val, err := fn(callCtx)
		// Release lifecycle ownership before publishing callback completion so
		// every waiter observes the terminal lease transition on return.
		clientScopeLease.Release()

		c.callsMu.Lock()
		res.err = err
		if err == nil {
			res.value = val
			if onReleaser, ok := val.(OnReleaser); ok {
				res.onRelease = onReleaser.OnRelease
			}
		}
		// The callback no longer needs cancellation. Drop the cancel closure
		// before this result can become a completed cache entry so the cache does
		// not turn its detached runtime context into a cold capability.
		res.cancel = nil
		close(res.waitCh)
		onRelease := c.removeUnownedArbitraryLocked(res)
		c.callsMu.Unlock()
		if err := runArbitraryOnRelease(callCtx, onRelease); err != nil {
			c.recordReleaseCleanupError(sessionID, true, err)
		}
	}()

	c.callsMu.Unlock()
	return c.waitArbitrary(ctx, sessionID, res, true)
}

func (c *Cache) waitArbitrary(ctx context.Context, sessionID string, res *sharedArbitraryResult, isFirstCaller bool) (ArbitraryCachedResult, error) {
	var hitCache bool
	var err error

	select {
	case <-res.waitCh:
		hitCache = true
		err = res.err
	default:
		select {
		case <-res.waitCh:
			err = res.err
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
	}

	c.callsMu.Lock()
	res.waiters--
	if res.waiters == 0 && res.cancel != nil {
		res.cancel(err)
	}

	if err == nil {
		delete(c.ongoingArbitraryCalls, res.callKey)
		if existing := c.completedArbitraryCalls[res.callKey]; existing != nil {
			res = existing
		} else {
			c.completedArbitraryCalls[res.callKey] = res
		}

		if isFirstCaller {
			hitCache = false
		}
		ret := arbitraryResult{
			shared:   res,
			hitCache: hitCache,
		}
		claimErr := c.acquireSessionArbitraryLocked(sessionID, res)
		var onRelease OnReleaseFunc
		if claimErr != nil {
			onRelease = c.removeUnownedArbitraryLocked(res)
		}
		c.callsMu.Unlock()
		if claimErr != nil {
			return nil, errors.Join(claimErr, runArbitraryOnRelease(ctx, onRelease))
		}
		return ret, nil
	}

	onRelease := c.removeUnownedArbitraryLocked(res)

	c.callsMu.Unlock()
	return nil, errors.Join(err, runArbitraryOnRelease(ctx, onRelease))
}

// removeUnownedArbitraryLocked drops an arbitrary value that has neither a
// session owner nor an active waiter. The caller must hold callsMu.
func (c *Cache) removeUnownedArbitraryLocked(res *sharedArbitraryResult) OnReleaseFunc {
	if res == nil || res.ownerSessionCount != 0 || res.waiters != 0 {
		return nil
	}
	if existing := c.ongoingArbitraryCalls[res.callKey]; existing != nil && existing.id == res.id {
		delete(c.ongoingArbitraryCalls, res.callKey)
	}
	if existing := c.completedArbitraryCalls[res.callKey]; existing != nil && existing.id == res.id {
		delete(c.completedArbitraryCalls, res.callKey)
	}
	// Cancellation may have removed the entry before its value arrived.
	// Taking the callback once also covers that late completion without
	// touching a newer entry with the same call key.
	onRelease := res.onRelease
	res.onRelease = nil
	return onRelease
}

func runArbitraryOnRelease(ctx context.Context, onRelease OnReleaseFunc) error {
	if onRelease == nil {
		return nil
	}
	return onRelease(context.WithoutCancel(ctx))
}
