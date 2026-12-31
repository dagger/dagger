package schema

import (
	"context"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/hashutil"
)

func TestModuleImplementationScopedDoesNotLeaveStaleSelfDependency(t *testing.T) {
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

	const (
		parentSession      = "module-implementation-scoped-parent"
		firstScopedSession = "module-implementation-scoped-first"
		nextScopedSession  = "module-implementation-scoped-next"
	)
	t.Cleanup(func() {
		_ = cache.ReleaseSession(context.Background(), parentSession)
		_ = cache.ReleaseSession(context.Background(), firstScopedSession)
		_ = cache.ReleaseSession(context.Background(), nextScopedSession)
	})

	parentCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  parentSession,
		SessionID: parentSession,
	})
	firstScopedCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  firstScopedSession,
		SessionID: firstScopedSession,
	})
	nextScopedCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  nextScopedSession,
		SessionID: nextScopedSession,
	})

	dir := &core.Directory{}
	dirDetached, err := dagql.NewObjectResultForCall(dir, dag, implementationScopedTestSyntheticCall("implementation-scoped-dir", dir))
	require.NoError(t, err)
	src := &core.ModuleSource{
		ModuleName:         "codegen",
		ModuleOriginalName: "codegen",
		ContextDirectory:   dirDetached,
	}
	srcDetached, err := dagql.NewObjectResultForCall(src, dag, implementationScopedTestSyntheticCall("implementation-scoped-source", src))
	require.NoError(t, err)
	parentMod := &core.Module{
		NameField:         "codegen",
		OriginalName:      "codegen",
		Source:            dagql.NonNull(srcDetached),
		Deps:              core.NewSchemaBuilder(root, nil),
		IncludeSelfInDeps: true,
	}
	parentCall := implementationScopedTestSyntheticCall("implementation-scoped-parent", parentMod)
	parentDetached, err := dagql.NewObjectResultForCall(parentMod, dag, parentCall)
	require.NoError(t, err)

	parentAny, err := cache.GetOrInitCall(parentCtx, parentSession, dag, &dagql.CallRequest{
		ResultCall: parentCall,
	}, dagql.ValueFunc(parentDetached))
	require.NoError(t, err)
	parent, ok := parentAny.(dagql.ObjectResult[*core.Module])
	require.Truef(t, ok, "expected attached module result, got %T", parentAny)

	_, err = core.ImplementationScopedModule(firstScopedCtx, parent)
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(firstScopedCtx, firstScopedSession))

	_, err = core.ImplementationScopedModule(nextScopedCtx, parent)
	require.NoError(t, err)
}

func implementationScopedTestSyntheticCall(op string, typ dagql.Typed) *dagql.ResultCall {
	return &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: op,
		Type:        dagql.NewResultCallType(typ.Type()),
	}
}

func TestModuleImplementationScopedKeysGitModulesOnTheirCommit(t *testing.T) {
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

	const session = "module-implementation-scoped-commit"
	t.Cleanup(func() { _ = cache.ReleaseSession(context.Background(), session) })
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})

	// scopedDigests are the digests of one module: its scoped module, its source's
	// implementation, and its scope without the revision (static), and whether the
	// scope names a revision (atRevision).
	type scopedDigests struct {
		scoped, source, static digest.Digest
		atRevision             bool
	}
	scopedDigest := func(name string, src *core.ModuleSource) (digests scopedDigests) {
		t.Helper()
		dir := &core.Directory{}
		dirRes, err := dagql.NewObjectResultForCall(dir, dag, implementationScopedTestSyntheticCall(name+"-dir", dir))
		require.NoError(t, err)
		src.ModuleName, src.ModuleOriginalName, src.ContextDirectory = "caller", "caller", dirRes
		srcRes, err := dagql.NewObjectResultForCall(src, dag, implementationScopedTestSyntheticCall(name+"-source", src))
		require.NoError(t, err)
		mod := &core.Module{
			NameField:         "caller",
			OriginalName:      "caller",
			Source:            dagql.NonNull(srcRes),
			Deps:              core.NewSchemaBuilder(root, nil),
			IncludeSelfInDeps: true,
		}
		modCall := implementationScopedTestSyntheticCall(name+"-module", mod)
		modRes, err := dagql.NewObjectResultForCall(mod, dag, modCall)
		require.NoError(t, err)
		attached, err := cache.GetOrInitCall(ctx, session, dag, &dagql.CallRequest{ResultCall: modCall}, dagql.ValueFunc(modRes))
		require.NoError(t, err)
		scopedRes, err := core.ImplementationScopedModule(ctx, attached.(dagql.ObjectResult[*core.Module]))
		require.NoError(t, err)
		digests.scoped, err = scopedRes.ContentPreferredDigest(ctx)
		require.NoError(t, err)
		digests.source, err = src.SourceImplementationDigest(ctx)
		require.NoError(t, err)
		scope, err := mod.ImplementationScope(ctx)
		require.NoError(t, err)
		digests.static, err = scope.Digest(ctx, new(dagql.HeldDigests), false)
		require.NoError(t, err)
		revised, err := scope.Digest(ctx, new(dagql.HeldDigests), true)
		require.NoError(t, err)
		require.Equal(t, digests.scoped, revised, "the digest of the scope is the module's")
		digests.atRevision = scope.AtRevision()
		return digests
	}
	gitAt := func(commit string) *core.ModuleSource {
		return &core.ModuleSource{
			Kind: core.ModuleSourceKindGit,
			Git:  &core.GitModuleSource{CloneRef: "https://example.com/repo", Commit: commit},
		}
	}

	first := scopedDigest("git-first", gitAt("1111111111111111111111111111111111111111"))
	again := scopedDigest("git-first-again", gitAt("1111111111111111111111111111111111111111"))
	second := scopedDigest("git-second", gitAt("2222222222222222222222222222222222222222"))
	require.Equal(t, first.source, second.source, "the two commits hold the same module files")
	require.Equal(t, first.scoped, again.scoped)
	require.NotEqual(t, first.scoped, second.scoped)
	require.True(t, first.atRevision)

	dir := scopedDigest("dir", &core.ModuleSource{Kind: core.ModuleSourceKindDir})
	require.Equal(t, hashutil.HashStrings("Module._implementationScoped", dir.source.String()), dir.scoped)
	require.False(t, dir.atRevision, "a module loaded from a directory has no commit")

	// Without the commit, the module of one source is one at any two commits, and
	// is the module loaded from a directory, which a record of a run at a commit
	// is found by from the listing of the checks a commit affects.
	require.Equal(t, first.static, second.static)
	require.Equal(t, dir.scoped, first.static)
	require.Equal(t, dir.scoped, dir.static)

	dirAt := func(root string) *core.ModuleSource {
		return &core.ModuleSource{Kind: core.ModuleSourceKindDir, DirSrc: &core.DirModuleSource{OriginRoot: &root}}
	}
	fromGit := scopedDigest("dir-from-git", dirAt("github.com/org/repo"))
	fromLocal := scopedDigest("dir-from-local", dirAt(""))
	require.Equal(t, dir.source, fromGit.source, "the origin is not part of the module's files")
	require.NotEqual(t, dir.scoped, fromGit.scoped)
	require.NotEqual(t, fromGit.scoped, fromLocal.scoped)
}

// The versions of a Dang module come from a dang.toml that need not be in its
// context directory, or from defaults that follow the engine, and decide how
// its types are named, which API they target and how its source parses, so
// they key its implementation digest, and through it the persisted
// _moduleTypesDefinition. Effective engine versions alone remain irrelevant for
// other SDKs; raw config and API-chain provenance are keyed separately.
func TestSourceImplementationDigestKeysDangVersions(t *testing.T) {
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
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Directory]{Typed: &core.Directory{}}))
	dagql.Fields[*core.Directory]{
		dagql.NodeFunc("digest", func(context.Context, dagql.ObjectResult[*core.Directory], struct{}) (dagql.String, error) {
			return dagql.String("test-directory-digest"), nil
		}),
	}.Install(dag)

	const session = "source-implementation-digest-entrypoint-versions"
	t.Cleanup(func() { _ = cache.ReleaseSession(context.Background(), session) })
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})

	dir := &core.Directory{}
	dirRes, err := dagql.NewObjectResultForCall(dir, dag, implementationScopedTestSyntheticCall("entrypoint-versions-dir", dir))
	require.NoError(t, err)

	sourceDigest := func(entrypoint bool, engineVersion, dangVersion string) digest.Digest {
		t.Helper()
		src := &core.ModuleSource{
			Kind:               core.ModuleSourceKindDir,
			ModuleName:         "tiny",
			ModuleOriginalName: "tiny",
			ContextDirectory:   dirRes,
			EngineVersion:      engineVersion,
			DangVersion:        dangVersion,
		}
		if entrypoint {
			src.Entrypoint = &modules.ModuleEntrypointConfig{Kind: modules.ModuleEntrypointKindDang, Source: "./entrypoint"}
		}
		d, err := src.SourceImplementationDigest(ctx)
		require.NoError(t, err)
		return d
	}

	base := sourceDigest(true, "v1.0.0-beta.20", "2.1")
	require.Equal(t, base, sourceDigest(true, "v1.0.0-beta.20", "2.1"))
	require.NotEqual(t, base, sourceDigest(true, "v1.0.0-beta.21", "2.1"), "the engine version keys the digest")
	require.NotEqual(t, base, sourceDigest(true, "v1.0.0-beta.20", "2.0"), "the Dang version keys the digest")

	// So do a Dang SDK module's: its dang.toml wins over its manifest, and a
	// module that declares no Dang version follows the engine's Dang.
	legacy := sourceDigest(false, "v0.20.6", "1.0")
	require.Equal(t, legacy, sourceDigest(false, "v0.20.6", "1.0"))
	require.NotEqual(t, legacy, sourceDigest(false, "v0.21.9", "1.0"), "the engine version keys the digest")
	require.NotEqual(t, legacy, sourceDigest(false, "v0.20.6", "2.1"), "the Dang version keys the digest")

	require.Equal(t, sourceDigest(false, "v0.20.0", ""), sourceDigest(false, "v1.0.0", ""),
		"a module of another SDK keeps its digest")
}
