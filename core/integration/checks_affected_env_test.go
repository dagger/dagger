package core

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// envAppSource is the module app: its greeting and the directory it checks
// can come from a .env file. Its data defaults to the workspace's /src.
const envAppSource = `type App {
  pub greeting: String! = "hello"
  pub data: Directory! @defaultPath(path: "/src")
  """Checks a.txt of data."""
  pub verifyApp: Void @check { data.file("a.txt").contents; null }
}`

// envLibSource is the module lib, whose code is in lib/src.
const envLibSource = `type Lib {
  pub greeting: String! = "hello"
  pub verifyLib: Void @check { null }
}`

// envAppFileSource is envAppSource with a file for its data.
const envAppFileSource = `type App {
  pub data: File! @defaultPath(path: "/src/a.txt")
  """Checks data."""
  pub verifyApp: Void @check { data.contents; null }
}`

// envLibTokenSource is a module lib that can't be loaded without a default for
// its token.
const envLibTokenSource = `type Lib {
  pub token: String!
  pub verifyLib: Void @check { null }
}`

// envDepSource is a module dep, which lib depends on.
const envDepSource = `type Dep {
  pub greeting: String! = "hello"
}`

// envProbeSource is a module probe, which reads a workspace it is given, or a
// copy it edits, as module code.
const envProbeSource = `type Probe {
  pub data(ws: Workspace!): String! {
    ws.resolve("dag://app/data").directory.file("a.txt").contents
  }
  pub ownExtra(ws: Workspace!): String! {
    ws.withNewFile("lib/.env", "EXTRA=module").moduleSource("/lib").userDefaults.get("EXTRA")
  }
  pub mountedExtra(ws: Workspace!): String! {
    ws.withMountedFile("lib/.env", ws.withNewFile("own.env", "EXTRA=module").file("own.env")).moduleSource("/lib").userDefaults.get("EXTRA")
  }
}`

func envModuleToml(name, source string) string {
	toml := "name = \"" + name + "\"\nengineVersion = \"v1.0.0-beta.20\"\n"
	if source != "" {
		toml += "source = \"" + source + "\"\n"
	}
	return toml + "[runtime]\nsource = \"dang\"\n"
}

// withEnvProbe installs the module probe in envWorkspace.
func withEnvProbe(ctr *core.Container) *core.Container {
	return ctr.
		WithNewFile("probe/dagger-module.toml", envModuleToml("probe", "")).
		WithNewFile("probe/main.dang", envProbeSource).
		WithExec([]string{"sh", "-c", `printf '\n[modules.probe]\nsource = "./probe"\n' >> dagger.toml`})
}

// liveRun runs the CLI in a session of its own, with stdin as its input.
func liveRun(ctx context.Context, t *testctx.T, ctr *core.Container, stdin string, args ...string) string {
	t.Helper()
	out, err := ctr.
		WithEnvVariable("XDG_STATE_HOME", "/tmp").
		WithMountedTemp("/tmp").
		WithExec(append([]string{"dagger"}, args...), core.ContainerWithExecOpts{DisableDaggerInDagger: true, Stdin: stdin}).
		Stdout(ctx)
	require.NoError(t, err)
	t.Logf("dagger %s <<%q: %q", strings.Join(args, " "), stdin, out)
	return strings.TrimSpace(out)
}

// liveScript runs a script of the CLI in a session of its own.
func liveScript(ctx context.Context, t *testctx.T, ctr *core.Container, script string) string {
	t.Helper()
	return liveRun(ctx, t, ctr, script, "script")
}

// envWorkspace is a new Git repository, for the caller to commit, whose modules
// read .env defaults: app, whose code is in its own directory, and lib, whose
// code is in lib/src. appSettings is added to dagger.toml's [modules.app]
// table.
func envWorkspace(t *testctx.T, c *dagger.Client, appSettings string) *core.Container {
	t.Helper()
	return gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithNewFile("dagger.toml", "defaults_from_dotenv = true\n\n[modules.app]\nsource = \"./app\"\n"+appSettings+"\n[modules.lib]\nsource = \"./lib\"\n").
		WithNewFile("app/dagger-module.toml", envModuleToml("app", "")).
		WithNewFile("app/main.dang", envAppSource).
		WithNewFile("lib/dagger-module.toml", envModuleToml("lib", "src")).
		WithNewFile("lib/src/main.dang", envLibSource).
		WithNewFile("src/a.txt", "a").
		WithNewFile("data/a.txt", "d").
		WithExec([]string{"git", "branch", "-M", "main"})
}

// envGitAppSource is a module app installed from a Git URL, which has no
// workspace of its own to read: what it takes from a .env file is the
// caller's.
const envGitAppSource = `type App {
  pub greeting: String! = "hello"
  pub verifyApp: Void @check { null }
}`

// envWorkspaceWithGitApp is envWorkspace with app installed from a Git service
// of its own.
func envWorkspaceWithGitApp(ctx context.Context, t *testctx.T, c *dagger.Client) *core.Container {
	t.Helper()
	bind, url := envGitService(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("app/dagger-module.toml", envModuleToml("app", "")).
		WithNewFile("app/main.dang", envGitAppSource))
	source := url + "#main:app"
	return bind(envWorkspace(t, c, "")).
		WithNewFile("dagger.toml", "defaults_from_dotenv = true\n\n[modules.app]\nsource = \""+source+"\"\n\n[modules.lib]\nsource = \"./lib\"\n").
		// Unique per run, so that no earlier run has asked about these trees.
		WithNewFile("README.md", rand.Text())
}

// envGitService serves repo from a Git service. It returns the URL the CLI
// reaches it at, and what makes a container able to.
func envGitService(ctx context.Context, t *testctx.T, c *dagger.Client, repo *core.Directory) (func(*core.Container) *core.Container, string) {
	t.Helper()
	service, url := gitService(ctx, t, c, repo)
	service, err := service.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := service.Stop(stopCtx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err, "stop the Git service")
	})
	host, err := service.Hostname(ctx)
	require.NoError(t, err)
	// The CLI is a session of its own, which does not search the service's DNS
	// domain.
	bind := func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding(host, service)
	}
	return bind, strings.Replace(url, host, resolveServiceIP(ctx, t, c, host), 1)
}

func commitAll(ctr *core.Container, msg string) *core.Container {
	return ctr.WithExec([]string{"git", "add", "."}).WithExec([]string{"git", "commit", "-m", msg})
}

func liveCall(ctx context.Context, t *testctx.T, ctr *core.Container, args ...string) string {
	t.Helper()
	out, err := ctr.With(daggerNonNestedExec(append([]string{"call"}, args...)...)).Stdout(ctx)
	require.NoError(t, err)
	t.Logf("dagger call %s: %q", strings.Join(args, " "), out)
	return strings.TrimSpace(out)
}

// Each case asserts what the comparison should select: the checks of the
// module whose defaults changed, and no other.
//
// The --changed cases don't assert that no other check is listed. --changed
// lists a check that takes a directory as depending on it whatever path it is
// given, so app's check is listed there for that reason alone.
func (ChecksAffectedSuite) TestEnvDefaults(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// One engine, one commit and a new session at each step, so what an earlier
	// step left in the cache is there for the next one.
	t.Run("sessions that share a commit read their own .env", func(ctx context.Context, t *testctx.T) {
		dotEnv := func(app, lib string) string {
			return "APP_GREETING=" + app + "\nLIB_GREETING=" + lib + "\n"
		}
		base := commitAll(envWorkspaceWithGitApp(ctx, t, c).WithNewFile(".env", dotEnv("hi", "hi")), "base")
		affected := func(app, lib, selected, other string) {
			// A new session each time, over a tree that may be one seen before.
			ctr := base.WithNewFile(".env", dotEnv(app, lib)).WithEnvVariable("CACHE_BUST", rand.Text())
			out, _ := affectedList(ctx, t, ctr, "--uncommitted")
			require.Contains(t, out, selected)
			require.NotContains(t, out, other)
		}

		require.Equal(t, "hi", liveCall(ctx, t, base, "lib", "greeting"))
		affected("hi", "hey", "verifyLib", "verifyApp")
		// Both sides of this one were already asked about.
		affected("hi", "hey", "verifyLib", "verifyApp")
		// The commit's side of this one was.
		affected("hi", "howdy", "verifyLib", "verifyApp")
		affected("hey", "hi", "verifyApp", "verifyLib")
		require.Equal(t, "last", liveCall(ctx, t, base.WithNewFile(".env", dotEnv("hi", "last")), "lib", "greeting"),
			"the live run reads the caller's .env as it is now")
	})

	t.Run("an edit to the caller's .env, with --uncommitted", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "APP_GREETING=hi\n"), "base").
			WithNewFile(".env", "APP_GREETING=hey\n")
		require.Equal(t, "hey", liveCall(ctx, t, ctr, "app", "greeting"), "control: the live run reads the caller's .env")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit to the caller's .env, with --since", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "APP_GREETING=hi\n"), "base")
		ctr = commitAll(ctr.WithNewFile(".env", "APP_GREETING=hey\n"), "edit")
		out, _ := affectedList(ctx, t, ctr, "--since", "HEAD~1")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit to the caller's .env, with --changed .env", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "APP_GREETING=hi\n"), "base")
		out, _ := affectedList(ctx, t, ctr, "--changed", ".env")
		require.Contains(t, out, "verifyApp")
		// A directory the module reads selects the check without the fix too.
		require.Contains(t, out, "module `app` changed")
	})

	t.Run("an edit to the caller's .env, with --changed .env, a module that reads no directory", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "LIB_GREETING=hi\n"), "base")
		require.Equal(t, "hi", liveCall(ctx, t, ctr, "lib", "greeting"), "control: the live run reads the caller's .env")
		out, _ := affectedList(ctx, t, ctr, "--changed", ".env")
		require.Contains(t, out, "verifyLib")
	})

	t.Run("a symlinked .env holds no lines, as on the live run", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").
			WithNewFile("defaults", "LIB_GREETING=hi\n").
			WithExec([]string{"ln", "-s", "defaults", ".env"}), "base").
			WithNewFile("defaults", "LIB_GREETING=hey\n")
		require.Equal(t, "hello", liveCall(ctx, t, ctr, "lib", "greeting"), "control: the live run doesn't follow the link")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit to a module's own .env, code in a subdirectory", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile("lib/.env", "GREETING=hi\n"), "base").
			WithNewFile("lib/.env", "GREETING=hey\n")
		require.Equal(t, "hey", liveCall(ctx, t, ctr, "lib", "greeting"), "control: the live run reads lib's own .env")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyLib")
		require.NotContains(t, out, "verifyApp")
	})

	t.Run("an edit under a path default from a module's own .env", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile("app/.env", "DATA=/work/data\n"), "base").
			WithNewFile("data/a.txt", "changed")
		require.Equal(t, "changed", liveCall(ctx, t, ctr, "app", "data", "file", "--path=a.txt", "contents"), "control: the live run reads data")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit under a path default from the caller's .env", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "APP_DATA=/work/data\n"), "base").
			WithNewFile("data/a.txt", "changed")
		require.Equal(t, "changed", liveCall(ctx, t, ctr, "app", "data", "file", "--path=a.txt", "contents"), "control: the live run reads data")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit under a path default from a setting", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "settings.data = \"/work/data\"\n"), "base").
			WithNewFile("data/a.txt", "changed")
		require.Equal(t, "changed", liveCall(ctx, t, ctr, "app", "data", "file", "--path=a.txt", "contents"), "control: the live run reads data")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	// Reading a directory runs nothing, unlike a line of a .env file, so module
	// code reads a path default from where its caller does.
	t.Run("module code reads a path default as its caller does", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(withEnvProbe(envWorkspace(t, c, "settings.data = \"./data\"\n")), "base").
			WithNewFile("data/a.txt", "changed")
		// Module code asks first, so that no answer of the caller's is there for
		// it to be given.
		require.Equal(t, "d", liveScript(ctx, t, ctr, "probe | data --ws $(current-workspace | git | head | as-workspace)"),
			"a version of the checkout")
		require.Equal(t, "d", liveScript(ctx, t, ctr, "current-workspace | git | head | as-workspace | resolve dag://app/data | directory | file a.txt | contents"),
			"control: the caller reads the version")
		require.Equal(t, "edited", liveScript(ctx, t, ctr, "probe | data --ws $(current-workspace | with-new-file data/a.txt edited)"),
			"an edited copy of the live workspace")
	})

	t.Run("an edit to a File path default from a setting", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "settings.data = \"file://./data/a.txt\"\n").
			WithNewFile("app/main.dang", envAppFileSource), "base").
			WithNewFile("data/a.txt", "changed")
		require.Equal(t, "changed", liveCall(ctx, t, ctr, "app", "data", "contents"), "control: the live run reads data")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	// Git leaves an ignored file out of every commit, so a version has none of
	// its own: the one on the host applies to both sides.
	t.Run("an ignored .env applies to both sides", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").
			WithNewFile(".gitignore", ".env\n").
			WithNewFile("lib/src/main.dang", envLibTokenSource).
			WithNewFile(".env", "LIB_TOKEN=x\n").
			WithNewFile("lib/.env", "EXTRA=mine\n"), "base").
			WithNewFile("src/a.txt", "changed")
		const version = "current-workspace | git | head | as-workspace | module-source /lib | user-defaults | get "
		require.Equal(t, "x", liveScript(ctx, t, ctr, version+"TOKEN"), "the caller's .env")
		require.Equal(t, "mine", liveScript(ctx, t, ctr, version+"EXTRA"), "lib's own .env")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	// A .env line can run commands on the caller's machine and read its
	// environment, so only the caller's own checkout supplies one, and never to
	// module code.
	t.Run("a tree supplies .env lines only as the caller's checkout", func(ctx context.Context, t *testctx.T) {
		bind, url := envGitService(ctx, t, c, core.NewQuery(c).Directory().
			WithNewFile(".env", "LIB_GREETING=url\n").
			WithNewFile("lib/dagger-module.toml", envModuleToml("lib", "src")).
			WithNewFile("lib/src/main.dang", envLibSource))
		ctr := commitAll(withEnvProbe(envWorkspace(t, c, "")).WithNewFile(".env", "LIB_GREETING=committed\n"), "base").
			WithNewFile(".env", "LIB_GREETING=disk\n").
			// A copy of the checkout with a commit of its own.
			WithExec([]string{"cp", "-a", "/work", "/other"}).
			WithWorkdir("/other").
			WithNewFile(".env", "LIB_GREETING=other\n")
		ctr = bind(commitAll(ctr, "other").WithWorkdir("/work"))
		const lib = " | module-source /lib | user-defaults | get "
		const version = "current-workspace | git | head | as-workspace"

		require.Equal(t, "committed", liveScript(ctx, t, ctr, version+lib+"GREETING"), "control: a version of the checkout")
		require.Equal(t, "copy", liveScript(ctx, t, ctr, `current-workspace | with-new-file lib/.env "EXTRA=copy"`+lib+"EXTRA"),
			"control: an edited copy of the live workspace")
		require.Equal(t, "disk", liveScript(ctx, t, ctr, "host | directory /other | as-git | head | as-workspace"+lib+"GREETING"),
			"a repository made from a directory")
		require.Equal(t, "disk", liveScript(ctx, t, ctr, "git "+url+" | head | as-workspace"+lib+"GREETING"),
			"a repository given by a URL")

		probe := func(function, workspace string) string {
			return liveScript(ctx, t, ctr, "probe | "+function+" --ws $("+workspace+")")
		}
		// Resolving a DAG address loads the modules under the caller's identity,
		// where only who is executing tells module code apart.
		const copied = `current-workspace | with-new-file .env "APP_DATA=./data"`
		require.Equal(t, "a", probe("data", copied), "module code, its copy's .env")
		require.Equal(t, "d", liveScript(ctx, t, ctr, copied+" | resolve dag://app/data | directory | file a.txt | contents"),
			"control: the caller, the copy's .env")
		require.NotEqual(t, "module", probe("own-extra", "current-workspace"), "module code, its copy's module .env")
		require.NotEqual(t, "module", probe("mounted-extra", "current-workspace"), "module code, its mounted .env")

		// A run from outside the checkout finds the .env above where it runs.
		outside := ctr.WithNewFile("/elsewhere/.env", "LIB_GREETING=outside\n").WithWorkdir("/elsewhere")
		require.Equal(t, "outside", liveRun(ctx, t, outside, version+lib+"GREETING", "-W", "/work", "script"))
	})

	// The loader reads a dependency's defaults again under the name lib gives
	// it, and they still come from the version.
	t.Run("a dependency's own .env comes from the version", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "").
			WithNewFile("lib/dagger-module.toml", envModuleToml("lib", "src")+"[[dependencies]]\nname = \"dep\"\nsource = \"../dep\"\n").
			WithNewFile("dep/dagger-module.toml", envModuleToml("dep", "")).
			WithNewFile("dep/main.dang", envDepSource).
			WithNewFile("dep/.env", "GREETING=committed\n"), "base").
			WithNewFile("dep/.env", "GREETING=disk\n")
		out := liveRun(ctx, t, ctr,
			`{currentWorkspace{git{head{asWorkspace{moduleSource(path:"/lib"){dependencies{userDefaults{get(name:"GREETING")}}}}}}}}`,
			"query", "--no-load-module")
		require.JSONEq(t, `{"currentWorkspace":{"git":{"head":{"asWorkspace":{"moduleSource":{"dependencies":[{"userDefaults":{"get":"committed"}}]}}}}}}`, out)
	})

	t.Run("an edit under a relative path default from a setting", func(ctx context.Context, t *testctx.T) {
		ctr := commitAll(envWorkspace(t, c, "settings.data = \"./data\"\n"), "base").
			WithNewFile("data/a.txt", "changed")
		require.Equal(t, "changed", liveCall(ctx, t, ctr, "app", "data", "file", "--path=a.txt", "contents"), "control: the live run reads data")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyLib")
	})

	t.Run("an edit to a committed .env, by Git URL", func(ctx context.Context, t *testctx.T) {
		// Sides given by a URL are read without any .env, the caller's or the
		// repository's, so an edit to one selects nothing.
		ctr := commitAll(envWorkspace(t, c, "").WithNewFile(".env", "LIB_GREETING=hi\n"), "base")
		ctr = commitAll(ctr.WithExec([]string{"git", "checkout", "-b", "feature"}).WithNewFile(".env", "LIB_GREETING=hey\n"), "edit")
		bind, url := envGitService(ctx, t, c, ctr.Directory("/work"))
		caller := bind(core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c)).
			WithWorkdir("/caller"))
		run := caller.With(daggerNonNestedExec("-W", url+"#feature", "check", "-l", "--since=main"))
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		info, err := run.Stderr(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <git url> check -l --since=main\n%s\n%s", info, out)
		require.NotContains(t, out, "verify")
		require.Contains(t, info, "0 of 2 checks are affected by 1 changed file")
	})
}

// --env applies its config to both sides of a change, as it does to the
// workspace whose checks run.
func (ChecksAffectedSuite) TestConfigEnv(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	config := func(extra string) string {
		return `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"
` + extra
	}
	ciEnv := func(greeting string) string {
		return "\n[env.ci.modules.app]\nsettings.greeting = \"" + greeting + "\"\n"
	}
	plain := affectedWorkspace(t, c)
	base := commitAll(plain.WithNewFile("dagger.toml", config(ciEnv("hello ci"))), "add env")
	edited := config(ciEnv("goodbye ci"))
	feature := commitAll(base.WithExec([]string{"git", "checkout", "-b", "feature"}).WithNewFile("dagger.toml", edited), "edit env")

	onlyApp := func(t *testctx.T, out string) {
		t.Helper()
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
	}

	t.Run("an env setting, with --since", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, feature, "--since=main", "--env=ci")
		onlyApp(t, out)
	})

	t.Run("an env setting, with --uncommitted", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base.WithNewFile("dagger.toml", edited), "--uncommitted", "--env=ci")
		onlyApp(t, out)
	})

	t.Run("an env setting, by Git URL", func(ctx context.Context, t *testctx.T) {
		bind, url := envGitService(ctx, t, c, feature.Directory("/work"))
		caller := bind(core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c)).
			WithWorkdir("/caller"))
		out, err := caller.With(daggerNonNestedExec("-W", url+"#feature", "check", "-l", "--since=main", "--env=ci")).Stdout(ctx)
		require.NoError(t, err)
		onlyApp(t, out)
	})

	t.Run("an env the change adds", func(ctx context.Context, t *testctx.T) {
		// There is no base to compare with under this env, so every check is
		// selected.
		out, info := affectedList(ctx, t, plain.WithNewFile("dagger.toml", config(ciEnv("hello ci"))), "--uncommitted", "--env=ci")
		require.Contains(t, out, "verifyApp")
		require.Contains(t, out, "verifyDocs")
		require.Contains(t, info, "2 of 2 checks are affected")
	})

	t.Run("an env only the user's config has", func(ctx context.Context, t *testctx.T) {
		ctr := base.
			WithExec([]string{"git", "remote", "add", "origin", "git@github.com:acme/affected.git"}).
			WithNewFile("/root/user-config.toml", `
[workspaces."github.com/acme/affected".env.mine.modules.app.settings]
greeting = "mine"
`).
			WithEnvVariable("DAGGER_CONFIG", "/root/user-config.toml").
			WithNewFile("docs/readme.md", "changed")
		out, _ := affectedList(ctx, t, ctr, "--uncommitted", "--env=mine")
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
	})
}
