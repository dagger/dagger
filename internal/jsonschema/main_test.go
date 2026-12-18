package main

import (
	"encoding/json"
	"testing"

	"github.com/invopop/jsonschema"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceSchemaUsesConfigFieldNames(t *testing.T) {
	t.Parallel()

	var targetDef *target
	for i := range targets {
		if targets[i].output == "dagger-workspace.schema.json" {
			targetDef = &targets[i]
			break
		}
	}
	require.NotNil(t, targetDef)

	schema := new(jsonschema.Reflector).Reflect(targetDef.value)
	data, err := json.Marshal(schema)
	require.NoError(t, err)

	out := string(data)
	require.Contains(t, out, `"modules"`)
	require.Contains(t, out, `"defaults_from_dotenv"`)
	require.Contains(t, out, `"legacy-default-path"`)
	require.NotContains(t, out, `"Modules"`)
	require.NotContains(t, out, `"DefaultsFromDotEnv"`)
	require.NotContains(t, out, `"LegacyDefaultPath"`)
}

func TestWorkspaceSchemaAcceptsLegacyEntrypoint(t *testing.T) {
	t.Parallel()

	var targetDef *target
	for i := range targets {
		if targets[i].output == "dagger-workspace.schema.json" {
			targetDef = &targets[i]
			break
		}
	}
	require.NotNil(t, targetDef)

	schema := new(jsonschema.Reflector).Reflect(targetDef.value)
	require.NoError(t, addWorkspaceCompatibilityAliases(schema))
	moduleEntry := schema.Definitions["ModuleEntry"]
	require.NotNil(t, moduleEntry)
	require.NotNil(t, moduleEntry.Properties)

	mainField, ok := moduleEntry.Properties.Get("main")
	require.True(t, ok)
	require.Equal(t, "boolean", mainField.Type)
	require.False(t, mainField.Deprecated)

	got, ok := moduleEntry.Properties.Get("entrypoint")
	require.True(t, ok)
	require.Equal(t, "boolean", got.Type)
	require.True(t, got.Deprecated)
}
