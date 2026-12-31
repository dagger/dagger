package dagql

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"

	"github.com/dagger/dagger/dagql/egraph"
	"github.com/opencontainers/go-digest"
)

// A cache has at most one current entry per call key (K, cache_value_digest.go):
// the entry that the e-graph says is (egraph.Graph.Current). A computed entry is
// indexed under the key of its stored call frame when it registers, and boot
// restore indexes the restored entries as they were when they were saved. When a
// computation finishes and its key already has a current entry, publication does not
// register a second one (initCompletedResult):
//   - a live entry is adopted, and the new value is released (D1), when the
//     publishing session covers the entry's session-resource requirements. A
//     late explicit dependency can raise those without changing the recipe;
//     a session that does not cover them registers its value beside the
//     current entry, not indexed, and its lookups hit that value afterwards;
//   - an entry whose dependency attachment is still open is waited on, then
//     decided again;
//   - an expired entry that nothing uses takes the new value in place: it
//     keeps its number and its retention edge, and its replacement count
//     goes up by one (D9);
//   - any other expired entry is retired: it leaves the index and keeps
//     serving its existing users only, and the new value registers as the
//     recipe's current entry.
//
// "Nothing uses" an entry means no session, no other entry and no task holds
// it (resultInUseLocked). An entry that another entry depends on is retired,
// whether the dependent's value is decoded or not: a replacement reopens the
// entry's attachment, and a dependent decoded after the new value's
// attachment failed would fail on every hit.

// currentEntryForRecipeLocked returns the call key's current entry, or nil.
// Requires egraphMu.
func (c *Cache) currentEntryForRecipeLocked(recipe digest.Digest) *sharedResult {
	return c.resultsByID[sharedResultID(c.graph.Current(recipe))]
}

// indexRecipeLocked makes res the current entry of the call with a key. Requires
// egraphMu for writing.
func (c *Cache) indexRecipeLocked(recipe digest.Digest, res *sharedResult) {
	id, nowUnix := egraph.EntryID(res.id), c.clockNow().Unix()
	c.graph.PutEntry(graphEntryLocked(res, nowUnix))
	c.graph.SetCurrent(recipe, id, nowUnix)
	c.noteSavedEntryLocked(res.id)
}

// unindexRecipesLocked has res be the current entry of no call. Requires egraphMu
// for writing.
func (c *Cache) unindexRecipesLocked(res *sharedResult) {
	c.graph.ClearCurrent(egraph.EntryID(res.id))
	c.noteSavedEntryLocked(res.id)
}

// resultInUseLocked reports whether anything uses res: a session that still
// records it, or any ownership unit besides its retention edge. Other caches'
// copies of it, the Cloud and image holdings, are no units.
// Those units are other entries' dependency edges and offer owners,
// sessions, and the holds of tasks working on the entry: a publication's
// handoff, a part task or demand, a capture. A lazy attempt or a decode runs for a caller that holds the entry through its session or
// through a dependent, so it holds a unit too. Requires egraphMu; nests
// sessionMu.
func (c *Cache) resultInUseLocked(res *sharedResult) bool {
	idle := int64(0)
	if _, retained := c.persistedEdgesByResult[res.id]; retained {
		idle++
	}
	if res.incomingOwnershipCount.Load() != idle {
		return true
	}
	// Session release removes a session's ownership units before it deletes
	// its records; a recorded session still counts until then.
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	for _, resultIDs := range c.sessionResultIDsBySession {
		if _, recorded := resultIDs[res.id]; recorded {
			return true
		}
	}
	return false
}

// retireResultLocked takes res out of the recipe index. It stays registered
// and keeps serving the users it has; being expired, it is never a lookup
// candidate again. Requires egraphMu.
func (c *Cache) retireResultLocked(res *sharedResult) {
	c.unindexRecipesLocked(res)
}

// replacedValue is what an in-place replacement leaves for its publication
// to finish: the old value's dependencies, released once the new value's
// dependency edges are in place, and the old value's release, run after
// unlocking and before the new value's attachment (finishValueReplacement).
type replacedValue struct {
	deps    []sharedResultID
	release OnReleaseFunc
}

// replaceResultValueInPlaceLocked installs fresh's value into cur, an expired
// entry that nothing uses (D9). cur keeps its identity: its number, its recipe
// index key, its retention edge, what the cache knows of other caches' copies,
// and, if its step follows from its inputs, its e-graph identity. Any other step
// made another value, which leaves the old one's class. It takes the new value, its call frame, requirements and
// accounting, and whether the value came from a record: a computed value clears
// imported, a merged record sets it with its envelope. It drops its offers, which
// belonged to the old value, and counts the replacement of a value. The new value's
// expiry is set by the caller, a
// publication or a merge; the retention edge's expiry restarts from the new
// value's, because the edge keeps the earlier of two expiries and the old one
// has passed. Its dependency edges are forgotten here; the caller decrements
// them after adding the new value's, so a dependency both values share is never
// collected in between. Requires egraphMu.
func (c *Cache) replaceResultValueInPlaceLocked(ctx context.Context, cur, fresh *sharedResult, retentionExpiresAtUnix int64) (replacedValue, collectionQueue, error) {
	var (
		queue collectionQueue
		rerr  error
	)
	c.noteSavedEntryLocked(cur.id)
	// The read records of the calls that returned the old value (cache_reads.go)
	// answer a call at another commit with it, and the entry is another value
	// now: the calls that made or returned the new one record their own.
	c.removeReadTermsOfResultLocked(cur.id)
	// The offers belonged to the old value.
	cur.unavailableParts = nil
	// The record is the replaced value's run's.
	c.dropObservedRunLocked(cur)
	for _, offer := range cur.partOffersLocked() {
		more, err := c.retirePartOfferLocked(ctx, cur, offer.held.Address)
		queue = append(queue, more...)
		rerr = errors.Join(rerr, err)
	}
	var holdsErr error
	queue, holdsErr = c.dropRowHoldsLocked(ctx, cur, queue)
	rerr = errors.Join(rerr, holdsErr)
	old := replacedValue{release: cur.onRelease}
	for _, depID := range cur.deps {
		c.forgetDependencyEdgeLocked(cur.id, depID)
		old.deps = append(old.deps, depID)
	}
	cur.deps = nil
	cur.dependencyOwnershipRevision++
	cur.transferRevision++
	cur.replacements++
	if fresh.loadResultCall().canDiffer() || !cur.followsLocked() {
		// Another run of a step that can differ made another value, with
		// another V (cache_runs.go).
		c.leaveClassLocked(cur)
	} else {
		// The digests that found the old value find the new one after what was
		// posted under them meanwhile, as they would had it an entry of its own.
		c.graph.MoveLast(egraph.EntryID(cur.id))
	}
	cur.merged = fresh.merged
	// One run can have two names, which differ in the pool (RunName.Value).
	cur.runOfImage = fresh.runOfImage || cur.runOfImage && cur.run != nil && fresh.run != nil && cur.run.Value() == fresh.run.Value()
	cur.run = fresh.run
	// Indexing the new value says what run it is (indexWaitResultInEgraphLocked).
	cur.runState = entryRunNone
	c.open.changes.Add(1)
	c.forgetLackingLocked(cur)
	cur.value.Store(fresh.value.Load())
	// A declined value never meets a retention edge here: its publication
	// retires an entry that has one instead.
	cur.persistDeclined = fresh.persistDeclined
	cur.inlineBorrow = fresh.inlineBorrow
	cur.requiredSessionResources = fresh.requiredSessionResources
	cur.expiresAtUnix = 0
	cur.recordType = fresh.recordType
	cur.description = fresh.description
	c.storeResultCallLocked(cur, fresh.loadResultCall())

	cur.payloadMu.Lock()
	// A capture reads these with the value (loadPayloadState), outside
	// egraphMu.
	cur.imported = fresh.imported
	cur.completedElsewhere = fresh.completedElsewhere
	cur.sessionResourceHandle = fresh.sessionResourceHandle
	cur.boundSession = fresh.boundSession
	cur.self = fresh.self
	cur.isObject = fresh.isObject
	cur.objClass = fresh.objClass
	// A nil new value leaves hasValue false, as its fresh publication would.
	cur.hasValue = fresh.hasValue
	cur.persistedEnvelope = fresh.persistedEnvelope
	// A record merged unprepared brings what its first use prepares it
	// with; any other value leaves none (mergedFirstUse).
	cur.firstUse = fresh.firstUse
	cur.payloadRevision++
	c.setResultPayloadBytesLocked(cur, fresh.payloadBytes.Load())
	// fresh was never registered, so its own lease cleanup does nothing.
	cur.onRelease = joinOnRelease(c.resultSnapshotLeaseCleanup(cur), fresh.onRelease)
	cur.createdAtUnixNano = fresh.createdAtUnixNano
	cur.lastUsedAtUnixNano = fresh.lastUsedAtUnixNano
	c.setUsageMapsLocked(cur, nil, nil)
	cur.payloadMu.Unlock()

	if edge, retained := c.persistedEdgesByResult[cur.id]; retained && !edge.unpruneable {
		edge.expiresAtUnix = retentionExpiresAtUnix
		c.persistedEdgesByResult[cur.id] = edge
	}
	return old, queue, rerr
}

// finishValueReplacement releases the value res held before an in-place
// replacement, and resets the per-value state the new value starts without:
// its snapshot links, completed parts, part gate, lazy evaluation and decode
// state. It runs after the replacement's critical section and before the new
// value's attachment and snapshot-lease sync: the old release removes the
// leases the old links name, which share the entry's lease IDs, and the sync
// then attaches the new value's leases afresh. Nothing used the old value, and
// the entry's open attachment keeps new readers waiting until the new value
// is in place.
func (c *Cache) finishValueReplacement(ctx context.Context, res *sharedResult, release OnReleaseFunc) error {
	err := runOnReleaseFuncs(ctx, []OnReleaseFunc{release})

	res.payloadMu.Lock()
	if s := res.snapshots.Load(); s != nil {
		s.ownerLinks = nil
		s.linkIntent = nil
		s.leaseCleanupRoles = nil
	}
	res.payloadMu.Unlock()
	res.completeParts.Store(nil)
	if cell := res.partGate.Load(); cell != nil {
		cell.gate.Store(nil)
		cell.active.Store(false)
		cell.restoredDelegation.Store(false)
	}

	if lz := res.lazy.Load(); lz != nil {
		lz.mu.Lock()
		lz.whole = lazyGroupState{}
		lz.partGroups = nil
		lz.groupsMade.Store(false)
		lz.evalComplete = false
		lz.mu.Unlock()
	}

	if d := res.decode.Load(); d != nil {
		d.mu.Lock()
		d.err = nil
		d.retry = false
		d.leaseSyncPending = false
		d.mu.Unlock()
	}
	return err
}

// releaseReplacedDependenciesLocked drops the ownership the replaced value's
// dependency edges held and returns the entries left to collect. The caller
// runs it once the new value's edges are in place. Requires egraphMu.
func (c *Cache) releaseReplacedDependenciesLocked(ctx context.Context, replaced replacedValue, queue collectionQueue) (collectionQueue, error) {
	var rerr error
	for _, depID := range replaced.deps {
		dep := c.resultsByID[depID]
		if dep == nil {
			continue
		}
		var err error
		queue, err = c.decrementIncomingOwnershipLocked(ctx, dep, queue)
		rerr = errors.Join(rerr, err)
	}
	return queue, rerr
}

// deriveRestoredRecipes derives the recipe digests of the restored entries' frames.
// A load by ID compares an entry's V with another's while it holds egraphMu, where
// none is derived (namedValueDigest). Without its recipe digest an entry only
// stands in for no other.
//
// What finds an entry, and which calls it is the current entry of, came back with
// its row (restorePostingsLocked).
func (c *Cache) deriveRestoredRecipes() {
	read := c.readGraphAs(workUpkeep)
	rows := slices.Collect(maps.Values(c.resultsByID))
	read.Unlock()
	for _, res := range rows {
		if _, err := res.loadResultCall().deriveRecipeDigest(c); err != nil {
			slog.Warn("cache: restored result has no recipe digest", "resultID", res.id, "error", err)
		}
	}
}
