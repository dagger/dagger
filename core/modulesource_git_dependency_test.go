package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// A local dependency of a Git module must be loaded in the same ref form as
// its parent. Runs the real resolver and captures the ref it loads.
func TestGitLocalDependencyPreservesSelector(t *testing.T) {
	type sourceArgs struct {
		RefString     string
		RefPin        string
		DisableFindUp bool
	}
	for _, tc := range []struct {
		name     string
		selector gitref.SelectorType
		version  string
		want     string
	}{
		{"explicit Git URL", gitref.GitRefSelector, "main", "https://git.example.org/team/sub/project.git#main:ci/dep"},
		{"literal version-shaped Git ref", gitref.GitRefSelector, "v1.2", "https://git.example.org/team/sub/project.git#v1.2:ci/dep"},
		{"legacy module version", gitref.ModuleVersionSelector, "main", "https://git.example.org/team/sub/project.git/ci/dep@main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := &Query{}
			ctx := ContextWithQuery(t.Context(), root)
			ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "dependency-test", SessionID: "dependency-test"})
			cache, err := dagql.NewCache(ctx, "", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			ctx = dagql.ContextWithCache(ctx, cache)
			dag := newCoreDagqlServerForTest(t, root)
			dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
			var loadedArgs sourceArgs
			dagql.Fields[*Query]{
				dagql.Func("moduleSource", func(_ context.Context, _ *Query, args sourceArgs) (*ModuleSource, error) {
					loadedArgs = args
					return &ModuleSource{ModuleName: "dep"}, nil
				}),
			}.Install(dag)
			parent := &ModuleSource{
				Kind:              ModuleSourceKindGit,
				ModuleName:        "parent",
				SourceRootSubpath: "ci",
				Git: &GitModuleSource{
					CloneRef: "https://git.example.org/team/sub/project.git",
					Version:  tc.version,
					Commit:   "resolved-commit",
					Selector: tc.selector,
				},
			}
			_, err = ResolveDepToSource(ctx, nil, dag, parent, "./dep", "", "")
			require.NoError(t, err)
			require.Equal(t, tc.want, loadedArgs.RefString)
			require.Equal(t, "resolved-commit", loadedArgs.RefPin)
		})
	}
}

// A dependency that the parent's files don't hold is a Git source whatever the disk of
// the client that loads the parent has at its ref: it is not looked for there.
func TestGitDependencyIsLoadedAsGit(t *testing.T) {
	root := &Query{}
	ctx := ContextWithQuery(t.Context(), root)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "dependency-test", SessionID: "dependency-test"})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	dag := newCoreDagqlServerForTest(t, root)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
	type sourceArgs struct {
		RefString   string
		RefPin      string
		RequireKind dagql.Optional[ModuleSourceKind]
	}
	var loadedArgs sourceArgs
	dagql.Fields[*Query]{
		dagql.Func("moduleSource", func(_ context.Context, _ *Query, args sourceArgs) (*ModuleSource, error) {
			loadedArgs = args
			return &ModuleSource{ModuleName: "dep"}, nil
		}),
	}.Install(dag)
	parent := &ModuleSource{Kind: ModuleSourceKindDir, ModuleName: "parent", SourceRootSubpath: "."}
	const ref = "ssh://git@github.com/dagger/go.git#main"
	_, err = ResolveDepToSource(ctx, nil, dag, parent, ref, "a-commit", "")
	require.NoError(t, err)
	require.Equal(t, sourceArgs{RefString: ref, RefPin: "a-commit", RequireKind: dagql.Opt(ModuleSourceKindGit)}, loadedArgs)
}
