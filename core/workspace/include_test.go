package workspace

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mergeIncluded parses both configs from their TOML source, so every case
// exercises the same explicit-key detection the engine uses.
func mergeIncluded(t *testing.T, includedTOML, currentTOML string) (*Config, error) {
	t.Helper()

	included, err := ParseConfig([]byte(includedTOML))
	require.NoError(t, err)
	current, err := ParseConfig([]byte(currentTOML))
	require.NoError(t, err)
	currentKeys, err := ExplicitConfigKeys([]byte(currentTOML))
	require.NoError(t, err)

	return MergeIncludedConfig(included, current, currentKeys)
}

func mustMergeIncluded(t *testing.T, includedTOML, currentTOML string) *Config {
	t.Helper()

	merged, err := mergeIncluded(t, includedTOML, currentTOML)
	require.NoError(t, err)
	return merged
}

func TestMergeIncludedConfigInheritsAndOverrides(t *testing.T) {
	t.Parallel()

	included := `ignore = ["base-dist"]
defaults_from_dotenv = true
check-generated = false

[modules.go]
source = "github.com/acme/go-toolchain@v1"
pin = "aaa"
main = true
up.skip = ["base-service"]

[modules.go.settings]
version = "1.22"
strict = true

[modules.node]
source = "github.com/acme/node-toolchain@v2"
`

	current := `[modules.go.settings]
version = "1.24"

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/base@v1"}}, merged.Include)
	require.Equal(t, []string{"base-dist"}, merged.Ignore)
	require.True(t, merged.DefaultsFromDotEnv)
	require.NotNil(t, merged.CheckGenerated)
	require.False(t, *merged.CheckGenerated)

	// The source-less entry inherits its ref, pin, main selection and skips, and
	// overrides one setting while keeping the others.
	goEntry := merged.Modules["go"]
	require.Equal(t, "github.com/acme/go-toolchain@v1", goEntry.Source)
	require.Equal(t, "aaa", goEntry.Pin)
	require.True(t, goEntry.Main)
	require.Equal(t, []string{"base-service"}, goEntry.Up.Skip)
	require.Equal(t, map[string]any{"version": "1.24", "strict": true}, goEntry.Settings)

	require.Equal(t, "github.com/acme/node-toolchain@v2", merged.Modules["node"].Source)
}

func TestMergeIncludedConfigCurrentWins(t *testing.T) {
	t.Parallel()

	included := `ignore = ["base-dist"]

[modules.go]
source = "github.com/acme/go-toolchain@v1"
pin = "aaa"

[modules.go.settings]
version = "1.22"

[ports.3000]
backendService = "base:web"
backendPort = 8080
`

	current := `ignore = ["dist"]

[modules.go]
source = "github.com/acme/go-toolchain@v2"

[ports.3000]
backendService = "app:web"
backendPort = 9090

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Equal(t, []string{"dist"}, merged.Ignore)
	// A replacing source drops the inherited pin, which belonged to the ref it
	// replaced.
	require.Equal(t, "github.com/acme/go-toolchain@v2", merged.Modules["go"].Source)
	require.Empty(t, merged.Modules["go"].Pin)
	require.Equal(t, map[string]any{"version": "1.22"}, merged.Modules["go"].Settings)
	require.Equal(t, PortMapping{BackendService: "app:web", BackendPort: 9090}, merged.Ports["3000"])
}

func TestMergeIncludedConfigLonePinUpdatesInheritedSource(t *testing.T) {
	t.Parallel()

	included := `[modules.go]
source = "github.com/acme/go-toolchain@v1"
pin = "aaa"
`
	current := `[modules.go]
pin = "bbb"

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Equal(t, "github.com/acme/go-toolchain@v1", merged.Modules["go"].Source)
	require.Equal(t, "bbb", merged.Modules["go"].Pin)
}

func TestLegacyEntrypointOverridesIncludedMain(t *testing.T) {
	t.Parallel()

	included := `[modules.go]
source = "github.com/acme/go-toolchain@v1"
main = true
`
	legacy := `[modules.go]
entrypoint = false # Deprecated spelling of main, for compatibility testing only.

[[include]]
source = "github.com/acme/base@v1"
`
	merged := mustMergeIncluded(t, included, legacy)
	require.False(t, merged.Modules["go"].Main)
}

func TestMergeIncludedConfigExplicitZeroOverrides(t *testing.T) {
	t.Parallel()

	included := `ignore = ["base-dist"]
defaults_from_dotenv = true
check-generated = true

[modules.go]
source = "github.com/acme/go-toolchain@v1"
main = true
up.skip = ["base-service"]
generate.skip = ["base-client"]
check.skip = ["lint"]
`

	current := `ignore = []
defaults_from_dotenv = false
check-generated = false

[modules.go]
main = false
up.skip = []
generate.skip = []

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Empty(t, merged.Ignore)
	require.False(t, merged.DefaultsFromDotEnv)
	require.NotNil(t, merged.CheckGenerated)
	require.False(t, *merged.CheckGenerated)
	entry := merged.Modules["go"]
	require.False(t, entry.Main)
	require.Empty(t, entry.Up.Skip)
	require.Empty(t, entry.Generate.Skip)
	require.Equal(t, []string{"lint"}, entry.Check.Skip, "a skip list the current config leaves alone is inherited")
}

func TestMergeIncludedConfigEnvSourcePinCoupling(t *testing.T) {
	t.Parallel()

	included := `[modules.go]
source = "github.com/acme/go-toolchain@v1"

[env.ci.modules.go]
source = "github.com/acme/go-toolchain@v2"
pin = "aaa"
settings.version = "1.22"
`

	current := `[env.ci.modules.go]
source = "github.com/acme/go-toolchain@v3"

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	overlay := merged.Env["ci"].Modules["go"]
	require.Equal(t, "github.com/acme/go-toolchain@v3", overlay.Source)
	require.Empty(t, overlay.Pin, "the inherited pin belonged to the ref the current source replaced")
	require.Equal(t, map[string]any{"version": "1.22"}, overlay.Settings)
}

func TestMergeIncludedConfigKeepsInheritedWhenAbsent(t *testing.T) {
	t.Parallel()

	included := `ignore = ["base-dist"]
defaults_from_dotenv = true

[modules.go]
source = "github.com/acme/go-toolchain@v1"
main = true
check.skip = ["lint"]
`

	current := `[modules.go.settings]
version = "1.24"

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Equal(t, []string{"base-dist"}, merged.Ignore)
	require.True(t, merged.DefaultsFromDotEnv)
	require.True(t, merged.Modules["go"].Main)
	require.Equal(t, []string{"lint"}, merged.Modules["go"].Check.Skip)
}

func TestMergeIncludedConfigDropsSDKsAndLegacyDefaultPath(t *testing.T) {
	t.Parallel()

	included := `[modules.go-sdk]
source = "github.com/acme/go-sdk@v1"
legacy-default-path = true

[sdks.go]
module = "go-sdk"

[sdks.go.scopes."modules/ci"]
is-module = true
`

	current := `

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	entry := merged.Modules["go-sdk"]
	require.Equal(t, "github.com/acme/go-sdk@v1", entry.Source, "the provider module is still inherited")
	require.False(t, entry.LegacyDefaultPath)
	require.Empty(t, merged.SDKs, "an included SDK's scopes are paths into the base tree")
}

func TestMergeIncludedConfigKeepsCurrentSDKs(t *testing.T) {
	t.Parallel()

	included := `[modules.go-sdk]
source = "github.com/acme/go-sdk@v1"

[sdks.base-go]
module = "go-sdk"
`

	// The provider is installed locally: ValidateSDKs runs when the file is
	// parsed, so an SDK whose provider only exists in the included config
	// cannot be declared here (TestSDKProviderMustBeInstalledLocally).
	current := `[modules.go-sdk]
source = "github.com/acme/local-go-sdk@v2"

[sdks.go]
module = "go-sdk"

[sdks.go.scopes."modules/ci"]
is-module = true

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	// Wholesale, not merged: the current workspace's declarations are the only
	// ones whose scopes name paths that exist here.
	require.Equal(t, map[string]SDKEntry{
		"go": {
			Module: "go-sdk",
			Scopes: map[string]SDKScope{"modules/ci": {IsModule: true}},
		},
	}, merged.SDKs)
}

func TestMergeIncludedConfigEnvs(t *testing.T) {
	t.Parallel()

	included := `[modules.go]
source = "github.com/acme/go-toolchain@v1"

[env.ci.modules.go.settings]
version = "1.22"
strict = true

[env.base-only.modules.go.settings]
version = "1.20"
`

	current := `[env.ci.modules.go.settings]
version = "1.24"

[env.local.modules.go.settings]
version = "1.25"

[[include]]
source = "github.com/acme/base@v1"
`

	merged := mustMergeIncluded(t, included, current)

	require.Equal(t, map[string]any{"version": "1.24", "strict": true}, merged.Env["ci"].Modules["go"].Settings)
	require.Equal(t, map[string]any{"version": "1.20"}, merged.Env["base-only"].Modules["go"].Settings)
	require.Equal(t, map[string]any{"version": "1.25"}, merged.Env["local"].Modules["go"].Settings)
}

func TestMergeIncludedConfigRejectsNestedInclude(t *testing.T) {
	t.Parallel()

	_, err := mergeIncluded(t,
		`[[include]]
source = "github.com/acme/deeper@v1"`,
		`[[include]]
source = "github.com/acme/base@v1"`,
	)

	var nested *NestedIncludeError
	require.ErrorAs(t, err, &nested)
	require.Equal(t, "github.com/acme/base@v1", nested.Include)
	require.Equal(t, "github.com/acme/deeper@v1", nested.Nested)
	require.Contains(t, err.Error(), "nested includes are not supported")
}

func TestMergeIncludedConfigWithoutIncludedConfig(t *testing.T) {
	t.Parallel()

	current, err := ParseConfig([]byte(`[modules.go]
source = "github.com/acme/go-toolchain@v1"
`))
	require.NoError(t, err)

	merged, err := MergeIncludedConfig(nil, current, nil)
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/go-toolchain@v1", merged.Modules["go"].Source)
}

func TestValidateEffectiveConfig(t *testing.T) {
	t.Parallel()

	t.Run("accepts a complete config", func(t *testing.T) {
		t.Parallel()

		cfg, err := ParseConfig([]byte(`[modules.go]
source = "github.com/acme/go-toolchain@v1"

[ports.3000]
backendService = "app:web"
backendPort = 8080
`))
		require.NoError(t, err)
		require.NoError(t, ValidateEffectiveConfig(cfg))
	})

	t.Run("rejects a source-less module with no include", func(t *testing.T) {
		t.Parallel()

		cfg, err := ParseConfig([]byte(`[modules.go.settings]
version = "1.24"
`))
		require.NoError(t, err)

		err = ValidateEffectiveConfig(cfg)
		require.ErrorContains(t, err, `module "go" has no source`)
		require.ErrorContains(t, err, "name a source, or supply one")
		require.NotContains(t, err.Error(), "after merging include", "there is no include to blame")
	})

	t.Run("rejects a source-less module left over by an include", func(t *testing.T) {
		t.Parallel()

		merged := mustMergeIncluded(t,
			`[modules.node]
source = "github.com/acme/node-toolchain@v1"
`,
			`[modules.go.settings]
version = "1.24"

[[include]]
source = "github.com/acme/base@v1"
`)

		err := ValidateEffectiveConfig(merged)
		require.ErrorContains(t, err, `module "go" has no source`)
		require.ErrorContains(t, err, "github.com/acme/base@v1")
	})

	t.Run("accepts a partial port mapping", func(t *testing.T) {
		t.Parallel()

		// `dagger workspace config ports.3000.backendService web` writes one key
		// at a time, so a half-written mapping is a state the CLI produces and
		// existing configs are in; rejecting it would break reads that work.
		cfg, err := ParseConfig([]byte(`[ports.3000]
backendService = "app:web"
`))
		require.NoError(t, err)
		require.NoError(t, ValidateEffectiveConfig(cfg))

		cfg, err = ParseConfig([]byte(`[ports.3000]
backendPort = 8080
`))
		require.NoError(t, err)
		require.NoError(t, ValidateEffectiveConfig(cfg))
	})
}

func TestExplicitConfigKeys(t *testing.T) {
	t.Parallel()

	keys, err := ExplicitConfigKeys([]byte(`ignore = []

[modules.go]
main = false
check.skip = []

[modules."my.mod"]
source = "github.com/acme/mod@v1"

[modules.go.settings]
version = "1.24"

[ports.3000]
backendPort = 8080

[sdks.go]
module = "go"

[[include]]
source = "github.com/acme/base@v1"
`))
	require.NoError(t, err)

	for _, key := range []string{
		"ignore",
		"modules.go.main",
		"modules.go.check.skip",
		"modules.go.settings.version",
		`modules."my.mod".source`,
		"ports.3000.backendPort",
	} {
		require.True(t, keys[key], "expected explicit key %q in %v", key, keys)
	}
	require.False(t, keys["modules.go.source"], "absent keys must not be reported as explicit")
	require.True(t, keys["sdks.go.module"], "ordinary keys under a new top-level table are still explicit")
	require.False(t, keys["include"], "the include list is carried over wholesale, so its presence decides nothing")
}

func TestConfigIncludeRoundTrip(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(`[modules.go.settings]
version = "1.24"

[[include]]
source = "github.com/acme/base@v1"
`))
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/base@v1"}}, cfg.Include)

	serialized := SerializeConfig(cfg)
	require.Contains(t, string(serialized), `[[include]]
source = "github.com/acme/base@v1"`)
	require.NotContains(t, string(serialized), `source = ""`)

	reparsed, err := ParseConfig(serialized)
	require.NoError(t, err)
	require.Equal(t, cfg.Include, reparsed.Include)
	require.Equal(t, cfg.Modules, reparsed.Modules)
}

func TestValidateIncludesRejectsAnEmptySource(t *testing.T) {
	t.Parallel()

	cfg, err := ParseConfig([]byte(`[[include]]
source = ""
`))
	require.NoError(t, err)
	require.ErrorContains(t, ValidateIncludes(cfg), "workspace include 1 has no source")

	// And the CLI refuses to write one in the first place.
	_, err = WriteConfigValue(nil, "include", "")
	require.ErrorContains(t, err, "include source is required")
}

func TestCheckConfigFieldsRejectsUnknownIncludeFields(t *testing.T) {
	t.Parallel()

	_, err := CheckConfigFields([]byte(`[[include]]
source = "./base.toml"
sorce = "./other.toml"
`), "dagger.toml")
	require.EqualError(t, err, "dagger.toml:3:1: unknown field include.sorce")

	_, err = CheckConfigFields([]byte(`[[include]]
source = "./base.toml"
`), "dagger.toml")
	require.NoError(t, err)
}

func TestConfigIncludeWriteReadDelete(t *testing.T) {
	t.Parallel()

	// The config shape is an array of tables, but the CLI addresses the single
	// supported include as one value.
	written, err := WriteConfigValue(nil, "include", "github.com/acme/base@v1")
	require.NoError(t, err)
	require.Contains(t, string(written), "[[include]]")

	cfg, err := ParseConfig(written)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/base@v1"}}, cfg.Include)

	// Setting it again replaces rather than appends: only one is supported.
	rewritten, err := WriteConfigValue(written, "include", "github.com/acme/other@v2")
	require.NoError(t, err)
	cfg, err = ParseConfig(rewritten)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/other@v2"}}, cfg.Include)
}

func TestUpdateConfigBytesKeepsSourcelessOverride(t *testing.T) {
	t.Parallel()

	existing := []byte(`# base config
[modules.go]
settings.version = "1.24"

[[include]]
source = "github.com/acme/base@v1"
`)

	updated, err := WriteConfigValue(existing, "modules.go.settings.strict", "true")
	require.NoError(t, err)

	require.NotContains(t, string(updated), `source = ""`)
	require.Contains(t, string(updated), "# base config")

	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/base@v1"}}, cfg.Include)
	require.Equal(t, map[string]any{"version": "1.24", "strict": true}, cfg.Modules["go"].Settings)
}

func TestUpdateConfigBytesLeavesAnUntouchedIncludeAlone(t *testing.T) {
	t.Parallel()

	existing := []byte(`ignore = ["node_modules"]

[modules.go]
source = "github.com/acme/go-toolchain@v1"

# the team's shared base, pinned by dagger.lock
[[include]]
source = "github.com/acme/base@v1"
`)

	updated, err := WriteConfigValue(existing, "modules.go.settings.strict", "true")
	require.NoError(t, err)

	// A write that has nothing to do with the include must not move the block
	// or drop the comment above it.
	require.Contains(t, string(updated), "# the team's shared base, pinned by dagger.lock\n[[include]]")
	require.Greater(t, strings.Index(string(updated), "[[include]]"), strings.Index(string(updated), "[modules.go]"))

	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "github.com/acme/base@v1"}}, cfg.Include)
	require.Equal(t, []string{"node_modules"}, cfg.Ignore)
	require.Equal(t, map[string]any{"strict": true}, cfg.Modules["go"].Settings)
}

func TestWriteIncludeKeepsMultilineStrings(t *testing.T) {
	t.Parallel()

	data := []byte("[modules.ci]\nsource = \"github.com/acme/ci@v1\"\n\n[modules.ci.settings]\nnote = \"\"\"\nfirst\n\n\nlast\"\"\"\n")
	updated, err := WriteConfigValue(data, "include", "./base.toml")
	require.NoError(t, err)

	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, "first\n\n\nlast", cfg.Modules["ci"].Settings["note"])
	require.Equal(t, []IncludeEntry{{Source: "./base.toml"}}, cfg.Include)
}

func TestWriteIncludeReplacesACommentedHeader(t *testing.T) {
	t.Parallel()

	data := []byte("[[include]] # shared base\nsource = \"./old.toml\"\n\n[modules.ci]\nsource = \"github.com/acme/ci@v1\"\n")
	updated, err := WriteConfigValue(data, "include", "./new.toml")
	require.NoError(t, err)

	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "./new.toml"}}, cfg.Include)
	require.Equal(t, "github.com/acme/ci@v1", cfg.Modules["ci"].Source)
}

func TestExplicitConfigKeysAreCanonical(t *testing.T) {
	t.Parallel()

	data := []byte("IGNORE = []\n\n[modules.ci]\nMAIN = false\n\n[modules.ci.settings]\nGoVersion = \"1.24\"\n")
	keys, err := ExplicitConfigKeys(data)
	require.NoError(t, err)
	require.True(t, keys["ignore"])
	require.True(t, keys["modules.ci.main"])
	require.True(t, keys["modules.ci.settings.GoVersion"])

	current, err := ParseConfig(data)
	require.NoError(t, err)
	included := &Config{
		Ignore:  []string{"base"},
		Modules: map[string]ModuleEntry{"ci": {Source: "github.com/acme/ci@v1", Main: true}},
	}
	merged, err := MergeIncludedConfig(included, current, keys)
	require.NoError(t, err)
	require.Empty(t, merged.Ignore)
	require.False(t, merged.Modules["ci"].Main)
}

func TestSDKProviderMustBeInstalledLocally(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte("[[include]]\nsource = \"./base.toml\"\n\n[sdks.go]\nmodule = \"ci\"\n"))
	require.ErrorContains(t, err, `SDK "go" references module "ci", which is not installed`)
}

func TestWriteIncludeReplacesADecoderCaseVariant(t *testing.T) {
	t.Parallel()

	data := []byte("[[INCLUDE]]\nSOURCE = \"./old.toml\"\n")
	updated, err := WriteConfigValue(data, "include", "./new.toml")
	require.NoError(t, err)

	_, err = CheckConfigFields(updated, "dagger.toml")
	require.NoError(t, err)
	cfg, err := ParseConfig(updated)
	require.NoError(t, err)
	require.Equal(t, []IncludeEntry{{Source: "./new.toml"}}, cfg.Include)
}
