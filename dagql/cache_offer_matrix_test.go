package dagql

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// onSecondRevisionRead runs fn between OfferParts' owner preparation and its
// publication: capture reads the output revision once, and the check after
// preparation reads it again.
func onSecondRevisionRead(object *transferTestValue, fn func()) {
	var reads atomic.Int32
	object.revisionHook = func() {
		if reads.Add(1) == 2 {
			fn()
		}
	}
}

func bumpGateRevision(c *Cache, row *sharedResult) {
	gate := row.partGateCell().loadOrCreate()
	c.egraphMu.Lock()
	gate.mu.Lock()
	gate.revision++
	gate.mu.Unlock()
	c.egraphMu.Unlock()
}

func TestOfferPartsPreparationWindow(t *testing.T) {
	blob := digest.FromString("content")
	offerWith := func(dep AnyResult) PersistedPartOffer {
		offer := testLiveOffer()
		offer.Owner.DependencyIDs = []uint64{uint64(dep.cacheSharedResult().id)}
		offer.Chain.Layers = []snapshots.ExportLayer{{Descriptor: ocispec.Descriptor{Digest: blob, Size: 7, MediaType: ocispec.MediaTypeImageLayer}}}
		return offer
	}
	t.Run("preparation holds references across collection", func(t *testing.T) {
		ctx, c, srv := transferTestCache(t)
		object := &transferTestValue{Text: "pending"}
		receiver := persistedListTestResult(t, ctx, c, srv, "receiver", object)
		dep := persistedListTestResult(t, ctx, c, srv, "dep", String("dep"))
		depRow := dep.cacheSharedResult()
		collected := false
		onSecondRevisionRead(object, func() {
			// Drop every other hold on the reference while only the prepared
			// owner protects it.
			require.NoError(t, c.ReleaseSession(ctx, "test-session"))
			_, _, err := c.removePersistedEdge(ctx, depRow.id)
			require.NoError(t, err)
			c.egraphMu.RLock()
			collected = c.resultsByID[depRow.id] != depRow
			c.egraphMu.RUnlock()
		})
		out, err := c.testOfferParts(ctx, receiver, []PersistedPartOffer{offerWith(dep)})
		require.NoError(t, err)
		require.False(t, collected, "the preparation hold kept the reference registered")
		require.Equal(t, OfferAccepted, out[0].Outcome)
		row := receiver.cacheSharedResult()
		c.egraphMu.Lock()
		owners := depRow.incomingOwnershipCount.Load()
		queue, err := c.retirePartOfferLocked(ctx, row, testLiveOffer().Address)
		var callbacks []OnReleaseFunc
		if err == nil {
			callbacks, err = c.collectUnownedResultsLocked(ctx, queue)
		}
		depCollected := c.resultsByID[depRow.id] == nil
		c.egraphMu.Unlock()
		require.Equal(t, int64(1), owners, "only the published slot owns it")
		require.NoError(t, err)
		require.True(t, depCollected, "the slot was its last owner")
		require.NoError(t, runOnReleaseFuncs(ctx, callbacks))
	})
	for _, mode := range []string{"new offer", "same-owner refresh", "different-owner replacement"} {
		t.Run(mode+" refused after preparation", func(t *testing.T) {
			ctx, c, srv := transferTestCache(t)
			object := &transferTestValue{Text: "pending"}
			receiver := persistedListTestResult(t, ctx, c, srv, "receiver", object)
			dep := persistedListTestResult(t, ctx, c, srv, "dep", String("dep"))
			other := persistedListTestResult(t, ctx, c, srv, "other", String("other"))
			row := receiver.cacheSharedResult()
			key, _ := partAddressKey(testLiveOffer().Address)
			initial := offerWith(dep)
			var owner *offerOwner
			if mode != "new offer" {
				out, err := c.testOfferParts(ctx, receiver, []PersistedPartOffer{initial})
				require.NoError(t, err)
				require.Equal(t, OfferAccepted, out[0].Outcome)
				owner = row.testPartOffers()[key].owner
			}
			next := offerWith(dep)
			switch mode {
			case "same-owner refresh":
				next.Chain.Addresses = map[digest.Digest]BlobAddress{blob: {URL: "https://refresh.invalid/blob"}}
			case "different-owner replacement":
				next = offerWith(other)
			}
			c.egraphMu.RLock()
			depBase, otherBase, revision := dep.cacheSharedResult().incomingOwnershipCount.Load(), other.cacheSharedResult().incomingOwnershipCount.Load(), row.transferRevision
			c.egraphMu.RUnlock()
			onSecondRevisionRead(object, func() { bumpGateRevision(c, row) })
			out, err := c.testOfferParts(ctx, receiver, []PersistedPartOffer{next})
			require.ErrorIs(t, err, ErrPersistStateNotReady)
			require.Equal(t, OfferUnavailable, out[0].Outcome)
			require.False(t, out[0].Replaced)
			c.egraphMu.RLock()
			currentRevision := row.transferRevision
			depOwners, otherOwners := dep.cacheSharedResult().incomingOwnershipCount.Load(), other.cacheSharedResult().incomingOwnershipCount.Load()
			offerCount, ownerCount := len(row.testPartOffers()), len(c.offerOwners)
			slot := row.testPartOffers()[key]
			var slotOwner *offerOwner
			var record PersistedPartOffer
			var holds int64
			var copyErr error
			if slot != nil {
				slotOwner = slot.owner
				records, err := clonePartOffers([]PersistedPartOffer{slot.record()})
				copyErr = err
				if err == nil {
					record = records[0]
				}
			}
			if owner != nil {
				holds = owner.holds
			}
			c.egraphMu.RUnlock()
			require.Equal(t, revision, currentRevision, "nothing published")
			require.Equal(t, depBase, depOwners)
			require.Equal(t, otherBase, otherOwners)
			if mode == "new offer" {
				require.Zero(t, offerCount)
				require.Zero(t, ownerCount, "the prepared owner was released")
				return
			}
			require.NoError(t, copyErr)
			require.Same(t, owner, slotOwner)
			require.Equal(t, initial, record, "the slot keeps its record")
			require.Equal(t, int64(1), holds, "the preparation hold was released exactly once")
			require.Equal(t, 1, ownerCount)
		})
	}
}

type settlementFixture struct {
	ctx      context.Context
	cache    *Cache
	manager  *lifetimeFailManager
	receiver AnyResult
	first    AnyResult
	second   AnyResult
	offer    PersistedPartOffer
	address  PersistedPartAddress
	entered  chan struct{}
	resume   func()
}

func newSettlementFixture(t *testing.T) *settlementFixture {
	t.Helper()
	chain := newChainFixture(t, "settlement")
	store := testutil.NewStore(t)
	ctx, c, srv := transferTestCache(t)
	f := &settlementFixture{ctx: ctx, cache: c, manager: &lifetimeFailManager{SnapshotManager: store.Manager}, address: PersistedPartAddress{Part: "snapshot"}, entered: make(chan struct{})}
	c.snapshotManager = f.manager
	f.receiver = persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	f.first = persistedListTestResult(t, ctx, c, srv, "first", String("first"))
	f.second = persistedListTestResult(t, ctx, c, srv, "second", String("second"))
	partEncodedReceiver(t, ctx, c, f.receiver)
	release := make(chan struct{})
	var entered, resumed sync.Once
	f.resume = func() { resumed.Do(func() { close(release) }) }
	t.Cleanup(f.resume)
	provider := &testutil.Provider{InfoReaderProvider: chain.chain.Provider, BeforeRead: func(ctx context.Context, _ ocispec.Descriptor) error {
		entered.Do(func() { close(f.entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}}
	c.SetPartContentSource(lifetimeChainSource{provider})
	f.offer = PersistedPartOffer{Address: f.address, Value: SnapshotValue{Kind: "directory", Path: "/"}, Chain: OfferedChain{Layers: chain.lower.Layers}, Owner: PersistedOfferOwner{DependencyIDs: []uint64{uint64(f.first.cacheSharedResult().id)}}}
	out, err := c.testOfferParts(ctx, f.receiver, []PersistedPartOffer{f.offer})
	require.NoError(t, err)
	require.Equal(t, OfferAccepted, out[0].Outcome)
	return f
}

// acquire installs the receiver's own offer in an obtain task. finishBody can
// hold the installed output before settlement: OwnerSyncReady cannot gate this
// path because installChainPart's inline handoff already opens ownerSync.
func (f *settlementFixture) acquire(finishBody <-chan struct{}, committed chan<- struct{}) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- f.cache.RunLazyTask(f.ctx, f.receiver, "obtain:settlement", LazyTaskSpec{Body: func(ctx context.Context) error {
			source, err := f.cache.AcquireEquivalentPartSource(ctx, f.receiver, f.address)
			if err != nil {
				return err
			}
			if source == nil || source.offerOwner == nil {
				return errors.New("expected the receiver's own offer")
			}
			permit, _, err := f.cache.TryAcquire(ctx, f.receiver, f.address, PartTaskFromContext(ctx))
			if err != nil {
				return errors.Join(err, source.Release(ctx))
			}
			err = f.cache.installChainPart(ctx, f.receiver, source, permit, &PartDemandState{target: f.address})
			if committed != nil {
				close(committed)
			}
			if err != nil || finishBody == nil {
				return err
			}
			select {
			case <-finishBody:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(5 * time.Second):
				return errors.New("timed out waiting to finish the acquisition body")
			}
		}})
	}()
	return done
}

func (f *settlementFixture) replacement() PersistedPartOffer {
	offer := f.offer
	offer.Value.Path = "/replacement"
	offer.Owner.DependencyIDs = []uint64{uint64(f.second.cacheSharedResult().id)}
	return offer
}

func (f *settlementFixture) counts() (first, second int64) {
	f.cache.egraphMu.RLock()
	defer f.cache.egraphMu.RUnlock()
	return f.first.cacheSharedResult().incomingOwnershipCount.Load(), f.second.cacheSharedResult().incomingOwnershipCount.Load()
}

func (f *settlementFixture) requireSettled(t *testing.T, firstBase, secondBase int64) {
	t.Helper()
	row := f.receiver.cacheSharedResult()
	f.cache.egraphMu.RLock()
	offerCount, ownerCount := len(row.testPartOffers()), len(f.cache.offerOwners)
	f.cache.egraphMu.RUnlock()
	require.Zero(t, offerCount, "settlement removed every current offer")
	require.Zero(t, ownerCount)
	first, second := f.counts()
	require.Equal(t, firstBase, first, "no double decrement")
	require.Equal(t, secondBase, second, "no double decrement")
	key, _ := partAddressKey(f.address)
	gate := row.partGateCell().loadOrCreate()
	gate.mu.Lock()
	phase := gate.outputs.get(key).phase
	gate.mu.Unlock()
	require.Equal(t, PartComplete, phase)
	out, err := f.cache.testOfferParts(f.ctx, f.receiver, []PersistedPartOffer{f.replacement()})
	require.NoError(t, err)
	require.Equal(t, OfferAlreadyComplete, out[0].Outcome)
	f.cache.egraphMu.RLock()
	finalOfferCount := len(row.testPartOffers())
	f.cache.egraphMu.RUnlock()
	require.Zero(t, finalOfferCount, "a final part attracts no offer")
}

func TestOfferSettlementReplacement(t *testing.T) {
	t.Run("replacement during the winning acquisition is retired", func(t *testing.T) {
		f := newSettlementFixture(t)
		attemptReleased := armLazyAttemptReleased(f.cache)
		firstBase, secondBase := f.counts()
		done := f.acquire(nil, nil)
		waitWithinT(t, f.entered, done)
		key, _ := partAddressKey(f.address)
		f.cache.egraphMu.RLock()
		winner := f.receiver.cacheSharedResult().testPartOffers()[key].owner
		f.cache.egraphMu.RUnlock()
		out, err := f.cache.testOfferParts(f.ctx, f.receiver, []PersistedPartOffer{f.replacement()})
		require.NoError(t, err)
		require.Equal(t, OfferAccepted, out[0].Outcome)
		require.True(t, out[0].Replaced)
		f.cache.egraphMu.RLock()
		slots, holds := winner.slots, winner.holds
		f.cache.egraphMu.RUnlock()
		require.Equal(t, int64(0), slots)
		require.Equal(t, int64(1), holds, "the admitted acquisition keeps its own hold")
		f.resume()
		require.NoError(t, within(t, done))
		waitLazyAttemptReleased(t, attemptReleased)
		// The winner's owner ended with its acquisition; the replacement
		// ended at settlement.
		f.requireSettled(t, firstBase-1, secondBase)
	})
	t.Run("acceptance after commit waits for settlement", func(t *testing.T) {
		f := newSettlementFixture(t)
		attemptReleased := armLazyAttemptReleased(f.cache)
		firstBase, secondBase := f.counts()
		finishBody, committed := make(chan struct{}), make(chan struct{})
		releaseBody := sync.OnceFunc(func() { close(finishBody) })
		f.resume()
		done := f.acquire(finishBody, committed)
		t.Cleanup(func() {
			releaseBody()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("acquisition cleanup: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("timed out joining the acquisition")
			}
		})
		waitWithinT(t, committed, done)
		out, err := f.cache.testOfferParts(f.ctx, f.receiver, []PersistedPartOffer{f.replacement()})
		require.NoError(t, err)
		require.Equal(t, OfferExecutionStarted, out[0].Outcome, "an installed output closes offer admission, and is not complete before it settles")
		f.cache.egraphMu.RLock()
		offerCount := len(f.receiver.cacheSharedResult().testPartOffers())
		f.cache.egraphMu.RUnlock()
		require.Equal(t, 1, offerCount, "the older slot waits for settlement")
		releaseBody()
		require.NoError(t, within(t, done))
		waitLazyAttemptReleased(t, attemptReleased)
		f.requireSettled(t, firstBase-1, secondBase)
	})
	for _, backref := range []bool{false, true} {
		name := "failed sync keeps the output, not the acquisition hold"
		if backref {
			name += ", with a back-reference to the receiver"
		}
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t)
			attemptReleased := armLazyAttemptReleased(f.cache)
			if backref {
				transferTestDependency(f.cache, f.ctx, f.first, f.receiver)
			}
			firstBase, secondBase := f.counts()
			f.resume()
			f.manager.fail.Store(true)
			require.ErrorIs(t, within(t, f.acquire(nil, nil)), errLifetimeSync)
			waitLazyAttemptReleased(t, attemptReleased)
			row := f.receiver.cacheSharedResult()
			key, _ := partAddressKey(f.address)
			f.cache.egraphMu.RLock()
			slot := row.testPartOffers()[key]
			present := slot != nil
			var slots, holds int64
			if present {
				slots, holds = slot.owner.slots, slot.owner.holds
			}
			f.cache.egraphMu.RUnlock()
			require.True(t, present, "settlement has not run")
			require.Equal(t, slots, holds, "the acquisition hold ended before sync")
			require.NotEmpty(t, row.loadPayloadState().snapshotLinkIntent.Links, "the installed output is retained")
			out, err := f.cache.testOfferParts(f.ctx, f.receiver, []PersistedPartOffer{f.replacement()})
			require.NoError(t, err)
			require.Equal(t, OfferExecutionStarted, out[0].Outcome, "the retained output is not complete until a retry settles it")
			gate := row.partGateCell().loadOrCreate()
			gate.mu.Lock()
			state := gate.outputs.get(key)
			gate.mu.Unlock()
			require.Equal(t, PartOutputInstalled, state.phase)
			// A later demand retries bookkeeping only; settlement then retires
			// the slot once.
			require.NoError(t, f.cache.joinPartInstallation(f.ctx, f.receiver, state.task))
			waitLazyAttemptReleased(t, attemptReleased)
			f.requireSettled(t, firstBase-1, secondBase)
		})
	}
}

// waitWithinT waits for ready, failing early if the task ends first.
func waitWithinT(t *testing.T, ready <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("task ended before the barrier: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the barrier")
	}
}

func TestOfferResourcesDoNotGateLookup(t *testing.T) {
	chain := newChainFixture(t, "resources")
	f := newExhaustionFixture(t, chain)
	c := f.cache
	// No prefetch worker: accepting the offer queues its background
	// prefetch, whose requests the zero-transfer check below would count,
	// though a demand never makes them.
	c.partPrefetchConfig = &partPrefetchConfig{budget: 1 << 30, ttl: time.Hour, queue: 8}
	row := f.receiver.cacheSharedResult()
	socket := persistedListTestResult(t, f.ctx, c, f.srv, "socket", String("socket"))
	c.egraphMu.Lock()
	socket.cacheSharedResult().sessionResourceHandle = "socket"
	_, err := c.recomputeRequiredSessionResourcesLocked(socket.cacheSharedResult())
	c.egraphMu.Unlock()
	require.NoError(t, err)
	lookup, err := c.partLookupFor(row)
	require.NoError(t, err)
	ordinary := func(session string) *sharedResult {
		c.egraphMu.Lock()
		defer c.egraphMu.Unlock()
		match := c.lookupMatchForCallLocked(row.loadResultCall(), lookup.recipe, lookup.self, lookup.inputs, time.Now().Unix())
		return c.selectLookupCandidateForSessionLocked(resultResourceScope{sessionID: session}, match.candidates)
	}
	require.Same(t, row, ordinary("no-socket"))
	generation := row.requiredSessionResourcesGen.Load()

	offer := exhaustionOffer(chain, "", true)
	socketID := uint64(socket.cacheSharedResult().id)
	offer.Value.Services = []TransferredServiceBinding{{ServiceResultID: socketID, Hostname: "svc"}}
	offer.Owner.DependencyIDs = []uint64{socketID}
	out, err := c.testOfferParts(f.ctx, f.receiver, []PersistedPartOffer{offer})
	require.NoError(t, err)
	require.Equal(t, OfferAccepted, out[0].Outcome)
	c.egraphMu.RLock()
	noRequirements := row.requiredSessionResources == nil || row.requiredSessionResources.Empty()
	c.egraphMu.RUnlock()
	require.True(t, noRequirements, "offer-only resources are not lookup requirements")
	require.Equal(t, generation, row.requiredSessionResourcesGen.Load())
	require.Same(t, row, ordinary("no-socket"), "a session without the socket still hits the receiver")

	// An unauthorized demand skips only that offer and runs the next route.
	require.ErrorIs(t, f.run(), errRenewalFallbackRan)
	require.EqualValues(t, 1, f.operation.runs.Load())
	require.Zero(t, f.transport.total())
	c.egraphMu.RLock()
	offerCount := len(row.testPartOffers())
	c.egraphMu.RUnlock()
	require.Equal(t, 1, offerCount, "skipping does not remove the slot")

	// An authorized demand installs the exact references; ordinary
	// requirements then propagate.
	session, err := partSession(f.ctx)
	require.NoError(t, err)
	require.NoError(t, c.BindSessionResource(f.ctx, session, "client", "socket", new(int)))
	f.demand = &PartDemandState{target: f.address}
	require.NoError(t, f.run())
	require.True(t, f.installed())
	require.EqualValues(t, 1, f.operation.runs.Load())
	c.egraphMu.RLock()
	ownsSocket := row.deps.has(sharedResultID(socketID))
	requiresSocket := cacheTestSessionResourceSetContains(row.requiredSessionResources, "socket")
	c.egraphMu.RUnlock()
	require.True(t, ownsSocket, "installed references are direct edges")
	require.True(t, requiresSocket)
	require.Greater(t, row.requiredSessionResourcesGen.Load(), generation)
	require.Nil(t, ordinary("no-socket"), "the installed output's requirement now gates lookup")
	require.Same(t, row, ordinary(session))
}

func TestCacheCloseWithShutdownError(t *testing.T) {
	cause := errors.New("remote cache integration did not stop")
	closeContext := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		return ctx
	}
	// These caches are closed by each case; a close that shares the once
	// returns the earlier result, so cleanup does not assert it.
	open := func(t *testing.T, path string) *Cache {
		ctx := cacheTestContext(t.Context())
		c, err := NewCache(ctx, path, nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.CloseDiscardingPersistence() })
		srv := newDagqlServerForTest(t, &persistCodecRoot{})
		ctx = srvToContext(ContextWithCache(ctx, c), srv)
		persistedListTestResult(t, ctx, c, srv, "root", String("value"))
		return c
	}
	t.Run("seeded cause keeps the checkpoint dirty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cache.db")
		c := open(t, path)
		err := c.CloseWithShutdownError(closeContext(t), cause)
		require.ErrorIs(t, err, cause)
		require.ErrorIs(t, c.Close(closeContext(t)), cause, "a later close returns the same failure")
		_, reopened, _ := persistedListTestCache(t, path)
		require.Equal(t, CachePersistenceResetUncleanShutdown, reopened.PersistenceResetReason())
	})
	t.Run("nil cause closes cleanly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cache.db")
		c := open(t, path)
		require.NoError(t, c.CloseWithShutdownError(closeContext(t), nil))
		_, reopened, _ := persistedListTestCache(t, path)
		require.Equal(t, CachePersistenceResetNone, reopened.PersistenceResetReason())
	})
	t.Run("discarded cache ignores a later cause", func(t *testing.T) {
		c := open(t, filepath.Join(t.TempDir(), "cache.db"))
		require.NoError(t, c.CloseDiscardingPersistence())
		require.NoError(t, c.CloseWithShutdownError(closeContext(t), cause))
	})
}

func TestRenewalShutdownDrainsOwnership(t *testing.T) {
	chain := newChainFixture(t, "drain")
	closeAsync := func(c *Cache) <-chan error {
		closed := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		go func() {
			defer cancel()
			closed <- c.Close(ctx)
		}()
		return closed
	}
	requireReleased := func(t *testing.T, f *exhaustionFixture) {
		t.Helper()
		f.cache.egraphMu.RLock()
		type ownership struct{ slots, holds int64 }
		owners := make([]ownership, 0, len(f.cache.offerOwners))
		for _, owner := range f.cache.offerOwners {
			owners = append(owners, ownership{owner.slots, owner.holds})
		}
		gate := f.receiver.cacheSharedResult().partGateCell().loadOrCreate()
		gate.mu.Lock()
		writerCount := len(gate.writers)
		gate.mu.Unlock()
		f.cache.egraphMu.RUnlock()
		for _, owner := range owners {
			require.Equal(t, owner.slots, owner.holds, "no acquisition hold remains")
		}
		require.Zero(t, writerCount, "no permit remains")
	}
	t.Run("delivered renewal", func(t *testing.T) {
		f := newExhaustionFixture(t, chain)
		bridge := attachTestBridge(t, f.cache.PartContentSource())
		f.attach(t, f.receiver, exhaustionOffer(chain, "key", false))
		demanded := make(chan error, 1)
		go func() { demanded <- f.run() }()
		waitQueued(t, bridge, 1)
		request := takeNow(t, bridge)
		closed := closeAsync(f.cache)
		within(t, request.Done)
		require.Error(t, within(t, demanded), "the pending demand ends")
		require.ErrorIs(t, f.demand.causes(), ErrRenewalUnavailable)
		require.NoError(t, within(t, closed))
		live, queued := liveExchanges(bridge)
		require.Zero(t, live)
		require.Zero(t, queued)
		require.Zero(t, f.transport.total())
		requireReleased(t, f)
	})
	t.Run("active reader", func(t *testing.T) {
		f := newExhaustionFixture(t, chain)
		f.transport.opened = make(chan struct{}, 4)
		f.transport.fault("https://fixed.invalid/drain/0", contentTestFault{stallAfter: 0})
		f.attach(t, f.receiver, exhaustionOffer(chain, "key", true))
		demandCtx, cancelDemand := context.WithCancel(f.ctx)
		defer cancelDemand()
		f.ctx = demandCtx
		demanded := make(chan error, 1)
		go func() { demanded <- f.run() }()
		within(t, f.transport.opened)
		closing := make(chan struct{})
		f.cache.testAfterCacheClosing = func() { close(closing) }
		closed := closeAsync(f.cache)
		within(t, closing)
		select {
		case err := <-closed:
			t.Fatalf("close finished while a reader was active: %v", err)
		default:
		}
		cancelDemand()
		require.ErrorIs(t, within(t, demanded), context.Canceled)
		require.NoError(t, within(t, closed))
		require.Zero(t, f.transport.open.Load(), "the reader's response was closed")
		requireReleased(t, f)
	})
}
