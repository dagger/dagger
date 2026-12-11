package dagql

import (
	"context"
	"sync/atomic"
	"time"
)

// What the cache freed, for the ownership snapshot (DebugOwnership): how many
// entries left it since the engine started, and what the cache's estimate
// (cacheMetadataEstimateLocked) says they held, by what removed them; and,
// for each live session, what it held at most and what releasing its owner
// scopes freed. They are counted as the cache works, by atomic additions or
// under a lock the work holds anyway, and only read by the snapshot.

// cacheRemovalCause is what removed entries from the cache: the operation
// whose drop of an ownership left them unowned. The dependencies that their
// removal leaves unowned in turn are removed by the same operation, and
// count under the same cause.
type cacheRemovalCause uint8

const (
	// removalOther is a removal made under no cause below.
	removalOther cacheRemovalCause = iota
	// removalOwnerScopeRelease is an owner scope's release
	// (ReleaseOwnerScope): a function call client's or an agent step's.
	removalOwnerScopeRelease
	// removalSessionEnd is a session's release (ReleaseSession).
	removalSessionEnd
	// removalMetadataPrune is a prune of the metadata estimate
	// (PruneMetadataEstimate), removalDiskPrune a prune by disk policies
	// (Prune).
	removalMetadataPrune
	removalDiskPrune
	// removalRetentionRelease is a caller letting go of a retention edge
	// (ReleaseRetention).
	removalRetentionRelease
	// removalReceiverDetach is a result detached from its receiver
	// (DetachReceiver).
	removalReceiverDetach
	// removalCallHandoff is a call's result that nothing held once the call
	// handed it off to its callers (releaseOngoingCallHandoff).
	removalCallHandoff

	numRemovalCauses
)

var removalCauseNames = [numRemovalCauses]string{
	removalOther:             "other",
	removalOwnerScopeRelease: "owner_scope_release",
	removalSessionEnd:        "session_end",
	removalMetadataPrune:     "metadata_prune",
	removalDiskPrune:         "disk_prune",
	removalRetentionRelease:  "retention_release",
	removalReceiverDetach:    "receiver_detach",
	removalCallHandoff:       "call_handoff",
}

type cacheRemovalKey struct{}

// cacheRemoval is what a context names as the cause of the removals made
// under it, and tallies them for the operation that named it.
type cacheRemoval struct {
	cause   cacheRemovalCause
	results atomic.Int64
	bytes   atomic.Int64
}

// withCacheRemoval returns a context whose removals count under cause, and
// the tally of them.
func withCacheRemoval(ctx context.Context, cause cacheRemovalCause) (context.Context, *cacheRemoval) {
	removal := &cacheRemoval{cause: cause}
	return context.WithValue(ctx, cacheRemovalKey{}, removal), removal
}

// cacheFreedCounter counts entries removed and the estimate of what they
// held.
type cacheFreedCounter struct {
	results atomic.Int64
	bytes   atomic.Int64
}

func (counter *cacheFreedCounter) add(results, bytes int64) {
	counter.results.Add(results)
	counter.bytes.Add(bytes)
}

func (counter *cacheFreedCounter) load() CacheDebugFreedCount {
	return CacheDebugFreedCount{Results: counter.results.Load(), EstimatedBytes: counter.bytes.Load()}
}

// cacheFreedStats counts, since the cache was made, what left it.
type cacheFreedStats struct {
	byCause                 [numRemovalCauses]cacheFreedCounter
	ownerScopesReleased     atomic.Int64
	ownerScopeEdgesReleased atomic.Int64
	sessionsEnded           atomic.Int64
}

// entryEstimatedBytes is what the cache's metadata estimate counts for res:
// a result's share and its payload. It leaves out the terms and classes,
// which results share.
func entryEstimatedBytes(res *sharedResult) int64 {
	return cacheMetadataResultEstimatedBytes + res.payloadBytes.Load()
}

// noteRemovedLocked counts res, which is leaving the cache, under the cause
// ctx names. Requires egraphMu for writing.
func (c *Cache) noteRemovedLocked(ctx context.Context, res *sharedResult) {
	bytes := entryEstimatedBytes(res)
	cause := removalOther
	if removal, _ := ctx.Value(cacheRemovalKey{}).(*cacheRemoval); removal != nil {
		cause = removal.cause
		removal.results.Add(1)
		removal.bytes.Add(bytes)
	}
	c.freed.byCause[cause].add(1, bytes)
}

// cacheSessionStats counts, for one session, what it held at most and what
// releasing its owner scopes freed.
type cacheSessionStats struct {
	// startedAt is when the cache first saw the session.
	startedAt time.Time
	// edges is how many edges the session holds, under every scope, and
	// peakEdges the most it held at once; scopesReleased and
	// scopeEdgesReleased count its owner scope releases. Guarded by
	// sessionMu.
	edges              int
	peakEdges          int
	scopesReleased     int
	scopeEdgesReleased int
	// freedByScopeRelease is what its owner scope releases removed.
	freedByScopeRelease cacheFreedCounter
}

// noteEdgeLocked counts a new edge of the session. The caller holds
// sessionMu.
func (stats *cacheSessionStats) noteEdgeLocked() {
	stats.edges++
	if stats.edges > stats.peakEdges {
		stats.peakEdges = stats.edges
	}
}

// noteScopeReleasedLocked counts the release of one of the session's owner
// scopes, which held edges edges. The caller holds sessionMu.
func (c *Cache) noteScopeReleasedLocked(stats *cacheSessionStats, edges int) {
	stats.edges -= edges
	stats.scopesReleased++
	stats.scopeEdgesReleased += edges
	c.freed.ownerScopesReleased.Add(1)
	c.freed.ownerScopeEdgesReleased.Add(int64(edges))
}

// CacheDebugFreedCount is how many entries left the cache (exact), and the
// cache's estimate of the memory they held: per entry, a result's share of
// the metadata estimate and its payload (estimate).
type CacheDebugFreedCount struct {
	Results        int64 `json:"results"`
	EstimatedBytes int64 `json:"estimated_bytes"`
}

// CacheDebugFreed is what left the cache since the engine started.
type CacheDebugFreed struct {
	// Total is every entry that left the cache, and ByCause the same by
	// what removed it: owner_scope_release, session_end, metadata_prune,
	// disk_prune, retention_release, receiver_detach, call_handoff or
	// other. The dependencies a removal left unowned count under its
	// cause.
	Total   CacheDebugFreedCount            `json:"total"`
	ByCause map[string]CacheDebugFreedCount `json:"by_cause"`
	// OwnerScopesReleased is how many owner scope releases ran, and
	// OwnerScopeEdgesReleased how many edges they dropped (exact). A
	// release a pin defers counts once it runs.
	OwnerScopesReleased     int64 `json:"owner_scopes_released"`
	OwnerScopeEdgesReleased int64 `json:"owner_scope_edges_released"`
	// SessionsEnded is how many sessions' releases ran (exact).
	SessionsEnded int64 `json:"sessions_ended"`
}

func (c *Cache) debugFreed() CacheDebugFreed {
	out := CacheDebugFreed{
		ByCause:                 make(map[string]CacheDebugFreedCount, numRemovalCauses),
		OwnerScopesReleased:     c.freed.ownerScopesReleased.Load(),
		OwnerScopeEdgesReleased: c.freed.ownerScopeEdgesReleased.Load(),
		SessionsEnded:           c.freed.sessionsEnded.Load(),
	}
	for cause := range numRemovalCauses {
		count := c.freed.byCause[cause].load()
		out.ByCause[removalCauseNames[cause]] = count
		out.Total.Results += count.Results
		out.Total.EstimatedBytes += count.EstimatedBytes
	}
	return out
}
