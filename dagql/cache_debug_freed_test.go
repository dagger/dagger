package dagql

import (
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func freedEntries(n int64) CacheDebugFreedCount {
	return CacheDebugFreedCount{Results: n, EstimatedBytes: n * cacheMetadataResultEstimatedBytes}
}

func TestFreedCountsScopeReleasesWithWhatTheyCascadeTo(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "freed-scopes"
	before := time.Now()

	// dep's own edge is a's, and top, which b holds, depends on it.
	dep := s.call(ctx, session, "a", "dep", false)
	top := s.call(ctx, session, "b", "top", false)
	assert.NilError(t, s.c.AddExplicitDependency(WithOwnerScope(ctx, "b"), top, dep, "test"))
	s.call(ctx, session, "", "kept", false)

	got := s.c.DebugOwnership().Sessions[0]
	assert.Assert(t, !got.StartedAt.Before(before) && !got.StartedAt.After(time.Now()))
	assert.Equal(t, got.PeakEdges, 3)
	assert.Equal(t, got.HeldEstimatedBytes, 3*cacheMetadataResultEstimatedBytes)

	// a's release leaves dep to top.
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "a"))
	assert.Assert(t, s.registered(dep))
	ownership := s.c.DebugOwnership()
	assert.Equal(t, ownership.Freed.ByCause["owner_scope_release"], freedEntries(0))
	assert.Equal(t, ownership.Sessions[0].FreedByScopeRelease, freedEntries(0))

	// b's release takes top, and dep with it: both are b's release's.
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "b"))
	assert.Assert(t, !s.registered(dep))
	assert.Assert(t, !s.registered(top))
	s.call(ctx, session, "", "later", false)

	ownership = s.c.DebugOwnership()
	assert.Equal(t, ownership.Freed.ByCause["owner_scope_release"], freedEntries(2))
	assert.Equal(t, ownership.Freed.Total, freedEntries(2))
	assert.Equal(t, ownership.Freed.OwnerScopesReleased, int64(2))
	assert.Equal(t, ownership.Freed.OwnerScopeEdgesReleased, int64(2))
	got = ownership.Sessions[0]
	assert.Equal(t, got.FreedByScopeRelease, freedEntries(2))
	assert.Equal(t, got.OwnerScopesReleased, 2)
	assert.Equal(t, got.OwnerScopeEdgesReleased, 2)
	assert.Equal(t, got.Results, 2)
	assert.Equal(t, got.HeldEstimatedBytes, 2*cacheMetadataResultEstimatedBytes)
	assert.Equal(t, got.SessionEdges+got.ScopedEdges, 2)
	assert.Equal(t, got.PeakEdges, 3, "the peak stays")

	// A session that ends leaves the snapshot; what it freed stays in the
	// engine's counts.
	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	ownership = s.c.DebugOwnership()
	assert.Equal(t, len(ownership.Sessions), 0)
	assert.Equal(t, ownership.Freed.ByCause["session_end"], freedEntries(2))
	assert.Equal(t, ownership.Freed.ByCause["owner_scope_release"], freedEntries(2))
	assert.Equal(t, ownership.Freed.Total, freedEntries(4))
	assert.Equal(t, ownership.Freed.SessionsEnded, int64(1))
}

func TestFreedCountsSessionEndsAndPrunes(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "freed-prune"

	// A persisted result outlives the session, with what it depends on.
	dep := s.call(ctx, session, "", "dep", false)
	persisted := s.call(ctx, session, "", "persisted", true)
	assert.NilError(t, s.c.AddExplicitDependency(ctx, persisted, dep, "test"))
	s.call(ctx, session, "", "own", false)
	s.call(ctx, session, "step", "scoped", false)

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.Assert(t, s.registered(persisted))
	assert.Assert(t, s.registered(dep))
	freed := s.c.DebugOwnership().Freed
	assert.Equal(t, freed.ByCause["session_end"], freedEntries(2), "own and the scope's, never released")
	assert.Equal(t, freed.SessionsEnded, int64(1))

	// The prune drops the persisted edge, and dep goes with persisted.
	report, err := s.c.PruneMetadataEstimate(ctx, 2, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, report.RemovedPersistedRootCount, 1)
	assert.Assert(t, !s.registered(persisted))
	assert.Assert(t, !s.registered(dep))
	freed = s.c.DebugOwnership().Freed
	assert.Equal(t, freed.ByCause["metadata_prune"], freedEntries(2))
	assert.Equal(t, freed.ByCause["disk_prune"], freedEntries(0))
	assert.Equal(t, freed.ByCause["other"], freedEntries(0))
	assert.Equal(t, freed.Total, freedEntries(4))
}
