package daggercmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

// A refresh pass reads under a scope of its own. The scope behind what the
// UI shows stays until a later pass has replaced what it shows, and for one
// pass more; every other scope is released by the next pass.
func TestUIRefreshScopes(t *testing.T) {
	var scopes uiRefreshScopes
	begin := func() (context.Context, string, []string) {
		ctx := scopes.begin(context.Background())
		scope := engine.RequestResultScopeFromContext(ctx)
		require.NotEmpty(t, scope.Claim)
		return ctx, scope.Claim, scope.Release
	}

	first, firstScope, release := begin()
	require.Empty(t, release)
	scopes.changes.publish(first)
	scopes.agentVar.publish(first)

	// A pass that publishes nothing keeps what the first published.
	_, idleScope, release := begin()
	require.Empty(t, release)

	second, secondScope, release := begin()
	require.Equal(t, []string{idleScope}, release, "nothing shown names what the idle pass read")
	scopes.changes.publish(second)

	// The Changes bubble was replaced, $agent was not: the first pass's
	// scope still backs it.
	third, thirdScope, release := begin()
	require.Empty(t, release)
	scopes.changes.publish(third)
	scopes.agentVar.publish(third)

	// Replaced a pass ago: kept for a use that began before the replacement.
	fourth, _, release := begin()
	require.Empty(t, release)
	scopes.changes.publish(fourth)
	scopes.agentVar.publish(fourth)

	_, _, release = begin()
	require.Equal(t, []string{firstScope, secondScope}, release)
	require.NotContains(t, release, thirdScope)

	// What is published outside a pass is held by the session: no scope
	// backs it, and those of the passes before go in turn.
	scopes.changes.publish(context.Background())
	scopes.agentVar.publish(context.Background())
	_, _, release = begin()
	require.Contains(t, release, thirdScope)
}
