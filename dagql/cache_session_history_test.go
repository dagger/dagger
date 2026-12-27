package dagql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"
)

// A session-scoped call, such as Container.from on a tag, has a new recipe in
// every session, and returns the result of a call every session shares, such
// as Container.from on the digest the tag resolves to. On a long-lived engine
// that shared result gathers an identity for every session that ever reached
// it, so a session's calls must cost the same however many sessions came
// before.
//
// The test compares a cache that 10,000 sessions have used with a new cache, in
// batches of 100 sessions that take turns, and takes each side's quickest
// batch. Taking turns gives both sides a similar exposure to changes in the
// machine's load, which two samples taken seconds apart, with the 10,000
// sessions between them, did not have, and a quickest batch leaves out a pause
// that hits only some of the batches. Each round has a new cache of its own, so
// that the new side never has more than 100 sessions behind it. The used cache
// runs 100 more sessions in each round, so its quickest batch can come after as
// many as 11,900.
func TestCacheSessionScopedCallCostDoesNotGrowWithEarlierSessions(t *testing.T) {
	t.Parallel()

	used := newSessionScopedCalls(t)
	used.run(10_000)
	history := used.sessions

	var newBest, usedBest time.Duration
	for round := range 20 {
		fresh := newSessionScopedCalls(t)
		var freshTook, usedTook time.Duration
		if round%2 == 0 {
			freshTook = fresh.run(100)
			usedTook = used.run(100)
		} else {
			usedTook = used.run(100)
			freshTook = fresh.run(100)
		}
		if round == 0 {
			newBest, usedBest = freshTook, usedTook
		} else {
			newBest, usedBest = min(newBest, freshTook), min(usedBest, usedTook)
		}
		fresh.verify()
	}
	used.verify()

	used.cache.egraphMu.RLock()
	terms := 0
	for range used.cache.graph.Terms(used.cache.classOfEntryLocked(used.sharedID)) {
		terms++
	}
	used.cache.egraphMu.RUnlock()
	assert.Assert(t, terms > 10_000, "the shared result should hold every session's identity, has %d", terms)
	t.Logf("100 sessions took %s on a new cache and %s after at least %d earlier sessions", newBest, usedBest, history)
	assert.Assert(t, usedBest < 3*newBest,
		"100 sessions took %s after at least %d earlier sessions, against %s on a new cache", usedBest, history, newBest)
}

// sessionScopedCalls runs sessions on one cache, as a session-scoped call
// makes them.
type sessionScopedCalls struct {
	t        *testing.T
	cache    *Cache
	pinned   *ResultCall
	content  digest.Digest
	sharedID sharedResultID
	sessions int
}

func newSessionScopedCalls(t *testing.T) *sessionScopedCalls {
	t.Helper()
	c, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	// TestMain walks the whole e-graph to check the classes at a sample of the
	// collections, and the sessions' time would include the walks, so the test
	// checks each cache once its sessions have run.
	uncheckedCaches.Store(c, struct{}{})
	t.Cleanup(func() { uncheckedCaches.Delete(c) })
	return &sessionScopedCalls{
		t:       t,
		cache:   c,
		pinned:  cacheTestIntCall("from-pinned"),
		content: digest.FromString("session-scoped-content"),
	}
}

// run runs n sessions that each call their own recipe twice, a publication
// and a hit, then end, and returns how long they took.
func (s *sessionScopedCalls) run(n int) time.Duration {
	start := time.Now()
	for range n {
		s.sessions++
		sessionID := fmt.Sprintf("session-%d", s.sessions)
		ctx := ContextWithCache(engine.ContextWithClientMetadata(s.t.Context(), &engine.ClientMetadata{
			ClientID:  sessionID,
			SessionID: sessionID,
		}), s.cache)
		req := cacheTestIntCall("from-" + sessionID)
		for range 2 {
			res, err := s.cache.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{
				ResultCall:    req,
				IsPersistable: true,
			}, func(ctx context.Context) (AnyResult, error) {
				return s.cache.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{
					ResultCall:    s.pinned,
					IsPersistable: true,
				}, func(ctx context.Context) (AnyResult, error) {
					return cacheTestIntResult(s.pinned, 1).(Result[Int]).WithContentDigest(ctx, s.content)
				})
			})
			assert.NilError(s.t, err)
			if s.sharedID == 0 {
				s.sharedID = res.cacheSharedResult().id
			}
			assert.Equal(s.t, s.sharedID, res.cacheSharedResult().id, "every session must share the one result")
		}
		assert.NilError(s.t, s.cache.ReleaseSession(ctx, sessionID))
	}
	return time.Since(start)
}

// verify checks the cache's classes, as TestMain does at its collections.
func (s *sessionScopedCalls) verify() {
	s.cache.egraphMu.RLock()
	defer s.cache.egraphMu.RUnlock()
	assert.NilError(s.t, s.cache.verifyGraphLocked())
}
