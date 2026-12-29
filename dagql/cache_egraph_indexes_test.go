package dagql

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"
)

func assertCacheDerivedIndexesConsistent(t testing.TB, c *Cache) {
	t.Helper()
	assert.NilError(t, c.verifyGraph())
}

func cacheTestSessionContext(ctx context.Context, sessionID string) context.Context {
	return engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  sessionID + "-client",
		SessionID: sessionID,
	})
}

func cacheTestPublishContentResult(
	t *testing.T,
	c *Cache,
	ctx context.Context,
	sessionID string,
	value int,
	contentDigest digest.Digest,
) AnyResult {
	t.Helper()
	requestCall := cacheTestIntCall(sessionID + "-request")
	responseCall := cacheTestIntCall(sessionID + "-response")
	res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: requestCall}, func(ctx context.Context) (AnyResult, error) {
		return cacheTestIntResult(responseCall, value).(Result[Int]).WithContentDigest(ctx, contentDigest)
	})
	assert.NilError(t, err)
	assert.Assert(t, !res.HitCache())
	return res
}

type cacheDerivedIndexFixture struct {
	cache        *Cache
	ctx          context.Context
	dbPath       string
	setupSession string
	allResultIDs []sharedResultID
}

func (f *cacheDerivedIndexFixture) close(t testing.TB) {
	t.Helper()
	if f == nil || f.cache == nil {
		return
	}
	assert.NilError(t, f.cache.CloseDiscardingPersistence())
	f.cache = nil
}

func newCacheDerivedIndexFixtureCache(t testing.TB, sessionID, dbPath string) (*Cache, context.Context) {
	t.Helper()
	ctx := cacheTestSessionContext(t.Context(), sessionID)
	c, err := NewCache(ctx, dbPath, nil, nil)
	assert.NilError(t, err)
	return c, ContextWithCache(ctx, c)
}

func cacheDerivedIndexPublishPersistedResult(
	t testing.TB,
	f *cacheDerivedIndexFixture,
	requestCall, responseCall *ResultCall,
	value int,
) AnyResult {
	t.Helper()
	res, err := f.cache.GetOrInitCall(f.ctx, f.setupSession, noopTypeResolver{}, &CallRequest{
		ResultCall:    requestCall,
		IsPersistable: true,
	}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(responseCall, value), nil
	})
	assert.NilError(t, err)
	shared := res.cacheSharedResult()
	assert.Assert(t, shared != nil && shared.id != 0)
	f.allResultIDs = append(f.allResultIDs, shared.id)
	return res
}

func cacheDerivedIndexWideOutputFixture(t testing.TB, width int, imported bool) *cacheDerivedIndexFixture {
	t.Helper()
	f := &cacheDerivedIndexFixture{setupSession: "derived-index-wide-output"}
	if imported {
		f.dbPath = filepath.Join(t.TempDir(), "cache.db")
	}
	f.cache, f.ctx = newCacheDerivedIndexFixtureCache(t, f.setupSession, f.dbPath)

	sharedInputDigest := digest.FromString("derived-index-wide-input-content")
	parents := make([]AnyResult, 0, width+1)
	for i := range width + 1 {
		request := cacheTestIntCall("derived-index-wide-input-request-" + strconv.Itoa(i))
		response := cacheTestIntCall("derived-index-wide-input-response-"+strconv.Itoa(i), call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: sharedInputDigest,
		})
		parents = append(parents, cacheDerivedIndexPublishPersistedResult(t, f, request, response, i))
	}

	sharedOutputDigest := digest.FromString("derived-index-wide-output-content")
	for i := range width {
		publishCall := cacheTestIntCall("derived-index-wide-output-publish-" + strconv.Itoa(i))
		response := cacheTestIntCall(publishCall.Field, call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: sharedOutputDigest,
		})
		res := cacheDerivedIndexPublishPersistedResult(t, f, publishCall, response, i)
		structural := &ResultCall{
			Kind:     ResultCallKindField,
			Type:     NewResultCallType(Int(0).Type()),
			Field:    "derived-index-wide-structural",
			Receiver: &ResultCallRef{ResultID: uint64(parents[i].cacheSharedResult().id)},
		}
		assert.NilError(t, f.cache.TeachCallEquivalentToResult(f.ctx, f.setupSession, structural, res))
	}

	assert.NilError(t, f.cache.ReleaseSession(f.ctx, f.setupSession))
	if imported {
		assert.NilError(t, f.cache.Close(t.Context()))
		f.cache, f.ctx = newCacheDerivedIndexFixtureCache(t, f.setupSession, f.dbPath)
	}
	return f
}

func TestCacheCanonicalEquivalentReadsOutputEqClassResults(t *testing.T) {
	for _, imported := range []bool{false, true} {
		t.Run("imported="+strconv.FormatBool(imported), func(t *testing.T) {
			const width = 4
			f := cacheDerivedIndexWideOutputFixture(t, width, imported)
			defer f.close(t)
			c := f.cache
			nowUnix := time.Now().Unix()

			c.egraphMu.Lock()
			root := c.classOfDigestLocked(digest.FromString("derived-index-wide-output-content").String())
			members := slices.Sorted(c.entriesOfClassLocked(root))
			digestCount := len(slices.Collect(c.digestsOfClassLocked(root)))
			c.egraphMu.Unlock()
			assert.Equal(t, width, len(members))
			assert.Assert(t, digestCount > width, "wide output class has only %d digests", digestCount)

			const loadSession = "canonical-load"
			loadCtx := cacheTestSessionContext(f.ctx, loadSession)
			defer func() { assert.NilError(t, c.ReleaseSession(loadCtx, loadSession)) }()
			canonicalIDs := func() []sharedResultID {
				ids := make([]sharedResultID, 0, len(members))
				for _, id := range members {
					lookup, err := c.sharedResultByResultID(loadCtx, loadSession, id, sharedResultLookupCanonicalEquivalent)
					assert.NilError(t, err)
					ids = append(ids, lookup.res.id)
				}
				return ids
			}
			for i, id := range canonicalIDs() {
				assert.Equal(t, members[i], id, "result %d did not resolve to itself", members[i])
			}

			c.egraphMu.Lock()
			c.resultsByID[members[0]].expiresAtUnix = nowUnix - 1
			c.egraphMu.Unlock()
			assertCacheDerivedIndexesConsistent(t, c)
			for i, id := range canonicalIDs() {
				assert.Equal(t, members[i], id, "result %d did not resolve to itself: no other has its value's digest", members[i])
			}

			// one the session can't be served takes an equal value of its
			// class, and never an expired one
			requireSessionResource(c, c.resultsByID[members[1]], "a resource the session lacks")
			lookup, err := c.sharedResultByResultID(loadCtx, loadSession, members[1], sharedResultLookupCanonicalEquivalent)
			assert.NilError(t, err)
			assert.Equal(t, members[2], lookup.res.id)
		})
	}
}

// A structural lookup whose term has no result of its own is answered from
// the term's output class, and examines each of the class's results once: no
// more on an engine restored from a saved state, whose terms come back
// without their results, than on the engine that made them. A restored
// engine's first probe of a workspace's root for a module config was
// answered so from a class of thousands of digests and results, by a walk of
// every digest's posting that held the graph lock for seconds while the
// engine's other calls queued behind it.
func TestCacheRestoredTermLookupExaminesEachClassResultOnce(t *testing.T) {
	t.Parallel()
	const width = 32
	examined := func(t *testing.T, imported bool) int {
		f := cacheDerivedIndexWideOutputFixture(t, width, imported)
		defer f.close(t)
		c := f.cache
		const lookupSession = "restored-term-lookup"
		ctx := cacheTestSessionContext(f.ctx, lookupSession)
		defer func() { assert.NilError(t, c.ReleaseSession(ctx, lookupSession)) }()
		// A new session's receiver joins the receivers' class by its
		// content, as a session's workspace joins the class of the
		// workspaces identified by the same content: the call on it reaches
		// the output class only through the term of the calls on the others.
		receiverCall := cacheTestIntCall("derived-index-wide-input-request-new")
		receiverResponse := cacheTestIntCall("derived-index-wide-input-response-new", call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: digest.FromString("derived-index-wide-input-content"),
		})
		receiver, err := c.GetOrInitCall(ctx, lookupSession, noopTypeResolver{}, &CallRequest{ResultCall: receiverCall, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(receiverResponse, width+1), nil
		})
		assert.NilError(t, err)
		structural := &ResultCall{
			Kind:     ResultCallKindField,
			Type:     NewResultCallType(Int(0).Type()),
			Field:    "derived-index-wide-structural",
			Receiver: &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)},
		}
		visits := 0
		c.egraphMu.Lock()
		c.testServableVisited = func(sharedResultID) { visits++ }
		c.egraphMu.Unlock()
		ran := false
		evidence := &CacheDecision{}
		res, err := c.GetOrInitCall(ctx, lookupSession, noopTypeResolver{}, &CallRequest{ResultCall: structural, CacheEvidence: evidence}, func(context.Context) (AnyResult, error) {
			ran = true
			return cacheTestIntResult(structural, -1), nil
		})
		c.egraphMu.Lock()
		c.testServableVisited = nil
		c.egraphMu.Unlock()
		assert.NilError(t, err)
		assert.Assert(t, !ran, "the call on the new receiver hits the class's results")
		assert.Assert(t, res.HitCache())
		assert.Equal(t, CacheHitRouteStructural, evidence.HitRoute)
		return visits
	}
	live := examined(t, false)
	restored := examined(t, true)
	t.Logf("a class of %d results: the lookup examined %d results on the engine that made them, %d restored", width, live, restored)
	assert.Assert(t, live >= width, "the live lookup examines every result of its term")
	assert.Equal(t, live, restored, "a restored engine's lookup examines the class's results once each, as the live one's does")
}

func TestCacheOutputEqClassInverseMixedSurvivor(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	contentDigest := digest.FromString("inverse-mixed-survivor")
	ctxA := cacheTestSessionContext(baseCtx, "inverse-mixed-a")
	ctxB := cacheTestSessionContext(baseCtx, "inverse-mixed-b")
	resA := cacheTestPublishContentResult(t, c, ctxA, "inverse-mixed-a", 1, contentDigest)
	resB := cacheTestPublishContentResult(t, c, ctxB, "inverse-mixed-b", 2, contentDigest)

	sharedA := resA.cacheSharedResult()
	sharedB := resB.cacheSharedResult()
	assertCacheDerivedIndexesConsistent(t, c)

	c.egraphMu.Lock()
	outputEqID := c.classOfEntryLocked(sharedA.id)
	terms := slices.Sorted(c.graph.Terms(outputEqID))
	c.egraphMu.Unlock()
	assert.Assert(t, outputEqID != 0)
	assert.Assert(t, len(terms) > 0)

	assert.NilError(t, c.ReleaseSession(ctxA, "inverse-mixed-a"))

	c.egraphMu.Lock()
	survivors := slices.Collect(c.entriesOfClassLocked(outputEqID))
	survivingTerms := slices.Sorted(c.graph.Terms(outputEqID))
	c.egraphMu.Unlock()
	assert.DeepEqual(t, []sharedResultID{sharedB.id}, survivors)
	assert.DeepEqual(t, terms, survivingTerms)
	assertCacheDerivedIndexesConsistent(t, c)

	assert.NilError(t, c.ReleaseSession(ctxB, "inverse-mixed-b"))
	assert.Equal(t, 0, c.Size())
}

func TestCacheOutputEqClassInverseExpiredOnlyDoesNotSurvive(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	contentDigest := digest.FromString("inverse-expired-only")
	ctxA := cacheTestSessionContext(baseCtx, "inverse-expired-a")
	ctxB := cacheTestSessionContext(baseCtx, "inverse-expired-b")
	ctxKeeper := cacheTestSessionContext(baseCtx, "inverse-expired-keeper")
	resA := cacheTestPublishContentResult(t, c, ctxA, "inverse-expired-a", 1, contentDigest)
	resB := cacheTestPublishContentResult(t, c, ctxB, "inverse-expired-b", 2, contentDigest)
	keeperCall := cacheTestIntCall("inverse-expired-keeper")
	_, err = c.GetOrInitCall(ctxKeeper, "inverse-expired-keeper", noopTypeResolver{}, &CallRequest{ResultCall: keeperCall}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(keeperCall, 3), nil
	})
	assert.NilError(t, err)

	sharedA := resA.cacheSharedResult()
	sharedB := resB.cacheSharedResult()
	c.egraphMu.Lock()
	outputEqID := c.classOfEntryLocked(sharedA.id)
	termCount := len(slices.Collect(c.graph.Terms(outputEqID)))
	sharedB.expiresAtUnix = time.Now().Add(-time.Hour).Unix()
	c.egraphMu.Unlock()
	assert.Assert(t, outputEqID != 0)
	assert.Assert(t, termCount > 0)

	assert.NilError(t, c.ReleaseSession(ctxA, "inverse-expired-a"))

	c.egraphMu.Lock()
	survivorPresent := c.resultsByID[sharedB.id] == sharedB
	survivorClass := c.classOfEntryLocked(sharedB.id)
	retained := slices.Collect(c.graph.Terms(survivorClass))
	c.egraphMu.Unlock()
	assert.Assert(t, survivorPresent)
	assert.Equal(t, outputEqID, survivorClass)
	assert.Equal(t, 0, len(retained), "terms of a class whose one entry has expired were retained: %v", retained)
	assertCacheDerivedIndexesConsistent(t, c)

	assert.NilError(t, c.ReleaseSession(ctxB, "inverse-expired-b"))
	assert.NilError(t, c.ReleaseSession(ctxKeeper, "inverse-expired-keeper"))
	assert.Equal(t, 0, c.Size())
}

func TestCacheOutputEqClassInverseMergeThenRemoval(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctxA := cacheTestSessionContext(baseCtx, "inverse-merge-a")
	ctxB := cacheTestSessionContext(baseCtx, "inverse-merge-b")
	resA := cacheTestPublishContentResult(t, c, ctxA, "inverse-merge-a", 1, digest.FromString("inverse-merge-a"))
	resB := cacheTestPublishContentResult(t, c, ctxB, "inverse-merge-b", 2, digest.FromString("inverse-merge-b"))
	sharedA := resA.cacheSharedResult()
	sharedB := resB.cacheSharedResult()

	c.egraphMu.Lock()
	classA, classB := c.classOfEntryLocked(sharedA.id), c.classOfEntryLocked(sharedB.id)
	c.joinForTest(classA, classB)
	mergedA, mergedB := c.classOfEntryLocked(sharedA.id), c.classOfEntryLocked(sharedB.id)
	merged := slices.Sorted(c.entriesOfClassLocked(mergedA))
	c.egraphMu.Unlock()
	assert.Assert(t, classA != 0 && classB != 0 && classA != classB)
	assert.Equal(t, classA, mergedA)
	assert.Equal(t, classA, mergedB)
	assert.DeepEqual(t, []sharedResultID{sharedA.id, sharedB.id}, merged)
	assertCacheDerivedIndexesConsistent(t, c)

	assert.NilError(t, c.ReleaseSession(ctxA, "inverse-merge-a"))
	assertCacheDerivedIndexesConsistent(t, c)
	assert.NilError(t, c.ReleaseSession(ctxB, "inverse-merge-b"))
	assert.Equal(t, 0, c.Size())
}

func TestCacheOutputEqClassInverseFreedClassesAndReset(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctxA := cacheTestSessionContext(baseCtx, "inverse-free-a")
	ctxB := cacheTestSessionContext(baseCtx, "inverse-free-b")
	cacheTestPublishContentResult(t, c, ctxA, "inverse-free-a", 1, digest.FromString("inverse-free-a"))
	cacheTestPublishContentResult(t, c, ctxB, "inverse-free-b", 2, digest.FromString("inverse-free-b"))

	classes := func() int {
		c.egraphMu.RLock()
		defer c.egraphMu.RUnlock()
		return c.graph.Stats().Classes
	}
	before := classes()
	assert.NilError(t, c.ReleaseSession(ctxA, "inverse-free-a"))
	assert.Assert(t, classes() < before)
	assertCacheDerivedIndexesConsistent(t, c)
	assert.NilError(t, c.ReleaseSession(ctxB, "inverse-free-b"))

	assertGraphReset(t, c)
}

func TestCacheReleaseCascadePreservesCallbacksAndCleansDerivedIndexes(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctxParent := cacheTestSessionContext(baseCtx, "inverse-cascade-parent")
	ctxChild := cacheTestSessionContext(baseCtx, "inverse-cascade-child")
	var callbacks []string

	parentCall := cacheTestIntCall("inverse-cascade-parent")
	parent, err := c.GetOrInitCall(ctxParent, "inverse-cascade-parent", noopTypeResolver{}, &CallRequest{ResultCall: parentCall}, ValueFunc(
		cacheTestIntResultWithOnRelease(parentCall, 1, func(context.Context) error {
			callbacks = append(callbacks, "parent")
			return nil
		}),
	))
	assert.NilError(t, err)
	childCall := cacheTestIntCall("inverse-cascade-child")
	child, err := c.GetOrInitCall(ctxChild, "inverse-cascade-child", noopTypeResolver{}, &CallRequest{ResultCall: childCall}, ValueFunc(
		cacheTestIntResultWithOnRelease(childCall, 2, func(context.Context) error {
			callbacks = append(callbacks, "child")
			return nil
		}),
	))
	assert.NilError(t, err)
	assert.NilError(t, c.AddExplicitDependency(ctxParent, parent, child, "derived-index-cascade"))

	c.egraphMu.Lock()
	childOwners := child.cacheSharedResult().incomingOwnershipCount.Load()
	c.egraphMu.Unlock()
	assert.Equal(t, int64(2), childOwners)
	assertCacheDerivedIndexesConsistent(t, c)
	assert.NilError(t, c.ReleaseSession(ctxChild, "inverse-cascade-child"))
	assert.NilError(t, c.ReleaseSession(ctxParent, "inverse-cascade-parent"))

	assert.Assert(t, slices.Equal(callbacks, []string{"parent", "child"}), "callback order: %v", callbacks)
	assert.Equal(t, 0, c.Size())
	assertGraphReset(t, c)
}

func TestCacheExactDigestPostingRemoval(t *testing.T) {
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctxTarget := cacheTestSessionContext(baseCtx, "exact-posting-target")
	ctxKeeper := cacheTestSessionContext(baseCtx, "exact-posting-keeper")

	requestExtra := digest.FromString("exact-posting-request-extra")
	responseExtra := digest.FromString("exact-posting-response-extra")
	requestCall := cacheTestIntCall("exact-posting-request", call.ExtraDigest{Label: "request", Digest: requestExtra})
	responseCall := cacheTestIntCall("exact-posting-response", call.ExtraDigest{Label: "response", Digest: responseExtra})
	res, err := c.GetOrInitCall(ctxTarget, "exact-posting-target", noopTypeResolver{}, &CallRequest{ResultCall: requestCall}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(responseCall, 1), nil
	})
	assert.NilError(t, err)
	shared := res.cacheSharedResult()
	assert.Assert(t, shared != nil)

	keeperCall := cacheTestIntCall("exact-posting-keeper")
	_, err = c.GetOrInitCall(ctxKeeper, "exact-posting-keeper", noopTypeResolver{}, &CallRequest{ResultCall: keeperCall}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(keeperCall, 2), nil
	})
	assert.NilError(t, err)

	requestDigest, err := requestCall.deriveRecipeDigest(c)
	assert.NilError(t, err)
	responseDigest, err := responseCall.deriveRecipeDigest(c)
	assert.NilError(t, err)
	expectedDigests := []string{
		requestDigest.String(),
		requestExtra.String(),
		responseDigest.String(),
		responseExtra.String(),
	}

	c.egraphMu.Lock()
	posted := c.digestsFindingEntryLocked(shared.id)
	slices.Sort(posted)
	for _, dig := range expectedDigests {
		assert.Assert(t, !c.postForTest(shared.id, dig), "%s was posted already", dig)
	}
	after := len(c.digestsFindingEntryLocked(shared.id))
	c.egraphMu.Unlock()
	assert.DeepEqual(t, slices.Sorted(slices.Values(expectedDigests)), posted)
	assert.Equal(t, len(expectedDigests), after)
	assertCacheDerivedIndexesConsistent(t, c)

	assert.NilError(t, c.ReleaseSession(ctxTarget, "exact-posting-target"))
	c.egraphMu.Lock()
	for _, dig := range expectedDigests {
		assert.Equal(t, 0, len(c.foundByForTest(dig)), "%s finds a result that left", dig)
	}
	c.egraphMu.Unlock()
	assertCacheDerivedIndexesConsistent(t, c)

	assert.NilError(t, c.ReleaseSession(ctxKeeper, "exact-posting-keeper"))
}

// A restored entry is found by every digest of its class, though the store keeps
// only the postings that say more than the class does and the first of each digest,
// until it leaves the cache; and with the last one the e-graph is empty.
func TestRestoredEntriesAreFoundByTheDigestsOfTheirClasses(t *testing.T) {
	const width = 4
	f := cacheDerivedIndexWideOutputFixture(t, width, true)
	defer f.close(t)
	c := f.cache

	digestsOf := make(map[sharedResultID][]string, len(f.allResultIDs))
	// The lock is let go where a check fails too: the fixture's close takes it.
	locked := func(check func()) {
		c.egraphMu.Lock()
		defer c.egraphMu.Unlock()
		check()
	}
	locked(func() {
		for _, id := range f.allResultIDs {
			res := c.resultsByID[id]
			assert.Assert(t, res != nil, "result %d is missing after the import", id)
			_, persisted := c.persistedEdgesByResult[id]
			assert.Assert(t, persisted, "result %d has no persisted edge", id)
			assert.Equal(t, int64(1), res.incomingOwnershipCount.Load(), "result %d has one owner, its edge", id)
			assert.Equal(t, 0, len(res.deps))
			for posting := range c.graph.Postings(egraph.EntryID(id)) {
				assert.Assert(t, posting.Own || posting.Current || posting.First || posting.Loose, "the store kept a posting of result %d that its class says", id)
			}
			digestsOf[id] = slices.Sorted(c.digestsOfClassLocked(c.classOfEntryLocked(id)))
			assert.Assert(t, len(digestsOf[id]) >= width)
			for _, dig := range digestsOf[id] {
				assert.Assert(t, slices.Contains(c.foundByForTest(dig), id), "%s doesn't find result %d", dig, id)
			}
		}
		// What is taught of one since is posted for it.
		assert.Assert(t, c.postForTest(f.allResultIDs[0], digest.FromString("restored-later").String()))
		assert.Assert(t, c.digestFindsEntryLocked(digest.FromString("restored-later").String(), f.allResultIDs[0]))
		digestsOf[f.allResultIDs[0]] = append(digestsOf[f.allResultIDs[0]], digest.FromString("restored-later").String())
	})
	assertCacheDerivedIndexesConsistent(t, c)

	pruneCtx := withMetadataPruneContext(f.ctx)
	for i, id := range f.allResultIDs {
		_, removed, err := c.removePersistedEdge(pruneCtx, id)
		assert.NilError(t, err)
		assert.Assert(t, removed, "the persisted edge of result %d was not removed", id)
		locked(func() {
			assert.Assert(t, c.resultsByID[id] == nil, "result %d survived removal of its only owner", id)
			assert.Equal(t, len(f.allResultIDs)-i-1, len(c.resultsByID))
			for _, dig := range digestsOf[id] {
				assert.Assert(t, !slices.Contains(c.foundByForTest(dig), id), "%s finds result %d, which left", dig, id)
			}
		})
		assertCacheDerivedIndexesConsistent(t, c)
	}
	assertGraphReset(t, c)
}

func TestCachePersistedFreshPruneCleansDerivedIndexes(t *testing.T) {
	const width = 4
	f := cacheDerivedIndexWideOutputFixture(t, width, false)
	defer f.close(t)

	f.cache.egraphMu.Lock()
	for resultID := range f.cache.resultsByID {
		assert.Assert(t, len(f.cache.digestsFindingEntryLocked(resultID)) > 0, "result %d is posted under no digest", resultID)
	}
	f.cache.egraphMu.Unlock()
	assertCacheDerivedIndexesConsistent(t, f.cache)

	report, err := f.cache.PruneMetadataEstimate(f.ctx, 2, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, len(f.allResultIDs), report.RemovedPersistedRootCount)
	assertGraphReset(t, f.cache)
}

// assertGraphReset checks that the e-graph is as in a cache that has had
// nothing: with no row, and no memory for one.
func assertGraphReset(t testing.TB, c *Cache) {
	t.Helper()
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	assert.Assert(t, c.graph.Empty())
	assert.Equal(t, egraph.Stats{}, c.graph.Stats())
}
