package dagql

import (
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// pickTest is a cache whose results a test adds, and looks calls up in.
type pickTest struct {
	*testing.T
	c *Cache
}

func newPickTest(t *testing.T) *pickTest {
	c, err := NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	return &pickTest{T: t, c: c}
}

// gave is that a call of a field gave res, or a new result if that is nil.
func (p *pickTest) gave(field string, res *sharedResult, extras ...call.ExtraDigest) *sharedResult {
	p.Helper()
	frame := cacheTestIntCall(field, extras...)
	recipe := cacheTestCallDigest(frame)
	p.c.egraphMu.Lock()
	defer p.c.egraphMu.Unlock()
	if res == nil {
		p.c.initEgraphLocked()
		res = &sharedResult{id: p.c.takeResultIDs(1), hasValue: true, resultCall: frame}
		p.c.putResultLocked(res)
	}
	p.c.teachGraphLocked(p.Context(), res, graphCall(recipe, extras, digest.FromString(field), nil, nil, false))
	return res
}

// pick is the number of the result that a call of a field is given, or 0, and
// what found it. The call is no other's by its term.
func (p *pickTest) pick(field string, extras ...call.ExtraDigest) (sharedResultID, CacheHitRoute) {
	p.Helper()
	frame := cacheTestIntCall(field, extras...)
	recipe := cacheTestCallDigest(frame)
	p.c.egraphMu.RLock()
	defer p.c.egraphMu.RUnlock()
	match := p.c.lookupMatchForCallLocked("session", frame, recipe, digest.FromString("a new self"), nil, p.c.clockNow().Unix())
	if match.hit == nil {
		return 0, ""
	}
	return match.hit.id, match.route
}

func (p *pickTest) remove(res *sharedResult) {
	p.c.egraphMu.Lock()
	defer p.c.egraphMu.Unlock()
	p.c.removeResultFromEgraphLocked(p.Context(), res)
}

// Of the results posted under a call's recipe, a lookup takes the first that
// was, and not the one with the lowest number.
func TestALookupTakesTheFirstResultPostedUnderTheRecipe(t *testing.T) {
	t.Parallel()
	p := newPickTest(t)
	older := p.gave("x", nil)
	first := p.gave("k", nil)
	p.gave("k", older) // k returned the result of x
	require.Less(t, older.id, first.id)
	id, route := p.pick("k")
	require.Equal(t, first.id, id)
	require.Equal(t, CacheHitRouteRecipe, route)

	// One that is bound to the session comes before both.
	p.c.egraphMu.Lock()
	older.boundSession = "session"
	p.c.egraphMu.Unlock()
	id, _ = p.pick("k")
	require.Equal(t, older.id, id)
}

// An entry that takes another value in place comes after the results that were
// posted under a digest beside the old one.
func TestALookupTakesAReplacedValueLast(t *testing.T) {
	t.Parallel()
	p := newPickTest(t)
	replaced, beside := p.gave("a", nil), p.gave("b", nil)
	p.gave("k", replaced)
	p.gave("k", beside)
	id, _ := p.pick("k")
	require.Equal(t, replaced.id, id)

	p.c.egraphMu.Lock()
	replaced.expiresAtUnix = 1
	_, _, err := p.c.replaceResultValueInPlaceLocked(t.Context(), replaced, &sharedResult{hasValue: true, resultCall: cacheTestIntCall("a")}, 0)
	p.c.egraphMu.Unlock()
	require.NoError(t, err)
	id, _ = p.pick("k")
	require.Equal(t, beside.id, id)
	id, _ = p.pick("a")
	require.Equal(t, replaced.id, id, "it is still the one of its own recipe")
	p.remove(beside)
	id, _ = p.pick("k")
	require.Equal(t, replaced.id, id)
}

// A call that is given a result which is only equal to its recipe teaches that it
// was, however plain the call is: that result stays the one it is given, and what
// is equal by the call's term is known.
func TestAResultEqualToTheRecipeIsTaughtTheCall(t *testing.T) {
	t.Parallel()
	p := newPickTest(t)
	content := call.ExtraDigest{Digest: digest.FromString("content"), Label: call.ExtraDigestLabelContent}
	gone := p.gave("k", nil, content)
	equal := p.gave("x", nil, content)
	p.remove(gone)

	frame := cacheTestIntCall("k")
	recipe, self := cacheTestCallDigest(frame), digest.FromString("a new self")
	lookup := func(readOnly bool) (sharedResultID, bool) {
		t.Helper()
		p.c.egraphMu.Lock()
		defer p.c.egraphMu.Unlock()
		res, hit, _, needsWrite, err := p.c.lookupCacheForRequestLocked(t.Context(), "session", &CallRequest{ResultCall: frame}, recipe, "", self, nil, nil, readOnly)
		require.NoError(t, err)
		require.NotEqual(t, hit, needsWrite)
		if !hit {
			return 0, needsWrite
		}
		return res.cacheSharedResult().id, false
	}
	posted := func() bool {
		p.c.egraphMu.RLock()
		defer p.c.egraphMu.RUnlock()
		return p.c.digestFindsEntryLocked(recipe.String(), equal.id)
	}
	_, needsWrite := lookup(true)
	require.True(t, needsWrite)
	require.False(t, posted())
	id, _ := lookup(false)
	require.Equal(t, equal.id, id)
	require.True(t, posted())
	require.Equal(t, []uint64{uint64(equal.id)}, p.c.TermEntries(self, nil))

	// From then on it is as any repeated call.
	id, needsWrite = lookup(true)
	require.False(t, needsWrite)
	require.Equal(t, equal.id, id)
	p.gave("k", nil)
	id, _ = p.pick("k")
	require.Equal(t, equal.id, id, "it came first")
}

// A lookup takes a result that is equal to the call's recipe before one that
// another of the call's digests finds, though none is posted under the recipe.
func TestALookupTakesAResultEqualToTheRecipeFirst(t *testing.T) {
	t.Parallel()
	p := newPickTest(t)
	content := call.ExtraDigest{Digest: digest.FromString("content"), Label: call.ExtraDigestLabelContent}
	other := call.ExtraDigest{Digest: digest.FromString("other")}
	// The extra digests are no part of the recipe.
	gone := p.gave("k", nil, content)
	posted := p.gave("y", nil, other)
	equal := p.gave("x", nil, content)
	require.Less(t, posted.id, equal.id)
	p.remove(gone)

	id, route := p.pick("k", other)
	require.Equal(t, equal.id, id)
	require.Equal(t, CacheHitRouteRecipe, route)
	id, _ = p.pick("k")
	require.Equal(t, equal.id, id, "and if there is nothing else")
	id, route = p.pick("new", other)
	require.Equal(t, posted.id, id)
	require.Equal(t, CacheHitRouteDigest, route)
	id, _ = p.pick("new")
	require.Zero(t, id)
}
