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

// A dependency at a commit whose ref has no scheme comes from an HTTPS or an SSH remote,
// whichever answers. Its files are the same, but its checkout says which it was, so a
// function that loads a module with such a dependency runs again in another session. One
// that has an SDK of the engine's own load is answered: the SDK is made of the files, and
// the engine's own files name the commit. What the SDK's dependencies are given of others,
// and what a session that loaded the SDK gives another function, is still a read.
func TestWhichRemoteADependencyCameFromIsARead(t *testing.T) {
	t.Parallel()
	// The field moduleSource of the test says which remote answered, whatever the ref names.
	const (
		repo   = "ssh://git@github.com/dagger/go.git"
		commit = "04881e0622eb7be2dc08e40c1e5112f8a1ea18a1"
	)
	type remoteKey struct{}
	sdkFiles := &ModuleSource{Kind: ModuleSourceKindDir, ModuleName: "parent", SourceRootSubpath: "."}
	origin := func(dep *ModuleSource) string { return dep.Git.ResolvedCloneRef }
	name := func(dep *ModuleSource) string { return dep.ModuleName }

	for caseName, tc := range map[string]struct {
		builtin  bool
		parent   *ModuleSource
		ref, pin string
		returns  func(*ModuleSource) string
		// first and then are what the function returns in one session, and in another.
		first, then string
	}{
		"a module":             {parent: sdkFiles, ref: repo, pin: commit, returns: origin, first: "https", then: "ssh"},
		"the engine's own SDK": {builtin: true, parent: sdkFiles, ref: repo, pin: commit, returns: name, first: "dep", then: "dep"},
		"the engine's own SDK, whose ref names the commit": {builtin: true, parent: sdkFiles, ref: repo + "#" + commit, returns: name, first: "dep", then: "dep"},
		"an SDK at no commit":                              {builtin: true, parent: sdkFiles, ref: repo, pin: "main", returns: origin, first: "https", then: "ssh"},
		"a dependency of an SDK":                           {builtin: true, parent: &ModuleSource{Kind: ModuleSourceKindGit, ModuleName: "parent", SourceRootSubpath: ".", Git: &GitModuleSource{}}, ref: repo, pin: commit, returns: origin, first: "https", then: "ssh"},
	} {
		t.Run(caseName, func(t *testing.T) {
			t.Parallel()
			root := &Query{}
			cache, err := dagql.NewCache(t.Context(), "", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			session := func(id, remote string) context.Context {
				ctx := engine.ContextWithClientMetadata(ContextWithQuery(t.Context(), root), &engine.ClientMetadata{ClientID: id, SessionID: id})
				return context.WithValue(dagql.ContextWithCache(ctx, cache), remoteKey{}, remote)
			}
			dag := newCoreDagqlServerForTest(t, root)
			dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
			runs := 0
			dagql.Fields[*Query]{
				dagql.Func("moduleSource", func(ctx context.Context, _ *Query, _ struct {
					RefString   string
					RefPin      string
					RequireKind dagql.Optional[ModuleSourceKind]
				}) (*ModuleSource, error) {
					dagql.MarkExternalRead(ctx)
					return &ModuleSource{ModuleName: "dep", Git: &GitModuleSource{ResolvedCloneRef: ctx.Value(remoteKey{}).(string)}}, nil
				}),
				dagql.Func("loads", func(ctx context.Context, _ *Query, _ struct{}) (dagql.String, error) {
					runs++
					if tc.builtin {
						ctx = WithBuiltinSDK(ctx)
					}
					dep, err := ResolveDepToSource(ctx, nil, dag, tc.parent, tc.ref, tc.pin, "")
					if err != nil {
						return "", err
					}
					return dagql.String(tc.returns(dep.Self())), nil
				}),
				dagql.Func("origin", func(ctx context.Context, _ *Query, _ struct{}) (dagql.String, error) {
					dep, err := ResolveDepToSource(ctx, nil, dag, sdkFiles, tc.ref, tc.pin, "")
					if err != nil {
						return "", err
					}
					return dagql.String(origin(dep.Self())), nil
				}),
			}.Install(dag)
			call := func(ctx context.Context, field string) string {
				var out dagql.String
				require.NoError(t, dag.Select(ctx, dag.Root(), &out, dagql.Selector{Field: field}))
				return out.String()
			}

			a, b := session("a", "https"), session("b", "ssh")
			require.Equal(t, tc.first, call(a, "loads"))
			require.Equal(t, "https", call(a, "origin"), "the session has loaded the dependency")
			require.Equal(t, tc.then, call(b, "loads"))
			require.Equal(t, "ssh", call(b, "origin"))
			if tc.first == tc.then {
				require.Equal(t, 1, runs, "another session is answered with it")
			} else {
				require.Equal(t, 2, runs, "another session looks for itself")
			}
		})
	}
}
