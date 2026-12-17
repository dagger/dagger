package dagql

import (
	"errors"
	"sync"
	"time"
)

// The ownership snapshot's view of the cache's upkeep (DebugOwnership): its
// metadata estimate, its metadata prunes and its retained store's saves.
// Each prune and save records what it did once it is done, under a lock of
// its own; nothing decides anything by it.

// CacheDebugMetadataEstimate is the cache's structural estimate of its
// memory (MetadataEstimate), read as the snapshot is taken (estimate).
type CacheDebugMetadataEstimate struct {
	Results         int   `json:"results"`
	Terms           int   `json:"terms"`
	ClassSlots      int   `json:"class_slots"`
	OfferOwners     int   `json:"offer_owners"`
	OfferOwnerBytes int64 `json:"offer_owner_bytes"`
	PayloadBytes    int64 `json:"payload_bytes"`
	EstimatedBytes  int64 `json:"estimated_bytes"`
}

func debugMetadataEstimate(estimate CacheMetadataEstimate) CacheDebugMetadataEstimate {
	return CacheDebugMetadataEstimate{
		Results:         estimate.ResultCount,
		Terms:           estimate.TermCount,
		ClassSlots:      estimate.ClassSlotCount,
		OfferOwners:     estimate.OfferOwnerCount,
		OfferOwnerBytes: estimate.OfferOwnerBytes,
		PayloadBytes:    estimate.PayloadBytes,
		EstimatedBytes:  estimate.EstimatedBytes,
	}
}

// CacheDebugMetadataPrunes counts the metadata prunes since the engine
// started (PruneMetadataEstimate).
type CacheDebugMetadataPrunes struct {
	// Runs is how many prunes ran, and Triggered how many of them found
	// the estimate over its maximum and pruned (exact).
	Runs      int64 `json:"runs"`
	Triggered int64 `json:"triggered"`
	// Last is the last prune, and LastTriggered the last that pruned.
	Last          *CacheDebugMetadataPrune `json:"last,omitempty"`
	LastTriggered *CacheDebugMetadataPrune `json:"last_triggered,omitempty"`
}

// CacheDebugMetadataPrune is what one metadata prune did
// (CacheMetadataPruneReport).
type CacheDebugMetadataPrune struct {
	// At is when it started, and DurationMS how long it took (exact).
	At         time.Time `json:"at"`
	DurationMS float64   `json:"duration_ms"`
	Triggered  bool      `json:"triggered"`
	// MaximumEstimatedBytes and TargetEstimatedBytes are the bounds it ran
	// with; BeforeEstimatedBytes and AfterEstimatedBytes the estimate when
	// it started and after it pruned, and ReclaimedEstimatedBytes the
	// difference (estimates).
	MaximumEstimatedBytes   int64 `json:"maximum_estimated_bytes"`
	TargetEstimatedBytes    int64 `json:"target_estimated_bytes"`
	BeforeEstimatedBytes    int64 `json:"before_estimated_bytes"`
	AfterEstimatedBytes     int64 `json:"after_estimated_bytes"`
	ReclaimedEstimatedBytes int64 `json:"reclaimed_estimated_bytes"`
	// RemovedRoots is how many persisted roots it removed (exact): what
	// their removal freed is in CacheDebugFreed's metadata_prune.
	RemovedRoots int    `json:"removed_roots"`
	Error        string `json:"error,omitempty"`
}

// cacheUpkeepStats keeps what the metadata prunes did.
type cacheUpkeepStats struct {
	mu     sync.Mutex
	prunes CacheDebugMetadataPrunes
}

// noteMetadataPrune records a metadata prune that started at started and
// reported report.
func (c *Cache) noteMetadataPrune(started time.Time, report CacheMetadataPruneReport, err error) {
	prune := &CacheDebugMetadataPrune{
		At:                    started,
		DurationMS:            durationMS(report.Duration),
		Triggered:             report.Triggered,
		MaximumEstimatedBytes: report.MaximumEstimatedBytes,
		TargetEstimatedBytes:  report.TargetEstimatedBytes,
		BeforeEstimatedBytes:  report.Before.EstimatedBytes,
		AfterEstimatedBytes:   report.AfterPrune.EstimatedBytes,
		RemovedRoots:          report.RemovedPersistedRootCount,
	}
	if report.Triggered {
		prune.ReclaimedEstimatedBytes = report.Before.EstimatedBytes - report.AfterPrune.EstimatedBytes
	}
	if err != nil {
		prune.Error = err.Error()
	}
	c.upkeep.mu.Lock()
	defer c.upkeep.mu.Unlock()
	c.upkeep.prunes.Runs++
	c.upkeep.prunes.Last = prune
	if report.Triggered {
		c.upkeep.prunes.Triggered++
		c.upkeep.prunes.LastTriggered = prune
	}
}

func (c *Cache) debugMetadataPrunes() CacheDebugMetadataPrunes {
	c.upkeep.mu.Lock()
	defer c.upkeep.mu.Unlock()
	// Each recorded prune is replaced, never changed: sharing them is safe.
	return c.upkeep.prunes
}

// CacheDebugRetainedSaves counts the saves of the retained store since the
// engine started (SaveRetained): whether its window coalesces the requests
// (retainedSaveWindow), and what the saves cost.
type CacheDebugRetainedSaves struct {
	// Requests is how many saves were asked for, and Saves how many were
	// made (exact). A save answers every request made before it starts.
	Requests int64 `json:"requests"`
	Saves    int64 `json:"saves"`
	// NotReady is how many saves found a retained result in use and were
	// tried again (ErrPersistStateNotReady), and Failed how many failed
	// otherwise (exact).
	NotReady int64 `json:"not_ready"`
	Failed   int64 `json:"failed"`
	// TotalMS is the time spent saving, whatever came of it (exact).
	TotalMS float64 `json:"total_ms"`
	// Last is the last save made.
	Last *CacheDebugRetainedSave `json:"last,omitempty"`
}

// CacheDebugRetainedSave is what one save of the retained store did.
type CacheDebugRetainedSave struct {
	// At is when it started, and DurationMS how long it took (exact).
	At         time.Time `json:"at"`
	DurationMS float64   `json:"duration_ms"`
	// Roots is how many retained roots it saved, Entries how many entries
	// the store holds after it, and Written how many of them it wrote
	// (exact).
	Roots   int `json:"roots"`
	Entries int `json:"entries"`
	Written int `json:"written"`
}

// retainedSaveStats keeps what the retained store's saves did.
type retainedSaveStats struct {
	mu    sync.Mutex
	saves CacheDebugRetainedSaves
}

// noteSave records a save that started at began and ended with err, having
// saved snapshot when it succeeded.
func (rs *retainedStore) noteSave(began time.Time, snapshot *persistStateSnapshot, err error) {
	took := time.Since(began)
	rs.stats.mu.Lock()
	defer rs.stats.mu.Unlock()
	rs.stats.saves.TotalMS += durationMS(took)
	switch {
	case err == nil && snapshot != nil:
		rs.stats.saves.Saves++
		rs.stats.saves.Last = &CacheDebugRetainedSave{
			At:         began,
			DurationMS: durationMS(took),
			Roots:      len(snapshot.retainedRoots),
			Entries:    len(snapshot.next.entries),
			Written:    snapshot.written,
		}
	case errors.Is(err, ErrPersistStateNotReady):
		rs.stats.saves.NotReady++
	case err != nil:
		rs.stats.saves.Failed++
	}
}

// debugRetainedSaves returns what the retained store's saves did, or nil
// for a cache without one.
func (c *Cache) debugRetainedSaves() *CacheDebugRetainedSaves {
	rs := c.retained
	if rs == nil {
		return nil
	}
	rs.stats.mu.Lock()
	saves := rs.stats.saves
	rs.stats.mu.Unlock()
	saves.Requests = rs.requests.Load()
	return &saves
}

func durationMS(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}
