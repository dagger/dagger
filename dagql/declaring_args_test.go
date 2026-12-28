package dagql

import (
	"context"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// declaringArgTest is a server whose source can differ, whose fixed follows
// from its inputs, and whose step over either takes a number and, where
// declaring is set, an argument that declares the call to follow from its
// inputs.
func declaringArgTest(t *testing.T, declaring bool) (context.Context, *Server) {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := cacheTestServer(t)
	ctx = srvToContext(ContextWithCache(ctx, c), srv)

	object := func(ctx context.Context) (ObjectResult[*cacheTestObject], error) {
		return NewObjectResultForCurrentCall(ctx, srv, &cacheTestObject{Value: 1})
	}
	Fields[cacheTestQuery]{
		NodeFunc("source", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx)
		}),
		NodeFunc("fixed", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx)
		}).FollowsFromInputs(),
	}.Install(srv)
	var step Field[*cacheTestObject]
	if declaring {
		step = NodeFunc("step", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct {
			N            int
			Reproducible bool `default:"false"`
		}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx)
		}).Args(Arg("reproducible").DeclaresFollowsFromInputs())
	} else {
		step = NodeFunc("step", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{ N int }) (ObjectResult[*cacheTestObject], error) {
			return object(ctx)
		})
	}
	Fields[*cacheTestObject]{step}.Install(srv)
	return ctx, srv
}

// An argument that declares its call to follow from its inputs does so only
// where it is true, on a selected call and on one written inline in an ID, and
// changes the key of no call that leaves it out.
func TestArgumentDeclaresFollowsFromInputs(t *testing.T) {
	t.Parallel()
	ctx, srv := declaringArgTest(t, true)

	step := func(ctx context.Context, srv *Server, over string, reproducible ...bool) (bool, digest.Digest, ObjectResult[*cacheTestObject]) {
		args := []NamedInput{{Name: "n", Value: Int(1)}}
		for _, value := range reproducible {
			args = append(args, NamedInput{Name: "reproducible", Value: Boolean(value)})
		}
		var res ObjectResult[*cacheTestObject]
		require.NoError(t, srv.Select(ctx, srv.Root(), &res, Selector{Field: over}, Selector{Field: "step", Args: args}))
		frame, err := res.ResultCall()
		require.NoError(t, err)
		id, err := res.RecipeID(ctx)
		require.NoError(t, err)
		return frame.FollowsFromInputs, id.Digest(), res
	}

	for _, over := range []string{"source", "fixed"} {
		follows, _, _ := step(ctx, srv, over)
		require.False(t, follows, "%s: left out", over)
		follows, _, _ = step(ctx, srv, over, false)
		require.False(t, follows, "%s: false", over)
		follows, _, _ = step(ctx, srv, over, true)
		require.True(t, follows, "%s: true", over)
	}

	// Written inline in an ID, at a cache that holds none of it.
	other, _ := declaringArgTest(t, true)
	written := func(over string, reproducible ...bool) bool {
		_, _, res := step(ctx, srv, over, reproducible...)
		id, err := res.RecipeID(ctx)
		require.NoError(t, err)
		frame, err := resultCallFromRecipeIDInput(other, id, recipeCallMemo{})
		require.NoError(t, err)
		return frame.FollowsFromInputs
	}
	require.True(t, written("fixed", true))
	require.False(t, written("fixed", false))
	require.False(t, written("fixed"))
	require.False(t, written("source", true), "an input written inline that can differ clears the declaration")

	// A field with the argument and one without give a call that leaves it out
	// one key.
	plain, plainSrv := declaringArgTest(t, false)
	_, without, _ := step(plain, plainSrv, "fixed")
	_, with, _ := step(ctx, srv, "fixed")
	require.Equal(t, without, with)
}
