package dagql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOwnershipReportsTheMetadataEstimateAndPrunes(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "prunes"
	s.call(ctx, session, "", "persisted", true)
	s.call(ctx, session, "", "own", false)

	ownership := s.c.DebugOwnership()
	require.Equal(t, 2, ownership.MetadataEstimate.Results)
	require.Equal(t, s.c.MetadataEstimate().EstimatedBytes, ownership.MetadataEstimate.EstimatedBytes)
	require.Zero(t, ownership.MetadataPrunes.Runs)
	require.Nil(t, ownership.MetadataPrunes.Last)
	require.Nil(t, ownership.RetainedSaves, "a cache without crash recovery has no retained store")

	// Under its maximum, a prune runs and prunes nothing.
	started := time.Now()
	_, err := s.c.PruneMetadataEstimate(ctx, 1<<40, 1<<39)
	require.NoError(t, err)
	prunes := s.c.DebugOwnership().MetadataPrunes
	require.Equal(t, int64(1), prunes.Runs)
	require.Zero(t, prunes.Triggered)
	require.NotNil(t, prunes.Last)
	require.Nil(t, prunes.LastTriggered)
	require.False(t, prunes.Last.Triggered)
	require.False(t, prunes.Last.At.Before(started))
	require.Equal(t, int64(1<<40), prunes.Last.MaximumEstimatedBytes)
	require.Zero(t, prunes.Last.ReclaimedEstimatedBytes)

	// Over it, once the session is gone, it removes the persisted root.
	require.NoError(t, s.c.ReleaseSession(ctx, session))
	_, err = s.c.PruneMetadataEstimate(ctx, 2, 1)
	require.NoError(t, err)
	ownership = s.c.DebugOwnership()
	prunes = ownership.MetadataPrunes
	require.Equal(t, int64(2), prunes.Runs)
	require.Equal(t, int64(1), prunes.Triggered)
	require.Same(t, prunes.Last, prunes.LastTriggered)
	require.True(t, prunes.Last.Triggered)
	require.Equal(t, 1, prunes.Last.RemovedRoots)
	require.Equal(t, prunes.Last.BeforeEstimatedBytes-prunes.Last.AfterEstimatedBytes, prunes.Last.ReclaimedEstimatedBytes)
	require.Greater(t, prunes.Last.ReclaimedEstimatedBytes, int64(0))
	require.Empty(t, prunes.Last.Error)
	require.Zero(t, ownership.MetadataEstimate.Results)

	// A prune that fails says why.
	_, err = s.c.PruneMetadataEstimate(ctx, 1, 2)
	require.Error(t, err)
	prunes = s.c.DebugOwnership().MetadataPrunes
	require.Equal(t, int64(3), prunes.Runs)
	require.Equal(t, err.Error(), prunes.Last.Error)
	require.True(t, prunes.LastTriggered.Triggered, "the last that pruned stays")
}

func TestOwnershipCountsRetainedSaves(t *testing.T) {
	t.Parallel()
	// The window is longer than the test: the requests made within it
	// wait, and only the first is answered.
	ctx, srv, saves := retainedSavesTestCache(t, time.Hour)
	c := saves.c
	stats := func() CacheDebugRetainedSaves {
		t.Helper()
		got := c.DebugOwnership().RetainedSaves
		require.NotNil(t, got)
		return *got
	}

	start := stats()
	require.Equal(t, int64(1), start.Saves, "the start saves what it restored")
	require.Zero(t, start.Requests)
	require.NotNil(t, start.Last)
	require.Zero(t, start.Last.Roots)

	saves.retain(t, ctx, srv, "first")
	c.SaveRetained()
	saves.next(t)
	got := stats()
	require.Equal(t, int64(1), got.Requests)
	require.Equal(t, int64(2), got.Saves)
	require.Zero(t, got.NotReady)
	require.Zero(t, got.Failed)
	require.Equal(t, 1, got.Last.Roots)
	require.GreaterOrEqual(t, got.Last.Entries, 1)
	require.GreaterOrEqual(t, got.Last.Written, 1)
	require.False(t, got.Last.At.Before(start.Last.At))
	require.GreaterOrEqual(t, got.TotalMS, start.TotalMS+got.Last.DurationMS)

	saves.resume()
	for range 3 {
		c.SaveRetained()
	}
	got = stats()
	require.Equal(t, int64(4), got.Requests)
	require.Equal(t, int64(2), got.Saves, "the requests within the window wait for one save")
}
