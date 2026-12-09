package workspace

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const functionSettingsConfig = `[modules.prefs]
source = "./prefs"

[modules.prefs.settings]
jobs = 8

[modules.prefs.functions.build.settings]
platform = "linux/arm64"
token = "env://GH_TOKEN"

[modules.prefs.objects.Go.functions.test.settings]
race = true

[env.ci.modules.prefs.functions.build.settings]
platform = "linux/amd64"
`

func TestFunctionSettingsParseAndSerialize(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(functionSettingsConfig))
	require.NoError(t, err)
	entry := cfg.Modules["prefs"]
	require.Equal(t, map[string]ObjectEntry{
		"": {Functions: map[string]FunctionEntry{
			"build": {Settings: map[string]any{"platform": "linux/arm64", "token": "env://GH_TOKEN"}},
		}},
		"Go": {Functions: map[string]FunctionEntry{
			"test": {Settings: map[string]any{"race": true}},
		}},
	}, entry.FunctionSettings())
	require.Nil(t, ModuleEntry{Settings: map[string]any{"jobs": 8}}.FunctionSettings())

	reparsed, err := ParseConfig(SerializeConfig(cfg))
	require.NoError(t, err)
	require.Equal(t, cfg, reparsed)

	value, err := ReadConfigValue(SerializeConfig(cfg), "modules.prefs.objects.Go.functions.test.settings.race")
	require.NoError(t, err)
	require.Equal(t, "true", value)
}

func TestFunctionSettingsOverlays(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(functionSettingsConfig))
	require.NoError(t, err)

	applied, err := ApplyEnvOverlay(cfg, "ci")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"platform": "linux/amd64", "token": "env://GH_TOKEN"}, applied.Modules["prefs"].Functions["build"].Settings)
	require.Equal(t, "linux/arm64", cfg.Modules["prefs"].Functions["build"].Settings["platform"], "the overlay must not change the base config")

	user, err := ApplyUserOverlay(cfg, &UserWorkspaceOverlay{Modules: map[string]EnvModuleOverlay{
		"prefs": {Objects: map[string]ObjectEntry{"Go": {Functions: map[string]FunctionEntry{"test": {Settings: map[string]any{"race": false}}}}}},
	}})
	require.NoError(t, err)
	require.Equal(t, false, user.Modules["prefs"].Objects["Go"].Functions["test"].Settings["race"])
	require.Equal(t, "linux/arm64", user.Modules["prefs"].Functions["build"].Settings["platform"])

	cased, err := ApplyEnvOverlay(&Config{
		Modules: map[string]ModuleEntry{"prefs": {Source: "./prefs", Functions: map[string]FunctionEntry{"build": {Settings: map[string]any{"platform": "a"}}}}},
		Env:     map[string]EnvOverlay{"ci": {Modules: map[string]EnvModuleOverlay{"prefs": {Functions: map[string]FunctionEntry{"Build": {Settings: map[string]any{"platform": "b"}}}}}}},
	}, "ci")
	require.NoError(t, err)
	require.Equal(t, map[string]FunctionEntry{"build": {Settings: map[string]any{"platform": "b"}}}, cased.Modules["prefs"].Functions, "names that differ in case merge, the later layer winning")

	merged := mustMergeIncluded(t, functionSettingsConfig, `[modules.prefs.functions.build.settings]
platform = "linux/riscv64"

[[include]]
source = "../base/dagger.toml"
`)
	require.Equal(t, map[string]any{"platform": "linux/riscv64", "token": "env://GH_TOKEN"}, merged.Modules["prefs"].Functions["build"].Settings)
	require.Equal(t, true, merged.Modules["prefs"].Objects["Go"].Functions["test"].Settings["race"])
}

func TestFunctionSettingsWriteAndDelete(t *testing.T) {
	t.Parallel()

	data := []byte("[modules.prefs]\nsource = \"./prefs\"\n")
	for _, setting := range []string{"jobs", "build.platform", "Go.test.race"} {
		parts := SettingConfigPath("prefs", setting)
		module, name, ok := ModuleSettingName(parts)
		require.True(t, ok)
		require.Equal(t, "prefs", module)
		require.Equal(t, setting, name)

		var err error
		data, err = WriteConfigValue(data, JoinConfigPath(parts...), "true")
		require.NoError(t, err)
	}
	data, err := WriteConfigValue(data, "env.ci.modules.prefs.functions.build.settings.platform", "linux/amd64")
	require.NoError(t, err)

	cfg, err := ParseConfig(data)
	require.NoError(t, err)
	require.Equal(t, true, cfg.Modules["prefs"].Settings["jobs"])
	require.Equal(t, true, cfg.Modules["prefs"].Functions["build"].Settings["platform"])
	require.Equal(t, true, cfg.Modules["prefs"].Objects["Go"].Functions["test"].Settings["race"])
	require.Equal(t, "linux/amd64", cfg.Env["ci"].Modules["prefs"].Functions["build"].Settings["platform"])

	_, err = WriteConfigValue(data, "modules.prefs.functions.build.platform", "x")
	require.Error(t, err)

	data, err = DeleteConfigValue(data, "modules.prefs.objects.Go.functions.test.settings.race")
	require.NoError(t, err)
	require.NotContains(t, string(data), "objects")

	user, err := WriteUserConfigValue(nil, "github.com/acme/app", "modules.prefs.functions.build.settings.platform", "linux/arm64", nil)
	require.NoError(t, err)
	userCfg, err := ParseUserConfig(user)
	require.NoError(t, err)
	require.Equal(t, "linux/arm64", userCfg.Workspaces["github.com/acme/app"].Modules["prefs"].Functions["build"].Settings["platform"])
}

func TestFunctionSettingsSurviveStructuredUpdates(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(functionSettingsConfig))
	require.NoError(t, err)
	cfg.Modules["other"] = ModuleEntry{Source: "./other"}
	updated, err := UpdateConfigBytes([]byte(functionSettingsConfig), cfg)
	require.NoError(t, err)
	reparsed, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, cfg.Modules["prefs"], reparsed.Modules["prefs"])

	delete(cfg.Modules, "prefs")
	delete(cfg.Env, "ci")
	updated, err = UpdateConfigBytes([]byte(functionSettingsConfig), cfg)
	require.NoError(t, err)
	require.NotContains(t, string(updated), "prefs")
}
