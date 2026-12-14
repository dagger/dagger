package core

// These tests cover `dagger module settings`, the typed command for editing module
// settings declared by installed workspace modules. They verify discovery,
// read/write behavior, env scoping, and how settings map to workspace config.
//
// See also:
// - workspace_env_management_test.go: environment lifecycle and env-scoped config.
// - workspace_config_test.go: lower-level workspace config behavior.
//
// Storage examples in this file intentionally use `[modules.<alias>.settings]`
// and `[env.<name>.modules.<alias>.settings]`. That terminology is part of the
// design being specified here. Any legacy storage naming, if it needs coverage,
// belongs in migration or compat tests instead of this command spec.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// TestWorkspaceSettingsCommandGrammar fixes the command shape before any
// implementation details. The command is intentionally positional and requires
// an explicit module alias at every depth so it stays unambiguous.
func (WorkspaceSuite) TestWorkspaceSettingsCommandGrammar(ctx context.Context, t *testctx.T) {
	t.Run("settings supports zero, one, two, or trailing value positional args", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"
main = true

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerExec(ctx, t, workdir, "module", "settings")
		require.NoError(t, err)
		require.Contains(t, string(out), "aws")
		require.Contains(t, string(out), "region")
		require.Contains(t, string(out), "us-west-2")

		out, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws")
		require.NoError(t, err)
		require.Contains(t, string(out), "MODULE")
		require.Contains(t, string(out), "KEY")
		require.Contains(t, string(out), "VALUE")
		require.Contains(t, string(out), "DESCRIPTION")
		require.Contains(t, string(out), "region")

		out, err = hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", strings.TrimSpace(string(out)))

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "eu-central-1")
		require.NoError(t, err)

		out, err = hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "eu-central-1", "extra")
		require.Error(t, err)
		requireErrOut(t, err, `setting "region" of module "aws" is not a list and accepts a single value`)
	})

	t.Run("module omission is never supported, even for a single main module", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.greeter]
source = "modules/greeter"
main = true

[modules.greeter.settings]
greeting = "hello"
`, workspaceSettingsGreeterModule("modules/greeter", "greeter"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "greeting")
		require.Error(t, err)
		requireErrOut(t, err, `module "greeting" is not installed in the workspace`)
	})

	t.Run("module selection always uses the workspace alias, not the module's intrinsic name", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.prod-aws]
source = "modules/aws"

[modules.prod-aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "prod-aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", strings.TrimSpace(string(out)))

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region")
		require.Error(t, err)
		requireErrOut(t, err, `module "aws" is not installed in the workspace`)
	})
}

// TestWorkspaceSettingsDiscovery defines the high-level, compact settings UX
// that `dagger module settings` should provide on top of constructor introspection.
func (WorkspaceSuite) TestWorkspaceSettingsDiscovery(ctx context.Context, t *testctx.T) {
	t.Run("settings with no module arg lists installed modules in deterministic order", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.vitest]
source = "modules/vitest"

[modules.aws]
source = "modules/aws"
`, workspaceSettingsAWSModule("modules/aws", "aws"), workspaceSettingsVitestModule("modules/vitest", "vitest"))

		out, err := hostDaggerExec(ctx, t, workdir, "module", "settings")
		require.NoError(t, err)

		output := string(out)
		require.Contains(t, output, "MODULE")
		require.Contains(t, output, "KEY")
		require.Contains(t, output, "VALUE")
		require.Contains(t, output, "DESCRIPTION")
		require.Contains(t, output, "aws")
		require.Contains(t, output, "vitest")
		require.Contains(t, output, "region")
		require.Contains(t, output, "failFast")
		require.Less(t, strings.Index(output, "aws"), strings.Index(output, "vitest"))
	})

	t.Run("settings MODULE shows compact setting table with current effective values", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"
main = true

[modules.aws.settings]
region = "us-west-2"
secretKey = "op://vault/aws"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws")
		require.NoError(t, err)

		output := string(out)
		require.Regexp(t, `(?m)^MODULE\s+KEY\s+VALUE\s+DESCRIPTION\s*$`, output)
		require.Contains(t, output, "aws")
		require.Contains(t, output, "region")
		require.Contains(t, output, "us-west-2")
		require.Contains(t, output, "Region used by this module.")
		require.Contains(t, output, "secretKey")
		require.Contains(t, output, "op://vault/aws")
		require.NotContains(t, output, "source")
		require.NotContains(t, output, "main")

		// An unset setting shows its constructor default, marked so it is not
		// mistaken for a configured value.
		require.Regexp(t, `(?m)^aws\s+format\s+json \(default\)\s+Output format for commands\.`, output)
	})

	t.Run("settings MODULE skips args not configurable from workspace settings", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.resources]
source = "modules/resources"

[modules.resources.settings]
name = "demo"
secret = "env://TOKEN"
`, workspaceSettingsResourcesModule("modules/resources", "resources"))

		out, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "resources")
		require.NoError(t, err)

		output := string(out)
		require.Contains(t, output, "name")
		require.Contains(t, output, "demo")
		require.Contains(t, output, "secret")
		require.Contains(t, output, "env://TOKEN")
		require.Contains(t, output, "dir")
		require.Contains(t, output, "labels")
		require.NotContains(t, output, "workspace")
		require.NotContains(t, output, "cache")

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "resources", "workspace")
		require.Error(t, err)
		requireErrOut(t, err, `module "resources" has no setting "workspace"`)

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "resources", "cache")
		require.Error(t, err)
		requireErrOut(t, err, `module "resources" has no setting "cache"`)
	})

	t.Run("settings MODULE in env scope shows effective values after overlay", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
format = "json"
region = "us-west-2"

[env.ci.modules.aws.settings]
region = "us-east-1"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerExec(ctx, t, workdir, "--env=ci", "module", "settings", "aws")
		require.NoError(t, err)

		output := string(out)
		require.Contains(t, output, "region")
		require.Contains(t, output, "us-east-1")
		require.Contains(t, output, "format")
		require.Contains(t, output, "json")
		require.NotContains(t, output, "us-west-2")
	})

	t.Run("unknown module fails clearly instead of printing an empty settings surface", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "missing")
		require.Error(t, err)
		requireErrOut(t, err, `module "missing" is not installed in the workspace`)
	})
}

// TestWorkspaceSettingsReadSemantics covers scalar reads for one setting at a
// time. These reads should behave like other scope-aware commands: the selected
// env changes what value is considered active.
func (WorkspaceSuite) TestWorkspaceSettingsReadSemantics(ctx context.Context, t *testctx.T) {
	t.Run("settings MODULE KEY reads the base-scope effective value", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", strings.TrimSpace(string(out)))
	})

	t.Run("settings MODULE KEY shows the constructor default when unset", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "format")
		require.NoError(t, err)
		require.Equal(t, "json (default)", strings.TrimSpace(string(out)))

		// The default is not stored: raw config reads still report it unset.
		_, err = hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.aws.settings.format")
		require.Error(t, err)
		requireErrOut(t, err, `key "modules.aws.settings.format" is not set`)

		// A configured value wins over the default, and unsetting restores it.
		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "format", "yaml")
		require.NoError(t, err)
		out, err = hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "format")
		require.NoError(t, err)
		require.Equal(t, "yaml", strings.TrimSpace(string(out)))

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "format", "--unset")
		require.NoError(t, err)
		out, err = hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "format")
		require.NoError(t, err)
		require.Equal(t, "json (default)", strings.TrimSpace(string(out)))

		// A setting with no default still reads as empty when unset.
		out, err = hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "secretKey")
		require.NoError(t, err)
		require.Empty(t, strings.TrimSpace(string(out)))
	})

	t.Run("settings MODULE KEY with env reads the effective env value with base fallback", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
format = "json"
region = "us-west-2"

[env.ci.modules.aws.settings]
region = "us-east-1"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerOutput(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "format")
		require.NoError(t, err)
		require.Equal(t, "json", strings.TrimSpace(string(out)))
	})

	t.Run("missing env fails clearly instead of silently falling back to base", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region")
		require.Error(t, err)
		requireErrOut(t, err, `workspace env "ci" is not defined`)
	})

	t.Run("unknown setting fails clearly and does not expose non-setting metadata", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "missing")
		require.Error(t, err)
		requireErrOut(t, err, `module "aws" has no setting "missing"`)

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "source")
		require.Error(t, err)
		requireErrOut(t, err, `module "aws" has no setting "source"`)
	})
}

// TestWorkspaceSettingsWriteSemantics defines where writes land. Reads are
// effective in the selected scope; writes mutate that scope's stored settings.
func (WorkspaceSuite) TestWorkspaceSettingsWriteSemantics(ctx context.Context, t *testctx.T) {
	t.Run("base-scope writes update modules.<alias>.settings and affect later effective reads", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "eu-central-1")
		require.NoError(t, err)

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, "eu-central-1", cfg.Modules["aws"].Settings["region"])
	})

	t.Run("env-scoped writes update env.<name>.modules.<alias>.settings and leave base unchanged", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"

[env.ci]
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region", "us-east-1")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, "us-west-2", cfg.Modules["aws"].Settings["region"])
		require.Equal(t, "us-east-1", cfg.Env["ci"].Modules["aws"].Settings["region"])

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", strings.TrimSpace(string(out)))
	})

	t.Run("typed settings work on a module the env itself installed", func(ctx context.Context, t *testctx.T) {
		// The module exists only in the env overlay, so discovery has to run
		// with the env applied to see it at all.
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules]
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "--env=dev", "module", "install", "./modules/aws")
		require.NoError(t, err)

		_, err = hostDaggerExec(ctx, t, workdir, "--env=dev", "module", "settings", "aws", "region", "us-east-1")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.NotContains(t, cfg.Modules, "aws")
		require.Equal(t, "us-east-1", cfg.Env["dev"].Modules["aws"].Settings["region"])

		out, err := hostDaggerOutput(ctx, t, workdir, "--env=dev", "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", strings.TrimSpace(string(out)))

		_, err = hostDaggerExec(ctx, t, workdir, "--env=dev", "module", "settings", "--unset", "aws", "region")
		require.NoError(t, err)

		cfg = readInstalledWorkspaceConfig(t, workdir)
		require.NotContains(t, cfg.Env["dev"].Modules["aws"].Settings, "region")
		require.Equal(t, "modules/aws", cfg.Env["dev"].Modules["aws"].Source)
	})

	t.Run("env-scoped writes create a missing env with a notice", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		out, err := hostDaggerExec(ctx, t, workdir, "--env=staging", "module", "settings", "aws", "region", "us-east-1")
		require.NoError(t, err)
		require.Contains(t, string(out), `Created env "staging"`)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, "us-west-2", cfg.Modules["aws"].Settings["region"])
		require.Equal(t, "us-east-1", cfg.Env["staging"].Modules["aws"].Settings["region"])

		out, err = hostDaggerOutput(ctx, t, workdir, "--env=staging", "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", strings.TrimSpace(string(out)))

		// Writing again into the now-existing env doesn't repeat the notice.
		out, err = hostDaggerExec(ctx, t, workdir, "--env=staging", "module", "settings", "aws", "region", "eu-west-3")
		require.NoError(t, err)
		require.NotContains(t, string(out), "Created env")

		// Typed writes still validate the setting exists, even for a new env,
		// and a rejected write doesn't create the env as a side effect.
		_, err = hostDaggerExec(ctx, t, workdir, "--env=another", "module", "settings", "aws", "nope", "x")
		require.Error(t, err)
		requireErrOut(t, err, `module "aws" has no setting "nope"`)
		cfg = readInstalledWorkspaceConfig(t, workdir)
		require.NotContains(t, cfg.Env, "another")
	})

	t.Run("typed writes use the same coercion rules as config writes", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.vitest]
source = "modules/vitest"
`, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "failFast", "true")
		require.NoError(t, err)
		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "retries", "3")
		require.NoError(t, err)
		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", "smoke, regression")
		require.NoError(t, err)

		out, err := hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.failFast")
		require.NoError(t, err)
		require.Equal(t, "true", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.retries")
		require.NoError(t, err)
		require.Equal(t, "3", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.tags")
		require.NoError(t, err)
		require.Equal(t, "[smoke, regression]", strings.TrimSpace(string(out)))
	})

	t.Run("writes reject unknown modules, unknown settings, and workspace-owned fields", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		tests := []struct {
			args []string
			err  string
		}{
			{[]string{"missing", "region", "us-west-2"}, `module "missing" is not installed in the workspace`},
			{[]string{"aws", "missing", "value"}, `module "aws" has no setting "missing"`},
			{[]string{"aws", "source", "github.com/acme/aws"}, `module "aws" has no setting "source"`},
			{[]string{"aws", "main", "true"}, `module "aws" has no setting "main"`},
		}

		for _, tt := range tests {
			_, err := hostDaggerExec(ctx, t, workdir, append([]string{"module", "settings"}, tt.args...)...)
			require.Error(t, err)
			requireErrOut(t, err, tt.err)
		}
	})
}

// TestWorkspaceSettingsUnsetSemantics defines how settings are removed. Unset
// mutates the selected scope's stored settings, mirroring writes: base scope
// without --env, that environment's overlay with --env.
func (WorkspaceSuite) TestWorkspaceSettingsUnsetSemantics(ctx context.Context, t *testctx.T) {
	t.Run("base-scope unset removes the stored setting and keeps the rest", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
format = "json"
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "--unset")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.NotContains(t, cfg.Modules["aws"].Settings, "region")
		require.Equal(t, "json", cfg.Modules["aws"].Settings["format"])

		_, err = hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.aws.settings.region")
		require.Error(t, err)
		requireErrOut(t, err, `key "modules.aws.settings.region" is not set`)

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Empty(t, strings.TrimSpace(string(out)))
	})

	t.Run("env-scoped unset removes only the overlay value and leaves base intact", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"

[env.ci.modules.aws.settings]
region = "us-east-1"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region", "--unset")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, "us-west-2", cfg.Modules["aws"].Settings["region"])
		require.Contains(t, cfg.Env, "ci")
		require.NotContains(t, cfg.Env["ci"].Modules, "aws")

		out, err := hostDaggerOutput(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", strings.TrimSpace(string(out)))
	})

	t.Run("unset requires exactly MODULE and KEY", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "--unset")
		require.Error(t, err)
		requireErrOut(t, err, "--unset requires MODULE and KEY arguments")

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "value", "--unset")
		require.Error(t, err)
		requireErrOut(t, err, "--unset requires MODULE and KEY arguments")
	})

	t.Run("unset rejects unknown settings and errors when the setting is not stored", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "missing", "--unset")
		require.Error(t, err)
		requireErrOut(t, err, `module "aws" has no setting "missing"`)

		_, err = hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "format", "--unset")
		require.Error(t, err)
		requireErrOut(t, err, `key "modules.aws.settings.format" is not set`)
	})

	t.Run("raw config unset removes any settings key", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"
stale = "left over"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.aws.settings.stale", "-u")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.NotContains(t, cfg.Modules["aws"].Settings, "stale")
		require.Equal(t, "us-west-2", cfg.Modules["aws"].Settings["region"])

		_, err = hostDaggerExec(ctx, t, workdir, "workspace", "config", "--unset")
		require.Error(t, err)
		requireErrOut(t, err, "--unset requires a KEY argument")
	})
}

// TestWorkspaceSettingsConfigProjection locks in that `dagger module settings` is an
// ergonomic, typed projection over workspace config rather than a second
// storage system with independent semantics.
func (WorkspaceSuite) TestWorkspaceSettingsConfigProjection(ctx context.Context, t *testctx.T) {
	t.Run("settings reads agree with config reads for the same effective value", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"

[modules.aws.settings]
region = "us-west-2"

[env.ci.modules.aws.settings]
region = "us-east-1"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		settingsBase, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "aws", "region")
		require.NoError(t, err)
		configBase, err := hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, strings.TrimSpace(string(configBase)), strings.TrimSpace(string(settingsBase)))

		settingsEnv, err := hostDaggerOutput(ctx, t, workdir, "--env=ci", "module", "settings", "aws", "region")
		require.NoError(t, err)
		configEnv, err := hostDaggerOutput(ctx, t, workdir, "--env=ci", "workspace", "config", "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, strings.TrimSpace(string(configEnv)), strings.TrimSpace(string(settingsEnv)))
	})

	t.Run("a string setting stores number-looking and quoted values as strings", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"
main = true
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		for _, test := range []struct{ written, stored string }{
			// A float would lose the trailing zero.
			{"1.20", "1.20"},
			{"42", "42"},
			{"true", "true"},
			{"a,b", "a,b"},
			// Quotes that mark the value as a string are not part of it.
			{`"1.27"`, "1.27"},
			{`'1.27'`, "1.27"},
		} {
			_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", test.written)
			require.NoError(t, err, test.written)
			require.Equal(t, test.stored, readInstalledWorkspaceConfig(t, workdir).Modules["aws"].Settings["region"], test.written)

			out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "region")
			require.NoError(t, err, test.written)
			require.Equal(t, test.stored, strings.TrimSpace(string(out)), test.written)
		}

		// Raw config writes to the setting are typed the same way.
		_, err := hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.aws.settings.region", "1.30")
		require.NoError(t, err)
		require.Equal(t, "1.30", readInstalledWorkspaceConfig(t, workdir).Modules["aws"].Settings["region"])
	})

	t.Run("writes through settings are visible immediately through config and runtime behavior", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.aws]
source = "modules/aws"
main = true

[modules.aws.settings]
region = "us-west-2"
`, workspaceSettingsAWSModule("modules/aws", "aws"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "aws", "region", "eu-central-1")
		require.NoError(t, err)

		out, err := hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "--silent", "call", "region")
		require.NoError(t, err)
		require.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))
	})
}

// TestWorkspaceSettingsListValues locks in how list settings reach a module's
// constructor: TOML arrays deliver their elements as-is, comma-separated
// strings split into elements, and variadic writes through `dagger module settings`
// store each trailing argument verbatim as one element.
func (WorkspaceSuite) TestWorkspaceSettingsListValues(ctx context.Context, t *testctx.T) {
	const vitestConfig = `[modules.vitest]
source = "modules/vitest"
main = true

[modules.vitest.settings]
failFast = false
retries = 0
`

	t.Run("TOML array settings deliver their elements to the constructor", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig+`tags = ["smoke", "regression"]
`, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["smoke", "regression"]`, strings.TrimSpace(string(out)))
	})

	t.Run("comma-separated string settings deliver the same list", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig+`tags = "smoke,regression"
`, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["smoke", "regression"]`, strings.TrimSpace(string(out)))
	})

	t.Run("variadic writes round-trip through settings to the constructor", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", "smoke", "regression")
		require.NoError(t, err)

		out, err := hostDaggerOutput(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.tags")
		require.NoError(t, err)
		require.Equal(t, "[smoke, regression]", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["smoke", "regression"]`, strings.TrimSpace(string(out)))
	})

	t.Run("variadic values keep commas and JSON-looking elements verbatim", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", "smoke,regression", `["docs"]`)
		require.NoError(t, err)

		out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["smoke,regression", "[\"docs\"]"]`, strings.TrimSpace(string(out)))
	})

	t.Run("a single trailing value for a list setting keeps comma-splitting behavior", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", "smoke,regression")
		require.NoError(t, err)

		// The elements are stored as a native array, not a comma-joined string.
		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, []any{"smoke", "regression"}, cfg.Modules["vitest"].Settings["tags"])

		out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["smoke", "regression"]`, strings.TrimSpace(string(out)))
	})

	t.Run("a single trailing value for a list setting stores a one-element array", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", ".")
		require.NoError(t, err)

		cfg := readInstalledWorkspaceConfig(t, workdir)
		require.Equal(t, []any{"."}, cfg.Modules["vitest"].Settings["tags"])

		out, err := hostDaggerOutput(ctx, t, workdir, "module", "settings", "vitest", "tags")
		require.NoError(t, err)
		require.Equal(t, "[.]", strings.TrimSpace(string(out)))

		out, err = hostDaggerOutput(ctx, t, workdir, "--silent", "call", "tags", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `["."]`, strings.TrimSpace(string(out)))
	})

	t.Run("a bracketed single value for a list setting is read as an array literal", func(ctx context.Context, t *testctx.T) {
		for _, literal := range []string{`["smoke", "regression"]`, `[smoke, regression]`} {
			workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

			_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", literal)
			require.NoError(t, err, literal)

			cfg := readInstalledWorkspaceConfig(t, workdir)
			require.Equal(t, []any{"smoke", "regression"}, cfg.Modules["vitest"].Settings["tags"], literal)
		}
	})

	t.Run("malformed single values for a list setting fail instead of storing junk", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		for value, wantErr := range map[string]string{
			"":          "list value is empty",
			"a,b,":      "list value has an empty element",
			`["a" "b"]`: "list value has unexpected text",
		} {
			_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", value)
			require.Error(t, err, value)
			requireErrOut(t, err, `setting "tags" of module "vitest" is a list: `+wantErr)
		}
		require.NotContains(t, readInstalledWorkspaceConfig(t, workdir).Modules["vitest"].Settings, "tags")
	})

	t.Run("an empty list value stores an empty array", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "tags", "[]")
		require.NoError(t, err)
		require.Equal(t, []any{}, readInstalledWorkspaceConfig(t, workdir).Modules["vitest"].Settings["tags"])
	})

	t.Run("raw config writes to a list setting store an array too", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.tags", ".")
		require.NoError(t, err)
		require.Equal(t, []any{"."}, readInstalledWorkspaceConfig(t, workdir).Modules["vitest"].Settings["tags"])

		_, err = hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.tags", `["a" "b"]`)
		require.Error(t, err)
		requireErrOut(t, err, `setting "tags" of module "vitest" is a list: `)

		// Scalar settings keep the raw write's auto-detection.
		_, err = hostDaggerExec(ctx, t, workdir, "workspace", "config", "modules.vitest.settings.retries", "2")
		require.NoError(t, err)
		require.Equal(t, int64(2), readInstalledWorkspaceConfig(t, workdir).Modules["vitest"].Settings["retries"])
	})

	t.Run("multiple values for a scalar setting fail clearly", func(ctx context.Context, t *testctx.T) {
		workdir := newWorkspaceSettingsWorkdir(ctx, t, vitestConfig, workspaceSettingsVitestModule("modules/vitest", "vitest"))

		_, err := hostDaggerExec(ctx, t, workdir, "module", "settings", "vitest", "retries", "1", "2")
		require.Error(t, err)
		requireErrOut(t, err, `setting "retries" of module "vitest" is not a list and accepts a single value`)
	})
}

// TestWorkspaceSettingsEnumArgument covers settings for enum constructor
// arguments: they name members as a `dagger call` flag does, in any case.
func (WorkspaceSuite) TestWorkspaceSettingsEnumArgument(ctx context.Context, t *testctx.T) {
	fixture := workspaceSettingsModuleFixture{relDir: "greetings", name: "greetings", main: `package main

import "strings"

type Style string

const (
	Normal Style = "NORMAL"
	Loud   Style = "LOUD"
)

type Greetings struct {
	Style  Style
	Styles []Style
}

func New(
	style Style,
	// +optional
	styles []Style,
) *Greetings {
	return &Greetings{Style: style, Styles: styles}
}

func (m *Greetings) Hello(name string) string {
	if m.Style == Loud {
		return "HELLO, " + name + "!"
	}
	return "Hello, " + name
}

func (m *Greetings) Joined() string {
	parts := make([]string, len(m.Styles))
	for i, style := range m.Styles {
		parts[i] = string(style)
	}
	return strings.Join(parts, ",")
}
`}
	for _, tc := range []struct {
		name, settings, want string
		args, wantErr        []string
	}{
		{name: "member name", settings: `style = "LOUD"`, args: []string{"hello", "--name", "x"}, want: "HELLO, x!"},
		{name: "lowercase", settings: `style = "loud"`, args: []string{"hello", "--name", "x"}, want: "HELLO, x!"},
		{name: "lowercase list elements", settings: "style = \"NORMAL\"\nstyles = [\"loud\", \"Normal\"]", args: []string{"joined"}, want: "LOUD,NORMAL"},
		{name: "comma-separated list", settings: "style = \"NORMAL\"\nstyles = \"loud, normal\"", args: []string{"joined"}, want: "LOUD,NORMAL"},
		{name: "invalid member", settings: `style = "QUIET"`, args: []string{"hello", "--name", "x"}, wantErr: []string{"QUIET", "should be one of LOUD,NORMAL"}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			workdir := newWorkspaceSettingsWorkdir(ctx, t, "[modules.greetings]\nsource = \"greetings\"\nmain = true\n\n[modules.greetings.settings]\n"+tc.settings+"\n", fixture)
			out, err := hostDaggerOutput(ctx, t, workdir, append([]string{"call"}, tc.args...)...)
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			if tc.wantErr != nil {
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, strings.TrimSpace(string(out)))
		})
	}
}

// TestWorkspaceSettingsEnvAddress covers primitive settings written as
// env://NAME: each call reads NAME from the caller's environment, and an unset
// NAME leaves the argument to the module's default.
func (WorkspaceSuite) TestWorkspaceSettingsEnvAddress(ctx context.Context, t *testctx.T) {
	workdir := newWorkspaceSettingsWorkdir(ctx, t, `[modules.envmod]
source = "envmod"
main = true

[modules.envmod.settings]
region = "env://ENVMOD_REGION"
replicas = "env://ENVMOD_REPLICAS"
`, workspaceSettingsModuleFixture{relDir: "envmod", name: "envmod", main: `package main

type Envmod struct {
	Region   string
	Replicas int
}

func New(
	region string,
	// +default=1
	replicas int,
) *Envmod {
	return &Envmod{Region: region, Replicas: replicas}
}
`})
	// Cached calls are the ones that could miss a changed variable.
	modConfig := filepath.Join(workdir, "envmod", "dagger.json")
	config, err := os.ReadFile(modConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(modConfig, bytes.Replace(config, []byte(`,
  "disableDefaultFunctionCaching": true`), nil, 1), 0o644))

	call := func(t *testctx.T, env []string, args ...string) (string, error) {
		var stderr bytes.Buffer
		cmd := hostDaggerCommand(ctx, t, workdir, args...)
		cmd.Env = append(cmd.Env, env...)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("%s: %w", stderr.String(), err)
		}
		return strings.TrimSpace(string(out)), nil
	}

	t.Run("reads the caller's environment on every call", func(ctx context.Context, t *testctx.T) {
		out, err := call(t, []string{"ENVMOD_REGION=eu-west-1", "ENVMOD_REPLICAS=3"}, "call", "region")
		require.NoError(t, err)
		require.Equal(t, "eu-west-1", out)

		out, err = call(t, []string{"ENVMOD_REGION=eu-west-1", "ENVMOD_REPLICAS=3"}, "call", "replicas")
		require.NoError(t, err)
		require.Equal(t, "3", out)

		out, err = call(t, []string{"ENVMOD_REGION=us-east-1", "ENVMOD_REPLICAS=3"}, "call", "region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", out)
	})

	t.Run("an empty variable is an empty value", func(ctx context.Context, t *testctx.T) {
		out, err := call(t, []string{"ENVMOD_REGION="}, "call", "region")
		require.NoError(t, err)
		require.Equal(t, "", out)
	})

	t.Run("an unset variable leaves the module default", func(ctx context.Context, t *testctx.T) {
		out, err := call(t, []string{"ENVMOD_REGION=eu-west-1"}, "call", "replicas")
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	t.Run("an unset variable for a required argument is a missing argument", func(ctx context.Context, t *testctx.T) {
		_, err := call(t, nil, "call", "replicas")
		require.ErrorContains(t, err, `missing required argument: "region"`)
		require.ErrorContains(t, err, "env://ENVMOD_REGION")
	})

	t.Run("explicit args override the setting", func(ctx context.Context, t *testctx.T) {
		out, err := call(t, []string{"ENVMOD_REGION=eu-west-1"}, "call", "--region=ap-south-1", "region")
		require.NoError(t, err)
		require.Equal(t, "ap-south-1", out)
	})

	t.Run("an invalid value fails without quoting it", func(ctx context.Context, t *testctx.T) {
		_, err := call(t, []string{"ENVMOD_REGION=eu-west-1", "ENVMOD_REPLICAS=hunter2"}, "call", "replicas")
		require.ErrorContains(t, err, `setting "replicas": env://ENVMOD_REPLICAS is not a valid Int`)
		require.NotContains(t, err.Error(), "hunter2")
	})

	t.Run("values stay out of progress output", func(ctx context.Context, t *testctx.T) {
		cmd := hostDaggerCommand(ctx, t, workdir, "--progress=plain", "call", "replicas")
		cmd.Env = append(cmd.Env, "ENVMOD_REGION=hunter2-region")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.NotContains(t, string(out), "hunter2-region")
	})
}

// TestWorkspaceSettingsRemoteWorkspace covers settings discovery against a
// remote workspace selected with -W: local module sources must resolve from
// the cloned workspace tree instead of requiring a host path.
func (WorkspaceSuite) TestWorkspaceSettingsRemoteWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.greeter]
source = ".dagger/modules/greeter"

[modules.greeter.settings]
greeting = "hola"
`).
		WithNewFile(".dagger/modules/greeter/dagger.json", `{"name":"greeter","sdk":{"source":"dang"}}`).
		WithNewFile(".dagger/modules/greeter/main.dang", `
type Greeter {
  pub greeting: String!

  new(greeting: String! = "default") {
    self.greeting = greeting
    self
  }
}
`)
	remoteRef := workspaceSelectionRemoteRef(ctx, t, c, content)

	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerExec("-W", remoteRef, "module", "settings")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "greeter")
	require.Contains(t, out, "greeting")
	require.Contains(t, out, "hola")
}

type workspaceSettingsModuleFixture struct {
	relDir string
	name   string
	main   string
}

func newWorkspaceSettingsWorkdir(ctx context.Context, t *testctx.T, configTOML string, modules ...workspaceSettingsModuleFixture) string {
	t.Helper()

	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	for _, module := range modules {
		writeWorkspaceSettingsModule(t, workdir, module)
	}
	writeWorkspaceConfigFile(t, workdir, configTOML)
	return workdir
}

func writeWorkspaceSettingsModule(t *testctx.T, workdir string, module workspaceSettingsModuleFixture) {
	t.Helper()

	moduleDir := filepath.Join(workdir, module.relDir)
	require.NoError(t, os.MkdirAll(moduleDir, 0o755))

	sourceModule := testModule(t, "go", "defaults/superconstructor")
	goMod, err := os.ReadFile(filepath.Join(sourceModule, "go.mod"))
	require.NoError(t, err)
	goMod = []byte(strings.Replace(string(goMod), "module dagger/superconstructor", "module dagger/"+module.name, 1))

	goSum, err := os.ReadFile(filepath.Join(sourceModule, "go.sum"))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "go.mod"), goMod, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "go.sum"), goSum, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "dagger.json"), []byte(`{
  "name": "`+module.name+`",
  "engineVersion": "v0.20.1",
  "sdk": {
    "source": "go"
  },
  "disableDefaultFunctionCaching": true
}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "main.go"), []byte(module.main), 0o644))
}

func workspaceSettingsAWSModule(relDir, name string) workspaceSettingsModuleFixture {
	return workspaceSettingsModuleFixture{
		relDir: relDir,
		name:   name,
		main: `package main

type Aws struct {
	RegionValue    string
	FormatValue    string
	SecretKeyValue string
}

func New(
	// Region used by this module.
	region string,
	// Output format for commands.
	// +default="json"
	format string,
	// Secret key reference for credentials.
	// +optional
	secretKey string,
) *Aws {
	return &Aws{
		RegionValue:    region,
		FormatValue:    format,
		SecretKeyValue: secretKey,
	}
}

func (m *Aws) Region() string {
	return m.RegionValue
}

func (m *Aws) Format() string {
	return m.FormatValue
}
`,
	}
}

func workspaceSettingsGreeterModule(relDir, name string) workspaceSettingsModuleFixture {
	return workspaceSettingsModuleFixture{
		relDir: relDir,
		name:   name,
		main: `package main

type Greeter struct {
	GreetingValue string
}

func New(
	// Greeting used by this module.
	greeting string,
) *Greeter {
	return &Greeter{GreetingValue: greeting}
}

func (m *Greeter) Greeting() string {
	return m.GreetingValue
}
`,
	}
}

func workspaceSettingsVitestModule(relDir, name string) workspaceSettingsModuleFixture {
	return workspaceSettingsModuleFixture{
		relDir: relDir,
		name:   name,
		main: `package main

type Vitest struct {
	FailFast bool
	Retries  int
	Tags     []string
}

func New(
	// Whether failed tests should stop the run.
	failFast bool,
	// Retry count for failed tests.
	retries int,
	// Test tags to select.
	tags []string,
) *Vitest {
	return &Vitest{
		FailFast: failFast,
		Retries:  retries,
		Tags:     tags,
	}
}
`,
	}
}

func workspaceSettingsResourcesModule(relDir, name string) workspaceSettingsModuleFixture {
	return workspaceSettingsModuleFixture{
		relDir: relDir,
		name:   name,
		main: `package main

import "dagger/resources/internal/dagger/core"

type Resources struct{}

func New(
	// Human-readable resource name.
	name string,
	// Secret reference.
	// +optional
	secret *core.Secret,
	// Source directory.
	// +optional
	dir *core.Directory,
	// Resource labels.
	labels []string,
	// Workspace is injected by Dagger.
	workspace *core.Workspace,
	// Cache volume cannot be resolved from workspace settings.
	cache *core.CacheVolume,
) *Resources {
	return &Resources{}
}
`,
	}
}
