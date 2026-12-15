package core

// These tests cover legacy `dagger.json` project shapes that are treated as
// compat workspaces. They verify inference, warnings, migration boundaries, and
// errors for direct loading.
//
// See also:
// - workspace_migration_test.go: planning and applying workspace migrations.
// - module_config_compat_test.go: legacy module config shapes, not workspace inference.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// WorkspaceCompatSuite owns legacy dagger.json behavior and other legacy
// config inputs, like .env, that only exist for compat workspaces: detection,
// warnings, migration, and direct-load errors. This suite should answer "does
// this legacy project become a workspace, and what compat rules apply?"
// rather than generic module-loading arbitration.
//
// Native runtime loading and main arbitration belong in
// module_loading_test.go. Compat runtime equivalence tests belong here only as
// seam coverage between compat inference and native workspace behavior.
type WorkspaceCompatSuite struct{}

func TestWorkspaceCompat(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(WorkspaceCompatSuite{})
}

// The compat→workspace assertions below run `dagger workspace migrate
// --auto-apply`, read the .dagger/migration-report.md and dagger.toml it
// writes, then exercise the migrated workspace.

func compatDaggerExec(args ...string) core.WithContainerFunc {
	return func(c *core.Container) *core.Container {
		return c.WithExec(append([]string{"dagger"}, args...))
	}
}

func compatDaggerExecFail(args ...string) core.WithContainerFunc {
	return func(c *core.Container) *core.Container {
		return c.WithExec(append([]string{"dagger"}, args...), core.ContainerWithExecOpts{
			Expect: core.ReturnTypeFailure,
		})
	}
}

func compatDaggerCall(args ...string) core.WithContainerFunc {
	return func(c *core.Container) *core.Container {
		return c.WithExec(append([]string{"dagger", "--progress=report", "call"}, args...), core.ContainerWithExecOpts{
			UseEntrypoint: true,
		})
	}
}

func legacyDangModule(dir, name, typeName, message string) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		return ctr.
			WithNewFile(dir+"/dagger.json", `{"name":"`+name+`","sdk":{"source":"dang"}}`).
			WithNewFile(dir+"/main.dang", `
type `+typeName+` {
  pub message: String! {
    "`+message+`"
  }
}
`)
	}
}

func legacyCompatDangSource(t testing.TB, c *dagger.Client, message string) *core.Container {
	t.Helper()

	return legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "sdk": {"source": "dang"},
  "source": "ci"
}`, func(ctr *core.Container) *core.Container {
		return ctr.WithNewFile("ci/main.dang", `
type Myapp {
  pub greet: String! {
    "`+message+`"
  }
}
`)
	})
}

func legacySDKOnlyDangSource(t testing.TB, c *dagger.Client, message string) *core.Container {
	t.Helper()

	return legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "sdk": {"source": "dang"}
}`, func(ctr *core.Container) *core.Container {
		return ctr.WithNewFile("main.dang", `
type Myapp {
  pub greet: String! {
    "`+message+`"
  }
}
`)
	})
}

func legacySDKOnlyGoSource(t testing.TB, c *dagger.Client, message string) *core.Container {
	t.Helper()

	return legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "sdk": {"source": "go"}
}`, func(ctr *core.Container) *core.Container {
		return ctr.WithNewFile("main.go", `package main

type Myapp struct{}

func (m *Myapp) Greet() string {
	return "`+message+`"
}
`)
	})
}

func legacyCompatRemoteRef(ctx context.Context, t *testctx.T, c *dagger.Client, content *core.Directory) string {
	t.Helper()

	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", makeGitDir(c, content, "main"), "", nil)
	gitSrv, err := gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })

	shortHost, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)

	getentOut, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", shortHost}).
		Stdout(ctx)
	require.NoError(t, err, "could not resolve git service hostname %q", shortHost)

	fields := strings.Fields(getentOut)
	require.NotEmpty(t, fields, "unexpected getent output: %q", getentOut)
	return "http://" + fields[0] + "/repo.git@main"
}

func legacyBlueprintTestEnv(t *testctx.T, c *dagger.Client) *core.Container {
	return core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithExec([]string{"git", "init"}).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithDirectory(".", core.NewQuery(c).Host().Directory("./testdata/test-blueprint")).
		WithDirectory("app", core.NewQuery(c).Directory())
}

func (WorkspaceCompatSuite) TestLegacyBlueprintConfig(ctx context.Context, t *testctx.T) {
	t.Run("local legacy blueprint config still works", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		modGen := legacyBlueprintTestEnv(t, c).
			WithWorkdir("app").
			WithNewFile("dagger.json", `{"name":"app","blueprint":{"name":"hello","source":"../hello"}}`)

		out, err := modGen.
			With(daggerExec("call", "message")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "hello from blueprint")

		blueprintConfig, err := modGen.
			With(daggerExec("call", "blueprint-config")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, blueprintConfig, "this is the blueprint configuration")

		modGen = modGen.WithNewFile("app-config.txt", "this is the app configuration")
		appConfig, err := modGen.
			With(daggerExec("call", "app-config")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, appConfig, "this is the app configuration")
	})

	t.Run("legacy blueprint config covers dependency-bearing and multi-sdk cases", func(ctx context.Context, t *testctx.T) {
		type testCase struct {
			name          string
			blueprintPath string
		}

		for _, tc := range []testCase{
			{
				name:          "use a blueprint which has a dependency",
				blueprintPath: "../myblueprint-with-dep",
			},
			{
				name:          "init with typescript blueprint",
				blueprintPath: "../myblueprint-ts",
			},
			{
				name:          "init with python blueprint",
				blueprintPath: "../myblueprint-py",
			},
		} {
			t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				modGen := legacyBlueprintTestEnv(t, c).
					WithWorkdir("app").
					WithNewFile("dagger.json", `{"name":"app","blueprint":{"name":"blueprint","source":"`+tc.blueprintPath+`"}}`)

				out, err := modGen.
					With(daggerExec("call", "hello")).
					Stdout(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "hello from blueprint")
			})
		}
	})
}

func (WorkspaceCompatSuite) TestLegacyToolchainCompat(ctx context.Context, t *testctx.T) {
	t.Run("customization default changes invalidate omitted arg cache", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		selected := func(out string) string {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) == 0 {
				return ""
			}
			return strings.TrimSpace(lines[len(lines)-1])
		}
		daggerJSON := func(defaultValue string) string {
			return fmt.Sprintf(`{
  "name": "default-cache-repro",
  "engineVersion": "v0.20.6",
  "toolchains": [
    {
      "name": "probe",
      "source": "tool",
      "customizations": [
        {
          "argument": "value",
          "default": %q
        }
      ]
    }
  ]
}`, defaultValue)
		}

		base := goGitBase(t, c).
			With(withModuleFixture(t, c, "/work/tool", "go/workspace-compat-probe"))

		alpha := base.
			WithWorkdir("/work").
			WithNewFile("dagger.json", daggerJSON("alpha"))

		out, err := alpha.
			With(daggerExecRaw("--silent", "call", "probe", "selected")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "alpha", selected(out))

		beta := alpha.WithNewFile("dagger.json", daggerJSON("beta"))

		out, err = beta.
			With(daggerExecRaw("--silent", "call", "probe", "selected")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "beta", selected(out))

		out, err = beta.
			With(daggerExecRaw("--silent", "call", "probe", "--value", "beta", "selected")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "beta", selected(out))
	})
}

// TestCompatMainWithLocalDepsGenerate is a regression test for
// https://github.com/dagger/dagger/issues/13742: `dagger generate` in a legacy
// dagger.json project whose root module is the workspace main and has
// local dependencies must not fail while loading that module.
func (WorkspaceCompatSuite) TestCompatMainWithLocalDepsGenerate(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Mirrors the shape of github.com/kpenfound/greetings-api: a legacy Go
	// module rooted at the repo with its source and local dependencies nested
	// under .dagger/.
	base := legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "engineVersion": "v0.20.6",
  "sdk": {"source": "go"},
  "source": ".dagger",
  "dependencies": [{"name": "dep", "source": ".dagger/dep"}]
}`, func(ctr *core.Container) *core.Container {
		return ctr.
			WithNewFile(".dagger/main.go", `package main

import "context"

type Myapp struct{}

func (m *Myapp) Greet(ctx context.Context) (string, error) {
	return dag.Dep().Message(ctx)
}
`).
			WithNewFile(".dagger/dep/dagger.json", `{"name":"dep","engineVersion":"v0.18.7","sdk":{"source":"go"}}`).
			WithNewFile(".dagger/dep/main.go", `package main

type Dep struct{}

func (d *Dep) Message() string {
	return "hello from dep"
}
`)
	})

	t.Run("call works", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(compatDaggerCall("greet")).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "hello from dep")
	})

	t.Run("generate list works", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(compatDaggerExec("generate", "-l")).CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("generate works", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(compatDaggerExec("generate", "--no-apply")).CombinedOutput(ctx)
		require.NoError(t, err, out)
	})
}

// TestCompatDetection should lock down which legacy dagger.json files become a
// compat workspace and which do not.
func (WorkspaceCompatSuite) TestCompatDetection(ctx context.Context, t *testctx.T) {
	t.Run("blueprint config creates a compat workspace", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyWorkspaceBase(t, c, `{
  "name": "app",
  "blueprint": {
    "name": "blueprint",
    "source": "./blueprint"
  }
}`, legacyDangModule("blueprint", "blueprint", "Blueprint", "hello from blueprint"))

		out, err := ctr.With(compatDaggerCall("message")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from blueprint", strings.TrimSpace(out))
	})

	t.Run("toolchains config creates a compat workspace", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyWorkspaceBase(t, c, `{
  "name": "app",
  "toolchains": [
    {
      "name": "toolchain",
      "source": "./toolchain"
    }
  ]
}`, legacyDangModule("toolchain", "toolchain", "Toolchain", "hello from toolchain"))

		out, err := ctr.With(compatDaggerCall("toolchain", "message")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from toolchain", strings.TrimSpace(out))
	})

	t.Run("non-dot source creates a compat workspace", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyCompatDangSource(t, c, "hello from compat source")

		out, err := ctr.With(compatDaggerCall("greet")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from compat source", strings.TrimSpace(out))
	})

	t.Run("sdk-only root source creates a compat workspace", func(ctx context.Context, t *testctx.T) {
		// A root dagger.json with only name+sdk is still compat workspace
		// state when no native workspace config exists. Ambient commands from
		// the project root should infer and warn about that compat workspace.
		// The module can still be loaded explicitly with -m ., but the command
		// still reports that workspace state came from legacy dagger.json.
		c := connect(ctx, t)
		ctr := legacySDKOnlyDangSource(t, c, "hello from root source")

		out, err := ctr.With(compatDaggerCall("greet")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "hello from root source")
		require.Contains(t, out, "inferring from dagger.json")

		out, err = ctr.With(compatDaggerExec("call", "-m", ".", "greet")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "hello from root source")
		require.Contains(t, out, "inferring from dagger.json")
	})

	t.Run("sdk-only child config is found from cwd", func(ctx context.Context, t *testctx.T) {
		// Workspace detection starts at the current working directory. When a
		// nested command runs under an SDK-only dagger.json and no native
		// workspace config shadows it, the nearest parent dagger.json should be
		// loaded as the ambient compat workspace and named in the warning.
		c := connect(ctx, t)
		ctr := workspaceBase(t, c).
			WithNewFile("modules/plain/dagger.json", `{
  "name": "plain",
  "sdk": {"source": "dang"}
}`).
			WithNewFile("modules/plain/main.dang", `
type Plain {
  pub greet: String! {
    "hello from child module"
  }
}
`).
			WithExec([]string{"mkdir", "-p", "modules/plain/nested"}).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "initial"}).
			WithWorkdir("/work/modules/plain/nested")

		out, err := ctr.With(compatDaggerCall("greet")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "hello from child module")
		require.Contains(t, out, "No workspace config found, inferring from ../dagger.json.")
	})

	t.Run("native workspace config suppresses compat inference", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := workspaceBase(t, c).
			WithNewFile("dagger.json", `{
  "name": "legacy",
  "sdk": {"source": "dang"},
  "source": "legacy-src"
}`).
			WithNewFile("legacy-src/main.dang", `
type Legacy {
  pub greet: String! {
    "hello from legacy module"
  }
}
`).
			WithNewFile("dagger.toml", `[modules.native]
source = ".dagger/modules/native"
`).
			WithNewFile(".dagger/modules/native/dagger.json", `{"name":"native","sdk":{"source":"dang"}}`).
			WithNewFile(".dagger/modules/native/main.dang", `
type Native {
  pub greet: String! {
    "hello from native workspace"
  }
}
`)

		out, err := ctr.With(compatDaggerCall("native", "greet")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "hello from native workspace")
		require.NotContains(t, out, "inferring from dagger.json")
	})

	t.Run("native workspace config suppresses sdk-only child config", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := workspaceBase(t, c).
			WithNewFile("dagger.toml", `[modules.native]
source = ".dagger/modules/native"
main = true
`).
			WithNewFile(".dagger/modules/native/dagger.json", `{"name":"native","sdk":{"source":"dang"}}`).
			WithNewFile(".dagger/modules/native/main.dang", `
type Native {
  pub identify: String! {
    "native workspace"
  }
}
`).
			WithNewFile("modules/plain/dagger.json", `{
  "name": "plain",
  "sdk": {"source": "dang"}
}`).
			WithNewFile("modules/plain/main.dang", `
type Plain {
  pub identify: String! {
    "cwd dagger.json"
  }
}
`).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "initial"}).
			WithWorkdir("/work/modules/plain")

		out, err := ctr.With(compatDaggerCall("identify")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "native workspace")
		require.NotContains(t, out, "cwd dagger.json")
		require.NotContains(t, out, "inferring from dagger.json")
	})
}

// TestCompatWarning should pin down the user-facing warning emitted when the
// engine infers workspace behavior from a legacy dagger.json.
func (WorkspaceCompatSuite) TestCompatWarning(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)

	blueprintDir := filepath.Join(workdir, "blueprint")
	require.NoError(t, os.MkdirAll(blueprintDir, 0o755))
	copyTestdataFixture(ctx, t, blueprintDir, "modules", "go", "workspace-compat-blueprint")

	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.json"), []byte(`{
  "name": "app",
  "blueprint": {
    "name": "hello",
    "source": "./blueprint"
  }
}`), 0o644))

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "call", "greet")
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "No workspace config found, inferring from dagger.json.\nRun 'dagger workspace migrate' when ready.")
	require.Contains(t, string(out), "hello from blueprint")
}

func (WorkspaceCompatSuite) TestCompatRequiresWorkspaceRoot(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.json"), []byte(`{
  "name": "app",
  "blueprint": {
    "name": "hello",
    "source": "./blueprint"
  }
}`), 0o644))

	// With no detected workspace root this cannot become an ambient compat
	// workspace. Load it explicitly to verify legacy workspace fields are still
	// rejected as generic module fields.
	_, err := hostDaggerExec(ctx, t, workdir, "api", "functions", "-m", ".")
	requireErrOut(t, err, "This module's dagger.json uses toolchains or blueprints, which have moved to workspaces.")
}

// TestWorkspaceCompatMutationGuards should cover commands that would create or
// mutate native workspace config while a legacy compat config still owns the
// workspace state.
func (WorkspaceCompatSuite) TestWorkspaceCompatMutationGuards(ctx context.Context, t *testctx.T) {
	t.Run("install rejects sdk-only legacy config", func(ctx context.Context, t *testctx.T) {
		// An SDK-only dagger.json is still legacy compat state. It may be run
		// and migrated, but workspace mutations must not silently create
		// dagger.toml beside it because that would bypass migration and
		// let native config drift from the legacy project state.
		workdir := t.TempDir()
		depDir := filepath.Join(workdir, "dep")

		require.NoError(t, os.MkdirAll(depDir, 0o755))
		initGitRepo(ctx, t, workdir)

		copyTestdataFixture(ctx, t, depDir, "modules", "go", "minimal-dep")
		copyTestdataFixture(ctx, t, workdir, "modules", "go", "minimal-app")

		_, err := hostDaggerExecRaw(ctx, t, workdir, "module", "install", "./dep")
		require.Error(t, err)
		requireErrOut(t, err, "workspace is using legacy dagger.json config; run dagger workspace migrate first")

		_, err = os.Stat(filepath.Join(workdir, "dagger.toml"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// TestLegacyWorkspaceDirectLoadErrors covers the hard failures when legacy
// workspace concepts are used through generic module loading.
func (WorkspaceCompatSuite) TestLegacyWorkspaceDirectLoadErrors(ctx context.Context, t *testctx.T) {
	t.Run("direct load tells the user to use -W", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)

		require.NoError(t, os.MkdirAll(filepath.Join(workdir, "toolchains", "go"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.json"), []byte(`{
  "name": "app",
  "toolchains": [
    {
      "name": "go",
      "source": "./toolchains/go"
    }
  ]
}`), 0o644))

		// The assertion matches the raw error text, which the plain frontend
		// prints as-is; `api functions` renders no pipeline and takes no
		// --silent, so select the plain frontend through DAGGER_SILENT.
		cmd := hostDaggerCommand(ctx, t, workdir, "api", "functions", "-m", ".")
		cmd.Env = append(cmd.Env, "DAGGER_SILENT=true")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		err = fmt.Errorf("%s: %w", string(out), err)
		requireErrOut(t, err, "This module's dagger.json uses toolchains or blueprints, which have moved to workspaces.\n\nTry: dagger -W .\n\nTo learn more: https://docs.dagger.io/reference/upgrade-to-workspaces")
	})

	t.Run("local workspace module source tells the user to migrate that project", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := workspaceBase(t, c).
			WithNewFile("dagger.toml", `[modules.legacy]
source = "legacy"
`).
			WithNewFile("legacy/dagger.json", `{
  "name": "legacy",
  "blueprint": {
    "name": "blueprint",
    "source": "./blueprint"
  }
}`).
			With(legacyDangModule("legacy/blueprint", "blueprint", "Blueprint", "hello from nested blueprint"))

		out, err := ctr.With(compatDaggerExecFail("call", "legacy", "message")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "points at a legacy workspace, not a plain module")
		require.Contains(t, out, `uses legacy workspace fields "blueprint"`)
		require.Contains(t, out, "run `dagger workspace migrate` in")
		require.Contains(t, out, ".dagger/modules")
	})

	t.Run("remote workspace module source requires a migrated upstream", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		remoteRef := legacyCompatRemoteRef(ctx, t, c, core.NewQuery(c).Directory().
			WithNewFile("dagger.json", `{
  "name": "legacy",
  "blueprint": {
    "name": "blueprint",
    "source": "./blueprint"
  }
}`).
			WithNewFile("blueprint/dagger.json", `{"name":"blueprint","sdk":{"source":"dang"}}`).
			WithNewFile("blueprint/main.dang", `
type Blueprint {
  pub message: String! {
    "hello from remote blueprint"
  }
}
`))

		ctr := workspaceBase(t, c).
			WithNewFile("dagger.toml", `[modules.legacy]
source = "`+remoteRef+`"
`)

		out, err := ctr.With(compatDaggerExecFail("call", "legacy", "message")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "points at a legacy workspace, not a plain module")
		require.Contains(t, out, `uses legacy workspace fields "blueprint"`)
		require.Contains(t, out, "use a migrated ref that points at one of its real modules")
		require.Contains(t, out, "migrate it first")
	})

	t.Run("explicit -W loads a compat workspace successfully", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyCompatDangSource(t, c, "hello from explicit workspace")

		out, err := ctr.WithExec([]string{"dagger", "--progress=report", "-W", ".", "call", "greet"}, core.ContainerWithExecOpts{
			UseEntrypoint: true,
		}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from explicit workspace", strings.TrimSpace(out))
	})
}

func (WorkspaceCompatSuite) TestGenericAsModuleIgnoresLegacyWorkspaceFields(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	src := core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{
  "name": "app",
  "toolchains": [
    {
      "name": "go",
      "source": "./toolchains/go"
    }
  ]
}`).
		AsModuleSource()

	_, err := src.AsModule().Sync(ctx)
	require.NoError(t, err)
}

// TestCompatMigration should cover the explicit handoff from compat runtime to
// workspace migration.
func (WorkspaceCompatSuite) TestCompatMigration(ctx context.Context, t *testctx.T) {
	t.Run("migrate converts a compat workspace into workspace config plus modules", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyCompatDangSource(t, c, "hello from migrated compat").
			With(compatDaggerExec("workspace", "migrate", "--auto-apply"))

		stdout, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		require.NotContains(t, stdout, "inferring from dagger.json")

		stderr, err := ctr.Stderr(ctx)
		require.NoError(t, err)
		require.NotContains(t, stderr, "inferring from dagger.json")

		_, err = ctr.WithExec([]string{"test", "-f", "dagger.json"}).Sync(ctx)
		require.Error(t, err, "root dagger.json should be removed after migration")

		configOut, err := ctr.WithExec([]string{"cat", "dagger.toml"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, configOut, strings.Join([]string{
			"[modules.myapp]",
			`source = "."`,
		}, "\n"))
		require.Contains(t, configOut, `main = true`)

		moduleOut, err := ctr.WithExec([]string{"cat", "dagger-module.toml"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, moduleOut, `name = "myapp"`)
		require.Contains(t, moduleOut, `source = "ci"`,
			"the source path is preserved as-is: the config replaces dagger.json at the same location")

		out, err := ctr.With(compatDaggerCall("greet")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from migrated compat", strings.TrimSpace(out))
	})

	t.Run("migrate converts sdk-only root-source modules in place with a minimal workspace config", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacySDKOnlyGoSource(t, c, "hello from sdk-only root").
			With(compatDaggerExec("workspace", "migrate", "--auto-apply"))

		// `dagger workspace migrate` runs migration through a changeset and records its
		// follow-up warnings in .dagger/migration-report.md rather than on
		// stdout, so assert on the on-disk report below instead of the output.
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err, out)

		_, err = ctr.WithExec([]string{"test", "!", "-e", "dagger.json"}).Sync(ctx)
		require.NoError(t, err, "sdk-only dagger.json should be converted in place")

		_, err = ctr.WithExec([]string{"test", "-f", "dagger-module.toml"}).Sync(ctx)
		require.NoError(t, err, "module config should be converted in place at the root")

		_, err = ctr.WithExec([]string{"test", "-f", "dagger.toml"}).Sync(ctx)
		require.NoError(t, err, "minimal workspace config should be created")

		configOut, err := ctr.WithExec([]string{"cat", "dagger.toml"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, configOut, `[modules.dagger-go-sdk]`)
		require.Contains(t, configOut, `source = "github.com/dagger/go-sdk"`)
		require.NotContains(t, configOut, `[modules.myapp]`,
			"a repo that is just a dagger module is not installed into the workspace")

		reportOut, err := ctr.WithExec([]string{"cat", ".dagger/migration-report.md"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, reportOut, "## Root module requires explicit loading")
		require.Contains(t, reportOut, "**This works**: `dagger -m . call --help`")
		require.Contains(t, reportOut, "**This no longer works**: `dagger call --help`")
	})

	t.Run("migrate writes a migration report for unsupported gaps", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "toolchains": [
    {
      "name": "toolchain",
      "source": "./toolchain",
      "customizations": [
        {
          "argument": "src",
          "defaultPath": "./custom-config.txt",
          "ignore": ["node_modules"]
        },
        {
          "function": ["build"],
          "argument": "tag",
          "default": "dev"
        }
      ]
    }
  ]
}`, legacyDangModule("toolchain", "toolchain", "Toolchain", "hello from toolchain")).
			With(compatDaggerExec("workspace", "migrate", "--auto-apply"))

		// Migration writes the review summary and per-gap sections to
		// .dagger/migration-report.md.
		output, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err, output)

		report, err := ctr.WithExec([]string{"cat", ".dagger/migration-report.md"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, report, "# Migration Report")
		require.Contains(t, report, "`toolchain` needs a manual check")
		require.Contains(t, report, `constructor arg "src" has 'ignore' and 'defaultPath', which workspace settings do not support`)
		require.Contains(t, report, `function setting "build.tag": function "build" not found`)
	})
}

// TestCompatMigrationToolchainSkipFields covers the legacy → workspace-config
// migration of the per-toolchain ignore lists (ignoreChecks, ignoreGenerators,
// ignoreServices), which translate into [modules.<name>] check.skip /
// generate.skip / up.skip in the workspace config.
func (WorkspaceCompatSuite) TestCompatMigrationToolchainSkipFields(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.
		WithWorkdir("app").
		WithNewFile("dagger.json", `{
  "name": "app",
  "engineVersion": "v0.20.5",
  "toolchains": [
    {
      "name": "hello-with-generators",
      "source": "../hello-with-generators",
      "ignoreGenerators": [
        "generate-other-files",
        "other-generators:*"
      ]
    }
  ]
}`).
		With(compatDaggerExec("workspace", "migrate", "--auto-apply")).
		WithWorkdir("/work").
		With(compatDaggerExec("generate", "dagger-go-sdk:generate", "-y")).
		WithWorkdir("/work/modules/app")

	// The selected config sits in a subdirectory of the repo, so its
	// toolchains hoist into a dagger.toml at the repo root (never a nested
	// one), with local sources rebased.
	_, err = ctr.WithExec([]string{"test", "!", "-e", "dagger.toml"}).Sync(ctx)
	require.NoError(t, err, "no nested workspace config in the app directory")
	configOut, err := ctr.WithExec([]string{"cat", "/work/dagger.toml"}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, configOut, "[modules.hello-with-generators]")
	require.Contains(t, configOut, `source = "./modules/hello-with-generators"`,
		"the toolchain's local source is rebased to the repo root")
	require.Contains(t, configOut, `generate.skip = ["generate-other-files", "other-generators:*"]`)

	listOut, err := ctr.With(compatDaggerExec("generate", "-l", "-f=link")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, listOut, "generateFiles")
	require.NotContains(t, listOut, "generateOtherFiles")
	require.NotContains(t, listOut, "otherGenerators.genThings")

	runCtr := ctr.With(compatDaggerExec("generate", "hello-with-generators:generate-*", "-y", "--progress=plain"))
	runOut, err := runCtr.CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, runOut, "HelloWithGenerators.generateFiles")

	// Generated changes still apply relative to where the command runs; only
	// the workspace config location moved to the repo root.
	exists, err := runCtr.Exists(ctx, "foo")
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = runCtr.Exists(ctx, "bar")
	require.NoError(t, err)
	require.False(t, exists)
}

// TestCompatMigrationPortMappings covers the legacy → workspace-config
// migration of toolchains[].portMappings, which translates into top-level
// [ports.<host>] entries with backendService/backendPort.
func (WorkspaceCompatSuite) TestCompatMigrationPortMappings(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := upTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.
		WithWorkdir("app").
		WithNewFile("dagger.json", `{
  "name": "app",
  "engineVersion": "v0.20.5",
  "toolchains": [
    {
      "name": "hello-with-services",
      "source": "../hello-with-services",
      "portMappings": {
        "web": ["3000:80"]
      },
      "ignoreServices": [
        "redis",
        "infra:database"
      ]
    }
  ]
}`).
		With(compatDaggerExec("workspace", "migrate", "--auto-apply")).
		WithWorkdir("/work").
		With(compatDaggerExec("generate", "dagger-go-sdk:generate", "-y")).
		WithWorkdir("/work/modules/app")

	// The subdirectory config's toolchains (and their port mappings) hoist
	// into a dagger.toml at the repo root — nested workspace configs are
	// never created.
	_, err = ctr.WithExec([]string{"test", "!", "-e", "dagger.toml"}).Sync(ctx)
	require.NoError(t, err, "no nested workspace config in the app directory")
	configOut, err := ctr.WithExec([]string{"cat", "/work/dagger.toml"}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, configOut, "[modules.hello-with-services]")
	require.Contains(t, configOut, `source = "./modules/hello-with-services"`,
		"the toolchain's local source is rebased to the repo root")
	require.Contains(t, configOut, `up.skip = ["redis", "infra:database"]`)
	require.Contains(t, configOut, "[ports.3000]")
	require.Contains(t, configOut, `backendService = "hello-with-services:web"`)
	require.Contains(t, configOut, "backendPort = 80")

	out, err := ctr.
		With(daggerUpVerify("", "http://localhost:3000", "nginx",
			"OK: port mapping works", 120)).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "OK: port mapping works")
}

// TestCompatUpSkipsAndPortMappingsBeforeMigration covers compat behavior before
// migration writes dagger.toml. Legacy ignoreServices and portMappings
// should be read through the same workspace config projection that migration
// writes.
func (WorkspaceCompatSuite) TestCompatUpSkipsAndPortMappingsBeforeMigration(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := upTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.
		WithWorkdir("app").
		WithNewFile("dagger.json", `{
  "name": "app",
  "engineVersion": "v0.20.5",
  "toolchains": [
    {
      "name": "hello-with-services",
      "source": "../hello-with-services",
      "portMappings": {
        "web": ["3000:80"]
      },
      "ignoreServices": [
        "redis",
        "infra:database"
      ]
    }
  ]
}`)

	listOut, err := ctr.With(compatDaggerExec("start", "-l", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#HelloWithServices.web", strings.TrimSpace(listOut))

	out, err := ctr.
		With(daggerUpVerify("", "http://localhost:3000", "nginx",
			"OK: compat port mapping works", 120)).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "OK: compat port mapping works")
}

// TestCompatAndMigratedWorkspaceMatch proves the compat contract: compat mode
// and migrated workspace mode expose the same runtime behavior for the same
// legacy project.
func (WorkspaceCompatSuite) TestCompatAndMigratedWorkspaceMatch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "sdk": {"source": "dang"},
  "source": "ci",
  "toolchains": [
    {
      "name": "helper",
      "source": "./helper"
    }
  ]
}`, func(ctr *core.Container) *core.Container {
		return ctr.
			WithNewFile("ci/main.dang", `
type Myapp {
  pub greet: String! {
    "hello from main"
  }
}
`).
			WithNewFile("helper/dagger.json", `{"name":"helper","sdk":{"source":"dang"}}`).
			WithNewFile("helper/main.dang", `
type Helper {
  pub message: String! {
    "hello from helper"
  }
}
`)
	})

	compatMain, err := base.With(compatDaggerCall("greet")).Stdout(ctx)
	require.NoError(t, err)
	compatHelper, err := base.With(compatDaggerCall("helper", "message")).Stdout(ctx)
	require.NoError(t, err)

	migrated := base.With(compatDaggerExec("workspace", "migrate", "--auto-apply"))
	migratedMain, err := migrated.With(compatDaggerCall("greet")).Stdout(ctx)
	require.NoError(t, err)
	migratedHelper, err := migrated.With(compatDaggerCall("helper", "message")).Stdout(ctx)
	require.NoError(t, err)

	require.Equal(t, strings.TrimSpace(compatMain), strings.TrimSpace(migratedMain))
	require.Equal(t, strings.TrimSpace(compatHelper), strings.TrimSpace(migratedHelper))
}

// TestCompatDotEnvMigration checks that migration moves the defaults of the
// root .env to dagger.toml, so calls return what they returned before.
func (WorkspaceCompatSuite) TestCompatDotEnvMigration(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := func(dotEnv string) *core.Container {
		return legacyWorkspaceBase(t, c, `{
  "name": "myapp",
  "blueprint": {"name": "greeter", "source": "./greeter"},
  "toolchains": [{"name": "helper", "source": "./helper"}]
}`, func(ctr *core.Container) *core.Container {
			return ctr.
				WithNewFile(".env", dotEnv).
				WithNewFile("greeter/dagger.json", `{"name":"greeter","sdk":{"source":"dang"}}`).
				WithNewFile("greeter/main.dang", `
type Greeter {
  let greeting: String! = "hello"

  new(greeting: String! = "hello") {
    self.greeting = greeting
    self
  }

  pub greet(name: String! = "world"): String! {
    greeting + ", " + name
  }
}
`).
				WithNewFile("helper/dagger.json", `{"name":"helper","sdk":{"source":"dang"}}`).
				WithNewFile("helper/main.dang", `
type Helper {
  pub shout(word: String! = "hey"): String! {
    word + "!"
  }
}
`)
		})
	}
	calls := func(ctr *core.Container) []string {
		greet, err := ctr.With(compatDaggerCall("greet")).Stdout(ctx)
		require.NoError(t, err)
		shout, err := ctr.With(compatDaggerCall("helper", "shout")).Stdout(ctx)
		require.NoError(t, err)
		return []string{strings.TrimSpace(greet), strings.TrimSpace(shout)}
	}
	defaults := "GREETING=bonjour\nGREET_NAME=monde\nHELPER_SHOUT_WORD=hey-you\n"

	t.Run("every variable migrates", func(ctx context.Context, t *testctx.T) {
		legacy := base(defaults)
		require.Equal(t, []string{"bonjour, monde", "hey-you!"}, calls(legacy))

		migrated := legacy.With(compatDaggerExec("workspace", "migrate", "--auto-apply"))
		stderr, err := migrated.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, stderr, "moved values from .env, which is usually untracked, to dagger.toml, which is committed")
		config, err := migrated.File("dagger.toml").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, config, "[modules.greeter.settings]\ngreeting = \"bonjour\"")
		require.Contains(t, config, `[[modules.greeter.schema-overlay]]
object = "Greeter"
function = "greet"
argument = "name"
default-value = "monde"`)
		require.Contains(t, config, `[[modules.helper.schema-overlay]]
object = "Helper"
function = "shout"
argument = "word"
default-value = "hey-you"`)
		_, err = migrated.WithExec([]string{"test", "!", "-e", ".env"}).Sync(ctx)
		require.NoError(t, err, ".env must be removed")
		_, err = migrated.WithExec([]string{"test", "!", "-e", ".dagger/migration-report.md"}).Sync(ctx)
		require.NoError(t, err, "a fully migrated .env needs no report")
		require.Equal(t, calls(legacy), calls(migrated))
	})

	t.Run("a variable that does not migrate keeps .env", func(ctx context.Context, t *testctx.T) {
		legacy := base(defaults + "UNRELATED=1\n")
		migrate := legacy.With(compatDaggerExec("workspace", "migrate", "--auto-apply"))
		stderr, err := migrate.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, stderr, "some .env variables did not migrate, so .env stays; see .dagger/migration-report.md")
		report, err := migrate.File(".dagger/migration-report.md").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, report, "- no installed module reads `UNRELATED`")
		dotEnv, err := migrate.File(".env").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, defaults+"UNRELATED=1\n", dotEnv)
		config, err := migrate.File("dagger.toml").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, config, "[modules.greeter.settings]\ngreeting = \"bonjour\"")
		require.Equal(t, calls(legacy), calls(migrate))
	})

	t.Run("a linked .env stays", func(ctx context.Context, t *testctx.T) {
		legacy := base(defaults).WithExec([]string{"sh", "-c", "mv .env defaults.env && ln -s defaults.env .env"})
		migrate := legacy.With(compatDaggerExec("workspace", "migrate", "--auto-apply"))
		stderr, err := migrate.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, stderr, "some .env variables did not migrate, so .env stays")
		link, err := migrate.WithExec([]string{"readlink", ".env"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "defaults.env\n", link)
		config, err := migrate.File("dagger.toml").Contents(ctx)
		require.NoError(t, err)
		require.NotContains(t, config, "bonjour")
	})

	t.Run("a generated Go client uses the migrated defaults", func(ctx context.Context, t *testctx.T) {
		migrated := base(defaults).With(compatDaggerExec("workspace", "migrate", "--auto-apply"))
		config, err := migrated.File("dagger.toml").Contents(ctx)
		require.NoError(t, err)
		ctr := migrated.
			WithNewFile("dagger.toml", config+strings.Replace(clientSettingsGoScope, `["./shop"]`, `["./greeter", "./helper"]`, 1)).
			WithNewFile("app/go.mod", "module app\n\ngo 1.23\n").
			WithNewFile("app/main.go", "package main\n\nfunc main() {}\n").
			WithExec([]string{"dagger", "generate", "-y"})
		_, err = ctr.WithExec([]string{"sh", "-c", "grep -rlE 'bonjour|monde|hey-you' app; test $? -eq 1"}).Sync(ctx)
		require.NoError(t, err, "generated code must hold no migrated value")
		out, err := ctr.
			With(goCache(c)).
			WithNewFile("app/main.go", `package main

import (
	"context"
	"fmt"

	"app/internal/dagger/clients/greeter"
	"app/internal/dagger/clients/helper"
)

func main() {
	ctx := context.Background()
	greet, err := greeter.New().Greet(ctx)
	if err != nil {
		panic(err)
	}
	shout, err := helper.New().Shout(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Println(greet, shout)
}
`).
			WithWorkdir("/work/app").
			WithExec([]string{"dagger", "api", "with-session", "go", "run", "."}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bonjour, monde hey-you!\n", out)
	})
}
