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
	handle := func(typeName string, id uint64) string {
		enc, err := call.NewEngineResultID(id, call.NewType(&ast.Type{NamedType: typeName, NonNull: true})).Encode()
		require.NoError(t, err)
		return enc
	}
	str := func(v recipediff.StoredValue) string {
		require.Equal(t, recipediff.StoredScalar, v.Kind)
		return v.Scalar.StringValue
	}

	v, ok := storedValue(nil, true)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredNull, v.Kind)

	// A string is a string, and an ID only where the field can hold one: a
	// declared String that looks like a handle is still a string.
	enc := handle("Directory", 7)
	v, ok = storedValue(enc, true)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredResult, v.Kind)
	require.EqualValues(t, 7, v.Result)
	v, ok = storedValue(enc, false)
	require.True(t, ok)
	require.Equal(t, enc, str(v))
	v, ok = storedValue("plain", true)
	require.True(t, ok)
	require.Equal(t, "plain", str(v))

	for _, scalar := range []any{true, 3, int64(3), 1.5, json.Number("2.5")} {
		v, ok = storedValue(scalar, false)
		require.True(t, ok, "%T", scalar)
		require.Equal(t, recipediff.StoredScalar, v.Kind)
	}

	// A number that was restored from JSON is the number it was, and not a
	// string.
	v, ok = storedValue(json.Number("3"), false)
	require.True(t, ok)
	require.Equal(t, dagql.ResultCallLiteralKindInt, v.Scalar.Kind)
	require.EqualValues(t, 3, v.Scalar.IntValue)
	v, ok = storedValue(json.Number("2.5"), false)
	require.True(t, ok)
	require.Equal(t, dagql.ResultCallLiteralKindFloat, v.Scalar.Kind)
	require.InDelta(t, 2.5, v.Scalar.FloatValue, 0)
	_, ok = storedValue(json.Number("not a number"), false)
	require.False(t, ok, "a number that cannot be read makes the object unread")

	v, ok = storedValue([]any{"a", enc, []any{true}}, true)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredList, v.Kind)
	require.Len(t, v.Items, 3)
	require.Equal(t, recipediff.StoredResult, v.Items[1].Kind)

	v, ok = storedValue(map[string]any{"key": enc}, true)
	require.True(t, ok)
	require.Equal(t, recipediff.StoredMap, v.Kind)
	require.Equal(t, recipediff.StoredResult, v.Entries["key"].Kind)

	// What is not read makes the whole object unread: the walk goes by its calls.
	_, ok = storedValue(struct{}{}, true)
	require.False(t, ok)
	_, ok = storedValue([]any{struct{}{}}, true)
	require.False(t, ok)
	_, ok = storedValue(map[string]any{collectionBaseKey: enc}, true)
	require.False(t, ok, "the base of an inline collection is not read")
	_, ok = storedValue((*call.ID)(nil), true)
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
	require.Nil(t, storedOf(nil))
	require.Nil(t, storedOf(&core.ModuleObject{}), "an object with no type is not read")

	stored := storedOf(&core.ModuleObject{
		TypeDef: &core.ObjectTypeDef{},
		Fields:  map[string]any{"b": "x", "a": true},
	})
	require.NotNil(t, stored)
	require.Len(t, stored.Fields, 2)
	require.Equal(t, "a", stored.Fields[0].Name, "in the order of the names, whatever the map's")
	require.Equal(t, "b", stored.Fields[1].Name)

	// A field in a shape that is not read leaves the object unread.
	require.Nil(t, storedOf(&core.ModuleObject{
		TypeDef: &core.ObjectTypeDef{},
		Fields:  map[string]any{"a": struct{}{}},
	}))
}
