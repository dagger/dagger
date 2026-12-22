package dagql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The bytes prefetching downloads are counted when it fetches them, held
// until an install uses them, and then counted as used. Like the other
// prefetch tests, these don't run in parallel: an exhaustion fixture's
// operation hook is registered by entry number, which another cache's
// fixture can share.
func TestPartPrefetchCountsFetchedThenUsed(t *testing.T) {
	f := newPrefetchFixture(t, true, nil)
	line := f.runJob(t)
	require.Equal(t, "done", line.fields["outcome"])
	size := chainBytes(f.chain)

	counts := f.cache.PartPrefetchCounts()
	require.Equal(t, int64(1), counts.Jobs["done"])
	require.Equal(t, size, counts.Fetched)
	require.Equal(t, size, counts.Held)
	require.Zero(t, counts.Used)
	require.Zero(t, counts.Unread)

	require.NoError(t, f.run())
	require.True(t, f.installed())
	counts = f.cache.PartPrefetchCounts()
	require.Equal(t, size, counts.Fetched)
	require.Equal(t, size, counts.Used, "the install used every fetched byte")
	require.Zero(t, counts.Held)
	require.Zero(t, counts.Unread)
	require.Zero(t, counts.Demand, "the install downloaded nothing itself")
}

// The bytes of a blob no offer wants any more are released unread.
func TestPartPrefetchCountsReleasedUnread(t *testing.T) {
	f := newPrefetchFixture(t, true, nil)
	f.runJob(t)
	size := chainBytes(f.chain)
	f.cache.egraphMu.Lock()
	f.cache.partOfferGone(f.offer)
	f.cache.egraphMu.Unlock()
	f.prefetch.releaseIdle(time.Now())

	counts := f.cache.PartPrefetchCounts()
	require.Equal(t, size, counts.Fetched)
	require.Equal(t, size, counts.Unread)
	require.Zero(t, counts.Used)
	require.Zero(t, counts.Held)
}

// The bytes still held when prefetching closes are released unread.
func TestPartPrefetchCountsReleasedAtClose(t *testing.T) {
	f := newPrefetchFixture(t, true, nil)
	f.runJob(t)
	size := chainBytes(f.chain)
	f.cache.closePartPrefetch()

	counts := f.cache.PartPrefetchCounts()
	require.Equal(t, size, counts.Fetched)
	require.Equal(t, size, counts.Unread)
	require.Zero(t, counts.Used)
	require.Zero(t, counts.Held)
}

// A job whose blobs are all held already has nothing to fetch and logs no
// line, so the summary counts it, as "held".
func TestPartPrefetchCountsJobsThatFindEveryBlobHeld(t *testing.T) {
	f := newPrefetchFixture(t, true, nil)
	require.Equal(t, "done", f.runJob(t).fields["outcome"])
	second := f.donorOffer(t)
	f.prefetch.run(context.Background(), f.job(t, second))

	require.Len(t, f.logs.lines(t, "remote cache part prefetched"), 1, "the second job logged no line")
	counts := f.cache.PartPrefetchCounts()
	require.Equal(t, map[string]int64{"done": 1, "held": 1}, counts.Jobs)
	require.Equal(t, chainBytes(f.chain), counts.Fetched, "the second job fetched nothing")
	for d, offers := range f.holdOffers() {
		require.Contains(t, offers, second, "the held blob %s is for the second offer too", d)
	}
}

// The bytes an install downloads itself are counted as demand, and whether
// the plan named its offer is on its line, with prefetching never started or
// started with nothing planned.
func TestPartDemandCountsInstallDownloads(t *testing.T) {
	check := func(t *testing.T, f *exhaustionFixture) {
		t.Helper()
		require.NoError(t, f.run())
		require.True(t, f.installed())
		installs := f.logs.lines(t, "remote cache part installed")
		require.Len(t, installs, 1)
		downloaded := installs[0].int(t, "bytes")
		require.Positive(t, downloaded, "nothing was prefetched, so the install downloads the chain")
		require.Equal(t, false, installs[0].fields["planned"])
		counts := f.cache.PartPrefetchCounts()
		require.Equal(t, downloaded, counts.Demand)
		require.Zero(t, counts.Fetched)
		require.Empty(t, counts.Jobs)
	}
	t.Run("prefetching never started", func(t *testing.T) {
		chain := newChainFixture(t, "demand")
		f := newExhaustionFixture(t, chain)
		f.attach(t, f.receiver, exhaustionOffer(chain, "", true))
		require.Nil(t, f.cache.partPrefetcher.Load())
		check(t, f)
	})
	t.Run("the offer is not planned", func(t *testing.T) {
		check(t, newUnplannedPrefetchFixture(t, true, nil).exhaustionFixture)
	})
}

// An install reports whether the plan names the offer it was admitted with,
// not the offer the row holds when its import starts.
func TestPartInstallPlannedIsTheAdmittedOffer(t *testing.T) {
	admit := func(t *testing.T, f *prefetchFixture) (*PartSourceLease, bool) {
		t.Helper()
		source, _, err := f.cache.scanPartSources(f.ctx, f.receiver, f.address, &PartDemandState{})
		require.NoError(t, err)
		require.NotNil(t, source)
		t.Cleanup(func() { require.NoError(t, source.Release(f.ctx)) })
		_, planned := f.cache.partPrefetchHeld(f.ctx, source.offer.Chain.Layers, source.admitted)
		return source, planned
	}
	t.Run("the plan names it", func(t *testing.T) {
		f := newPrefetchFixture(t, true, nil)
		source, planned := admit(t, f)
		require.Same(t, f.offer, source.admitted)
		require.True(t, planned)
	})
	t.Run("the plan does not name it, and names its replacement before the import starts", func(t *testing.T) {
		f := newUnplannedPrefetchFixture(t, true, nil)
		source, planned := admit(t, f)
		require.Same(t, f.offer, source.admitted)
		require.False(t, planned)

		next := f.replace(t, exhaustionOffer(f.chain, "", true))
		_, planned = f.cache.partPrefetchHeld(f.ctx, source.offer.Chain.Layers, source.admitted)
		require.False(t, planned, "the plan names the replacement, not the offer admitted")
		replacement, planned := admit(t, f)
		require.Same(t, next, replacement.admitted)
		require.True(t, planned)
	})
}

// chainBytes is the size of chain's blobs.
func chainBytes(chain chainFixture) int64 {
	var n int64
	for _, blob := range chain.blobs {
		n += int64(len(blob))
	}
	return n
}
