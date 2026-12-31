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
	ctx, exec := newWithExecKeyTest(t)

	plainKey, plain := exec(ctx)
	require.False(t, plain.FollowsFromInputs)
	_, declined := exec(ctx, dagql.NamedInput{Name: "reproducible", Value: dagql.Boolean(false)})
	require.False(t, declined.FollowsFromInputs)
	declaredKey, declared := exec(ctx, dagql.NamedInput{Name: "reproducible", Value: dagql.Boolean(true)})
	require.True(t, declared.FollowsFromInputs)
	require.NotEqual(t, plainKey, declaredKey)
}

// A command that can use the engine is run for each of the runs that look up live what the
// workspace's lock pins, and for the calls that find it in the lock. A command that can't is run
// once for all.
func TestWithExecKeyedByLiveLookups(t *testing.T) {
	t.Parallel()
	ctx, exec := newWithExecKeyTest(t)
	alone := dagql.NamedInput{Name: "disableDaggerInDagger", Value: dagql.Boolean(true)}

	keys := map[string]bool{}
	for _, scope := range []string{"", "one", "two"} {
		scoped := dagql.WithLiveLookups(ctx, scope)
		key, _ := exec(scoped)
		again, _ := exec(scoped)
		require.Equal(t, key, again)
		keys[key] = true
		key, _ = exec(scoped, alone)
		keys[key] = true
	}
	require.Len(t, keys, 4)
}

// newWithExecKeyTest returns a function that makes an exec under a context that is made of the
// one it returns, and says what its key and its call are.
func newWithExecKeyTest(t *testing.T) (context.Context, func(ctx context.Context, args ...dagql.NamedInput) (string, *dagql.ResultCall)) {
	t.Helper()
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

	return ctx, func(ctx context.Context, args ...dagql.NamedInput) (key string, call *dagql.ResultCall) {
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
}
