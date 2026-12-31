package core

import (
	"context"
	"reflect"
	"testing"

	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// A part of a walk is walked as its whole is: each field of the whole but the
// hash it accumulates is carried into a part, so that a walk that leaves
// observed directories out, counts a module's code as it says, holds the places
// it meets or describes what it hashes does the same inside each object it walks.
func TestCollectedContentPartKeepsTheWalk(t *testing.T) {
	t.Parallel()

	// A field added to CollectedContent is carried into part, or is left out on
	// purpose, as the hash and the digest are, and this count says so.
	assert.Equal(t, reflect.TypeFor[CollectedContent]().NumField(), 9)

	content := NewCollectedContent(new(dagql.HeldDigests))
	content.held = &heldObjects{}
	content.leaveOut = func(context.Context, *call.ID) (digest.Digest, error) { return "stand-in", nil }
	content.describer = &contentDescriber{}
	content.codeOf = func(context.Context, dagql.ObjectResult[*Module]) (digest.Digest, bool, error) {
		return "code", true, nil
	}

	part := content.part()
	assert.Assert(t, part.digests == content.digests)
	assert.Assert(t, part.held == content.held)
	assert.Assert(t, part.describer == content.describer)
	assert.Assert(t, part.leaveOut != nil, "a part leaves observed directories out too")
	standIn, err := part.leaveOut(t.Context(), nil)
	assert.NilError(t, err)
	assert.Equal(t, standIn, digest.Digest("stand-in"))
	assert.Assert(t, part.codeOf != nil, "a part counts a module's code as its whole does")
	code, own, err := part.codeOf(t.Context(), dagql.ObjectResult[*Module]{})
	assert.NilError(t, err)
	assert.Assert(t, own)
	assert.Equal(t, code, digest.Digest("code"))
	// What one part collects is what the others and the whole have collected.
	part.objects[collectedObject{typeName: "T"}] = objectContent{digest: "collected"}
	assert.Equal(t, content.objects[collectedObject{typeName: "T"}].digest, digest.Digest("collected"))
	part.moduleDigests[nil] = scopedModule{digest: "scoped"}
	assert.Equal(t, content.moduleDigests[nil].digest, digest.Digest("scoped"))
}

func TestCollectedContentCollectUnknownAnyResult(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cacheIface, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	ctx = dagql.ContextWithCache(ctx, cacheIface)
	sc := cacheIface
	root := &Query{}
	testSrv := &moduleObjectTestServer{
		mockServer: &mockServer{},
		cache:      sc,
		root:       root,
	}
	root.Server = testSrv
	dag := newCoreDagqlServerForTest(t, root)
	testSrv.dag = dag
	ctx = ContextWithQuery(ctx, root)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "collect-unknown-client",
		SessionID: "test-session",
	})

	resCall := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "collectUnknown",
		Type:        dagql.NewResultCallType(dagql.String("").Type()),
	}
	detached, err := dagql.NewResultForCall(dagql.String("value"), resCall)
	assert.NilError(t, err)
	res, err := sc.AttachResult(ctx, "test-session", dag, detached)
	assert.NilError(t, err)
	content := NewCollectedContent(new(dagql.HeldDigests))
	assert.NilError(t, content.CollectUnknown(ctx, res))
	assert.Assert(t, content.Digest() != "")
}

// The cache takes results with the same content digest for one another, so
// objects must share one only if they are of the same type of the same module
// with the same fields.
func TestCollectContentIdentifiesObjects(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	dag := newCoreDagqlServerForTest(t, root)
	server.dag = dag
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = ContextWithQuery(ctx, root)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "collect-content-client", SessionID: "collect-content-session"})
	installModuleObjectTestModuleClass(dag)
	installTypeDefTestClasses(dag)

	newModule := func(name string, defs ...*ObjectTypeDef) dagql.ObjectResult[*Module] {
		mod := &Module{NameField: name, OriginalName: name, Deps: NewSchemaBuilder(root, nil)}
		for _, def := range defs {
			obj := newTypeDefDetachedResult(t, dag, name+"-"+def.Name+"-object", def)
			mod.ObjectDefs = append(mod.ObjectDefs, newTypeDefDetachedResult(t, dag, name+"-"+def.Name+"-type", (&TypeDef{}).WithObjectTypeDef(obj)))
		}
		return newTypeDefAttachedResult(t, ctx, cache, dag, name+"-module", mod)
	}
	digestOf := func(t *testing.T, typ *ModuleObjectType, fields map[string]any, views ...*ArtifactView) string {
		t.Helper()
		obj := &ModuleObject{Module: typ.mod, TypeDef: typ.typeDef, Fields: fields}
		if len(views) > 0 {
			obj.ArtifactView = views[0]
		}
		res, err := dagql.NewResultForCall(obj, moduleObjectTestSyntheticCall("make-"+typ.typeDef.Name, obj))
		assert.NilError(t, err)
		content := NewCollectedContent(new(dagql.HeldDigests))
		assert.NilError(t, typ.CollectContent(dagql.ContextWithCall(ctx, moduleObjectTestSyntheticCall("parent", obj)), res, content))
		return content.Digest().String()
	}

	childA := NewObjectTypeDef("ChildA", "", nil)
	childB := NewObjectTypeDef("ChildB", "", nil)
	mod := newModule("mod", childA, childB)
	other := newModule("other", childA, childB)
	typ := func(mod dagql.ObjectResult[*Module], name string) *ModuleObjectType {
		return &ModuleObjectType{mod: mod, typeDef: NewObjectTypeDef(name, "", nil)}
	}
	parentWith := func(child *ObjectTypeDef) *ModuleObjectType {
		childType := newTypeDefDetachedResult(t, dag, "child-"+child.Name, (&TypeDef{}).WithObjectTypeDef(
			newTypeDefDetachedResult(t, dag, "child-object-"+child.Name, child)))
		def := NewObjectTypeDef("Parent", "", nil)
		def.Fields = append(def.Fields, newTypeDefDetachedResult(t, dag, "child-field-"+child.Name, NewFieldTypeDef("child", childType, "", nil)))
		return &ModuleObjectType{mod: mod, typeDef: def}
	}
	fields := map[string]any{"subnet": 89}
	nested := map[string]any{"child": map[string]any{"n": 1}}

	// A type with one field, tags, an optional list of strings.
	text := newTypeDefAttachedResult(t, ctx, cache, dag, "text", (&TypeDef{}).WithKind(TypeDefKindString))
	tags := (&TypeDef{}).WithListTypeDef(newTypeDefAttachedResult(t, ctx, cache, dag, "tags-list",
		&ListTypeDef{ElementTypeDef: text})).WithOptional(true)
	tagsDef := NewObjectTypeDef("Tagged", "", nil)
	tagsDef.Fields = append(tagsDef.Fields, newTypeDefDetachedResult(t, dag, "tags-field",
		NewFieldTypeDef("tags", newTypeDefAttachedResult(t, ctx, cache, dag, "tags-type", tags), "", nil)))
	tagged := &ModuleObjectType{mod: mod, typeDef: tagsDef}

	// Values that hold nothing are still different values.
	for name, tc := range map[string]struct {
		typ  *ModuleObjectType
		a, b map[string]any
	}{
		"a null list and an empty one": {tagged,
			map[string]any{"tags": nil}, map[string]any{"tags": []any{}}},
		"a private empty list and an empty object": {typ(mod, "EngineDev"),
			map[string]any{"state": []any{}}, map[string]any{"state": map[string]any{}}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Assert(t, digestOf(t, tc.typ, tc.a) != digestOf(t, tc.typ, tc.b))
			assert.Equal(t, digestOf(t, tc.typ, tc.a), digestOf(t, tc.typ, tc.a))
		})
	}

	for name, tc := range map[string]struct {
		a, b       *ModuleObjectType
		fields     map[string]any
		sameDigest bool
	}{
		"one type of one module":       {typ(mod, "EngineDev"), typ(mod, "EngineDev"), fields, true},
		"two types of one module":      {typ(mod, "EngineDev"), typ(mod, "DaggerEngine"), fields, false},
		"one type name in two modules": {typ(mod, "EngineDev"), typ(other, "EngineDev"), fields, false},
		"nested objects of two types":  {parentWith(childA), parentWith(childB), nested, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.sameDigest, digestOf(t, tc.a, tc.fields) == digestOf(t, tc.b, tc.fields))
		})
	}

	// The same fields under another view select other artifacts.
	t.Run("one object under two views", func(t *testing.T) {
		view := func(key string) *ArtifactView {
			return &ArtifactView{state: artifactViewState{Selections: map[string][]string{"origin": {key}}}}
		}
		obj := typ(mod, "EngineDev")
		assert.Equal(t, digestOf(t, obj, fields, view("a")), digestOf(t, obj, fields, view("a")))
		assert.Assert(t, digestOf(t, obj, fields, view("a")) != digestOf(t, obj, fields, view("b")))
		assert.Assert(t, digestOf(t, obj, fields, view("a")) != digestOf(t, obj, fields))
	})

	// A read of a field tells no value, an empty list and an empty map apart.
	t.Run("absent and empty values", func(t *testing.T) {
		str := newTypeDefAttachedResult(t, ctx, cache, dag, "str", (&TypeDef{}).WithKind(TypeDefKindString).WithOptional(true))
		list := newTypeDefAttachedResult(t, ctx, cache, dag, "str-list", &ListTypeDef{ElementTypeDef: str})
		def := NewObjectTypeDef("Listing", "", nil)
		def.Fields = append(def.Fields, newTypeDefDetachedResult(t, dag, "items-field", NewFieldTypeDef("items",
			newTypeDefAttachedResult(t, ctx, cache, dag, "items-type", (&TypeDef{}).WithListOf(list).WithOptional(true)), "", nil)))
		listing := &ModuleObjectType{mod: mod, typeDef: def}
		for name, pair := range map[string][2]map[string]any{
			"no list and an empty one":      {{"items": nil}, {"items": []any{}}},
			"an empty list and a null item": {{"items": []any{}}, {"items": []any{nil}}},
			"a null item after and before":  {{"items": []any{"a", nil}}, {"items": []any{nil, "a"}}},
			"a private map and list":        {{"held": map[string]any{}}, {"held": []any{}}},
			"a private null and empty list": {{"held": nil}, {"held": []any{}}},
			"private lists nested two ways": {{"held": []any{[]any{"a"}, "b"}}, {"held": []any{[]any{"a", "b"}}}},
			// The bytes of one key, its value and the next key, as one key.
			"private keys holding delimiters": {
				{"held": map[string]any{"a": 1, "b\x002\x00\x00c": 3}},
				{"held": map[string]any{"a\x001\x00\x00b": 2, "c": 3}},
			},
		} {
			assert.Assert(t, digestOf(t, listing, pair[0]) != digestOf(t, listing, pair[1]), name)
		}
	})
}

// Two runs of one step hold two values, so objects a function returns with
// equal scalars, each holding the result of its own run, are two.
func TestCollectContentTellsRunsApart(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	dag := newCoreDagqlServerForTest(t, root)
	server.dag = dag
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = ContextWithQuery(ctx, root)
	installModuleObjectTestModuleClass(dag)
	installTypeDefTestClasses(dag)
	inSession := func(id string) context.Context {
		return engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: id + "-client", SessionID: id})
	}
	a, b := inSession("collect-runs-a"), inSession("collect-runs-b")

	// The first run's result requires a handle only session a holds, so
	// session b runs the step again.
	handle := dagql.SessionResourceHandle(digest.FromString("collect-runs").String())
	assert.NilError(t, cache.BindSessionResource(a, "collect-runs-a", "collect-runs-a-client", handle, "a"))
	run := func(ctx context.Context, session string, guarded bool) dagql.AnyResult {
		t.Helper()
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "build", Type: dagql.NewResultCallType((&TypeDef{}).Type())}
		res, err := cache.GetOrInitCall(ctx, session, dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
			built, err := dagql.NewObjectResultForCall(&TypeDef{}, dag, frame)
			if err != nil || !guarded {
				return built, err
			}
			return built.WithSessionResourceHandleAny(ctx, handle)
		})
		assert.NilError(t, err)
		return res
	}
	first := run(a, "collect-runs-a", true)
	second := run(b, "collect-runs-b", false)

	mod := newTypeDefAttachedResult(t, a, cache, dag, "runs-module", &Module{NameField: "runs", OriginalName: "runs", Deps: NewSchemaBuilder(root, nil)})
	typ := &ModuleObjectType{mod: mod, typeDef: NewObjectTypeDef("Built", "", nil)}
	digestOf := func(held dagql.AnyResult) string {
		t.Helper()
		obj := &ModuleObject{Module: mod, TypeDef: typ.typeDef, Fields: map[string]any{"subnet": 89, "held": held}}
		res, err := dagql.NewResultForCall(obj, moduleObjectTestSyntheticCall("make-built", obj))
		assert.NilError(t, err)
		content := NewCollectedContent(new(dagql.HeldDigests))
		assert.NilError(t, typ.CollectContent(dagql.ContextWithCall(a, moduleObjectTestSyntheticCall("parent", obj)), res, content))
		return content.Digest().String()
	}
	assert.Equal(t, digestOf(first), digestOf(first))
	assert.Assert(t, digestOf(first) != digestOf(second))
}
