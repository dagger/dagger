package schema

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/recipediff"
)

func TestStoredValue(t *testing.T) {
	storedValue := func(v any, mayHoldID bool, _ any) (recipediff.StoredValue, bool) {
		return (&storedReader{}).value(v, nil, mayHoldID, false)
	}
	handle := func(typeName string, id uint64) string {
		enc, err := call.NewEngineResultID(id, call.NewType(&ast.Type{NamedType: typeName, NonNull: true})).Encode()
		require.NoError(t, err)
		return enc
	}
	str := func(v recipediff.StoredValue) string {
		require.Equal(t, recipediff.StoredScalar, v.Kind)
		return v.Scalar.StringValue
	}

	v, ok := storedValue(nil, true, nil)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredNull, v.Kind)

	// A string is a string, and an ID only where the field can hold one: a
	// declared String that looks like a handle is still a string.
	enc := handle("Directory", 7)
	v, ok = storedValue(enc, true, nil)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredResult, v.Kind)
	require.EqualValues(t, 7, v.Result)
	v, ok = storedValue(enc, false, nil)
	require.True(t, ok)
	require.Equal(t, enc, str(v))
	v, ok = storedValue("plain", true, nil)
	require.True(t, ok)
	require.Equal(t, "plain", str(v))

	for _, scalar := range []any{true, 3, int64(3), 1.5, json.Number("2.5")} {
		v, ok = storedValue(scalar, false, nil)
		require.True(t, ok, "%T", scalar)
		require.Equal(t, recipediff.StoredScalar, v.Kind)
	}

	// A number that was restored from JSON is the number it was, and not a
	// string.
	v, ok = storedValue(json.Number("3"), false, nil)
	require.True(t, ok)
	require.Equal(t, dagql.ResultCallLiteralKindInt, v.Scalar.Kind)
	require.EqualValues(t, 3, v.Scalar.IntValue)
	v, ok = storedValue(json.Number("2.5"), false, nil)
	require.True(t, ok)
	require.Equal(t, dagql.ResultCallLiteralKindFloat, v.Scalar.Kind)
	require.InDelta(t, 2.5, v.Scalar.FloatValue, 0)
	_, ok = storedValue(json.Number("not a number"), false, nil)
	require.False(t, ok, "a number that cannot be read makes the object unread")

	v, ok = storedValue([]any{"a", enc, []any{true}}, true, nil)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredList, v.Kind)
	require.Len(t, v.Items, 3)
	require.Equal(t, recipediff.StoredResult, v.Items[1].Kind)

	v, ok = storedValue(map[string]any{"key": enc}, true, nil)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredMap, v.Kind)
	require.Equal(t, recipediff.StoredResult, v.Entries["key"].Kind)

	// What is not read makes the whole object unread: the walk goes by its calls.
	_, ok = storedValue(struct{}{}, true, nil)
	require.False(t, ok)
	_, ok = storedValue([]any{struct{}{}}, true, nil)
	require.False(t, ok)
	_, ok = storedValue(map[string]any{collectionBaseKey: enc}, true, nil)
	require.False(t, ok, "the base of an inline collection is not read")
	_, ok = storedValue((*call.ID)(nil), true, nil)
	require.False(t, ok)
}

func TestMayHoldIDs(t *testing.T) {
	require.True(t, mayHoldIDs(nil, false), "a private field has no type")
	require.True(t, mayHoldIDs(&core.TypeDef{Kind: core.TypeDefKindObject}, true))
	require.True(t, mayHoldIDs(&core.TypeDef{Kind: core.TypeDefKindInterface}, true))
	require.False(t, mayHoldIDs(&core.TypeDef{Kind: core.TypeDefKindString}, true))
	require.False(t, mayHoldIDs(&core.TypeDef{Kind: core.TypeDefKindInteger}, true))
}

func TestStoredOf(t *testing.T) {
	require.Nil(t, storedOf(nil, nil))
	require.Nil(t, storedOf(&core.ModuleObject{}, nil), "an object with no type is not read")

	stored := storedOf(&core.ModuleObject{
		TypeDef: &core.ObjectTypeDef{},
		Fields:  map[string]any{"b": "x", "a": true},
	}, nil)
	require.NotNil(t, stored)
	require.Len(t, stored.Fields, 2)
	require.Equal(t, "a", stored.Fields[0].Name, "in the order of the names, whatever the map's")
	require.Equal(t, "b", stored.Fields[1].Name)

	// A field in a shape that is not read leaves the object unread.
	require.Nil(t, storedOf(&core.ModuleObject{
		TypeDef: &core.ObjectTypeDef{},
		Fields:  map[string]any{"a": struct{}{}},
	}, nil))
}

// The handle of a module object is read by the object's fields where the content
// digest takes it so: in a field the module declares as an object, whichever
// module the object is of, and in a private field, if it is one of the module's
// own, wherever in the field's value it is. Any other handle is the handle of a
// result.
func TestStoredReaderReadsModuleObjectsByTheirFields(t *testing.T) {
	handle := func(id uint64) string {
		enc, err := call.NewEngineResultID(id, call.NewType(&ast.Type{NamedType: "Thing", NonNull: true})).Encode()
		require.NoError(t, err)
		return enc
	}
	type asked struct {
		id      uint64
		ownOnly bool
	}
	var calls []asked
	holder := &core.ModuleObject{TypeDef: &core.ObjectTypeDef{}}
	// Results 1 and 2 are module objects of the holder's module, made by other
	// calls and holding the same. Result 3 is a module object of another module.
	// Result 4 is no module object.
	objects := func(h *core.ModuleObject, id *call.ID, ownOnly bool) (recipediff.StoredValue, bool) {
		require.Same(t, holder, h)
		calls = append(calls, asked{id.EngineResultID(), ownOnly})
		if n := id.EngineResultID(); n == 1 || n == 2 || n == 3 && !ownOnly {
			return recipediff.StoredValue{Kind: recipediff.StoredMap, Type: "Thing", Entries: map[string]recipediff.StoredValue{
				"name": {Kind: recipediff.StoredScalar, Scalar: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: "same"}},
			}}, true
		}
		return recipediff.StoredValue{}, false
	}
	r := &storedReader{holder: holder, objects: objects}
	object := &core.TypeDef{Kind: core.TypeDefKindObject}

	t.Run("a private field", func(t *testing.T) {
		calls = nil
		v, ok := r.value([]any{handle(1), map[string]any{"deep": handle(2)}, handle(3), handle(4)}, nil, true, true)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredList, v.Kind)
		require.Equal(t, []asked{{1, true}, {2, true}, {3, true}, {4, true}}, calls, "every handle in it is asked about, for the module's own objects")

		one, deep := v.Items[0], v.Items[1].Entries["deep"]
		require.Equal(t, recipediff.StoredMap, one.Kind)
		require.Equal(t, "Thing", one.Type)
		require.Equal(t, "same", one.Entries["name"].Scalar.StringValue)
		require.Equal(t, one, deep, "objects made by other calls that hold the same are read alike")
		require.Equal(t, recipediff.StoredResult, v.Items[2].Kind, "an object of another module is a handle: it is not the module's own")
		require.EqualValues(t, 3, v.Items[2].Result)
		require.Equal(t, recipediff.StoredResult, v.Items[3].Kind, "so is a result that is no module object")
	})

	t.Run("a declared field", func(t *testing.T) {
		calls = nil
		v, ok := r.value(handle(3), object, true, false)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredMap, v.Kind, "an object of any module, in a field declared as an object")
		require.Equal(t, []asked{{3, false}}, calls)

		calls = nil
		v, ok = r.value(handle(4), object, true, false)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredResult, v.Kind)

		// An interface holds the objects that implement it.
		calls = nil
		v, ok = r.value(handle(1), &core.TypeDef{Kind: core.TypeDefKindInterface}, true, false)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredMap, v.Kind)
	})

	t.Run("a value no type declares as an object", func(t *testing.T) {
		calls = nil
		// A key of a map that no type of the module says anything about, and the
		// keys of a collection.
		v, ok := r.value(map[string]any{"key": handle(1)}, nil, true, false)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredResult, v.Entries["key"].Kind)
		v, ok = r.value(handle(1), &core.TypeDef{Kind: core.TypeDefKindString}, true, false)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredResult, v.Kind)
		require.Empty(t, calls, "nothing was asked about them")
	})

	t.Run("an object stored inline", func(t *testing.T) {
		// A declared object is stored by a handle, or inline as a map, whichever
		// the SDK made of it: the content digest takes both by its type, its module
		// and its fields. They are read alike.
		byHandle, ok := r.value(handle(1), object, true, false)
		require.True(t, ok)
		inline, ok := r.inline(map[string]any{"name": "same"}, &core.ObjectTypeDef{Name: "Thing"}, true, false)
		require.True(t, ok)
		require.Equal(t, byHandle, inline)

		// A map that no type says anything about is data: it has no type.
		data, ok := r.inline(map[string]any{"name": "same"}, nil, true, false)
		require.True(t, ok)
		require.Empty(t, data.Type)
		require.Equal(t, inline.Entries, data.Entries)
	})

	t.Run("no reader", func(t *testing.T) {
		v, ok := (&storedReader{holder: holder}).value(handle(1), nil, true, true)
		require.True(t, ok)
		require.Equal(t, recipediff.StoredResult, v.Kind)
	})
}
