package dagql

import (
	"cmp"
	"context"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// A session holds what it claims under its own owner scope until it ends
// (WithOwnerScope): in a long session, what such claims hold only grows. The
// claim sites count, while the debug server asks for it, where those claims
// are made, to name the calls that leave a session holding results until it
// ends. Counting is off unless asked for, and costs one atomic load per new
// edge while it is off.

// maxClaimSites bounds the distinct sites counted while counting is on: a
// claim at any other site counts in CacheDebugClaimSites.Other.
const maxClaimSites = 256

// claimSiteCallers is how many callers outside the cache name a site.
const claimSiteCallers = 4

// claimSites counts where new edges are claimed under a session's own scope,
// while on.
type claimSites struct {
	on     atomic.Bool
	mu     sync.Mutex
	counts map[string]int64
	other  int64
}

// CacheDebugClaimSites is where new edges were claimed under a session's own
// owner scope since counting was turned on.
type CacheDebugClaimSites struct {
	// Sites counts the new edges claimed at each site (exact), keyed
	// "<Type>.<field> <- <caller> <- ...": the claimed result's field and
	// the first callers outside dagql.
	Sites map[string]int64 `json:"sites"`
	// Other counts the new edges claimed at sites beyond the first
	// MaxSites (exact).
	Other    int64 `json:"other"`
	MaxSites int   `json:"max_sites"`
}

// SetClaimSites turns the counting of claim sites on or off. Either way it
// clears the counts: turning it off frees them.
func (c *Cache) SetClaimSites(on bool) {
	if c == nil {
		return
	}
	c.claimSites.mu.Lock()
	c.claimSites.counts = nil
	c.claimSites.other = 0
	c.claimSites.on.Store(on)
	c.claimSites.mu.Unlock()
}

// debugClaimSites returns the claim site counts, or nil while counting is
// off.
func (c *Cache) debugClaimSites() *CacheDebugClaimSites {
	c.claimSites.mu.Lock()
	defer c.claimSites.mu.Unlock()
	if !c.claimSites.on.Load() {
		return nil
	}
	return &CacheDebugClaimSites{
		Sites:    maps.Clone(c.claimSites.counts),
		Other:    c.claimSites.other,
		MaxSites: maxClaimSites,
	}
}

// recordClaimSite counts the site of a new edge to shared claimed under a
// session's own scope, while counting is on. The caller holds sessionMu.
func (c *Cache) recordClaimSite(ctx context.Context, shared *sharedResult) {
	if !c.claimSites.on.Load() || ownerScope(ctx) != "" {
		return
	}
	var typeName, field string
	if frame := shared.loadResultCall(); frame != nil {
		field = frame.Field
		if frame.Type != nil {
			typeName = frame.Type.NamedType
		}
	}
	var pcs [64]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	path := make([]string, 0, claimSiteCallers)
	for {
		f, more := frames.Next()
		name := f.Function
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		if !strings.HasPrefix(name, "dagql.") && !strings.HasPrefix(name, "sync.") && !strings.HasPrefix(name, "runtime.") {
			path = append(path, name)
			if len(path) == claimSiteCallers {
				break
			}
		}
		if !more {
			break
		}
	}
	key := typeName + "." + field + " <- " + strings.Join(path, " <- ")
	c.claimSites.mu.Lock()
	defer c.claimSites.mu.Unlock()
	if !c.claimSites.on.Load() {
		return
	}
	if _, known := c.claimSites.counts[key]; !known && len(c.claimSites.counts) >= maxClaimSites {
		c.claimSites.other++
		return
	}
	if c.claimSites.counts == nil {
		c.claimSites.counts = map[string]int64{}
	}
	c.claimSites.counts[key]++
}

// maxListedOwnerScopes bounds the owner scopes the ownership snapshot lists
// for one session: those holding the most edges.
const maxListedOwnerScopes = 20

// CacheDebugOwnerScope is one of a session's owner scopes other than its
// own.
type CacheDebugOwnerScope struct {
	Scope string `json:"scope"`
	// Edges is how many edges the scope holds (exact).
	Edges int `json:"edges"`
	// Pins is how much work outliving its starter runs under the scope
	// (PinOwnerScope), and ReleasePending whether a release of the scope
	// waits for it.
	Pins           int  `json:"pins"`
	ReleasePending bool `json:"release_pending"`
}

// debugOwnerScopesLocked lists the session's owner scopes other than its
// own, the ones holding the most edges first, at most maxListedOwnerScopes
// of them, and says how many it left out. The caller holds sessionMu.
func (c *Cache) debugOwnerScopesLocked(sessionID string) ([]CacheDebugOwnerScope, int) {
	scopes := c.sessionScopedResultIDs[sessionID]
	if len(scopes) == 0 {
		return nil, 0
	}
	out := make([]CacheDebugOwnerScope, 0, len(scopes))
	for scope, edges := range scopes {
		listed := CacheDebugOwnerScope{Scope: scope, Edges: len(edges)}
		if pin := c.sessionScopePins[sessionID][scope]; pin != nil {
			listed.Pins, listed.ReleasePending = pin.count, pin.releasePending
		}
		out = append(out, listed)
	}
	slices.SortFunc(out, func(a, b CacheDebugOwnerScope) int {
		return cmp.Or(cmp.Compare(b.Edges, a.Edges), cmp.Compare(a.Scope, b.Scope))
	})
	if len(out) <= maxListedOwnerScopes {
		return out, 0
	}
	return out[:maxListedOwnerScopes:maxListedOwnerScopes], len(out) - maxListedOwnerScopes
}
