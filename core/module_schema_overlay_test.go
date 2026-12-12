package core

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core/workspace"
)

func TestSchemaOverlayDefaultValueDoesNotCoerce(t *testing.T) {
	for _, tc := range []struct {
		kind  TypeDefKind
		value any
		fits  bool
	}{
		{TypeDefKindInteger, json.Number("8"), true},
		{TypeDefKindInteger, "8", false},
		{TypeDefKindInteger, json.Number("1.5"), false},
		{TypeDefKindFloat, json.Number("1.5"), true},
		{TypeDefKindFloat, "1.5", false},
		{TypeDefKindBoolean, true, true},
		{TypeDefKindBoolean, "true", false},
		{TypeDefKindString, "x", true},
		{TypeDefKindString, json.Number("8"), false},
	} {
		_, err := (&Module{}).schemaOverlayDefaultValue(&TypeDef{Kind: tc.kind}, tc.value)
		require.Equal(t, tc.fits, err == nil, "%s %#v: %v", tc.kind, tc.value, err)
	}
}

func TestSchemaOverlayEntryNeedsAFunction(t *testing.T) {
	err := (&Module{NameField: "prefs"}).ApplySchemaOverlay(t.Context(), nil, []workspace.SchemaOverlayEntry{
		{Object: "Prefs", Argument: "jobs", DefaultValue: json.Number("8")},
	})
	require.EqualError(t, err, "modules.prefs.schema-overlay[0]: function is required: a constructor argument takes a module setting instead")
}

func TestMayNameObject(t *testing.T) {
	overlay := func(value any) workspace.ModuleDefaults {
		return workspace.ModuleDefaults{SchemaOverlay: []workspace.SchemaOverlayEntry{{DefaultValue: value}}}
	}
	require.True(t, mayNameObject(overlay("env://TOKEN")))
	require.True(t, mayNameObject(overlay([]any{"./a", "./b"})))
	require.False(t, mayNameObject(overlay(json.Number("8"))))
	require.False(t, mayNameObject(overlay([]any{true})))
	require.True(t, mayNameObject(workspace.ModuleDefaults{Settings: map[string]any{"jobs": int64(8), "token": "env://TOKEN"}}))
	require.False(t, mayNameObject(workspace.ModuleDefaults{Settings: map[string]any{"jobs": int64(8), "race": true}}))
}
