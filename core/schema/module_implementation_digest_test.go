package schema

import (
	"context"
	"fmt"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// implementationDigestEnv builds modules whose context directories all digest
// alike, so that two modules differ in their digests only where their own
// fields differ.
type implementationDigestEnv struct {
	ctx     context.Context
	cache   *dagql.Cache
	dag     *dagql.Server
	root    *core.Query
	session string
	n       int
}

func newImplementationDigestEnv(t *testing.T) *implementationDigestEnv {
	t.Helper()
	ctx := t.Context()

	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)

	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	dag, err := dagql.NewServer(ctx, root)
	require.NoError(t, err)
	srv.dag = dag
	ctx = core.ContextWithQuery(ctx, root)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Module]{Typed: &core.Module{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.ModuleSource]{Typed: &core.ModuleSource{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Directory]{Typed: &core.Directory{}}))
	dagql.Fields[*core.Module]{
		dagql.NodeFunc("_implementationScoped", (&moduleSchema{}).moduleImplementationScoped),
	}.Install(dag)
	dagql.Fields[*core.Directory]{
		dagql.NodeFunc("digest", func(context.Context, dagql.ObjectResult[*core.Directory], struct{}) (dagql.String, error) {
			return dagql.String("test-directory-digest"), nil
		}),
	}.Install(dag)

	const session = "module-implementation-digest"
	t.Cleanup(func() { _ = cache.ReleaseSession(context.Background(), session) })
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})
	return &implementationDigestEnv{ctx: ctx, cache: cache, dag: dag, root: root, session: session}
}

// source gives src the common context directory.
func (env *implementationDigestEnv) source(t *testing.T, src *core.ModuleSource) dagql.ObjectResult[*core.ModuleSource] {
	t.Helper()
	env.n++
	dir := &core.Directory{}
	dirRes, err := dagql.NewObjectResultForCall(dir, env.dag, implementationScopedTestSyntheticCall(fmt.Sprintf("digest-dir-%d", env.n), dir))
	require.NoError(t, err)
	src.ContextDirectory = dirRes
	srcRes, err := dagql.NewObjectResultForCall(src, env.dag, implementationScopedTestSyntheticCall(fmt.Sprintf("digest-source-%d", env.n), src))
	require.NoError(t, err)
	return srcRes
}

// module returns a module loaded from src.
func (env *implementationDigestEnv) module(t *testing.T, src *core.ModuleSource) *core.Module {
	t.Helper()
	return &core.Module{
		NameField:         "app",
		OriginalName:      "app",
		Source:            dagql.NonNull(env.source(t, src)),
		Deps:              core.NewSchemaBuilder(env.root, nil),
		IncludeSelfInDeps: true,
	}
}

// attached returns mod as a result the cache holds, which is what
// _implementationScoped is selected on.
func (env *implementationDigestEnv) attached(t *testing.T, mod *core.Module) dagql.ObjectResult[*core.Module] {
	t.Helper()
	env.n++
	call := implementationScopedTestSyntheticCall(fmt.Sprintf("digest-module-%d", env.n), mod)
	res, err := dagql.NewObjectResultForCall(mod, env.dag, call)
	require.NoError(t, err)
	attached, err := env.cache.GetOrInitCall(env.ctx, env.session, env.dag, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(res))
	require.NoError(t, err)
	return attached.(dagql.ObjectResult[*core.Module])
}

// scoped is the digest of the module's _implementationScoped.
func (env *implementationDigestEnv) scoped(t *testing.T, mod *core.Module) digest.Digest {
	t.Helper()
	scoped, err := core.ImplementationScopedModule(env.ctx, env.attached(t, mod))
	require.NoError(t, err)
	dgst, err := scoped.ContentPreferredDigest(env.ctx)
	require.NoError(t, err)
	return dgst
}

// static is the module's StaticImplementationDigest.
func (env *implementationDigestEnv) static(t *testing.T, mod *core.Module) digest.Digest {
	t.Helper()
	dgst, err := mod.StaticImplementationDigest(env.ctx)
	require.NoError(t, err)
	return dgst
}

// Every input that changes how a module runs keys its source's implementation
// digest, and what changes nothing about how it runs leaves the digest as it
// is.
func TestSourceImplementationDigestKeysWhatChangesHowAModuleRuns(t *testing.T) {
	t.Parallel()
	env := newImplementationDigestEnv(t)

	newSource := func() *core.ModuleSource {
		return &core.ModuleSource{
			Kind:               core.ModuleSourceKindDir,
			ModuleName:         "app",
			ModuleOriginalName: "app",
			SDK:                &core.SDKConfig{Source: "go"},
		}
	}
	digestOf := func(mutate func(*core.ModuleSource)) digest.Digest {
		t.Helper()
		src := newSource()
		if mutate != nil {
			mutate(src)
		}
		dgst, err := env.source(t, src).Self().SourceImplementationDigest(env.ctx)
		require.NoError(t, err)
		return dgst
	}
	entrypointAt := func(source string) func(*core.ModuleSource) {
		return func(src *core.ModuleSource) {
			src.Entrypoint = &modules.ModuleEntrypointConfig{Kind: modules.ModuleEntrypointKindDang, Source: source}
		}
	}
	sdkConfig := func(config map[string]any) func(*core.ModuleSource) {
		return func(src *core.ModuleSource) { src.SDK.Config = config }
	}
	externalFiles := func(files string) func(*core.ModuleSource) {
		return func(src *core.ModuleSource) { src.ExternalImplementationDigest = files }
	}

	base := digestOf(nil)
	require.Equal(t, base, digestOf(nil))

	changes := map[string]func(*core.ModuleSource){
		"the entrypoint":     entrypointAt("./entrypoint"),
		"the SDK's settings": sdkConfig(map[string]any{"goprivate": "example.com"}),
		"an experimental feature the SDK enables": func(src *core.ModuleSource) {
			src.SDK.Experimental = map[string]bool{"feature": true}
		},
		"the files the SDK reads from outside the module": externalFiles("external-files"),
	}
	for name, mutate := range changes {
		require.NotEqual(t, base, digestOf(mutate), name)
	}

	// The name a module is loaded as is not part of its source: aliases of a
	// module share what the source defines.
	require.Equal(t, base, digestOf(func(src *core.ModuleSource) { src.ModuleName = "renamed" }),
		"the name the module is loaded as")

	// Each of these keys on the value of its input, not only on its presence.
	require.NotEqual(t, digestOf(sdkConfig(map[string]any{"a": "1"})), digestOf(sdkConfig(map[string]any{"a": "2"})),
		"a setting's value")
	require.NotEqual(t, digestOf(entrypointAt("./one")), digestOf(entrypointAt("./two")),
		"the entrypoint's source")
	require.NotEqual(t, digestOf(externalFiles("one")), digestOf(externalFiles("two")),
		"the files read from outside the module")

	// A feature that is off and empty settings are what an SDK without them is.
	require.Equal(t, base, digestOf(func(src *core.ModuleSource) {
		src.SDK.Config = map[string]any{}
		src.SDK.Experimental = map[string]bool{"feature": false}
	}), "a disabled feature and empty settings")
	// Equal settings digest alike whatever order their map is built in.
	require.Equal(t,
		digestOf(sdkConfig(map[string]any{"a": "1", "b": "2", "c": "3"})),
		digestOf(sdkConfig(map[string]any{"c": "3", "b": "2", "a": "1"})))
}

// A module's static implementation digest is the same at two commits of its
// repository where the module's own files are, and keys everything else that
// runs or configures its code. The digest that is scoped to the module's
// revision differs between the two commits.
func TestModuleStaticImplementationDigest(t *testing.T) {
	t.Parallel()
	env := newImplementationDigestEnv(t)

	const (
		firstCommit  = "1111111111111111111111111111111111111111"
		secondCommit = "2222222222222222222222222222222222222222"
	)
	gitAt := func(commit string) *core.ModuleSource {
		return &core.ModuleSource{
			Kind:               core.ModuleSourceKindGit,
			ModuleName:         "app",
			ModuleOriginalName: "app",
			Git:                &core.GitModuleSource{CloneRef: "https://example.com/repo", Commit: commit},
		}
	}
	dirFrom := func(root string) *core.ModuleSource {
		return &core.ModuleSource{
			Kind:               core.ModuleSourceKindDir,
			ModuleName:         "app",
			ModuleOriginalName: "app",
			DirSrc:             &core.DirModuleSource{OriginRoot: &root},
		}
	}

	first := env.module(t, gitAt(firstCommit))
	again := env.module(t, gitAt(firstCommit))
	second := env.module(t, gitAt(secondCommit))
	require.Equal(t, env.static(t, first), env.static(t, again))
	require.Equal(t, env.static(t, first), env.static(t, second), "the two commits hold the same module files")
	require.Equal(t, env.scoped(t, first), env.scoped(t, again))
	require.NotEqual(t, env.scoped(t, first), env.scoped(t, second), "the commit keys the scoped digest")
	alias := configuredAs(env, t, gitAt(firstCommit), "alias")
	require.Equal(t, env.scoped(t, first), env.scoped(t, alias), "an alias shares the scoped digest of its module")

	// What a module is configured with keys it, at whichever commit.
	configured := func(mutate func(*core.Module)) *core.Module {
		mod := env.module(t, gitAt(firstCommit))
		mutate(mod)
		return mod
	}
	otherRoot := gitAt(firstCommit)
	otherRoot.SourceRootSubpath = "other"
	configurations := map[string]*core.Module{
		"workspace settings": configured(func(mod *core.Module) {
			mod.WorkspaceConfig = map[string]any{"docker": "unix:///run/docker.sock"}
		}),
		"other workspace settings": configured(func(mod *core.Module) {
			mod.WorkspaceConfig = map[string]any{"docker": "tcp://remote:2375"}
		}),
		"defaults from .env": configured(func(mod *core.Module) {
			mod.DefaultsFromDotEnv = true
		}),
		"the variant it was loaded as": configured(func(mod *core.Module) {
			mod.AsModuleVariantDigest = "variant"
		}),
		"the name it was loaded as": configured(func(mod *core.Module) {
			mod.NameField = "alias"
		}),
		"another source root":        env.module(t, otherRoot),
		"a directory of no origin":   env.module(t, dirFrom("")),
		"a directory of one origin":  env.module(t, dirFrom("github.com/org/repo")),
		"a directory of two origins": env.module(t, dirFrom("github.com/org/other")),
	}
	seen := map[digest.Digest]string{env.static(t, first): "no configuration"}
	for name, mod := range configurations {
		dgst := env.static(t, mod)
		if prior, ok := seen[dgst]; ok {
			require.FailNowf(t, "two configurations share a static implementation digest", "%s and %s", name, prior)
		}
		seen[dgst] = name
	}

	// Settings that are equal give an equal digest whatever order their map is
	// built in.
	require.Equal(t,
		env.static(t, configured(func(mod *core.Module) { mod.WorkspaceConfig = map[string]any{"a": "1", "b": "2", "c": "3"} })),
		env.static(t, configured(func(mod *core.Module) { mod.WorkspaceConfig = map[string]any{"c": "3", "b": "2", "a": "1"} })))
}

// configuredAs returns a module loaded from src under another name.
func configuredAs(env *implementationDigestEnv, t *testing.T, src *core.ModuleSource, name string) *core.Module {
	t.Helper()
	mod := env.module(t, src)
	mod.NameField = name
	return mod
}
