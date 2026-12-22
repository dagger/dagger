package workspace

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const schemaOverlayTOML = `[modules.prefs]
source = "./prefs"

[[modules.prefs.schema-overlay]]
object = "Prefs"
function = "run"
argument = "maxJobs"
default-value = 8

[[modules.prefs.schema-overlay]]
object = "Go"
function = "test"
argument = "tags"
default-value = ["integration", "slow"]

[[env.ci.modules.prefs.schema-overlay]]
object = "prefs"
function = "Run"
argument = "max-jobs"
default-value = 32

[[env.ci.modules.prefs.schema-overlay]]
object = "Go"
function = "test"
argument = "token"
default-value = "env://TOKEN"
`

func TestSchemaOverlayParses(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(schemaOverlayTOML))
	require.NoError(t, err)
	require.Equal(t, []SchemaOverlayEntry{
		{Object: "Prefs", Function: "run", Argument: "maxJobs", DefaultValue: int64(8)},
		{Object: "Go", Function: "test", Argument: "tags", DefaultValue: []any{"integration", "slow"}},
	}, cfg.Modules["prefs"].SchemaOverlay)

	warnings, err := CheckConfigFields([]byte(schemaOverlayTOML), "dagger.toml")
	require.NoError(t, err)
	require.Empty(t, warnings)

	_, err = CheckConfigFields([]byte(`[[modules.prefs.schema-overlay]]
object = "Prefs"
function = "run"
argument = "jobs"
default = 8
`), "dagger.toml")
	require.ErrorContains(t, err, "unknown field modules.prefs.schema-overlay.default")
}

func TestSchemaOverlayEnvReplacesSameTarget(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(schemaOverlayTOML))
	require.NoError(t, err)
	applied, err := ApplyEnvOverlay(cfg, "ci")
	require.NoError(t, err)
	require.Equal(t, []SchemaOverlayEntry{
		{Object: "prefs", Function: "Run", Argument: "max-jobs", DefaultValue: int64(32)},
		{Object: "Go", Function: "test", Argument: "tags", DefaultValue: []any{"integration", "slow"}},
		{Object: "Go", Function: "test", Argument: "token", DefaultValue: "env://TOKEN"},
	}, applied.Modules["prefs"].SchemaOverlay)
	require.Len(t, cfg.Modules["prefs"].SchemaOverlay, 2, "the base config is left as it was")
}

func TestSchemaOverlayIncludeMergesUnderCurrent(t *testing.T) {
	t.Parallel()

	merged := mustMergeIncluded(t, schemaOverlayTOML, `[[modules.prefs.schema-overlay]]
object = "Go"
function = "test"
argument = "tags"
default-value = ["unit"]

[[modules.prefs.schema-overlay]]
object = "Go"
function = "build"
argument = "platform"
default-value = "linux/arm64"
`)
	require.Equal(t, "./prefs", merged.Modules["prefs"].Source)
	require.Equal(t, []SchemaOverlayEntry{
		{Object: "Prefs", Function: "run", Argument: "maxJobs", DefaultValue: int64(8)},
		{Object: "Go", Function: "test", Argument: "tags", DefaultValue: []any{"unit"}},
		{Object: "Go", Function: "build", Argument: "platform", DefaultValue: "linux/arm64"},
	}, merged.Modules["prefs"].SchemaOverlay)
}

func TestSchemaOverlaySerializeRoundTrips(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(schemaOverlayTOML))
	require.NoError(t, err)
	reparsed, err := ParseConfig(SerializeConfig(cfg))
	require.NoError(t, err)
	require.Equal(t, cfg.Modules, reparsed.Modules)
	require.Equal(t, cfg.Env, reparsed.Env)
}

func TestSchemaOverlaySurvivesAndLeavesWithItsModule(t *testing.T) {
	t.Parallel()

	data := []byte(schemaOverlayTOML + `
[modules.other]
source = "./other"
`)
	cfg, err := ParseConfig(data)
	require.NoError(t, err)

	cfg.Modules["other"] = ModuleEntry{Source: "./other", Pin: "abc"}
	updated, err := UpdateConfigBytes(data, cfg)
	require.NoError(t, err)
	reparsed, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, cfg.Modules["prefs"].SchemaOverlay, reparsed.Modules["prefs"].SchemaOverlay)

	delete(cfg.Modules, "prefs")
	delete(cfg.Env, "ci")
	updated, err = UpdateConfigBytes(data, cfg)
	require.NoError(t, err)
	reparsed, err = ParseConfig(updated)
	require.NoError(t, err)
	require.NotContains(t, reparsed.Modules, "prefs")
	require.NoError(t, ValidateEffectiveConfig(reparsed))
}

func TestModuleDefaultsByPath(t *testing.T) {
	t.Parallel()

	overlay := []SchemaOverlayEntry{{Object: "A", Function: "f", Argument: "x", DefaultValue: "y"}}
	settings := map[string]any{"jobs": int64(8)}
	cfg := &Config{Modules: map[string]ModuleEntry{
		"a":      {Source: "./a", Settings: settings, SchemaOverlay: overlay},
		"git":    {Source: "github.com/acme/mod", Pin: "abc", SchemaOverlay: overlay},
		"b":      {Source: "./b", SchemaOverlay: overlay},
		"b-copy": {Source: "b"},
		"b-more": {Source: "./b/"},
		"plain":  {Source: "./plain"},
	}}
	modules, shared := ModuleDefaultsByPath(cfg, "ci")
	require.Equal(t, map[string]ModuleDefaults{
		"ci/a":     {Name: "a", Settings: settings, SchemaOverlay: overlay},
		"ci/plain": {Name: "plain"},
	}, modules)
	require.Equal(t, []string{"ci/b"}, shared)
}
