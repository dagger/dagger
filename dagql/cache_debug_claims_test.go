package dagql

import (
	"fmt"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func claimSitesTotal(sites *CacheDebugClaimSites) int64 {
	total := sites.Other
	for _, n := range sites.Sites {
		total += n
	}
	return total
}

func TestClaimSitesAreOffByDefault(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	s.call(ctx, "off", "", "own", false)
	s.call(ctx, "off", "step", "scoped", false)

	assert.Assert(t, s.c.DebugOwnership().ClaimSites == nil)
	s.c.claimSites.mu.Lock()
	defer s.c.claimSites.mu.Unlock()
	assert.Equal(t, len(s.c.claimSites.counts), 0)
	assert.Equal(t, s.c.claimSites.other, int64(0))
}

func TestClaimSitesCountNewSessionEdgesUpToTheCap(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "sites"
	s.c.SetClaimSites(true)

	s.call(ctx, session, "", "own", false)
	// A second claim adds no edge, and a scope's claims are released with
	// the scope: neither counts.
	s.call(ctx, session, "", "own", false)
	s.call(ctx, session, "step", "scoped", false)
	sites := s.c.DebugOwnership().ClaimSites
	assert.Assert(t, sites != nil)
	assert.Equal(t, len(sites.Sites), 1)
	assert.Equal(t, claimSitesTotal(sites), int64(1))
	for site, n := range sites.Sites {
		assert.Assert(t, strings.HasPrefix(site, "Int.own <- "), site)
		assert.Equal(t, n, int64(1))
	}

	// The claims of fields past the cap count as other.
	const past = 5
	for i := range maxClaimSites + past {
		s.call(ctx, session, "", fmt.Sprintf("field-%d", i), false)
	}
	sites = s.c.DebugOwnership().ClaimSites
	assert.Equal(t, len(sites.Sites), maxClaimSites)
	assert.Equal(t, sites.Other, int64(past+1))
	assert.Equal(t, claimSitesTotal(sites), int64(maxClaimSites+past+1))
	assert.Equal(t, sites.MaxSites, maxClaimSites)

	// Off clears the counts and stops counting.
	s.c.SetClaimSites(false)
	s.call(ctx, session, "", "after", false)
	assert.Assert(t, s.c.DebugOwnership().ClaimSites == nil)
	s.c.claimSites.mu.Lock()
	assert.Equal(t, len(s.c.claimSites.counts), 0)
	s.c.claimSites.mu.Unlock()

	// On again starts from nothing.
	s.c.SetClaimSites(true)
	assert.Equal(t, claimSitesTotal(s.c.DebugOwnership().ClaimSites), int64(0))
}

func TestOwnershipListsOwnerScopesUpToTheCap(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "scopes"
	const scopes = maxListedOwnerScopes + 3
	for i := range scopes {
		s.call(ctx, session, fmt.Sprintf("scope-%02d", i), fmt.Sprintf("only-%d", i), false)
	}
	s.call(ctx, session, "scope-07", "more", false)
	s.call(ctx, session, "scope-07", "most", false)
	s.call(ctx, session, "scope-03", "more", false)
	unpin := s.c.PinOwnerScope(WithOwnerScope(ctx, "scope-03"), session)
	defer unpin()
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "scope-03"))

	ownership := s.c.DebugOwnership()
	assert.Equal(t, len(ownership.Sessions), 1)
	got := ownership.Sessions[0]
	assert.Equal(t, got.OwnerScopes, scopes)
	assert.Equal(t, len(got.OwnerScopeList), maxListedOwnerScopes)
	assert.Equal(t, got.OwnerScopesNotListed, 3)
	assert.DeepEqual(t, got.OwnerScopeList[0], CacheDebugOwnerScope{Scope: "scope-07", Edges: 3})
	assert.DeepEqual(t, got.OwnerScopeList[1], CacheDebugOwnerScope{Scope: "scope-03", Edges: 2, Pins: 1, ReleasePending: true})
	assert.DeepEqual(t, got.OwnerScopeList[2], CacheDebugOwnerScope{Scope: "scope-00", Edges: 1})
}
