package dagql

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/require"
)

// requireCollected fails unless what ref points to is freed once the test
// holds nothing of it.
func requireCollected[T any](t *testing.T, ref weak.Pointer[T], what string) {
	t.Helper()
	require.Eventually(t, func() bool {
		runtime.GC()
		return ref.Value() == nil
	}, 10*time.Second, 20*time.Millisecond, what)
}

// A row's gate keeps what its later readers need of a group that ran, and not the
// task that ran it: once the group's parts are settled the task is over, and its
// token, the channel it opens for the owner sync and the outputs it installed
// would otherwise stay as long as the row does.
func TestGateKeepsNoTokenOfAGroupThatRanAndSettled(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	var (
		runs  atomic.Int32
		token weak.Pointer[PartTaskToken]
	)
	res := newPartsReadTestValue(t, c, ctx, "group-ran-and-settled", func(ctx context.Context) error {
		runs.Add(1)
		token = weak.Make(PartTaskFromContext(ctx))
		return nil
	})
	require.NoError(t, c.EvaluateParts(ctx, res, partsTestPartFS))
	require.Equal(t, int32(1), runs.Load())
	requireCollected(t, token, "the gate keeps the token of a task that ended and settled its parts")

	// What the token was for is still there: the part is complete, a later
	// demand finds it so and runs nothing, and the row reports it settled.
	key, err := partAddressKey(PersistedPartAddress{Part: partsTestPartFS})
	require.NoError(t, err)
	require.Equal(t, []string{key}, res.cacheSharedResult().settledPartKeys())
	require.NoError(t, c.EvaluateParts(ctx, res, partsTestPartFS))
	require.Equal(t, int32(1), runs.Load(), "the settled part is evaluated again")
}

// A group that ran keeps its write set, which says that a part it declared and
// did not produce is not to be produced by anything that starts after it, and
// does not keep the ticket it drained the part's writers with.
func TestGateKeepsNoDrainTicketOfAGroupThatRan(t *testing.T) {
	t.Parallel()
	ctx, c, srv, _ := partTestCache(t)
	srv.InstallObject(NewClass(srv, ClassOpts[*partTestValue]{}))
	receiver := persistedListTestResult(t, ctx, c, srv, "drain-receiver", newPartTestValue("receiver", map[string]partTestState{"fs": {}}))
	partTestEncodedReceiver(t, ctx, c, receiver)
	address := PersistedPartAddress{Part: "fs"}

	var (
		drainRef weak.Pointer[DrainTicket]
		token    weak.Pointer[PartTaskToken]
	)
	require.NoError(t, c.RunLazyTask(ctx, receiver, "lazy:drain", LazyTaskSpec{Body: func(ctx context.Context) error {
		task := PartTaskFromContext(ctx)
		token = weak.Make(task)
		drain, outcome, err := c.PrepareOriginal(ctx, receiver, LazyOperationRoute{Group: LazyGroupAddress{Group: LazyGroupWhole}, WriteSet: []PersistedPartAddress{address}}, task)
		if err != nil {
			return err
		}
		if outcome != GateGranted {
			return fmt.Errorf("prepare original: outcome %d", outcome)
		}
		drainRef = weak.Make(drain)
		if err = drain.Wait(ctx); err != nil {
			return err
		}
		scan, err := c.CheckPartSources(ctx, receiver, address, drain, &PartDemandState{})
		if err != nil {
			return err
		}
		_, outcome, err = c.BeginOriginal(ctx, scan.NoSource)
		if err != nil {
			return err
		}
		if outcome != GateGranted {
			return fmt.Errorf("begin original: outcome %d", outcome)
		}
		// The body ends without installing the part it declared.
		return nil
	}}))

	gate := receiver.cacheSharedResult().writerGate()
	require.NotNil(t, gate)
	gate.mu.Lock()
	outcome := offerGateOutcomeLocked(gate, address)
	gate.mu.Unlock()
	require.Equal(t, OfferExecutionStarted, outcome, "a part that an evaluated group declared and did not produce is offered")

	requireCollected(t, drainRef, "the gate keeps the drain ticket of a group that ran")
	requireCollected(t, token, "the gate keeps the token of a task that ended")
}

// A group whose task returns while the group is still preparing never ran: a
// source that appeared during the decision supplied the part, and the group is
// open again. The gate keeps no token for it either, though the part that the
// source installed is there.
func TestGateKeepsNoTokenOfAGroupThatAFoundSourceSupplied(t *testing.T) {
	t.Parallel()
	ctx, c, srv := transferTestCache(t)
	receiver := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	donor := persistedListTestResult(t, ctx, c, srv, "donor", &transferTestValue{Text: "ready"})
	partTestEquivalent(t, c, receiver, donor)
	// The receiver is a row restored without its value, as a part is installed
	// into one.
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

	var token weak.Pointer[PartTaskToken]
	require.NoError(t, c.RunLazyTask(ctx, receiver, "lazy:whole", LazyTaskSpec{Body: func(ctx context.Context) error {
		task := PartTaskFromContext(ctx)
		token = weak.Make(task)
		drain, outcome, err := c.PrepareOriginal(ctx, receiver, LazyOperationRoute{Group: LazyGroupAddress{Group: LazyGroupWhole}, WriteSet: []PersistedPartAddress{address}}, task)
		if err != nil {
			return err
		}
		if outcome != GateGranted {
			return fmt.Errorf("prepare original: outcome %d", outcome)
		}
		if err = drain.Wait(ctx); err != nil {
			return err
		}
		scan, err := c.CheckPartSources(ctx, receiver, address, drain, &PartDemandState{})
		if err != nil {
			return err
		}
		if scan.Source == nil {
			return fmt.Errorf("no source was found")
		}
		permit, outcome, err := c.TryAcquireForDecision(ctx, receiver, address, drain, task)
		if err != nil {
			return errors.Join(err, scan.Source.Release(ctx))
		}
		if outcome != GateGranted {
			return errors.Join(fmt.Errorf("acquire for decision: outcome %d", outcome), scan.Source.Release(ctx))
		}
		// The body ends here, as runLazyOperationDecision does when the source
		// installs the part: the original never begins.
		return c.InstallReadyPart(ctx, receiver, scan.Source, permit)
	}}))

	key, err := partAddressKey(address)
	require.NoError(t, err)
	require.Equal(t, []string{key}, receiver.cacheSharedResult().settledPartKeys(), "the source's part is installed and settled")
	requireCollected(t, token, "the gate keeps the token of a group that a source supplied while it was preparing")
	runtime.KeepAlive(receiver)
}
