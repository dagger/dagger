package dagql

import (
	"context"
	"sync/atomic"
	"testing"

	"gotest.tools/v3/assert"
)

func TestMetadataEstimateCountsTheExternalBytesTheEngineReports(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	var external atomic.Int64
	c, err := NewCache(ctx, "", nil, nil, WithExternalBytes(external.Load))
	assert.NilError(t, err)
	cacheTestPublishString(t, ctx, c, "external-bytes-result", 8, true)

	base := c.MetadataEstimate()
	assert.Equal(t, int64(0), base.ExternalBytes)

	external.Store(5 << 20)
	got := c.MetadataEstimate()
	assert.Equal(t, int64(5<<20), got.ExternalBytes)
	assert.Equal(t, base.EstimatedBytes+5<<20, got.EstimatedBytes, "the external bytes are in the total, and nothing else changed")

	// A cache that is given no function counts none.
	plain, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	assert.Equal(t, int64(0), plain.MetadataEstimate().ExternalBytes)
}

// The bytes the engine holds for snapshots go to the results that own
// snapshots, each an equal share, so that removing one credits its share and
// removing a result that owns none credits none. A cache whose results own none
// shares them among all.
func TestPruneSnapshotSharesExternalBytesAmongTheResultsThatOwnSnapshots(t *testing.T) {
	t.Parallel()

	newSnapshot := func(owners map[sharedResultID]bool) pruneSnapshot {
		s := pruneSnapshot{results: map[sharedResultID]pruneSnapshotResult{}}
		for id, owns := range owners {
			s.results[id] = pruneSnapshotResult{resultID: id, directResultBytes: 100, ownsSnapshots: owns}
			res := s.results[id]
			res.entry.SizeBytes = 100
			s.results[id] = res
		}
		return s
	}

	s := newSnapshot(map[sharedResultID]bool{1: true, 2: true, 3: false, 4: true, 5: false})
	s.prorateExternalBytes(3000)
	for id, owns := range map[sharedResultID]bool{1: true, 2: true, 3: false, 4: true, 5: false} {
		want := int64(100)
		if owns {
			want += 1000
		}
		assert.Equal(t, want, s.results[id].directResultBytes, "result %d", id)
		assert.Equal(t, want, s.results[id].entry.SizeBytes, "result %d's reported size", id)
	}

	none := newSnapshot(map[sharedResultID]bool{1: false, 2: false, 3: false, 4: false})
	none.prorateExternalBytes(4000)
	for id := range none.results {
		assert.Equal(t, int64(1100), none.results[id].directResultBytes, "result %d", id)
	}

	// An amount that doesn't divide among the sharers is credited in full: the
	// shares add up to it, so removing every result credits the whole.
	credited := func(s pruneSnapshot) (total int64) {
		for _, res := range s.results {
			total += res.directResultBytes - 100
		}
		return total
	}
	uneven := newSnapshot(map[sharedResultID]bool{1: true, 2: true, 3: true, 4: false})
	uneven.prorateExternalBytes(2)
	assert.Equal(t, int64(2), credited(uneven))
	assert.Equal(t, int64(0), uneven.results[4].directResultBytes-100)
	// The remainder goes to the owners with the lowest IDs, whatever order a
	// map gives them in, so every pass over the same cache shares it alike.
	for range 20 {
		again := newSnapshot(map[sharedResultID]bool{1: true, 2: true, 3: true, 4: false})
		again.prorateExternalBytes(2)
		assert.Equal(t, int64(1), again.results[1].directResultBytes-100)
		assert.Equal(t, int64(1), again.results[2].directResultBytes-100)
		assert.Equal(t, int64(0), again.results[3].directResultBytes-100)
	}
	unevenNone := newSnapshot(map[sharedResultID]bool{1: false, 2: false, 3: false})
	unevenNone.prorateExternalBytes(1000)
	assert.Equal(t, int64(1000), credited(unevenNone))
	for id, res := range unevenNone.results {
		want := int64(333)
		if id == 1 {
			want = 334
		}
		assert.Equal(t, want, res.directResultBytes-100, "result %d", id)
		assert.Equal(t, res.directResultBytes, res.entry.SizeBytes)
	}

	// Nothing to share, and nothing to share it among.
	same := newSnapshot(map[sharedResultID]bool{1: true})
	same.prorateExternalBytes(0)
	same.prorateExternalBytes(-5)
	assert.Equal(t, int64(100), same.results[1].directResultBytes)
	var empty pruneSnapshot
	empty.prorateExternalBytes(1000)
}

// A prune counts the external bytes in what it must free, credits each removed
// result its share, and measures again after the snapshots are collected, which
// is when the engine frees what they held.
func TestPruneMetadataEstimateSharesExternalBytesAndMeasuresAfterSnapshotGC(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	const external = 3 << 20
	var held atomic.Int64
	held.Store(external)
	var collected atomic.Bool
	c, err := NewCache(ctx, "", nil, func(context.Context) error {
		// Collecting the snapshots of the removed results frees most of what
		// the engine held for them.
		held.Store(external / 10)
		collected.Store(true)
		return nil
	}, WithExternalBytes(held.Load))
	assert.NilError(t, err)

	results := make([]AnyResult, 0, 3)
	for _, field := range []string{"external-a", "external-b", "external-c"} {
		results = append(results, cacheTestPublishString(t, ctx, c, field, 1, true))
	}
	cacheTestReleaseSession(t, c, ctx)
	for i, res := range results {
		c.egraphMu.Lock()
		res.cacheSharedResult().createdAtUnixNano = int64(i + 1)
		res.cacheSharedResult().lastUsedAtUnixNano = int64(i + 1)
		c.egraphMu.Unlock()
	}

	before := c.MetadataEstimate()
	assert.Equal(t, int64(external), before.ExternalBytes)

	// No result owns a snapshot here, so each of the three has a third. One
	// removal frees about a third of the external bytes, short of the half
	// the prune needs, so it removes two.
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, before.EstimatedBytes-external/2)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, 2, report.PlannedRootCount)
	assert.Assert(t, report.SimulatedStructuralBytes >= 2*external/3, "the two credit their shares: %d", report.SimulatedStructuralBytes)
	assert.Equal(t, int64(external), report.Before.ExternalBytes)

	assert.Assert(t, collected.Load())
	assert.Assert(t, report.SnapshotGCSucceeded)
	assert.Equal(t, int64(external/10), report.AfterPrune.ExternalBytes, "the report measures again after the collection")
	assert.Equal(t, 1, report.AfterPrune.ResultCount)
	assert.Equal(t, report.AfterPrune.EstimatedBytes, c.MetadataEstimate().EstimatedBytes)
}
