package dangv2

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
)

func TestConvertListPreservesElementType(t *testing.T) {
	t.Parallel()

	stringType := hm.NonNullType{Type: dang.StringType}
	for _, tc := range []struct {
		name     string
		values   []any
		elemType hm.Type
	}{
		{"strings", []any{"first", "second"}, stringType},
		{"empty", []any{}, stringType},
		{"nullable elements", []any{nil, "second"}, dang.StringType},
		{"nested", []any{[]any{"first"}, []any{}}, hm.NonNullType{Type: dang.ListOf(stringType)}},
		{"nested nullable", []any{nil, []any{nil}}, dang.ListOf(dang.StringType)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fieldType := range []hm.Type{
				dang.ListOf(tc.elemType),
				hm.NonNullType{Type: dang.ListOf(tc.elemType)},
			} {
				value, err := (dangConverter{}).convert(t.Context(), tc.values, fieldType)
				require.NoError(t, err)
				require.Equal(t, (hm.NonNullType{Type: dang.ListOf(tc.elemType)}).String(), value.Type().String())

				wantJSON, err := json.Marshal(tc.values)
				require.NoError(t, err)
				gotJSON, err := json.Marshal(value)
				require.NoError(t, err)
				require.JSONEq(t, string(wantJSON), string(gotJSON))
			}
		})
	}
}

func TestConvertMapPreservesValueType(t *testing.T) {
	t.Parallel()

	stringType := hm.NonNullType{Type: dang.StringType}
	for _, tc := range []struct {
		name    string
		json    string
		valType hm.Type
	}{
		{"strings", `{"b": "2", "a": "1"}`, stringType},
		{"empty", `{}`, stringType},
		{"nullable values", `{"a": null, "b": "2"}`, dang.StringType},
		{"lists", `{"a": ["x"], "b": []}`, hm.NonNullType{Type: dang.ListOf(stringType)}},
		{"maps", `{"a": {"x": "y"}, "b": {}}`, hm.NonNullType{Type: dang.MapOf(stringType)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received, err := decodeReceivedJSON([]byte(tc.json))
			require.NoError(t, err)
			value, err := (dangConverter{}).convert(t.Context(), received, hm.NonNullType{Type: dang.MapOf(tc.valType)})
			require.NoError(t, err)
			require.Equal(t, (hm.NonNullType{Type: dang.MapOf(tc.valType)}).String(), value.Type().String())
			gotJSON, err := json.Marshal(value)
			require.NoError(t, err)
			require.JSONEq(t, tc.json, string(gotJSON))
		})
	}
}

// Lists and maps are Dang types as an object's is, told apart by identity: a
// module's own types named List and Map are objects, and a value that isn't a
// list or map is refused where one is declared, not read as an object.
func TestConvertTellsCollectionsFromNamedTypes(t *testing.T) {
	t.Parallel()

	stringType := hm.NonNullType{Type: dang.StringType}
	conv := dangConverter{
		env:     dang.NewValueScope(dang.NewType("Test", dang.ObjectKind)),
		objects: map[receivedObjectKey]dang.Value{},
	}
	for _, name := range []string{"List", "Map"} {
		own := dang.NewType(name, dang.ObjectKind)
		own.Add("name", hm.NewScheme(nil, stringType))
		received, err := decodeReceivedJSON([]byte(`[{"name": "x"}]`))
		require.NoError(t, err)
		val, err := conv.convert(t.Context(), received, hm.NonNullType{Type: dang.ListOf(hm.NonNullType{Type: own})})
		require.NoError(t, err)
		obj, ok := val.(dang.ListValue).Elements[0].(*dang.Object)
		require.True(t, ok)
		require.Same(t, own, obj.Mod)
	}

	for _, tc := range []struct {
		json      string
		fieldType hm.Type
		err       string
	}{
		{`{"name": "x"}`, dang.ListOf(stringType), "expected [String!], got an object"},
		{`"x"`, dang.ListOf(stringType), "expected [String!], got a string"},
		{`"x"`, dang.MapOf(stringType), "expected Map[String!], got a string"},
		{`["x"]`, dang.MapOf(stringType), "expected list type, got Map[String!]"},
	} {
		received, err := decodeReceivedJSON([]byte(tc.json))
		require.NoError(t, err)
		_, err = conv.convert(t.Context(), received, hm.NonNullType{Type: tc.fieldType})
		require.EqualError(t, err, tc.err)
	}
}
