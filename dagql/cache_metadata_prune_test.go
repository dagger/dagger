package dagql

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/assert/cmp"
)

type cancelOnErrCheckContext struct {
	context.Context
	cancel   context.CancelFunc
	cancelAt int32
	checks   atomic.Int32
}

func (ctx *cancelOnErrCheckContext) Err() error {
	if ctx.checks.Add(1) == ctx.cancelAt {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func TestCacheMetadataEstimateFormula(t *testing.T) {
	t.Parallel()

	c := &Cache{}
	assert.DeepEqual(t, c.cacheMetadataEstimateLocked(0), CacheMetadataEstimate{})

	c.resultsByID = map[sharedResultID]*sharedResult{
		1: {id: 1},
		2: {id: 2},
	}
	c.egraphTerms = map[egraphTermID]*egraphTerm{
		1: {},
		2: {},
		3: {},
	}
	c.egraphParents = make([]eqClassID, 6)

	want := CacheMetadataEstimate{
		ResultCount:    2,
		TermCount:      3,
		ClassSlotCount: 5,
		EstimatedBytes: 2*cacheMetadataResultEstimatedBytes +
			3*cacheMetadataTermEstimatedBytes +
			5*cacheMetadataClassSlotEstimatedBytes,
	}
	want.GraphMapEntries[graphMapIndexForTest(t, "resultsByID")] = 2
	want.GraphMapEntries[graphMapIndexForTest(t, "egraphTerms")] = 3
	assert.DeepEqual(t, c.cacheMetadataEstimateLocked(0), want)

	base := CacheMetadataEstimate{ResultCount: 2, TermCount: 3, ClassSlotCount: 5}
	baseBytes := cacheMetadataResultEstimatedBytes*2 + cacheMetadataTermEstimatedBytes*3 + cacheMetadataClassSlotEstimatedBytes*5
	assert.Equal(t, baseBytes+cacheMetadataResultEstimatedBytes, metadataEstimateWithDelta(base, 1, 0, 0).EstimatedBytes)
	assert.Equal(t, baseBytes+cacheMetadataTermEstimatedBytes, metadataEstimateWithDelta(base, 0, 1, 0).EstimatedBytes)
	assert.Equal(t, baseBytes+cacheMetadataClassSlotEstimatedBytes, metadataEstimateWithDelta(base, 0, 0, 1).EstimatedBytes)
}

func metadataEstimateWithDelta(base CacheMetadataEstimate, results, terms, classes int) CacheMetadataEstimate {
	base.ResultCount += results
	base.TermCount += terms
	base.ClassSlotCount += classes
	base.EstimatedBytes = cacheMetadataResultEstimatedBytes*int64(base.ResultCount) +
		cacheMetadataTermEstimatedBytes*int64(base.TermCount) +
		cacheMetadataClassSlotEstimatedBytes*int64(base.ClassSlotCount)
	return base
}

func TestCacheMetadataDirectResultBytesUsesCeiling(t *testing.T) {
	t.Parallel()

	estimate := CacheMetadataEstimate{ResultCount: 3, TermCount: 2, ClassSlotCount: 1}
	shared := cacheMetadataTermEstimatedBytes*2 + cacheMetadataClassSlotEstimatedBytes
	want := cacheMetadataResultEstimatedBytes + (shared+2)/3
	assert.Equal(t, want, metadataDirectResultBytes(estimate))
	assert.Equal(t, int64(0), metadataDirectResultBytes(CacheMetadataEstimate{}))
}

func TestCachePruneMetadataEstimateLogsOnlyAfterTrigger(t *testing.T) {
	var logs bytes.Buffer
	ctx := cacheTestContext(slog.WithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil))))
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	report, err := c.PruneMetadataEstimate(ctx, 2, 1)
	assert.NilError(t, err)
	assert.Assert(t, !report.Triggered)
	assert.Assert(t, !strings.Contains(logs.String(), "dagql metadata prune finished"))

	call := cacheTestIntCall("metadata-prune-aggregate-log")
	_, err = c.GetOrInitCall(ctx, cacheTestSessionID(t, ctx), noopTypeResolver{}, &CallRequest{
		ResultCall:    call,
		IsPersistable: true,
	}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(NewInt(1), call)
	})
	assert.NilError(t, err)
	cacheTestReleaseSession(t, c, ctx)

	logs.Reset()
	report, err = c.PruneMetadataEstimate(ctx, c.MetadataEstimate().EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, 1, strings.Count(logs.String(), "dagql metadata prune finished"))
	// The record carries every term of the estimate, before the prune and after
	// it, so that the estimate under any weights can be worked out from it.
	for _, when := range []string{"before", "afterPrune"} {
		for _, term := range []string{"Results", "Terms", "ClassSlots", "Digests", "OfferOwnerBytes", "PayloadBytes", "FrameBytes", "StateBytes", "UsageBytes", "UsageChainBytes", "ObservedBytes", "ExternalBytes", "EstimatedBytes"} {
			assert.Assert(t, strings.Contains(logs.String(), " "+when+term+"="), "the prune record has no %s%s", when, term)
		}
	}
}

// The digest count is the number of digests in the cache's digest index, and it
// is in the estimate with a weight, which is 0 until the weights are fitted with
// it: the estimate is what the other terms make it.
func TestCacheMetadataEstimateCountsTheDigestsOfTheDigestIndex(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	assert.Equal(t, 0, c.MetadataEstimate().DigestCount)
	for i := range 5 {
		call := cacheTestIntCall(fmt.Sprintf("digest-count-%d", i))
		_, err := c.GetOrInitCall(ctx, cacheTestSessionID(t, ctx), noopTypeResolver{}, &CallRequest{ResultCall: call}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(NewInt(int64(i)), call)
		})
		assert.NilError(t, err)
	}
	estimate := c.MetadataEstimate()
	c.egraphMu.RLock()
	indexed := len(c.egraphDigestToClass)
	c.egraphMu.RUnlock()
	assert.Assert(t, indexed >= 5)
	assert.Equal(t, indexed, estimate.DigestCount)
	assert.Equal(t, cacheMetadataResultEstimatedBytes*int64(estimate.ResultCount)+
		cacheMetadataTermEstimatedBytes*int64(estimate.TermCount)+
		cacheMetadataClassSlotEstimatedBytes*int64(estimate.ClassSlotCount)+
		cacheMetadataDigestEstimatedBytes*int64(estimate.DigestCount)+
		estimate.OfferOwnerBytes+estimate.PayloadBytes+estimate.FrameBytes+estimate.StateBytes+estimate.UsageBytes+estimate.UsageChainBytes+estimate.ObservedBytes+estimate.ExternalBytes, estimate.EstimatedBytes)
}

func TestCacheMetadataPruneCandidateOrder(t *testing.T) {
	t.Parallel()

	now := time.Now()
	snapshot := pruneSnapshot{results: map[sharedResultID]pruneSnapshotResult{
		1: {
			resultID:         1,
			hasPersistedEdge: true,
			entry: CacheUsageEntry{
				CreatedTimeUnixNano:       now.Add(-4 * time.Hour).UnixNano(),
				MostRecentUseTimeUnixNano: now.Add(-3 * time.Hour).UnixNano(),
			},
		},
		2: {
			resultID:         2,
			hasPersistedEdge: true,
			expiresAtUnix:    now.Add(-time.Minute).Unix(),
			entry: CacheUsageEntry{
				CreatedTimeUnixNano:       now.Add(-time.Hour).UnixNano(),
				MostRecentUseTimeUnixNano: now.UnixNano(),
			},
		},
		3: {
			resultID:         3,
			hasPersistedEdge: true,
			entry: CacheUsageEntry{
				CreatedTimeUnixNano:       now.Add(-3 * time.Hour).UnixNano(),
				MostRecentUseTimeUnixNano: now.Add(-2 * time.Hour).UnixNano(),
			},
		},
		4: {
			resultID:         4,
			hasPersistedEdge: true,
			entry: CacheUsageEntry{
				CreatedTimeUnixNano:       now.Add(-2 * time.Hour).UnixNano(),
				MostRecentUseTimeUnixNano: now.Add(-2 * time.Hour).UnixNano(),
			},
		},
	}}

	candidates := (&Cache{}).collectPruneCandidates(
		withMetadataPruneContext(t.Context()),
		-1,
		snapshot,
		nil,
		CachePrunePolicy{All: true},
		now,
	)
	ids := make([]sharedResultID, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.resultID)
	}
	assert.DeepEqual(t, ids, []sharedResultID{2, 1, 3, 4})
}

func TestCacheMetadataPruneCandidateSortCancellation(t *testing.T) {
	t.Parallel()

	const candidateCount = pruneCancellationCheckInterval + 44
	candidates := make([]pruneCandidate, 0, candidateCount)
	for i := candidateCount; i > 0; i-- {
		candidates = append(candidates, pruneCandidate{resultID: sharedResultID(i)})
	}

	base, cancel := context.WithCancel(t.Context())
	cancelingCtx := &cancelOnErrCheckContext{
		Context:  base,
		cancel:   cancel,
		cancelAt: 2,
	}
	defer cancel()

	err := sortPruneCandidatesCancelable(candidates, time.Now(), newPruneCancellationChecker(cancelingCtx))
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(2), cancelingCtx.checks.Load())
}

func TestCacheMetadataPruneDependencySortCancellation(t *testing.T) {
	t.Parallel()

	const dependencyCount = pruneCancellationCheckInterval + 44
	deps := make(resultIDSet, 0, dependencyCount)
	for i := 1; i <= dependencyCount; i++ {
		deps.add(sharedResultID(i))
	}
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{
		dependencyCount + 1: {
			id:   dependencyCount + 1,
			deps: deps,
		},
	}}

	base, cancel := context.WithCancel(t.Context())
	cancelingCtx := &cancelOnErrCheckContext{
		Context: base,
		cancel:  cancel,
		// The first three checks occur at snapshot start, on the result,
		// and while copying its dependencies. The fourth occurs after a
		// bounded number of comparisons inside dependency ordering.
		cancelAt: 4,
	}
	defer cancel()

	snapshot, err := c.snapshotPruneStateCancelable(
		nil,
		pruneSnapshotMetadata,
		cacheMetadataResultEstimatedBytes,
		newPruneCancellationChecker(cancelingCtx),
	)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Assert(t, snapshot.results == nil)
	assert.Assert(t, snapshot.usageIdentities == nil)
	assert.Equal(t, int64(0), snapshot.usedBytes)
	assert.Equal(t, int32(4), cancelingCtx.checks.Load())
}

func TestCachePruneMetadataEstimateSkipsPhysicalMeasurementAndUsesColdOrder(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	var snapshotGCCalls atomic.Int32
	c, err := NewCache(ctx, "", nil, func(context.Context) error {
		snapshotGCCalls.Add(1)
		return nil
	})
	assert.NilError(t, err)

	sizeCalls := &atomic.Int32{}
	results := make([]AnyResult, 0, 3)
	for i := range 3 {
		call := cacheTestIntCall(fmt.Sprintf("metadata-prune-order-%d", i))
		res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
			ResultCall:    call,
			IsPersistable: true,
		}, func(context.Context) (AnyResult, error) {
			return cacheTestSizedIntResult(call, i, 1, fmt.Sprintf("snapshot://metadata-prune-%d", i), sizeCalls), nil
		})
		assert.NilError(t, err)
		results = append(results, res)
	}
	cacheTestReleaseSession(t, c, ctx)

	now := time.Now()
	c.egraphMu.Lock()
	for i, res := range results {
		shared := res.cacheSharedResult()
		shared.createdAtUnixNano = now.Add(time.Duration(i-3) * time.Hour).UnixNano()
		shared.lastUsedAtUnixNano = shared.createdAtUnixNano
	}
	// Expiry wins over LRU, so the middle result is selected first even though
	// the first result is older.
	edge := c.persistedEdgesByResult[results[1].cacheSharedResult().id]
	edge.expiresAtUnix = now.Add(-time.Minute).Unix()
	c.persistedEdgesByResult[edge.resultID] = edge
	c.egraphMu.Unlock()

	before := c.MetadataEstimate()
	directBytes := metadataDirectResultBytes(before)
	snapshot := c.snapshotPruneState(pruneSnapshotMetadata, directBytes)
	for id, res := range snapshot.results {
		// Each result's share, the state it is charged, and the frame it pays for.
		frame := c.resultsByID[id].paidFrameBytes()
		assert.Equal(t, directBytes+c.resultsByID[id].charged.bytes()+frame, res.directResultBytes)
		assert.Equal(t, "", res.entry.ID)
		assert.Equal(t, "", res.entry.Description)
		assert.Equal(t, "", res.entry.DagqlCall)
		assert.Assert(t, !res.frame.ok())
		assert.Equal(t, 0, len(res.usageIdentities))
	}

	target := before.EstimatedBytes - 2*directBytes
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, target)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, 3, report.CandidateCount)
	assert.Equal(t, 2, report.PlannedRootCount)
	assert.Equal(t, 2, report.SimulatedCollectedResultCount)
	assert.Equal(t, 2, report.RemovedPersistedRootCount)
	assert.Equal(t, int32(0), sizeCalls.Load())
	assert.Equal(t, int32(1), snapshotGCCalls.Load())
	assert.Assert(t, report.SnapshotGCAttempted)
	assert.Assert(t, report.SnapshotGCSucceeded)
	assert.Assert(t, report.AfterPrune.ClassSlotCount < report.Before.ClassSlotCount, "the prune's collections freed the classes they ended")

	c.egraphMu.RLock()
	_, oldestPresent := c.resultsByID[results[0].cacheSharedResult().id]
	_, expiredPresent := c.resultsByID[results[1].cacheSharedResult().id]
	_, newestPresent := c.resultsByID[results[2].cacheSharedResult().id]
	c.egraphMu.RUnlock()
	assert.Assert(t, !oldestPresent)
	assert.Assert(t, !expiredPresent)
	assert.Assert(t, newestPresent)
}

func TestCachePruneMetadataEstimateCreditsCollectedDependencyClosure(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	depCall := cacheTestIntCall("metadata-prune-dependency")
	dep, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: depCall}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(depCall, 1), nil
	})
	assert.NilError(t, err)
	rootCall := cacheTestIntCall("metadata-prune-root")
	root, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
		ResultCall:    rootCall,
		IsPersistable: true,
	}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(rootCall, 2), nil
	})
	assert.NilError(t, err)
	assert.NilError(t, c.AddExplicitDependency(ctx, root, dep, "metadata_prune_test"))
	cacheTestReleaseSession(t, c, ctx)

	before := c.MetadataEstimate()
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Equal(t, 1, report.CandidateCount)
	assert.Equal(t, 1, report.PlannedRootCount)
	assert.Equal(t, 2, report.SimulatedCollectedResultCount)
	assert.Equal(t, 1, report.RemovedPersistedRootCount)
	// Nothing is left but what the reset keeps: the count of the keys deleted from
	// persistedEdgesByResult, whose map it leaves allocated.
	var empty CacheMetadataEstimate
	empty.GraphMapRemoved[graphMapIndexForTest(t, "persistedEdgesByResult")] = 1
	assert.DeepEqual(t, report.AfterPrune, empty)
}

func TestCachePruneMetadataEstimateProtectsActiveAndUnpruneableResults(t *testing.T) {
	t.Parallel()

	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	newSessionCtx := func(name string) context.Context {
		return engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: name, SessionID: name})
	}
	newPersistable := func(ctx context.Context, name string) AnyResult {
		call := cacheTestIntCall(name)
		res, err := c.GetOrInitCall(ctx, name, noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(call, 1), nil
		})
		assert.NilError(t, err)
		return res
	}

	activeCtx := newSessionCtx("metadata-prune-active")
	active := newPersistable(activeCtx, "metadata-prune-active")
	coldCtx := newSessionCtx("metadata-prune-cold")
	cold := newPersistable(coldCtx, "metadata-prune-cold")
	assert.NilError(t, c.ReleaseSession(coldCtx, "metadata-prune-cold"))
	unpruneableCtx := newSessionCtx("metadata-prune-unpruneable")
	unpruneable := newPersistable(unpruneableCtx, "metadata-prune-unpruneable")
	assert.NilError(t, c.MakeResultUnpruneable(unpruneableCtx, unpruneable))
	assert.NilError(t, c.ReleaseSession(unpruneableCtx, "metadata-prune-unpruneable"))

	before := c.MetadataEstimate()
	report, err := c.PruneMetadataEstimate(baseCtx, before.EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Equal(t, 1, report.CandidateCount)
	assert.Equal(t, 1, report.RemovedPersistedRootCount)
	assert.Assert(t, report.CandidatesExhausted)
	assert.Assert(t, report.AfterPrune.EstimatedBytes > report.TargetEstimatedBytes)

	c.egraphMu.RLock()
	_, activePresent := c.resultsByID[active.cacheSharedResult().id]
	_, coldPresent := c.resultsByID[cold.cacheSharedResult().id]
	_, unpruneablePresent := c.resultsByID[unpruneable.cacheSharedResult().id]
	c.egraphMu.RUnlock()
	assert.Assert(t, activePresent)
	assert.Assert(t, !coldPresent)
	assert.Assert(t, unpruneablePresent)
	assert.NilError(t, c.ReleaseSession(activeCtx, "metadata-prune-active"))
}

// removableOnlyFixture is a cache with one persisted root held by a running
// session and coldRoots released ones, which a prune can remove. Every root is
// the same size, so the bytes freed are the same per root.
func removableOnlyFixture(t *testing.T, coldRoots int) (c *Cache, coldIDs []sharedResultID) {
	t.Helper()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	newRoot := func(session, name string) (context.Context, AnyResult) {
		ctx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: session, SessionID: session})
		call := cacheTestIntCall(name)
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(call, 1), nil
		})
		assert.NilError(t, err)
		return ctx, res
	}
	activeCtx, _ := newRoot("removable-active", "removable-active")
	t.Cleanup(func() { assert.NilError(t, c.ReleaseSession(activeCtx, "removable-active")) })
	for i := range coldRoots {
		session := fmt.Sprintf("removable-cold-%d", i)
		ctx, res := newRoot(session, session)
		assert.NilError(t, c.ReleaseSession(ctx, session))
		coldIDs = append(coldIDs, res.cacheSharedResult().id)
	}
	return c, coldIDs
}

func retainedResultCount(c *Cache, ids []sharedResultID) int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var n int
	for _, id := range ids {
		if _, ok := c.resultsByID[id]; ok {
			n++
		}
	}
	return n
}

// A running session's results are in the estimate and can't be removed. A
// prune that counts only what it can remove ignores them: with every cold root
// under the maximum, it removes nothing, where one that counts the estimate
// removes every cold root for bytes a session holds.
func TestCachePruneMetadataEstimateRemovableOnlyLeavesColdRootsUnderTheMaximum(t *testing.T) {
	t.Parallel()

	const coldRoots = 8
	c, coldIDs := removableOnlyFixture(t, coldRoots)
	before := c.MetadataEstimate()
	maximum := before.EstimatedBytes - 1

	report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, coldRoots, report.CandidateCount)
	assert.Assert(t, report.RemovableBytes > 0)
	assert.Assert(t, report.RemovableBytes <= maximum, "the cold roots (%d bytes) must be under the maximum (%d)", report.RemovableBytes, maximum)
	assert.Equal(t, 0, report.PlannedRootCount)
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
	// The report ends with the estimate as the snapshot left it, which charged
	// the state term and recorded the pass.
	assert.Equal(t, withoutRefreshTime(before), withoutRefreshTime(report.AfterPrune))
	assert.Assert(t, report.AfterPrune.StateRefreshedUnixNano > 0)

	report, err = c.PruneMetadataEstimate(t.Context(), maximum, 1)
	assert.NilError(t, err)
	assert.Equal(t, int64(0), report.RemovableBytes, "a prune that counts the estimate does not simulate the removable bytes")
	assert.Equal(t, coldRoots, report.RemovedPersistedRootCount)
	assert.Equal(t, 0, retainedResultCount(c, coldIDs))
}

// Over the maximum, a removable-only prune plans the shortest run of cold roots
// that brings the removable bytes to the target, and leaves the rest, whatever
// a running session holds on top of them.
func TestCachePruneMetadataEstimateRemovableOnlyPrunesTheRemovableBytesToTheTarget(t *testing.T) {
	t.Parallel()

	const coldRoots = 8
	c, coldIDs := removableOnlyFixture(t, coldRoots)

	probe, err := c.PruneMetadataEstimate(t.Context(), c.MetadataEstimate().EstimatedBytes-1, 1, WithRemovableOnly())
	assert.NilError(t, err)
	removable := probe.RemovableBytes
	assert.Assert(t, removable > 0)

	report, err := c.PruneMetadataEstimate(t.Context(), removable-1, removable/2, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Equal(t, removable, report.RemovableBytes)
	assert.Equal(t, coldRoots/2, report.PlannedRootCount)
	assert.Equal(t, coldRoots/2, report.RemovedPersistedRootCount)
	assert.Equal(t, coldRoots/2, report.SimulatedCollectedResultCount)
	assert.Assert(t, report.SimulatedStructuralBytes >= removable-removable/2)
	assert.Equal(t, coldRoots/2, retainedResultCount(c, coldIDs))
	assert.Assert(t, report.AfterPrune.ResultCount == 1+coldRoots/2, "the running session's root and the cold roots left: %d", report.AfterPrune.ResultCount)
}

func TestPrunePlanPrefix(t *testing.T) {
	t.Parallel()

	plan := []prunePlanEntry{
		{reclaimBytes: 10, collected: 1},
		{reclaimBytes: 30, collected: 2},
		{reclaimBytes: 20, collected: 3},
	}
	for _, tc := range []struct {
		name      string
		need      int64
		entries   int
		reclaimed int64
		collected int
	}{
		{"nothing needed", 0, 0, 0, 0},
		{"the first entry is enough", 10, 1, 10, 1},
		{"one byte past an entry takes the next", 11, 2, 40, 3},
		{"exactly the sum of a run", 40, 2, 40, 3},
		{"all of it", 60, 3, 60, 6},
		{"more than the plan frees takes the plan", 61, 3, 60, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reclaimed, collected := prunePlanPrefix(plan, tc.need)
			assert.Equal(t, tc.entries, len(got))
			assert.Equal(t, tc.reclaimed, reclaimed)
			assert.Equal(t, tc.collected, collected)
		})
	}
}

// Classes that ended since the last collection hold no entry, and a metadata
// prune frees them before its estimate counts them: freeing them alone can
// bring the estimate to the maximum, and then nothing is evicted.
func TestCachePruneMetadataEstimateFreesEndedClassesBeforeEvicting(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	var snapshotGCCalls atomic.Int64
	c, err := NewCache(ctx, "", nil, func(context.Context) error {
		snapshotGCCalls.Add(1)
		return nil
	})
	assert.NilError(t, err)
	call := cacheTestIntCall("metadata-prune-ended-classes-only")
	res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(call, 1), nil
	})
	assert.NilError(t, err)
	cacheTestReleaseSession(t, c, ctx)

	c.egraphMu.Lock()
	for i := range 3 {
		c.ensureEqClassForDigestLocked(ctx, fmt.Sprintf("metadata-prune-dead-class-%d", i))
	}
	c.egraphMu.Unlock()

	before := c.MetadataEstimate()
	// Freeing an ended class frees its slot and its digest's entries. The pass
	// stops at the estimate only when the structures that the results could still
	// make would not put it over the maximum, so the maximum has their room.
	c.egraphMu.RLock()
	stateRoom := c.stateUpperBoundLocked()
	c.egraphMu.RUnlock()
	freed := before.EstimatedBytes - 3*(cacheMetadataClassSlotEstimatedBytes+cacheMetadataDigestEstimatedBytes)
	maximum := freed + stateRoom
	report, err := c.PruneMetadataEstimate(ctx, maximum, maximum-1)
	assert.NilError(t, err)
	assert.Equal(t, freed, report.Before.EstimatedBytes)
	assert.Assert(t, !report.Triggered)
	assert.Equal(t, 0, report.CandidateCount)
	assert.Equal(t, 0, report.PlannedRootCount)
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, int64(0), snapshotGCCalls.Load())

	c.egraphMu.RLock()
	_, present := c.resultsByID[res.cacheSharedResult().id]
	c.egraphMu.RUnlock()
	assert.Assert(t, present)
}

func TestCachePruneMetadataEstimateMarksReleaseAndSnapshotGCContext(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	var releaseMarked atomic.Bool
	var snapshotGCMarked atomic.Bool
	c, err := NewCache(ctx, "", nil, func(gcCtx context.Context) error {
		snapshotGCMarked.Store(isMetadataPruneContext(gcCtx))
		return nil
	})
	assert.NilError(t, err)
	call := cacheTestIntCall("metadata-prune-context-marker")
	_, err = c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResultWithOnRelease(call, 1, func(releaseCtx context.Context) error {
			releaseMarked.Store(isMetadataPruneContext(releaseCtx))
			return nil
		}), nil
	})
	assert.NilError(t, err)
	cacheTestReleaseSession(t, c, ctx)

	before := c.MetadataEstimate()
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Assert(t, releaseMarked.Load())
	assert.Assert(t, snapshotGCMarked.Load())
	assert.Assert(t, report.SnapshotGCSucceeded)
}

func TestRemovePersistedEdgeRechecksUnpruneableAfterPlanning(t *testing.T) {
	for _, mode := range []pruneSnapshotMode{pruneSnapshotDisk, pruneSnapshotMetadata} {
		mode := mode
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			ctx := cacheTestContext(t.Context())
			c, err := NewCache(ctx, "", nil, nil)
			assert.NilError(t, err)
			call := cacheTestIntCall("live-unpruneable-recheck")
			res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(call, 1), nil
			})
			assert.NilError(t, err)
			cacheTestReleaseSession(t, c, ctx)

			direct := int64(0)
			if mode == pruneSnapshotMetadata {
				direct = metadataDirectResultBytes(c.MetadataEstimate())
			}
			snapshot := c.snapshotPruneState(mode, direct)
			candidates := c.collectPruneCandidates(ctx, 0, snapshot, nil, CachePrunePolicy{All: true}, time.Now())
			plan, _, _ := buildPrunePlan(snapshot, candidates, 1)
			assert.Assert(t, cmp.Len(plan, 1))

			assert.NilError(t, c.MakeResultUnpruneable(ctx, res))
			_, removed, err := c.removePersistedEdge(ctx, plan[0].candidate.resultID)
			assert.NilError(t, err)
			assert.Assert(t, !removed)

			c.egraphMu.RLock()
			edge, present := c.persistedEdgesByResult[res.cacheSharedResult().id]
			c.egraphMu.RUnlock()
			assert.Assert(t, present)
			assert.Assert(t, edge.unpruneable)
		})
	}
}

func TestCachePruneMetadataEstimateCancellationDoesNotMutate(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	call := cacheTestIntCall("metadata-prune-canceled")
	_, err = c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(call, 1), nil
	})
	assert.NilError(t, err)
	cacheTestReleaseSession(t, c, ctx)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	before := c.MetadataEstimate()
	_, err = c.PruneMetadataEstimate(canceled, before.EstimatedBytes-1, 1)
	assert.ErrorIs(t, err, context.Canceled)
	assert.DeepEqual(t, before, c.MetadataEstimate())
	assert.Equal(t, 1, c.EntryStats().RetainedCalls)
}

func TestCachePruneMetadataEstimateCancellationDuringPlanningDoesNotMutate(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	const resultCount = pruneCancellationCheckInterval + 44
	for i := range resultCount {
		call := cacheTestIntCall(fmt.Sprintf("metadata-prune-canceled-during-planning-%d", i))
		_, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
			ResultCall:    call,
			IsPersistable: true,
		}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(call, i), nil
		})
		assert.NilError(t, err)
	}
	cacheTestReleaseSession(t, c, ctx)

	// PruneMetadataEstimate checks Err twice before structural planning. The
	// cancelable active-root and graph snapshots perform checks three and four,
	// then the graph walk performs check five on its first item and check six
	// after a bounded amount of work. Cancel there to exercise in-flight
	// cancellation deterministically, without sleeps or scheduling races.
	base, cancel := context.WithCancel(ctx)
	planningCtx := &cancelOnErrCheckContext{
		Context:  base,
		cancel:   cancel,
		cancelAt: 6,
	}
	defer cancel()

	before := c.MetadataEstimate()
	report, err := c.PruneMetadataEstimate(planningCtx, before.EstimatedBytes-1, 1)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, int32(6), planningCtx.checks.Load())
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, resultCount, c.EntryStats().RetainedCalls)
	assert.DeepEqual(t, before, c.MetadataEstimate())
}
