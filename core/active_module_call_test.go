package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

func servedNames(deps *SchemaBuilder) []string {
	var names []string
	for _, mod := range deps.Mods() {
		names = append(names, mod.Name())
	}
	slices.Sort(names)
	return names
}

// A plan is made again once for each candidate commit, and the steps of one
// plan serve modules to the calls that follow them. What the steps of one plan
// serve is not what the next plan starts from: each use of the context a plan
// is made again in has an ActiveModuleCall of its own, serving the module's own
// dependencies.
func TestEachReplayOfAPlanStartsFromTheModulesOwnDeps(t *testing.T) {
	t.Parallel()
	own := NewSchemaBuilder(nil, []Mod{&memoTestMod{name: "dep"}})
	replay := ReplayContext(dagql.ObjectResult[*Module]{}, own)

	first, ok := ActiveModuleCallFromContext(replay(t.Context()))
	require.True(t, ok)
	second, ok := ActiveModuleCallFromContext(replay(t.Context()))
	require.True(t, ok)
	require.NotSame(t, first, second, "each use of the context is a replay of its own")
	require.Same(t, own, first.Deps())
	require.Same(t, own, second.Deps())

	// a step of the first plan serves a module
	sibling := &memoTestMod{name: "sibling"}
	require.NoError(t, first.UpdateDeps(func(deps *SchemaBuilder) (*SchemaBuilder, error) {
		return deps.With(sibling, InstallOpts{}), nil
	}))
	require.Equal(t, []string{"dep", "sibling"}, servedNames(first.Deps()))
	require.Same(t, own, second.Deps(), "the other plan is served the module's own dependencies")
	require.Equal(t, []string{"dep"}, servedNames(own), "the module's own dependencies are served nothing")

	// a plan made again after it starts from the module's own as well
	third, ok := ActiveModuleCallFromContext(replay(t.Context()))
	require.True(t, ok)
	require.Same(t, own, third.Deps())
}

// A step that fails to serve a module leaves the plan with the modules it was
// served.
func TestAPlanKeepsItsServedModulesWhenAStepFailsToServe(t *testing.T) {
	t.Parallel()
	own := NewSchemaBuilder(nil, []Mod{&memoTestMod{name: "dep"}})
	active := NewActiveModuleCall(dagql.ObjectResult[*Module]{}, own)

	err := active.UpdateDeps(func(*SchemaBuilder) (*SchemaBuilder, error) {
		return nil, errors.New("conflict")
	})
	require.EqualError(t, err, "conflict")
	require.Same(t, own, active.Deps())
}

// The context of a replay is shared by every call that runs in it, so two calls
// that serve a module at once both serve it, whatever each takes to decide what
// it serves.
func TestCallsThatServeAtOnceAreAllServed(t *testing.T) {
	t.Parallel()
	active := NewActiveModuleCall(dagql.ObjectResult[*Module]{}, NewSchemaBuilder(nil, nil))

	const serves = 64
	errs := make([]error, serves)
	var wg sync.WaitGroup
	for i := range serves {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mod := &memoTestMod{name: fmt.Sprintf("mod-%02d", i)}
			errs[i] = active.UpdateDeps(func(deps *SchemaBuilder) (*SchemaBuilder, error) {
				time.Sleep(time.Millisecond)
				return deps.With(mod, InstallOpts{}), nil
			})
		}()
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	require.Len(t, active.Deps().Mods(), serves)
}

// The client that a plan opens for its calls has no host, runs nothing that a module
// declares, and is lent no credentials for a module's dependencies, whichever client its
// work goes on as. The client that calls the function, which makes the plan's other steps
// again, has what it has for any call.
func TestTheClientOfAPlanIsRefusedWhatItDoesNotHave(t *testing.T) {
	t.Parallel()
	as := func(ctx context.Context, id string) context.Context {
		return engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: id, SessionID: "session"})
	}
	caller := as(t.Context(), "caller")
	replay := ReplayContext(dagql.ObjectResult[*Module]{}, NewSchemaBuilder(nil, nil))(caller)
	own, err := withPlanClient(as(replay, "plan"))
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		refused bool
	}{
		{"no plan", caller, false},
		{"a step that the caller makes again", replay, false},
		{"a step that the plan's client makes again", own, true},
		{"work of such a step as another client", as(own, "caller"), true},
	} {
		err := RefusePlanClient(tc.ctx, "it reads a host")
		require.Equal(t, tc.refused, err != nil, tc.name)
		if tc.refused {
			require.ErrorContains(t, err, "it reads a host", tc.name)
		}
		require.Equal(t, !tc.refused, IsModuleDependencyResolution(WithModuleDependencyResolution(tc.ctx)), tc.name)
	}
	require.NoError(t, RefusePlanClient(WithBuiltinSDK(own), "it is the engine's own"))
	require.False(t, IsModuleDependencyResolution(WithModuleDependencyResolution(WithBuiltinSDK(own))))
}
