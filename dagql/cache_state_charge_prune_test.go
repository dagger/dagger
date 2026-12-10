package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"gotest.tools/v3/assert"
)

// coldRows returns the registered rows of ids.
func coldRows(c *Cache, ids []sharedResultID) []*sharedResult {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	rows := make([]*sharedResult, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, c.resultsByID[id])
	}
	return rows
}

// firstMissingStructure is the first of the charged structures that res lacks.
func firstMissingStructure(t *testing.T, res *sharedResult) stateStructure {
	t.Helper()
	for s := range stateStructureCount {
		if res.stateCode()&(1<<s) == 0 {
			return s
		}
	}
	t.Fatal("the row has every structure")
	return 0
}

// addMissingStructure gives res the first of its charged structures that it
// lacks, as the code that makes them does outside the graph lock, and returns
// the weight of what it made.
func addMissingStructure(t *testing.T, res *sharedResult) int64 {
	t.Helper()
	s := firstMissingStructure(t, res)
	withStructures(res, s)
	return stateStructureBytes[s]
}

// settleState charges every row for the structures it has, as the snapshot of
// a metadata prune does.
func settleState(c *Cache) pruneSnapshot {
	return c.snapshotPruneState(pruneSnapshotMetadata, 0)
}

// A metadata snapshot charges every registered row for the structures it has as
// it visits the row, the rows it cannot remove too, credits each row with that
// charge, and records the sums of the pass. The estimate then reads what the
// snapshot charged, and a structure made after the pass is charged by the next.
func TestMetadataSnapshotChargesEveryRowAndCreditsItsCharge(t *testing.T) {
	t.Parallel()

	c, coldIDs := removableOnlyFixture(t, 3)
	rows := coldRows(c, coldIDs)
	settleState(c)
	settled := c.MetadataEstimate()

	// Rows make structures after they joined: the estimate holds none of them
	// until a snapshot reaches them.
	var made int64
	made += addMissingStructure(t, rows[0])
	made += addMissingStructure(t, rows[1])
	made += addMissingStructure(t, rows[1])
	assert.Equal(t, settled.StateBytes, c.MetadataEstimate().StateBytes)

	direct := int64(7)
	snapshot := c.snapshotPruneState(pruneSnapshotMetadata, direct)
	estimate := c.MetadataEstimate()
	assert.Equal(t, settled.StateBytes+made, estimate.StateBytes)
	assert.Equal(t, estimate.StateBytes, snapshot.stateBytes)
	assert.Assert(t, estimate.StateRefreshedUnixNano >= settled.StateRefreshedUnixNano)
	var byStructure int64
	for _, bytes := range estimate.StateByStructure {
		byStructure += bytes
	}
	assert.Equal(t, estimate.StateBytes, byStructure, "the pass visited every row and nothing joined or left since")
	requireLedgerMatchesCharges(t, c)

	// Every row that the pass can remove is credited its charge, and every row is
	// charged for what it has, the ones it cannot remove too.
	c.egraphMu.RLock()
	for id, res := range snapshot.results {
		row := c.resultsByID[id]
		assert.Equal(t, direct+row.charged.bytes()+row.payloadBytes.Load()+row.paidFrameBytes(), res.directResultBytes, "result %d", id)
	}
	for _, row := range c.resultsByID {
		assert.Equal(t, row.stateCode(), row.charged)
	}
	c.egraphMu.RUnlock()

	// What a row makes after the pass is in the next one, in the total and in the
	// credit.
	added := addMissingStructure(t, rows[2])
	assert.Equal(t, estimate.StateBytes, c.MetadataEstimate().StateBytes)
	again := c.snapshotPruneState(pruneSnapshotMetadata, direct)
	assert.Equal(t, estimate.StateBytes+added, again.stateBytes)
	assert.Equal(t, snapshot.results[coldIDs[2]].directResultBytes+added, again.results[coldIDs[2]].directResultBytes)
	assert.Equal(t, again.stateBytes, c.MetadataEstimate().StateBytes)
	requireLedgerMatchesCharges(t, c)
}

// A snapshot that stops after it changed a row's charge keeps the total equal to
// the charges, and publishes nothing of the pass: a pass that did not visit
// every row did not find the sums by structure, and a pass that visited every
// row and failed at its end did not either. The next snapshot starts from the
// charges that were made.
func TestMetadataSnapshotThatStopsPublishesNothingAndKeepsTheTotalRight(t *testing.T) {
	t.Parallel()

	for _, stop := range []string{"after the first row it changed", "at the end, after every row"} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			c, coldIDs := removableOnlyFixture(t, 3)
			rows := coldRows(c, coldIDs)
			for _, row := range rows {
				withStructures(row, stateSnapshots, stateLazy)
			}
			settleState(c)
			before := c.MetadataEstimate()
			oldCharge := map[*sharedResult]stateCode{}
			for _, row := range rows {
				oldCharge[row] = row.charged
				row.lazy.Store(nil)
				withStructures(row, stateCompleteParts)
				assert.Assert(t, row.stateCode() != row.charged, "the row has made and dropped structures since it was charged")
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			total := len(c.resultsByID)
			var stoppedAt *sharedResult
			c.snapshotChargeStep = func(res *sharedResult, visited int) error {
				if stop == "after the first row it changed" {
					if _, changed := oldCharge[res]; changed && stoppedAt == nil {
						stoppedAt = res
						return errors.New("stopped")
					}
				} else if visited == total {
					cancel()
				}
				return nil
			}
			_, err := c.snapshotPruneStateCancelable(nil, pruneSnapshotMetadata, 0, newPruneCancellationChecker(ctx))
			assert.Assert(t, err != nil)
			c.snapshotChargeStep = nil
			requireLedgerMatchesCharges(t, c)
			stopped := c.MetadataEstimate()
			assert.Equal(t, before.StateRefreshedUnixNano, stopped.StateRefreshedUnixNano, "the stopped pass published no time")
			assert.Equal(t, before.StateByStructure, stopped.StateByStructure, "and no sums")
			if stop == "after the first row it changed" {
				assert.Assert(t, stoppedAt != nil)
				assert.Equal(t, before.StateBytes+stoppedAt.charged.bytes()-oldCharge[stoppedAt].bytes(), stopped.StateBytes,
					"the row it charged is in the total, and none that it did not reach")
			} else {
				var held int64
				c.egraphMu.RLock()
				for _, row := range c.resultsByID {
					held += row.stateCode().bytes()
				}
				c.egraphMu.RUnlock()
				assert.Equal(t, held, stopped.StateBytes, "every row was charged")
			}

			// The next snapshot starts from the charges that were made.
			after := settleState(c)
			final := c.MetadataEstimate()
			assert.Equal(t, final.StateBytes, after.stateBytes)
			assert.Assert(t, final.StateRefreshedUnixNano > before.StateRefreshedUnixNano)
			requireLedgerMatchesCharges(t, c)
		})
	}
}

// Two metadata snapshots that overlap do not charge at once: the second waits
// for the first to finish, and then reads what the first charged, because the
// first holds the lock that serializes them while it is parked. Without that,
// the sums of the two would differ from the charges each one credited.
func TestOverlappingMetadataSnapshotsChargeOneAtATime(t *testing.T) {
	t.Parallel()

	c, coldIDs := removableOnlyFixture(t, 3)
	for _, row := range coldRows(c, coldIDs) {
		withStructures(row, stateSnapshots)
	}
	var (
		visits   atomic.Int64
		parked   = make(chan struct{})
		release  = make(chan struct{})
		parkOnce sync.Once
	)
	c.snapshotChargeStep = func(*sharedResult, int) error {
		visits.Add(1)
		parkOnce.Do(func() {
			close(parked)
			<-release
		})
		return nil
	}
	var wg sync.WaitGroup
	var first, second pruneSnapshot
	wg.Add(1)
	go func() {
		defer wg.Done()
		first = c.snapshotPruneState(pruneSnapshotMetadata, 0)
	}()
	<-parked
	// The first snapshot has charged one row and holds the graph for reading: the
	// lock that serializes the snapshots that charge is held, so a second one
	// cannot charge now. Release and join before any assertion, so that a failure
	// does not leave a goroutine holding the graph.
	free := c.chargeSnapMu.TryLock()
	if free {
		c.chargeSnapMu.Unlock()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		second = c.snapshotPruneState(pruneSnapshotMetadata, 0)
	}()
	close(release)
	wg.Wait()
	assert.Assert(t, !free, "a snapshot that charges holds the lock that serializes them")
	assert.Equal(t, first.stateBytes, second.stateBytes)
	assert.Equal(t, int64(2*len(c.resultsByID)), visits.Load())
	requireLedgerMatchesCharges(t, c)
}

// The publication of the usage measurements visits every row under the graph's
// write lock, and charges each one for the structures it has, and records the
// pass.
func TestUsagePublicationChargesEveryRow(t *testing.T) {
	t.Parallel()

	c, coldIDs := removableOnlyFixture(t, 2)
	row := coldRows(c, coldIDs)[0]
	settleState(c)
	settled := c.MetadataEstimate()
	oldCharge := row.charged
	withStructures(row, stateSnapshots, stateLazy, stateCompleteParts)
	assert.Equal(t, settled.StateBytes, c.MetadataEstimate().StateBytes, "reading the estimate charges nothing")

	_, err := c.snapshotPruneStateCancelable(nil, pruneSnapshotDisk, 0, nil)
	assert.NilError(t, err)
	estimate := c.MetadataEstimate()
	assert.Equal(t, row.stateCode(), row.charged)
	assert.Equal(t, settled.StateBytes+row.charged.bytes()-oldCharge.bytes(), estimate.StateBytes)
	assert.Assert(t, estimate.StateRefreshedUnixNano > settled.StateRefreshedUnixNano)
	var byStructure int64
	for _, bytes := range estimate.StateByStructure {
		byStructure += bytes
	}
	assert.Equal(t, estimate.StateBytes, byStructure)
	requireLedgerMatchesCharges(t, c)
}

// An explicit pass does not stop at the recorded total while the structures that
// rows made after they joined could put the estimate over its maximum: a cold
// root that has made a structure since the last pass is removed by the first
// call that asks, with a maximum between the recorded estimate and the one the
// rows hold.
func TestExplicitMetadataPruneRemovesARootWhoseStateTheRecordedTotalMisses(t *testing.T) {
	t.Parallel()

	const coldRoots = 3
	c, coldIDs := removableOnlyFixture(t, coldRoots)
	settleState(c)
	recorded := c.MetadataEstimate()
	row := coldRows(c, coldIDs)[0]
	addMissingStructure(t, row)
	assert.Equal(t, recorded.EstimatedBytes, c.MetadataEstimate().EstimatedBytes, "no pass has charged the structure")

	// The recorded estimate is at the maximum and the rows' is over it.
	report, err := c.PruneMetadataEstimate(t.Context(), recorded.EstimatedBytes, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, recorded.EstimatedBytes, report.Before.EstimatedBytes, "the report keeps the reading that opened the pass")
	assert.Assert(t, report.RemovedPersistedRootCount > 0, "%+v", report)
	assert.Assert(t, retainedResultCount(c, coldIDs) < coldRoots)
	requireLedgerMatchesCharges(t, c)
}

// The early return holds only when no number of structures the rows could hold
// puts the estimate over the maximum: at the bound it returns without a
// snapshot, and one byte under it runs the snapshot.
func TestExplicitMetadataPruneSkipsItsSnapshotOnlyUnderTheUpperBound(t *testing.T) {
	t.Parallel()

	for _, atBound := range []bool{true, false} {
		name := "a maximum at the bound"
		if !atBound {
			name = "a maximum one byte under the bound"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := removableOnlyFixture(t, 3)
			settleState(c)
			recorded := c.MetadataEstimate()
			c.egraphMu.RLock()
			bound := recorded.EstimatedBytes - recorded.StateBytes + c.stateUpperBoundLocked()
			c.egraphMu.RUnlock()
			assert.Assert(t, bound > recorded.EstimatedBytes)

			var snapshots atomic.Int64
			c.pruneBeforeSnapshot = func() { snapshots.Add(1) }
			maximum := bound
			if !atBound {
				maximum--
			}
			report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1)
			assert.NilError(t, err)
			if atBound {
				assert.Assert(t, !report.Triggered)
				assert.Equal(t, int64(0), snapshots.Load())
			} else {
				assert.Assert(t, report.Triggered)
				assert.Equal(t, int64(1), snapshots.Load())
				// The snapshot found the estimate to be what was recorded, which is
				// under the maximum: nothing is owed.
				assert.Equal(t, 0, report.RemovedPersistedRootCount)
			}
		})
	}
}

// A removable-only pass decides from the charges its snapshot made, and its
// credit for a row and its removable total hold the same ones. A structure that
// a row makes after the first reading is in both, and changes what the pass
// removes at the boundary.
func TestRemovableOnlyPruneDecidesFromTheChargesItsSnapshotMade(t *testing.T) {
	t.Parallel()

	const coldRoots = 4
	c, coldIDs := removableOnlyFixture(t, coldRoots)
	settleState(c)
	probe, err := c.PruneMetadataEstimate(t.Context(), c.MetadataEstimate().EstimatedBytes-1, 1, WithRemovableOnly())
	assert.NilError(t, err)
	removable := probe.RemovableBytes
	assert.Assert(t, removable > 0)
	assert.Equal(t, 0, probe.RemovedPersistedRootCount)
	row := coldRows(c, coldIDs)[0]

	var added int64
	c.pruneBeforeSnapshot = func() { added = addMissingStructure(t, row) }
	// The ceiling is the removable bytes without the structure the row makes
	// between the readings. The estimate, with what the session holds, is over it.
	report, err := c.PruneMetadataEstimate(t.Context(), removable, removable/2, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Assert(t, added > 0)
	assert.Equal(t, removable+added, report.RemovableBytes)
	assert.Assert(t, report.PlannedRootCount > 0)
	assert.Equal(t, report.PlannedRootCount, report.RemovedPersistedRootCount)
	assert.Assert(t, retainedResultCount(c, coldIDs) < coldRoots)
	requireLedgerMatchesCharges(t, c)
}

// A pass that plans from the estimate (not a removable-only one) plans from its
// total with the state term as the snapshot charged it. Charges that fall between
// its first reading and its snapshot, across the maximum, leave nothing to
// remove, where the first reading's total would have removed roots.
func TestManualPrunePlansFromTheStateTermOfItsSnapshot(t *testing.T) {
	t.Parallel()

	for _, falls := range []bool{false, true} {
		name := "the charges stay"
		if falls {
			name = "the charges fall across the maximum"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const coldRoots = 4
			c, coldIDs := removableOnlyFixture(t, coldRoots)
			rows := coldRows(c, coldIDs)
			for _, row := range rows {
				withStructures(row, stateSnapshots, stateLazy, stateCompleteParts)
			}
			settleState(c)
			before := c.MetadataEstimate()
			// Just under the estimate: the first reading opens the gate.
			maximum := before.EstimatedBytes - 1
			if falls {
				c.pruneBeforeSnapshot = func() {
					for _, row := range rows {
						row.lazy.Store(nil)
					}
				}
			}
			report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1)
			assert.NilError(t, err)
			assert.Assert(t, report.Triggered, "the first reading was over the maximum")
			assert.Equal(t, before.StateBytes, report.Before.StateBytes)
			if falls {
				assert.Equal(t, 0, report.RemovedPersistedRootCount)
				assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
				// The report ends with the estimate as the pass found it last,
				// which the fall put under the maximum, and not with the reading
				// that triggered it.
				fell := coldRoots * stateStructureBytes[stateLazy]
				assert.Equal(t, before.StateBytes-fell, report.AfterPrune.StateBytes)
				assert.Equal(t, before.EstimatedBytes-fell, report.AfterPrune.EstimatedBytes)
				assert.Assert(t, report.AfterPrune.EstimatedBytes <= maximum)
				assert.Assert(t, report.Before.EstimatedBytes > maximum)
			} else {
				assert.Assert(t, report.RemovedPersistedRootCount > 0)
			}
		})
	}
}

// A pass that finds nothing to remove ends its report with the estimate as it
// is by then. The snapshot moves the state term to what the rows hold, and the
// engine blocks its monitor from the estimate that the report ends with.
func TestRemovableOnlyPruneThatRemovesNothingEndsWithTheEstimateItFindsNow(t *testing.T) {
	t.Parallel()

	const coldRoots = 4
	c, coldIDs := removableOnlyFixture(t, coldRoots)
	settleState(c)
	probe, err := c.PruneMetadataEstimate(t.Context(), c.MetadataEstimate().EstimatedBytes-1, 1, WithRemovableOnly())
	assert.NilError(t, err)
	removable := probe.RemovableBytes
	row := coldRows(c, coldIDs)[0]
	added := stateStructureBytes[firstMissingStructure(t, row)]
	c.pruneBeforeSnapshot = func() { addMissingStructure(t, row) }
	// The ceiling is the removable bytes with the structure that the snapshot
	// finds, so the pass has nothing to remove, while what the session holds keeps
	// the estimate over it.
	maximum := removable + added
	report, err := c.PruneMetadataEstimate(t.Context(), maximum, maximum/2, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, maximum, report.RemovableBytes)
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
	assert.Equal(t, report.Before.StateBytes+added, report.AfterPrune.StateBytes)
	assert.Equal(t, report.Before.EstimatedBytes+added, report.AfterPrune.EstimatedBytes)
	requireLedgerMatchesCharges(t, c)
}

// A removable-only pass is owed nothing when the estimate, with the state
// charges as the snapshot made them, is at its maximum, though the removable
// bytes sum to more than the estimate: each result's share of the graph is
// rounded up, so with every result removable the shares can add up to a few
// bytes over what the estimate counts. The report keeps the removable bytes it
// measured.
func TestRemovableOnlyPruneAtTheMaximumWithEveryRootColdRemovesNothing(t *testing.T) {
	t.Parallel()

	baseCtx := t.Context()
	// build makes a cache of roots released results, the first with extraDigests
	// more digests in the graph than the others, and returns the rounding of the
	// results' shares of the graph.
	build := func(roots, extraDigests int) (*Cache, []sharedResultID, CacheMetadataEstimate, int64) {
		c, err := NewCache(baseCtx, "", nil, nil)
		assert.NilError(t, err)
		var ids []sharedResultID
		for i := range roots {
			session := fmt.Sprintf("all-cold-%d-%d-%d", roots, extraDigests, i)
			ctx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: session, SessionID: session})
			var extras []call.ExtraDigest
			if i == 0 {
				for k := range extraDigests {
					extras = append(extras, call.ExtraDigest{Digest: testDigest(fmt.Sprintf("all-cold-extra-%d", k)), Label: call.ExtraDigestLabelContent})
				}
			}
			frame := cacheTestIntCall(session, extras...)
			res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(frame, 1), nil
			})
			assert.NilError(t, err)
			assert.NilError(t, c.ReleaseSession(ctx, session))
			ids = append(ids, res.cacheSharedResult().id)
		}
		settleState(c)
		estimate := c.MetadataEstimate()
		shared := cacheMetadataTermEstimatedBytes*int64(estimate.TermCount) +
			cacheMetadataClassSlotEstimatedBytes*int64(estimate.ClassSlotCount) +
			cacheMetadataDigestEstimatedBytes*int64(estimate.DigestCount) +
			cacheMetadataEdgeEstimatedBytes*int64(estimate.EdgeCount)
		rounding := int64(estimate.ResultCount)*metadataDirectResultBytes(estimate) - cacheMetadataResultEstimatedBytes*int64(estimate.ResultCount) - shared
		return c, ids, estimate, rounding
	}
	// The shares of the graph divide evenly for some numbers of results and
	// digests, whatever the weights are, so the fixture is the first of a few that
	// they do not divide evenly.
	var (
		c        *Cache
		ids      []sharedResultID
		estimate CacheMetadataEstimate
		rounding int64
		roots    int
	)
search:
	for _, n := range []int{3, 4, 5, 7} {
		for extraDigests := 1; extraDigests <= 3; extraDigests++ {
			roots = n
			c, ids, estimate, rounding = build(n, extraDigests)
			if rounding > 0 {
				break search
			}
		}
	}
	assert.Assert(t, rounding > 0, "no fixture's shares of the graph divide unevenly, so none reaches the boundary")

	report, err := c.PruneMetadataEstimate(t.Context(), estimate.EstimatedBytes, 1, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Equal(t, estimate.EstimatedBytes+rounding, report.RemovableBytes, "the removable bytes are the estimate and the rounding of the shares")
	assert.Equal(t, 0, report.PlannedRootCount)
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, roots, retainedResultCount(c, ids))
	assert.Equal(t, estimate.EstimatedBytes, report.AfterPrune.EstimatedBytes)
}
