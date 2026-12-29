package dangv2

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// entrypointRunner returns a function that runs an entrypoint of the given
// source as a call of a module does, each time from a mount of its own, in one
// session.
func entrypointRunner(t *testing.T) func(source string) (dang.ValueScope, *entrypointContract) {
	t.Helper()
	ctx := schemaCacheContext(t)
	cache, err := dagql.EngineCache(ctx)
	require.NoError(t, err)
	dag, err := dagql.NewServer(ctx, &core.Query{})
	require.NoError(t, err)
	dag.InstallObject(dagql.NewClass[*core.File](dag))
	// The schema file is only a key here: the schema itself is on the context.
	file, err := dagql.NewObjectResultForCall(&core.File{}, dag, &dagql.ResultCall{
		Kind: dagql.ResultCallKindSynthetic, SyntheticOp: "entrypointSchema",
		Type: dagql.NewResultCallType((&core.File{}).Type()),
	})
	require.NoError(t, err)
	attached, err := cache.AttachResult(ctx, "schema-test", dag, file)
	require.NoError(t, err)
	schema := attached.(dagql.ObjectResult[*core.File]).Result

	ctx = dang.ContextWithImportConfigs(ctx, dang.ImportConfig{
		Name: "Dagger", Client: dangCallClient{}, Schema: contractTestSchema(), AutoImport: true,
	})
	return func(source string) (dang.ValueScope, *entrypointContract) {
		staged, err := stageDangSource(ctx, writeDangFiles(t, map[string]string{"main.dang": source}), ".", "probe")
		require.NoError(t, err)
		defer staged.release()
		contract := newEntrypointContract(&core.ModuleSource{}, schema, &core.Module{NameField: "probe", OriginalName: "probe"})
		env, err := contract.runStaged(ctx, staged)
		require.NoError(t, err)
		return env, contract
	}
}

// A session's calls of a module run one program of its entrypoint, compiled and
// evaluated once, until the entrypoint changes.
func TestEntrypointRunsOneProgramForItsCalls(t *testing.T) {
	run := entrypointRunner(t)
	withSources := entrypointSource(sourcesMember, goSDKMethods)
	first, contract := run(withSources)
	require.True(t, contract.sources)
	again, contract := run(withSources)
	require.Same(t, first, again)
	require.True(t, contract.sources, "the second call's contract is the first's")

	withoutSources, contract := run(entrypointSource(withoutSourcesMethods))
	require.NotSame(t, first, withoutSources)
	require.False(t, contract.sources)

	initializer := withSources + "let message = \"per-call\"\n"
	one, _ := run(initializer)
	other, _ := run(initializer)
	require.NotSame(t, one, other, "an entrypoint's top-level values are its call's own")
}

// Only a public member counts: entrypoints generated before the engine knew the
// runtime member name a private one runtime.
func TestEntrypointDeclares(t *testing.T) {
	run := entrypointRunner(t)
	for _, tc := range []struct {
		name     string
		member   string
		declared bool
	}{
		{"public", "  pub runtime: Directory! { directory }\n", true},
		{"private", "  let runtime: Directory! { directory }\n", false},
		{"absent", "  # runtime\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := run(entrypointSource(sourcesMember, goSDKMethods, tc.member))
			declared, err := entrypointDeclares(t.Context(), env, "Entrypoint", EntrypointRuntimeMember)
			require.NoError(t, err)
			require.Equal(t, tc.declared, declared)
		})
	}
}
