package schema

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A field that reads the commit its caller runs at from outside its inputs
// says how a plan of what a module function read can make the call again, or
// leaves the function that calls it with no record. This is the list of the
// core fields that say, so that a field that loses its declaration is noticed.
// A field added to one of the objects below declares nothing until it is
// listed here, which leaves a function that calls it with no record.
func TestCoreFieldsDeclareWhatTheyReadOfTheCommit(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "read-declarations-client",
		SessionID: "read-declarations-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)

	spec := func(t *testing.T, dag *dagql.Server, object, field string) dagql.ReadMetadata {
		t.Helper()
		var typ dagql.ObjectType
		if object == "Query" {
			typ = dag.Root().ObjectType()
		} else {
			var ok bool
			typ, ok = dag.ObjectType(object)
			require.True(t, ok, object)
		}
		fieldSpec, ok := typ.FieldSpec(field, dag.View)
		require.True(t, ok, "%s.%s", object, field)
		return fieldSpec.ReadMetadata
	}

	t.Run("the current module and its fields", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)

		// the handle to the module the function is served from
		require.Equal(t, dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}, spec(t, dag, "Query", "currentModule"))

		// what the module's implementation fixes: the same at every commit
		// whose module has the same implementation digest
		for _, field := range []string{"name", "sourceSubpath", "naming", "source", "contextDirectory", "generatedContextDirectory"} {
			require.Equal(t, dagql.ReadMetadata{StaticImplementationField: true}, spec(t, dag, "CurrentModule", field), field)
		}

		// what is not: the dependencies and the Git ref read the commit
		// from outside their inputs, and the working directory is the
		// client's own
		for _, field := range []string{"dependencies", "gitRef", "workdir", "workdirFile"} {
			require.Equal(t, dagql.ReadMetadata{}, spec(t, dag, "CurrentModule", field), field)
		}
	})

	t.Run("the current workspace", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)

		// the handle to the workspace the function is served from, which the
		// session keys to itself: a call at another commit makes it again in
		// its own session
		require.Equal(t, dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}, spec(t, dag, "Query", "currentWorkspace"))
	})

	t.Run("what the call's own key fixes", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)
		for _, field := range []string{"currentFunctionCall", "currentNode"} {
			require.Equal(t, dagql.ReadMetadata{CallIdentity: true}, spec(t, dag, "Query", field), field)
		}
	})

	t.Run("loading a result from its ID", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, dag, "Query", "node"))
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, dag, "Directory", "id"))

		// a view of the API that loads by the per-type ID scalars
		legacy, err := coreSchemaBase.Fork(ctx, root, "v0.20.8")
		require.NoError(t, err)
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, legacy, "Query", "loadDirectoryFromID"))
	})
}
