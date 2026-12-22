package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// An origin says who produced a value. A view's selections are keyed by it, so
// it must not change when a view wraps the producers, or when only something
// per session differs under a value whose content is known.
func TestArtifactViewOrigins(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	srv := newCoreDagqlServerForTest(t, root)
	server.dag = srv
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "origin-client", SessionID: "origin-session"})

	// content is the content digest the call's result declares, if any.
	contentCall := func(field, content string, changes ...func(*dagql.ResultCall)) dagql.AnyResult {
		t.Helper()
		value := dagql.String(field)
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType(value.Type())}
		for _, change := range changes {
			change(frame)
		}
		var detached dagql.AnyResult
		detached, err := dagql.NewResultForCall(value, frame)
		require.NoError(t, err)
		if content != "" {
			detached, err = detached.WithContentDigestAny(ctx, digest.FromString(content))
			require.NoError(t, err)
		}
		attached, err := cache.GetOrInitCall(ctx, "origin-session", srv, &dagql.CallRequest{ResultCall: frame}, dagql.ValueFunc(detached))
		require.NoError(t, err)
		return attached
	}
	call := func(field string, changes ...func(*dagql.ResultCall)) dagql.AnyResult {
		t.Helper()
		return contentCall(field, "", changes...)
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
	text := func(name, value string) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{Name: name, Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: value}}
	}
	literal := func(value string) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) { frame.Args = append(frame.Args, text("key", value)) }
	}
	scope := func(value string) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) {
			frame.ImplicitInputs = append(frame.ImplicitInputs, text("cachePerCall", value))
		}
	}

	var origins artifactViewOrigins
	originOf := func(result dagql.AnyResult) string {
		t.Helper()
		origin, err := origins.of(ctx, result)
		require.NoError(t, err)
		return origin
	}
	requireDistinctRecipes := func(a, b dagql.AnyResult) {
		t.Helper()
		first, err := a.RecipeDigest(ctx)
		require.NoError(t, err)
		second, err := b.RecipeDigest(ctx)
		require.NoError(t, err)
		require.NotEqual(t, first, second)
	}

	t.Run("view wrappers", func(t *testing.T) {
		source := call("source")
		view := call(artifactViewField, receiver(source))
		sourceFrame, err := source.ResultCall()
		require.NoError(t, err)
		// A receiver carried inline rather than by result ID.
		inline := func(frame *dagql.ResultCall) {
			frame.Receiver = &dagql.ResultCallRef{Call: &dagql.ResultCall{
				Kind: dagql.ResultCallKindField, Field: artifactViewField, Type: sourceFrame.Type,
				Receiver: &dagql.ResultCallRef{Call: sourceFrame},
			}}
		}
		require.Equal(t, originOf(source), originOf(view))
		// Twice: the second round answers from what the first one remembered.
		for range 2 {
			for name, change := range map[string]func(dagql.AnyResult) func(*dagql.ResultCall){
				"receiver": receiver, "argument": argument, "implicit input": implicit,
			} {
				plain, wrapped := call("child", change(source)), call("child", change(view))
				requireDistinctRecipes(plain, wrapped)
				require.Equal(t, originOf(plain), originOf(wrapped), name)
			}
			// A wrapper further up the call graph than a direct reference.
			require.Equal(t,
				originOf(call("grandchild", receiver(call("consume", argument(call("child", receiver(source))))))),
				originOf(call("grandchild", receiver(call("consume", argument(call("child", receiver(view))))))))
			require.Equal(t, originOf(call("inline-child", receiver(source))), originOf(call("inline-child", inline)))
		}
	})

	t.Run("calls with a content digest", func(t *testing.T) {
		golang, other := call("golang"), call("other")
		// Each session's workspace is a call of its own with no content.
		first, second := call("currentWorkspace", scope("first")), call("currentWorkspace", scope("second"))
		packages := func(content string, changes ...func(*dagql.ResultCall)) dagql.AnyResult {
			return contentCall("packages", content, changes...)
		}
		a := packages("same", receiver(golang), argument(first))
		b := packages("same", receiver(golang), argument(second))
		requireDistinctRecipes(a, b)
		require.Equal(t, originOf(a), originOf(b))
		require.Equal(t, originOf(call("get", receiver(a), literal("."))), originOf(call("get", receiver(b), literal("."))))
		// What only scopes the call's cache is no part of who produced it.
		scoped := packages("same", receiver(golang), argument(second), scope("third"))
		requireDistinctRecipes(b, scoped)
		require.Equal(t, originOf(a), originOf(scoped))

		for name, different := range map[string]dagql.AnyResult{
			"content":  packages("changed", receiver(golang), argument(call("currentWorkspace", scope("third")))),
			"argument": packages("same", receiver(golang), argument(first), literal("tests")),
			"receiver": packages("same", receiver(other), argument(first)),
		} {
			require.NotEqual(t, originOf(a), originOf(different), name)
		}
	})

	t.Run("modules", func(t *testing.T) {
		// A session loads a local module by calls of its own, and calls its
		// functions with a workspace of its own.
		unit := func(session, implementation string) dagql.AnyResult {
			module := contentCall("_implementationScoped", implementation, receiver(call("moduleSource", scope(session))))
			of := func(frame *dagql.ResultCall) {
				frame.Module = &dagql.ResultCallModule{ResultRef: ref(module), Name: "view"}
			}
			return contentCall("unit", "keys", receiver(call("view", of)), of, argument(call("currentWorkspace", scope(session))))
		}
		a, b := unit("first", "same"), unit("second", "same")
		requireDistinctRecipes(a, b)
		require.Equal(t, originOf(a), originOf(b))
		require.NotEqual(t, originOf(a), originOf(unit("third", "changed")))
	})

	t.Run("by recipe", func(t *testing.T) {
		recipes := artifactViewOrigins{byRecipe: true}
		recipeOf := func(result dagql.AnyResult) string {
			t.Helper()
			recipe, err := result.RecipeDigest(ctx)
			require.NoError(t, err)
			return recipe.String()
		}
		byRecipe := func(result dagql.AnyResult) string {
			t.Helper()
			origin, err := recipes.of(ctx, result)
			require.NoError(t, err)
			return origin
		}
		// Everything the other walk reads differently: content, and a module.
		module := contentCall("_implementationScoped", "recipe-module", receiver(call("moduleSource", scope("recipe"))))
		of := func(frame *dagql.ResultCall) {
			frame.Module = &dagql.ResultCallModule{ResultRef: ref(module), Name: "view"}
		}
		source := contentCall("integration", "recipe-keys", of, argument(call("currentWorkspace", scope("recipe"))))
		require.Equal(t, recipeOf(source), byRecipe(source))
		require.NotEqual(t, byRecipe(source), originOf(source))
		view := call(artifactViewField, receiver(source))
		require.Equal(t, recipeOf(call("get", receiver(source))), byRecipe(call("get", receiver(view))))
	})

	t.Run("calls without a content digest", func(t *testing.T) {
		golang := call("golang")
		first, second := call("currentWorkspace", scope("first")), call("currentWorkspace", scope("second"))
		require.NotEqual(t, originOf(first), originOf(second))
		require.NotEqual(t,
			originOf(call("list", receiver(golang), scope("first"))),
			originOf(call("list", receiver(golang), scope("second"))))
		require.NotEqual(t,
			originOf(call("list", receiver(golang), argument(first))),
			originOf(call("list", receiver(golang), argument(second))))
	})
}
