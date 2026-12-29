package dagql

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// freeTestResult publishes, under session, a result whose request, response
// and content digests start as three classes and end as one.
func freeTestResult(t *testing.T, c *Cache, ctx context.Context, session, name string, value int) AnyResult {
	t.Helper()
	request := cacheTestIntCall(name + "-request")
	response := cacheTestIntCall(name + "-response")
	res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: request}, func(ctx context.Context) (AnyResult, error) {
		return cacheTestIntResult(response, value).(Result[Int]).WithContentDigest(ctx, digest.FromString(name))
	})
	require.NoError(t, err)
	require.False(t, res.HitCache())
	return res
}

// freeTestChild is the call "child" on parentCall: a term whose input is
// parentCall's class.
func freeTestChild(parentCall *ResultCall) *ResultCall {
	child := cacheTestIntCall("child")
	child.Receiver = &ResultCallRef{Call: parentCall}
	return child
}

// freeTestSlots returns how many classes there are, and how many a term or an
// entry uses.
func freeTestSlots(c *Cache) (slots, live int) {
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	return c.graph.Stats().Classes, testLiveEqClassesLocked(c)
}

// testLiveEqClassesLocked counts the classes that a term or an entry uses,
// by a walk. Requires egraphMu for writing.
func testLiveEqClassesLocked(c *Cache) int {
	live := map[eqClassID]struct{}{}
	for id := range c.graph.AllTerms() {
		term, _ := c.graph.ReadTerm(id)
		live[term.Output] = struct{}{}
		for _, input := range term.Inputs {
			live[input.Class] = struct{}{}
		}
	}
	for id := range c.resultsByID {
		live[c.classOfEntryLocked(id)] = struct{}{}
	}
	// 0 is an input with no digest, and an entry that nothing was told of.
	delete(live, 0)
	return len(live)
}

// A collection frees the classes it ends: once a session's release has
// collected its results and their children, every class left is one that a term or an entry uses, and the result that stays still
// hits.
func TestACollectionFreesTheClassesItEnds(t *testing.T) {
	t.Parallel()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	ctxA := cacheTestSessionContext(baseCtx, "ends-a")
	for i := range 4 {
		parent := freeTestResult(t, c, ctxA, "ends-a", fmt.Sprintf("ends-a-%d", i), i)
		parentCall, err := parent.ResultCall()
		require.NoError(t, err)
		child := freeTestChild(parentCall)
		_, err = c.GetOrInitCall(ctxA, "ends-a", noopTypeResolver{}, &CallRequest{ResultCall: child}, ValueFunc(cacheTestIntResult(child, 10+i)))
		require.NoError(t, err)
	}
	ctxB := cacheTestSessionContext(baseCtx, "ends-b")
	stays := cacheTestIntCall("ends-b")
	_, err = c.GetOrInitCall(ctxB, "ends-b", noopTypeResolver{}, &CallRequest{ResultCall: stays}, ValueFunc(cacheTestIntResult(stays, 7)))
	require.NoError(t, err)
	before, _ := freeTestSlots(c)

	require.NoError(t, c.ReleaseSession(ctxA, "ends-a"))
	slots, live := freeTestSlots(c)
	require.Less(t, slots, before, "the release ended classes")
	require.Equal(t, live, slots, "every class slot left in use is a live class")

	hit, err := c.GetOrInitCall(ctxB, "ends-b", noopTypeResolver{}, &CallRequest{ResultCall: stays}, func(context.Context) (AnyResult, error) {
		return nil, fmt.Errorf("the result that stays missed")
	})
	require.NoError(t, err)
	require.True(t, hit.HitCache())
	require.Equal(t, 7, cacheTestUnwrapInt(t, hit))
	require.NoError(t, c.ReleaseSession(ctxB, "ends-b"))
}

// A class that is joined into another is gone, and every digest of the joined
// classes still finds the entry.
func TestAJoinedClassIsGone(t *testing.T) {
	t.Parallel()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	ctxA := cacheTestSessionContext(baseCtx, "joined-a")
	res := freeTestResult(t, c, ctxA, "joined-a", "joined-a", 1)
	ctxB := cacheTestSessionContext(baseCtx, "joined-b")
	freeTestResult(t, c, ctxB, "joined-b", "joined-b", 2)
	require.NoError(t, c.ReleaseSession(ctxB, "joined-b"))

	slots, live := freeTestSlots(c)
	require.Equal(t, live, slots, "every class slot left in use is a live class")

	resCall, err := res.ResultCall()
	require.NoError(t, err)
	for _, dig := range []digest.Digest{
		cacheTestCallDigest(cacheTestIntCall("joined-a-request")),
		cacheTestCallDigest(resCall),
		digest.FromString("joined-a"),
	} {
		hit, ok, err := c.lookupCacheForDigests(ctxA, "joined-a", noopTypeResolver{}, dig, nil)
		require.NoError(t, err)
		require.True(t, ok, "digest %s finds the entry", dig)
		require.Equal(t, 1, cacheTestUnwrapInt(t, hit))
	}
	require.NoError(t, c.ReleaseSession(ctxA, "joined-a"))
}

// A dead class's number goes to a new class, and nothing of the dead class
// reaches that class's entries: a lookup through each digest the dead class
// held misses, and so does a call that took the dead class as its input,
// though the new class's entry has the same call over it.
func TestADeadClassesDigestsNeverReachTheClassThatTakesItsNumber(t *testing.T) {
	t.Parallel()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	// A result that stays, so that the e-graph isn't reset when A goes.
	ctxStays := cacheTestSessionContext(baseCtx, "reused-stays")
	freeTestResult(t, c, ctxStays, "reused-stays", "reused-stays", 0)
	ctxA := cacheTestSessionContext(baseCtx, "reused-a")
	a := freeTestResult(t, c, ctxA, "reused-a", "reused-a", 1)
	aCall, err := a.ResultCall()
	require.NoError(t, err)
	aChild := freeTestChild(aCall)
	_, err = c.GetOrInitCall(ctxA, "reused-a", noopTypeResolver{}, &CallRequest{ResultCall: aChild}, ValueFunc(cacheTestIntResult(aChild, 2)))
	require.NoError(t, err)
	c.egraphMu.Lock()
	dead := c.classOfDigestLocked(cacheTestCallDigest(aCall).String())
	deadDigests := slices.Collect(c.digestsOfClassLocked(dead))
	c.egraphMu.Unlock()
	require.NotZero(t, dead)
	require.GreaterOrEqual(t, len(deadDigests), 3)
	require.NoError(t, c.ReleaseSession(ctxA, "reused-a"))

	// New results, until one's class takes the dead class's number.
	ctxB := cacheTestSessionContext(baseCtx, "reused-b")
	var bCall *ResultCall
	for i := 0; i < 8 && bCall == nil; i++ {
		b := freeTestResult(t, c, ctxB, "reused-b", fmt.Sprintf("reused-b-%d", i), 100+i)
		call, err := b.ResultCall()
		require.NoError(t, err)
		c.egraphMu.Lock()
		if c.classOfDigestLocked(cacheTestCallDigest(call).String()) == dead {
			bCall = call
		}
		c.egraphMu.Unlock()
	}
	require.NotNil(t, bCall, "a new class takes the dead class's number")
	bChild := freeTestChild(bCall)
	_, err = c.GetOrInitCall(ctxB, "reused-b", noopTypeResolver{}, &CallRequest{ResultCall: bChild}, ValueFunc(cacheTestIntResult(bChild, 99)))
	require.NoError(t, err)

	ctxC := cacheTestSessionContext(baseCtx, "reused-c")
	for _, dig := range deadDigests {
		_, ok, err := c.lookupCacheForDigests(ctxC, "reused-c", noopTypeResolver{}, digest.Digest(dig), nil)
		require.NoError(t, err)
		require.False(t, ok, "the dead class's digest %s finds nothing", dig)
	}
	ran := false
	got, err := c.GetOrInitCall(ctxC, "reused-c", noopTypeResolver{}, &CallRequest{ResultCall: aChild}, func(context.Context) (AnyResult, error) {
		ran = true
		return cacheTestIntResult(aChild, 3), nil
	})
	require.NoError(t, err)
	require.True(t, ran, "the call over the dead class misses")
	require.Equal(t, 3, cacheTestUnwrapInt(t, got))
	require.NoError(t, c.ReleaseSession(ctxC, "reused-c"))
	require.NoError(t, c.ReleaseSession(ctxB, "reused-b"))
	require.NoError(t, c.ReleaseSession(ctxStays, "reused-stays"))
}

// Freed class numbers feed new classes: under a churn of sessions beside one
// result that stays, their numbers never grow past what one session holds at
// once.
func TestFreedClassNumbersFeedNewClasses(t *testing.T) {
	t.Parallel()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	ctxStays := cacheTestSessionContext(baseCtx, "churn-stays")
	freeTestResult(t, c, ctxStays, "churn-stays", "churn-stays", 1)
	most := eqClassID(0)
	for i := range 100 {
		session := fmt.Sprintf("churn-%d", i)
		ctx := cacheTestSessionContext(baseCtx, session)
		freeTestResult(t, c, ctx, session, session, i)
		c.egraphMu.RLock()
		for class := range c.graph.AllClasses() {
			if class > most {
				most = class
			}
		}
		c.egraphMu.RUnlock()
		require.NoError(t, c.ReleaseSession(ctx, session))
	}
	require.Less(t, most, eqClassID(16), "the numbers stay at what one session and the result that stays use")
	require.NoError(t, c.ReleaseSession(ctxStays, "churn-stays"))
}
