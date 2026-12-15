package schema

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// Lending to a local module's client is decided from what its source's load
// read: the context has no host to ask.
func TestCallerDeclaresGitClientFromLoadedLocalSource(t *testing.T) {
	ctx := t.Context()
	dag, err := dagql.NewServer(ctx, &core.Query{})
	require.NoError(t, err)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.ModuleSource]{Typed: &core.ModuleSource{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Module]{Typed: &core.Module{}}))
	caller := func(kept *core.LocalGitClients) dagql.ObjectResult[*core.Module] {
		t.Helper()
		call := func(op string, typ dagql.Typed) *dagql.ResultCall {
			return &dagql.ResultCall{Kind: dagql.ResultCallKindSynthetic, SyntheticOp: op, Type: dagql.NewResultCallType(typ.Type())}
		}
		src := &core.ModuleSource{
			Kind:  core.ModuleSourceKindLocal,
			Local: &core.LocalModuleSource{ContextDirectoryPath: "/repo", GitClients: kept},
		}
		srcRes, err := dagql.NewObjectResultForCall(src, dag, call("source", src))
		require.NoError(t, err)
		mod := &core.Module{Source: dagql.NonNull(srcRes)}
		modRes, err := dagql.NewObjectResultForCall(mod, dag, call("module", mod))
		require.NoError(t, err)
		return modRes
	}
	declares := func(kept *core.LocalGitClients) (bool, error) {
		return callerDeclaresGitClient(ctx, dag, caller(kept), "https://github.com/acme/private/hello.git")
	}

	got, err := declares(&core.LocalGitClients{Declared: []string{"github.com/acme/private/hello"}})
	require.NoError(t, err)
	require.True(t, got)
	got, err = declares(&core.LocalGitClients{})
	require.NoError(t, err)
	require.False(t, got)
	_, err = declares(&core.LocalGitClients{ReadError: "not yours to read"})
	require.ErrorContains(t, err, "not yours to read")
	_, err = declares(nil)
	require.ErrorContains(t, err, "were not read")
}
