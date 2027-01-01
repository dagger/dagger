package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine"
)

// A plan made again at another commit runs as the function's module does,
// though no client of it exists: the client of its context is the one that
// made the call the plan answers. A module served under it is served to the
// calls of the plan alone, by the rule a client is served by, and the client
// is served nothing, nor does it learn of a module it served itself.
func TestAModuleServedUnderAPlanMadeAgainIsServedToThePlanAlone(t *testing.T) {
	t.Parallel()

	const (
		commit = "1111111111111111111111111111111111111111"
		other  = "2222222222222222222222222222222222222222"
	)
	sess := &daggerSession{sessionID: "session"}
	sess.state.Store(sessionStateInitialized)
	client := &clientRuntime{clientRecord: &clientRecord{
		clientID: "cli", daggerSession: sess,
		clientMetadata: &engine.ClientMetadata{ClientID: "cli", SessionID: "session"},
		metadataSealed: true, accepting: true,
	}, state: clientStateInitialized, lifecycleLeases: make(map[uint64]clientLifecycleLeaseRecord)}
	own := core.NewUserMod(sessionTestModuleResultWithGitSource(t, "own", "github.com/acme/own", commit))
	client.servedMods = core.NewSchemaBuilder(nil, []core.Mod{own}).ClientOwned()
	sess.clientRuntimes = map[string]*clientRuntime{"cli": client}
	installTestClientRecords(sess)
	srv := &Server{daggerSessions: map[string]*daggerSession{"session": sess}}

	scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "serve module plan test")
	require.NoError(t, err)
	t.Cleanup(scope.Lease().Release)
	clientCtx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)

	planDeps := core.NewSchemaBuilder(nil, []core.Mod{core.NewUserMod(sessionTestModuleResultWithGitSource(t, "dep", "github.com/acme/dep", commit))})
	newPlan := func() (*core.ActiveModuleCall, context.Context) {
		active := core.NewActiveModuleCall(sessionTestModuleResult(t, "caller"), planDeps)
		return active, core.WithActiveModuleCall(clientCtx, active)
	}
	names := func(deps *core.SchemaBuilder) []string {
		var names []string
		for _, mod := range deps.Mods() {
			names = append(names, mod.Name())
		}
		return names
	}
	sibling := sessionTestModuleResultWithGitSource(t, "sibling", "github.com/acme/sibling", commit)

	t.Run("served to the plan, not to the client", func(t *testing.T) {
		active, ctx := newPlan()
		require.NoError(t, srv.ServeModule(ctx, sibling, false, false))
		require.Equal(t, []string{"dep", "sibling"}, names(active.Deps()))
		require.Equal(t, []string{"own"}, names(client.servedMods), "the client of the call is served nothing")
		require.Empty(t, client.clientModuleNames, "and does not count the module as one it served")

		// serving it again, as a plan that makes the call twice does, is the
		// same module and serves it once
		require.NoError(t, srv.ServeModule(ctx, sibling, false, false))
		require.Equal(t, []string{"dep", "sibling"}, names(active.Deps()))
	})

	t.Run("a module of another plan is not served", func(t *testing.T) {
		active, _ := newPlan()
		require.Equal(t, []string{"dep"}, names(active.Deps()), "a plan starts from what the module is served")
	})

	t.Run("a module of the name of one served is a conflict, as it is for a client", func(t *testing.T) {
		active, ctx := newPlan()
		require.NoError(t, srv.ServeModule(ctx, sibling, false, false))
		before := active.Deps()

		impostor := sessionTestModuleResultWithGitSource(t, "sibling", "github.com/acme/impostor", other)
		err := srv.ServeModule(ctx, impostor, false, false)
		require.ErrorContains(t, err, "module sibling")
		require.ErrorContains(t, err, "already exists with different source")
		require.Same(t, before, active.Deps(), "a module that cannot be served leaves the plan as it was")

		// the client is refused the same, with the same words
		require.NoError(t, srv.ServeModule(clientCtx, sibling, false, false))
		clientErr := srv.ServeModule(clientCtx, impostor, false, false)
		require.EqualError(t, err, clientErr.Error())
	})

	t.Run("a module is not served with its dependencies", func(t *testing.T) {
		active, ctx := newPlan()
		before := active.Deps()
		err := srv.ServeModule(ctx, sessionTestModuleResultWithGitSource(t, "other", "github.com/acme/other", commit), true, false)
		require.ErrorContains(t, err, "serves no module with its dependencies")
		require.Same(t, before, active.Deps())
	})

	t.Run("its steps are no work of the function that made the call", func(t *testing.T) {
		client.fnCall = &core.FunctionCall{Name: "outer"}
		defer func() { client.fnCall = nil }()
		fnCall, err := srv.EnclosingFunctionCall(clientCtx)
		require.NoError(t, err)
		require.Same(t, client.fnCall, fnCall)

		_, ctx := newPlan()
		_, err = srv.EnclosingFunctionCall(ctx)
		require.ErrorIs(t, err, core.ErrNoCurrentFunctionCall)
	})

	t.Run("a client serving a module is served it, as it is without a plan", func(t *testing.T) {
		live := sessionTestModuleResultWithGitSource(t, "live", "github.com/acme/live", commit)
		require.NoError(t, srv.ServeModule(clientCtx, live, false, false))
		client.stateMu.Lock()
		defer client.stateMu.Unlock()
		require.Contains(t, names(client.servedMods), "live")
		require.Contains(t, client.clientModuleNames, "live")
	})
}
