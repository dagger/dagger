package core

import (
	"context"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const functionSettingsPrefsManifest = `name = "prefs"
engineVersion = "latest"
source = "."

[runtime]
source = "dang"
`

const functionSettingsPrefsSource = `type Prefs {
  pub viaSelf: String! { prefs.go.test + " " + prefs.tokenState }

  pub build(platform: String! = "linux/amd64", src: Directory!): String! {
    platform + ":" + src.file("x").contents
  }

  pub tokenState(token: Secret): String! {
    let t = token
    if (t == null) { "null" } else { if (t.plaintext == "s3cr3t") { "ok" } else { "wrong" } }
  }

  pub go: Go! { Go() }
}

type Go {
  pub test(race: Boolean! = false): String! {
    if (race) { "race" } else { "norace" }
  }
}
`

const functionSettingsPrefsConfig = `[modules.prefs]
source = "prefs"
main = true

[modules.prefs.functions.build.settings]
platform = "linux/arm64"
src = "./app"

[modules.prefs.functions.tokenState.settings]
token = "env://PREFS_TOKEN"

[modules.prefs.objects.Go.functions.test.settings]
race = true

[env.ci.modules.prefs.functions.build.settings]
platform = "linux/riscv64"
`

// Workspace settings of function arguments, other than the constructor's,
// apply to the calls of the CLI and of raw queries, as constructor settings
// do.
func (WorkspaceSuite) TestWorkspaceFunctionSettings(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := goGitBase(t, c).
		WithNewFile("dagger.toml", functionSettingsPrefsConfig).
		WithNewFile("prefs/dagger-module.toml", functionSettingsPrefsManifest).
		WithNewFile("prefs/main.dang", functionSettingsPrefsSource).
		WithNewFile("app/x", "app").
		WithNewFile("other/x", "other").
		WithEnvVariable("PREFS_TOKEN", "s3cr3t")
	dagger := func(ctr *core.Container, args ...string) (string, error) {
		return ctr.WithExec(append([]string{"dagger"}, args...)).Stdout(ctx)
	}

	t.Run("dagger call applies function settings", func(ctx context.Context, t *testctx.T) {
		for args, want := range map[string]string{
			"build":       "linux/arm64:app",
			"go test":     "race",
			"token-state": "ok",
		} {
			out, err := dagger(base, append([]string{"call"}, strings.Fields(args)...)...)
			require.NoError(t, err, args)
			require.Equal(t, want, out, args)
		}
	})

	t.Run("self call applies function settings per client", func(ctx context.Context, t *testctx.T) {
		out, err := dagger(base, "call", "via-self")
		require.NoError(t, err)
		require.Equal(t, "race ok", out)
		// The secret resolves inside the inner call: only a key per client
		// keeps a new client from replaying the outer call's result.
		out, err = dagger(base.WithEnvVariable("PREFS_TOKEN", "changed"), "call", "via-self")
		require.NoError(t, err)
		require.Equal(t, "race wrong", out)
	})

	t.Run("help shows the configured default", func(ctx context.Context, t *testctx.T) {
		out, err := dagger(base, "call", "build", "--help")
		require.NoError(t, err)
		require.Regexp(t, `--platform string +\(default "linux/arm64"\)`, trimDaggerFunctionUsageText(out))
	})

	t.Run("explicit arguments win", func(ctx context.Context, t *testctx.T) {
		out, err := dagger(base, "call", "build", "--platform", "linux/s390x", "--src", "./other")
		require.NoError(t, err)
		require.Equal(t, "linux/s390x:other", out)
		out, err = dagger(base, "call", "go", "test", "--race=false")
		require.NoError(t, err)
		require.Equal(t, "norace", out)
	})

	t.Run("env overlay", func(ctx context.Context, t *testctx.T) {
		out, err := dagger(base, "--env=ci", "call", "build")
		require.NoError(t, err)
		require.Equal(t, "linux/riscv64:app", out)
	})

	t.Run("raw query applies function settings", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerQuery(`{ build tokenState go { test } }`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"build":"linux/arm64:app","tokenState":"ok","go":{"test":"race"}}`, out)
	})

	t.Run("dagger settings edits function settings", func(ctx context.Context, t *testctx.T) {
		ctr := base.With(daggerExec("settings", "prefs", "build.platform", "1.20"))
		out, err := dagger(ctr, "settings", "prefs", "build.platform")
		require.NoError(t, err)
		require.Equal(t, "1.20", strings.TrimSpace(out))
		out, err = dagger(ctr, "settings", "prefs", "go.test.race")
		require.NoError(t, err)
		require.Equal(t, "true", strings.TrimSpace(out))
		out, err = dagger(ctr, "call", "build")
		require.NoError(t, err)
		require.Equal(t, "1.20:app", out)

		out, err = dagger(ctr, "settings", "prefs")
		require.NoError(t, err)
		require.Regexp(t, `(?m)^prefs\s+build\s+platform\s+1\.20\b`, out)
		require.Regexp(t, `(?m)^prefs\s+Go\s+test\s+race\s+true\b`, out)

		ctr = ctr.With(daggerExec("settings", "--unset", "prefs", "build.platform"))
		out, err = dagger(ctr, "call", "build")
		require.NoError(t, err)
		require.Equal(t, "linux/amd64:app", out)
		out, err = dagger(ctr, "settings")
		require.NoError(t, err)
		require.NotRegexp(t, `(?m)^prefs\s+build\s+platform\b`, out, "the listing of all modules hides function arguments without a setting")
		require.Regexp(t, `(?m)^prefs\s+Go\s+test\s+race\s+true\b`, out)
		require.Contains(t, out, "Run `dagger module settings prefs` to see all the settings for the module")
		out, err = dagger(ctr, "settings", "prefs")
		require.NoError(t, err)
		require.Regexp(t, `(?m)^prefs\s+build\s+platform\b`, out, "a module's listing shows every function argument, set or not")

		_, err = dagger(ctr, "settings", "prefs", "build.missing", "x")
		requireErrOut(t, err, `module "prefs" has no setting "build.missing"`)
	})

	t.Run("doctor reports unknown function settings", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			WithNewFile("dagger.toml", functionSettingsPrefsConfig+"\n[modules.prefs.functions.biuld.settings]\nplatform = \"x\"\n").
			WithExec([]string{"dagger", "--progress=plain", "doctor"}, core.ContainerWithExecOpts{Expect: core.ReturnTypeFailure}).
			Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `unknown setting "biuld.platform"`)
	})
}
