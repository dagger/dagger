package dagql

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/internal/testutil/cachetest"
)

// dropEdge has only what holds res keep it.
func (w *adoptTest) dropEdge(res AnyResult) {
	w.t.Helper()
	_, _, err := w.c.removePersistedEdge(w.ctx, w.id(res))
	require.NoError(w.t, err)
}

// cached reports whether the cache still has the entry id.
func (w *adoptTest) cached(id sharedResultID) bool {
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	return w.c.resultsByID[id] != nil
}

// requireCollected fails the test if the cache keeps the entry id. A run of its
// step holds it for a moment after the run is answered.
func (w *adoptTest) requireCollected(id sharedResultID) {
	w.t.Helper()
	require.Eventually(w.t, func() bool { return !w.cached(id) }, 10*time.Second, time.Millisecond)
}

// requireEmptied ends the server's session and prunes everything, which leaves
// nothing but what a circle of owners holds. The prune runs once, so it waits
// for the session's cleanup first: a release that finds an operation of the
// session active, such as the end of a lazy evaluation that has answered, leaves
// the cleanup to that operation, and the session holds its entries till then.
func (w *adoptTest) requireEmptied() {
	w.t.Helper()
	cachetest.ReleaseSessionAndWait(w.t, w.ctx, w.c, cacheTestSessionID(w.t, w.ctx))
	_, err := w.c.Prune(w.ctx, []CachePrunePolicy{{All: true}})
	require.NoError(w.t, err)
	require.Eventually(w.t, func() bool { return w.c.Size() == 0 }, 10*time.Second, time.Millisecond)
}

// newKeptTest is an adoptTest whose entry u, which w.ctx holds, took its run from
// source, which no session holds.
func newKeptTest(t *testing.T, path string) (w *adoptTest, u, source AnyResult) {
	t.Helper()
	w = newAdoptTest(t, path)
	maker := w.session("maker")
	source, u = w.made(maker, "x"), w.made(w.ctx, "y")
	require.Equal(t, "run-1", w.snapshotIn(maker, source))
	w.equate()
	require.Equal(t, entryAdopted, landingTestEntry(t, w.c, w.id(u)).state)
	// The run of source's step ends its operation on maker after it answers, and
	// a release that finds it active leaves the cleanup to it, so wait for it, or
	// maker may still hold source when the test returns.
	cachetest.ReleaseSessionAndWait(t, maker, w.c, "maker")
	return w, u, source
}

// An entry that took a run has its files from the entry it took it from, so that
// one stays while the first does, expired or not, and goes with it.
func TestCacheEntryKeepsWhereItsRunIsFrom(t *testing.T) {
	t.Parallel()

	w, u, source := newKeptTest(t, "")
	from := w.id(source)
	mergeTestExpire(w.c, source.cacheSharedResult())
	w.dropEdge(source)
	require.Equal(t, "run-1", w.evaluate(u))
	require.EqualValues(t, 1, w.steps.runs.Load())

	require.True(t, w.cached(from))
	w.dropEdge(u)
	cacheTestReleaseSession(t, w.c, w.ctx)
	w.requireCollected(from)
}

// A prune frees nothing by giving up an entry that one in use keeps, so it
// leaves it.
func TestCachePruneLeavesWhatAnEntryInUseKeeps(t *testing.T) {
	t.Parallel()

	w, _, source := newKeptTest(t, "")
	report, err := w.c.Prune(w.ctx, []CachePrunePolicy{{All: true}})
	require.NoError(t, err)
	require.Empty(t, report.Entries)
	require.True(t, w.keeps(source))
}

// A restart doesn't have an entry keep another, so one that nothing else holds
// isn't saved: nothing would ever collect it.
func TestCacheKeptEntryIsNotSavedForItsKeeper(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	w, u, source := newKeptTest(t, path)
	took, from := w.id(u), w.id(source)
	w.dropEdge(source)
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.True(t, w.cached(from))
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	require.Equal(t, CachePersistenceResetNone, w.c.PersistenceResetReason())
	require.True(t, w.cached(took))
	w.requireCollected(from)
}

// Of two entries of a call, one of which is computed from the other, the other
// takes no run from the first, and gives up what it keeps of it once that comes to
// be: each would hold the other for good.
func TestCacheEntryKeepsNothingThatDependsOnIt(t *testing.T) {
	t.Parallel()

	t.Run("computed from it before", func(t *testing.T) {
		t.Parallel()

		w := newAdoptTest(t, "")
		y := w.sel(nil, "y")
		u := w.sel(y, "lazy")
		over := w.sel(u, "pure")
		source := w.sel(over, "lazy")
		require.Equal(t, "run-1", w.evaluate(source))
		content := digest.FromString("the same input")
		require.NoError(t, w.c.TeachContentDigest(w.ctx, y, content))
		require.NoError(t, w.c.TeachContentDigest(w.ctx, over, content))
		require.Equal(t, entryUnrun, landingTestEntry(t, w.c, w.id(u)).state)
		w.requireEmptied()
	})

	t.Run("made to depend on it after", func(t *testing.T) {
		t.Parallel()

		w, u, source := newKeptTest(t, "")
		require.NoError(t, w.c.AddExplicitDependency(w.ctx, source, u, "test"))
		w.requireEmptied()
	})

	// Each owns the next here, by a dependency or by the owner of an offer:
	// row -> between -> keeper, which keeps kept -> row.
	for _, by := range []string{"dependencies", "offers"} {
		t.Run("made to depend on it after, through "+by+" of others", func(t *testing.T) {
			t.Parallel()

			w := landingTestEngine(t, "w")
			row, keeper := w.sel(nil, "x"), w.sel(nil, "y")
			between, kept := unboundTestStep(w), w.sel(w.sel(nil, "z"), "lazy")
			own := func(owner, owned AnyResult) {
				t.Helper()
				if by == "offers" {
					mergeTestOfferOn(t, w.ctx, w.c, owner, "/", owned)
					return
				}
				require.NoError(t, w.c.AddExplicitDependency(w.ctx, owner, owned, "test"))
			}
			own(between, keeper)
			own(kept, row)
			w.c.egraphMu.Lock()
			w.c.keepRowLocked(w.ctx, keeper.cacheSharedResult(), kept.cacheSharedResult())
			w.c.egraphMu.Unlock()
			require.NoError(t, w.c.AddExplicitDependency(w.ctx, row, between, "test"))
			require.Empty(t, keeper.cacheSharedResult().keepsLocked())
			w.requireEmptied()
		})
	}
}

// An offer whose owner depends on an entry that took the run of the offer's
// receiver is taken all the same, and that entry gives up what it kept: whether
// the merge that brings the run has the offer, or a later one, or the offer takes
// the place of another.
func TestCacheOfferComesBeforeWhatAnEntryKeeps(t *testing.T) {
	t.Parallel()

	for _, comes := range []string{"with the run", "later", "in place of another"} {
		t.Run(comes, func(t *testing.T) {
			t.Parallel()

			a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
			ran := unboundTestStep(a)
			owner := a.sel(a.sel(nil, "base"), "pure")
			a.evaluate(ran)
			run := landingTestRunOf(a, ran)
			// offered is a's run with an offer of its file, whose owner names
			// deps.
			offered := func(deps ...AnyResult) ValueBundle {
				t.Helper()
				bundle := landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, append(deps, ran)...), ran, true)
				for _, dep := range deps {
					names := &bundle.Outputs[len(bundle.Outputs)-1].Owner.DependencyIDs
					*names = append(*names, uint64(rowOf(t, bundle, dep).Ordinal))
				}
				return bundle
			}

			unrun := unboundTestStep(b)
			above := b.sel(b.sel(nil, "base"), "pure")
			require.NoError(t, b.c.AddExplicitDependency(b.ctx, above, unrun, "test"))
			var number sharedResultID
			if comes != "with the run" {
				number = landingTestMerge(t, b.ctx, b.c, offered())[a.id(ran)]
				require.Len(t, unrun.cacheSharedResult().keepsLocked(), 1)
				require.Equal(t, number, unrun.cacheSharedResult().keepsLocked()[0].id)
			}
			if comes == "in place of another" {
				landed, err := b.c.LoadResultByResultID(b.ctx, "test-session", b.srv, uint64(number))
				require.NoError(t, err)
				mergeTestOfferOn(t, b.ctx, b.c, landed, "/", above)
			} else {
				landed := landingTestMerge(t, b.ctx, b.c, offered(owner))
				require.Equal(t, b.id(above), landed[a.id(owner)])
				number = landed[a.id(ran)]
			}
			adopted := landingTestEntry(t, b.c, b.id(unrun))
			require.Equal(t, entryAdopted, adopted.state)
			require.Equal(t, &run, adopted.run)
			require.Equal(t, entryRan, landingTestEntry(t, b.c, number).state)
			require.Empty(t, unrun.cacheSharedResult().keepsLocked())
			b.requireEmptied()
		})
	}
}

// A call can return an entry that the cache holds, which then depends on the
// session resources that the call's resolver borrowed. A kept entry that gives way
// to that is collected.
func TestCacheBorrowedResourceComesBeforeWhatAnEntryKeeps(t *testing.T) {
	t.Parallel()

	w, u, source := newKeptTest(t, "")
	w.dropEdge(source)
	// source is made from x.
	x := w.sel(nil, "x")
	resource := w.sel(w.sel(nil, "base"), "pure")
	w.restrict(resource, w.ctx, "a resource")
	require.NoError(t, w.c.AddExplicitDependency(w.ctx, resource, u, "test"))
	Fields[cacheTestQuery]{
		NodeFunc("borrows", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			held, ok := x.(ObjectResult[*adoptTestValue])
			require.True(t, ok)
			return held, RequireSessionResourcesOf(ctx, resource)
		}),
	}.Install(w.srv)
	require.True(t, w.cached(w.id(source)))

	require.Equal(t, w.id(x), w.id(w.sel(nil, "borrows")))
	require.Contains(t, landingTestDependencies(w.c, w.id(x)), w.id(resource))
	require.Empty(t, u.cacheSharedResult().keepsLocked())
	w.requireCollected(w.id(source))
	w.requireEmptied()
}

// Nor does what an entry keeps stand in the way of a part that comes with a
// dependency on that entry.
func TestCachePartComesBeforeWhatAnEntryKeeps(t *testing.T) {
	t.Parallel()

	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	manager, ok := b.c.snapshotManager.(*partTestManager)
	require.True(t, ok)
	b.c.snapshotManager = imageBlobs{manager}
	ran := unboundTestStep(a)
	a.evaluate(ran)
	keeper := unboundTestStep(b)
	landed := landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, true))[a.id(ran)]
	kept, err := b.c.LoadResultByResultID(b.ctx, "test-session", b.srv, uint64(landed))
	require.NoError(t, err)
	require.Equal(t, []*sharedResult{kept.cacheSharedResult()}, keeper.cacheSharedResult().keepsLocked())

	// kept has its file from donor, whose offer names above, a resource, which
	// whatever takes the file depends on.
	above := b.sel(b.sel(nil, "base"), "pure")
	b.restrict(above, b.ctx, "a resource")
	require.NoError(t, b.c.AddExplicitDependency(b.ctx, above, keeper, "test"))
	donor := b.sel(b.sel(nil, "x"), "lazy")
	content := digest.FromString("what both hold")
	require.NoError(t, b.c.TeachContentDigest(b.ctx, kept, content))
	require.NoError(t, b.c.TeachContentDigest(b.ctx, donor, content))
	mergeTestOfferOn(t, b.ctx, b.c, donor, "/", above)
	b.c.egraphMu.Lock()
	_, err = b.c.retirePartOfferLocked(b.ctx, kept.cacheSharedResult(), testLiveOffer().Address)
	b.c.egraphMu.Unlock()
	require.NoError(t, err)

	require.Equal(t, "image", b.evaluate(kept))
	require.Zero(t, b.steps.runs.Load())
	require.Contains(t, landingTestDependencies(b.c, landed), b.id(above))
	require.Empty(t, keeper.cacheSharedResult().keepsLocked())
	b.requireEmptied()
}

// An entry whose own value takes the place of the run it took keeps the one it
// took it from no longer.
func TestCacheReplacedEntryKeepsNothing(t *testing.T) {
	t.Parallel()

	w, u, source := newKeptTest(t, "")
	took, from := w.id(u), w.id(source)
	w.dropEdge(source)
	mergeTestExpire(w.c, source.cacheSharedResult())
	mergeTestExpire(w.c, u.cacheSharedResult())
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.True(t, w.cached(from))

	require.Equal(t, took, w.id(w.made(w.session("next"), "y")), "the value is replaced in place")
	w.requireCollected(from)
}

// Taking back an entry whose publication failed, which can have taken a run as it
// was indexed, gives up the one it took it from.
func TestCacheEntryTakenBackKeepsNothing(t *testing.T) {
	t.Parallel()

	w, u, source := newKeptTest(t, "")
	w.dropEdge(source)
	require.True(t, w.cached(w.id(source)))
	w.c.egraphMu.Lock()
	releases, err := w.c.rollbackPartialPublicationLocked(w.ctx, u.cacheSharedResult())
	w.c.egraphMu.Unlock()
	require.NoError(t, errors.Join(err, runOnReleaseFuncs(w.ctx, releases)))
	w.requireCollected(w.id(source))
}
