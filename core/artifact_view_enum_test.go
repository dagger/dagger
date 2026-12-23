package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// The view reads the keys to build its cache key, before its field has a call,
// and reading enum keys needs one.
func TestArtifactViewFiltersEnumKeys(t *testing.T) {
	ctx, cache, srv, base := artifactViewTestCollection(t)
	def := NewEnumTypeDef("Status", "", dagql.ObjectResult[*SourceMap]{})
	for _, name := range []string{"READY", "DONE"} {
		member := NewEnumMemberTypeDef(name, name, "", nil, dagql.ObjectResult[*SourceMap]{})
		def.Members = append(def.Members, newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-"+name, member))
	}
	defResult := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-def", def)
	enum := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-typedef", (&TypeDef{}).WithEnum(defResult))

	list := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-list", &ListTypeDef{ElementTypeDef: enum})
	keys := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-keys", (&TypeDef{}).WithListOf(list))
	item := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-item", NewObjectTypeDef("Item", "", nil))
	itemType := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-item-type", (&TypeDef{}).WithObjectTypeDef(item))
	arg := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-arg", &FunctionArg{Name: "name", OriginalName: "name", TypeDef: enum})
	typ := NewObjectTypeDef("Choices", "", nil)
	typ.Collection = &CollectionConfig{Enabled: true}
	typ.Fields = dagql.ObjectResultArray[*FieldTypeDef]{newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-field", &FieldTypeDef{Name: "keys", OriginalName: "Keys", TypeDef: keys})}
	typ.Functions = dagql.ObjectResultArray[*Function]{newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-get", &Function{Name: "get", OriginalName: "Get", ReturnType: itemType, Args: dagql.ObjectResultArray[*FunctionArg]{arg}})}
	typ = newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-type", typ).Self()

	mod := base.Self().Module.Self()
	module := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-module", &Module{NameField: "test", Source: mod.Source, Deps: mod.Deps, EnumDefs: dagql.ObjectResultArray[*TypeDef]{enum}})
	obj := &ModuleObject{Module: module, TypeDef: typ, Fields: map[string]any{"Keys": []any{"READY", "DONE"}}}
	class := dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: obj})
	viewField, err := obj.artifactViewField()
	require.NoError(t, err)
	viewField.Spec.Module, viewField.Spec.ModuleProvider = nil, nil
	class.Install(viewField)
	srv.InstallObject(class)
	value := newTypeDefAttachedResult(t, ctx, cache, srv, "enum-view-value", obj)

	view, err := newArtifactView(artifactViewState{Rules: []artifactViewRule{{Dimension: "/choices", Type: typ.Name, Keys: []string{"DONE"}, UniqueType: true}}})
	require.NoError(t, err)
	input, err := view.input()
	require.NoError(t, err)
	var filtered dagql.AnyObjectResult
	require.NoError(t, srv.Select(ctx, value, &filtered, dagql.Selector{Field: artifactViewField, Args: []dagql.NamedInput{{Name: "view", Value: input}}}))
	collection, ok := dagql.UnwrapAs[*ModuleObject](filtered)
	require.True(t, ok)
	require.Equal(t, []any{"DONE"}, collection.Fields["Keys"])
}
