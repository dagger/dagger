package dagql

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func heldTestDigest(w *adoptTest, res AnyResult) digest.Digest {
	w.t.Helper()
	dig, err := HeldDigest(w.ctx, res)
	require.NoError(w.t, err)
	return dig
}

// d derives the content-preferred digest of a step that follows from another,
// which hasn't run, and a takes d's record of it. Each engine then runs the step
// below itself. The digest still names a service alike on both, and what holds
// the step on one engine isn't what holds it on the other.
func TestHeldDigestNamesTheRunBelowAReceivedStep(t *testing.T) {
	t.Parallel()

	a, d := landingTestEngine(t, "a"), landingTestEngine(t, "d")
	dRan := unboundTestStep(d)
	dTop := d.sel(d.sel(dRan, "pure"), "pure")
	preferred := contentPreferredTestDigest(t, d.c, dTop.cacheSharedResult())

	aRan := unboundTestStep(a)
	landed := landingTestMerge(t, a.ctx, a.c, uploadTestBundle(t, d.ctx, d.c, dTop))
	aTop := a.sel(a.sel(aRan, "pure"), "pure")
	require.Equal(t, landed[d.id(dTop)], a.id(aTop), "a has d's record of the step")

	d.evaluate(dRan)
	a.evaluate(aRan)
	require.Equal(t, preferred, contentPreferredTestDigest(t, a.c, aTop.cacheSharedResult()))
	require.NotEqual(t, heldTestDigest(d, dTop), heldTestDigest(a, aTop))
}

// What the cache learns of an input counts from then on, however far below.
func TestHeldDigestFollowsWhatItsInputsLearn(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	over := func(field string) AnyResult { return w.sel(w.sel(w.sel(nil, field), "pure"), "pure") }
	x, y := over("x"), over("y")
	require.NotEqual(t, heldTestDigest(w, x), heldTestDigest(w, y), "x and y can differ")
	w.equate("x", "y")
	require.Equal(t, heldTestDigest(w, x), heldTestDigest(w, y))
}

// A derivation takes each result once, however many paths lead to it.
func TestHeldDigestDerivesAResultOnce(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	require.NotEmpty(t, heldTestDigest(w, doubledTestChain(w, 40)))
}
