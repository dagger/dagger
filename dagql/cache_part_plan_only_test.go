package dagql

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// restoreOffers restores, in one merge, a set file's part whose records each
// carry the offer of one chain, as the service sends them, and returns the
// number of the entry each record landed on, by its chain's tag.
func (f *exhaustionFixture) restoreOffers(t *testing.T, chains ...chainFixture) map[string]uint64 {
	t.Helper()
	sctx, source, srv := transferTestCache(t)
	roots := make([]AnyResult, len(chains))
	bySender := map[uint64]chainFixture{}
	for i, chain := range chains {
		roots[i] = persistedListTestResult(t, sctx, source, srv, "restored-"+chain.tag, &transferTestValue{Text: "pending"})
		bySender[uint64(roots[i].cacheSharedResult().id)] = chain
	}
	bundle := exportTestBundle(t, sctx, source, roots...)
	require.Len(t, bundle.Rows, len(chains))
	byOrdinal := map[TransferOrdinal]chainFixture{}
	for i, value := range bundle.Rows {
		chain, ok := bySender[value.Number]
		require.True(t, ok, "record %d is one of the roots", value.Ordinal)
		byOrdinal[value.Ordinal] = chain
		bundle.Rows[i].Record.Envelope.PendingOffers = []PersistedPartOffer{exhaustionOffer(chain, "", true)}
	}
	reply, err := f.cache.RestoreValues(f.ctx, protocoltest.Download(bundle), nil, "a set file")
	require.NoError(t, err)
	require.True(t, reply.Committed)
	t.Cleanup(func() { require.NoError(t, reply.Release(context.Background())) })
	numbers := map[string]uint64{}
	for _, value := range reply.Values {
		numbers[byOrdinal[value.Ordinal].tag] = value.Number
	}
	require.Len(t, numbers, len(chains))
	return numbers
}

// forEntry is the fixture over the restored entry number, whose part an
// install can then demand, and a channel closed once an install of it has
// begun to prepare.
func (f *exhaustionFixture) forEntry(t *testing.T, number uint64) (*exhaustionFixture, <-chan struct{}) {
	t.Helper()
	f.cache.egraphMu.RLock()
	row := f.cache.resultsByID[sharedResultID(number)]
	f.cache.egraphMu.RUnlock()
	require.NotNil(t, row, "entry %d", number)
	g := *f
	g.receiver = Result[Typed]{shared: row}
	g.operation = new(renewalFallbackOperation)
	g.demand = &PartDemandState{target: f.address}
	started := make(chan struct{})
	var once sync.Once
	partLazyPreparationHooks.Store(number, func(context.Context) (LazyOperationInvocation, error) {
		once.Do(func() { close(started) })
		return g.operation, nil
	})
	t.Cleanup(func() { partLazyPreparationHooks.Delete(number) })
	return &g, started
}

// installs starts the install of the fixture's part, and returns what it ends
// with.
func (f *exhaustionFixture) installs() <-chan error {
	done := make(chan error, 1)
	go func() { done <- f.run() }()
	return done
}

// installLine is the line of the install of entry number.
func (f *exhaustionFixture) installLine(t *testing.T, number uint64) offerLine {
	t.Helper()
	var found []offerLine
	for _, line := range f.logs.lines(t, "remote cache part installed") {
		if line.int(t, "entry") == int64(number) {
			found = append(found, line)
		}
	}
	require.Len(t, found, 1, "the install of entry %d logs one line", number)
	return found[0]
}

// A fresh engine restores a set while its checks start, and the engine
// fetches ahead only what the service's plan names. The restore's merge
// attaches the offers of five parts, and the plan names three of them, one
// after the other. Each part's content is a chain of two layers.
//
//   - A large part the plan names (planned) downloads slowly, layer by layer,
//     while an offer of the same meaning replaces its own; an install that
//     starts then overlaps the download, ends only after it, and finds the
//     first layer unpacked.
//   - A large and a small part the plan doesn't name (unplanned-large,
//     unplanned-small) are neither downloaded nor unpacked by anything but
//     the install that demands them, which prefetching doesn't hold, import
//     or log.
//   - A part the plan names whose download fails on its second layer
//     (planned-failing) installs all the same, and nothing waits for the
//     plan's download.
//   - A part the plan names whose download is still running when the cache
//     closes (planned-closing) leaves no hold, import ahead or running
//     download behind.
func TestRestoredOffersAreFetchedAheadOnlyWhenPlanned(t *testing.T) {
	// A blob this large is a large blob of any prefetcher's default.
	const large = 9 << 20
	planned := newSizedChainFixture(t, "planned", large)
	unplannedLarge := newSizedChainFixture(t, "unplanned-large", large)
	unplannedSmall := newChainFixture(t, "unplanned-small")
	failing := newChainFixture(t, "planned-failing")
	closing := newChainFixture(t, "planned-closing")
	f := newExhaustionFixture(t, planned, unplannedLarge, unplannedSmall, failing, closing)
	t.Cleanup(f.cache.closePartPrefetch)

	url := func(chain chainFixture, i int) string {
		return fmt.Sprintf("https://fixed.invalid/%s/%d", chain.tag, i)
	}
	requests := func(chain chainFixture) (n int) {
		for i := range chain.blobs {
			n += f.transport.count(url(chain, i))
		}
		return n
	}
	held := func(chain chainFixture) bool {
		p := f.cache.partPrefetcher.Load()
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		for i := range chain.blobs {
			if p.holds[chain.digest(i)] != nil {
				return true
			}
		}
		return false
	}
	// Each held layer is let go once, at the point of the sequence that says,
	// or when the test ends.
	slowLayer, closingLayer := make(chan struct{}), make(chan struct{})
	letGoSlow, letGoClosing := sync.OnceFunc(func() { close(slowLayer) }), sync.OnceFunc(func() { close(closingLayer) })
	t.Cleanup(letGoSlow)
	t.Cleanup(letGoClosing)
	// The planned part's second layer waits, so that its download goes layer
	// by layer.
	f.transport.fault(url(planned, 1), contentTestFault{stallAfter: -1, hold: slowLayer})
	// The failing part's second layer is refused once: the plan's download
	// meets it first.
	f.transport.fault(url(failing, 1), contentTestFault{stallAfter: -1, statusAt: map[int]int{1: 500}})
	// The closing part's first layer waits until the test ends.
	f.transport.fault(url(closing, 0), contentTestFault{stallAfter: -1, hold: closingLayer})

	// 1. The restore attaches the five offers, and the plan names the first.
	numbers := f.restoreOffers(t, planned, unplannedLarge, unplannedSmall, failing, closing)

	// 2. The plan fires once the merge has committed. Its first layer
	// downloads and is unpacked ahead while the second still waits.
	applied := f.store.Applies.Load()
	f.cache.PlanPartFetch(f.ctx, numbers[planned.tag], f.address.Part)
	require.Eventually(t, func() bool {
		return f.transport.count(url(planned, 1)) > 0 && f.store.Applies.Load() > applied
	}, 10*time.Second, 5*time.Millisecond, "the planned part's first layer is unpacked ahead while its second downloads")
	require.Equal(t, applied+1, f.store.Applies.Load())

	// 4a. Nothing fetched the parts the plan doesn't name.
	for _, chain := range []chainFixture{unplannedLarge, unplannedSmall} {
		require.Zero(t, requests(chain), "no request for %s's blobs ahead of an install", chain.tag)
		require.False(t, held(chain), "no hold for %s's blobs", chain.tag)
	}

	// 3. An offer of the same meaning replaces the planned part's, at new
	// addresses: the download goes on at the old ones, and the replacement
	// takes over what it did.
	planPart, planStarted := f.forEntry(t, numbers[planned.tag])
	renewed := exhaustionOffer(planned, "", true)
	for i := range planned.blobs {
		renewed.Chain.Addresses[planned.digest(i)] = BlobAddress{URL: fmt.Sprintf("https://renewed.invalid/%s/%d", planned.tag, i)}
	}
	offered, err := f.cache.testOfferParts(f.ctx, planPart.receiver, []PersistedPartOffer{renewed})
	require.NoError(t, err)
	require.Len(t, offered, 1)
	require.Equal(t, OfferAccepted, offered[0].Outcome)
	require.True(t, offered[0].Replaced)
	// An install starts while the second layer downloads. The install is
	// signalled before its import begins, so this proves that the install
	// and the download overlap, and that the install ends only after the
	// download does. It doesn't observe the install waiting on the
	// download's request.
	renewedRequests := func() int {
		return f.transport.count("https://renewed.invalid/planned/0") + f.transport.count("https://renewed.invalid/planned/1")
	}
	installed := planPart.installs()
	select {
	case <-planStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the install of the planned part never began")
	}
	select {
	case err := <-installed:
		t.Fatalf("the install ended before the planned part's second layer downloaded: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.Zero(t, renewedRequests(), "the install requests nothing while the planned download is in flight")
	letGoSlow()
	select {
	case err := <-installed:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the install of the planned part never ended")
	}
	require.True(t, planPart.installed())
	line := f.installLine(t, numbers[planned.tag])
	require.EqualValues(t, 2, line.int(t, "prefetched"), "both layers are the plan's")
	require.EqualValues(t, 2, f.store.Applies.Load()-applied, "each layer is unpacked once")
	require.Zero(t, renewedRequests(), "the replacement downloads nothing the download it took over did not")

	// 4. The installs of the parts the plan doesn't name download and unpack
	// by themselves, and prefetching holds, imports and logs nothing for them.
	for _, chain := range []chainFixture{unplannedLarge, unplannedSmall} {
		part, _ := f.forEntry(t, numbers[chain.tag])
		select {
		case err := <-part.installs():
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatalf("the install of %s never ended", chain.tag)
		}
		require.True(t, part.installed())
		line := f.installLine(t, numbers[chain.tag])
		require.Zero(t, line.int(t, "prefetched"), "%s's install found no layer prefetched", chain.tag)
		require.Positive(t, line.int(t, "bytes"), "%s's install downloaded its own bytes", chain.tag)
		require.False(t, held(chain), "no hold for %s's blobs", chain.tag)
	}
	for _, msg := range []string{"remote cache part prefetched", "remote cache part applied ahead"} {
		for _, line := range f.logs.lines(t, msg) {
			entry := uint64(line.int(t, "entry"))
			require.NotEqual(t, numbers[unplannedLarge.tag], entry, "%s: a line for unplanned-large", msg)
			require.NotEqual(t, numbers[unplannedSmall.tag], entry, "%s: a line for unplanned-small", msg)
		}
	}

	// 5. The plan names a part whose download fails on its second layer. The
	// install still succeeds, at the cost of that layer's own download.
	f.cache.PlanPartFetch(f.ctx, numbers[failing.tag], f.address.Part)
	require.Eventually(t, func() bool {
		for _, line := range f.logs.lines(t, "remote cache part prefetched") {
			if line.int(t, "entry") == int64(numbers[failing.tag]) && line.fields["outcome"] == "error" {
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond, "the plan's download of the failing part fails")
	failedPart, _ := f.forEntry(t, numbers[failing.tag])
	select {
	case err := <-failedPart.installs():
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the install of the part whose planned download failed never ended")
	}
	require.True(t, failedPart.installed())
	require.Equal(t, 2, f.transport.count(url(failing, 1)), "the plan's request and the install's")

	// 6. The cache closes while a planned download is still running.
	f.cache.PlanPartFetch(f.ctx, numbers[closing.tag], f.address.Part)
	require.Eventually(t, func() bool { return f.transport.count(url(closing, 0)) > 0 }, 10*time.Second, 5*time.Millisecond, "the planned download of the closing part runs")
	closed := make(chan struct{})
	go func() {
		f.cache.closePartPrefetch()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("closing the cache left a prefetch goroutine running")
	}
	p := f.cache.partPrefetcher.Load()
	require.NotNil(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.holds, "no hold is left")
	require.Empty(t, p.aheads, "no import ahead is left")
	require.Empty(t, p.fetching, "no download is left")
	require.Zero(t, p.pending, "no bytes are reserved")
}
