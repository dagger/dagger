package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConventionalSDKName(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		moduleName string
		want       string
	}{
		{moduleName: "dagger-go-sdk", want: "go"},
		{moduleName: "dagger-python", want: "python"},
		{moduleName: "typescript-sdk", want: "typescript"},
		{moduleName: "custom", want: "custom"},
		{moduleName: "daggersdk", want: "dagger"},
		{moduleName: "dagger-sdk", want: "dagger-sdk"},
		{moduleName: "daggerverse", want: "daggerverse"},
		{moduleName: "daggerhub", want: "daggerhub"},
	} {
		require.Equal(t, tc.want, ConventionalSDKName(tc.moduleName), tc.moduleName)
	}
}

func TestValidateSDKs(t *testing.T) {
	t.Parallel()

	t.Run("valid providers", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk":         {Source: "github.com/dagger/go-sdk"},
			"dagger-typescript-sdk": {Source: "github.com/dagger/typescript-sdk"},
		}, SDKs: map[string]SDKEntry{
			"go":         {Module: "dagger-go-sdk"},
			"typescript": {Module: "dagger-typescript-sdk"},
		}}
		require.NoError(t, ValidateSDKs(cfg))
	})

	t.Run("provider must be installed", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
		}, SDKs: map[string]SDKEntry{
			"python": {Module: "dagger-python-sdk"},
		}}
		err := ValidateSDKs(cfg)
		require.EqualError(t, err, `SDK "python" references module "dagger-python-sdk", which is not installed`)
	})

	t.Run("one SDK per provider", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
		}, SDKs: map[string]SDKEntry{
			"go":     {Module: "dagger-go-sdk"},
			"golang": {Module: "dagger-go-sdk"},
		}}
		err := ValidateSDKs(cfg)
		require.EqualError(t, err, `module "dagger-go-sdk" provides multiple SDKs: "go" and "golang"`)
	})

	t.Run("SDK names do not collide with provider lookup names", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
			"other-sdk":     {Source: "github.com/acme/other-sdk"},
		}, SDKs: map[string]SDKEntry{
			"go":            {Module: "dagger-go-sdk"},
			"dagger-go-sdk": {Module: "other-sdk"},
		}}
		err := ValidateSDKs(cfg)
		require.EqualError(t, err, `SDK lookup name "dagger-go-sdk" is ambiguous: SDKs "dagger-go-sdk" and "go" both resolve it`)
	})

	t.Run("SDK name must be a single command token", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
		}, SDKs: map[string]SDKEntry{
			"my sdk": {Module: "dagger-go-sdk"},
		}}
		err := ValidateSDKs(cfg)
		require.EqualError(t, err, `SDK name "my sdk" must be a single command token`)
	})

	t.Run("SDK name must not look like a flag", func(t *testing.T) {
		cfg := &Config{Modules: map[string]ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
		}, SDKs: map[string]SDKEntry{
			"--go": {Module: "dagger-go-sdk"},
		}}
		err := ValidateSDKs(cfg)
		require.EqualError(t, err, `SDK name "--go" must not start with '-'`)
	})
}

func TestUpdateConfigBytesRejectsMultipleSDKsPerProvider(t *testing.T) {
	t.Parallel()

	_, err := UpdateConfigBytes(nil, &Config{Modules: map[string]ModuleEntry{
		"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
	}, SDKs: map[string]SDKEntry{
		"go":     {Module: "dagger-go-sdk"},
		"golang": {Module: "dagger-go-sdk"},
	}})
	require.EqualError(t, err, `module "dagger-go-sdk" provides multiple SDKs: "go" and "golang"`)
}

func TestParseConfig(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(`ignore = ["dist"]
defaults_from_dotenv = true

[modules.greeter]
source = "modules/greeter"
main = true
legacy-default-path = true

[modules.greeter.settings]
greeting = "hello"
enabled = true

[env.ci.modules.greeter.settings]
greeting = "hola"

[env.local]
`))
	require.NoError(t, err)
	require.Equal(t, []string{"dist"}, cfg.Ignore)
	require.True(t, cfg.DefaultsFromDotEnv)
	require.Equal(t, ModuleEntry{
		Source:            "modules/greeter",
		Main:              true,
		LegacyDefaultPath: true,
		Settings: map[string]any{
			"enabled":  true,
			"greeting": "hello",
		},
	}, cfg.Modules["greeter"])
	require.Empty(t, cfg.SDKs)
	require.Equal(t, EnvOverlay{
		Modules: map[string]EnvModuleOverlay{
			"greeter": {
				Settings: map[string]any{
					"greeting": "hola",
				},
			},
		},
	}, cfg.Env["ci"])
	require.Contains(t, cfg.Env, "local")
	require.Empty(t, cfg.Env["local"].Modules)
}

func TestLegacyEntrypointConfigCompatibility(t *testing.T) {
	t.Parallel()

	legacy := []byte(`[modules.greeter]
source = "modules/greeter"
entrypoint = true # Deprecated. Dagger rewrites this key to main on edit.
`)
	cfg, err := ParseConfig(legacy)
	require.NoError(t, err)
	require.True(t, cfg.Modules["greeter"].Main)
	require.NotNil(t, cfg.Modules["greeter"].Entrypoint)
	require.True(t, *cfg.Modules["greeter"].Entrypoint)

	warnings, err := CheckConfigFields(legacy, "dagger.toml")
	require.NoError(t, err)
	require.Equal(t, []string{"dagger.toml:3:1: deprecated field modules.greeter.entrypoint is accepted for compatibility; use modules.greeter.main"}, warnings)

	value, err := ReadConfigValue(legacy, "modules.greeter.main")
	require.NoError(t, err)
	require.Equal(t, "true", value)
	value, err = ReadConfigValue(legacy, "modules.greeter.entrypoint")
	require.NoError(t, err)
	require.Equal(t, "true", value)

	updated, err := UpdateConfigBytes(legacy, cfg)
	require.NoError(t, err)
	require.Contains(t, string(updated), "main = true")
	require.NotContains(t, string(updated), "entrypoint")

	updated, err = WriteConfigValue(legacy, "modules.greeter.entrypoint", "false")
	require.NoError(t, err)
	require.Contains(t, string(updated), "main = false")
	require.NotContains(t, string(updated), "entrypoint")
}

func TestLegacyEntrypointConfigVariants(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		moduleName string
		config     string
	}{
		{
			name:       "decoder case variants",
			moduleName: "greeter",
			config: `[MODULES.greeter]
source = "modules/greeter"
ENTRYPOINT = true
`,
		},
		{
			name:       "quoted dotted module name",
			moduleName: "ci.tools",
			config: `[modules."ci.tools"]
source = "modules/ci-tools"
entrypoint = true
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			data := []byte(tc.config)
			cfg, err := ParseConfig(data)
			require.NoError(t, err)
			require.True(t, cfg.Modules[tc.moduleName].Main)

			warnings, err := CheckConfigFields(data, "dagger.toml")
			require.NoError(t, err)
			require.Len(t, warnings, 1)

			keys, err := ExplicitConfigKeys(data)
			require.NoError(t, err)
			require.True(t, keys[JoinConfigPath("modules", tc.moduleName, "main")])

			updated, err := UpdateConfigBytes(data, cfg)
			require.NoError(t, err)
			require.Contains(t, string(updated), "main = true")
			require.NotContains(t, strings.ToLower(string(updated)), "entrypoint")

			updatedCfg, err := ParseConfig(updated)
			require.NoError(t, err)
			require.True(t, updatedCfg.Modules[tc.moduleName].Main)
		})
	}
}

func TestLegacyEntrypointConfigOr(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		main       bool
		entrypoint bool
		want       bool
	}{
		{name: "both false"},
		{name: "main true", main: true, want: true},
		{name: "entrypoint true", entrypoint: true, want: true},
		{name: "both true", main: true, entrypoint: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			data := []byte(fmt.Sprintf(`[modules.greeter]
source = "modules/greeter"
main = %t
entrypoint = %t
`, tc.main, tc.entrypoint))
			cfg, err := ParseConfig(data)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Modules["greeter"].Main)
			require.NotNil(t, cfg.Modules["greeter"].Entrypoint)
			require.Equal(t, tc.entrypoint, *cfg.Modules["greeter"].Entrypoint)

			updated, err := UpdateConfigBytes(data, cfg)
			require.NoError(t, err)
			require.Contains(t, string(updated), fmt.Sprintf("main = %t", tc.want))
			require.NotContains(t, string(updated), "entrypoint")
		})
	}
}

func TestSerializeConfig(t *testing.T) {
	t.Parallel()

	out := SerializeConfig(&Config{
		Ignore:             []string{"dist", "node_modules"},
		DefaultsFromDotEnv: true,
		Modules: map[string]ModuleEntry{
			"wolfi": {
				Source: "github.com/dagger/dagger/modules/wolfi",
			},
			"greeter": {
				Source:            "modules/greeter",
				Main:              true,
				LegacyDefaultPath: true,
				Settings: map[string]any{
					"tags":     []string{"main", "develop"},
					"greeting": "hello",
					"enabled":  true,
				},
			},
		},
		SDKs: map[string]SDKEntry{
			"go": {Module: "greeter"},
		},
		Env: map[string]EnvOverlay{
			"local": {},
			"ci": {
				Modules: map[string]EnvModuleOverlay{
					"greeter": {
						Settings: map[string]any{
							"greeting": "hola",
							"enabled":  false,
						},
					},
				},
			},
		},
	})

	require.Equal(t, `ignore = ["dist", "node_modules"]

defaults_from_dotenv = true

[modules.greeter]
source = "modules/greeter"
main = true
legacy-default-path = true

[modules.greeter.settings]
enabled = true
greeting = "hello"
tags = ["main", "develop"]

[modules.wolfi]
source = "github.com/dagger/dagger/modules/wolfi"

[sdks.go]
module = "greeter"

[env.ci.modules.greeter.settings]
enabled = false
greeting = "hola"

[env.local]
`, string(out))
}

func TestEnvModuleSourceRoundTrip(t *testing.T) {
	t.Parallel()

	// An env may add a module by giving it a source (with optional pin and
	// settings) alongside settings-only overrides of installed modules.
	data := []byte(`[modules.greeter]
source = "modules/greeter"

[env.dev.modules.delegate]
source = "modules/delegate"
pin = "abc123"

[env.dev.modules.delegate.settings]
verbose = true

[env.dev.modules.greeter.settings]
greeting = "hey"
`)

	cfg, err := ParseConfig(data)
	require.NoError(t, err)
	require.Equal(t, EnvModuleOverlay{
		Source: "modules/delegate",
		Pin:    "abc123",
		Settings: map[string]any{
			"verbose": true,
		},
	}, cfg.Env["dev"].Modules["delegate"])
	require.Equal(t, EnvModuleOverlay{
		Settings: map[string]any{
			"greeting": "hey",
		},
	}, cfg.Env["dev"].Modules["greeter"])

	// Round-trips through the canonical serializer without loss.
	reparsed, err := ParseConfig(SerializeConfig(cfg))
	require.NoError(t, err)
	require.Equal(t, cfg.Env, reparsed.Env)

	// Applying the env installs the added module and overrides the settings.
	applied, err := ApplyEnvOverlay(cfg, "dev")
	require.NoError(t, err)
	require.Equal(t, ModuleEntry{
		Source:   "modules/delegate",
		Pin:      "abc123",
		Settings: map[string]any{"verbose": true},
	}, applied.Modules["delegate"])
	require.Equal(t, "hey", applied.Modules["greeter"].Settings["greeting"])
}

func TestWorkspaceCheckGeneratedSetting(t *testing.T) {
	t.Parallel()

	t.Run("unset leaves CheckGenerated nil", func(t *testing.T) {
		t.Parallel()

		cfg, err := ParseConfig([]byte(`[modules.greeter]
source = "modules/greeter"
`))
		require.NoError(t, err)
		require.Nil(t, cfg.CheckGenerated)
	})

	t.Run("parses explicit booleans", func(t *testing.T) {
		t.Parallel()

		cfg, err := ParseConfig([]byte("check-generated = false\n"))
		require.NoError(t, err)
		require.NotNil(t, cfg.CheckGenerated)
		require.False(t, *cfg.CheckGenerated)

		cfg, err = ParseConfig([]byte("check-generated = true\n"))
		require.NoError(t, err)
		require.NotNil(t, cfg.CheckGenerated)
		require.True(t, *cfg.CheckGenerated)
	})

	t.Run("serializes when set", func(t *testing.T) {
		t.Parallel()

		falsy := false
		out := SerializeConfig(&Config{CheckGenerated: &falsy})
		require.Equal(t, "check-generated = false\n\n", string(out))

		truthy := true
		out = SerializeConfig(&Config{CheckGenerated: &truthy})
		require.Equal(t, "check-generated = true\n\n", string(out))

		out = SerializeConfig(&Config{})
		require.NotContains(t, string(out), "check-generated")
	})

	t.Run("read default is true when unset", func(t *testing.T) {
		t.Parallel()

		value, err := ReadConfigValue([]byte(""), "check-generated")
		require.NoError(t, err)
		require.Equal(t, "true", value)
	})

	t.Run("write and read round-trip", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, "check-generated", "false")
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.NotNil(t, cfg.CheckGenerated)
		require.False(t, *cfg.CheckGenerated)

		value, err := ReadConfigValue(data, "check-generated")
		require.NoError(t, err)
		require.Equal(t, "false", value)

		data, err = WriteConfigValue(data, "check-generated", "true")
		require.NoError(t, err)
		cfg, err = ParseConfig(data)
		require.NoError(t, err)
		require.NotNil(t, cfg.CheckGenerated)
		require.True(t, *cfg.CheckGenerated)
	})

	t.Run("rejects sub-keys", func(t *testing.T) {
		t.Parallel()

		_, err := WriteConfigValue(nil, "check-generated.skip", "foo")
		require.Error(t, err)
	})
}

func TestSerializeConfigQuotesDynamicPathSegments(t *testing.T) {
	t.Parallel()

	out := SerializeConfig(&Config{
		Modules: map[string]ModuleEntry{
			"my.module": {
				Source: "modules/my.module",
				Settings: map[string]any{
					"some.key": "value",
				},
			},
		},
		Env: map[string]EnvOverlay{
			"review env": {
				Modules: map[string]EnvModuleOverlay{
					"my.module": {
						Settings: map[string]any{
							"some.key": "override",
						},
					},
				},
			},
		},
		Ports: map[string]PortMapping{
			"127.0.0.1": {
				BackendService: "my.module:web",
				BackendPort:    80,
			},
		},
	})

	require.Contains(t, string(out), `[modules."my.module"]`)
	require.Contains(t, string(out), `[modules."my.module".settings]`)
	require.Contains(t, string(out), `"some.key" = "value"`)
	require.Contains(t, string(out), `[env."review env".modules."my.module".settings]`)
	require.Contains(t, string(out), `"some.key" = "override"`)
	require.Contains(t, string(out), `[ports."127.0.0.1"]`)

	cfg, err := ParseConfig(out)
	require.NoError(t, err)
	require.Equal(t, "modules/my.module", cfg.Modules["my.module"].Source)
	require.Equal(t, "value", cfg.Modules["my.module"].Settings["some.key"])
	require.Equal(t, "override", cfg.Env["review env"].Modules["my.module"].Settings["some.key"])
	require.Equal(t, PortMapping{BackendService: "my.module:web", BackendPort: 80}, cfg.Ports["127.0.0.1"])
}

func TestConfigPathSegmentFormatting(t *testing.T) {
	t.Parallel()

	require.Equal(t, "greeter", FormatConfigPathSegment("greeter"))
	require.Equal(t, `"my.module"`, FormatConfigPathSegment("my.module"))
	require.Equal(t, `"review env"`, FormatConfigPathSegment("review env"))
	require.Equal(t, `"café"`, FormatConfigPathSegment("café"))
	require.Equal(t, `"quote\"slash\\line\n"`, FormatConfigPathSegment("quote\"slash\\line\n"))

	path := JoinConfigPath("env", "review env", "modules", "my.module", "settings", "some.key")
	require.Equal(t, `env."review env".modules."my.module".settings."some.key"`, path)

	parts, err := SplitConfigPath(`env."review env".modules."my.module".settings."some.key"`)
	require.NoError(t, err)
	require.Equal(t, []string{"env", "review env", "modules", "my.module", "settings", "some.key"}, parts)

	parts, err = SplitConfigPath(`modules."quote\"slash\\line\n".source`)
	require.NoError(t, err)
	require.Equal(t, []string{"modules", "quote\"slash\\line\n", "source"}, parts)

	_, err = SplitConfigPath(`modules.my module.source`)
	require.EqualError(t, err, `invalid key "modules.my module.source": path segment "my module" must be quoted`)
}

func TestReadConfigValue(t *testing.T) {
	t.Parallel()

	data := []byte(`[modules.greeter]
source = "modules/greeter"

[modules.greeter.settings]
greeting = "hello"
enabled = true
`)

	t.Run("full file", func(t *testing.T) {
		t.Parallel()

		value, err := ReadConfigValue(data, "")
		require.NoError(t, err)
		require.Equal(t, string(data), value)
	})

	t.Run("scalar", func(t *testing.T) {
		t.Parallel()

		value, err := ReadConfigValue(data, "modules.greeter.source")
		require.NoError(t, err)
		require.Equal(t, "modules/greeter", value)
	})

	t.Run("table", func(t *testing.T) {
		t.Parallel()

		value, err := ReadConfigValue(data, "modules.greeter.settings")
		require.NoError(t, err)
		require.ElementsMatch(t,
			[]string{
				"enabled = true",
				`greeting = "hello"`,
			},
			strings.Split(value, "\n"),
		)
	})

	t.Run("env table", func(t *testing.T) {
		t.Parallel()

		envData := []byte(`[env.ci.modules.greeter.settings]
greeting = "hola"
enabled = false
`)

		value, err := ReadConfigValue(envData, "env.ci.modules.greeter.settings")
		require.NoError(t, err)
		require.ElementsMatch(t,
			[]string{
				"enabled = false",
				`greeting = "hola"`,
			},
			strings.Split(value, "\n"),
		)
	})

	t.Run("missing boolean fields read as false defaults", func(t *testing.T) {
		t.Parallel()

		value, err := ReadConfigValue(data, "modules.greeter.main")
		require.NoError(t, err)
		require.Equal(t, "false", value)

		value, err = ReadConfigValue(data, "modules.greeter.legacy-default-path")
		require.NoError(t, err)
		require.Equal(t, "false", value)

		value, err = ReadConfigValue(data, "defaults_from_dotenv")
		require.NoError(t, err)
		require.Equal(t, "false", value)
	})

	t.Run("quoted path segments", func(t *testing.T) {
		t.Parallel()

		data := []byte(`[modules."my.module"]
source = "modules/my.module"

[modules."my.module".settings]
"some.key" = "value"
`)

		value, err := ReadConfigValue(data, `modules."my.module".source`)
		require.NoError(t, err)
		require.Equal(t, "modules/my.module", value)

		value, err = ReadConfigValue(data, `modules."my.module".settings."some.key"`)
		require.NoError(t, err)
		require.Equal(t, "value", value)
	})
}

func TestWriteConfigStringValue(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ raw, stored string }{
		{"1.20", "1.20"},
		{"42", "42"},
		{"true", "true"},
		{"a,b", "a,b"},
		{`"1.27"`, "1.27"},
		{"'1.27'", "1.27"},
		{"golang:1.27-alpine", "golang:1.27-alpine"},
	} {
		data, err := WriteConfigValue(nil, "modules.go.source", "modules/go")
		require.NoError(t, err)
		data, err = WriteConfigStringValue(data, "modules.go.settings.version", test.raw)
		require.NoError(t, err, test.raw)

		cfg, err := ParseConfig(data)
		require.NoError(t, err, test.raw)
		require.Equal(t, test.stored, cfg.Modules["go"].Settings["version"], test.raw)

		read, err := ReadConfigValue(data, "modules.go.settings.version")
		require.NoError(t, err, test.raw)
		require.Equal(t, test.stored, read, test.raw)
	}
}

func TestStringValue(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"":              "",
		"1.27":          "1.27",
		`"1.27"`:        "1.27",
		"'1.27'":        "1.27",
		`""`:            "",
		`"`:             `"`,
		`"1.27'`:        `"1.27'`,
		`"a" and "b"`:   `"a" and "b"`,
		`say "hi"`:      `say "hi"`,
		`'it's quoted'`: `'it's quoted'`,
		`"it's quoted"`: "it's quoted",
		` "1.27"`:       ` "1.27"`,
		`"C:\dir\file"`: `C:\dir\file`,
	} {
		require.Equal(t, want, StringValue(raw), raw)
	}
}

func TestWriteConfigValue(t *testing.T) {
	t.Parallel()

	t.Run("writes typed values", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, "modules.greeter.source", "modules/greeter")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.main", "true")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.settings.greeting", "hello")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.settings.count", "42")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.settings.tags", "main, develop")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "defaults_from_dotenv", "true")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "env.ci.modules.greeter.settings.region", "us-east-1")
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.True(t, cfg.DefaultsFromDotEnv)
		require.Equal(t, ModuleEntry{
			Source: "modules/greeter",
			Main:   true,
			Settings: map[string]any{
				"count":    int64(42),
				"greeting": "hello",
				"tags":     []any{"main", "develop"},
			},
		}, cfg.Modules["greeter"])
		require.Equal(t, EnvOverlay{
			Modules: map[string]EnvModuleOverlay{
				"greeter": {
					Settings: map[string]any{
						"region": "us-east-1",
					},
				},
			},
		}, cfg.Env["ci"])
	})

	t.Run("settings named after module bool fields keep their written value", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, "modules.greeter.settings.main", "cmd/main.go")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "env.ci.modules.greeter.settings.main", "cmd/ci.go")
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, "cmd/main.go", cfg.Modules["greeter"].Settings["main"])
		require.Equal(t, "cmd/ci.go", cfg.Env["ci"].Modules["greeter"].Settings["main"])
	})

	t.Run("bracketed values keep string handling instead of JSON parsing", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, "modules.greeter.settings.glob", `[abc]*`)
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.settings.globs", `[a]*,[b]*`)
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.settings.lint", `["!docs","!x"]`)
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			"glob":  "[abc]*",
			"globs": []any{"[a]*", "[b]*"},
			"lint":  []any{`["!docs"`, `"!x"]`},
		}, cfg.Modules["greeter"].Settings)
	})

	t.Run("WriteConfigValues stores elements verbatim as native arrays", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValues(nil, "modules.greeter.settings.lint", []string{"!docs", "!x"})
		require.NoError(t, err)
		data, err = WriteConfigValues(data, "modules.greeter.settings.tags", []string{"a,b", `["c"]`, "", "true", "42"})
		require.NoError(t, err)
		data, err = WriteConfigValues(data, "env.ci.modules.greeter.settings.lint", []string{"ci-only"})
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			"lint": []any{"!docs", "!x"},
			"tags": []any{"a,b", `["c"]`, "", "true", "42"},
		}, cfg.Modules["greeter"].Settings)
		require.Equal(t, map[string]any{
			"lint": []any{"ci-only"},
		}, cfg.Env["ci"].Modules["greeter"].Settings)
	})

	t.Run("writes module skip fields", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, "modules.greeter.generate.skip", "generate-other-files, other-generators:*")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.check.skip", "flaky-check")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "modules.greeter.up.skip", "redis, infra:database")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, "sdks.go.module", "greeter")
		require.NoError(t, err)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, []string{"generate-other-files", "other-generators:*"}, cfg.Modules["greeter"].Generate.Skip)
		require.Equal(t, []string{"flaky-check"}, cfg.Modules["greeter"].Check.Skip)
		require.Equal(t, []string{"redis", "infra:database"}, cfg.Modules["greeter"].Up.Skip)
		require.Equal(t, SDKEntry{Module: "greeter"}, cfg.SDKs["go"])
	})

	t.Run("writes quoted path segments", func(t *testing.T) {
		t.Parallel()

		data, err := WriteConfigValue(nil, `modules."my.module".source`, "modules/my.module")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, `modules."my.module".settings."some.key"`, "value")
		require.NoError(t, err)
		data, err = WriteConfigValue(data, `env."review env".modules."my.module".settings."some.key"`, "override")
		require.NoError(t, err)

		out := string(data)
		require.Contains(t, out, `[modules."my.module"]`)
		require.Contains(t, out, `[modules."my.module".settings]`)
		require.Contains(t, out, `"some.key" = "value"`)
		require.Contains(t, out, `[env."review env".modules."my.module".settings]`)
		require.Contains(t, out, `"some.key" = "override"`)

		cfg, err := ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, "modules/my.module", cfg.Modules["my.module"].Source)
		require.Equal(t, "value", cfg.Modules["my.module"].Settings["some.key"])
		require.Equal(t, "override", cfg.Env["review env"].Modules["my.module"].Settings["some.key"])
	})

	t.Run("rejects invalid keys", func(t *testing.T) {
		t.Parallel()

		_, err := WriteConfigValue(nil, "modules.greeter", "value")
		require.EqualError(t, err, "cannot set \"modules.greeter\" directly; specify a field like modules.greeter.settings")

		_, err = WriteConfigValue(nil, "modules.greeter.unknown", "value")
		require.EqualError(t, err, "unknown config key \"modules.greeter.unknown\"; valid fields at this level: check, generate, legacy-default-path, main, pin, schema-overlay, settings, source, up")

		_, err = WriteConfigValue(nil, "ignore.path", "value")
		require.EqualError(t, err, "invalid key \"ignore.path\"; ignore does not have sub-keys")

		_, err = WriteConfigValue(nil, "env.ci.modules.greeter.unknown", "value")
		require.EqualError(t, err, "unknown config key \"env.ci.modules.greeter.unknown\"; valid fields at this level: pin, schema-overlay, settings, source")
	})

	t.Run("preserves comments and section layout", func(t *testing.T) {
		t.Parallel()

		data := []byte(`# top comment
ignore = ["dist"]

# module comment
[modules.greeter]
source = "modules/greeter"

[modules.greeter.settings]
# greeting comment
greeting = "hello"
`)

		updated, err := WriteConfigValue(data, "modules.greeter.settings.count", "42")
		require.NoError(t, err)

		out := string(updated)
		require.Contains(t, out, "# top comment")
		require.Contains(t, out, "# module comment")
		require.Contains(t, out, "# greeting comment")
		require.Contains(t, out, "[modules.greeter]")
		require.Contains(t, out, "[modules.greeter.settings]")
		require.Contains(t, out, "count = 42")
		require.NotContains(t, out, "[modules]\n\n  [modules.greeter]")
	})

	t.Run("preserves comments across env setting writes", func(t *testing.T) {
		t.Parallel()

		data := []byte(`# top comment
[modules.greeter]
source = "modules/greeter"

# env comment
[env.ci.modules.greeter.settings]
# region comment
region = "us-west-2"
`)

		updated, err := WriteConfigValue(data, "env.ci.modules.greeter.settings.region", "us-east-1")
		require.NoError(t, err)

		out := string(updated)
		require.Contains(t, out, "# top comment")
		require.Contains(t, out, "# env comment")
		require.Contains(t, out, "# region comment")
		require.Contains(t, out, "[env.ci.modules.greeter.settings]")
		require.Contains(t, out, `region = "us-east-1"`)
	})

	t.Run("adds a module to an env by writing its source", func(t *testing.T) {
		t.Parallel()

		data := []byte(`# top comment
[modules.greeter]
source = "modules/greeter"
`)

		updated, err := WriteConfigValue(data, "env.dev.modules.delegate.source", "modules/delegate")
		require.NoError(t, err)

		cfg, err := ParseConfig(updated)
		require.NoError(t, err)
		require.Equal(t, "modules/delegate", cfg.Env["dev"].Modules["delegate"].Source)

		out := string(updated)
		require.Contains(t, out, "# top comment")
		require.Contains(t, out, `source = "modules/delegate"`)
	})
}

func TestUpdateConfigBytes(t *testing.T) {
	t.Parallel()

	t.Run("preserves existing comments across structured writes", func(t *testing.T) {
		t.Parallel()

		existing := []byte(`# Dagger workspace configuration
[modules.greeter]
source = "modules/greeter"
# settings.greeting = "" # string
`)

		cfg, err := ParseConfig(existing)
		require.NoError(t, err)
		cfg.Env = map[string]EnvOverlay{
			"local": {},
		}

		updated, err := UpdateConfigBytes(existing, cfg)
		require.NoError(t, err)

		out := string(updated)
		require.Contains(t, out, "# Dagger workspace configuration")
		require.Contains(t, out, "# settings.greeting = \"\" # string")
		require.Contains(t, out, "[env.local]")
	})

	t.Run("preserves comments across env removal", func(t *testing.T) {
		t.Parallel()

		existing := []byte(`# Dagger workspace configuration
[modules.greeter]
source = "modules/greeter"

# keep dev
[env.dev]

# remove ci
[env.ci.modules.greeter.settings]
region = "us-east-1"
`)

		cfg, err := ParseConfig(existing)
		require.NoError(t, err)

		err = RemoveEnv(cfg, "ci")
		require.NoError(t, err)

		updated, err := UpdateConfigBytes(existing, cfg)
		require.NoError(t, err)

		out := string(updated)
		require.Contains(t, out, "# Dagger workspace configuration")
		require.Contains(t, out, "# keep dev")
		require.Contains(t, out, "[env.dev]")
		require.NotContains(t, out, "[env.ci.modules.greeter.settings]")
		require.NotContains(t, out, `region = "us-east-1"`)
	})

	t.Run("undefined env removal lists the defined envs", func(t *testing.T) {
		t.Parallel()

		cfg, err := ParseConfig([]byte("[env.dev]\n[env.prod]\n"))
		require.NoError(t, err)

		err = RemoveEnv(cfg, "ci")
		require.ErrorContains(t, err, `workspace env "ci" is not defined (defined envs: dev, prod)`)
		// Removal never teaches the create-by-writing gesture.
		require.NotContains(t, err.Error(), "create it by writing a setting")

		err = RemoveEnv(&Config{}, "ci")
		require.ErrorContains(t, err, `workspace env "ci" is not defined (no envs defined)`)
	})

	t.Run("removes existing numeric path segments", func(t *testing.T) {
		t.Parallel()

		existing := []byte(`[ports.3000]
backendService = "web"
backendPort = 80
`)

		cfg, err := ParseConfig(existing)
		require.NoError(t, err)
		delete(cfg.Ports, "3000")

		updated, err := UpdateConfigBytes(existing, cfg)
		require.NoError(t, err)
		require.NotContains(t, string(updated), "[ports.3000]")
		require.NotContains(t, string(updated), "backendService")
	})
}

func TestApplyEnvOverlay(t *testing.T) {
	t.Parallel()

	t.Run("merges module settings overrides without mutating base config", func(t *testing.T) {
		t.Parallel()

		base := &Config{
			Modules: map[string]ModuleEntry{
				"aws": {
					Source: "github.com/dagger/aws",
					Settings: map[string]any{
						"region": "us-west-2",
						"format": "json",
					},
				},
				"vitest": {
					Source: "github.com/dagger/vitest",
					Settings: map[string]any{
						"reporter": "dot",
					},
				},
			},
			Env: map[string]EnvOverlay{
				"ci": {
					Modules: map[string]EnvModuleOverlay{
						"aws": {
							Settings: map[string]any{
								"region":    "us-east-1",
								"secretKey": "op://supervault/prodawskey",
							},
						},
					},
				},
			},
		}

		applied, err := ApplyEnvOverlay(base, "ci")
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			"format":    "json",
			"region":    "us-east-1",
			"secretKey": "op://supervault/prodawskey",
		}, applied.Modules["aws"].Settings)
		require.Equal(t, map[string]any{
			"reporter": "dot",
		}, applied.Modules["vitest"].Settings)
		require.Equal(t, map[string]any{
			"region": "us-west-2",
			"format": "json",
		}, base.Modules["aws"].Settings)
	})

	t.Run("returns an unchanged copy when env name is empty", func(t *testing.T) {
		t.Parallel()

		base := &Config{
			Modules: map[string]ModuleEntry{
				"aws": {Source: "github.com/dagger/aws"},
			},
		}

		applied, err := ApplyEnvOverlay(base, "")
		require.NoError(t, err)
		require.Equal(t, base, applied)
		require.NotSame(t, base, applied)
	})

	t.Run("rejects missing env", func(t *testing.T) {
		t.Parallel()

		_, err := ApplyEnvOverlay(&Config{}, "ci")
		require.EqualError(t, err, `workspace env "ci" is not defined (no envs defined)`)
	})

	t.Run("missing env error lists defined envs", func(t *testing.T) {
		t.Parallel()

		_, err := ApplyEnvOverlay(&Config{
			Env: map[string]EnvOverlay{"ci": {}, "prod": {}},
		}, "prdo")
		require.ErrorContains(t, err, `workspace env "prdo" is not defined (defined envs: ci, prod)`)
	})

	t.Run("rejects unknown module alias", func(t *testing.T) {
		t.Parallel()

		_, err := ApplyEnvOverlay(&Config{
			Modules: map[string]ModuleEntry{
				"aws": {Source: "github.com/dagger/aws"},
			},
			Env: map[string]EnvOverlay{
				"ci": {
					Modules: map[string]EnvModuleOverlay{
						"missing": {Settings: map[string]any{"region": "us-east-1"}},
					},
				},
			},
		}, "ci")
		require.EqualError(t, err, `workspace env "ci" references unknown module "missing"`)
	})

	t.Run("adds a module that only exists in the environment", func(t *testing.T) {
		t.Parallel()

		base := &Config{
			Modules: map[string]ModuleEntry{
				"aws": {Source: "github.com/dagger/aws"},
			},
			Env: map[string]EnvOverlay{
				"dev": {
					Modules: map[string]EnvModuleOverlay{
						"delegate": {
							Source: "modules/delegate",
							Pin:    "abc123",
							Settings: map[string]any{
								"verbose": true,
							},
						},
					},
				},
			},
		}

		applied, err := ApplyEnvOverlay(base, "dev")
		require.NoError(t, err)
		require.Equal(t, ModuleEntry{
			Source:   "modules/delegate",
			Pin:      "abc123",
			Settings: map[string]any{"verbose": true},
		}, applied.Modules["delegate"])
		// base config is left untouched.
		require.NotContains(t, base.Modules, "delegate")
	})

	t.Run("env source overrides an installed module", func(t *testing.T) {
		t.Parallel()

		base := &Config{
			Modules: map[string]ModuleEntry{
				"editor": {
					Source: "github.com/vito/editor",
					Pin:    "old",
					Settings: map[string]any{
						"theme": "light",
					},
				},
			},
			Env: map[string]EnvOverlay{
				"dev": {
					Modules: map[string]EnvModuleOverlay{
						"editor": {
							Source: "modules/editor",
							Settings: map[string]any{
								"theme": "dark",
							},
						},
					},
				},
			},
		}

		applied, err := ApplyEnvOverlay(base, "dev")
		require.NoError(t, err)
		require.Equal(t, ModuleEntry{
			Source:   "modules/editor",
			Pin:      "", // pin travels with the source it pinned
			Settings: map[string]any{"theme": "dark"},
		}, applied.Modules["editor"])
	})
}

func TestResolveModuleEntrySource(t *testing.T) {
	t.Parallel()

	t.Run("resolves relative local source from config dir", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, filepath.Clean(".dagger/modules/greeter"), ResolveModuleEntrySource(LockDirName, "modules/greeter"))
	})

	t.Run("preserves absolute local source", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, filepath.Clean("/tmp/greeter"), ResolveModuleEntrySource(LockDirName, "/tmp/greeter"))
	})

	t.Run("leaves remote source unchanged", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "github.com/dagger/dagger/modules/wolfi", ResolveModuleEntrySource(LockDirName, "github.com/dagger/dagger/modules/wolfi"))
	})
}

func TestSDKManagedPaths(t *testing.T) {
	t.Parallel()

	mustResolve := func(t *testing.T, configDir, p string) string {
		t.Helper()
		resolved, err := ResolveSDKManagedPath(configDir, p)
		require.NoError(t, err)
		return resolved
	}

	t.Run("resolves against the config directory", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "apps/demo/.dagger/modules/greeter", mustResolve(t, "apps/demo", ".dagger/modules/greeter"))
		require.Equal(t, "apps/demo", mustResolve(t, "apps/demo", "."))
		require.Equal(t, "apps/shared", mustResolve(t, "apps/demo", "../shared"))
		require.Equal(t, ".dagger/modules/greeter", mustResolve(t, ".", ".dagger/modules/greeter"))
	})

	t.Run("a leading slash anchors at the workspace root", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "tools/greeter", mustResolve(t, "apps/demo", "/tools/greeter"))
		require.Equal(t, ".", mustResolve(t, "apps/demo", "/"))
	})

	t.Run("refuses to escape the workspace root", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveSDKManagedPath("apps/demo", "../../../outside")
		require.ErrorContains(t, err, "escapes the workspace root")
	})

	t.Run("reads Windows separators", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "apps/demo/.dagger/modules/greeter", mustResolve(t, "apps/demo", `.dagger\modules\greeter`))
	})

	t.Run("treats every entry as a path, never a ref", func(t *testing.T) {
		t.Parallel()
		// ResolveModuleEntrySource would hand this back untouched, reading the
		// dot as a domain; SDK scope entries are always paths.
		require.Equal(t, "apps/demo/modules/v1.2", mustResolve(t, "apps/demo", "modules/v1.2"))
	})

	t.Run("records workspace paths relative to the config directory", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ configDir, workspacePath, want string }{
			{"apps/demo", "apps/demo/.dagger/modules/greeter", ".dagger/modules/greeter"},
			{"apps/demo", "apps/demo", "."},
			{"apps/demo", "apps/shared", "../shared"},
			{".", "modules/greeter", "modules/greeter"},
			{"", "modules/greeter", "modules/greeter"},
		} {
			got, err := SDKManagedPathFor(tc.configDir, tc.workspacePath)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, cleanRelPath(tc.workspacePath), mustResolve(t, tc.configDir, got),
				"round trip through %q", tc.configDir)
		}
	})
}

func TestDeleteConfigValue(t *testing.T) {
	t.Parallel()

	data := []byte(`# workspace config
[modules.greeter]
source = "modules/greeter"
main = true

[modules.greeter.settings]
greeting = "hello"
enabled = true

[env.ci.modules.greeter.settings]
greeting = "hola"

[env.local]
`)

	t.Run("removes a base setting and keeps the rest", func(t *testing.T) {
		t.Parallel()

		out, err := DeleteConfigValue(data, "modules.greeter.settings.greeting")
		require.NoError(t, err)

		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.NotContains(t, cfg.Modules["greeter"].Settings, "greeting")
		require.Equal(t, true, cfg.Modules["greeter"].Settings["enabled"])
		require.Equal(t, "hola", cfg.Env["ci"].Modules["greeter"].Settings["greeting"])
		require.Contains(t, string(out), "# workspace config")
	})

	t.Run("removing the last base setting drops the settings section", func(t *testing.T) {
		t.Parallel()

		out, err := DeleteConfigValue(data, "modules.greeter.settings.greeting")
		require.NoError(t, err)
		out, err = DeleteConfigValue(out, "modules.greeter.settings.enabled")
		require.NoError(t, err)

		require.NotContains(t, string(out), "[modules.greeter.settings]")
		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.Empty(t, cfg.Modules["greeter"].Settings)
		require.Equal(t, "modules/greeter", cfg.Modules["greeter"].Source)
	})

	t.Run("removes an env setting and keeps the env defined", func(t *testing.T) {
		t.Parallel()

		out, err := DeleteConfigValue(data, "env.ci.modules.greeter.settings.greeting")
		require.NoError(t, err)

		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.Contains(t, cfg.Env, "ci")
		require.NotContains(t, cfg.Env["ci"].Modules, "greeter")
		require.Equal(t, "hello", cfg.Modules["greeter"].Settings["greeting"])
		require.Contains(t, cfg.Env, "local")
		require.Contains(t, string(out), "[env.ci]")
		require.NotContains(t, string(out), "[env]\n")
	})

	t.Run("removes boolean and list fields", func(t *testing.T) {
		t.Parallel()

		listData := []byte(`ignore = ["dist"]
defaults_from_dotenv = true
check-generated = false

[modules.greeter]
source = "modules/greeter"
main = true

[modules.greeter.check]
skip = ["slow"]
`)

		out, err := DeleteConfigValue(listData, "modules.greeter.main")
		require.NoError(t, err)
		out, err = DeleteConfigValue(out, "modules.greeter.check.skip")
		require.NoError(t, err)
		out, err = DeleteConfigValue(out, "ignore")
		require.NoError(t, err)
		out, err = DeleteConfigValue(out, "defaults_from_dotenv")
		require.NoError(t, err)
		out, err = DeleteConfigValue(out, "check-generated")
		require.NoError(t, err)

		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.False(t, cfg.Modules["greeter"].Main)
		require.Empty(t, cfg.Modules["greeter"].Check.Skip)
		require.Empty(t, cfg.Ignore)
		require.False(t, cfg.DefaultsFromDotEnv)
		require.Nil(t, cfg.CheckGenerated)
		require.NotContains(t, string(out), "main")
		require.NotContains(t, string(out), "check-generated")
	})

	t.Run("removes explicitly set zero values", func(t *testing.T) {
		t.Parallel()

		zeroData := []byte(`ignore = []
defaults_from_dotenv = false

[modules.greeter]
source = "modules/greeter"
main = false
`)

		for _, tc := range []struct {
			key  string
			line string
		}{
			{"ignore", "ignore"},
			{"defaults_from_dotenv", "defaults_from_dotenv"},
			{"modules.greeter.main", "main"},
		} {
			out, err := DeleteConfigValue(zeroData, tc.key)
			require.NoError(t, err, tc.key)
			require.NotContains(t, string(out), tc.line, tc.key)

			_, err = DeleteConfigValue(out, tc.key)
			require.ErrorContains(t, err, fmt.Sprintf("key %q is not set", tc.key), tc.key)
		}
	})

	t.Run("errors when the key is not set", func(t *testing.T) {
		t.Parallel()

		for _, key := range []string{
			"modules.greeter.settings.missing",
			"modules.missing.settings.greeting",
			"env.missing.modules.greeter.settings.greeting",
			"env.ci.modules.missing.settings.greeting",
			"env.ci.modules.greeter.settings.enabled",
			"modules.greeter.legacy-default-path",
			"check-generated",
			"ignore",
		} {
			_, err := DeleteConfigValue(data, key)
			require.ErrorContains(t, err, fmt.Sprintf("key %q is not set", key), key)
		}
	})

	t.Run("rejects invalid and protected keys", func(t *testing.T) {
		t.Parallel()

		_, err := DeleteConfigValue(data, "")
		require.ErrorContains(t, err, "key is required")

		_, err = DeleteConfigValue(data, "modules.greeter.source")
		require.ErrorContains(t, err, "cannot unset modules.greeter.source")

		_, err = DeleteConfigValue(data, "modules.greeter")
		require.ErrorContains(t, err, `cannot unset "modules.greeter" directly; use dagger module uninstall to remove a module`)

		_, err = DeleteConfigValue(data, "modules.greeter.settings")
		require.ErrorContains(t, err, `cannot unset "modules.greeter.settings" directly`)

		_, err = DeleteConfigValue(data, "modules.greeter.badfield")
		require.ErrorContains(t, err, "unknown config key")

		_, err = DeleteConfigValue(data, "sdks.go.module")
		require.ErrorContains(t, err, "unset the containing SDK entry")

		portsData := []byte("[ports.3000]\nbackendService = \"web\"\nbackendPort = 8080\n")
		_, err = DeleteConfigValue(portsData, "ports.3000.backendService")
		require.ErrorContains(t, err, "cannot unset")
	})

	t.Run("removes keys without dedicated handling", func(t *testing.T) {
		t.Parallel()

		pinned := []byte(`[modules.greeter]
source = "modules/greeter"
pin = "abc123"
`)

		out, err := DeleteConfigValue(pinned, "modules.greeter.pin")
		require.NoError(t, err)
		require.NotContains(t, string(out), "pin")

		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.Equal(t, "modules/greeter", cfg.Modules["greeter"].Source)
	})

	t.Run("removes quoted setting keys", func(t *testing.T) {
		t.Parallel()

		quoted := []byte(`[modules."my.module"]
source = "modules/my.module"

[modules."my.module".settings]
"some.key" = "value"
other = "kept"
`)

		out, err := DeleteConfigValue(quoted, `modules."my.module".settings."some.key"`)
		require.NoError(t, err)

		cfg, err := ParseConfig(out)
		require.NoError(t, err)
		require.NotContains(t, cfg.Modules["my.module"].Settings, "some.key")
		require.Equal(t, "kept", cfg.Modules["my.module"].Settings["other"])
	})
}

func TestUndefinedEnvErrorExtensions(t *testing.T) {
	t.Parallel()

	cfg := &Config{Env: map[string]EnvOverlay{"ci": {}, "prod": {}}}
	err := NewUndefinedEnvError(cfg, "prdo")
	require.EqualError(t, err, `workspace env "prdo" is not defined (defined envs: ci, prod)`)

	// dagql attaches Extensions() from any error in the wrap chain via
	// errors.As, so the marker must survive the fmt.Errorf wrapping the
	// workspace-load path adds.
	wrapped := fmt.Errorf("query module objects: loading workspace: %w", err)
	var ext interface{ Extensions() map[string]any }
	require.True(t, errors.As(wrapped, &ext))
	require.Equal(t, UndefinedEnvErrorType, ext.Extensions()["_type"])
	require.Equal(t, "prdo", ext.Extensions()["env"])
}

func TestParseListValue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"single element", ".", []string{"."}},
		{"comma-separated", "smoke, regression", []string{"smoke", "regression"}},
		{"bracketed bare elements", "[.]", []string{"."}},
		{"bracketed comma-separated", "[a, b]", []string{"a", "b"}},
		{"quoted elements", `["smoke", "regression"]`, []string{"smoke", "regression"}},
		{"single-quoted elements", `['smoke', 'regression']`, []string{"smoke", "regression"}},
		{"quoted element keeps commas", `["a,b", "c"]`, []string{"a,b", "c"}},
		{"quoted element keeps brackets", `["[abc]"]`, []string{"[abc]"}},
		{"quoted element keeps backslashes verbatim", `["C:\foo"]`, []string{`C:\foo`}},
		{"quoted element keeps the other quote kind", `['say "hi"']`, []string{`say "hi"`}},
		{"unbracketed quoted element", `"a,b"`, []string{"a,b"}},
		{"numbers stay strings", "[1, 2]", []string{"1", "2"}},
		{"glob-looking element is not an array", "[abc]*", []string{"[abc]*"}},
		{"brackets are stripped from a bare bracketed element", "[abc]", []string{"abc"}},
		{"empty array", "[]", []string{}},
		{"empty array with whitespace", "[ ]", []string{}},
		{"whitespace is trimmed", "  a , b  ", []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseListValue(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	for _, tc := range []struct {
		name    string
		in      string
		wantErr string
	}{
		{"empty value", "", "list value is empty"},
		{"whitespace only", "   ", "list value is empty"},
		{"trailing comma", "a,b,", `empty element after "b"`},
		{"leading comma", ",a", "empty element"},
		{"consecutive commas", "[a,,b]", "empty element"},
		{"quoted elements without a comma", `["a" "b"]`, `unexpected text "\"b\"" after quoted element "a"`},
		{"text after a closing quote", `["a"b]`, `unexpected text "b" after quoted element "a"`},
		{"unterminated quote", `["a, b]`, "unterminated quote"},
		{"stray quote in a bare element", `[a"b]`, `stray quote in element a"b`},
		{"quote in the middle of a bare element", `it's`, `stray quote in element it's`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseListValue(tc.in)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFindSettingSource(t *testing.T) {
	data := []byte(`[MODULES.consumer.SETTINGS]
input = "base"
[env.dev.modules.consumer.settings]
input = "dev"
`)
	user := &UserWorkspaceOverlay{Modules: map[string]EnvModuleOverlay{
		"consumer": {Settings: map[string]any{"input": "personal"}},
	}}
	const base = "modules.consumer.settings.input"
	const dev = "env.dev." + base
	find := func(env string, overlay *UserWorkspaceOverlay) SettingSource {
		return FindSettingSource(data, overlay, env, "consumer", "input")
	}
	require.Equal(t, SettingSource{Path: base, Line: 2, Value: "base"}, find("", nil))
	require.Equal(t, SettingSource{Path: base, User: true, Value: "personal"}, find("", user))
	require.Equal(t, SettingSource{Path: dev, Line: 4, Value: "dev"}, find("dev", user))
	user.Env = map[string]EnvOverlay{"dev": {Modules: map[string]EnvModuleOverlay{
		"consumer": {Settings: map[string]any{"input": "dev"}},
	}}}
	require.Equal(t, SettingSource{Path: dev, User: true, Value: "dev"}, find("dev", user))
}

func TestAppendSchemaOverlayEntry(t *testing.T) {
	t.Parallel()

	existing := []byte(`# Dagger workspace configuration
[modules.go-toolchain]
source = "./go"

[modules.go-toolchain.settings]
version = "1.26"`)

	updated, err := AppendSchemaOverlayEntry(existing, "go-toolchain", SchemaOverlayEntry{
		Object:       "Go",
		Function:     "test",
		Argument:     "race",
		DefaultValue: true,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(updated), string(existing)+"\n"))

	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	entry := cfg.Modules["go-toolchain"]
	require.Equal(t, map[string]any{"version": "1.26"}, entry.Settings)
	require.Equal(t, []SchemaOverlayEntry{{Object: "Go", Function: "test", Argument: "race", DefaultValue: true}}, entry.SchemaOverlay)
}

func TestAppendSchemaOverlayEntryRoundTrips(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value any
		want  any
	}{
		{map[string]any{"a": json.Number("1"), "b c": []any{"x"}}, map[string]any{"a": int64(1), "b c": []any{"x"}}},
		{[]any{"1", "2"}, []any{"1", "2"}},
		{"a\x1b\vb", "a\x1b\vb"},
		{1e21, 1e21},
		{float64(2), float64(2)},
	} {
		updated, err := AppendSchemaOverlayEntry(nil, "m", SchemaOverlayEntry{Object: "M", Function: "f", Argument: "a", DefaultValue: tc.value})
		require.NoError(t, err, "%#v", tc.value)
		cfg, err := ParseConfig(updated)
		require.NoError(t, err)
		require.Equal(t, tc.want, cfg.Modules["m"].SchemaOverlay[0].DefaultValue)
	}
	for _, value := range []any{"a\xffb", nil} {
		_, err := AppendSchemaOverlayEntry(nil, "m", SchemaOverlayEntry{Object: "M", Function: "f", Argument: "a", DefaultValue: value})
		require.Error(t, err, "%#v", value)
	}
}
