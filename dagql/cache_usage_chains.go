package dagql

import (
	"context"
	"slices"

	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// snapshotChains resolves snapshot parent chains for usage passes.
//
// An owner lease retains its snapshot's whole parent chain, so a result's
// usage identities are that chain, not just its top snapshot. Otherwise the
// lower layers of an image, or the layers under a result whose own entry is
// gone, stay on disk without being counted anywhere. Shared layers are
// deduplicated by identity like any other shared snapshot, and the prune
// simulation only credits a layer once every result listing it is collected.
//
// A snapshot's chain never changes, so each pass reuses the parents and
// sorted chains the previous pass resolved, and keeps only the ones it
// visited: the carried maps stay bounded by the live snapshots instead of
// every snapshot ever seen. Rows on the same snapshot share its chain slice,
// which must not be modified. Lookups do I/O, so load runs outside E; expand
// only reads what the pass has resolved.
type snapshotChains struct {
	manager bkcache.SnapshotManager
	// knownParents and knownChains hold the previous pass's results and are
	// never written.
	knownParents map[string]string
	knownChains  map[string][]string
	// parents maps each snapshot this pass visited to its parent, "" for a
	// base snapshot.
	parents map[string]string
	// chains maps a snapshot to its sorted complete chain: itself and every
	// ancestor.
	chains map[string][]string
	// published reports that parents and chains were handed to later passes
	// and must no longer be written.
	published bool
}

type snapshotChainMemo struct {
	parents map[string]string
	chains  map[string][]string
}

func (c *Cache) newSnapshotChains() snapshotChains {
	c.usageSnapshotChainsMu.Lock()
	known := c.usageSnapshotChains
	c.usageSnapshotChainsMu.Unlock()
	return snapshotChains{
		manager:      c.snapshotManager,
		knownParents: known.parents,
		knownChains:  known.chains,
		parents:      make(map[string]string),
		chains:       make(map[string][]string),
	}
}

func (c *Cache) keepSnapshotChains(chains snapshotChains) {
	c.usageSnapshotChainsMu.Lock()
	c.usageSnapshotChains = snapshotChainMemo{parents: chains.parents, chains: chains.chains}
	c.usageSnapshotChainsMu.Unlock()
}

// load resolves the parent chain of each snapshot not already visited.
func (chains snapshotChains) load(ctx context.Context, snapshotIDs []string) {
	if chains.manager == nil {
		return
	}
	for _, id := range snapshotIDs {
		for id != "" {
			if _, visited := chains.parents[id]; visited {
				break
			}
			parent, known := chains.knownParents[id]
			if !known {
				var err error
				parent, err = chains.manager.SnapshotParent(ctx, id)
				if bkcache.IsNotFound(err) {
					// The snapshot is gone, so it retains nothing below it.
					parent, err = "", nil
				}
				if err != nil {
					// Leave the link unresolved: the chain stays incomplete
					// and the next pass retries.
					slog.Warn("failed to resolve snapshot parent for cache usage", "snapshotID", id, "err", err)
					break
				}
			}
			chains.parents[id] = parent
			id = parent
		}
	}
}

// chain returns the snapshot's sorted complete chain, or false if some link
// in it is unresolved.
func (chains snapshotChains) chain(id string) ([]string, bool) {
	if chain, ok := chains.chains[id]; ok {
		return chain, true
	}
	if chains.published {
		return chains.uncachedChain(id)
	}
	if chain, ok := chains.knownChains[id]; ok {
		// Still mark every link visited, so the next pass keeps the parents
		// a new snapshot on top of this chain would need.
		complete := true
		for _, link := range chain {
			parent, ok := chains.parents[link]
			if !ok {
				parent, ok = chains.knownParents[link]
			}
			if !ok {
				complete = false
				break
			}
			chains.parents[link] = parent
		}
		if complete {
			chains.chains[id] = chain
			return chain, true
		}
	}
	chain, ok := chains.uncachedChain(id)
	if ok {
		chains.chains[id] = chain
	}
	return chain, ok
}

// uncachedChain assembles the snapshot's sorted chain from this pass's
// parents without writing anything.
func (chains snapshotChains) uncachedChain(id string) ([]string, bool) {
	var chain []string
	for link := id; link != ""; {
		parent, resolved := chains.parents[link]
		if !resolved {
			return nil, false
		}
		chain = append(chain, link)
		link = parent
	}
	slices.Sort(chain)
	return chain, true
}

// expand returns the snapshots plus every ancestor, sorted and deduplicated.
// incomplete reports that some link in the chains is unresolved, so the
// result may not list every snapshot retained.
func (chains snapshotChains) expand(snapshotIDs []string) (expanded []string, incomplete bool) {
	if len(snapshotIDs) == 0 || chains.manager == nil {
		return snapshotIDs, false
	}
	if len(snapshotIDs) == 1 {
		chain, ok := chains.chain(snapshotIDs[0])
		if !ok {
			return snapshotIDs, true
		}
		return chain, false
	}
	for _, id := range snapshotIDs {
		chain, ok := chains.chain(id)
		if !ok {
			return snapshotIDs, true
		}
		expanded = append(expanded, chain...)
	}
	slices.Sort(expanded)
	return slices.Compact(expanded), false
}

// usageChainsView returns the chains the latest usage pass resolved, for a
// reader under E. It never resolves or caches anything: a snapshot that pass
// did not visit reports an incomplete chain.
func (c *Cache) usageChainsView() snapshotChains {
	c.usageSnapshotChainsMu.Lock()
	known := c.usageSnapshotChains
	c.usageSnapshotChainsMu.Unlock()
	return snapshotChains{
		manager:   c.snapshotManager,
		parents:   known.parents,
		chains:    known.chains,
		published: true,
	}
}
