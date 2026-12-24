package core

// These tests cover which changes `dagger check` takes to affect the check
// that an SDK's generated files are up to date, which every file of the
// workspace is part of. An SDK module can say which of them it reads, with its
// scopeSources function.
//
// See also:
// - checks_affected_test.go: `dagger check` with --uncommitted, --since and
//   --changed.

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// sdkSourcesAsked is what the scopeSources of sdkSources prints when it runs.
// The function puts it together, so that its source does not hold it.
const sdkSourcesAsked = "SCOPE_SOURCES_ASKED"

// sdkSources is a scopeSources function for the SDK of sdkSourcesWorkspace: of
// each scope it declares what generation reads and what it writes.
const sdkSources = `
  scopeSources(ws: Workspace!, moduleScopes: [String!]!, clientScopes: [String!]!): Directory {
    print("SCOPE_SOURCES_" + "ASKED")
    (moduleScopes + clientScopes).reduce(directory) { found, scope =>
      found.withDirectory(scope, ws.directory("/" + scope, include: ["input.txt", "generated.txt", "dagger-module.toml"]))
    }
  }
`

// sdkSourcesModule is the Dang source of an SDK module whose generation of a
// scope copies its input.txt to its generated.txt. sources is its scopeSources
// function, if it has one.
func sdkSourcesModule(sources string) string {
	return `type ScopeSdk {
  findClientRoot(ws: Workspace!): String {
    "."
  }

  generateScope(ws: Workspace!, isModule: Boolean!, name: String!, clients: [ModuleSource!]!): Workspace! {
    let generated = ws.withNewFile("generated.txt", ws.file("input.txt").contents)
    if (isModule) {
      generated.withNewFile(
        "dagger-module.toml",
        "name = " + JSON.encode(name) + "\nengineVersion = \"latest\"\n\n[runtime]\n  source = \"dang\"\n",
      )
    } else {
      generated
    }
  }
` + sources + `}
`
}

// dangModuleConfig is the dagger.json of a Dang module, with fields added.
func dangModuleConfig(name, fields string) string {
	return `{"name":"` + name + `","engineVersion":"latest","sdk":{"source":"dang"}` + fields + `}`
}

// sdkSourcesRepo is a Git service of SDK modules, one in each directory.
type sdkSourcesRepo struct {
	service   *core.Service
	host, url string
}

// source is the SDK module of the directory dir, as dagger.toml names it.
func (repo sdkSourcesRepo) source(dir string) string {
	return repo.url + "#main:" + dir
}

// serveSDKSources serves, for each directory, an SDK module with the
// scopeSources function given for it, or with none.
func serveSDKSources(ctx context.Context, t *testctx.T, c *dagger.Client, sources map[string]string) sdkSourcesRepo {
	t.Helper()
	content := core.NewQuery(c).Directory()
	for dir, function := range sources {
		content = content.
			WithNewFile(dir+"/dagger.json", dangModuleConfig("scope-sdk", "")).
			WithNewFile(dir+"/main.dang", sdkSourcesModule(function))
	}
	service, url := gitService(ctx, t, c, content)
	service, err := service.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := service.Stop(stopCtx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err, "stop the SDK modules' Git service")
	})
	host, err := service.Hostname(ctx)
	require.NoError(t, err)
	// The CLI is a session of its own, which does not search the service's DNS
	// domain.
	return sdkSourcesRepo{service: service, host: host, url: strings.Replace(url, host, resolveServiceIP(ctx, t, c, host), 1)}
}

// sdkSourcesWorkspace is a committed Git repository whose SDK module, from
// sdkSource, manages the module app and the client tool. Both have a client of
// the module lib, which depends on libdep. setup changes the workspace before
// what is committed is generated.
func sdkSourcesWorkspace(t testing.TB, c *dagger.Client, repo sdkSourcesRepo, sdkSource string, setup ...core.WithContainerFunc) *core.Container {
	t.Helper()
	ctr := gitRepoBase(t, c).
		WithServiceBinding(repo.host, repo.service).
		// The CLI is the client of the session, as it is when it is run by hand.
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithNewFile("dagger.toml", `[modules.scope-sdk]
source = "`+sdkSource+`"

[sdks.test]
module = "scope-sdk"

[sdks.test.scopes.app]
is-module = true
name = "app"
clients = ["./lib"]

[sdks.test.scopes.tool]
clients = ["./lib"]
`).
		WithNewFile("lib/dagger.json", dangModuleConfig("lib", `,"dependencies":[{"name":"libdep","source":"../libdep"}]`)).
		With(withDangValueModule("lib", "Lib")).
		WithNewFile("libdep/dagger.json", dangModuleConfig("libdep", "")).
		With(withDangValueModule("libdep", "Libdep")).
		WithNewFile("app/input.txt", "app").
		WithNewFile("app/other.txt", "other").
		WithNewFile("tool/input.txt", "tool").
		// Unique per run, so that no earlier run has asked about these trees.
		WithNewFile("README.md", rand.Text())
	for _, change := range setup {
		ctr = ctr.With(change)
	}
	return ctr.
		With(daggerNonNestedExec("generate", "-y")).
		WithExec([]string{"git", "branch", "-M", "main"}).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "base"})
}

// withDangValueModule writes the source of a Dang module at path whose main
// object is typeName.
func withDangValueModule(path, typeName string) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		return ctr.WithNewFile(path+"/main.dang", "type "+typeName+" {\n  pub value: String! { \""+path+"\" }\n}\n")
	}
}

// A change affects the check that an SDK's generated files are up to date only
// if it changes what the SDK says generation reads or writes, or what the
// engine knows it does.
func (ChecksAffectedSuite) TestSDKScopeSources(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	repo := serveSDKSources(ctx, t, c, map[string]string{
		"says":  sdkSources,
		"lacks": "",
		"cannot": `
  scopeSources(ws: Workspace!, moduleScopes: [String!]!, clientScopes: [String!]!): Directory {
    null
  }
`,
		"fails": `
  scopeSources(ws: Workspace!, moduleScopes: [String!]!, clientScopes: [String!]!): Directory {
    raise "no sources today"
  }
`,
	})
	base := sdkSourcesWorkspace(t, c, repo, repo.source("says"))
	appendLine := func(path, line string) core.WithContainerFunc {
		return func(ctr *core.Container) *core.Container {
			return ctr.WithExec([]string{"sh", "-c", `echo "$1" >>"$0"`, path, line})
		}
	}

	t.Run("an edit it does not read", func(ctx context.Context, t *testctx.T) {
		out, info := affectedList(ctx, t, base.WithNewFile("app/other.txt", "changed"), "--uncommitted")
		require.NotContains(t, out, "stale")
		require.Contains(t, info, "0 of 1 check is affected by 1 changed file")
	})

	for _, edit := range []struct {
		name string
		path string
		with core.WithContainerFunc
	}{
		{"what a module scope reads", "app/input.txt", appendLine("app/input.txt", "changed")},
		{"what a client scope reads", "tool/input.txt", appendLine("tool/input.txt", "changed")},
		// Generation overwrites it without reading it.
		{"what generation writes", "app/generated.txt", appendLine("app/generated.txt", "changed")},
		{"a generated file that is removed", "tool/generated.txt", func(ctr *core.Container) *core.Container {
			return ctr.WithoutFile("tool/generated.txt")
		}},
		{"the workspace config", "dagger.toml", appendLine("dagger.toml", "# changed")},
		{"the lock file", "dagger.lock", appendLine("dagger.lock", "")},
		{"a client's module", "lib/main.dang", appendLine("lib/main.dang", "# changed")},
		{"a dependency of a client's module", "libdep/main.dang", appendLine("libdep/main.dang", "# changed")},
	} {
		t.Run(edit.name, func(ctx context.Context, t *testctx.T) {
			out, info := affectedList(ctx, t, base.With(edit.with), "--uncommitted")
			require.Regexp(t, "stale.*depends on `"+edit.path+"`", out)
			require.Contains(t, info, "1 of 1 check is affected by 1 changed file")
		})
	}

	t.Run("the check runs on the checkout", func(ctx context.Context, t *testctx.T) {
		edited := base.With(appendLine("tool/input.txt", "changed"))
		out, err := edited.With(daggerNonNestedExecFail("check", "--uncommitted")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "generated files are not up to date")
	})

	t.Run("when it is called", func(ctx context.Context, t *testctx.T) {
		// A workspace no other test has asked about, and one state directory
		// for the CLI's runs, as on a developer's machine: to the engine they
		// are then one host's checkout. The workspace is unique in a file that
		// scopeSources reads: a call whose reads give what an earlier call's
		// did is answered by the record of that call, and a file it does not
		// read would leave the workspace with the records of the other tests.
		host := sdkSourcesWorkspace(t, c, repo, repo.source("says"), func(ctr *core.Container) *core.Container {
			return ctr.WithNewFile("app/input.txt", rand.Text())
		}).WithEnvVariable("XDG_STATE_HOME", "/dagger-state")
		run := func(ctr *core.Container, args ...string) (*core.Container, int) {
			// The engine's own calls show only at full verbosity.
			ran := ctr.WithExec(append([]string{"dagger", "--progress=plain", "-vvv", "check"}, args...),
				core.ContainerWithExecOpts{DisableDaggerInDagger: true})
			out, err := ran.CombinedOutput(ctx)
			require.NoError(t, err)
			t.Logf("dagger check %s\n%s", strings.Join(args, " "), out)
			return ran, strings.Count(out, sdkSourcesAsked)
		}
		_, plain := run(host)
		require.Zero(t, plain, "a check without a comparison asks nothing")

		ran, both := run(host.With(appendLine("app/input.txt", "one")), "-l", "--uncommitted")
		require.Equal(t, 2, both, "each side is asked")
		// Another session, with the same base side and another edited one.
		ran, again := run(ran.With(appendLine("app/input.txt", "two")), "-l", "--uncommitted")
		require.Equal(t, 1, again, "only the edited side is asked again")
		// An edit to a file it does not read leaves what it reads as it was in
		// the session before, so the record of that session answers the edited
		// side, and nothing is asked.
		_, unread := run(ran.With(appendLine("README.md", "three")), "-l", "--uncommitted")
		require.Zero(t, unread, "an edit to a file it does not read asks nothing")
	})

	// Any change may affect the check of an SDK that does not say what it
	// reads, as the whole workspace is part of it.
	wholeWorkspace := func(ctx context.Context, t *testctx.T, workspace *core.Container) {
		out, info := affectedList(ctx, t, workspace.With(appendLine("README.md", "changed")), "--uncommitted")
		require.Regexp(t, "stale.*takes the whole workspace", out)
		require.Contains(t, info, "1 of 1 check is affected by 1 changed file")
	}
	for _, sdk := range []struct{ name, dir string }{
		{"an SDK without the function", "lacks"},
		{"an SDK that cannot say", "cannot"},
		{"a function that fails", "fails"},
	} {
		t.Run(sdk.name, func(ctx context.Context, t *testctx.T) {
			wholeWorkspace(ctx, t, sdkSourcesWorkspace(t, c, repo, repo.source(sdk.dir)))
		})
	}

	t.Run("a local SDK module", func(ctx context.Context, t *testctx.T) {
		wholeWorkspace(ctx, t, sdkSourcesWorkspace(t, c, repo, "./sdk", func(ctr *core.Container) *core.Container {
			return ctr.
				WithNewFile("sdk/dagger.json", dangModuleConfig("scope-sdk", "")).
				WithNewFile("sdk/main.dang", sdkSourcesModule(sdkSources))
		}))
	})
}
