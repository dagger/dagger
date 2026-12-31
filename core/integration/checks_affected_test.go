package core

// These tests cover `dagger check` with --uncommitted, --since and --changed,
// which list or run only the checks a change affects. The workspace is a Git
// repository of Dang modules, each with a check that reads a part of it.
//
// See also:
// - checks_test.go: discovering and running checks.
// - recipe_differences_test.go: the engine call that says where two checks
//   part.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type ChecksAffectedSuite struct{}

func TestChecksAffected(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ChecksAffectedSuite{})
}

// affectedModule is a module with one check, which reads the files of the
// workspace under dir. Its fields are the settings it can be given.
func affectedModule(typeName, check, dir, file string, fields ...string) (string, string) {
	toml := "name = \"" + strings.ToLower(typeName) + "\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n"
	source := fmt.Sprintf(`type %s {
%s  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!%s"])
  """Checks the files of %s."""
  pub %s: Void @check { source.file("%s/%s").contents; null }
}`, typeName, strings.Join(fields, ""), dir, dir, check, dir, file)
	return toml, source
}

// affectedWorkspace is a committed Git repository on the branch main, whose
// modules app and docs each have a check that reads one directory:
// verifyApp reads src and verifyDocs reads docs.
func affectedWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	appToml, appSource := affectedModule("App", "verifyApp", "src", "a.txt", "  pub greeting: String! = \"hello\"\n")
	docsToml, docsSource := affectedModule("Docs", "verifyDocs", "docs", "readme.md")
	return gitRepoBase(t, c).
		// The CLI is the client of the session, as it is when it is run by hand.
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithNewFile(".gitignore", "*.log\n").
		WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"
`).
		WithNewFile("app/dagger-module.toml", appToml).
		WithNewFile("app/main.dang", appSource).
		WithNewFile("docs-module/dagger-module.toml", docsToml).
		WithNewFile("docs-module/main.dang", docsSource).
		WithNewFile("src/a.txt", "a").
		WithNewFile("src/b.txt", "b").
		WithNewFile("docs/readme.md", "docs").
		WithNewFile("README.md", "readme").
		WithExec([]string{"git", "branch", "-M", "main"}).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "base"})
}

// affectedList runs `dagger check -l` with the flags and returns what it wrote
// to its standard output (the listing) and its standard error (the lines about
// the change).
func affectedList(ctx context.Context, t *testctx.T, ctr *core.Container, flags ...string) (string, string) {
	t.Helper()
	run := ctr.With(daggerNonNestedExec(append([]string{"check", "-l"}, flags...)...))
	stdout, err := run.Stdout(ctx)
	require.NoError(t, err)
	stderr, err := run.Stderr(ctx)
	require.NoError(t, err)
	t.Logf("dagger check -l %s\n%s\n%s", strings.Join(flags, " "), stderr, stdout)
	return stdout, stderr
}

// A check is affected when what it reads changed, and the reason names it.
func (ChecksAffectedSuite) TestUncommitted(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := affectedWorkspace(t, c)

	t.Run("an edit one check reads", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base.WithNewFile("src/a.txt", "changed"), "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `src/a.txt`")
		require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")
		require.Contains(t, info, "Git ignores")
	})

	t.Run("a file that was removed", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base.WithoutFile("src/b.txt"), "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `src/b.txt`")
	})

	t.Run("a directory that was removed", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base.WithoutDirectory("docs"), "--uncommitted")
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
		require.Contains(t, out, "depends on `docs/`")
		require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")
	})

	t.Run("a file that no check reads", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base.WithNewFile("README.md", "changed"), "--uncommitted")
		require.NotContains(t, out, "verify")
		require.Contains(t, info, "0 of 2 checks are affected by 1 changed file")
	})

	t.Run("a module's code", func(ctx context.Context, t *testctx.T) {
		_, source := affectedModule("App", "verifyApp", "src", "b.txt", "  pub greeting: String! = \"hello\"\n")
		out, _ := affectedList(ctx, t, base.WithNewFile("app/main.dang", source), "--uncommitted")
		require.Regexp(t, "module `app` changed in `app/main.dang`.*verifyApp", out)
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("a module that gains an argument", func(ctx context.Context, t *testctx.T) {
		// What differs in the calls to a module whose code changed is the
		// consequence of that change: the reason is the module and nothing else.
		_, source := affectedModule("App", "verifyApp", "src", "a.txt",
			"  pub greeting: String! = \"hello\"\n", "  pub extra: String! = \"more\"\n")
		out, _ := affectedList(ctx, t, base.WithNewFile("app/main.dang", source), "--uncommitted")
		require.Regexp(t, "module `app` changed in `app/main.dang`.*verifyApp", out)
		require.NotContains(t, out, "verifyDocs")
		for _, unwanted := range []string{";", "extra", "now takes", "declaredClients", "something that changed"} {
			require.NotContains(t, out, unwanted)
		}
	})

	t.Run("a module's settings", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base.WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "goodbye"

[modules.docs]
source = "./docs-module"
`), "--uncommitted")
		require.Regexp(t, "settings of module `app` in `dagger.toml`.*verifyApp", out)
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("no changes", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base, "--uncommitted")
		require.Empty(t, strings.TrimSpace(out))
		require.Contains(t, info, "No uncommitted changes.")
	})

	t.Run("a changed submodule", func(ctx context.Context, t *testctx.T) {
		// The engine reads a checkout without what changed inside a submodule, and
		// says that nothing did: the command says that it cannot read the changes,
		// from the root of the checkout and from a directory of it.
		submodule := base.WithExec([]string{"sh", "-ec", `git config --global protocol.file.allow always
git init -q -b main /sub
echo needed > /sub/needed.txt
git -C /sub add -A
git -C /sub commit -q -m sub
git submodule --quiet add /sub vendor/sub
git add -A
git commit -q -m submodule
echo changed >> vendor/sub/needed.txt`})
		for _, tc := range []struct{ flag, dir string }{
			{"--uncommitted", "/work"},
			{"--uncommitted", "/work/src"},
			{"--since=main", "/work"},
		} {
			out, err := submodule.WithWorkdir(tc.dir).With(daggerNonNestedExecFail("check", "-l", tc.flag)).CombinedOutput(ctx)
			require.NoError(t, err)
			require.Contains(t, out, `cannot read the changes of a submodule: changed submodule at "vendor/sub"; name paths with --changed`, tc.flag+" in "+tc.dir)
		}
	})

	t.Run("a file Git ignores", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base.WithNewFile("src/debug.log", "noise"), "--uncommitted")
		require.Empty(t, strings.TrimSpace(out))
		require.Contains(t, info, "No uncommitted changes.")
	})

	t.Run("a new check", func(ctx context.Context, t *testctx.T) {
		toml, source := affectedModule("Extra", "verifyExtra", "src", "b.txt")
		out, info := affectedList(ctx, t, base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.extra]
source = "./extra"
`).
			WithNewFile("extra/dagger-module.toml", toml).
			WithNewFile("extra/main.dang", source), "--uncommitted")
		require.Regexp(t, "new check.*verifyExtra", out)
		require.Contains(t, info, "checks are affected by 3 changed files")
	})

	t.Run("a check by the name of another, added by the change", func(ctx context.Context, t *testctx.T) {
		// A second module can use the same check field name. Only its new
		// check is affected.
		toml, source := affectedModule("Other", "verifyApp", "src", "b.txt")
		out, info := affectedList(ctx, t, base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.other]
source = "./other"
`).
			WithNewFile("other/dagger-module.toml", toml).
			WithNewFile("other/main.dang", source), "--uncommitted")
		require.Contains(t, info, "1 of 3 checks are affected by 3 changed files")
		require.Equal(t, 1, strings.Count(out, "new check"))
		require.NotContains(t, out, "module `app`")
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("a check that moves to another module under the same short name", func(ctx context.Context, t *testctx.T) {
		// A check added in docs is distinct from the removed app check with
		// the same field name.
		appToml, appSource := affectedModule("App", "verifyAppRenamed", "src", "a.txt", "  pub greeting: String! = \"hello\"\n")
		_, docsSource := affectedModule("Docs", "verifyApp", "docs", "readme.md")
		out, info := affectedList(ctx, t, base.
			WithNewFile("app/dagger-module.toml", appToml).
			WithNewFile("app/main.dang", appSource).
			WithNewFile("docs-module/main.dang", docsSource), "--uncommitted")
		require.Contains(t, info, "2 of 2 checks are affected")
		require.Equal(t, 2, strings.Count(out, "new check"), "each check of a module it was not in before is new")
	})

	t.Run("staleness checks that the config turns on", func(ctx context.Context, t *testctx.T) {
		// Each side is planned with the policy of its own config: the base, which
		// leaves out the checks of generators, must not get them from the edit.
		toml := func(generated string) string {
			return generated + `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.gen]
source = "./gen"
`
		}
		committed := base.
			WithNewFile("dagger.toml", toml("check-generated = false\n\n")).
			WithNewFile("gen/dagger-module.toml", "name = \"gen\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("gen/main.dang", `type Gen {
  """Generates nothing."""
  pub clean(ws: Workspace!): Changeset! @generate { ws.changes(ws) }
}`).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "gen"})
		out, info := affectedList(ctx, t, committed.WithNewFile("dagger.toml", toml("")), "--uncommitted")
		require.Contains(t, out, "new check")
		require.Contains(t, out, "stale")
		require.NotContains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, info, "1 changed file")
	})

	t.Run("a config added below the workspace's root", func(ctx context.Context, t *testctx.T) {
		// From sub/, the workspace is the nearest config's. The edited side must
		// select the one the edit adds, not the committed one at the root, or the
		// check that has the same address in both is taken for the same.
		committed := base.
			WithNewFile("sub/keep.txt", "keep").
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "sub"})
		edited := committed.
			WithNewFile("sub/dagger.toml", `[modules.app]
source = "../app"
settings.greeting = "hi"
`).
			WithWorkdir("/work/sub")
		out, _ := affectedList(ctx, t, edited, "--uncommitted")
		require.Contains(t, out, "dag://#App.verifyApp")
		require.Contains(t, out, "Checks the files of src.")
		require.NotContains(t, out, "Checks the files of docs.")
		require.Contains(t, out, "sub/dagger.toml")
	})

	t.Run("a file a check reads", func(ctx context.Context, t *testctx.T) {
		// A File says its name and not where it was read from: the reason finds
		// the changed file that goes by it.
		committed := base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.proxy]
source = "./proxy"
`).
			WithNewFile("proxy/dagger-module.toml", "name = \"proxy\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("proxy/main.dang", `type Proxy {
  pub conf: File! @defaultPath(path: "/conf/nginx.conf")
  pub verifyProxy: Void @check { conf.contents; null }
}`).
			WithNewFile("conf/nginx.conf", "listen 80").
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "proxy"})
		out, _ := affectedList(ctx, t, committed.WithNewFile("conf/nginx.conf", "listen 8080"), "--uncommitted")
		require.Contains(t, out, "verifyProxy")
		require.Contains(t, out, "depends on `conf/nginx.conf`")
		require.NotContains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("a check that cannot be built before the change", func(ctx context.Context, t *testctx.T) {
		// The module's constructor needs a file the committed workspace lacks.
		committed := base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.fragile]
source = "./fragile"
`).
			WithNewFile("fragile/dagger-module.toml", "name = \"fragile\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("fragile/main.dang", `type Fragile {
  pub config: File! @defaultPath(path: "/fragile.cfg")
  pub verifyFragile: Void @check { config.contents; null }
}`).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "fragile"})
		out, _ := affectedList(ctx, t, committed.WithNewFile("fragile.cfg", "on"), "--uncommitted")
		require.Regexp(t, "it could not be loaded before the change.*verifyFragile", out)
		require.NotContains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("a module only the checkout can load", func(ctx context.Context, t *testctx.T) {
		// A module configured by a path of the host loads in the checkout, and
		// in neither side of the change, which are of Git.
		ctr := base.
			WithNewFile("/outside/dagger-module.toml", "name = \"outside\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("/outside/main.dang", "type Outside {\n  pub verifyOutside: Void @check { null }\n}").
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.outside]
source = "/outside"
`).
			WithExec([]string{"git", "commit", "-am", "outside"}).
			WithNewFile("src/a.txt", "changed")
		out, info := affectedList(ctx, t, ctr, "--uncommitted")
		require.Regexp(t, "verifyOutside.*cannot be compared: .*outside the frozen workspace", out)
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.NotRegexp(t, `outside\s+load\s`, out)
		require.Contains(t, info, "2 of 3 checks are affected by 1 changed file")
		require.NotContains(t, info, "removes")

		run, err := ctr.
			With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `verifyOutside.*OK`, run)
		require.Regexp(t, `verifyApp.*OK`, run)
		require.NotContains(t, run, "verifyDocs")
	})

	t.Run("a module the base cannot load", func(ctx context.Context, t *testctx.T) {
		// The committed source of the module does not parse.
		committed := base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.mended]
source = "./mended"
`).
			WithNewFile("mended/dagger-module.toml", "name = \"mended\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("mended/main.dang", "type Mended {").
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "mended"})
		out, info := affectedList(ctx, t, committed.
			WithNewFile("mended/main.dang", "type Mended {\n  pub verifyMended: Void @check { null }\n}"), "--uncommitted")
		require.Regexp(t, "cannot be compared: it could not be loaded before the change.*verifyMended", out)
		require.NotContains(t, out, "verifyDocs")
		require.NotContains(t, info, "removes")
	})

	t.Run("a base that cannot be planned", func(ctx context.Context, t *testctx.T) {
		// The committed config does not parse; the working copy's does.
		broken := base.
			WithNewFile("dagger.toml", "[modules\n").
			WithExec([]string{"git", "commit", "-am", "broken"})
		fixed := broken.WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"
`)
		run := fixed.With(daggerNonNestedExec("check", "-l", "--uncommitted"))
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		info, err := run.Stderr(ctx)
		require.NoError(t, err)
		// Every check is selected, and says so in a few words.
		require.Regexp(t, "the base could not be planned.*verifyApp", out)
		require.Regexp(t, "the base could not be planned.*verifyDocs", out)
		require.Contains(t, info, "2 of 2 checks are affected by 1 changed file")
		// The error is said once, not once for each check.
		require.Equal(t, 1, strings.Count(info, "The base could not be planned, so every check is selected:"))
		require.NotContains(t, out, "parse")
	})

	t.Run("run only what is affected", func(ctx context.Context, t *testctx.T) {
		out, err := base.WithNewFile("src/a.txt", "changed").
			With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `verifyApp.*OK`, out)
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, out, "1 of 2 checks are affected by 1 changed file")
	})

	t.Run("what the change removes is said when no check is affected", func(ctx context.Context, t *testctx.T) {
		// The check that is left is the same, so nothing is run; the other is gone
		// with its module, and the command says so as a listing does.
		edited := base.WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"
`)
		out, err := edited.With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "No checks are affected by 1 changed file.")
		require.Contains(t, out, "The change removes 1 check")
	})

	t.Run("a name that matches nothing fails with no change too", func(ctx context.Context, t *testctx.T) {
		// A clean checkout has no change to compare, and the selection is still
		// wrong: the command fails as a plain `dagger check missing-check` does.
		out, err := base.With(daggerNonNestedExecFail("check", "missing-check", "--uncommitted")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `no checks matched pattern "missing-check"`)
		require.NotContains(t, out, "No uncommitted changes.")

		out, err = base.With(daggerNonNestedExec("check", "--check=verify-app", "--uncommitted")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "No uncommitted changes.")
	})

	t.Run("a name narrows the checks", func(ctx context.Context, t *testctx.T) {
		edited := base.WithNewFile("src/a.txt", "changed").WithNewFile("docs/readme.md", "changed")
		out, _ := affectedList(ctx, t, edited, "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.Contains(t, out, "verifyDocs")

		out, _ = affectedList(ctx, t, edited, "--uncommitted", "--check=verify-app")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")

		out, _ = affectedList(ctx, t, edited, "--uncommitted", "--skip=dag://app/verify-app")
		require.NotContains(t, out, "verifyApp")
		require.Contains(t, out, "verifyDocs")
	})

	t.Run("from a subdirectory", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base.WithNewFile("src/a.txt", "changed").WithWorkdir("/work/src"), "--uncommitted")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `src/a.txt`")
	})

	t.Run("the same selection every time", func(ctx context.Context, t *testctx.T) {
		edited := base.WithNewFile("src/a.txt", "changed")
		var first string
		for i := range 3 {
			// Each run is a session of its own, as each CI run is.
			out, _ := affectedList(ctx, t, edited.WithEnvVariable("RUN", fmt.Sprint(i)), "--uncommitted")
			if i == 0 {
				first = out
				require.Contains(t, out, "verifyApp")
				continue
			}
			require.Equal(t, first, out)
		}
	})
}

// --since compares the merge base of a revision and HEAD with HEAD and what is
// not committed.
func (ChecksAffectedSuite) TestSince(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	feature := affectedWorkspace(t, c).
		WithExec([]string{"git", "checkout", "-b", "feature"}).
		WithNewFile("docs/readme.md", "changed").
		WithExec([]string{"git", "commit", "-am", "docs"})

	t.Run("committed changes", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, feature, "--since=main")
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
		require.Contains(t, out, "depends on `docs/readme.md`")
		require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")
	})

	t.Run("with what is not committed", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, feature.WithNewFile("src/b.txt", "changed"), "--since=main")
		require.Contains(t, out, "verifyDocs")
		require.Contains(t, out, "verifyApp")
		require.Contains(t, info, "2 of 2 checks are affected by 2 changed files")
	})

	t.Run("from the merge base", func(ctx context.Context, t *testctx.T) {
		// main moves on: what changed there is not this branch's change.
		moved := feature.
			WithExec([]string{"git", "checkout", "main"}).
			WithNewFile("src/a.txt", "main moved").
			WithExec([]string{"git", "commit", "-am", "main moved"}).
			WithExec([]string{"git", "checkout", "feature"})
		out, _ := affectedList(ctx, t, moved, "--since=main")
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
	})

	t.Run("no changes", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, feature, "--since=HEAD")
		require.Empty(t, strings.TrimSpace(out))
		require.Contains(t, info, "No changes since HEAD.")
	})

	t.Run("a revision that is not there", func(ctx context.Context, t *testctx.T) {
		out, err := feature.With(daggerNonNestedExecFail("check", "-l", "--since=nowhere")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `"nowhere" is not a commit, branch or tag of this repository`)
	})
}

// A workspace that is a Git ref is not a checkout on the host: the engine finds
// the merge base and the committed changes. This is what a pull request on a
// hosted checkout asks.
func (ChecksAffectedSuite) TestSinceGitRefWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	feature := affectedWorkspace(t, c).
		WithExec([]string{"git", "checkout", "-b", "feature"}).
		WithNewFile("docs/readme.md", "changed").
		WithExec([]string{"git", "commit", "-am", "docs"})
	remote := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, feature.Directory("/work"), "feature"))
	// The caller is nowhere near the workspace.
	caller := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithWorkdir("/caller")
	list := func(flags ...string) *core.Container {
		args := append([]string{"-W", remote + "#feature", "check", "-l"}, flags...)
		return caller.With(daggerNonNestedExec(args...))
	}

	t.Run("a branch ahead of main", func(ctx context.Context, t *testctx.T) {
		run := list("--since=main")
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		info, err := run.Stderr(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <git ref> check -l --since=main\n%s\n%s", info, out)
		// What reads the changed file is selected, and says which. A module that
		// did not change is the same at both commits, though each is a commit of
		// a URL.
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
		require.Contains(t, out, "depends on `docs/readme.md`")
		require.NotContains(t, out, "module `docs` changed", "the module did not change")
		require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")
		require.NotContains(t, info, "Git ignores", "a workspace given by a URL has no checkout whose ignored files could matter")
	})

	t.Run("a path named in a workspace given by a URL", func(ctx context.Context, t *testctx.T) {
		// The two copies are of the tree with no URL, as for --since: a module
		// that is not changed is the same in both.
		out, err := list("--changed", "docs/readme.md").Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <git ref> check -l --changed docs/readme.md\n%s", out)
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
		require.Contains(t, out, "depends on `docs/readme.md`")
	})

	t.Run("absolute links and descriptions", func(ctx context.Context, t *testctx.T) {
		// A listing shows each affected check as any listing does, in the form
		// the flags ask for.
		out, err := list("--since=main", "--absolute").Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <git ref> check -l --since=main --absolute\n%s", out)
		require.Contains(t, out, "verifyDocs")
		require.Regexp(t, `@[0-9a-f]{7,}`, out, "an absolute link carries the commit")
		require.Contains(t, out, "Checks the files of docs.")
		require.Contains(t, out, "depends on `docs/readme.md`")
	})

	t.Run("no changes", func(ctx context.Context, t *testctx.T) {
		info, err := list("--since=feature").Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, info, "No changes since feature.")
	})

	t.Run("a revision that is not there", func(ctx context.Context, t *testctx.T) {
		out, err := caller.
			With(daggerNonNestedExecFail("-W", remote+"#feature", "check", "-l", "--since=nowhere")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `"nowhere" is not a commit, branch or tag of this repository`)
	})
}

// observedChecksListing is what `dagger check -l` listed of the check of
// observedChecksModule: whether it did.
type observedChecksListing struct {
	listed bool
}

// observedChecksStep is what one commit of a Git workspace did to the check of
// observedChecksModule, on an engine.
type observedChecksStep struct {
	// ran is whether the check's body ran, execRan whether its exec ran and
	// was not answered with what an earlier run printed, and printed is what the
	// body recorded of it.
	ran, execRan bool
	printed      string
	// span is what the cache decided for the call of the check's body.
	span span
	// since is the listing with --since the commit before, and changed the one
	// with --changed a path of the commit's edit.
	since, changed observedChecksListing
}

// observedChecksRun runs the check at each of the tags' commits in turn, on the
// engine of h, and lists the checks affected by what each commit edited, with
// --since the commit before and with --changed the path in changed.
func observedChecksRun(ctx context.Context, t *testctx.T, h *moduleReadReuse, tags []string, changed map[string]string) map[string]observedChecksStep {
	t.Helper()
	list := func(tag string, flags ...string) observedChecksListing {
		t.Helper()
		run := h.client.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(append([]string{"/bin/dagger", "check", "-l", "-W", h.repo + "@" + h.sha[tag]}, flags...), core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
			})
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		info, err := run.Stderr(ctx)
		require.NoError(t, err)
		t.Logf("dagger check -l -W <%s> %s\n%s\n%s", tag, strings.Join(flags, " "), info, out)
		// The calls a listing makes are not those of the next command.
		h.settle()
		return observedChecksListing{listed: strings.Contains(out, "probe")}
	}

	steps := map[string]observedChecksStep{}
	var recorded []string
	for i, tag := range tags {
		step := observedChecksStep{}
		spans := h.checkOn(tag, "probe", "Observed", "__check_probe")
		step.span = spans["Observed.__check_probe"]
		log, _ := h.callOn("Observed", nil, tag, "runs", "--at="+rand.Text())
		var lines []string
		if log != "" {
			lines = strings.Split(log, "\n")
		}
		require.GreaterOrEqual(t, len(lines), len(recorded), "the log lost lines at %s", tag)
		require.LessOrEqual(t, len(lines), len(recorded)+1, "the body ran twice at %s", tag)
		if step.ran = len(lines) > len(recorded); step.ran {
			step.printed = lines[len(lines)-1]
			// A line is the file the exec read and a number that is new each time it
			// ran.
			step.execRan = len(recorded) == 0 || strings.Fields(step.printed)[1] != strings.Fields(recorded[len(recorded)-1])[1]
		}
		recorded = lines
		t.Logf("%s: body ran %t, exec ran %t, printed %q; the check's call: outcome %s, route %q", tag, step.ran, step.execRan, step.printed,
			step.span.Attrs["dagger.io/cache.outcome"], step.span.Attrs["dagger.io/cache.hit.route"])
		if i > 0 {
			step.since = list(tag, "--since="+h.sha[tags[i-1]])
			step.changed = list(tag, "--changed", changed[tag])
		}
		steps[tag] = step
	}
	return steps
}

// observedChecksSettled runs observedChecksRun on an engine of its own and
// returns once the engine has observed every exec of the check completely. That
// is the premise of the test: the engine keeps no record of an exec that it
// reports as observed incompletely (see observationSink), so the next commit
// runs the exec and lists its check, as it should. Where the engine reports
// one, the run starts again on another engine, with a module of a new nonce, up
// to observationAttempts times. A failed assertion of the run never starts
// again.
func observedChecksSettled(ctx context.Context, t *testctx.T, c *dagger.Client, tags []string, changed map[string]string) (*moduleReadReuse, map[string]observedChecksStep) {
	t.Helper()
	var reported int
	for n := 1; n <= observationAttempts; n++ {
		h := newModuleReadReuse(ctx, t, c, withObservedChecks)
		steps := observedChecksRun(ctx, t, h, tags, changed)
		if reported = h.incomplete(); reported == 0 {
			return h, steps
		}
		t.Logf("attempt %d of %d: the engine observed %d exec(s) incompletely, so the test starts again", n, observationAttempts, reported)
	}
	require.Fail(t, "the engine observed an exec incompletely in every attempt", "%d attempts, the last reported %d", observationAttempts, reported)
	return nil, nil
}

// A check that read an observed directory is answered at another commit of a
// Git workspace as long as what it read there is the same, and the listing of
// the checks a commit affects never leaves out one that read what the commit
// edited.
//
// The commits are: o1 adds the workspace; o2 edits a file outside input, which
// nothing reads; o3 edits input/read, which the exec reads; o4 edits
// input/unread, which the check's directory holds and its exec doesn't read.
// One engine meets the four commits in turn. A second engine meets o1, o3 and
// o4, so it never serves the check at o2, and must run and list o3 and o4 as
// the first does.
//
// At o4 the module's code is the same as at o3, and so is what the exec read, so
// the record of the run at o3 holds, and answers the check without running its
// body. The record is found by a key that leaves out the commit: a run in a Git
// workspace loads the module from Git, and the listing loads it from a directory,
// which has no commit, and where a check's directory differs the listing says
// which of its files the check read only from the record of a run of the check.
// Were the commit in the key, the listing would find no record, and list the
// check at o4 with "no recorded reads are available for this comparison".
func (ChecksAffectedSuite) TestObservedChecksAcrossCommitsOfAGitWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	changed := map[string]string{"o2": "notes/unrelated.md", "o3": "input/read", "o4": "input/unread"}
	executed := func(t *testctx.T, s span) {
		t.Helper()
		require.Equal(t, "executed", s.Attrs["dagger.io/cache.outcome"], s.Name)
	}

	h, steps := observedChecksSettled(ctx, t, c, []string{"o1", "o2", "o3", "o4"}, changed)

	t.Run("the first commit", func(ctx context.Context, t *testctx.T) {
		step := steps["o1"]
		require.True(t, step.ran, "the body ran")
		require.True(t, step.execRan, "its exec ran")
		require.Equal(t, "one", strings.Fields(step.printed)[0])
		h.ranKept(t, step.span)
	})

	t.Run("an edit outside what the check read", func(ctx context.Context, t *testctx.T) {
		step := steps["o2"]
		require.False(t, step.ran, "the body was answered, so it recorded nothing")
		require.False(t, step.execRan, "and its exec did not run")
		h.answeredByReplayedRecord(t, step.span)
		require.False(t, step.since.listed, "--since: the check read nothing that changed")
		require.False(t, step.changed.listed, "--changed: the path is not one it read")
	})

	t.Run("an edit of the file the exec read", func(ctx context.Context, t *testctx.T) {
		step := steps["o3"]
		require.True(t, step.ran, "the body ran")
		require.True(t, step.execRan, "its exec ran again")
		require.Equal(t, "two", strings.Fields(step.printed)[0])
		executed(t, step.span)
		require.True(t, step.since.listed, "--since: the check read the file")
		require.True(t, step.changed.listed, "--changed: the file is one it read")
	})

	t.Run("an edit of a file of the directory that the exec did not read", func(ctx context.Context, t *testctx.T) {
		step := steps["o4"]
		require.False(t, step.ran, "the body was answered by the record of its run at o3: its module's code and what it read of its directory are the same")
		require.False(t, step.execRan, "so its exec did not run")
		// The call is not a hit of the cache: it ran, and its pass is the record's.
		executed(t, step.span)
		require.False(t, step.since.listed, "--since: the check read none of what changed")
		require.False(t, step.changed.listed, "--changed: the path is not one it read")
	})

	t.Run("an engine that served no commit says the same", func(ctx context.Context, t *testctx.T) {
		_, again := observedChecksSettled(ctx, t, c, []string{"o1", "o3", "o4"}, changed)
		for _, tag := range []string{"o3", "o4"} {
			require.Equal(t, steps[tag].ran, again[tag].ran, tag)
			require.Equal(t, steps[tag].execRan, again[tag].execRan, tag)
			require.Equal(t, steps[tag].since, again[tag].since, "%s: --since", tag)
			require.Equal(t, steps[tag].changed, again[tag].changed, "%s: --changed", tag)
		}
	})
}

// besideChecks are the checks of observedBesideChecksModule: probe reads only its
// observed directory, context first reads the module's own files, and the others
// first read what lies beside the module.
var besideChecks = []string{"probe", "served", "context", "ref", "refAgain"}

// besideStep is what one commit of a Git workspace did to the checks of
// observedBesideChecksModule, on an engine: whether each check's body ran, and the
// span of the call of each, which says what the cache decided for it.
type besideStep struct {
	ran  map[string]bool
	span map[string]span
}

// besideChecksRun runs the checks at each commit of h's workspace in turn.
func besideChecksRun(t *testctx.T, h *moduleReadReuse, tags []string) map[string]besideStep {
	t.Helper()
	runsOf := func(lines []string, check string) (n int) {
		for _, line := range lines {
			if strings.HasPrefix(line, check+" ") {
				n++
			}
		}
		return n
	}
	steps := map[string]besideStep{}
	var recorded []string
	for _, tag := range tags {
		step := besideStep{ran: map[string]bool{}, span: map[string]span{}}
		for _, check := range besideChecks {
			step.span[check] = h.checkOn(tag, check, "Observed", "__check_"+check)["Observed.__check_"+check]
		}
		log, _ := h.callOn("Observed", nil, tag, "runs", "--at="+rand.Text())
		var lines []string
		if log != "" {
			lines = strings.Split(log, "\n")
		}
		require.GreaterOrEqual(t, len(lines), len(recorded), "the log lost lines at %s", tag)
		for _, check := range besideChecks {
			ran := runsOf(lines, check) - runsOf(recorded, check)
			require.LessOrEqual(t, ran, 1, "%s's body ran twice at %s", check, tag)
			step.ran[check] = ran == 1
			t.Logf("%s: %s's body ran %t (outcome %s, route %q)", tag, check, step.ran[check],
				step.span[check].Attrs["dagger.io/cache.outcome"], step.span[check].Attrs["dagger.io/cache.hit.route"])
		}
		t.Logf("%s: the checks recorded %q", tag, lines[len(recorded):])
		recorded = lines
		steps[tag] = step
	}
	return steps
}

// A record of a check's run says what the run read of the observed directories
// it was given, and it answers the check at another commit where they hold the
// same files. A check that reads what lies beside its module in the tree it is
// loaded from reads what the commit decides, and the record says nothing of it, so
// the record does not answer the check at a commit that edited what it read.
//
// v2 edits input/unread, which the exec of every check does not read, and the
// module that served serves. The checks that read nothing beside their module,
// probe and context, which reads the module's own files, are answered at v2, by a
// record of their run at v1, which shows that records answer there. The checks that
// serve a module and read the module's Git ref run again, and so does refAgain,
// whose ref is the one that ref made, which the cache answered.
func (ChecksAffectedSuite) TestObservedCheckThatReadsBesideItsModuleRunsAtAnotherCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	var h *moduleReadReuse
	var steps map[string]besideStep
	for n := 1; ; n++ {
		h = newModuleReadReuse(ctx, t, c, withChecksBeside)
		steps = besideChecksRun(t, h, []string{"v1", "v2"})
		reported := h.incomplete()
		if reported == 0 {
			break
		}
		// The engine keeps no record of an exec that it observed incompletely, so
		// no check could be answered at v2 (see observedChecksSettled).
		t.Logf("attempt %d of %d: the engine observed %d exec(s) incompletely, so the test starts again", n, observationAttempts, reported)
		require.Less(t, n, observationAttempts, "the engine observed an exec incompletely in every attempt")
	}

	for _, check := range besideChecks {
		require.True(t, steps["v1"].ran[check], "%s's body ran at v1", check)
	}
	require.False(t, steps["v2"].ran["probe"], "probe's body was answered at v2, as the record of its run at v1 holds for the directory it was given")
	require.False(t, steps["v2"].ran["context"], "context's body was answered at v2: the module's context directory holds the module's own files, which v2 did not edit")
	require.True(t, steps["v2"].ran["served"], "served's body ran at v2: it served a module that v2 edited, which the record of its run at v1 does not hold")
	require.True(t, steps["v2"].ran["ref"], "ref's body ran at v2: it read the commit of the module's Git ref, which is v2's and not v1's")
	require.True(t, steps["v2"].ran["refAgain"], "refAgain's body ran at v2: it read the Git ref that ref's call made, which the cache answered, and it is v2's and not v1's")
}

// A CI checkout is a shallow clone. Its changes are read as those of any
// checkout. --since finds the merge base in the history the clone holds, and
// once the clone is deepened, in the history it gained.
func (ChecksAffectedSuite) TestShallowClone(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// side and main each gain a commit after the base; main's changes the docs.
	shallow := affectedWorkspace(t, c).
		WithExec([]string{"git", "checkout", "-q", "-b", "side"}).
		WithNewFile("README.md", "side").
		WithExec([]string{"git", "commit", "-a", "-m", "side"}).
		WithExec([]string{"git", "checkout", "-q", "main"}).
		WithNewFile("docs/readme.md", "second").
		WithExec([]string{"git", "commit", "-a", "-m", "second"}).
		WithExec([]string{"git", "clone", "-q", "--depth", "1", "--no-single-branch", "file:///work", "/shallow"}).
		WithWorkdir("/shallow").
		WithNewFile("src/a.txt", "changed")

	for _, flag := range []string{"--uncommitted", "--since=HEAD"} {
		out, _ := affectedList(ctx, t, shallow, flag)
		require.Contains(t, out, "verifyApp", flag)
		require.NotContains(t, out, "verifyDocs", flag)
		require.Contains(t, out, "depends on `src/a.txt`", flag)
	}

	// The merge base with side is past where the clone's history is cut.
	out, err := shallow.With(daggerNonNestedExecFail("check", "-l", "--since=origin/side")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "origin/side and HEAD have no common commit in this shallow clone")

	// Read once shallow, then deepened, by one client: the second read finds
	// the merge base in the history the clone gained, and main's commit since.
	out, err = shallow.
		WithEnvVariable("XDG_STATE_HOME", "/tmp").
		WithMountedTemp("/tmp").
		WithExec([]string{"sh", "-c", "dagger check -l --uncommitted >/dev/null && git fetch -q --unshallow && dagger check -l --since=origin/side"}, core.ContainerWithExecOpts{
			DisableDaggerInDagger: true,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	t.Logf("dagger check -l --since=origin/side, deepened\n%s", out)
	require.Contains(t, out, "verifyApp")
	require.Contains(t, out, "verifyDocs")
	require.Contains(t, out, "depends on `docs/readme.md`")
}

// A partial clone has the blobs of the commits it checked out and fetches the
// others from its remote when git needs them. --since and --uncommitted read
// the trees of HEAD and of the merge base, so the engine has the client fetch
// the blobs of those and of nothing else: not those of the history between
// them, which would be downloaded into the user's checkout and packed.
//
// The clone is also a sparse checkout, so the blobs of HEAD's own tree outside
// the directories it checked out are missing too.
func (ChecksAffectedSuite) TestPartialClone(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// main has 30 versions of a file no check reads, and a directory the clone
	// will not check out. feature changes the docs on top of it.
	origin := affectedWorkspace(t, c).
		WithNewFile("vendor/lib/a.txt", "vendor a").
		WithNewFile("vendor/lib/b.txt", "vendor b").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-qm", "vendor"}).
		WithExec([]string{"sh", "-c", `for i in $(seq 1 30); do echo "version $i" > notes.txt; git add notes.txt; git commit -qm "notes $i"; done`}).
		WithExec([]string{"git", "checkout", "-q", "-b", "feature"}).
		WithNewFile("docs/readme.md", "changed").
		WithExec([]string{"git", "commit", "-qam", "docs"}).
		WithExec([]string{"git", "config", "uploadpack.allowFilter", "true"}).
		WithExec([]string{"git", "config", "uploadpack.allowAnySHA1InWant", "true"})

	// In the clone, a commit that only the clone has (its blob is on no
	// remote) and an uncommitted edit. missing counts the blobs of the
	// history the clone lacks, as the client's packing of a whole checkout
	// would fetch them.
	script := `set -eu
git clone -q --filter=blob:none --sparse file:///work /clone
cd /clone
git sparse-checkout set app docs-module src docs
echo local > src/a.txt
git commit -qam unpushed
echo edited > docs/readme.md
missing() { GIT_NO_LAZY_FETCH=1 git rev-list --objects --branches --tags HEAD --missing=print | grep -c '^?' || true; }
before=$(missing)
dagger check -l --since=origin/main > /tmp/since.out 2> /tmp/since.err
afterSince=$(missing)
dagger check -l --uncommitted > /tmp/uncommitted.out 2> /tmp/uncommitted.err
afterUncommitted=$(missing)
echo "== counts"; echo "$before $afterSince $afterUncommitted"
echo "== since info"; cat /tmp/since.err
echo "== since list"; cat /tmp/since.out
echo "== uncommitted info"; cat /tmp/uncommitted.err
echo "== uncommitted list"; cat /tmp/uncommitted.out
`
	out, err := origin.
		WithEnvVariable("XDG_STATE_HOME", "/tmp").
		WithMountedTemp("/tmp").
		WithExec([]string{"sh", "-c", script}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)
	t.Logf("dagger check -l in a partial clone\n%s", out)
	section := func(name string) string {
		_, rest, ok := strings.Cut(out, "== "+name+"\n")
		require.True(t, ok, name)
		body, _, _ := strings.Cut(rest, "\n== ")
		return body
	}

	var before, afterSince, afterUncommitted int
	_, err = fmt.Sscanf(section("counts"), "%d %d %d", &before, &afterSince, &afterUncommitted)
	require.NoError(t, err)
	require.Greater(t, before, 25, "the clone lacks the blobs of the history")
	// The tree of the merge base and the tree of HEAD outside the sparse
	// checkout are fetched: three blobs. Reading the whole history would have
	// left none of the history's blobs missing.
	require.LessOrEqual(t, before-afterSince, 4, "only the blobs of the two trees are fetched")
	require.Greater(t, afterSince, 25, "the blobs of the history between them are not")
	require.Equal(t, afterSince, afterUncommitted, "HEAD's tree is already there")

	// The same answers as from a full clone: the commit only the clone has is
	// read from it, as is the edit, and the commit the remote has.
	require.Contains(t, section("since info"), "2 of 2 checks are affected by 2 changed files")
	since := section("since list")
	require.Contains(t, since, "verifyApp")
	require.Contains(t, since, "verifyDocs")
	require.Contains(t, since, "depends on `src/a.txt`")
	require.Contains(t, since, "depends on `docs/readme.md`")

	require.Contains(t, section("uncommitted info"), "1 of 2 checks are affected by 1 changed file")
	uncommitted := section("uncommitted list")
	require.Contains(t, uncommitted, "verifyDocs")
	require.NotContains(t, uncommitted, "verifyApp")
}

// --since gives the engine the trees of HEAD and of the merge base, and none of
// the history between them (see TestPartialClone). A module that is given the
// repository, or the workspace, may read more of the history than that: the
// tags of the checkout, and the commits before HEAD. Those reads are answered
// from the checkout's whole repository, which the client packs when a module
// first asks, so that the checks affected are those of a complete repository.
//
// The workspace given by a URL is the oracle: its repository is complete.
func (ChecksAffectedSuite) TestHistoryOfScopedRepository(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	tomlOf := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n"
	}
	// A module that is given a repository or a workspace, and exposes what it
	// read of the history: the release tag of the commit HEAD is at, and the
	// commit before it.
	modules := map[string]string{
		"taggedrepo": `type Taggedrepo {
  pub tagged: Boolean!
  new(repo: GitRepository! @defaultPath(path: "/")) {
    self.tagged = repo.commit(repo.head.commit).releaseTag != null
    self
  }
  """Reads a release tag of the pinned commit through the repository."""
  pub verifyRepoTag: Void @check { tagged; null }
}`,
		"taggedws": `type Taggedws {
  pub tagged: Boolean!
  new(ws: Workspace!) {
    self.tagged = ws.git.head.asRepository.commit(ws.git.head.commit).releaseTag != null
    self
  }
  """Reads a release tag of HEAD through the workspace."""
  pub verifyWsTag: Void @check { tagged; null }
}`,
		"histws": `type Histws {
  pub previous: String!
  new(ws: Workspace!) {
    self.previous = ws.git.head.asRepository.ref("HEAD~1").commit
    self
  }
  """Reads the commit before HEAD through the workspace."""
  pub verifyWsPrevious: Void @check { previous; null }
}`,
		"histrepo": `type Histrepo {
  pub previous: String!
  new(repo: GitRepository! @defaultPath(path: "/")) {
    self.previous = repo.ref("HEAD~1").commit
    self
  }
  """Reads the commit before HEAD through the repository."""
  pub verifyRepoPrevious: Void @check { previous; null }
}`,
		// Reads HEAD alone: the trees the engine already has.
		"headrepo": `type Headrepo {
  pub head: String!
  new(repo: GitRepository! @defaultPath(path: "/")) {
    self.head = repo.head.commit
    self
  }
  """Reads HEAD through the repository."""
  pub verifyHead: Void @check { head; null }
}`,
	}
	// feature changes a file on top of main, and HEAD is tagged.
	workspace := func(names ...string) *core.Container {
		toml := "[modules.app]\nsource = \"./app\"\nsettings.greeting = \"hello\"\n\n[modules.docs]\nsource = \"./docs-module\"\n"
		ctr := affectedWorkspace(t, c)
		for _, name := range names {
			toml += "\n[modules." + name + "]\nsource = \"./" + name + "\"\n"
			ctr = ctr.
				WithNewFile(name+"/dagger-module.toml", tomlOf(name)).
				WithNewFile(name+"/main.dang", modules[name])
		}
		return ctr.
			WithNewFile("dagger.toml", toml).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-qm", "modules"}).
			WithExec([]string{"git", "checkout", "-q", "-b", "feature"}).
			WithNewFile("src/a.txt", "changed").
			WithExec([]string{"git", "commit", "-qam", "src"}).
			WithExec([]string{"git", "tag", "v1.0.0"})
	}
	// Every call of the client's git is logged, to tell what it packed.
	logGit := func(ctx context.Context, ctr *core.Container) *core.Container {
		path, err := ctr.EnvVariable(ctx, "PATH")
		require.NoError(t, err)
		return ctr.
			WithNewFile("/shim/git", "#!/bin/sh\necho \"$*\" >> /var/log/git-calls.log\nexec /usr/bin/git \"$@\"\n", core.ContainerWithNewFileOpts{Permissions: 0o755}).
			WithEnvVariable("PATH", "/shim:"+path)
	}
	// packs counts the client's calls of git that pack the whole history of
	// the checkout, and those that pack the trees of a few commits.
	packs := func(ctx context.Context, ctr *core.Container) (history, trees int) {
		calls, err := ctr.WithExec([]string{"cat", "/var/log/git-calls.log"}).Stdout(ctx)
		require.NoError(t, err)
		for _, call := range strings.Split(calls, "\n") {
			// Git's own options may come before the command.
			switch call = " " + call + " "; {
			case strings.Contains(call, " bundle create "):
				history++
			case strings.Contains(call, " pack-objects "):
				trees++
			}
		}
		return history, trees
	}

	t.Run("a module that reads history", func(ctx context.Context, t *testctx.T) {
		names := []string{"taggedrepo", "taggedws", "histrepo", "histws"}
		local := logGit(ctx, workspace(names...)).With(daggerNonNestedExec("check", "-l", "--since=main"))
		localOut, err := local.Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger check -l --since=main\n%s", localOut)

		remote := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, workspace(names...).Directory("/work"), "feature"))
		caller := core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c)).
			WithWorkdir("/caller")
		urlOut, err := caller.With(daggerNonNestedExec("-W", remote+"#feature", "check", "-l", "--since=main")).Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <url> check -l --since=main\n%s", urlOut)

		// The tag and the earlier commit are what the oracle reads.
		for _, check := range []string{"verifyRepoTag", "verifyWsTag", "verifyRepoPrevious", "verifyWsPrevious"} {
			require.Contains(t, urlOut, check)
			require.Contains(t, localOut, check)
		}
		// A module that is given the workspace is built on both sides, and what
		// it read differs between them: that is why the checks are listed, rather
		// than a missing history being read as no change.
		for _, changed := range []string{"field `tagged` of `Query.taggedws` changed", "field `previous` of `Query.histws` changed"} {
			require.Contains(t, urlOut, changed)
			require.Contains(t, localOut, changed)
		}
		require.Equal(t, urlOut, localOut)

		history, trees := packs(ctx, local)
		require.Positive(t, trees, "the trees of HEAD and the merge base are packed first")
		require.Positive(t, history, "and the history when a module reads it")
	})

	t.Run("an abbreviated SHA that the checkout holds twice", func(ctx context.Context, t *testctx.T) {
		// Two commits of the history share their first four digits, and the
		// scoped repository holds only one of them: the base. The checkout says the
		// abbreviation is ambiguous, as the repository read through its URL does,
		// and the scoped storage alone would say it is the base.
		base := affectedWorkspace(t, c).WithExec([]string{"sh", "-c", `set -e
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t
export GIT_AUTHOR_DATE=2024-01-01T00:00:00Z GIT_COMMITTER_DATE=2024-01-01T00:00:00Z
tree=$(git rev-parse 'HEAD^{tree}'); cur=$(git rev-parse HEAD); : > /tmp/seen; i=0
while [ $i -lt 6000 ]; do
  i=$((i+1))
  cur=$(git commit-tree "$tree" -p "$cur" -m "filler $i")
  p=$(echo "$cur" | cut -c1-4)
  if grep -q "^$p " /tmp/seen; then
    git update-ref refs/heads/main "$cur"
    echo "$p"
    exit 0
  fi
  echo "$p $cur" >> /tmp/seen
done
echo "no two commits share four digits" >&2
exit 1`})
		prefix, err := base.Stdout(ctx)
		require.NoError(t, err)
		prefix = strings.TrimSpace(prefix)
		require.Len(t, prefix, 4)

		mod := `type Shortws {
  pub resolved: String!
  new(ws: Workspace!) {
    self.resolved = ws.git.head.asRepository.commit("` + prefix + `").sha
    self
  }
  """Expands an abbreviated SHA through the workspace."""
  pub verifyShort: Void @check { resolved; null }
}`
		ws := base.
			WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\nsettings.greeting = \"hello\"\n\n[modules.docs]\nsource = \"./docs-module\"\n\n[modules.shortws]\nsource = \"./shortws\"\n").
			WithNewFile("shortws/dagger-module.toml", tomlOf("shortws")).
			WithNewFile("shortws/main.dang", mod).
			WithExec([]string{"git", "checkout", "-q", "-b", "feature"}).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-qm", "shortws"})

		// The check that expands the abbreviation is new on the side of HEAD, and
		// it fails there: the listing would say a new check either way.
		localOut, err := logGit(ctx, ws).With(daggerNonNestedExecFail("check", "--since=main")).CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("prefix %s\ndagger check --since=main\n%s", prefix, localOut)

		remote := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, ws.Directory("/work"), "feature"))
		caller := core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c)).
			WithWorkdir("/caller")
		urlOut, err := caller.With(daggerNonNestedExecFail("-W", remote+"#feature", "check", "--since=main")).CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger -W <url> check --since=main\n%s", urlOut)
		require.Contains(t, urlOut, "ambiguous short SHA", "the repository read through its URL")
		require.Contains(t, localOut, "ambiguous short SHA", "the checkout, as its scoped repository would not say")

		// The repository scoped to the base, as the CLI makes it, read directly.
		scoped, err := ws.
			WithExec([]string{"sh", "-c", `set -eu
printf '{ currentWorkspace { git { __repository(commits: ["%s"]) { commit(id: "` + prefix + `") { sha } } } } }' "$(git rev-parse main)" > /short.graphql
dagger query --no-load-module --doc /short.graphql 2>&1 || true`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		t.Logf("the abbreviation, in the repository scoped to the base\n%s", scoped)
		require.Contains(t, scoped, "ambiguous short SHA", "the scoped repository holds the base alone")
	})

	t.Run("a clone deepened between two checks", func(ctx context.Context, t *testctx.T) {
		// A module counts the commits of the history of HEAD, and its check fails
		// when there are fewer than three. The clone is shallow when it is checked
		// first and deepened when it is checked again, with the same HEAD, branch
		// and remotes, and nothing else edited: what the module reads is what the
		// clone holds at the time, and not what the first check read of the same
		// commit. Each check is a session of its own, whose results are gone with
		// it: this is the outcome a user sees, and the next test is what keeps a
		// session from sharing a read of the history across the deepening.
		const depthws = `type Depthws {
  pub depth: Int!
  new(ws: Workspace!) {
    self.depth = ws.git.head.log(limit: 3).{{sha}}.length
    self
  }
  """Fails when the history of HEAD holds fewer than three commits."""
  pub verifyDepth: Void @check {
    if (depth < 3) { raise "the history holds fewer than three commits" }
    null
  }
}`
		// The module is new in the commit of HEAD, so that --since checks it
		// there, and the clone is cut at the commit before it.
		clone := affectedWorkspace(t, c).
			WithNewFile("README.md", "second").
			WithExec([]string{"git", "commit", "-qam", "second"}).
			WithNewFile("README.md", "third").
			WithExec([]string{"git", "commit", "-qam", "third"}).
			WithExec([]string{"git", "clone", "-q", "--depth", "1", "file:///work", "/shallow"}).
			WithWorkdir("/shallow").
			WithExec([]string{"sh", "-c", `printf '\n[modules.depthws]\nsource = "./depthws"\n' >> dagger.toml`}).
			WithNewFile("depthws/dagger-module.toml", tomlOf("depthws")).
			WithNewFile("depthws/main.dang", depthws).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-qm", "depthws"})
		script := `set -u
dagger check --since=HEAD~1 > /tmp/shallow.out 2>&1; echo "exit $?" >> /tmp/shallow.out
git fetch -q --unshallow
dagger check --since=HEAD~1 > /tmp/deepened.out 2>&1; echo "exit $?" >> /tmp/deepened.out
for state in shallow deepened; do echo "== $state"; cat "/tmp/$state.out"; done
`
		out, err := clone.
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec([]string{"sh", "-c", script}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger check --since=HEAD~1, before and after git fetch --unshallow\n%s", out)
		state := func(name string) string {
			_, rest, ok := strings.Cut(out, "== "+name+"\n")
			require.True(t, ok, name)
			body, _, _ := strings.Cut(rest, "\n== ")
			return body
		}
		require.Contains(t, state("shallow"), "the history holds fewer than three commits", "the clone holds HEAD and the commit before it")
		require.Contains(t, state("shallow"), "exit 1")
		require.NotContains(t, state("deepened"), "the history holds fewer than three commits", "the check after it finds the commits before")
		require.Contains(t, state("deepened"), "exit 0")
	})

	t.Run("a clone deepened between two reads of a session", func(ctx context.Context, t *testctx.T) {
		// The results of a session are kept while it lives, and the checkout of
		// the session is deepened while it does, with the same HEAD, branch and
		// remotes: the log that the second read finds is that of the clone as it
		// is, and not the first read's, which the same ref would be shared with
		// if the history of the checkout were not part of what identifies it. The
		// log is read as the workspace of HEAD gives it, which is how --since reads
		// the side of a commit.
		clone := affectedWorkspace(t, c).
			WithNewFile("README.md", "second").
			WithExec([]string{"git", "commit", "-qam", "second"}).
			WithExec([]string{"git", "clone", "-q", "--depth", "1", "file:///work", "/shallow"}).
			WithWorkdir("/shallow").
			WithNewFile("/log.graphql", `{ currentWorkspace { git { __repository(commits: []) { head { asWorkspace { git { head { log(limit: 2) { sha } } } } } } } } }`).
			WithNewFile("/session.sh", `set -eu
dagger query --no-load-module --doc /log.graphql > /tmp/shallow.json
git fetch -q --unshallow
dagger query --no-load-module --doc /log.graphql > /tmp/deepened.json
`)
		out, err := clone.
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec([]string{"sh", "-c", `set -eu
dagger run sh /session.sh
for state in shallow deepened; do echo "== $state"; cat "/tmp/$state.json"; done
`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		t.Logf("the log of HEAD, before and after git fetch --unshallow, in one session\n%s", out)
		commits := func(name string) int {
			_, rest, ok := strings.Cut(out, "== "+name+"\n")
			require.True(t, ok, name)
			body, _, _ := strings.Cut(rest, "\n== ")
			return strings.Count(body, `"sha"`)
		}
		require.Equal(t, 1, commits("shallow"), "a clone of depth 1 holds HEAD alone")
		require.Equal(t, 2, commits("deepened"), "the read after it finds the commit before")
	})

	t.Run("a HEAD replaced between two reads of a session", func(ctx context.Context, t *testctx.T) {
		// The workspace of a commit is the same whichever commit HEAD is at, so
		// that it is shared when HEAD moves. One session reads the history of main
		// through it, first without reading any history, and then after HEAD was
		// replaced: the commit it was at is in no branch, so the checkout no longer
		// has it. Nothing the second read asks for is gone, and it is answered. A
		// read of the commit that is gone is an error, and not a commit with no
		// release tag.
		clone := affectedWorkspace(t, c).
			WithNewFile("README.md", "second").
			WithExec([]string{"git", "commit", "-qam", "second"}).
			WithExec([]string{"git", "tag", "v1.0.0"}).
			WithExec([]string{"git", "checkout", "-q", "-b", "feature"}).
			WithNewFile("src/a.txt", "changed").
			WithExec([]string{"git", "commit", "-qam", "feature"}).
			WithNewFile("/session.sh", `set -eu
base=$(git rev-parse main)
replaced=$(git rev-parse HEAD)
read_workspace() {
  printf '{ currentWorkspace { git { __repository(commits: ["%s"]) { ref(name: "%s") { asWorkspace { git { head { %s } } } } } } } }' "$1" "$1" "$2" > /query.graphql
  dagger query --no-load-module --doc /query.graphql
}
read_workspace "$base" 'commit' > /tmp/before.json 2> /tmp/before.err
git commit -q --amend -m "feature, replaced"
read_workspace "$base" 'log(limit: 2) { sha }' > /tmp/after.json 2> /tmp/after.err || echo "exit $?" >> /tmp/after.err
read_workspace "$replaced" 'targetCommit { ancestorReleaseTag { name } }' > /tmp/tag.json 2> /tmp/tag.err || echo "exit $?" >> /tmp/tag.err
`)
		out, err := clone.
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec([]string{"sh", "-c", `set -eu
dagger run sh /session.sh
for state in before after tag; do echo "== $state"; cat "/tmp/$state.json" "/tmp/$state.err"; done
`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		t.Logf("main, before and after HEAD was replaced, in one session\n%s", out)
		state := func(name string) string {
			_, rest, ok := strings.Cut(out, "== "+name+"\n")
			require.True(t, ok, name)
			body, _, _ := strings.Cut(rest, "\n== ")
			return body
		}
		require.Equal(t, 2, strings.Count(state("after"), `"sha"`), "the log of main, from the checkout that has it")
		require.Contains(t, state("tag"), "the checkout does not hold commit", "the commit that was replaced")
		require.NotContains(t, state("tag"), `"ancestorReleaseTag":`, "no answer for it")
	})

	t.Run("no module reads history", func(ctx context.Context, t *testctx.T) {
		local := logGit(ctx, workspace("headrepo")).With(daggerNonNestedExec("check", "-l", "--since=main"))
		out, err := local.Stdout(ctx)
		require.NoError(t, err)
		t.Logf("dagger check -l --since=main\n%s", out)
		require.Contains(t, out, "verifyHead")

		history, trees := packs(ctx, local)
		require.Positive(t, trees)
		require.Zero(t, history, "the history of the checkout is not packed when no module reads it")
	})
}

// An engine without Artifacts.changes is compared by the CLI itself.
func (ChecksAffectedSuite) TestOlderEngine(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// A client of v1.0.0 is served the schema of that version.
	base := affectedWorkspace(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", "v1.0.0").
		WithNewFile("src/a.txt", "changed")
	out, info := affectedList(ctx, t, base, "--uncommitted")
	require.Contains(t, out, "verifyApp")
	require.NotContains(t, out, "verifyDocs")
	require.Contains(t, out, "depends on `src/a.txt`")
	require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")

	run, err := base.With(daggerNonNestedExec("--progress=report", "check", "--since=main")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Regexp(t, `verifyApp.*OK`, run)
	require.NotContains(t, run, "verifyDocs")
}

// With scale-out a check's object is made on a cloud engine, so a change has
// nothing to compare: the command says so, whichever way scale-out was asked for.
func (ChecksAffectedSuite) TestScaleOutIsRefused(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := affectedWorkspace(t, c).WithNewFile("src/a.txt", "changed")
	for _, flag := range []string{"--uncommitted", "--since=main", "--changed=src/a.txt"} {
		out, err := base.With(daggerNonNestedExecFail("check", "-l", "--scale-out", flag)).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, strings.SplitN(flag, "=", 2)[0]+" cannot be used with scale-out", flag)
	}
	out, err := base.WithEnvVariable("_EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT", "1").
		With(daggerNonNestedExecFail("check", "-l", "--uncommitted")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "--uncommitted cannot be used with scale-out", "the environment turns it on as the flag does")
}

// --changed asks what would be affected if the paths changed: the checks of the
// workspace as it is are compared with those of a copy without them.
func (ChecksAffectedSuite) TestChanged(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := affectedWorkspace(t, c)

	t.Run("the whole workspace", func(ctx context.Context, t *testctx.T) {
		// Every check is a check of the workspace it is in.
		out, info := affectedList(ctx, t, base, "--changed", ".")
		require.Contains(t, out, "verifyApp")
		require.Contains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `./`")
		require.Contains(t, info, "2 of 2 checks are affected by 1 named path")
	})

	t.Run("a check that takes the workspace", func(ctx context.Context, t *testctx.T) {
		// The workspaces of the two sides are made by other calls than each
		// other. The reason says that the check takes the workspace, not which
		// calls made it.
		whole := base.
			WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.whole]
source = "./whole"
`).
			WithNewFile("whole/dagger-module.toml", "name = \"whole\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("whole/main.dang", `type Whole {
  """Reads the workspace it is given."""
  pub verifyWhole(ws: Workspace!): Void @check { ws.file("README.md").contents; null }
}`).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "whole"})
		out, _ := affectedList(ctx, t, whole, "--changed", "docs")
		require.Contains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `docs/`")
		require.Contains(t, out, "verifyWhole")
		require.Contains(t, out, "takes the whole workspace")
		require.NotContains(t, out, "verifyApp")
		require.NotContains(t, out, "instead of")
	})

	t.Run("a file", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base, "--changed", "src/a.txt")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
		require.Contains(t, out, "depends on `src/a.txt`")
		require.Contains(t, info, "1 of 2 checks are affected by 1 named path")
		require.NotContains(t, info, "Git ignores")
	})

	t.Run("a directory", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base, "--changed", "docs")
		require.Contains(t, out, "verifyDocs")
		require.NotContains(t, out, "verifyApp")
	})

	t.Run("two paths", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base, "--changed", "src/a.txt", "--changed", "docs/readme.md")
		require.Contains(t, out, "verifyApp")
		require.Contains(t, out, "verifyDocs")
	})

	t.Run("a path no check reads", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base, "--changed", "README.md")
		require.NotContains(t, out, "verify")
		require.Contains(t, info, "0 of 2 checks are affected by 1 named path")
	})

	t.Run("a path the workspace cannot load without", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base, "--changed", "dagger.toml")
		require.Regexp(t, `verifyApp.*depends on `+"`dagger.toml`", out)
		require.Regexp(t, `verifyDocs.*depends on `+"`dagger.toml`", out)
		require.Contains(t, info, "2 of 2 checks are affected by 1 named path")
	})

	t.Run("relative to the current directory", func(ctx context.Context, t *testctx.T) {
		out, _ := affectedList(ctx, t, base.WithWorkdir("/work/src"), "--changed", "a.txt")
		require.Contains(t, out, "verifyApp")
		require.NotContains(t, out, "verifyDocs")
	})

	t.Run("a path that is not there", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerNonNestedExecFail("check", "-l", "--changed", "src/missing.txt")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "src/missing.txt")
		require.Contains(t, out, "no such file or directory")
	})

	t.Run("run only what is affected", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerNonNestedExec("--progress=report", "check", "--changed", "docs")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `verifyDocs.*OK`, out)
		require.NotContains(t, out, "verifyApp")
	})
}

// heldWorkspace is the workspace of affectedWorkspace with modules whose
// constructors are given the Workspace and keep what they read from it, as the
// modules of a repository do: reader keeps the markdown files, and site's pages,
// a collection, each keep its pages. whole's check takes the workspace itself.
func heldWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	module := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n"
	}
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.reader]
source = "./reader"

[modules.whole]
source = "./whole"

[modules.site]
source = "./site"
`).
		WithNewFile("reader/dagger-module.toml", module("reader")).
		WithNewFile("reader/main.dang", `type Reader {
  pub inputs: Directory!
  new(ws: Workspace!) {
    self.inputs = ws.directory("/", include: ["**/*.md"])
    self
  }
  """Reads the markdown files of the workspace."""
  pub verifyReader: Void @check { inputs.file("README.md").contents; null }
}`).
		WithNewFile("whole/dagger-module.toml", module("whole")).
		WithNewFile("whole/main.dang", `type Whole {
  """Takes the workspace itself."""
  pub verifyWhole(ws: Workspace!): Void @check { ws.file("README.md").contents; null }
}`).
		WithNewFile("site/dagger-module.toml", module("site")).
		WithNewFile("site/main.dang", `type Site {
  pub inputs: Directory!
  new(ws: Workspace!) {
    self.inputs = ws.directory("/", include: ["pages/*.md"])
    self
  }
  pages: Pages! { Pages(names: ["a", "b"], inputs: inputs) }
}
type Pages @collection {
  pub names: [String!]! @keys
  pub inputs: Directory!
  item(name: String!): Page! @get { Page(name: name, inputs: inputs) }
}
type Page {
  pub name: String!
  pub inputs: Directory!
  """Reads a page."""
  pub verifyPage: Void @check { inputs.file("pages/" + name + ".md").contents; null }
}`).
		WithNewFile("pages/a.md", "a").
		WithNewFile("pages/b.md", "b").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "held"})
}

// rowOf is the line of a listing that names a check.
func rowOf(t testing.TB, out, check string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, check) {
			return line
		}
	}
	t.Fatalf("no row for %s in:\n%s", check, out)
	return ""
}

// A module whose constructor is given the workspace and keeps what it reads is
// told by what it keeps: the files, not the workspace, which differs for every
// pair of copies. What takes the workspace itself says so.
func (ChecksAffectedSuite) TestHeldFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	held := heldWorkspace(t, c)

	for _, tc := range []struct {
		name  string
		flags []string
		edit  func(*core.Container) *core.Container
	}{
		{"uncommitted", []string{"--uncommitted"}, func(ctr *core.Container) *core.Container {
			return ctr.WithNewFile("README.md", "edited")
		}},
		{"changed", []string{"--changed", "README.md"}, func(ctr *core.Container) *core.Container { return ctr }},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			edited := tc.edit(held)
			// The second listing is the same, in a session of its own on the same
			// engine, where what the first made is in the cache.
			var first string
			for i := range 2 {
				out, _ := affectedList(ctx, t, edited, tc.flags...)
				// What the module kept is what the reason names: the workspace it was
				// made from is not a second reason.
				reader := rowOf(t, out, "verifyReader")
				require.Contains(t, reader, "depends on `README.md`", i)
				require.NotContains(t, reader, "whole workspace", i)
				require.Contains(t, rowOf(t, out, "verifyWhole"), "takes the whole workspace", i)
				require.NotContains(t, out, "verifyApp", i)
				require.NotContains(t, out, "verifyDocs", i)
				require.NotContains(t, out, "verifyPage", i)
				require.NotContains(t, out, "instead of", i)
				if i == 0 {
					first = out
				} else {
					require.Equal(t, first, out)
				}
			}
		})
	}

	t.Run("a collection", func(ctx context.Context, t *testctx.T) {
		// Each page of the collection holds the pages, and the reason names the one
		// that changed.
		out, _ := affectedList(ctx, t, held.WithNewFile("pages/a.md", "edited"), "--uncommitted")
		page := rowOf(t, out, "verifyPage")
		require.Contains(t, page, "depends on `pages/a.md`")
		require.NotContains(t, page, "whole workspace")
		require.NotContains(t, out, "verifyApp")
		require.NotContains(t, out, "instead of")

		// The page is looked up in the live workspace by its key, and runs
		// there, beside checks that are in no collection.
		run, err := held.WithNewFile("pages/a.md", "edited").
			With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger check --uncommitted\n%s", run)
		require.Regexp(t, `site-page=a.*OK`, run)
		require.Regexp(t, `verifyReader.*OK`, run)
		require.NotContains(t, run, "verifyApp")
	})
}

// shelvesWorkspace is affectedWorkspace with a module whose collection of books
// holds one directory of pages for all of them, and whose books each keep only
// their own: a book has a check, and so does the chapter it keeps in a field,
// which keeps only the chapter's pages.
// Each check records its runs, in a cache volume of the test's own. The pages
// are a filtered read, which an edited workspace tells by its files too.
// The module declares engineVersion, and bookArgs is the arguments of a book's
// check, in Dang.
func shelvesWorkspace(t testing.TB, c *dagger.Client, engineVersion, bookArgs string) *core.Container {
	t.Helper()
	nonce := rand.Text()
	record := func(line string) string {
		return fmt.Sprintf(`container.from(%q).
      withMountedCache("/runs", cacheVolume(%q)).
      withEnvVariable("AT", currentTimestamp).
      withExec(["sh", "-c", "echo " + %s + " >> /runs/log"]).
      sync`, alpineImage, "shelves-"+nonce, line)
	}
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.shelves]
source = "./shelves-module"
`).
		WithNewFile("shelves-module/dagger-module.toml", "name = \"shelves\"\nengineVersion = \""+engineVersion+"\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("shelves-module/main.dang", `type Shelves {
  books(ws: Workspace!): Books! { Books(names: ["a", "b"], pages: ws.directory("books", include: ["**"])) }
  """A collection the books are not in."""
  notes: Notes! { Notes(names: ["n"]) }
  """Lists the checks that ran, one line each time."""
  runs(at: String!): String! {
    container.from("`+alpineImage+`").
      withMountedCache("/runs", cacheVolume("shelves-`+nonce+`")).
      withEnvVariable("AT", at).
      withExec(["sh", "-c", "sort /runs/log"]).
      stdout
  }
}
type Notes @collection {
  pub names: [String!]! @keys
  note(name: String!): Note! @get { Note(name: name) }
}
type Note {
  pub name: String!
}
type Books @collection {
  pub names: [String!]! @keys
  pub pages: Directory!
  book(name: String!): Book! @get {
    Book(name: name, pages: pages.directory(name), chapter: Chapter(name: name, pages: pages.directory(name + "/chapter")))
  }
}
type Book {
  pub name: String!
  pub pages: Directory!
  pub chapter: Chapter!
  """Reads a book."""
  pub verifyBook`+bookArgs+`: Void @check {
    pages.file("page.md").contents
    `+record(`"book-" + name`)+`
    null
  }
}
type Chapter {
  pub name: String!
  pub pages: Directory!
  """Reads a chapter."""
  pub verifyChapter: Void @check {
    pages.file("page.md").contents
    `+record(`"chapter-" + name`)+`
    null
  }
}`).
		WithNewFile("books/a/page.md", "a").
		WithNewFile("books/a/chapter/page.md", "a1").
		WithNewFile("books/b/page.md", "b").
		WithNewFile("books/b/chapter/page.md", "b1").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "shelves"})
}

// A collection's item, and an object the item keeps, are told by what they hold:
// an edit affects the checks of those that hold what it edits, not another
// item's, nor those of a kept object that holds none of it, and only the
// affected checks run again.
func (ChecksAffectedSuite) TestItemsKeyedByContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := shelvesWorkspace(t, c, "v1.0.0-beta.22", "")
	chapterEdited := base.WithNewFile("books/a/chapter/page.md", "edited")
	bookEdited := base.WithNewFile("books/a/page.md", "edited")

	// The book keeps its chapter's pages too, so both of its checks are
	// affected by an edit of those, and neither of the other book's.
	out, info := affectedList(ctx, t, chapterEdited, "--uncommitted", "--shelves-book=a", "--shelves-book=b")
	require.Contains(t, info, "2 of 4 checks are affected by 1 changed file")
	require.Contains(t, out, "shelves-book=a")
	require.NotContains(t, out, "shelves-book=b")

	// The chapter keeps nothing of the book's own page. Without picks, the
	// same holds.
	for _, picks := range [][]string{{"--shelves-book=a", "--shelves-book=b"}, nil} {
		out, info = affectedList(ctx, t, bookEdited, append([]string{"--uncommitted"}, picks...)...)
		require.Contains(t, info, "1 of 4 checks are affected by 1 changed file")
		require.NotContains(t, out, "chapter.verifyChapter")
		require.NotContains(t, out, "shelves-book=b")
	}

	checkShelves(ctx, t, base)
	require.Equal(t, []string{"book-a", "book-b", "chapter-a", "chapter-b"}, shelvesRuns(ctx, t, base))
	checkShelves(ctx, t, bookEdited)
	require.Equal(t, []string{"book-a", "book-a", "book-b", "chapter-a", "chapter-b"}, shelvesRuns(ctx, t, base))
}

// A listing plans checks in the engine's copy of the commit, which has no file
// Git ignores. A check run after it reads the checkout's files, those too.
func (ChecksAffectedSuite) TestCheckAfterListing(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	toml := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"v1.0.0-beta.22\"\n[runtime]\nsource = \"dang\"\n"
	}
	base := affectedWorkspace(t, c).
		WithNewFile("dagger.toml", "[modules.reader]\nsource = \"./reader-module\"\n").
		WithNewFile("stamp-module/dagger-module.toml", toml("stamp")).
		WithNewFile("stamp-module/main.dang", `type Stamp {
  pub read(config: File! @defaultPath(path: "/config.log")): String! { config.contents }
}`).
		WithNewFile("reader-module/dagger-module.toml", toml("reader")+"[[dependencies]]\nname = \"stamp\"\nsource = \"../stamp-module\"\n").
		WithNewFile("reader-module/main.dang", `type Reader {
  """Reads a file Git ignores, through a dependency's default."""
  pub verify: Void @check {
    container.from("`+alpineImage+`").withExec(["test", stamp.read, "=", "live"]).sync
    null
  }
}`).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "reader"}).
		WithNewFile("config.log", "live")

	affectedList(ctx, t, base.WithNewFile("README.md", "edited"), "--uncommitted")
	out, err := base.
		WithExec([]string{"git", "commit", "--allow-empty", "-m", "moved"}).
		With(daggerNonNestedExec("--progress=report", "check")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	t.Logf("dagger check\n%s", out)
}

// checkShelves runs every check of a shelvesWorkspace.
func checkShelves(ctx context.Context, t *testctx.T, ctr *core.Container) {
	t.Helper()
	out, err := ctr.
		WithEnvVariable("CACHE_BUST", rand.Text()).
		With(daggerNonNestedExec("--progress=report", "check")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	t.Logf("dagger check\n%s", out)
}

// shelvesRuns is the checks of a shelvesWorkspace that have run, one for each
// time.
func shelvesRuns(ctx context.Context, t *testctx.T, ctr *core.Container) []string {
	t.Helper()
	out, err := ctr.
		WithEnvVariable("CACHE_BUST", rand.Text()).
		With(daggerNonNestedExec("call", "shelves", "runs", "--at="+rand.Text())).
		Stdout(ctx)
	require.NoError(t, err)
	return strings.Fields(out)
}

// The collection a check takes as @batch is no part of what tells its run: an
// edit of what one item holds changes the collection every check takes, and
// runs only that item's checks again.
func (ChecksAffectedSuite) TestBatchArgument(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := shelvesWorkspace(t, c, "v1.0.2", "(books: Books! @batch)")

	checkShelves(ctx, t, base)
	require.Equal(t, []string{"book-a", "book-b", "chapter-a", "chapter-b"}, shelvesRuns(ctx, t, base))
	checkShelves(ctx, t, base.WithNewFile("books/a/page.md", "edited"))
	require.Equal(t, []string{"book-a", "book-a", "book-b", "chapter-a", "chapter-b"}, shelvesRuns(ctx, t, base))

	// Any other argument is part of what tells a run, so it takes no @batch,
	// and neither does a collection the check is not in.
	for _, tc := range []struct{ args, err string }{
		{"(title: String! @batch)", "@batch is only for a check's required argument of a collection"},
		{"(notes: Notes! @batch)", "@batch takes a collection that encloses the check"},
	} {
		out, err := shelvesWorkspace(t, c, "v1.0.2", tc.args).
			With(daggerNonNestedExecFail("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, tc.err)
	}
	// Nor is it enough that the check's object is reached nowhere else: here it
	// takes a name to reach at all, so Notes does not enclose it.
	out, err := shelvesWorkspace(t, c, "v1.0.2", "").
		WithNewFile("shelves-module/main.dang", `type Shelves {
  book(title: String!): Book! { Book(name: title) }
  notes: Notes! { Notes(names: ["n"]) }
}
type Notes @collection {
  pub names: [String!]! @keys
  note(name: String!): Note! @get { Note(name: name) }
}
type Note {
  pub name: String!
}
type Book {
  pub name: String!
  """Reads a book."""
  pub verifyBook(notes: Notes! @batch): Void @check { null }
}`).
		With(daggerNonNestedExecFail("--progress=report", "check")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "Book is not reached through Notes")
}

// groupedWorkspace is affectedWorkspace with a module that has a collection of
// groups. The check under a group reads the note of that group and no other. The
// module is given the Workspace and keeps none of it, so any edit changes how
// the collection is made, whether or not a check reads what was edited.
func groupedWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.notes]
source = "./notes-module"
`).
		WithNewFile("notes-module/dagger-module.toml", "name = \"notes\"\nengineVersion = \"v1.0.0-beta.22\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("notes-module/main.dang", `type Notes {
  new(ws: Workspace!) { self }
  groups: Groups! { Groups(names: ["a", "b", "c"]) }
}
type Groups @collection {
  pub names: [String!]! @keys
  group(name: String!): Group! @get { Group(name: name) }
}
type Group {
  pub name: String!
  note(ws: Workspace!): Note! { Note(name: name, inputs: ws.directory("/", include: ["notes/" + name + ".md"])) }
}
type Note {
  pub name: String!
  pub inputs: Directory!
  """Reads a note."""
  pub verify: Void @check { inputs.file("notes/" + name + ".md").contents; null }
}`).
		WithNewFile("notes/a.md", "a").
		WithNewFile("notes/b.md", "b").
		WithNewFile("notes/c.md", "c").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "notes"})
}

// Checks picked by a collection key are affected by what they read, as they are
// when they are listed with the rest.
func (ChecksAffectedSuite) TestPickedByKey(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := groupedWorkspace(t, c)
	flags := []string{"--uncommitted", "--notes-group=a", "--notes-group=b"}

	t.Run("an edit no picked check reads", func(ctx context.Context, t *testctx.T) {
		// The note that is edited is that of a group that is not picked.
		edited := base.WithNewFile("notes/c.md", "edited")
		out, info := affectedList(ctx, t, edited, flags...)
		require.NotContains(t, out, "verify")
		require.Contains(t, info, "0 of 2 checks are affected by 1 changed file")

		// The same two checks, picked by the query of an address.
		out, info = affectedList(ctx, t, edited, "--uncommitted", "dag://?notes-group=a&notes-group=b")
		require.NotContains(t, out, "verify")
		require.Contains(t, info, "0 of 2 checks are affected by 1 changed file")
	})

	t.Run("an edit one picked check reads", func(ctx context.Context, t *testctx.T) {
		edited := base.WithNewFile("notes/a.md", "edited")
		out, info := affectedList(ctx, t, edited, flags...)
		require.Contains(t, info, "1 of 2 checks are affected by 1 changed file")
		require.Contains(t, rowOf(t, out, "notes-group=a"), "depends on `notes/a.md`")
		require.NotContains(t, out, "notes-group=b")

		// The one that is affected runs, and the other does not.
		run, err := edited.
			With(daggerNonNestedExec(append([]string{"--progress=report", "check"}, flags...)...)).
			CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger check %s\n%s", strings.Join(flags, " "), run)
		require.Contains(t, run, "1 of 2 checks are affected by 1 changed file")
		require.Regexp(t, `notes-group=a.*OK`, run)
		require.NotContains(t, run, "notes-group=b")
	})
}

// nestedPagesModule has pages in a collection of their own and under each owner,
// so that a check of a page may have no owner. One page's key holds what an
// address escapes. The pages under an owner are those of the owner's directory,
// and the others are those above it.
const nestedPagesModule = `type Site {
  owners: Owners! { Owners(names: ["north", "south"]) }
  pages(ws: Workspace!): Pages! {
    Pages(names: ["p", "x=y&z #?"], dir: "pages/", inputs: ws.directory("/", include: ["pages/*.md"]))
  }
}
type Owners @collection {
  pub names: [String!]! @keys
  owner(name: String!): Owner! @get { Owner(name: name) }
}
type Owner {
  pub name: String!
  pages(ws: Workspace!): Pages! {
    Pages(names: ["p"], dir: "pages/" + name + "/", inputs: ws.directory("/", include: ["pages/" + name + "/*.md"]))
  }
}
type Pages @collection {
  pub names: [String!]! @keys
  pub dir: String!
  pub inputs: Directory!
  page(name: String!): Page! @get { Page(name: name, dir: dir, inputs: inputs) }
}
type Page {
  pub name: String!
  pub dir: String!
  pub inputs: Directory!
  """Reads a page."""
  pub verify: Void @check { inputs.file(dir + name + ".md").contents; null }
}
`

// The dimension keys of the checks that are listed and run for a change are
// read from their addresses: of nested collections, of a check with no key in
// one of them, and of a key that an address escapes.
func (ChecksAffectedSuite) TestKeysOfNestedCollections(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.site]
source = "./site-module"
`).
		WithNewFile("site-module/dagger-module.toml", "name = \"site\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("site-module/main.dang", nestedPagesModule).
		WithNewFile("pages/p.md", "p").
		WithNewFile("pages/x=y&z #?.md", "odd").
		WithNewFile("pages/north/p.md", "north").
		WithNewFile("pages/south/p.md", "south").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "pages"})

	// A listing has a column for each dimension whose keys tell its rows apart.
	// A row with no key in one starts with that column's padding.
	t.Run("every check", func(ctx context.Context, t *testctx.T) {
		// An edit of the module's code affects all of its checks, which then run
		// from a list of the whole live workspace.
		edited := base.WithNewFile("site-module/main.dang", nestedPagesModule+"# edited\n")
		out, info := affectedList(ctx, t, edited, "--uncommitted")
		require.Contains(t, info, "4 of 4 checks are affected by 1 changed file")
		for _, row := range []string{
			`(?m)^north +p +Reads a page\.`,
			`(?m)^south +p +Reads a page\.`,
			`(?m)^ +p +Reads a page\.`,
			`(?m)^ +x=y&z #\? +Reads a page\.`,
		} {
			require.Regexp(t, row, out)
		}

		run, err := edited.
			With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger check --uncommitted\n%s", run)
		require.Regexp(t, `owner=north.*OK`, run)
		require.Regexp(t, `owner=south.*OK`, run)
		require.Regexp(t, `page="x=y&z #\?".*OK`, run)
	})

	t.Run("some of them", func(ctx context.Context, t *testctx.T) {
		// The affected ones are looked up by their keys in the live workspace.
		edited := base.
			WithNewFile("pages/north/p.md", "edited").
			WithNewFile("pages/x=y&z #?.md", "edited")
		out, info := affectedList(ctx, t, edited, "--uncommitted")
		require.Contains(t, info, "3 of 4 checks are affected by 2 changed files")
		for _, row := range []string{
			`(?m)^north +p +Reads a page\.`,
			`(?m)^ +p +Reads a page\.`,
			`(?m)^ +x=y&z #\? +Reads a page\.`,
		} {
			require.Regexp(t, row, out)
		}
		require.NotContains(t, out, "south")

		run, err := edited.
			With(daggerNonNestedExec("--progress=report", "check", "--uncommitted")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger check --uncommitted\n%s", run)
		require.Regexp(t, `owner=north.*OK`, run)
		require.Regexp(t, `page="x=y&z #\?".*OK`, run)
		require.NotContains(t, run, "owner=south")
	})
}

// olderCollectionWorkspace contains checks on a collection and its items.
func olderCollectionWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.notes]
source = "./notes-module"
`).
		WithNewFile("notes-module/dagger-module.toml", "name = \"notes\"\nengineVersion = \"v1.0.0-beta.21\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("notes-module/main.dang", `type Notes {
  pub inputs: Directory!
  new(ws: Workspace!) {
    self.inputs = ws.directory("/", include: ["notes/*.md"])
    self
  }
  entries: Entries! { Entries(names: ["a", "b", "c"], inputs: inputs) }
}
type Entries @collection {
  pub names: [String!]! @keys
  pub inputs: Directory!
  entry(name: String!): Entry! @get { Entry(name: name, inputs: inputs) }
  """Reads the notes."""
  pub verify: Void @check { null }
}
type Entry {
  pub name: String!
  pub inputs: Directory!
  """Reads a note."""
  pub verify: Void @check { inputs.file("notes/" + name + ".md").contents; null }
}`).
		WithNewFile("notes/a.md", "a").
		WithNewFile("notes/b.md", "b").
		WithNewFile("notes/c.md", "c").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "notes"})
}

// Checks picked by key retain their own rows even in an older module.
func (ChecksAffectedSuite) TestPickedItemsInOlderModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	edited := olderCollectionWorkspace(t, c).WithNewFile("notes/a.md", "edited")

	out, info := affectedList(ctx, t, edited, "--uncommitted", "--notes-entry=a", "--notes-entry=b")
	require.Contains(t, info, "2 of 2 checks are affected by 1 changed file")
	require.Contains(t, rowOf(t, out, "notes-entry=a"), "depends on `notes/a.md`")
	require.Contains(t, rowOf(t, out, "notes-entry=b"), "depends on `notes/a.md`")
	require.NotContains(t, out, "notes-entry=c")
}

// ownedWorkspace is affectedWorkspace with a module whose collections nest, as
// those of the Go module do. The collection of owners is made from the files of
// owners/. Each owner has a collection of pages, made by a function that takes
// the Workspace, and each page keeps its owner in a private field. The pages
// are kept in a field of the collection, which the engine identifies by what it
// holds, so the owner of a page is identified by its fields, and not by the
// calls that made it, which have the collection of owners as their receiver.
func ownedWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.site]
source = "./site-module"
`).
		WithNewFile("site-module/dagger-module.toml", "name = \"site\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("site-module/main.dang", `type Site {
  owners(ws: Workspace!): Owners! { Owners(names: ws.directory("owners", include: ["**"]).entries) }
}
type Owners @collection {
  pub names: [String!]! @keys
  owner(name: String!): Owner! @get { Owner(name: name) }
}
type Owner {
  pub name: String!
  pages(ws: Workspace!): Pages! {
    Pages(
      names: ["p"],
      entries: [Entry(name: "p", page: Page(name: "p", owner: self, inputs: ws.directory("/", include: ["pages/*.md"])))],
    )
  }
}
type Pages @collection {
  pub names: [String!]! @keys
  pub entries: [Entry!]!
  page(name: String!): Page! @get { entries.filter { entry => entry.name == name }[0]!.page }
}
type Entry {
  pub name: String!
  pub page: Page!
}
type Page {
  pub name: String!
  let owner: Owner!
  pub inputs: Directory!
  """Reads the page."""
  pub verifyOwned: Void @check { inputs.file("pages/p.md").contents; null }
}`).
		WithNewFile("owners/north", "north").
		WithNewFile("pages/p.md", "page").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "owned"})
}

// A module's object kept by another of its objects is identified by its fields,
// and so is the reason a check is affected: the object is the same when only the
// calls that made it differ, as the collection that made it differs when an
// owner is added. A check that is affected by what it reads says that, and not
// that the collection of the owner changed.
func (ChecksAffectedSuite) TestOwnObjectsKeptByFields(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	changed := ownedWorkspace(t, c).
		WithNewFile("owners/south", "south").
		WithNewFile("pages/p.md", "edited")

	out, _ := affectedList(ctx, t, changed, "--uncommitted")

	require.Contains(t, rowOf(t, out, "site-owner=south"), "new check")
	north := rowOf(t, out, "site-owner=north")
	require.Contains(t, north, "depends on `pages/p.md`")
	require.NotContains(t, north, "field", "the page of the owner that was there is the same page")
	require.NotContains(t, north, ";", "the only reason is the page that is edited")
}

// toolsWorkspace is affectedWorkspace with a module that keeps an object of a
// module it depends on in a declared field. A module cannot declare a field of a
// dependency's type, so the field is of an interface the module declares, which
// the dependency's object implements. The dependency's functions can change
// where the fields of its object do not.
func toolsWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.site]
source = "./site-module"
`).
		WithNewFile("tools-module/dagger-module.toml", "name = \"tools\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("tools-module/main.dang", `type Tools {
  pub name: String! = "tools"
  pub version: String! { "one" }
}`).
		WithNewFile("site-module/dagger-module.toml", "name = \"site\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n[[dependencies]]\nname = \"tools\"\nsource = \"../tools-module\"\n").
		WithNewFile("site-module/main.dang", `interface Named {
  name: String!
}
type Site {
  pub kit: Named!
  pub inputs: Directory!
  new(ws: Workspace!) {
    self.kit = tools()
    self.inputs = ws.directory("pages", include: ["*.md"])
    self
  }
  """Reads the page."""
  pub verifySite: Void @check { inputs.file("p.md").contents; null }
}`).
		WithNewFile("pages/p.md", "page").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "tools"})
}

// The content digest of a module object a field keeps is made of the module of
// the object, besides its type and its fields. When the code of a dependency
// changes and the fields of its object do not, the holder's module, which
// includes the dependency, says so, and the walk adds no second reason for the
// module of the object. Another change that the check reads is a reason beside
// it.
func (ChecksAffectedSuite) TestObjectsOfOtherModulesKeptInFields(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	changed := toolsWorkspace(t, c).
		WithNewFile("tools-module/main.dang", `type Tools {
  pub name: String! = "tools"
  pub version: String! { "two" }
}`).
		WithNewFile("pages/p.md", "edited")

	out, _ := affectedList(ctx, t, changed, "--uncommitted")

	row := rowOf(t, out, "Reads the page.")
	require.Contains(t, row, "depends on `pages/p.md`")
	require.Contains(t, row, "module `site` changed in `tools-module/main.dang`")
	require.NotContains(t, row, "ModuleSource", "the module of the object is no reason of its own")
}

// The three flags each ask for a different change: asking for more than one is
// a mistake.
func (ChecksAffectedSuite) TestFlagsExcludeEachOther(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := affectedWorkspace(t, c)
	out, err := base.
		With(daggerNonNestedExecFail("check", "-l", "--uncommitted", "--since=main", "--changed", "src")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "none of the others can be")
	require.Contains(t, out, "uncommitted")
	require.Contains(t, out, "since")
	require.Contains(t, out, "changed")
}

// A module with an entrypoint has no SDK, so the engine gives a module read
// from a directory, as the sides of a change are, no source subpath. The reason
// still names the files of its code that changed.
func (ChecksAffectedSuite) TestEntrypointModuleCode(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const entrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Tiny")
        .withConstructor(function("", typeDef.withObject("Tiny")))
        .withFunction(function("Verify", typeDef.withKind(TypeDefKind.VOID_KIND).withOptional(true)).withCheck),
    ]
  }

  pub call(
    workspace: Workspace!,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else {
      ("null" :: JSON!)
    }
  }
}
`
	base := gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithNewFile("dagger.toml", "[modules.tiny]\nsource = \"./tiny\"\n").
		WithNewFile("tiny/dagger-module.toml", "name = \"tiny\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
		WithNewFile("tiny/entrypoint/main.dang", entrypoint).
		WithExec([]string{"git", "branch", "-M", "main"}).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "base"})
	edited := base.WithNewFile("tiny/entrypoint/main.dang", "# A comment.\n"+entrypoint)

	t.Run("uncommitted", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, edited, "--uncommitted")
		require.Contains(t, out, "module `tiny` changed in `tiny/entrypoint/main.dang`")
		require.Contains(t, info, "1 of 1 check is affected by 1 changed file")
	})

	t.Run("since", func(ctx context.Context, t *testctx.T) {
		feature := edited.
			WithExec([]string{"git", "checkout", "-b", "feature"}).
			WithExec([]string{"git", "commit", "-am", "comment"})
		out, _ := affectedList(ctx, t, feature, "--since=main")
		require.Contains(t, out, "module `tiny` changed in `tiny/entrypoint/main.dang`")
	})
}
