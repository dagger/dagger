package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// Discovery takes a recipe digest as a collection's origin when the recipe has
// no view wrapper; lookup rebuilds the recipe ID without wrappers. The two must
// agree for every recipe.
func TestArtifactViewOriginsMatchRebuiltRecipes(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	srv := newCoreDagqlServerForTest(t, root)
	server.dag = srv
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "origin-client", SessionID: "origin-session"})

	call := func(field string, change func(*dagql.ResultCall)) dagql.AnyResult {
		t.Helper()
		value := dagql.String(field)
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType(value.Type())}
		if change != nil {
			change(frame)
		}
		detached, err := dagql.NewResultForCall(value, frame)
		require.NoError(t, err)
		attached, err := cache.GetOrInitCall(ctx, "origin-session", srv, &dagql.CallRequest{ResultCall: frame}, dagql.ValueFunc(detached))
		require.NoError(t, err)
		return attached
	}
	ref := func(result dagql.AnyResult) *dagql.ResultCallRef {
		t.Helper()
		id, err := result.ID()
		require.NoError(t, err)
		return &dagql.ResultCallRef{ResultID: id.EngineResultID()}
	}
	receiver := func(of dagql.AnyResult) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) { frame.Receiver = ref(of) }
	}
	// The reference is nested in a list in an object, the deepest an argument
	// can hide one.
	nested := func(of dagql.AnyResult) []*dagql.ResultCallArg {
		return []*dagql.ResultCallArg{{Name: "input", Value: &dagql.ResultCallLiteral{
			Kind: dagql.ResultCallLiteralKindObject,
			ObjectFields: []*dagql.ResultCallArg{{Name: "values", Value: &dagql.ResultCallLiteral{
				Kind:      dagql.ResultCallLiteralKindList,
				ListItems: []*dagql.ResultCallLiteral{{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref(of)}},
			}}},
		}}}
	}
	argument := func(of dagql.AnyResult) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) { frame.Args = nested(of) }
	}
	implicit := func(of dagql.AnyResult) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) { frame.ImplicitInputs = nested(of) }
	}

	source := call("source", nil)
	view := call(artifactViewField, receiver(source))
	var origins artifactViewOrigins
	originOf := func(result dagql.AnyResult) (origin, recipe string) {
		t.Helper()
		origin, err := origins.of(ctx, result)
		require.NoError(t, err)
		id, err := result.RecipeID(ctx)
		require.NoError(t, err)
		require.Equal(t, artifactViewOrigin(id), origin, id.Display())
		digest, err := result.RecipeDigest(ctx)
		require.NoError(t, err)
		return origin, digest.String()
	}

	plain := map[string]dagql.AnyResult{
		"source":         source,
		"receiver":       call("child", receiver(source)),
		"argument":       call("consume", argument(source)),
		"implicit input": call("consume", implicit(source)),
	}
	wrapped := map[string]dagql.AnyResult{
		"source":         view,
		"receiver":       call("child", receiver(view)),
		"argument":       call("consume", argument(view)),
		"implicit input": call("consume", implicit(view)),
	}
	// Twice: the second round answers from what the first one remembered.
	for range 2 {
		for name, result := range plain {
			origin, recipe := originOf(result)
			require.Equal(t, recipe, origin, "plain %s", name)
			scopedOrigin, scopedRecipe := originOf(wrapped[name])
			require.NotEqual(t, scopedRecipe, scopedOrigin, "wrapped %s", name)
			require.Equal(t, origin, scopedOrigin, "a view wrapper must not change the origin of %s", name)
		}
		// A wrapper further up the call graph than a direct reference.
		origin, _ := originOf(call("grandchild", receiver(call("consume", argument(call("child", receiver(view)))))))
		unwrapped, _ := originOf(call("grandchild", receiver(call("consume", argument(call("child", receiver(source)))))))
		require.Equal(t, unwrapped, origin)
		// A receiver carried inline rather than by result ID.
		sourceFrame, err := source.ResultCall()
		require.NoError(t, err)
		inline := call("inline-child", func(frame *dagql.ResultCall) {
			frame.Receiver = &dagql.ResultCallRef{Call: &dagql.ResultCall{
				Kind: dagql.ResultCallKindField, Field: artifactViewField, Type: sourceFrame.Type,
				Receiver: &dagql.ResultCallRef{Call: sourceFrame},
			}}
		})
		origin, _ = originOf(inline)
		unwrapped, _ = originOf(call("inline-child", receiver(source)))
		require.Equal(t, unwrapped, origin)
		// Neither the rebuild nor the shortcut looks for wrappers in the module.
		origin, recipe := originOf(call("from-module", func(frame *dagql.ResultCall) {
			frame.Module = &dagql.ResultCallModule{ResultRef: ref(view), Name: "mod", Ref: "mod", Pin: "pin"}
		}))
		require.Equal(t, recipe, origin)
	}
}
