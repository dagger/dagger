package daggercmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"

	workspacepkg "github.com/dagger/dagger/core/workspace"
)

func TestWorkspaceSettingWriteValue(t *testing.T) {
	listSetting := workspaceSetting{Module: "vitest", Key: "tags", IsList: true}
	scalarSetting := workspaceSetting{Module: "aws", Key: "region"}

	t.Run("a single value for a scalar setting passes through unchanged", func(t *testing.T) {
		for _, value := range []string{"plain", "a,b", "[abc]*", ""} {
			got, values, err := workspaceSettingWriteValue(scalarSetting, []string{value})
			require.NoError(t, err)
			require.Equal(t, value, got)
			require.Nil(t, values)
		}
	})

	t.Run("a single value for a list setting becomes an explicit list", func(t *testing.T) {
		for value, want := range map[string][]string{
			".":                 {"."},
			"a,b":               {"a", "b"},
			"[.]":               {"."},
			"[a, b]":            {"a", "b"},
			`["a,b", "c"]`:      {"a,b", "c"},
			`["C:\foo"]`:        {`C:\foo`},
			"[abc]*":            {"[abc]*"},
			"smoke, regression": {"smoke", "regression"},
		} {
			got, values, err := workspaceSettingWriteValue(listSetting, []string{value})
			require.NoError(t, err, value)
			require.Empty(t, got, value)
			require.Equal(t, want, values, value)
		}
	})

	t.Run("an empty list writes the [] value with an empty explicit list", func(t *testing.T) {
		value, values, err := workspaceSettingWriteValue(listSetting, []string{"[]"})
		require.NoError(t, err)
		require.Equal(t, "[]", value)
		require.NotNil(t, values)
		require.Empty(t, values)
	})

	t.Run("malformed single values for a list setting fail", func(t *testing.T) {
		for value, wantErr := range map[string]string{
			"":          "list value is empty",
			"a,b,":      "list value has an empty element",
			`["a" "b"]`: "list value has unexpected text",
			`[a"b]`:     "list value has a stray quote",
		} {
			_, _, err := workspaceSettingWriteValue(listSetting, []string{value})
			require.ErrorContains(t, err, `setting "tags" of module "vitest" is a list: `+wantErr, value)
		}
	})

	t.Run("multiple values for a list setting pass as an explicit list", func(t *testing.T) {
		value, values, err := workspaceSettingWriteValue(listSetting, []string{"docs", "sdk/go"})
		require.NoError(t, err)
		require.Empty(t, value)
		require.Equal(t, []string{"docs", "sdk/go"}, values)
	})

	t.Run("elements with commas or brackets stay verbatim", func(t *testing.T) {
		value, values, err := workspaceSettingWriteValue(listSetting, []string{"a,b", `["c"]`})
		require.NoError(t, err)
		require.Empty(t, value)
		require.Equal(t, []string{"a,b", `["c"]`}, values)
	})

	t.Run("multiple values for a scalar setting fail", func(t *testing.T) {
		_, _, err := workspaceSettingWriteValue(scalarSetting, []string{"one", "two"})
		require.ErrorContains(t, err, `setting "region" of module "aws" is not a list and accepts a single value`)
	})

	t.Run("multiple values fail when isList is unset", func(t *testing.T) {
		_, _, err := workspaceSettingWriteValue(workspaceSetting{Module: "m", Key: "k"}, []string{"one", "two"})
		require.ErrorContains(t, err, "is not a list")
	})
}

func TestWorkspaceSettingDisplayValue(t *testing.T) {
	require.Equal(t, "us-west-2", workspaceSettingDisplayValue(workspaceSetting{Value: "us-west-2", DefaultValue: "us-east-1"}))
	require.Equal(t, "us-east-1 (default)", workspaceSettingDisplayValue(workspaceSetting{DefaultValue: "us-east-1"}))
	require.Equal(t, "", workspaceSettingDisplayValue(workspaceSetting{}))
}

func TestIsUndefinedEnvError(t *testing.T) {
	structured := &gqlerror.Error{
		Message: "something wrapped beyond recognition",
		Extensions: map[string]any{
			"_type": workspacepkg.UndefinedEnvErrorType,
			"env":   "dev",
		},
	}
	require.True(t, isUndefinedEnvError(fmt.Errorf("wrap: %w", structured), "dev"))
	// The structured match is authoritative: same _type, different env.
	require.False(t, isUndefinedEnvError(structured, "prod"))

	// Fallback for engines that don't attach extensions.
	plain := fmt.Errorf(`connect: workspace env "dev" is not defined (no envs defined)`)
	require.True(t, isUndefinedEnvError(plain, "dev"))
	require.False(t, isUndefinedEnvError(plain, "prod"))
	require.False(t, isUndefinedEnvError(nil, "dev"))
}

func TestWriteWorkspaceSettingsTableFitsViewWidth(t *testing.T) {
	settings := []workspaceSetting{
		{
			Module:      "module-with-a-name-that-is-too-long",
			Key:         "setting-with-a-key-that-is-too-long",
			Value:       strings.Repeat("value", 20),
			Description: strings.Repeat("A long description. ", 10),
		},
		{
			Module:      "short",
			Key:         "multiline",
			Value:       "first\nsecond\tthird",
			Description: "First description line.\nSecond description line.",
		},
	}

	var out bytes.Buffer
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 110, false, false))

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, len(settings)+1)
	for _, line := range lines {
		require.LessOrEqual(t, ansi.StringWidth(line), 110, line)
	}
	require.Contains(t, out.String(), "…")
	require.NotContains(t, out.String(), settings[0].Value)
	require.Contains(t, out.String(), "first second third")
	require.Contains(t, out.String(), "First description line.")
	require.NotContains(t, out.String(), "Second description line.")
}

func TestWriteWorkspaceSettingsTableWide(t *testing.T) {
	long := workspaceSetting{
		Module:      "module-with-a-name-that-is-too-long",
		Key:         "setting-with-a-key-that-is-too-long",
		Value:       strings.Repeat("value", 20),
		Description: strings.Repeat("A long description. ", 10),
	}
	for _, width := range []int{140, 100} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, []workspaceSetting{long}, width, true, false))

			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			// Rows wrap within the view instead of overflowing it, so a
			// terminal never soft-wraps them across columns.
			for _, line := range lines {
				require.LessOrEqual(t, ansi.StringWidth(line), width, line)
			}
			require.NotContains(t, out.String(), "…")

			// Every cell is shown whole: rejoining its wrapped column
			// restores it.
			starts := []int{0}
			for _, header := range workspaceSettingsHeaders[1:] {
				starts = append(starts, strings.Index(lines[0], header))
			}
			columns := make([]strings.Builder, len(starts))
			for _, line := range lines[1:] {
				for column, start := range starts {
					end := len(line)
					if column+1 < len(starts) {
						end = min(end, starts[column+1])
					}
					if start < end {
						columns[column].WriteString(strings.TrimSpace(line[start:end]))
						if column == len(starts)-1 {
							columns[column].WriteString(" ")
						}
					}
				}
			}
			require.Equal(t, long.Module, columns[0].String())
			require.Empty(t, columns[1].String())
			require.Empty(t, columns[2].String())
			require.Equal(t, long.Key, columns[3].String())
			require.Equal(t, long.Value, columns[4].String())
			require.Equal(t, strings.TrimSpace(long.Description), strings.TrimSpace(columns[5].String()))
		})
	}
}

func TestWriteWorkspaceSettingsTableWideMultiline(t *testing.T) {
	settings := []workspaceSetting{{
		Module:      "short",
		Key:         "multiline",
		Value:       "first\nsecond\tthird",
		Description: "First description line.\n\nSecond description line.",
	}}
	var out bytes.Buffer
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 116, true, false))
	require.Contains(t, out.String(), "first second third")
	require.Contains(t, out.String(), "First description line. Second description line.")
}

func TestWorkspaceSettingsWideOnlyLists(t *testing.T) {
	cmd := newSettingsCmd(false)
	require.NoError(t, cmd.Flags().Set("wide", "true"))
	t.Cleanup(func() { workspaceSettingsWide = false })

	err := runWorkspaceSettings(cmd, []string{"go", "version"})
	require.ErrorContains(t, err, "--wide applies to listing settings")
}

func TestWriteWorkspaceSettingsTableMeasuresUnicodeWidth(t *testing.T) {
	settings := []workspaceSetting{
		{
			Module:      "unicode",
			Key:         "emoji",
			Value:       strings.Repeat("界", 30),
			Description: strings.Repeat("Configuration 🚀 ", 10),
		},
	}

	var out bytes.Buffer
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 64, false, false))

	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		require.LessOrEqual(t, ansi.StringWidth(line), 64, line)
		require.True(t, utf8.ValidString(line))
	}
	require.Contains(t, out.String(), "…")
}

func TestWorkspaceFunctionSettingKeys(t *testing.T) {
	state := &workspaceSettingsState{
		Module:   "prefs",
		Settings: []workspaceSetting{{Module: "prefs", Key: "jobs"}},
		FunctionSettings: []workspaceSetting{
			{Module: "prefs", Key: "buildImage.platformName"},
			{Module: "prefs", Key: "Go.runTests.race"},
		},
	}
	for name, want := range map[string]string{
		"jobs":                      "modules.prefs.settings.jobs",
		"build-image.platform-name": "modules.prefs.functions.buildImage.settings.platformName",
		"go.run-tests.race":         "modules.prefs.objects.Go.functions.runTests.settings.race",
	} {
		setting, err := state.lookupSetting(name)
		require.NoError(t, err, name)
		require.Equal(t, want, workspaceSettingConfigKey(setting.Module, setting.Key))
	}
	require.Equal(t, "env.ci.modules.prefs.functions.build.settings.platform", workspaceEnvSettingConfigKey("ci", "prefs", "build.platform"))
	_, err := state.lookupSetting("build.missing")
	require.Error(t, err)
}

func TestWriteWorkspaceSettingsTableNamesBeforeDescriptions(t *testing.T) {
	settings := []workspaceSetting{
		{Module: "engine-dev", Key: "installClient.client", Description: "The client container to install the engine in."},
		{Module: "engine-dev", Key: "LoadedEngine.start.cloudToken", DefaultValue: "x"},
	}
	var out bytes.Buffer
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 80, false, false))
	require.Equal(t, `MODULE      OBJECT        FUNCTION       KEY         VALUE        DESCRIPTION
engine-dev                installClient  client                   The client co…
engine-dev  LoadedEngine  start          cloudToken  (default) x
`, out.String())
}

func TestWriteWorkspaceSettingsTableHints(t *testing.T) {
	const hint = "Run `dagger module settings ci` to see all the settings for the module"
	settings := []workspaceSetting{
		{Module: "ci", Key: "jobs", Value: "8"},
		{Module: "ci", Key: "registry", DefaultValue: "ghcr.io"},
		{Module: "ci", Key: "build.platform", Value: "linux/arm64"},
		{Module: "ci", Key: "GoTest.run.race", Value: "true"},
		{Module: "ci", hint: hint},
		{Module: "go-dev", hint: "Run `dagger module settings go-dev` to see all the settings for the module"},
	}
	var out bytes.Buffer
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 140, false, false))
	require.Equal(t, `MODULE  OBJECT  FUNCTION  KEY       VALUE              DESCRIPTION
ci                        jobs      8
ci                        registry  (default) ghcr.io
ci              build     platform  linux/arm64
ci      GoTest  run       race      true
                                                       Run `+"`dagger module settings ci`"+` to see all the settings for the module
go-dev                                                 Run `+"`dagger module settings go-dev`"+` to see all the settings for the module
`, out.String())

	// Where it would not fit, the hint starts at OBJECT, whole.
	for _, wide := range []bool{false, true} {
		out.Reset()
		require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 50, wide, false))
		require.Contains(t, out.String(), "\n        "+hint+"\n")
	}

	out.Reset()
	require.NoError(t, writeWorkspaceSettingsTableAtWidth(&out, settings, 140, false, true))
	lines := strings.Split(out.String(), "\n")
	require.NotContains(t, lines[1], "\x1b[", "a set row stays plain")
	require.Contains(t, lines[2], termenv.String("registry").Faint().String(), "a row without a setting is faint")
	require.NotContains(t, lines[5], "\x1b[", "a hint stays plain")
}
