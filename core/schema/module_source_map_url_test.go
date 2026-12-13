package schema

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A source map is the same at every commit of its module, so its url, which
// names the commit, is resolved when it is selected, from the module of that
// name that the caller has loaded, and is keyed by that module's repository and
// commit. The same source map answers each commit with its own link.
func TestSourceMapURLFollowsTheModuleTheCallerLoaded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "source-map-url", SessionID: "source-map-url"})
	server := &currentTypeDefsTestServer{}
	root := core.NewRoot(server)
	ctx = core.ContextWithQuery(ctx, root)
	base, err := NewCoreSchemaBase(ctx, server)
	require.NoError(t, err)
	dag, err := base.Fork(ctx, root, "")
	require.NoError(t, err)

	var sourceMap dagql.ObjectResult[*core.SourceMap]
	require.NoError(t, dag.Select(ctx, dag.Root(), &sourceMap, dagql.Selector{Field: "sourceMap", Args: []dagql.NamedInput{
		{Name: "module", Value: dagql.Opt(dagql.String("demo"))},
		{Name: "filename", Value: dagql.String("mod/main.go")},
		{Name: "line", Value: dagql.Int(3)},
		{Name: "column", Value: dagql.Int(1)},
	}}))

	n := 0
	module := func(name string, src *core.ModuleSource, deps ...core.Mod) core.Mod {
		t.Helper()
		n++
		srcRes := attachDefinitionTestResult(t, ctx, cache, dag, "source-map-url", "source-"+name+string(rune('a'+n)), src)
		mod := &core.Module{NameField: name, Source: dagql.NonNull(srcRes), Deps: core.NewSchemaBuilder(root, deps)}
		return core.NewUserMod(attachDefinitionTestResult(t, ctx, cache, dag, "source-map-url", "module-"+name+string(rune('a'+n)), mod))
	}
	gitAt := func(repo, commit string) *core.ModuleSource {
		return &core.ModuleSource{
			Kind: core.ModuleSourceKindGit,
			Git:  &core.GitModuleSource{HTMLRepoURL: "https://github.com/acme/" + repo, Commit: commit},
		}
	}
	urlWhenServed := func(mods ...core.Mod) string {
		t.Helper()
		server.deps = core.NewSchemaBuilder(root, mods)
		var url dagql.String
		require.NoError(t, dag.Select(ctx, sourceMap, &url, dagql.Selector{Field: "url"}))
		return string(url)
	}

	require.Equal(t, "https://github.com/acme/demo/tree/c1/mod/main.go#L3",
		urlWhenServed(module("demo", gitAt("demo", "c1"))))
	require.Equal(t, "https://github.com/acme/demo/tree/c2/mod/main.go#L3",
		urlWhenServed(module("demo", gitAt("demo", "c2"))),
		"the same source map links to the commit the caller loaded")
	require.Equal(t, "https://github.com/acme/demo/tree/c1/mod/main.go#L3",
		urlWhenServed(module("demo", gitAt("demo", "c1"))),
		"the first commit's link answers again")
	require.Equal(t, "https://github.com/acme/fork/tree/c1/mod/main.go#L3",
		urlWhenServed(module("demo", gitAt("fork", "c1"))),
		"the repository is part of the key")

	// A dependency of a served module is found, and the module closest to the
	// caller wins when two share a name.
	dep := module("demo", gitAt("demo", "c3"))
	require.Equal(t, "https://github.com/acme/demo/tree/c3/mod/main.go#L3",
		urlWhenServed(module("app", gitAt("app", "a1"), dep)))
	require.Equal(t, "https://github.com/acme/demo/tree/c4/mod/main.go#L3",
		urlWhenServed(module("app", gitAt("app", "a1"), dep), module("demo", gitAt("demo", "c4"))))

	// A source map the engine made up points into no file, so it has no link,
	// whatever module it names.
	var madeUp dagql.ObjectResult[*core.SourceMap]
	require.NoError(t, dag.Select(ctx, dag.Root(), &madeUp, dagql.Selector{Field: "sourceMap", Args: []dagql.NamedInput{
		{Name: "module", Value: dagql.Opt(dagql.String("demo"))},
		{Name: "filename", Value: dagql.String("")},
		{Name: "line", Value: dagql.Int(0)},
		{Name: "column", Value: dagql.Int(0)},
	}}))
	server.deps = core.NewSchemaBuilder(root, []core.Mod{module("demo", gitAt("demo", "c1"))})
	var madeUpURL dagql.String
	require.NoError(t, dag.Select(ctx, madeUp, &madeUpURL, dagql.Selector{Field: "url"}))
	require.Equal(t, dagql.String(""), madeUpURL, "a source map with no file has no link, though its module is served from git")

	// There is no link for a module that is not loaded from git, for one that
	// is not served to the caller, or when nothing is served.
	require.Equal(t, "", urlWhenServed(module("demo", &core.ModuleSource{Kind: core.ModuleSourceKindLocal})))
	require.Equal(t, "", urlWhenServed(module("other", gitAt("other", "o1"))))
	require.Equal(t, "", urlWhenServed())
}
