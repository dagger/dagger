package schema

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A withExec that declares its command reproducible follows from its inputs, and
// no other does. The argument is part of its key, so the command with it and the
// same command without it are two entries.
func TestWithExecReproducible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cache.Close(context.Background()))
	})
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "container-exec-key-client",
		SessionID: "container-exec-key-session",
	})

	srv := &currentTypeDefsTestServer{platform: core.Platform{OS: "linux", Architecture: "amd64"}}
	root := core.NewRoot(srv)
	ctx = core.ContextWithQuery(ctx, root)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)
	srv.dag = dag

	exec := func(args ...dagql.NamedInput) (key string, call *dagql.ResultCall) {
		t.Helper()
		var res dagql.ObjectResult[*core.Container]
		require.NoError(t, dag.Select(ctx, dag.Root(), &res,
			dagql.Selector{Field: "container"},
			dagql.Selector{Field: "withExec", Args: append([]dagql.NamedInput{
				{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
			}, args...)},
		))
		id, err := res.RecipeID(ctx)
		require.NoError(t, err)
		call, err = res.ResultCall()
		require.NoError(t, err)
		return id.Digest().String(), call
	}

	plainKey, plain := exec()
	require.False(t, plain.FollowsFromInputs)
	_, declined := exec(dagql.NamedInput{Name: "reproducible", Value: dagql.Boolean(false)})
	require.False(t, declined.FollowsFromInputs)
	declaredKey, declared := exec(dagql.NamedInput{Name: "reproducible", Value: dagql.Boolean(true)})
	require.True(t, declared.FollowsFromInputs)
	require.NotEqual(t, plainKey, declaredKey)
}
