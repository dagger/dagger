package dagql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
)

type pruneCandidate struct {
	resultID      sharedResultID
	entry         CacheUsageEntry
	expiresAtUnix int64
}

type pruneUsageIdentityState struct {
	sizeBytes    int64
	aliveMembers int
	ownerID      sharedResultID
}

type pruneSnapshotResult struct {
	resultID          sharedResultID
	incomingCount     int64
	deps              []sharedResultID
	offers            []offerOwnerID
	directResultBytes int64
	// ownsSnapshots is that the entry has snapshot owner links, which the
	// engine's memory for snapshots is shared among (prorateExternalBytes).
	ownsSnapshots   bool
	usageIdentities []string
	// entry is the entry's usage, without its call label, which only the
	// entries a pass removes take (prunePlanLabels). frame is its call frame
	// as the snapshot read it, which the label and the log of a removed
	// entry read.
	entry                    CacheUsageEntry
	frame                    entryFrame
	hasPersistedEdge         bool
	persistedEdgeUnpruneable bool
	// imageHeld is that the engine's image ships the result: its merge at
	// start gave the result an image holding.
	imageHeld     bool
	expiresAtUnix int64
}

type pruneSnapshotOwner struct {
	holds int64
	slots int64
	deps  []sharedResultID
	bytes int64
}

type pruneSnapshot struct {
	owners          map[offerOwnerID]pruneSnapshotOwner
	results         map[sharedResultID]pruneSnapshotResult
	usageIdentities map[string]pruneUsageIdentityState
	usedBytes       int64
	// stateBytes is the sum of the state charges the snapshot made as it visited
	// the entries, which each entry's directResultBytes holds its own of. A
	// metadata snapshot's alone.
	stateBytes int64
	// usageBytes is what the entries' usage maps are charged as the snapshot
	// read it, under the same hold of the graph lock as the entries' credits, which
	// hold each its own maps' bytes. A pass plans from it and not from the first
	// reading's, because a publication of the usage measurements can change the
	// maps between the two holds of the lock.
	usageBytes int64
	// chainBytes is what the memo of snapshot chains takes, as the snapshot read it.
	// A usage pass keeps a memo outside the graph lock, so it can change between the
	// first reading and the snapshot, and the plan uses this one. No entry is
	// credited with it.
	chainBytes int64
}

type prunePlanEntry struct {
	candidate    pruneCandidate
	reclaimBytes int64
	// collected counts the results the simulation collected once this entry
	// was removed.
	collected int
}

// prunePlanLabels returns the call label of each entry the plan removes,
// as the usage report names it (cacheUsageDagqlCallLocked), read before the
// plan removes any of them: so a removed entry whose receiver the same pass
// removes is labelled with its receiver's type, as before. Only the entries
// a pass removes are labelled, since only they are reported and logged. A
// frame held compressed is decoded first, outside egraphMu.
func (c *Cache) prunePlanLabels(snapshot pruneSnapshot, plan []prunePlanEntry, checker *pruneCancellationChecker) (map[sharedResultID]string, error) {
	frames := make(map[sharedResultID]*ResultCall, len(plan))
	for _, planEntry := range plan {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, err
			}
		}
		snapRes, ok := snapshot.results[planEntry.candidate.resultID]
		if !ok {
			continue
		}
		if frame, err := snapRes.frame.decode(); err == nil && frame != nil {
			frames[planEntry.candidate.resultID] = frame
		}
	}
	labels := make(map[sharedResultID]string, len(frames))
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	for id, frame := range frames {
		// a label can decode its receiver's frame, so this loop checks too
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, err
			}
		}
		labels[id] = c.cacheUsageDagqlCallOfLocked(frame)
	}
	return labels, nil
}

type pruneSimulationState struct {
	remainingOwnerHolds       map[offerOwnerID]int64
	remainingIncomingCount    map[sharedResultID]int64
	aliveCountByUsageIdentity map[string]int
	sizeBytesByUsageIdentity  map[string]int64
	collected                 map[sharedResultID]struct{}
}

var errCacheUsageChanged = errors.New("cache usage population changed during sampling")

type pruneSnapshotMode uint8

const (
	pruneSnapshotDisk pruneSnapshotMode = iota
	pruneSnapshotMetadata
	pruneCancellationCheckInterval = 256
)

type pruneCancellationChecker struct {
	ctx  context.Context
	work uint64
}

func newPruneCancellationChecker(ctx context.Context) *pruneCancellationChecker {
	if ctx.Done() == nil {
		return nil
	}
	return &pruneCancellationChecker{ctx: ctx}
}

func (checker *pruneCancellationChecker) checkNow() error {
	if checker == nil {
		return nil
	}
	return checker.ctx.Err()
}

func (checker *pruneCancellationChecker) check() error {
	checker.work++
	if checker.work == 1 || checker.work%pruneCancellationCheckInterval == 0 {
		return checker.ctx.Err()
	}
	return nil
}

func metadataDirectResultBytes(estimate CacheMetadataEstimate) int64 {
	if estimate.ResultCount <= 0 {
		return 0
	}
	sharedGraphBytes := cacheMetadataTermEstimatedBytes*int64(estimate.TermCount) +
		cacheMetadataClassSlotEstimatedBytes*int64(estimate.ClassSlotCount) +
		cacheMetadataDigestEstimatedBytes*int64(estimate.DigestCount) +
		cacheMetadataEdgeEstimatedBytes*int64(estimate.EdgeCount)
	return cacheMetadataResultEstimatedBytes +
		(sharedGraphBytes+int64(estimate.ResultCount)-1)/int64(estimate.ResultCount)
}

// MetadataPruneOption adjusts one PruneMetadataEstimate.
type MetadataPruneOption func(*metadataPruneOptions)

type metadataPruneOptions struct {
	overshootAllowance int64
	removableOnly      bool
}

// WithOvershootAllowance gives a metadata prune the allowance that
// CachePrunePolicy.OvershootAllowance gives a prune: it passes over a root
// whose removal would free more than the bytes down to the target plus
// allowance, unless that leaves the estimate over its maximum.
func WithOvershootAllowance(allowance int64) MetadataPruneOption {
	return func(o *metadataPruneOptions) { o.overshootAllowance = allowance }
}

// WithRemovableOnly makes a metadata prune count only what it can remove. A
// result a session holds, and what it keeps alive, can't be removed, yet the
// estimate counts it: against the estimate, a prune would remove
// everything else for bytes it can't free. With this option the prune
// simulates removing every candidate, oldest first, and takes the bytes that
// frees as the removable bytes. It removes nothing unless they are over the
// maximum, and then plans the shortest run of candidates that brings them to
// the target. The overshoot allowance doesn't apply to such a plan.
func WithRemovableOnly() MetadataPruneOption {
	return func(o *metadataPruneOptions) { o.removableOnly = true }
}

// PruneMetadataEstimate removes cold persisted roots when the coarse DAGQL
// structural estimate exceeds maximumBytes. It deliberately skips physical
// usage measurement and returns only aggregate information.
func (c *Cache) PruneMetadataEstimate(ctx context.Context, maximumBytes, targetBytes int64, opts ...MetadataPruneOption) (report CacheMetadataPruneReport, rerr error) {
	var options metadataPruneOptions
	for _, opt := range opts {
		opt(&options)
	}
	started := time.Now()
	report.MaximumEstimatedBytes = maximumBytes
	report.TargetEstimatedBytes = targetBytes
	defer func() {
		if c != nil && c.changes != nil {
			// A pass releases the graph lock between its drops; what they
			// changed is handed back once it ends.
			c.lockGraphFor(ctx, workUpkeep)
			c.takeChangesLocked(&report.Change)
			c.egraphMu.Unlock()
		}
		report.Duration = time.Since(started)
		if report.Triggered && c != nil {
			c.traceMetadataPruneFinished(ctx, report, rerr)
			metadataPruneLog(ctx, report, rerr)
		}
	}()

	if c == nil {
		return report, fmt.Errorf("metadata prune: nil cache")
	}
	if maximumBytes <= 0 {
		return report, fmt.Errorf("metadata prune: maximum estimated bytes must be positive")
	}
	if targetBytes <= 0 || targetBytes >= maximumBytes {
		return report, fmt.Errorf("metadata prune: target estimated bytes must be positive and lower than maximum")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}

	external := c.readExternalBytes()
	step := c.lockGraphAs(ctx, "dagql.prune.metadataEstimate")
	// Classes that ended since the last collection, joined into another or
	// made and never used, hold no entry: they are freed before the
	// estimate counts them, as the next collection would free them.
	c.freeEndedEqClassesLocked()
	report.Before = c.metadataPruneEstimateLocked(external)
	report.AfterPrune = report.Before
	// The estimate's state term is the total of the charges recorded, which a
	// structure that an entry made after it joined is not in until a pass that
	// visits every entry charges it. A pass that is asked for explicitly does not
	// stop at that reading unless the entries could not make up the difference:
	// with every entry holding every structure the estimate would still be
	// within its maximum. Otherwise the snapshot charges the entries, and the
	// pass decides from what it charged.
	if report.Before.EstimatedBytes-report.Before.StateBytes+c.stateUpperBoundLocked() <= maximumBytes {
		c.unlockGraphAs(step)
		return report, nil
	}
	report.Triggered = true
	c.traceMetadataPruneStarted(ctx, maximumBytes, targetBytes)
	c.unlockGraphAs(step)

	if err := ctx.Err(); err != nil {
		return report, err
	}

	if c.pruneBeforeSnapshot != nil {
		c.pruneBeforeSnapshot()
	}
	pruneCtx := withMetadataPruneContext(ctx)
	checker := newPruneCancellationChecker(pruneCtx)
	activeRoots, err := c.snapshotSessionResultIDsCancelable(checker)
	if err != nil {
		return report, err
	}
	directResultBytes := metadataDirectResultBytes(report.Before)
	snapshot, err := c.snapshotPruneStateCancelable(activeRoots, pruneSnapshotMetadata, directResultBytes, checker)
	if err != nil {
		return report, err
	}
	if err := snapshot.prorateExternalBytesCancelable(report.Before.ExternalBytes, checker); err != nil {
		return report, err
	}
	activeClosure, err := pruneActiveClosureCancelable(snapshot, activeRoots, checker)
	if err != nil {
		return report, err
	}
	candidates, err := c.collectPruneCandidatesCancelable(
		pruneCtx,
		-1,
		snapshot,
		activeClosure,
		CachePrunePolicy{All: true},
		time.Now(),
		checker,
	)
	if err != nil {
		return report, err
	}
	report.CandidateCount = len(candidates)

	// A pass that plans from the estimate's total plans from it with the state
	// term as the snapshot charged it: the entries' credits hold the charges the
	// snapshot made as it visited them, and the total the pass measured against
	// held the charges recorded before, which the snapshot has since brought up to
	// date, and an entry that joined or left may have moved between the two holds
	// of the graph lock. The usage maps' term is replaced the same way, by what
	// the snapshot read under its own hold, because a publication between the two
	// holds can change the maps, and so is the memo of snapshot chains, which a
	// usage pass keeps outside the lock. The estimate stays the report's reading
	// of what triggered the pass.
	plannedBytes := report.Before.EstimatedBytes - report.Before.StateBytes - report.Before.UsageBytes - report.Before.UsageChainBytes +
		snapshot.stateBytes + snapshot.usageBytes + snapshot.chainBytes
	reclaimTarget := plannedBytes - targetBytes
	required := plannedBytes - maximumBytes
	var (
		plan               []prunePlanEntry
		simulatedReclaimed int64
		simulatedCollected int
	)
	if options.removableOnly {
		var everything []prunePlanEntry
		everything, report.RemovableBytes, _, err = buildPrunePlanCancelable(snapshot, candidates, math.MaxInt64, checker)
		if err != nil {
			return report, err
		}
		if plannedBytes <= maximumBytes || report.RemovableBytes <= maximumBytes {
			// Either the estimate, with the state charges as the snapshot made
			// them, is not over its maximum (the removable bytes can run over it by
			// the rounding of each result's share of the graph), or what sessions
			// hold keeps it over its maximum and no removal lowers that. Nothing is
			// removed, and the report keeps the removable bytes it measured and ends
			// with the estimate as it is now, which a charge may have moved since the
			// first reading.
			report.AfterPrune = c.measurePrunedEstimate(ctx)
			return report, nil
		}
		reclaimTarget = report.RemovableBytes - targetBytes
		plan, simulatedReclaimed, simulatedCollected, err = prunePlanPrefixCancelable(everything, reclaimTarget, checker)
		if err != nil {
			return report, err
		}
	} else {
		if plannedBytes <= maximumBytes {
			// The state charges, as the snapshot made them, put the estimate
			// under its maximum: nothing is owed, and the report ends with the
			// estimate as it is now.
			report.AfterPrune = c.measurePrunedEstimate(ctx)
			return report, nil
		}
		plan, simulatedReclaimed, simulatedCollected, err = buildPrunePlanWithAllowanceCancelable(snapshot, candidates, reclaimTarget, required, options.overshootAllowance, checker)
		if err != nil {
			return report, err
		}
	}
	report.PlannedRootCount = len(plan)
	report.SimulatedStructuralBytes = simulatedReclaimed
	report.SimulatedCollectedResultCount = simulatedCollected
	report.CandidatesExhausted = len(plan) == len(candidates) && simulatedReclaimed < reclaimTarget

	if err := c.removePlannedRoots(ctx, pruneCtx, plan, &report); err != nil {
		return report, err
	}

	if report.RemovedPersistedRootCount > 0 {
		// The maps of the graph keep the tables of their peak: the passes
		// above removed keys, so copy the maps that lost enough into maps made
		// at their length before the pass measures what it freed.
		report.GraphRebuild = c.rebuildGraphMaps(ctx)
	}
	report.AfterPrune = c.measurePrunedEstimate(ctx)

	if err := c.collectSnapshotsAfterPrune(ctx, pruneCtx, &report); err != nil {
		return report, err
	}

	return report, nil
}

// removePlannedRoots drops the roots of a prune's plan, one after another, and
// counts what each drop removed in the report. It stops at the first error or when
// ctx ends.
func (c *Cache) removePlannedRoots(ctx, pruneCtx context.Context, plan []prunePlanEntry, report *CacheMetadataPruneReport) error {
	for _, planEntry := range plan {
		if err := ctx.Err(); err != nil {
			return err
		}
		droppedAt, removed, droppedValues, err := c.removePrunedEdge(pruneCtx, planEntry.candidate.resultID)
		report.DroppedValues += droppedValues
		if removed {
			report.RemovedPersistedRootCount++
			report.DroppedEdges = append(report.DroppedEdges, CacheRetentionDrop{ResultID: uint64(planEntry.candidate.resultID), DroppedAt: droppedAt})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// collectSnapshotsAfterPrune collects the snapshots that a prune that removed
// roots released, and measures the estimate again, because collecting them frees
// what the engine holds for them.
func (c *Cache) collectSnapshotsAfterPrune(ctx, pruneCtx context.Context, report *CacheMetadataPruneReport) error {
	if report.RemovedPersistedRootCount == 0 || c.snapshotGC == nil {
		return nil
	}
	// A cancelled prune leaves the garbage for a later collection.
	if err := ctx.Err(); err != nil {
		return err
	}
	report.SnapshotGCAttempted = true
	if err := c.snapshotGC(pruneCtx); err != nil {
		return fmt.Errorf("snapshot gc after metadata prune: %w", err)
	}
	report.SnapshotGCSucceeded = true
	report.AfterPrune = c.measurePrunedEstimate(ctx)
	return nil
}

// measurePrunedEstimate is the memory stage's measure as a pass finds it now.
func (c *Cache) measurePrunedEstimate(ctx context.Context) CacheMetadataEstimate {
	external := c.readExternalBytes()
	step := c.lockGraphAs(ctx, "dagql.prune.metadataMeasure")
	defer c.unlockGraphAs(step)
	return c.metadataPruneEstimateLocked(external)
}

// prorateExternalBytes shares the bytes the engine holds for the cache's
// snapshots among the results that own snapshots, each of which frees its share
// when a pass removes it. A cache none of whose results owns a snapshot shares
// them among all its results. A result whose snapshot another result or a
// session keeps frees less than its share, which the pass's last measure
// shows.
func (snapshot *pruneSnapshot) prorateExternalBytes(external int64) {
	_ = snapshot.prorateExternalBytesCancelable(external, nil)
}

// prorateExternalBytesCancelable is prorateExternalBytes that stops, with the
// error, once checker's context ends. The snapshot is then partly prorated, and
// the pass that asked abandons it.
func (snapshot *pruneSnapshot) prorateExternalBytesCancelable(external int64, checker *pruneCancellationChecker) error {
	if external <= 0 || len(snapshot.results) == 0 {
		return nil
	}
	holders := 0
	for _, res := range snapshot.results {
		if checker != nil {
			if err := checker.check(); err != nil {
				return err
			}
		}
		if res.ownsSnapshots {
			holders++
		}
	}
	sharers := holders
	if sharers == 0 {
		sharers = len(snapshot.results)
	}
	// The shares add up to the bytes: the sharers with the lowest IDs take one
	// more byte each until the remainder is spent, so the same snapshot gives
	// every pass the same shares.
	ids := make([]sharedResultID, 0, sharers)
	for id, res := range snapshot.results {
		if checker != nil {
			if err := checker.check(); err != nil {
				return err
			}
		}
		if holders == 0 || res.ownsSnapshots {
			ids = append(ids, id)
		}
	}
	if err := sortPruneResultIDsCancelable(ids, checker); err != nil {
		return err
	}
	share, remainder := external/int64(sharers), external%int64(sharers)
	for _, id := range ids {
		if checker != nil {
			if err := checker.check(); err != nil {
				return err
			}
		}
		res := snapshot.results[id]
		credit := share
		if remainder > 0 {
			credit++
			remainder--
		}
		res.directResultBytes += credit
		res.entry.SizeBytes += credit
		snapshot.results[id] = res
	}
	return nil
}

// metadataPruneEstimateLocked is what the memory stage measures: an engine's
// structural estimate, or a blob-backed cache's pool (poolEstimateLocked).
// Requires egraphMu.
func (c *Cache) metadataPruneEstimateLocked(external int64) CacheMetadataEstimate {
	if c.blobBacked {
		return c.poolEstimateLocked()
	}
	return c.cacheMetadataEstimateLocked(external)
}

func metadataPruneLog(ctx context.Context, report CacheMetadataPruneReport, err error) {
	attrs := []any{
		"triggered", report.Triggered,
		"maximumEstimatedBytes", report.MaximumEstimatedBytes,
		"targetEstimatedBytes", report.TargetEstimatedBytes,
		// Every term of the estimate, before the prune and after it, so that the
		// estimate under any weights can be worked out from the records.
		"beforeEstimatedBytes", report.Before.EstimatedBytes,
		"beforeResults", report.Before.ResultCount,
		"beforeTerms", report.Before.TermCount,
		"beforeClassSlots", report.Before.ClassSlotCount,
		"beforeDigests", report.Before.DigestCount,
		"beforeEdges", report.Before.EdgeCount,
		"beforeOfferOwnerBytes", report.Before.OfferOwnerBytes,
		"beforePayloadBytes", report.Before.PayloadBytes,
		"beforeFrameBytes", report.Before.FrameBytes,
		"beforeStateBytes", report.Before.StateBytes,
		"beforeUsageBytes", report.Before.UsageBytes,
		"beforeUsageChainBytes", report.Before.UsageChainBytes,
		"beforeObservedBytes", report.Before.ObservedBytes,
		"beforeExternalBytes", report.Before.ExternalBytes,
		"afterPruneEstimatedBytes", report.AfterPrune.EstimatedBytes,
		"afterPruneResults", report.AfterPrune.ResultCount,
		"afterPruneTerms", report.AfterPrune.TermCount,
		"afterPruneClassSlots", report.AfterPrune.ClassSlotCount,
		"afterPruneDigests", report.AfterPrune.DigestCount,
		"afterPruneEdges", report.AfterPrune.EdgeCount,
		"afterPruneOfferOwnerBytes", report.AfterPrune.OfferOwnerBytes,
		"afterPrunePayloadBytes", report.AfterPrune.PayloadBytes,
		"afterPruneFrameBytes", report.AfterPrune.FrameBytes,
		"afterPruneStateBytes", report.AfterPrune.StateBytes,
		"afterPruneUsageBytes", report.AfterPrune.UsageBytes,
		"afterPruneUsageChainBytes", report.AfterPrune.UsageChainBytes,
		"afterPruneObservedBytes", report.AfterPrune.ObservedBytes,
		"afterPruneExternalBytes", report.AfterPrune.ExternalBytes,
		"candidateCount", report.CandidateCount,
		"removableBytes", report.RemovableBytes,
		"plannedRootCount", report.PlannedRootCount,
		"simulatedCollectedResultCount", report.SimulatedCollectedResultCount,
		"simulatedStructuralBytes", report.SimulatedStructuralBytes,
		"removedPersistedRootCount", report.RemovedPersistedRootCount,
		"droppedValues", report.DroppedValues,
		"candidatesExhausted", report.CandidatesExhausted,
		"graphRebuildMaps", report.GraphRebuild.Maps,
		"graphRebuildEntries", report.GraphRebuild.Entries,
		"graphRebuildDuration", report.GraphRebuild.Duration,
		"graphRebuildLongestHold", report.GraphRebuild.LongestHold,
		"snapshotGCAttempted", report.SnapshotGCAttempted,
		"snapshotGCSucceeded", report.SnapshotGCSucceeded,
		"duration", report.Duration,
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.InfoContext(ctx, "dagql metadata prune finished", attrs...)
}

// measurePruneState measures result sizes and snapshots the prune state for
// a policy. ok=false means the measurement was incomplete and the policy is
// deferred.
func (c *Cache) measurePruneState(ctx context.Context, policyIdx int) (map[sharedResultID]struct{}, pruneSnapshot, bool, error) {
	activeRoots := c.snapshotSessionResultIDs()
	// A blob-backed cache measures its blobs from its stored parts, in the
	// snapshot below.
	if !c.blobBacked {
		if err := c.measureAllResultSizes(ctx); err != nil {
			if err == errCacheUsageChanged {
				slog.Debug("dagql prune defer policy: incomplete usage measurement", "policyIndex", policyIdx)
				return nil, pruneSnapshot{}, false, nil
			}
			return nil, pruneSnapshot{}, false, err
		}
	}
	snapshot, err := c.snapshotPruneStateCancelable(activeRoots, pruneSnapshotDisk, 0, newPruneCancellationChecker(ctx))
	if err == errCacheUsageChanged {
		// Unknown identity membership could overstate physical reclaim.
		slog.Debug("dagql prune defer policy: incomplete identity population", "policyIndex", policyIdx)
		return nil, pruneSnapshot{}, false, nil
	}
	if err != nil {
		return nil, pruneSnapshot{}, false, err
	}
	return activeRoots, snapshot, true, nil
}

func (c *Cache) Prune(ctx context.Context, policies []CachePrunePolicy) (CachePruneReport, error) {
	report, err := c.prune(ctx, policies)
	if c.changes != nil {
		// A run releases the graph lock between its drops; what they changed
		// is handed back once it ends.
		c.lockGraphFor(ctx, workUpkeep)
		c.takeChangesLocked(&report.Change)
		c.egraphMu.Unlock()
	}
	return report, err
}

// logPrunedResult logs an entry a prune removed: its call's label, as the
// snapshot read its frame, and the frame's recipe digest and arguments.
func (c *Cache) logPrunedResult(planEntry prunePlanEntry, snapRes pruneSnapshotResult, label string) {
	digest := ""
	args := []string(nil)
	if frame, err := snapRes.frame.decode(); err == nil && frame != nil {
		callFrame := frame.clone()
		if dig, err := callFrame.deriveRecipeDigest(c); err == nil {
			digest = dig.String()
		}
		args = pruneLogCallArgs(callFrame.Args)
	}
	slog.Info("dagql pruned result",
		"resultID", planEntry.candidate.resultID,
		"call", label,
		"digest", digest,
		"args", args,
		"description", snapRes.entry.Description,
		"measuredSizeBytes", snapRes.entry.SizeBytes,
		"reclaimedBytes", planEntry.reclaimBytes)
}

// prune is Prune's run.
func (c *Cache) prune(ctx context.Context, policies []CachePrunePolicy) (CachePruneReport, error) {
	report := CachePruneReport{}
	if len(policies) == 0 {
		return report, nil
	}
	// A blob-backed cache keeps the bytes its disk stage measures, the
	// distinct blobs of its pool (cache_pool_measure.go): it measures only
	// when a policy will act on them, to plan what to drop.
	if c.blobBacked {
		step := c.readLockGraphAs(ctx, "dagql.prune.decide", workUpkeep)
		used := c.pool.blobBytes
		c.runlockGraphAs(&step)
		if !slices.ContainsFunc(policies, func(policy CachePrunePolicy) bool {
			target, _ := pruneTargetBytes(policy, used)
			return target > 0
		}) {
			return report, nil
		}
	}

	now := time.Now()
	var (
		activeRoots map[sharedResultID]struct{}
		snapshot    pruneSnapshot
		// measured reports that snapshot is still usable. Measuring is most
		// of the cost of a pass and holds E, so a later policy reuses it to
		// decide it has nothing to do; most passes remove nothing.
		measured bool
	)
	for policyIdx, policy := range policies {
		if c.testBeforePrunePolicy != nil {
			c.testBeforePrunePolicy(policyIdx)
		}
		fresh := false
		if !measured {
			var ok bool
			var err error
			activeRoots, snapshot, ok, err = c.measurePruneState(ctx, policyIdx)
			if err != nil {
				return report, err
			}
			if !ok {
				continue
			}
			measured, fresh = true, true
		}

		targetBytes, _ := pruneTargetBytes(policy, snapshot.usedBytes)
		if targetBytes > 0 && !fresh {
			// Results published since the reused measurement may retain what
			// this policy would remove, so measure again before planning.
			var ok bool
			var err error
			activeRoots, snapshot, ok, err = c.measurePruneState(ctx, policyIdx)
			if err != nil {
				return report, err
			}
			if !ok {
				measured = false
				continue
			}
			targetBytes, _ = pruneTargetBytes(policy, snapshot.usedBytes)
		}
		if targetBytes <= 0 {
			slog.Debug("dagql prune skip policy: no reclaim target",
				"policyIndex", policyIdx,
				"usedBytes", snapshot.usedBytes)
			continue
		}

		checker := newPruneCancellationChecker(ctx)
		activeClosure, err := pruneActiveClosureCancelable(snapshot, activeRoots, checker)
		if err != nil {
			return report, err
		}
		candidates, err := c.collectPruneCandidatesCancelable(ctx, policyIdx, snapshot, activeClosure, policy, now, checker)
		if err != nil {
			return report, err
		}
		if len(candidates) == 0 {
			continue
		}

		plan, plannedReclaim, _, err := buildPrunePlanWithAllowanceCancelable(snapshot, candidates, targetBytes, pruneRequiredBytes(policy, snapshot.usedBytes), policy.OvershootAllowance, checker)
		if err != nil {
			return report, err
		}
		if len(plan) == 0 {
			continue
		}

		labels, err := c.prunePlanLabels(snapshot, plan, checker)
		if err != nil {
			return report, err
		}
		policyReclaimed, policyApplied, err := c.removePrunePlan(ctx, policyIdx, snapshot, plan, labels, &report)
		if err != nil {
			return report, err
		}
		if policyApplied > 0 {
			measured = false
			slog.Debug("dagql prune applied plan",
				"policyIndex", policyIdx,
				"plannedCandidates", len(plan),
				"appliedCandidates", policyApplied,
				"plannedReclaimedBytes", plannedReclaim,
				"appliedReclaimedBytes", policyReclaimed,
				"policyTargetBytes", targetBytes)
		}
	}

	if len(report.Entries) > 0 {
		// The maps of the graph keep the tables of their peak: copy the ones
		// that lost enough keys into maps made at their length.
		report.GraphRebuild = c.rebuildGraphMaps(ctx)
	}
	if len(report.Entries) > 0 && c.snapshotGC != nil {
		// A cancelled prune leaves the garbage for a later collection.
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := c.snapshotGC(ctx); err != nil {
			return report, fmt.Errorf("snapshot gc after prune: %w", err)
		}
	}

	return report, nil
}

// removePrunePlan removes the entries of a policy's plan one at a time and
// adds what it removes to report. It returns the bytes it reclaimed and the
// number of entries it removed. It ends with the error of the context before
// it removes the next entry: what it removed stays removed, and stays in
// report.
func (c *Cache) removePrunePlan(
	ctx context.Context,
	policyIdx int,
	snapshot pruneSnapshot,
	plan []prunePlanEntry,
	labels map[sharedResultID]string,
	report *CachePruneReport,
) (reclaimed int64, applied int, _ error) {
	for _, planEntry := range plan {
		if err := ctx.Err(); err != nil {
			return reclaimed, applied, err
		}
		snapRes, ok := snapshot.results[planEntry.candidate.resultID]
		if ok {
			c.tracePruneCandidateSelected(ctx, policyIdx, planEntry.candidate, snapRes, planEntry.reclaimBytes)
		}
		droppedAt, removed, droppedValues, err := c.removePrunedEdge(ctx, planEntry.candidate.resultID)
		report.DroppedValues += droppedValues
		if removed {
			report.DroppedEdges = append(report.DroppedEdges, CacheRetentionDrop{ResultID: uint64(planEntry.candidate.resultID), DroppedAt: droppedAt})
		}
		if err != nil {
			return reclaimed, applied, err
		}
		if !removed {
			continue
		}
		if ok {
			c.tracePrunePersistedEdgeRemoved(ctx, policyIdx, planEntry.candidate, snapRes, planEntry.reclaimBytes)
		}
		applied++
		label := labels[planEntry.candidate.resultID]
		if ok {
			c.logPrunedResult(planEntry, snapRes, label)
		}
		selectedEntry := planEntry.candidate.entry
		selectedEntry.DagqlCall = label
		selectedEntry.SizeBytes = planEntry.reclaimBytes
		report.Entries = append(report.Entries, selectedEntry)
		report.ReclaimedBytes += planEntry.reclaimBytes
		reclaimed += planEntry.reclaimBytes
	}
	return reclaimed, applied, nil
}

func (c *Cache) snapshotPruneState(mode pruneSnapshotMode, directResultBytes int64) pruneSnapshot {
	snapshot, _ := c.snapshotPruneStateCancelable(nil, mode, directResultBytes, nil)
	return snapshot
}

func (c *Cache) snapshotPruneStateCancelable(
	activeRoots map[sharedResultID]struct{},
	mode pruneSnapshotMode,
	directResultBytes int64,
	checker *pruneCancellationChecker,
) (_ pruneSnapshot, rerr error) {
	ctx := context.Background()
	if checker != nil {
		ctx = checker.ctx
	}
	var usage *cacheUsageSnapshot
	if mode == pruneSnapshotDisk && !c.blobBacked {
		var err error
		usage, err = c.collectUsageMeasurementInputs(ctx, false)
		if err != nil {
			return pruneSnapshot{}, err
		}
		defer func() {
			if err := usage.close(ctx); err != nil {
				rerr = errors.Join(rerr, err)
			}
		}()
	}
	if mode == pruneSnapshotMetadata && c.countsState() {
		// This snapshot charges the entries as it visits them, and holds the graph
		// only for reading, where another could do the same at once and each would
		// read what the other had charged. One at a time, taken before the graph.
		c.chargeSnapMu.Lock()
		defer c.chargeSnapMu.Unlock()
	}
	if usage != nil {
		step := c.lockGraphAs(ctx, "dagql.prune.snapshot")
		defer c.unlockGraphAs(step)
	} else {
		step := c.readLockGraphAs(ctx, "dagql.prune.snapshot", workUpkeep)
		defer c.runlockGraphAs(&step)
	}
	if c.blobBacked {
		var blobs *storedBlobUsage
		if mode == pruneSnapshotDisk {
			var err error
			if blobs, err = c.storedBlobUsageLocked(checker); err != nil {
				return pruneSnapshot{}, err
			}
		}
		return c.snapshotPruneStateLocked(activeRoots, mode, directResultBytes, checker, nil, blobs)
	}
	identities, err := c.pruneUsageIdentitiesLocked(usage)
	if err != nil {
		return pruneSnapshot{}, err
	}
	return c.snapshotPruneStateLocked(activeRoots, mode, directResultBytes, checker, identities, nil)
}

// pruneUsageIdentitiesLocked removes measurement holds and validates the live
// identity population before any graph or ownership counts are copied.
func (c *Cache) pruneUsageIdentitiesLocked(usage *cacheUsageSnapshot) (map[sharedResultID][]string, error) {
	identities := make(map[sharedResultID][]string)
	if usage == nil {
		return identities, nil
	}
	usage.releaseLocked(context.Background())
	identities, err := usage.finalizeLocked()
	if err != nil {
		return nil, err
	}
	c.publishUsageMeasurementsLocked(usage, identities)
	return identities, nil
}

//nolint:gocyclo // One pass over the cache's entries under one hold of the graph lock, which reads each entry for both modes of the snapshot; splitting it would hide what that hold covers.
func (c *Cache) snapshotPruneStateLocked(
	activeRoots map[sharedResultID]struct{},
	mode pruneSnapshotMode,
	directResultBytes int64,
	checker *pruneCancellationChecker,
	identities map[sharedResultID][]string,
	blobs *storedBlobUsage,
) (pruneSnapshot, error) {
	snapshot := pruneSnapshot{
		results:         make(map[sharedResultID]pruneSnapshotResult, len(c.resultsByID)),
		owners:          make(map[offerOwnerID]pruneSnapshotOwner, len(c.offerOwners)),
		usageIdentities: make(map[string]pruneUsageIdentityState),
	}
	// The maps' charge is exact and changes only under the graph write lock, which
	// this snapshot excludes: it is the credits' sum of the maps' bytes.
	snapshot.usageBytes = c.readState().usageBytes
	if c.countsState() {
		snapshot.chainBytes = c.usageChainBytes.Load()
	}
	if err := checker.checkNow(); err != nil {
		return pruneSnapshot{}, err
	}
	if len(c.resultsByID) == 0 {
		return snapshot, nil
	}

	for id, owner := range c.offerOwners {
		copy := pruneSnapshotOwner{holds: owner.holds, slots: owner.slots}
		for dep := range offerOwnershipChildrenLocked(owner) {
			copy.deps = append(copy.deps, dep.id)
		}
		if mode == pruneSnapshotMetadata {
			copy.bytes = offerMetadataBytes(owner)
		}
		snapshot.owners[id] = copy
	}

	if mode == pruneSnapshotDisk {
		identities = snapshot.useStoredBlobs(identities, blobs)
		if err := c.snapshotPruneDiskUsageIdentitiesLocked(&snapshot, identities, blobs, checker); err != nil {
			return pruneSnapshot{}, err
		}
	}

	// A metadata pass charges each entry for the structures it has as the loop
	// reaches it, every entry and not only the ones it can remove, and credits an
	// entry with that charge: the structures an entry makes outside the graph lock
	// cannot be credited that the total does not hold, because the charge and the
	// credit are one reading of the entry's pointers, and the total changes with
	// the charge. Another pass cannot charge in between (chargeSnapMu, and the
	// graph's write lock for the others), and no entry joins or leaves, so the
	// charges add up to the total when the loop ends. The sums are published only
	// when it has visited every entry.
	charging := mode == pruneSnapshotMetadata && c.countsState()
	var refresh stateRefresh
	visited := 0

	for resID, res := range c.resultsByID {
		if checker != nil {
			if err := checker.check(); err != nil {
				return pruneSnapshot{}, err
			}
		}
		if res == nil {
			continue
		}
		var charge int64
		if charging {
			code := c.chargeRow(res)
			refresh.add(code)
			charge = code.bytes()
			visited++
			if c.snapshotChargeStep != nil {
				if err := c.snapshotChargeStep(res, visited); err != nil {
					return pruneSnapshot{}, err
				}
			}
		}
		state := res.loadPayloadState()
		incoming, prunable := c.pruneIncomingLocked(res, state)
		if !prunable {
			continue
		}
		createdAt := state.createdAtUnixNano
		lastUsedAt := state.lastUsedAtUnixNano
		if createdAt == 0 {
			createdAt = lastUsedAt
		}
		if lastUsedAt == 0 {
			lastUsedAt = createdAt
		}
		_, activelyUsed := activeRoots[resID]

		deps := make([]sharedResultID, 0, len(res.deps))
		for _, depID := range res.deps {
			if checker != nil {
				if err := checker.check(); err != nil {
					return pruneSnapshot{}, err
				}
			}
			deps = append(deps, depID)
		}
		if len(deps) > 1 {
			if err := sortPruneResultIDsCancelable(deps, checker); err != nil {
				return pruneSnapshot{}, err
			}
		}

		edge, hasPersistedEdge := c.persistedEdgesByResult[resID]
		_, image := res.imageHoldingLocked()
		snapshotResult := pruneSnapshotResult{
			resultID:      resID,
			incomingCount: incoming,
			deps:          deps,
			entry: CacheUsageEntry{
				CreatedTimeUnixNano:       createdAt,
				MostRecentUseTimeUnixNano: lastUsedAt,
				ActivelyUsed:              activelyUsed,
			},
			hasPersistedEdge:         hasPersistedEdge,
			persistedEdgeUnpruneable: edge.unpruneable,
			imageHeld:                image != nil,
			expiresAtUnix:            edge.expiresAtUnix,
			ownsSnapshots:            len(state.snapshotOwnerLinks) > 0,
		}
		if mode == pruneSnapshotMetadata {
			// The usage maps' bytes are exact, so the entry's credit holds them
			// whether or not this snapshot charged it.
			if c.countsState() {
				charge += res.usageMapsBytes()
			}
			direct := c.pruneDirectBytesLocked(res, directResultBytes, charge)
			snapshotResult.directResultBytes = direct
			snapshotResult.entry.SizeBytes = direct
		} else {
			usageIdentities := identities[resID]
			sizeBytes := int64(0)
			for _, measured := range blobs.measuredSizes(res, usageIdentities) {
				if checker != nil {
					if err := checker.check(); err != nil {
						return pruneSnapshot{}, err
					}
				}
				if measured > 0 {
					sizeBytes += measured
				}
			}
			recordTypes := cacheUsageRecordTypesFromMap(res.cacheUsageRecordTypeByID)
			recordType := cacheUsagePrimaryRecordType(recordTypes, handleString(res.recordType))
			description := handleString(res.description)
			if description == "" {
				description = fmt.Sprintf("dagql cache result %d", resID)
			}
			snapshotResult.usageIdentities = usageIdentities
			snapshotResult.entry.ID = fmt.Sprintf("dagql.result.%d", resID)
			snapshotResult.entry.Description = description
			snapshotResult.entry.RecordType = recordType
			snapshotResult.entry.RecordTypes = recordTypes
			snapshotResult.entry.SizeBytes = sizeBytes
			snapshotResult.frame = res.entryFrameLocked()
			if blobs == nil {
				snapshot.usedBytes += sizeBytes
			}
		}
		for child := range c.resultOwnershipChildrenLocked(res) {
			if child.owner != nil {
				snapshotResult.offers = append(snapshotResult.offers, child.owner.id)
			}
		}
		snapshot.results[resID] = snapshotResult
	}

	if err := checker.checkNow(); err != nil {
		return pruneSnapshot{}, err
	}
	if charging {
		snapshot.stateBytes = refresh.bytes
		c.publishRefresh(&refresh)
	}
	return snapshot, nil
}

// useStoredBlobs returns the usage identities the disk stage counts: for a
// blob-backed cache, whose usage is blobs, its values' blobs, with the used
// bytes the pool's distinct blobs; otherwise identities as they are.
func (snapshot *pruneSnapshot) useStoredBlobs(identities map[sharedResultID][]string, blobs *storedBlobUsage) map[sharedResultID][]string {
	if blobs == nil {
		return identities
	}
	snapshot.usedBytes = blobs.poolBytes
	return blobs.byResult
}

// pruneIncomingLocked returns the ownership a prune's simulation counts for
// res, and whether res has anything to free. A prune of a blob-backed cache
// goes through holdings (dropPrunedValuesLocked): an entry with no value has
// nothing to free, and a value is kept by its other owners only. Requires
// egraphMu.
func (c *Cache) pruneIncomingLocked(res *sharedResult, state sharedResultPayloadState) (int64, bool) {
	if !c.blobBacked {
		return res.incomingOwnershipCount.Load(), true
	}
	if !state.hasValue && state.persistedEnvelope == nil {
		return 0, false
	}
	return res.incomingOwnershipCount.Load() - res.engineHoldingsLocked(), true
}

// pruneDirectBytesLocked is what the memory stage frees with res: an
// engine's uniform share, the state it is charged (state, as the snapshot
// copied it), its payload, the frame it pays for and its observed record, or a
// blob-backed cache's value's own bytes. Requires egraphMu.
func (c *Cache) pruneDirectBytesLocked(res *sharedResult, uniform, state int64) int64 {
	if c.blobBacked {
		return res.storedValueBytes()
	}
	return uniform + state + res.payloadBytes.Load() + res.paidFrameBytes() + c.paidObservedBytesLocked(res)
}

// measuredSizes returns the disk stage's sizes of res's usage identities: its
// measured snapshots on an engine, its blobs on a blob-backed cache (blobs
// set).
func (blobs *storedBlobUsage) measuredSizes(res *sharedResult, identities []string) map[string]int64 {
	if blobs == nil {
		return res.cacheUsageSizeByIdentity
	}
	sizes := make(map[string]int64, len(identities))
	for _, identity := range identities {
		sizes[identity] = blobs.sizes[identity]
	}
	return sizes
}

func (c *Cache) snapshotPruneDiskUsageIdentitiesLocked(snapshot *pruneSnapshot, identities map[sharedResultID][]string, blobs *storedBlobUsage, checker *pruneCancellationChecker) error {
	for resID, res := range c.resultsByID {
		if checker != nil {
			if err := checker.check(); err != nil {
				return err
			}
		}
		if res == nil {
			continue
		}
		for _, usageIdentity := range identities[resID] {
			if checker != nil {
				if err := checker.check(); err != nil {
					return err
				}
			}
			identityState := snapshot.usageIdentities[usageIdentity]
			if identityState.ownerID == 0 || resID < identityState.ownerID {
				identityState.ownerID = resID
			}
			sizeBytes, ok := res.cacheUsageSizeByIdentity[usageIdentity]
			if blobs != nil {
				sizeBytes, ok = blobs.sizes[usageIdentity], true
			}
			if ok && sizeBytes > identityState.sizeBytes {
				identityState.sizeBytes = sizeBytes
			}
			identityState.aliveMembers++
			snapshot.usageIdentities[usageIdentity] = identityState
		}
	}
	return nil
}

func pruneActiveClosure(snapshot pruneSnapshot, activeRoots map[sharedResultID]struct{}) map[sharedResultID]struct{} {
	closure, _ := pruneActiveClosureCancelable(snapshot, activeRoots, nil)
	return closure
}

func pruneActiveClosureCancelable(
	snapshot pruneSnapshot,
	activeRoots map[sharedResultID]struct{},
	checker *pruneCancellationChecker,
) (map[sharedResultID]struct{}, error) {
	if err := checker.checkNow(); err != nil {
		return nil, err
	}

	closure := make(map[sharedResultID]struct{}, len(activeRoots))
	stack := make([]sharedResultID, 0, len(activeRoots))
	for _, owner := range snapshot.owners {
		if owner.holds > owner.slots {
			stack = append(stack, owner.deps...)
		}
	}
	for resultID := range activeRoots {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, err
			}
		}
		stack = append(stack, resultID)
	}

	for len(stack) > 0 {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, err
			}
		}
		n := len(stack) - 1
		curID := stack[n]
		stack = stack[:n]
		if _, seen := closure[curID]; seen {
			continue
		}
		closure[curID] = struct{}{}
		cur, ok := snapshot.results[curID]
		if !ok {
			continue
		}
		for _, id := range cur.offers {
			stack = append(stack, snapshot.owners[id].deps...)
		}
		for _, depID := range cur.deps {
			if checker != nil {
				if err := checker.check(); err != nil {
					return nil, err
				}
			}
			stack = append(stack, depID)
		}
	}

	if err := checker.checkNow(); err != nil {
		return nil, err
	}
	return closure, nil
}

func (c *Cache) collectPruneCandidates(ctx context.Context, policyIndex int, snapshot pruneSnapshot, activeClosure map[sharedResultID]struct{}, policy CachePrunePolicy, now time.Time) []pruneCandidate {
	candidates, _ := c.collectPruneCandidatesCancelable(ctx, policyIndex, snapshot, activeClosure, policy, now, nil)
	return candidates
}

func (c *Cache) collectPruneCandidatesCancelable(
	ctx context.Context,
	policyIndex int,
	snapshot pruneSnapshot,
	activeClosure map[sharedResultID]struct{},
	policy CachePrunePolicy,
	now time.Time,
	checker *pruneCancellationChecker,
) ([]pruneCandidate, error) {
	if err := checker.checkNow(); err != nil {
		return nil, err
	}
	// now places the keep-duration cutoff against the entries' use, which is
	// stamped in wall time. Whether an entry has expired is judged by the
	// cache's clock.
	cutoffUnixNano := int64(0)
	if policy.KeepDuration > 0 {
		cutoffUnixNano = now.Add(-policy.KeepDuration).UnixNano()
	}
	expiryNow := c.clockNow()

	candidates := make([]pruneCandidate, 0, len(snapshot.results))
	for resultID, res := range snapshot.results {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, err
			}
		}
		if !res.hasPersistedEdge {
			c.tracePruneCandidateSkipped(ctx, policyIndex, "no_persisted_edge", res)
			continue
		}
		if res.persistedEdgeUnpruneable {
			c.tracePruneCandidateSkipped(ctx, policyIndex, "unpruneable", res)
			continue
		}
		// What the engine's image ships is part of the engine: the built-in
		// SDKs' files can't be made again, and the pre-built builds would cost
		// every later module load their compile. The image's merge gives
		// them their holding at every start; it isn't saved, so an older
		// image's results, which no merge holds, prune as any other.
		if res.imageHeld {
			c.tracePruneCandidateSkipped(ctx, policyIndex, "image_entry", res)
			continue
		}
		switch {
		case resultInActiveClosure(activeClosure, resultID):
			c.tracePruneCandidateSkipped(ctx, policyIndex, "active_closure", res)
			continue
		case cutoffUnixNano > 0 && entryRecentlyUsed(res.entry, cutoffUnixNano) && !persistedEdgeExpired(expiryNow, persistedEdge{expiresAtUnix: res.expiresAtUnix}):
			c.tracePruneCandidateSkipped(ctx, policyIndex, "recently_used_and_not_expired", res)
			continue
		case !cachePrunePolicyMatchesEntry(policy, res.entry):
			c.tracePruneCandidateSkipped(ctx, policyIndex, "policy_filter", res)
			continue
		}
		candidates = append(candidates, pruneCandidate{
			resultID:      resultID,
			entry:         res.entry,
			expiresAtUnix: res.expiresAtUnix,
		})
	}

	if err := sortPruneCandidatesCancelable(candidates, expiryNow, checker); err != nil {
		return nil, err
	}

	return candidates, nil
}

type pruneSortCancellation struct {
	err error
}

func sortPruneResultIDsCancelable(resultIDs []sharedResultID, checker *pruneCancellationChecker) error {
	if checker == nil {
		slices.Sort(resultIDs)
		return nil
	}
	return sortPruneSliceCancelable(resultIDs, checker, func(a, b sharedResultID) int {
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		default:
			return 0
		}
	})
}

func sortPruneCandidatesCancelable(candidates []pruneCandidate, now time.Time, checker *pruneCancellationChecker) error {
	return sortPruneSliceCancelable(candidates, checker, func(a, b pruneCandidate) int {
		return comparePruneCandidates(a, b, now)
	})
}

func sortPruneSliceCancelable[S ~[]E, E any](items S, checker *pruneCancellationChecker, compare func(E, E) int) (rerr error) {
	if checker == nil {
		slices.SortFunc(items, compare)
		return nil
	}

	// slices.SortFunc cannot return an error from its comparator. Use a private
	// sentinel to stop it immediately on cancellation, while preserving every
	// unrelated panic. The partially ordered slice is discarded by the caller.
	defer func() {
		if recovered := recover(); recovered != nil {
			canceled, ok := recovered.(pruneSortCancellation)
			if !ok {
				panic(recovered)
			}
			rerr = canceled.err
		}
	}()

	slices.SortFunc(items, func(a, b E) int {
		if err := checker.check(); err != nil {
			panic(pruneSortCancellation{err: err})
		}
		return compare(a, b)
	})
	return checker.checkNow()
}

func comparePruneCandidates(a, b pruneCandidate, now time.Time) int {
	if aExpired, bExpired := persistedEdgeExpired(now, persistedEdge{expiresAtUnix: a.expiresAtUnix}), persistedEdgeExpired(now, persistedEdge{expiresAtUnix: b.expiresAtUnix}); aExpired != bExpired {
		if aExpired {
			return -1
		}
		return 1
	}
	if a.entry.MostRecentUseTimeUnixNano != b.entry.MostRecentUseTimeUnixNano {
		if a.entry.MostRecentUseTimeUnixNano < b.entry.MostRecentUseTimeUnixNano {
			return -1
		}
		return 1
	}
	if a.entry.CreatedTimeUnixNano != b.entry.CreatedTimeUnixNano {
		if a.entry.CreatedTimeUnixNano < b.entry.CreatedTimeUnixNano {
			return -1
		}
		return 1
	}
	if a.entry.SizeBytes != b.entry.SizeBytes {
		if a.entry.SizeBytes > b.entry.SizeBytes {
			return -1
		}
		return 1
	}
	switch {
	case a.entry.ID < b.entry.ID:
		return -1
	case a.entry.ID > b.entry.ID:
		return 1
	case a.resultID < b.resultID:
		return -1
	case a.resultID > b.resultID:
		return 1
	default:
		return 0
	}
}

func buildPrunePlan(snapshot pruneSnapshot, candidates []pruneCandidate, targetBytes int64) ([]prunePlanEntry, int64, int) {
	plan, reclaimed, collected, _ := buildPrunePlanCancelable(snapshot, candidates, targetBytes, nil)
	return plan, reclaimed, collected
}

// prunePlanPrefix returns the shortest run of a plan's first entries that
// frees needBytes, with what it frees and the results it collects, or the
// whole plan when that is not enough.
func prunePlanPrefix(plan []prunePlanEntry, needBytes int64) ([]prunePlanEntry, int64, int) {
	prefix, reclaimed, collected, _ := prunePlanPrefixCancelable(plan, needBytes, nil)
	return prefix, reclaimed, collected
}

// prunePlanPrefixCancelable is prunePlanPrefix that stops, with the error,
// once checker's context ends.
func prunePlanPrefixCancelable(plan []prunePlanEntry, needBytes int64, checker *pruneCancellationChecker) ([]prunePlanEntry, int64, int, error) {
	var reclaimed int64
	var collected int
	for i, entry := range plan {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, 0, 0, err
			}
		}
		if reclaimed >= needBytes {
			return plan[:i], reclaimed, collected, nil
		}
		reclaimed += entry.reclaimBytes
		collected += entry.collected
	}
	return plan, reclaimed, collected, nil
}

// buildPrunePlanWithAllowanceCancelable plans like buildPrunePlanCancelable,
// oldest first until needBytes are freed, but passes over a candidate whose
// removal would take what the plan has freed past needBytes plus allowance,
// and tries the next. A plan that passed over candidates must still free
// requiredBytes, what its caller can't do without; when it can't, the plan
// is the plain oldest-first one. A zero allowance is the plain plan
// (CachePrunePolicy.OvershootAllowance).
func buildPrunePlanWithAllowanceCancelable(
	snapshot pruneSnapshot,
	candidates []pruneCandidate,
	needBytes, requiredBytes, allowance int64,
	checker *pruneCancellationChecker,
) ([]prunePlanEntry, int64, int, error) {
	if allowance <= 0 || needBytes > math.MaxInt64-allowance {
		return buildPrunePlanCancelable(snapshot, candidates, needBytes, checker)
	}
	if err := checker.checkNow(); err != nil {
		return nil, 0, 0, err
	}
	if len(candidates) == 0 {
		return nil, 0, 0, nil
	}
	sim, err := newPruneSimulationStateCancelable(snapshot, checker)
	if err != nil {
		return nil, 0, 0, err
	}
	limit := needBytes + allowance
	plan := make([]prunePlanEntry, 0, len(candidates))
	var reclaimed int64
	var collected int
	for _, candidate := range candidates {
		if reclaimed >= needBytes {
			break
		}
		var undo pruneSimulationUndo
		immediateReclaim, immediateCollected, err := sim.applyCandidateCancelable(snapshot, candidate.resultID, checker, &undo)
		if err != nil {
			return nil, 0, 0, err
		}
		if reclaimed+immediateReclaim > limit {
			undo.rollback()
			continue
		}
		plan = append(plan, prunePlanEntry{candidate: candidate, reclaimBytes: immediateReclaim, collected: immediateCollected})
		reclaimed += immediateReclaim
		collected += immediateCollected
	}
	if reclaimed < requiredBytes {
		return buildPrunePlanCancelable(snapshot, candidates, needBytes, checker)
	}
	if err := checker.checkNow(); err != nil {
		return nil, 0, 0, err
	}
	return plan, reclaimed, collected, nil
}

func buildPrunePlanCancelable(
	snapshot pruneSnapshot,
	candidates []pruneCandidate,
	targetBytes int64,
	checker *pruneCancellationChecker,
) ([]prunePlanEntry, int64, int, error) {
	if err := checker.checkNow(); err != nil {
		return nil, 0, 0, err
	}
	if len(candidates) == 0 {
		return nil, 0, 0, nil
	}
	sim, err := newPruneSimulationStateCancelable(snapshot, checker)
	if err != nil {
		return nil, 0, 0, err
	}
	plan := make([]prunePlanEntry, 0, len(candidates))
	var reclaimed int64
	var collected int
	for _, candidate := range candidates {
		if checker != nil {
			if err := checker.check(); err != nil {
				return nil, 0, 0, err
			}
		}
		immediateReclaim, immediateCollected, err := sim.applyCandidateCancelable(snapshot, candidate.resultID, checker, nil)
		if err != nil {
			return nil, 0, 0, err
		}
		plan = append(plan, prunePlanEntry{
			candidate:    candidate,
			reclaimBytes: immediateReclaim,
			collected:    immediateCollected,
		})
		reclaimed += immediateReclaim
		collected += immediateCollected
		if reclaimed >= targetBytes {
			break
		}
	}
	if err := checker.checkNow(); err != nil {
		return nil, 0, 0, err
	}
	return plan, reclaimed, collected, nil
}

func newPruneSimulationStateCancelable(snapshot pruneSnapshot, checker *pruneCancellationChecker) (pruneSimulationState, error) {
	state := pruneSimulationState{
		remainingIncomingCount:    make(map[sharedResultID]int64, len(snapshot.results)),
		remainingOwnerHolds:       make(map[offerOwnerID]int64, len(snapshot.owners)),
		aliveCountByUsageIdentity: make(map[string]int, len(snapshot.usageIdentities)),
		sizeBytesByUsageIdentity:  make(map[string]int64, len(snapshot.usageIdentities)),
		collected:                 make(map[sharedResultID]struct{}),
	}
	for id, owner := range snapshot.owners {
		state.remainingOwnerHolds[id] = owner.holds
	}
	for resultID, res := range snapshot.results {
		if checker != nil {
			if err := checker.check(); err != nil {
				return pruneSimulationState{}, err
			}
		}
		state.remainingIncomingCount[resultID] = res.incomingCount
	}
	for identity, identityState := range snapshot.usageIdentities {
		if checker != nil {
			if err := checker.check(); err != nil {
				return pruneSimulationState{}, err
			}
		}
		state.aliveCountByUsageIdentity[identity] = identityState.aliveMembers
		state.sizeBytesByUsageIdentity[identity] = identityState.sizeBytes
	}
	return state, nil
}

// pruneSimulationUndo takes back what one applyCandidateCancelable did to the
// simulation, newest change first, so a plan can pass over a candidate.
type pruneSimulationUndo []func()

func (u *pruneSimulationUndo) record(restore func()) {
	*u = append(*u, restore)
}

func (u pruneSimulationUndo) rollback() {
	for i := len(u) - 1; i >= 0; i-- {
		u[i]()
	}
}

func (s *pruneSimulationState) applyCandidateCancelable(
	snapshot pruneSnapshot,
	resultID sharedResultID,
	checker *pruneCancellationChecker,
	undo *pruneSimulationUndo,
) (int64, int, error) {
	if checker != nil {
		if err := checker.check(); err != nil {
			return 0, 0, err
		}
	}
	curCount, ok := s.remainingIncomingCount[resultID]
	if !ok {
		return 0, 0, nil
	}
	if undo != nil {
		undo.record(func() { s.remainingIncomingCount[resultID] = curCount })
	}
	s.remainingIncomingCount[resultID] = curCount - 1

	queue := make([]sharedResultID, 0, 1)
	if curCount-1 == 0 {
		queue = append(queue, resultID)
	}

	var reclaimed int64
	var collected int
	for len(queue) > 0 {
		if checker != nil {
			if err := checker.check(); err != nil {
				return 0, 0, err
			}
		}
		curID := queue[len(queue)-1]
		queue = queue[:len(queue)-1]

		if _, seen := s.collected[curID]; seen {
			continue
		}
		if s.remainingIncomingCount[curID] != 0 {
			continue
		}
		s.collected[curID] = struct{}{}
		if undo != nil {
			undo.record(func() { delete(s.collected, curID) })
		}
		collected++

		cur, ok := snapshot.results[curID]
		if !ok {
			continue
		}
		reclaimed += cur.directResultBytes
		for _, identity := range cur.usageIdentities {
			if checker != nil {
				if err := checker.check(); err != nil {
					return 0, 0, err
				}
			}
			alive := s.aliveCountByUsageIdentity[identity] - 1
			if undo != nil {
				undo.record(func() { s.aliveCountByUsageIdentity[identity] = alive + 1 })
			}
			s.aliveCountByUsageIdentity[identity] = alive
			if alive == 0 {
				reclaimed += s.sizeBytesByUsageIdentity[identity]
			}
		}

		deps := slices.Clone(cur.deps)
		for _, id := range cur.offers {
			holds := s.remainingOwnerHolds[id]
			if undo != nil {
				undo.record(func() { s.remainingOwnerHolds[id] = holds })
			}
			s.remainingOwnerHolds[id]--
			if s.remainingOwnerHolds[id] == 0 {
				owner := snapshot.owners[id]
				deps = append(deps, owner.deps...)
				reclaimed += owner.bytes
			}
		}
		for _, depID := range deps {
			if checker != nil {
				if err := checker.check(); err != nil {
					return 0, 0, err
				}
			}
			depCount, ok := s.remainingIncomingCount[depID]
			if !ok {
				continue
			}
			before := depCount
			if undo != nil {
				undo.record(func() { s.remainingIncomingCount[depID] = before })
			}
			depCount--
			s.remainingIncomingCount[depID] = depCount
			if depCount == 0 {
				queue = append(queue, depID)
			}
		}
	}

	return reclaimed, collected, nil
}

func resultInActiveClosure(activeClosure map[sharedResultID]struct{}, resultID sharedResultID) bool {
	if len(activeClosure) == 0 {
		return false
	}
	_, blocked := activeClosure[resultID]
	return blocked
}

func persistedEdgeExpired(now time.Time, edge persistedEdge) bool {
	return edge.expiresAtUnix > 0 && now.Unix() >= edge.expiresAtUnix
}

func entryRecentlyUsed(entry CacheUsageEntry, cutoffUnixNano int64) bool {
	mostRecentUse := entry.MostRecentUseTimeUnixNano
	if mostRecentUse == 0 {
		mostRecentUse = entry.CreatedTimeUnixNano
	}
	return mostRecentUse >= cutoffUnixNano
}

func pruneLogCallArgs(args []*ResultCallArg) []string {
	if len(args) == 0 {
		return nil
	}
	formatted := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == nil {
			continue
		}
		formatted = append(formatted, arg.Name+"="+pruneLogLiteralValue(arg, arg.Value, 3))
	}
	if len(formatted) == 0 {
		return nil
	}
	return formatted
}

func pruneLogLiteralValue(arg *ResultCallArg, lit *ResultCallLiteral, depth int) string {
	if arg != nil && arg.IsSensitive {
		return "<sensitive>"
	}
	if depth <= 0 {
		return "<max-depth>"
	}
	if lit == nil {
		return "null"
	}
	switch lit.Kind {
	case ResultCallLiteralKindNull:
		return "null"
	case ResultCallLiteralKindBool:
		if lit.BoolValue {
			return "true"
		}
		return "false"
	case ResultCallLiteralKindInt:
		return strconv.FormatInt(lit.IntValue, 10)
	case ResultCallLiteralKindFloat:
		return strconv.FormatFloat(lit.FloatValue, 'g', -1, 64)
	case ResultCallLiteralKindString:
		return strconv.Quote(pruneLogTruncateString(lit.StringValue, 120))
	case ResultCallLiteralKindBytes:
		return call.DisplayBytes(lit.BytesValue)
	case ResultCallLiteralKindEnum:
		return lit.EnumValue
	case ResultCallLiteralKindDigestedString:
		if lit.DigestedStringDigest == "" {
			return "digest:<missing>"
		}
		return "digest:" + lit.DigestedStringDigest.String()
	case ResultCallLiteralKindResultRef:
		switch {
		case lit.ResultRef == nil:
			return "result:<missing>"
		case lit.ResultRef.ResultID != 0:
			return "result:" + strconv.FormatUint(lit.ResultRef.ResultID, 10)
		case lit.ResultRef.Call != nil:
			if field, err := resultCallIdentityField(lit.ResultRef.Call); err == nil && field != "" {
				return "inline:" + field
			}
			return "inline_call"
		default:
			return "result:<missing>"
		}
	case ResultCallLiteralKindList:
		limit := len(lit.ListItems)
		if limit > 5 {
			limit = 5
		}
		items := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			items = append(items, pruneLogLiteralValue(nil, lit.ListItems[i], depth-1))
		}
		if len(lit.ListItems) > limit {
			items = append(items, fmt.Sprintf("...(+%d)", len(lit.ListItems)-limit))
		}
		return "[" + strings.Join(items, ", ") + "]"
	case ResultCallLiteralKindObject:
		limit := len(lit.ObjectFields)
		if limit > 5 {
			limit = 5
		}
		fields := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			field := lit.ObjectFields[i]
			if field == nil {
				continue
			}
			fields = append(fields, field.Name+":"+pruneLogLiteralValue(field, field.Value, depth-1))
		}
		if len(lit.ObjectFields) > limit {
			fields = append(fields, fmt.Sprintf("...(+%d)", len(lit.ObjectFields)-limit))
		}
		return "{" + strings.Join(fields, ", ") + "}"
	default:
		return "<unknown>"
	}
}

func pruneLogTruncateString(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}

func pruneTargetBytes(policy CachePrunePolicy, usedBytes int64) (int64, bool) {
	target := int64(0)
	thresholdTriggered := false
	thresholdConfigured := policy.MaxUsedSpace > 0 ||
		policy.ReservedSpace > 0 ||
		policy.MinFreeSpace > 0 ||
		policy.TargetSpace > 0

	keepTargetBytes := int64(0)
	hasKeepTarget := false
	addKeepTarget := func(keepBytes int64) {
		if keepBytes < 0 {
			keepBytes = 0
		}
		if !hasKeepTarget || keepBytes > keepTargetBytes {
			keepTargetBytes = keepBytes
		}
		hasKeepTarget = true
	}
	if policy.MaxUsedSpace > 0 && usedBytes > policy.MaxUsedSpace {
		thresholdTriggered = true
		addKeepTarget(max(policy.MaxUsedSpace, policy.ReservedSpace))
	}
	if policy.MinFreeSpace > 0 && policy.CurrentFreeSpace < policy.MinFreeSpace {
		thresholdTriggered = true
		target = max(target, policy.MinFreeSpace-policy.CurrentFreeSpace)
	}
	if hasKeepTarget && usedBytes > keepTargetBytes {
		target = max(target, usedBytes-keepTargetBytes)
	}
	if thresholdTriggered && policy.TargetSpace > 0 && usedBytes > policy.TargetSpace {
		target = max(target, usedBytes-max(policy.TargetSpace, policy.ReservedSpace))
	}
	if !thresholdTriggered && !thresholdConfigured && (policy.All || len(policy.Filters) > 0) {
		return math.MaxInt64, false
	}

	return target, thresholdTriggered
}

// pruneRequiredBytes is the part of pruneTargetBytes that a policy can't do
// without: the bytes over its maximum (or reserved space) and under its
// minimum free space, leaving out the target it prunes down to.
func pruneRequiredBytes(policy CachePrunePolicy, usedBytes int64) int64 {
	required := int64(0)
	if policy.MaxUsedSpace > 0 && usedBytes > policy.MaxUsedSpace {
		required = max(required, usedBytes-max(policy.MaxUsedSpace, policy.ReservedSpace))
	}
	if policy.MinFreeSpace > 0 && policy.CurrentFreeSpace < policy.MinFreeSpace {
		required = max(required, policy.MinFreeSpace-policy.CurrentFreeSpace)
	}
	return required
}

func cachePrunePolicyMatchesEntry(policy CachePrunePolicy, entry CacheUsageEntry) bool {
	if policy.All {
		return true
	}
	if len(policy.Filters) == 0 {
		return true
	}
	for _, filter := range policy.Filters {
		if !cachePruneFilterMatchesEntry(filter, entry) {
			return false
		}
	}
	return true
}

func cachePruneFilterMatchesEntry(filter string, entry CacheUsageEntry) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return false
	}

	if strings.Contains(filter, ",") {
		clauses := strings.Split(filter, ",")
		recordTypeFilter := true
		recordTypeMatch := false
		for _, clause := range clauses {
			key, value, ok := strings.Cut(clause, "==")
			if !ok {
				recordTypeFilter = false
				break
			}
			key = strings.TrimSpace(strings.ToLower(key))
			if key != "type" && key != "recordtype" {
				recordTypeFilter = false
				break
			}
			if cacheUsageEntryRecordTypeMatches(entry, strings.TrimSpace(value)) {
				recordTypeMatch = true
			}
		}
		if recordTypeFilter {
			return recordTypeMatch
		}
	}

	key, value, ok := strings.Cut(filter, "==")
	if !ok {
		return false
	}
	key = strings.TrimSpace(strings.ToLower(key))
	value = strings.TrimSpace(value)
	switch key {
	case "id":
		return entry.ID == value
	case "type", "recordtype":
		return cacheUsageEntryRecordTypeMatches(entry, value)
	case "description":
		return entry.Description == value
	case "inuse":
		want, err := strconv.ParseBool(value)
		return err == nil && entry.ActivelyUsed == want
	default:
		return false
	}
}

func cacheUsageEntryRecordTypeMatches(entry CacheUsageEntry, value string) bool {
	if value == "" {
		return false
	}
	for _, recordType := range entry.RecordTypes {
		if recordType == value {
			return true
		}
	}
	return entry.RecordType == value
}

func max(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
