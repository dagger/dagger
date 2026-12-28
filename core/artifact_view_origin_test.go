package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// An origin says who produced a value. A view's selections are keyed by it, so
// it must not change when a view wraps the producers, when a session scopes
// their cache differently, or when a module object learns a content digest.
func TestArtifactViewOrigins(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	srv := newCoreDagqlServerForTest(t, root)
	server.dag = srv
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*File]{Typed: &File{}}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{Typed: &Workspace{}}))
	unit := &ModuleObject{TypeDef: NewObjectTypeDef("Unit", "", nil)}
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: unit}))
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "origin-client", SessionID: "origin-session"})

	// content is the content digest the call's result declares, if any. That of a
	// module's function is of the content alone.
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
		switch {
		case content == "":
		case frame.Module != nil:
			detached, err = detached.WithContentAloneAny(ctx, func(dagql.InputDigests) (digest.Digest, error) { return digest.FromString(content), nil })
		default:
			detached, err = detached.WithContentDigestAny(ctx, digest.FromString(content))
		}
		require.NoError(t, err)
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
	// typed makes a call's result one of value's type, whatever it holds.
	typed := func(value dagql.Typed) func(*dagql.ResultCall) {
		return func(frame *dagql.ResultCall) { frame.Type = dagql.NewResultCallType(value.Type()) }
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

	t.Run("core objects with a content digest", func(t *testing.T) {
		// The same tree, reached by calls that name different commits.
		directory := func(commit, content string) dagql.AnyResult {
			return contentCall("tree", content, typed(&Directory{}), literal(commit), scope(content))
		}
		a, b := directory("one", "same"), directory("two", "same")
		requireDistinctRecipes(a, b)
		require.Equal(t, originOf(a), originOf(b))
		require.Equal(t, originOf(call("make", argument(a))), originOf(call("make", argument(b))))
		require.NotEqual(t, originOf(a), originOf(directory("one", "changed")))
		file := contentCall("file", "same", typed(&File{}))
		require.NotEqual(t, originOf(a), originOf(file), "a File is not a Directory with its content")
	})

	t.Run("module objects and workspaces", func(t *testing.T) {
		// Their content can follow what a view kept, or name a commit, so they
		// are identified by their calls.
		for name, value := range map[string]dagql.Typed{"module object": unit, "workspace": &Workspace{}} {
			made := func(arg, content string) dagql.AnyResult {
				return contentCall("made-"+name, content, typed(value), literal(arg), scope(content))
			}
			require.Equal(t, originOf(made("one", "all")), originOf(made("one", "some")), name)
			require.NotEqual(t, originOf(made("one", "same")), originOf(made("two", "same")), name)
		}
	})

	t.Run("implicit inputs", func(t *testing.T) {
		golang := call("golang")
		first, second := call("currentWorkspace", scope("first")), call("currentWorkspace", scope("second"))
		require.Equal(t, originOf(first), originOf(second))
		for name, change := range map[string][2]func(*dagql.ResultCall){
			"the call's own": {scope("first"), scope("second")},
			"an argument's":  {argument(first), argument(second)},
		} {
			a, b := call("list", receiver(golang), change[0]), call("list", receiver(golang), change[1])
			requireDistinctRecipes(a, b)
			require.Equal(t, originOf(a), originOf(b), name)
		}
		other := call("other")
		require.NotEqual(t, originOf(call("list", receiver(golang))), originOf(call("list", receiver(other))))
		require.NotEqual(t,
			originOf(call("list", receiver(golang), literal("tests"))),
			originOf(call("list", receiver(golang), literal("lint"))))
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
}

// The content digest of what a module's function returned can be made of the call
// too (ModuleFunction.withReturnedContentDigest). It then changes when a view wraps
// the receiver, so an origin that had it would hide from the view what it selected.
func TestArtifactViewOriginsOfWhatAFunctionReturned(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	object := func(name string, call *dagql.ResultCall) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		obj := &ModuleObject{Module: mod, TypeDef: def, Fields: map[string]any{"name": name}}
		call.Type = dagql.NewResultCallType(obj.Type())
		res, err := dagql.NewObjectResultForCall(obj, r.f.dag, call)
		require.NoError(t, err)
		return res
	}
	ref := func(result dagql.AnyResult) *dagql.ResultCallRef {
		t.Helper()
		return &dagql.ResultCallRef{ResultID: resultID(t, result)}
	}
	on := func(receiver dagql.AnyResult, field string, args ...*dagql.ResultCallArg) *dagql.ResultCall {
		t.Helper()
		return &dagql.ResultCall{
			Kind: dagql.ResultCallKindField, Field: field, Receiver: ref(receiver), Args: args,
			Module: &dagql.ResultCallModule{ResultRef: ref(mod), Name: "holder"},
		}
	}
	plain := r.publish(object("left", &dagql.ResultCall{Kind: dagql.ResultCallKindSynthetic, SyntheticOp: "package"}))
	scoped := r.publish(object("left", on(plain, artifactViewField)))
	require.NotEqual(t, resultID(t, plain), resultID(t, scoped))

	var origins artifactViewOrigins
	// originOf also returns the recipe digest of what fn returned.
	originOf := func(fn *ModuleFunction, value dagql.ObjectResult[*ModuleObject]) (origin, recipe string) {
		t.Helper()
		returned, err := fn.withReturnedContentDigest(r.ctx, value)
		require.NoError(t, err)
		frame, err := returned.ResultCall()
		require.NoError(t, err)
		require.NotEmpty(t, frame.ContentDigest())
		dig, err := returned.RecipeDigest(r.ctx)
		require.NoError(t, err)
		origin, err = origins.of(r.ctx, returned)
		require.NoError(t, err)
		return origin, dig.String()
	}

	t.Run("by its call too", func(t *testing.T) {
		fn := r.hook(mod).fn
		require.False(t, fn.hasWorkspaceArgs())
		origin, recipe := originOf(fn, object("Foo", on(plain, "tests")))
		same, wrapped := originOf(fn, object("Foo", on(scoped, "tests")))
		require.NotEqual(t, recipe, wrapped)
		require.Equal(t, origin, same)
		other, _ := originOf(fn, object("Foo", on(plain, "others")))
		require.NotEqual(t, origin, other)
	})
}
