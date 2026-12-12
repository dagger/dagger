package dagql

import (
	"fmt"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// claimFieldOf returns the counts of the field named name, and whether it is
// counted apart.
func claimFieldOf(sites *CacheDebugClaimSites, name string) (CacheDebugClaimField, bool) {
	for _, field := range sites.Fields {
		if field.Field == name {
			return field, true
		}
	}
	return CacheDebugClaimField{}, false
}

func TestClaimSitesAreOffByDefault(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	s.call(ctx, "off", "", "own", false)
	s.call(ctx, "off", "step", "scoped", false)

	assert.Assert(t, s.c.DebugOwnership().ClaimSites == nil)
	s.c.claimSites.mu.Lock()
	defer s.c.claimSites.mu.Unlock()
	assert.Equal(t, len(s.c.claimSites.fields), 0)
	assert.Equal(t, s.c.claimSites.otherFields, int64(0))
}

func TestClaimSitesCountNewSessionEdgesByField(t *testing.T) {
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
	assert.Equal(t, len(sites.Fields), 1)
	own := sites.Fields[0]
	assert.Equal(t, own.Field, "Int.own")
	assert.Equal(t, own.Claims, int64(1))
	assert.Equal(t, len(own.Callers), 1)
	assert.Equal(t, own.Callers[0].Claims, int64(1))
	assert.Assert(t, strings.Contains(own.Callers[0].Callers, "testing.tRunner"), own.Callers[0].Callers)
	assert.Equal(t, own.OtherCallers, int64(0))

	// A field claimed after hundreds of others is still counted apart.
	for i := range 300 {
		s.call(ctx, session, "", fmt.Sprintf("field-%d", i), false)
	}
	s.call(ctx, session, "", "late", false)
	sites = s.c.DebugOwnership().ClaimSites
	assert.Equal(t, len(sites.Fields), 302)
	assert.Equal(t, sites.OtherFields, int64(0))
	late, counted := claimFieldOf(sites, "Int.late")
	assert.Assert(t, counted)
	assert.Equal(t, late.Claims, int64(1))

	// Off clears the counts and stops counting.
	s.c.SetClaimSites(false)
	s.call(ctx, session, "", "after", false)
	assert.Assert(t, s.c.DebugOwnership().ClaimSites == nil)
	s.c.claimSites.mu.Lock()
	assert.Equal(t, len(s.c.claimSites.fields), 0)
	s.c.claimSites.mu.Unlock()

	// On again starts from nothing.
	s.c.SetClaimSites(true)
	assert.Equal(t, len(s.c.DebugOwnership().ClaimSites.Fields), 0)
}

func TestClaimSitesKeepTheTopCallersOfEachField(t *testing.T) {
	s := newOwnerScopeTest(t)
	s.c.SetClaimSites(true)
	claim := func(field, chain string, times int) {
		for range times {
			s.c.countClaim(field, func() string { return chain })
		}
	}

	claim("Small.field", "only", 1)
	// The first maxClaimChains chains are counted apart; the ones that
	// claimed most are listed, and every other claim is OtherCallers'.
	for i := range maxClaimChains {
		claim("Big.field", fmt.Sprintf("chain-%02d", i), 1)
	}
	claim("Big.field", "late-chain", 7)
	for i := 10; i < 10+maxReportedClaimChains; i++ {
		claim("Big.field", fmt.Sprintf("chain-%02d", i), 4)
	}

	sites := s.c.DebugOwnership().ClaimSites
	assert.Equal(t, len(sites.Fields), 2)
	big := sites.Fields[0]
	assert.Equal(t, big.Field, "Big.field", "the most claimed field comes first")
	total := int64(maxClaimChains + 7 + 4*maxReportedClaimChains)
	assert.Equal(t, big.Claims, total)
	assert.Equal(t, len(big.Callers), maxReportedClaimChains)
	listed := int64(0)
	for i, callers := range big.Callers {
		assert.Equal(t, callers.Callers, fmt.Sprintf("chain-%02d", 10+i))
		assert.Equal(t, callers.Claims, int64(5))
		listed += callers.Claims
	}
	assert.Equal(t, big.OtherCallers, total-listed)
	assert.Equal(t, sites.Fields[1].Field, "Small.field")

	// Past maxClaimFields fields, a new field counts in OtherFields.
	for i := len(sites.Fields); i < maxClaimFields; i++ {
		claim(fmt.Sprintf("Filler.field%d", i), "filler", 1)
	}
	claim("Over.field", "over", 2)
	claim("Big.field", "chain-10", 1)
	sites = s.c.DebugOwnership().ClaimSites
	assert.Equal(t, len(sites.Fields), maxClaimFields)
	assert.Equal(t, sites.OtherFields, int64(2))
	assert.Equal(t, sites.MaxFields, maxClaimFields)
	assert.Equal(t, sites.Fields[0].Claims, total+1, "a counted field still counts")
	_, counted := claimFieldOf(sites, "Over.field")
	assert.Assert(t, !counted)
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
