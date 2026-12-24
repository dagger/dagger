package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// A caller's load holds the module of a plan's implementation as its own
// module, as a dependency of it, or not at all. A run goes through that module
// only when it is the one such module with its context, and the plan's own
// module in every other case.
func TestModuleInLoad(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	dag := newCoreDagqlServerForTest(t, root)
	server.dag = dag
	ctx = dagql.ContextWithCache(ContextWithQuery(ctx, root), cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "load-client", SessionID: "load-session"})
	installModuleObjectTestModuleClass(dag)
	// Model the production implementation scope: modules of one implementation
	// share a content identity, whichever load they are in.
	dagql.Fields[*Module]{
		dagql.NodeFunc("_implementationScoped", func(ctx context.Context, self dagql.ObjectResult[*Module], _ struct{}) (dagql.ObjectResult[*Module], error) {
			res, err := dagql.NewObjectResultForCurrentCall(ctx, dag, self.Self().Clone())
			if err != nil {
				return res, err
			}
			return res.WithContentDigest(ctx, digest.FromString(self.Self().Description))
		}),
	}.Install(dag)
	source := func(name string) dagql.ObjectResult[*ModuleSource] {
		return newTypeDefAttachedResult(t, ctx, cache, dag, "source-"+name, &ModuleSource{Kind: ModuleSourceKindDir})
	}
	// module is a load's module of an implementation, with the context it reads
	// its +defaultPath arguments from, and the modules it depends on.
	module := func(recipe, implementation, contextName string, deps ...dagql.ObjectResult[*Module]) dagql.ObjectResult[*Module] {
		var mods []Mod
		for _, dep := range deps {
			mods = append(mods, NewUserMod(dep))
		}
		mod := &Module{
			NameField: "Test", OriginalName: "Test", Description: implementation,
			Source: dagql.NonNull(source(recipe)),
			Deps:   NewSchemaBuilder(root, mods),
		}
		if contextName != "" {
			mod.ContextSource = dagql.NonNull(source("context-" + contextName))
		}
		return newTypeDefAttachedResult(t, ctx, cache, dag, recipe, mod)
	}
	find := func(load, want dagql.ObjectResult[*Module]) (dagql.ObjectResult[*Module], bool) {
		got, found, err := moduleInLoad(ctx, load, want)
		require.NoError(t, err)
		return got, found
	}

	planned := module("planned-dep", "dep", "head")

	t.Run("the load's own module", func(t *testing.T) {
		own := module("own", "dep", "live")
		got, found := find(own, planned)
		require.True(t, found)
		require.Equal(t, resultID(t, own), resultID(t, got))
	})

	t.Run("a dependency, however deep", func(t *testing.T) {
		dep := module("deep-dep", "dep", "live")
		middle := module("deep-middle", "middle", "live", dep)
		got, found := find(module("deep-root", "root", "live", middle), planned)
		require.True(t, found)
		require.Equal(t, resultID(t, dep), resultID(t, got))
	})

	t.Run("none of the implementation", func(t *testing.T) {
		other := module("other-dep", "another-dep", "live")
		_, found := find(module("other-root", "root", "live", other), planned)
		require.False(t, found)
	})

	t.Run("two of the implementation with one context", func(t *testing.T) {
		first, second := module("same-first", "dep", "live"), module("same-second", "dep", "live")
		got, found := find(module("same-root", "root", "live", first, second), planned)
		require.True(t, found, "the one source pinned twice is not ambiguous")
		require.Equal(t, resultID(t, first), resultID(t, got))
	})

	t.Run("two of the implementation with two contexts", func(t *testing.T) {
		first, second := module("apart-first", "dep", "live"), module("apart-second", "dep", "elsewhere")
		_, found := find(module("apart-root", "root", "live", first, second), planned)
		require.False(t, found, "either would read the other's files")
	})
}
