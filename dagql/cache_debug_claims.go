package dagql

import (
	"cmp"
	"context"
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
// ends. They count by the claimed result's field, which the API bounds, and
// under each field by the chain of callers that claimed it. Counting is off
// unless asked for, and costs one atomic load per new edge while it is off.

const (
	// maxClaimFields bounds the fields counted while counting is on: a
	// claim of any other field counts in CacheDebugClaimSites.OtherFields.
	maxClaimFields = 4096
	// maxClaimChains bounds the caller chains counted for one field: a
	// claim by any other chain counts in its field's OtherCallers.
	// maxReportedClaimChains is how many of those the snapshot lists, the
	// ones that claimed most; the rest count in OtherCallers too.
	maxClaimChains         = 16
	maxReportedClaimChains = 4
	// claimSiteCallers is how many callers outside the cache name a chain.
	claimSiteCallers = 4
)

// claimSites counts where new edges are claimed under a session's own scope,
// while on.
type claimSites struct {
	on          atomic.Bool
	mu          sync.Mutex
	fields      map[string]*claimField
	otherFields int64
}

// claimField counts the claims of one field, and by which caller chains.
type claimField struct {
	claims       int64
	chains       map[string]int64
	otherCallers int64
}

// CacheDebugClaimSites is where new edges were claimed under a session's own
// owner scope since counting was turned on.
type CacheDebugClaimSites struct {
	// Fields counts the claims of each field, the most claimed first.
	Fields []CacheDebugClaimField `json:"fields"`
	// OtherFields counts the claims of fields beyond the first MaxFields
	// (exact).
	OtherFields int64 `json:"other_fields"`
	MaxFields   int   `json:"max_fields"`
}

// CacheDebugClaimField counts the claims of results of one field.
type CacheDebugClaimField struct {
	// Field is the claimed result's "<Type>.<field>", and Claims how many
	// new edges claimed one (exact).
	Field  string `json:"field"`
	Claims int64  `json:"claims"`
	// Callers are the caller chains that claimed the most, at most
	// maxReportedClaimChains of them, and OtherCallers counts the claims
	// of every other chain (exact). Only the first maxClaimChains chains
	// seen for the field are counted apart: a chain seen after them counts
	// in OtherCallers whatever it claims.
	Callers      []CacheDebugClaimCallers `json:"callers"`
	OtherCallers int64                    `json:"other_callers"`
}

// CacheDebugClaimCallers counts the claims one caller chain made of a field.
type CacheDebugClaimCallers struct {
	// Callers is "<caller> <- <its caller> <- ...": the first callers
	// outside dagql. Claims counts its claims (exact).
	Callers string `json:"callers"`
	Claims  int64  `json:"claims"`
}

// SetClaimSites turns the counting of claim sites on or off. Either way it
// clears the counts: turning it off frees them.
func (c *Cache) SetClaimSites(on bool) {
	if c == nil {
		return
	}
	c.claimSites.mu.Lock()
	c.claimSites.fields = nil
	c.claimSites.otherFields = 0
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
	out := &CacheDebugClaimSites{
		Fields:      make([]CacheDebugClaimField, 0, len(c.claimSites.fields)),
		OtherFields: c.claimSites.otherFields,
		MaxFields:   maxClaimFields,
	}
	for name, field := range c.claimSites.fields {
		reported := CacheDebugClaimField{
			Field:        name,
			Claims:       field.claims,
			Callers:      make([]CacheDebugClaimCallers, 0, len(field.chains)),
			OtherCallers: field.otherCallers,
		}
		for chain, claims := range field.chains {
			reported.Callers = append(reported.Callers, CacheDebugClaimCallers{Callers: chain, Claims: claims})
		}
		slices.SortFunc(reported.Callers, func(a, b CacheDebugClaimCallers) int {
			return cmp.Or(cmp.Compare(b.Claims, a.Claims), cmp.Compare(a.Callers, b.Callers))
		})
		if len(reported.Callers) > maxReportedClaimChains {
			for _, rest := range reported.Callers[maxReportedClaimChains:] {
				reported.OtherCallers += rest.Claims
			}
			reported.Callers = reported.Callers[:maxReportedClaimChains:maxReportedClaimChains]
		}
		out.Fields = append(out.Fields, reported)
	}
	slices.SortFunc(out.Fields, func(a, b CacheDebugClaimField) int {
		return cmp.Or(cmp.Compare(b.Claims, a.Claims), cmp.Compare(a.Field, b.Field))
	})
	return out
}

// recordClaimSite counts the field and the callers of a new edge to shared
// claimed under a session's own scope, while counting is on. The caller holds
// sessionMu.
func (c *Cache) recordClaimSite(ctx context.Context, shared *sharedResult) {
	if !c.claimSites.on.Load() || ownerScope(ctx) != "" {
		return
	}
	var typeName, fieldName string
	if frame := shared.loadResultCall(); frame != nil {
		fieldName = frame.Field
		if frame.Type != nil {
			typeName = frame.Type.NamedType
		}
	}
	c.countClaim(typeName+"."+fieldName, claimCallers)
}

// countClaim counts a claim of the field named name by the caller chain that
// chain names, which it asks for only when the field is counted.
func (c *Cache) countClaim(name string, chain func() string) {
	c.claimSites.mu.Lock()
	defer c.claimSites.mu.Unlock()
	if !c.claimSites.on.Load() {
		return
	}
	field := c.claimSites.fields[name]
	if field == nil {
		if len(c.claimSites.fields) >= maxClaimFields {
			c.claimSites.otherFields++
			return
		}
		if c.claimSites.fields == nil {
			c.claimSites.fields = map[string]*claimField{}
		}
		field = &claimField{chains: map[string]int64{}}
		c.claimSites.fields[name] = field
	}
	field.claims++
	callers := chain()
	if _, counted := field.chains[callers]; !counted && len(field.chains) >= maxClaimChains {
		field.otherCallers++
		return
	}
	field.chains[callers]++
}

// claimCallers names the first claimSiteCallers callers of a claim outside
// dagql.
func claimCallers() string {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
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
	return strings.Join(path, " <- ")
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
