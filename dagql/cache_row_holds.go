package dagql

import (
	"context"
	"errors"
	"slices"
)

// A row that takes parts from another keeps it (PartGateCell.keeps), so that
// the other stays its source past its expiry, and owns it as it owns a
// dependency (resultOwnershipChildrenLocked). That says nothing of what the row
// was computed from: a kept row is no dependency, so no record names it, and no
// walk of dependencies reaches it.
//
// It only saves work, so it is what gives way: a dependency or an offer that
// would close a circle of owners through what a row keeps is taken, and the row
// keeps that no longer (giveWayLocked).

// keepsLocked returns the rows res takes parts from. Requires egraphMu.
func (res *sharedResult) keepsLocked() []*sharedResult {
	if cell := res.partGate.Load(); cell != nil {
		return cell.keeps
	}
	return nil
}

// mayKeepLocked reports whether row can come to own source, to take parts from
// it: every session that may take row may use source, and source doesn't own
// row, as neither would then ever be collected. Requires egraphMu.
func (c *Cache) mayKeepLocked(row, source *sharedResult) bool {
	return requiresAll(row, source) && !c.ownsLocked(source, row)
}

// keepRowLocked has row keep source, which it takes parts from. The caller has
// found that it may (mayKeepLocked). Requires egraphMu for writing.
func (c *Cache) keepRowLocked(ctx context.Context, row, source *sharedResult) {
	if c.resultsByID[row.id] != row || c.resultsByID[source.id] != source || slices.Contains(row.keepsLocked(), source) {
		return
	}
	cell := row.partGateCell()
	cell.keeps = append(cell.keeps, source)
	source.partGateCell().kept++
	c.keepEdges++
	c.incrementIncomingOwnershipLocked(ctx, source)
}

// releaseKeptLocked is what follows once a row that kept kept does no longer.
// Requires egraphMu for writing; the caller collects what it returns.
func (c *Cache) releaseKeptLocked(ctx context.Context, kept *sharedResult, queue collectionQueue) (collectionQueue, error) {
	kept.partGateCell().kept--
	c.keepEdges--
	return c.decrementIncomingOwnershipLocked(ctx, kept, queue)
}

// unkeepRowLocked has row no longer keep kept, where it does. Requires
// egraphMu for writing; the caller collects what it returns.
func (c *Cache) unkeepRowLocked(ctx context.Context, row, kept *sharedResult, queue collectionQueue) (collectionQueue, error) {
	i := slices.Index(row.keepsLocked(), kept)
	if i < 0 {
		return queue, nil
	}
	cell := row.partGateCell()
	cell.keeps = slices.Delete(cell.keeps, i, i+1)
	return c.releaseKeptLocked(ctx, kept, queue)
}

// giveWayLocked has rows keep no longer what would close a circle of owners now
// that res has come to own deps: neither it nor res would ever be collected.
// Requires egraphMu for writing; the caller collects what it returns.
func (c *Cache) giveWayLocked(ctx context.Context, res *sharedResult, deps []*sharedResult) (queue collectionQueue, rerr error) {
	// No circle runs through a row that nothing owns, as a new one.
	if c.keepEdges == 0 || !res.ownedByRowLocked() {
		return nil, nil
	}
	// The first keep on a circle, from res on, is one of a row that res owns
	// otherwise.
	seen := map[*sharedResult]bool{res: true}
	for next := slices.Clone(deps); len(next) > 0; {
		row := next[len(next)-1]
		next = next[:len(next)-1]
		if row == nil || seen[row] {
			continue
		}
		seen[row] = true
		for child := range c.resultOwnershipChildrenLocked(row) {
			switch {
			case child.owner != nil:
				next = append(next, child.owner.deps...)
			case !child.kept:
				next = append(next, child.result)
			}
		}
		for _, kept := range slices.Clone(row.keepsLocked()) {
			if c.ownsLocked(kept, res) {
				var err error
				queue, err = c.unkeepRowLocked(ctx, row, kept, queue)
				rerr = errors.Join(rerr, err)
			}
		}
	}
	return queue, rerr
}

// ownedByRowLocked reports whether another row owns res. Requires egraphMu.
func (res *sharedResult) ownedByRowLocked() bool {
	cell := res.partGate.Load()
	return len(res.depParents) > 0 || cell != nil && cell.kept > 0 || res.offers != nil && len(res.offers.parents) > 0
}

// ownsLocked reports whether owned is from, or from owns it, directly or
// through what it owns. Requires egraphMu.
func (c *Cache) ownsLocked(from, owned *sharedResult) bool {
	seen := map[sharedResultID]bool{}
	queue := []*sharedResult{from}
	for len(queue) > 0 {
		row := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if row == nil || seen[row.id] {
			continue
		}
		if row == owned {
			return true
		}
		seen[row.id] = true
		for child := range c.resultOwnershipChildrenLocked(row) {
			if child.owner != nil {
				queue = append(queue, child.owner.deps...)
			} else {
				queue = append(queue, child.result)
			}
		}
	}
	return false
}

// dropRowHoldsLocked releases the rows row keeps. Requires egraphMu for
// writing; the caller collects what it returns.
func (c *Cache) dropRowHoldsLocked(ctx context.Context, row *sharedResult, queue collectionQueue) (collectionQueue, error) {
	cell := row.partGate.Load()
	if cell == nil {
		return queue, nil
	}
	var rerr error
	for _, kept := range cell.keeps {
		var err error
		queue, err = c.releaseKeptLocked(ctx, kept, queue)
		rerr = errors.Join(rerr, err)
	}
	cell.keeps = nil
	return queue, rerr
}
