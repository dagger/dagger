package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"

	"github.com/stretchr/testify/require"
)

func (transferTestCodec) DescribeParts(v PersistedPayloadVisit) ([]PartProbe, error) {
	var p transferTestValue
	if err := json.Unmarshal(v.Payload, &p); err != nil {
		return nil, err
	}
	// A value with parts describes each as core's codecs do: complete when
	// completed, absent or metadata.
	if outputs, ok := transferTestParts(v); ok {
		probes := make([]PartProbe, 0, len(outputs))
		for _, out := range outputs {
			probes = append(probes, PartProbe{Descriptor: PartDescriptor{Address: out.Address, Absent: out.State == "absent"}, LocalComplete: out.State == "completed" || out.State == "absent" || out.State == "metadata"})
		}
		return probes, nil
	}
	snapshot := ""
	for _, link := range v.SnapshotLinks {
		if link.Role == "snapshot" {
			snapshot = link.RefKey
		}
	}
	return []PartProbe{{Descriptor: PartDescriptor{SnapshotID: snapshot, Address: PersistedPartAddress{OutputPath: v.Path, Part: "snapshot"}, Absent: p.Text == "ready", DependencyIDs: p.PartDeps}, LocalComplete: p.Text == "ready" || snapshot != "", HasLazyOperation: p.Text != "ready"}}, nil
}
func (transferTestCodec) PreparePartRecord(receiver, source PersistedRecord, descriptor PartDescriptor, _ PersistedPartAddress) (PersistedRecord, error) {
	if descriptor.SnapshotID != "" {
		receiver.Envelope.ObjectJSON = json.RawMessage(`{"text":"snapshot"}`)
		receiver.SnapshotLinks = []PersistedSnapshotRefLink{{Role: "snapshot", RefKey: descriptor.SnapshotID}}
		return receiver, nil
	}
	receiver.Envelope.ObjectJSON = append([]byte(nil), source.Envelope.ObjectJSON...)
	return receiver, nil
}
func partTestEquivalent(t *testing.T, c *Cache, receiver, donor AnyResult) {
	t.Helper()
	dig, err := receiver.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	c.egraphMu.Lock()
	c.postForTest(donor.cacheSharedResult().id, dig.String())
	c.egraphMu.Unlock()
}
func TestPartSourceSelection(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	donor := persistedListTestResult(t, ctx, c, srv, "donor", &transferTestValue{Text: "ready"})
	partTestEquivalent(t, c, receiver, donor)
	leaf := persistedListTestResult(t, ctx, c, srv, "leaf", String("owned"))
	transferTestOffer(t, c, ctx, receiver, leaf)
	before := receiver.cacheSharedResult().incomingOwnershipCount.Load()
	source, err := c.AcquireEquivalentPartSource(ctx, receiver, PersistedPartAddress{Part: "snapshot"})
	require.NoError(t, err)
	require.NotNil(t, source)
	require.Equal(t, PartReady, source.Readiness())
	require.Same(t, donor.cacheSharedResult(), source.source)
	require.NoError(t, source.Release(ctx))
	require.NoError(t, source.Release(ctx))
	require.Equal(t, before, receiver.cacheSharedResult().incomingOwnershipCount.Load())
	source, err = c.AcquireEquivalentPartSource(ctx, donor, PersistedPartAddress{Part: "snapshot"})
	require.NoError(t, err)
	require.Same(t, donor.cacheSharedResult(), source.source)
	require.NoError(t, source.Release(ctx))
}
func TestPartOfferSessionAdmission(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	leaf := persistedListTestResult(t, ctx, c, srv, "leaf", String("socket"))
	c.egraphMu.Lock()
	leaf.cacheSharedResult().sessionResourceHandle = "socket"
	_, err := c.recomputeRequiredSessionResourcesLocked(leaf.cacheSharedResult())
	c.egraphMu.Unlock()
	require.NoError(t, err)
	transferTestOffer(t, c, ctx, receiver, leaf)
	source, err := c.AcquireEquivalentPartSource(ctx, receiver, PersistedPartAddress{Part: "snapshot"})
	require.NoError(t, err)
	require.Nil(t, source)
	session, err := partSession(ctx)
	require.NoError(t, err)
	require.NoError(t, c.BindSessionResource(ctx, session, "client", "socket", new(int)))
	source, err = c.AcquireEquivalentPartSource(ctx, receiver, PersistedPartAddress{Part: "snapshot"})
	require.NoError(t, err)
	require.NotNil(t, source)
	require.Equal(t, PartDownloadable, source.Readiness())
	require.Nil(t, source.source)
	c.egraphMu.RLock()
	requirementsNil := receiver.cacheSharedResult().requiredSessionResources == nil
	c.egraphMu.RUnlock()
	require.True(t, requirementsNil)
	require.NoError(t, source.Release(ctx))
}
func TestReadyPartReceipt(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	donor := persistedListTestResult(t, ctx, c, srv, "donor", &transferTestValue{Text: "ready"})
	partTestEquivalent(t, c, receiver, donor)
	record, err := c.CapturePersistedRecord(ctx, receiver)
	require.NoError(t, err)
	row := receiver.cacheSharedResult()
	row.payloadMu.Lock()
	row.self = nil
	row.hasValue = false
	row.persistedEnvelope = &record.Envelope
	row.payloadRevision++
	row.payloadMu.Unlock()
	address := PersistedPartAddress{Part: "snapshot"}
	barrier := make(chan struct{})
	receipts := make(chan *ReadyPartReceipt, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.RunLazyTask(ctx, receiver, "obtain:snapshot", LazyTaskSpec{OwnerSyncReady: barrier, Body: func(ctx context.Context) error {
			source, err := c.AcquireEquivalentPartSource(ctx, receiver, address)
			if err != nil {
				return err
			}
			permit, _, err := c.TryAcquire(ctx, receiver, address, PartTaskFromContext(ctx))
			if err != nil {
				return err
			}
			p, err := c.PrepareReadyPart(ctx, receiver, source, permit)
			if err != nil {
				return err
			}
			receipt, outcome, err := c.CommitReadyPart(ctx, p)
			if outcome != PartInstalled {
				return errors.New("publication refused")
			}
			receipts <- receipt
			return err
		}})
	}()
	var receipt *ReadyPartReceipt
	select {
	case receipt = <-receipts:
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("missing receipt")
	}
	require.False(t, receipt.task.settled.Load())
	require.NoError(t, c.FinishReadyPart(ctx, receipt))
	require.NoError(t, <-done)
	require.NoError(t, receipt.release(ctx))
	require.True(t, receipt.task.settled.Load())
	require.Contains(t, string(row.loadPayloadState().persistedEnvelope.ObjectJSON), "ready")
}

func TestPartSettlementRetiresReplacement(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	first := persistedListTestResult(t, ctx, c, srv, "first", String("one"))
	second := persistedListTestResult(t, ctx, c, srv, "second", String("two"))
	transferTestOffer(t, c, ctx, receiver, first)
	address := PersistedPartAddress{Part: "snapshot"}
	row := receiver.cacheSharedResult()
	gate := row.partGateCell().loadOrCreate()
	task := &PartTaskToken{row: row, generation: 1}
	key, _ := partAddressKey(address)
	c.egraphMu.Lock()
	gate.mu.Lock()
	gate.outputs.set(key, partOutputState{phase: PartOutputInstalled, task: task, installation: 9})
	record := PersistedPartOffer{Address: address, Value: SnapshotValue{Kind: "directory"}, Owner: PersistedOfferOwner{DependencyIDs: []uint64{uint64(second.cacheSharedResult().id)}}}
	owner, err := c.newOfferOwnerLocked(ctx, record.Owner)
	var queue []*sharedResult
	if err == nil {
		queue, err = c.testReplacePartOfferLocked(ctx, row, address, &partOffer{layeredOffer: c.storedLayers.hold(record), owner: owner})
	}
	gate.mu.Unlock()
	var callbacks []OnReleaseFunc
	if err == nil {
		callbacks, err = c.collectUnownedResultsLocked(ctx, queue)
	}
	c.egraphMu.Unlock()
	require.NoError(t, err)
	require.NoError(t, runOnReleaseFuncs(ctx, callbacks))
	require.NoError(t, c.settlePart(ctx, row, address, task, 9))
	require.NoError(t, c.settlePart(ctx, row, address, task, 9))
	c.egraphMu.RLock()
	offerCount, ownerCount := len(row.testPartOffers()), len(c.offerOwners)
	c.egraphMu.RUnlock()
	require.Zero(t, offerCount)
	require.Zero(t, ownerCount)
	gate.mu.Lock()
	phase := gate.outputs.get(key).phase
	gate.mu.Unlock()
	require.Equal(t, PartComplete, phase)
}

func TestPartDecisionFinalSource(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	address := PersistedPartAddress{Part: "snapshot"}
	require.NoError(t, c.RunLazyTask(ctx, receiver, "lazy:whole", LazyTaskSpec{Body: func(ctx context.Context) error {
		task := PartTaskFromContext(ctx)
		drain, outcome, err := c.PrepareOriginal(ctx, receiver, LazyOperationRoute{Group: LazyGroupAddress{Group: LazyGroupWhole}, WriteSet: []PersistedPartAddress{address}}, task)
		require.NoError(t, err)
		require.Equal(t, GateGranted, outcome)
		require.NoError(t, drain.Wait(ctx))
		scan, err := c.CheckPartSources(ctx, receiver, address, drain, &PartDemandState{})
		require.NoError(t, err)
		require.NotNil(t, scan.NoSource)
		donor := persistedListTestResult(t, ctx, c, srv, "late", &transferTestValue{Text: "ready"})
		partTestEquivalent(t, c, receiver, donor)
		_, outcome, err = c.BeginOriginal(ctx, scan.NoSource)
		require.NoError(t, err)
		require.Equal(t, GateReselect, outcome)
		scan, err = c.CheckPartSources(ctx, receiver, address, drain, &PartDemandState{})
		require.NoError(t, err)
		require.NotNil(t, scan.Source)
		require.Equal(t, PartReady, scan.Source.Readiness())
		require.NoError(t, scan.Source.Release(ctx))
		return nil
	}}))
}

type partAvailabilityHook struct {
	once sync.Once
	fn   func()
}

func (h *partAvailabilityHook) Available(PersistedPartOffer, time.Time) bool {
	h.once.Do(h.fn)
	return true
}
func (*partAvailabilityHook) Provider(context.Context, PersistedPartOffer, *PartDemandState) content.InfoReaderProvider {
	panic("probe must not open provider")
}

func TestPartSourceScanFailureReleasesWinner(t *testing.T) {
	for _, mode := range []string{"ready", "chain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, srv := transferTestCache(t)
			receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
			text := "pending"
			if mode == "ready" {
				text = "ready"
			}
			winner := persistedListTestResult(t, ctx, c, srv, "winner", &transferTestValue{Text: text})
			failure := errors.New("unselected candidate final release")
			releases := 0
			loser := persistedListTestResult(t, ctx, c, srv, "loser", &transferTestValue{Text: "pending", release: func(context.Context) error { releases++; return failure }})
			partTestEquivalent(t, c, receiver, winner)
			partTestEquivalent(t, c, receiver, loser)
			address := PersistedPartAddress{Part: "snapshot"}
			var winnerOwner *offerOwner
			c.egraphMu.Lock()
			var setupErr error
			for _, row := range []*sharedResult{winner.cacheSharedResult(), loser.cacheSharedResult()} {
				owner, err := c.newOfferOwnerLocked(ctx, PersistedOfferOwner{})
				if err == nil {
					err = c.testAttachPartOfferLocked(row, address, &partOffer{layeredOffer: layeredOffer{held: PersistedPartOffer{Address: address, Value: SnapshotValue{Kind: "directory"}}}, owner: owner})
				}
				if err != nil {
					setupErr = err
					break
				}
				if row == winner.cacheSharedResult() {
					winnerOwner = owner
				}
			}
			c.egraphMu.Unlock()
			require.NoError(t, setupErr)
			c.SetPartContentSource(&partAvailabilityHook{fn: func() {
				require.NoError(t, c.ReleaseSession(ctx, "test-session"))
				_, _, err := c.removePersistedEdge(ctx, loser.cacheSharedResult().id)
				require.NoError(t, err, "the scan still holds the loser")
			}})
			source, _, err := c.scanPartSources(ctx, receiver, address, nil)
			require.ErrorIs(t, err, failure)
			require.Nil(t, source, "no winning ownership escapes an error")
			require.Equal(t, 1, releases)
			c.egraphMu.RLock()
			loserCollected := c.resultsByID[loser.cacheSharedResult().id] == nil
			slots, holds := winnerOwner.slots, winnerOwner.holds
			owners := winner.cacheSharedResult().incomingOwnershipCount.Load()
			c.egraphMu.RUnlock()
			require.True(t, loserCollected)
			require.Equal(t, slots, holds)
			// Only the durable edge remains; both probe and selected Ready holds ended.
			require.EqualValues(t, 1, owners)
		})
	}
}

func TestPartNativeCompletionRetiresOffer(t *testing.T) {
	ctx, c := newPartsTestCache(t, nil)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	obj := &cacheTestPartsObject{resolveFn: partsTestDirectResolve}
	var receiver ObjectResult[*cacheTestPartsObject]
	bodies := 0
	address := PersistedPartAddress{Part: partsTestPartFS}
	obj.groupEval = map[LazyGroupKey]LazyEvalFunc{partsTestGroupOut: func(ctx context.Context) error {
		return c.partHostFor(receiver.cacheSharedResult()).RunNative(ctx, partsTestGroupOut, []PartKey{partsTestPartFS}, func(ctx context.Context) error {
			bodies++
			// Offer arrival after native admission cannot change its running route.
			c.egraphMu.Lock()
			defer c.egraphMu.Unlock()
			owner, err := c.newOfferOwnerLocked(ctx, PersistedOfferOwner{})
			if err != nil {
				return err
			}
			return c.testAttachPartOfferLocked(receiver.cacheSharedResult(), address, &partOffer{layeredOffer: layeredOffer{held: PersistedPartOffer{Address: address, Value: SnapshotValue{Kind: "directory"}}}, owner: owner})
		})
	}}
	receiver = newPartsTestResult(t, c, ctx, obj)
	require.NoError(t, c.EvaluateParts(ctx, receiver, partsTestPartFS))
	require.NoError(t, c.EvaluateParts(ctx, receiver, partsTestPartFS))
	require.Equal(t, 1, bodies)
	row := receiver.cacheSharedResult()
	c.egraphMu.RLock()
	offerCount, ownerCount := len(row.testPartOffers()), len(c.offerOwners)
	c.egraphMu.RUnlock()
	require.Zero(t, offerCount)
	require.Zero(t, ownerCount)
	gate := row.partGateCell().loadOrCreate()
	gate.mu.Lock()
	key, _ := partAddressKey(address)
	phase := gate.outputs.get(key).phase
	gate.mu.Unlock()
	require.Equal(t, PartComplete, phase)
}

// A candidate whose probe is not ready has no record in this scan, so it must
// not be selected, not even by its offer. Two parts of one imported row are
// demanded concurrently by default, and one part's publication is exactly what
// makes the other's probe of the receiver not ready. Selecting the receiver's
// own offer then handed the chain installation an empty record, which failed
// the demand with "snapshot path does not name a declared inline envelope" or
// "part scope is not a codec envelope" instead of retrying.
func TestPartSourceScanSkipsUnreadyCandidate(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	value := &transferTestValue{Text: "pending"}
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", value)
	leaf := persistedListTestResult(t, ctx, c, srv, "leaf", String("owned"))
	transferTestOffer(t, c, ctx, receiver, leaf)
	address := PersistedPartAddress{Part: "snapshot"}

	source, err := c.AcquireEquivalentPartSource(ctx, receiver, address)
	require.NoError(t, err)
	require.Equal(t, PartDownloadable, source.Readiness())
	require.NotZero(t, source.record.ResultID, "a selected source carries its row's record")
	require.NoError(t, source.Release(ctx))

	// The receiver's typed output is published during the scan's capture, as
	// a sibling part's Commit does. Every read moves it again.
	value.revisionHook = func() { value.rev.Add(1) }
	source, err = c.AcquireEquivalentPartSource(ctx, receiver, address)
	require.Nil(t, source, "an unready row's offer is not selected")
	require.True(t, partCanReselect(err), "the receiver's own probe is retried: %v", err)

	// Or its persistence guard is held, and the capture itself fails.
	value.revisionHook = nil
	value.unready.Store(true)
	source, err = c.AcquireEquivalentPartSource(ctx, receiver, address)
	require.Nil(t, source, "an unready row's offer is not selected")
	require.True(t, partCanReselect(err), "the receiver's own probe is retried: %v", err)

	value.unready.Store(false)
	source, err = c.AcquireEquivalentPartSource(ctx, receiver, address)
	require.NoError(t, err)
	require.NotZero(t, source.record.ResultID)
	require.NoError(t, source.Release(ctx))
}

// An unready row that is not the receiver is skipped without a retry: it can
// stay busy for as long as its own evaluation runs, and the demand has other
// routes.
func TestPartSourceScanSkipsUnreadyDonor(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	busy := &transferTestValue{Text: "pending too"}
	donor := persistedListTestResult(t, ctx, c, srv, "donor", busy)
	leaf := persistedListTestResult(t, ctx, c, srv, "leaf", String("owned"))
	transferTestOffer(t, c, ctx, donor, leaf)
	partTestEquivalent(t, c, receiver, donor)
	busy.unready.Store(true)
	source, err := c.AcquireEquivalentPartSource(ctx, receiver, PersistedPartAddress{Part: "snapshot"})
	require.NoError(t, err)
	require.Nil(t, source)
}
