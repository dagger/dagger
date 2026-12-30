package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// standForCallsTest makes calls the way a resolver's own calls reach the cache.
type standForCallsTest struct {
	t       *testing.T
	ctx     context.Context
	c       *Cache
	srv     *Server
	session string
}

func newStandForCallsTest(t *testing.T) *standForCallsTest {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	return &standForCallsTest{t: t, ctx: currentEntryTestSession(ctx, c, "session-1"), c: c, srv: srv, session: "session-1"}
}

// tryCall makes field's call under ctx, which is keyed by implicit, and is
// cached unless doNotCache is set. A cached call with ttl keeps its result that
// many seconds. The call answers with its field's name unless fn is given.
func (s *standForCallsTest) tryCall(ctx context.Context, field string, implicit *ResultCallArg, doNotCache bool, ttl int64, fn func(context.Context) (AnyResult, error)) (AnyResult, error) {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	if implicit != nil {
		frame.ImplicitInputs = []*ResultCallArg{implicit}
	}
	return s.c.GetOrInitCall(ctx, s.session, s.srv, &CallRequest{ResultCall: frame, TTL: ttl, DoNotCache: doNotCache, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
		if fn != nil {
			if res, err := fn(ctx); res != nil || err != nil {
				return res, err
			}
		}
		return NewResultForCall(String(field), frame)
	})
}

func (s *standForCallsTest) call(ctx context.Context, field string, implicit *ResultCallArg, ttl int64, fn func(context.Context) (AnyResult, error)) AnyResult {
	s.t.Helper()
	res, err := s.tryCall(ctx, field, implicit, false, ttl, fn)
	require.NoError(s.t, err)
	return res
}

// tryHit is tryCall for a call the cache must answer. A resolver runs on a
// goroutine of its own, so it returns what is wrong for the test to fail on.
func (s *standForCallsTest) tryHit(ctx context.Context, field string, implicit *ResultCallArg, ttl int64) error {
	res, err := s.tryCall(ctx, field, implicit, false, ttl, nil)
	if err == nil && !res.HitCache() {
		return fmt.Errorf("the call of %s ran", field)
	}
	return err
}

// input is the implicit input name with the value.
func (s *standForCallsTest) input(name, value string) *ResultCallArg {
	s.t.Helper()
	arg, err := resultCallArgFromInput(s.ctx, name, NewString(value), false)
	require.NoError(s.t, err)
	return arg
}

func (s *standForCallsTest) expiresAt(res AnyResult) int64 {
	s.c.egraphMu.RLock()
	defer s.c.egraphMu.RUnlock()
	return res.cacheSharedResult().expiresAtUnix
}

// bound is whether the result is its session's only.
func (s *standForCallsTest) bound(res AnyResult) bool {
	return res.cacheSharedResult().boundSession != ""
}

// A result that stands for the calls its resolver makes is its session's own as
// soon as one of them is keyed to the session, which a later session would make
// again, and is reused by every session otherwise.
func TestStandForCallsBindsToTheSessionOfACallKeyedToIt(t *testing.T) {
	s := newStandForCallsTest(t)
	const scope = "test-session-scope"
	SessionScopedInput(scope)
	perSession := s.input(PerSessionInput.Name, s.session)
	s.call(s.ctx, "warm", perSession, 0, nil)

	for _, tc := range []struct {
		name string
		// calls are what the resolver does once it stands for its calls.
		calls func(ctx context.Context) error
		bound bool
	}{
		{"a call cached across sessions", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "kept", nil, false, 0, nil)
			return err
		}, false},
		{"a call keyed to its session", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "per-session", perSession, false, 0, nil)
			return err
		}, true},
		{"a call keyed to its session that the cache answers", func(ctx context.Context) error {
			return s.tryHit(ctx, "warm", perSession, 0)
		}, true},
		{"a call keyed to its session that fails", func(ctx context.Context) error {
			failure := errors.New("the call failed")
			_, err := s.tryCall(ctx, "failing-per-session", perSession, false, 0, func(context.Context) (AnyResult, error) {
				return nil, failure
			})
			if !errors.Is(err, failure) {
				return fmt.Errorf("the call ended with %w, not its failure", err)
			}
			return nil
		}, true},
		// An uncached call runs again each time, so the calls it makes are the
		// resolver's own.
		{"an uncached call that makes one keyed to its session", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "routing", nil, true, 0, func(ctx context.Context) (AnyResult, error) {
				return s.tryCall(ctx, "routed-per-session", perSession, false, 0, nil)
			})
			return err
		}, true},
		{"an uncached call keyed to its session", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "uncached-per-session", perSession, true, 0, nil)
			return err
		}, false},
		// A cached call's result stands for the calls its resolver makes.
		{"a cached call that makes one keyed to its session", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "wrapper", nil, false, 0, func(ctx context.Context) (AnyResult, error) {
				return s.tryCall(ctx, "wrapped-per-session", perSession, false, 0, nil)
			})
			return err
		}, false},
		// An implicit input declared session-scoped keys its call to the session
		// whenever it has a value, as a tag lookup's scope does; empty, as for a
		// digest, it doesn't.
		{"a call with a session-scoped input", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "session-scoped", s.input(scope, s.session), false, 0, nil)
			return err
		}, true},
		{"a call whose session-scoped input is empty", func(ctx context.Context) error {
			_, err := s.tryCall(ctx, "unscoped", s.input(scope, ""), false, 0, nil)
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := s.call(s.ctx, "stands for "+tc.name, nil, 0, func(ctx context.Context) (AnyResult, error) {
				StandForCalls(ctx)
				return nil, tc.calls(ctx)
			})
			require.Equal(t, tc.bound, s.bound(res))
		})
	}

	// A resolver that doesn't say so stands for none of its calls: its key must
	// name what they read.
	plain := s.call(s.ctx, "stands for nothing", nil, 0, func(ctx context.Context) (AnyResult, error) {
		_, err := s.tryCall(ctx, "per-session", perSession, false, 0, nil)
		return nil, err
	})
	require.False(t, s.bound(plain))
}

// A call made once the resolver has returned is not the resolver's, though it
// is made under the facts of its run, as the calls of the run's publication are.
func TestStandForCallsEndsWithTheResolver(t *testing.T) {
	s := newStandForCallsTest(t)
	var facts *runFacts
	s.call(s.ctx, "outer", nil, 0, func(ctx context.Context) (AnyResult, error) {
		StandForCalls(ctx)
		facts = runFactsFrom(ctx)
		return nil, nil
	})

	late := func(field string) {
		s.call(withRunFacts(s.ctx, facts), field, s.input(PerSessionInput.Name, s.session), 60, func(ctx context.Context) (AnyResult, error) {
			DeclineReuse(ctx)
			return nil, nil
		})
	}
	late("late")
	require.False(t, facts.bound.Load())
	require.False(t, facts.alone.Load())
	require.Zero(t, facts.marks.expiresAt.Load())

	// The same call, while the run stands for its calls.
	facts.standsForCalls.Store(true)
	facts.releaseSessions, facts.releaseAll = nil, nil
	late("in time")
	require.True(t, facts.bound.Load())
	require.True(t, facts.alone.Load())
	require.NotZero(t, facts.marks.expiresAt.Load())
}

// A result that stands for a call kept for a time expires with that call's
// result, whose expiry a cache hit doesn't extend.
func TestStandForCallsTakesTheExpiryOfACallsResult(t *testing.T) {
	s := newStandForCallsTest(t)
	first := s.call(s.ctx, "timed", nil, 3600, nil)
	expiry := s.expiresAt(first)
	require.NotZero(t, expiry)

	time.Sleep(1100 * time.Millisecond)
	outer := s.call(s.ctx, "standing-for-timed", nil, 0, func(ctx context.Context) (AnyResult, error) {
		StandForCalls(ctx)
		_, longer := s.tryCall(ctx, "longer", nil, false, 7200, nil)
		timed := s.tryHit(ctx, "timed", nil, 3600)
		_, untimed := s.tryCall(ctx, "untimed", nil, false, 0, nil)
		return nil, errors.Join(longer, timed, untimed)
	})
	require.Equal(t, expiry, s.expiresAt(outer), "the result expires with the first of those it stands for")
	require.False(t, s.bound(outer), "a time limit doesn't bind the result to its session")

	// A resolver that doesn't stand for its calls keeps its result for as long
	// as its own call says.
	plain := s.call(s.ctx, "standing-for-nothing", nil, 0, func(ctx context.Context) (AnyResult, error) {
		return nil, s.tryHit(ctx, "timed", nil, 3600)
	})
	require.Zero(t, s.expiresAt(plain))

	// ExpireBy is the resolver's own say, and the earliest limit holds.
	limited := s.call(s.ctx, "limited", nil, 0, func(ctx context.Context) (AnyResult, error) {
		ExpireBy(ctx, expiry-10)
		ExpireBy(ctx, 0)
		ExpireBy(ctx, expiry)
		return nil, nil
	})
	require.Equal(t, expiry-10, s.expiresAt(limited))
}
