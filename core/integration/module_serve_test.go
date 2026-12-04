package core

// These tests cover Query.serveModule: resolving a module address — remote, or
// a path inside the caller's workspace — and installing it into the calling
// session's schema.
//
// See also:
// - workspace_api_test.go: Workspace.moduleSource, the local resolution this
//   builds on.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	dagcore "github.com/dagger/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const serveModuleHelloManifest = `name = "hello"
engineVersion = "latest"
source = "."

[runtime]
source = "dang"
`

const serveModuleHelloSource = `type Hello {
  pub message: String! {
    "hi from hello"
  }
}
`

// serveModuleWorkdir lays out a workspace whose hello module is deliberately
// *not* installed in dagger.toml: nothing serves it ambiently, so reaching it
// proves serveModule installed it.
func serveModuleWorkdir(ctx context.Context, t *testctx.T) string {
	t.Helper()

	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	for path, contents := range map[string]string{
		"dagger.toml": "\n",
		".dagger/modules/hello/dagger-module.toml": serveModuleHelloManifest,
		".dagger/modules/hello/main.dang":          serveModuleHelloSource,
		"nested/marker":                            "x",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workdir, path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, path), []byte(contents), 0o600))
	}
	return workdir
}

func requireServedHello(t *testctx.T, c *dagger.Client) {
	t.Helper()

	res, err := testutil.QueryWithClient[struct {
		Hello struct {
			Message string
		}
	}](c, t, `{hello{message}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "hi from hello", res.Hello.Message)
}

func (ModuleLoadingSuite) TestServeModuleLocalAddress(ctx context.Context, t *testctx.T) {
	t.Run("absolute path resolves from the workspace root", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithWorkdir(serveModuleWorkdir(ctx, t)))
		require.NoError(t, core.NewQuery(c).ServeModule(ctx, "/.dagger/modules/hello"))
		requireServedHello(t, c)
	})

	t.Run("relative path resolves from the workspace cwd", func(ctx context.Context, t *testctx.T) {
		workdir := serveModuleWorkdir(ctx, t)
		c := connect(ctx, t, dagger.WithWorkdir(filepath.Join(workdir, "nested")))
		require.NoError(t, core.NewQuery(c).ServeModule(ctx, "../.dagger/modules/hello"))
		requireServedHello(t, c)
	})

	t.Run("path without a module errors", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithWorkdir(serveModuleWorkdir(ctx, t)))
		err := core.NewQuery(c).ServeModule(ctx, "/nested")
		require.ErrorContains(t, err, "does not contain a dagger config file")
	})

	t.Run("installed module name is rejected", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithWorkdir(serveModuleWorkdir(ctx, t)))
		err := core.NewQuery(c).ServeModule(ctx, "hello")
		require.ErrorContains(t, err, "installed module names are not accepted")
	})
}

// A generated client baked into a module is the reason serveModule exists: the
// workspace APIs are absent from a module's schema, so the module cannot
// resolve a local address itself.
func (ModuleLoadingSuite) TestServeModuleFromModule(ctx context.Context, t *testctx.T) {
	callerModule := func(ctr *core.Container) *core.Container {
		return ctr.
			WithNewFile("dagger.toml", `[modules.caller]
source = ".dagger/modules/caller"
`).
			// Legacy manifest so the Go runtime generates its bindings at load
			// time: a dagger-module.toml module builds from committed generated
			// files, which a fixture written inline has no way to carry.
			WithNewFile(".dagger/modules/caller/dagger.json", `{"name":"caller","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`).
			WithNewFile(".dagger/modules/caller/main.go", `package main

import "context"

type Caller struct{}

// The served module has no generated bindings here, so it is reached through a
// raw selection -- what a generated client's own bootstrap amounts to.
func (m *Caller) Message(ctx context.Context, address string) (string, error) {
	if err := dag.ServeModule(ctx, address); err != nil {
		return "", err
	}
	var message string
	q := dag.QueryBuilder().Select("hello").Select("message").Bind(&message)
	return message, q.Execute(ctx)
}
`)
	}

	t.Run("local address resolves against the calling module's workspace", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		out, err := goGitBase(t, c).
			With(callerModule).
			WithNewFile(".dagger/modules/hello/dagger-module.toml", serveModuleHelloManifest).
			WithNewFile(".dagger/modules/hello/main.dang", serveModuleHelloSource).
			With(daggerCallAt("caller", "message", "--address=/.dagger/modules/hello")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hi from hello", out)
	})

	t.Run("local address resolves in a git workspace's tree", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		workspaceDir := core.NewQuery(c).Container().From(alpineImage).
			WithWorkdir("/src").
			With(callerModule).
			WithNewFile(".dagger/modules/hello/dagger-module.toml", serveModuleHelloManifest).
			WithNewFile(".dagger/modules/hello/main.dang", serveModuleHelloSource).
			Directory("/src")
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, workspaceDir)

		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithWorkdir("/empty").
			With(workspaceSelectionDaggerCall("-W", remoteRef, "caller", "message", "--address=../hello")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hi from hello", out)
	})

	t.Run("remote address resolves without a workspace lookup", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		served := core.NewQuery(c).Directory().
			WithNewFile("dagger-module.toml", serveModuleHelloManifest).
			WithNewFile("main.dang", serveModuleHelloSource)
		gitDaemon, repoURL := gitService(ctx, t, c, served)
		gitHost, err := gitDaemon.Hostname(ctx)
		require.NoError(t, err)

		out, err := goGitBase(t, c).
			WithServiceBinding(gitHost, gitDaemon).
			With(callerModule).
			// The explicit protocol://repo#ref form: a bare scheme URL would be
			// resolved as a Go import path, which this daemon's hostname is not.
			With(daggerCallAt("caller", "message", "--address="+repoURL+"#main")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hi from hello", out)
	})
}

// A generated client records a readable version query and the commit its lock
// resolved. serveModule must keep loading that commit after a newer tag starts
// matching the query, while moduleSource still requires the two to agree.
func (ModuleLoadingSuite) TestServeModulePinnedVersionQuery(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	repo := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init", "-b", "main"}).
		WithNewFile("dagger-module.toml", serveModuleHelloManifest).
		WithNewFile("main.dang", strings.ReplaceAll(serveModuleHelloSource, "hi from hello", "hi from v1.0.0")).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "v1.0.0"}).
		WithExec([]string{"git", "tag", "v1.0.0"}).
		WithNewFile("main.dang", strings.ReplaceAll(serveModuleHelloSource, "hi from hello", "hi from v1.0.1")).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "v1.0.1"}).
		WithExec([]string{"git", "tag", "v1.0.1"})
	remote := newRemoteWorkspace(ctx, t, c, repo.Directory("/src"))
	pinned, err := core.NewQuery(c).Git(remote.repoURL).Tag("v1.0.0").CommitSHA(ctx)
	require.NoError(t, err)
	latest, err := core.NewQuery(c).Git(remote.repoURL).Tag("v1.0.1").CommitSHA(ctx)
	require.NoError(t, err)
	address := remote.repoURL + "@v1"

	t.Run("serveModule loads the pinned commit", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithWorkdir(t.TempDir()))
		require.NoError(t, core.NewQuery(c).ServeModule(ctx, address, core.ServeModuleOpts{RefPin: pinned}))

		res, err := testutil.QueryWithClient[struct {
			Hello struct {
				Message string
			}
		}](c, t, `{hello{message}}`, nil)
		require.NoError(t, err)
		require.Equal(t, "hi from v1.0.0", res.Hello.Message)
	})

	t.Run("moduleSource still requires the query and the pin to agree", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithWorkdir(t.TempDir()))
		_, err := core.NewQuery(c).ModuleSource(address, core.ModuleSourceOpts{RefPin: pinned}).Digest(ctx)
		require.ErrorContains(t, err, `version query "v1" resolved to Git ref`)
		require.ErrorContains(t, err, fmt.Sprintf("at commit %q, but the requested pin is %q", latest, pinned))
	})
}

// A module serves its clients' targets at run time, after the engine has looked
// up the calling function in the cache. The clients the workspace declares for
// the module's scope must therefore reach the function's cache key before the
// lookup, or a changed target leaves the caller's result stale.
func (ModuleLoadingSuite) TestServeModuleDeclaredClientCache(ctx context.Context, t *testctx.T) {
	// Each result carries the time the function ran, so an unchanged output
	// proves a cache hit. Each subtest gets its own caller, so parallel
	// subtests never hit each other's results.
	workdir := func(t *testctx.T) *core.Container {
		return goGitBase(t, connect(ctx, t)).
			WithNewFile("dagger.toml", `[modules.caller]
source = ".dagger/modules/caller"

[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes.".dagger/modules/caller"]
is-module = true
clients = ["./.dagger/modules/hello"]
`).
			WithNewFile(".dagger/modules/caller/dagger.json", `{"name":"caller","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`).
			WithNewFile(".dagger/modules/caller/main.go", `package main

import (
	"context"
	"strconv"
	"time"
)

type Caller struct{}

func (m *Caller) Message(ctx context.Context) (string, error) {
	if err := dag.ServeModule(ctx, "/.dagger/modules/hello"); err != nil {
		return "", err
	}
	var message string
	q := dag.QueryBuilder().Select("hello").Select("message").Bind(&message)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return message + " at " + strconv.FormatInt(time.Now().UnixNano(), 10), nil
}

func (m *Caller) Plain() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10)
}
`).
			WithNewFile(".dagger/modules/caller/subtest.go", "package main\n\n// "+t.Name()+"\n").
			WithNewFile(".dagger/modules/hello/dagger-module.toml", serveModuleHelloManifest).
			WithNewFile(".dagger/modules/hello/main.dang", serveModuleHelloSource)
	}
	// run names each CLI invocation, so the exec running it is never itself
	// a cache hit.
	call := func(ctr *core.Container, run string, args ...string) (string, error) {
		return ctr.
			WithEnvVariable("SERVE_MODULE_RUN", run).
			With(daggerCallAt("caller", args...)).
			Stdout(ctx)
	}
	changedHello := strings.ReplaceAll(serveModuleHelloSource, "hi from hello", "changed hello")

	t.Run("unchanged target hits the cache", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t)
		first, err := call(ctr, "1", "message")
		require.NoError(t, err)
		require.Contains(t, first, "hi from hello at ")

		second, err := call(ctr, "2", "message")
		require.NoError(t, err)
		require.Equal(t, first, second)
	})

	t.Run("changed target misses the cache", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t)
		first, err := call(ctr, "1", "message")
		require.NoError(t, err)
		require.Contains(t, first, "hi from hello at ")

		ctr = ctr.WithNewFile(".dagger/modules/hello/main.dang", changedHello)
		changed, err := call(ctr, "2", "message")
		require.NoError(t, err)
		require.Contains(t, changed, "changed hello at ")

		again, err := call(ctr, "3", "message")
		require.NoError(t, err)
		require.Equal(t, changed, again)
	})

	t.Run("declared clients stay out of the call display", func(ctx context.Context, t *testctx.T) {
		out, err := workdir(t).
			WithEnvVariable("NO_COLOR", "1").
			With(moduleLoadingDaggerCall("-m", "caller", "message")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, ".message")
		require.NotContains(t, out, "declaredClients")
	})

	t.Run("unresolvable target misses the cache", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t)
		_, err := call(ctr, "1", "message")
		require.NoError(t, err)

		ctr = ctr.WithoutFile(".dagger/modules/hello/dagger-module.toml")
		_, err = call(ctr, "2", "plain")
		require.NoError(t, err)

		out, err := ctr.
			WithEnvVariable("SERVE_MODULE_RUN", "3").
			With(moduleLoadingDaggerCallFail("-m", "caller", "message")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "does not contain a dagger config file")
	})

	t.Run("resolvable target leaves other calls cached", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t)
		first, err := call(ctr, "1", "plain")
		require.NoError(t, err)
		second, err := call(ctr, "2", "plain")
		require.NoError(t, err)
		require.Equal(t, first, second)
	})

	t.Run("unresolvable target leaves other calls cached", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t).WithoutFile(".dagger/modules/hello/dagger-module.toml")
		first, err := call(ctr, "1", "plain")
		require.NoError(t, err)
		second, err := call(ctr, "2", "plain")
		require.NoError(t, err)
		require.Equal(t, first, second)
	})

	// A caller on a Dang entrypoint runs its module code in an exec the
	// entrypoint starts. That exec is cached by its own recipe, so the call
	// keys it through the callDigest argument its call declares.
	entrypointWorkdir := func(t *testctx.T) *core.Container {
		return goGitBase(t, connect(ctx, t)).
			WithNewFile("dagger.toml", `[modules.epcaller]
source = ".dagger/modules/epcaller"

[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes.".dagger/modules/epcaller"]
is-module = true
clients = ["./.dagger/modules/hello"]
`).
			WithNewFile(".dagger/modules/epcaller/dagger-module.toml", `name = "epcaller"

[entrypoint]
kind = "dang"
source = "./entrypoint"
`).
			WithNewFile(".dagger/modules/epcaller/entrypoint/main.dang", `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Epcaller")
        .withConstructor(function("", typeDef.withObject("Epcaller")))
        .withFunction(function("message", typeDef.withKind(TypeDefKind.STRING_KIND))),
    ]
  }

  pub call(
    workspace: Workspace!,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
    callDigest: String,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else {
      let result = container
        .from("`+alpineImage+`")
        .withFile("/call.sh", currentModule.source.file("call.sh"))
        .withEnvVariable("`+dagcore.ModuleCallDigestEnv+`", callDigest ?? "")
        .withExec(["sh", "/call.sh"], stdin: JSON.encode({{fnName: fnName, callDigest: callDigest}}))
        .file("/result.json")
        .contents
      (result :: JSON!)
    }
  }
}
`).
			// Serves the declared client and returns its message with a nonce.
			WithNewFile(".dagger/modules/epcaller/call.sh", `set -e
auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
q() {
  wget -qO- --header "Authorization: Basic $auth" --header "Content-Type: application/json" \
    --post-data "$1" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
}
q '{"query":"{ serveModule(address: \"/.dagger/modules/hello\") }"}' >/dev/null
message=$(q '{"query":"{ hello { message } }"}' | sed 's/.*"message":"\([^"]*\)".*/\1/')
printf '"%s at %s"' "$message" "$(cat /proc/sys/kernel/random/uuid)" >/result.json
`).
			WithNewFile(".dagger/modules/epcaller/subtest.txt", t.Name()+"\n").
			WithNewFile(".dagger/modules/hello/dagger-module.toml", serveModuleHelloManifest).
			WithNewFile(".dagger/modules/hello/main.dang", serveModuleHelloSource)
	}
	entrypointCall := func(ctr *core.Container, run string) (string, error) {
		return ctr.
			WithEnvVariable("SERVE_MODULE_RUN", run).
			With(daggerCallAt("epcaller", "message")).
			Stdout(ctx)
	}

	t.Run("unchanged target hits the cache from an entrypoint", func(ctx context.Context, t *testctx.T) {
		ctr := entrypointWorkdir(t)
		first, err := entrypointCall(ctr, "1")
		require.NoError(t, err)
		require.Contains(t, first, "hi from hello at ")

		second, err := entrypointCall(ctr, "2")
		require.NoError(t, err)
		require.Equal(t, first, second)
	})

	t.Run("changed target misses the cache from an entrypoint", func(ctx context.Context, t *testctx.T) {
		ctr := entrypointWorkdir(t)
		first, err := entrypointCall(ctr, "1")
		require.NoError(t, err)
		require.Contains(t, first, "hi from hello at ")

		ctr = ctr.WithNewFile(".dagger/modules/hello/main.dang", changedHello)
		changed, err := entrypointCall(ctr, "2")
		require.NoError(t, err)
		require.Contains(t, changed, "changed hello at ")

		again, err := entrypointCall(ctr, "3")
		require.NoError(t, err)
		require.Equal(t, changed, again)
	})
}

// A git module's code can serve a module beside it in the same repository,
// which the git module's own files do not cover. Its calls are keyed on its
// commit, so a commit that changes only that sibling re-runs them.
func (ModuleLoadingSuite) TestServeModuleGitCommitCache(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The caller serves the sibling from the workspace of whoever calls it,
	// which here is a checkout of the caller's own commit. Each result carries
	// the time the function ran, so an unchanged output proves a cache hit, and
	// each subtest passes its own loader so parallel subtests never share one.
	v1 := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init", "-b", "main"}).
		WithNewFile("dagger.toml", "\n").
		WithNewFile("modules/caller/dagger.json", `{"name":"caller","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("modules/caller/main.go", `package main

import (
	"context"
	"strconv"
	"time"
)

type Caller struct{}

func (m *Caller) Message(ctx context.Context, loader string) (string, error) {
	if err := dag.ServeModule(ctx, "/modules/hello"); err != nil {
		return "", err
	}
	var message string
	q := dag.QueryBuilder().Select("hello").Select("message").Bind(&message)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return message + " at " + strconv.FormatInt(time.Now().UnixNano(), 10), nil
}
`).
		WithNewFile("modules/hello/dagger-module.toml", serveModuleHelloManifest).
		WithNewFile("modules/hello/main.dang", strings.ReplaceAll(serveModuleHelloSource, "hi from hello", "hi from v1")).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "v1"}).
		WithExec([]string{"git", "tag", "v1"})
	v2 := v1.
		WithNewFile("modules/hello/main.dang", strings.ReplaceAll(serveModuleHelloSource, "hi from hello", "hi from v2")).
		WithExec([]string{"git", "commit", "-am", "v2"}).
		WithExec([]string{"git", "tag", "v2"})
	remote := newRemoteWorkspace(ctx, t, c, v2.Directory("/src"))
	address := remote.repoURL + "/modules/caller"
	commits := map[string]string{}
	checkouts := map[string]*core.Directory{"v1": v1.Directory("/src"), "v2": v2.Directory("/src")}
	for tag := range checkouts {
		commit, err := core.NewQuery(c).Git(remote.repoURL).Tag(tag).CommitSHA(ctx)
		require.NoError(t, err)
		commits[tag] = commit
	}

	// Each call is its own session: a client, or a CLI in a container.
	queryCaller := func(ctx context.Context, t *testctx.T, tag, loader string, load func(*dagger.Client) error) string {
		workdir := t.TempDir()
		_, err := checkouts[tag].Export(ctx, workdir)
		require.NoError(t, err)
		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		require.NoError(t, load(c))
		res, err := testutil.QueryWithClient[struct {
			Caller struct {
				Message string
			}
		}](c, t, fmt.Sprintf(`{caller{message(loader: %q)}}`, loader), nil)
		require.NoError(t, err)
		return res.Caller.Message
	}
	calls := 0
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, t *testctx.T, tag string) string
	}{
		{
			name: "serveModule with a pin",
			call: func(ctx context.Context, t *testctx.T, tag string) string {
				return queryCaller(ctx, t, tag, "serveModule", func(c *dagger.Client) error {
					return core.NewQuery(c).ServeModule(ctx, address, core.ServeModuleOpts{RefPin: commits[tag]})
				})
			},
		},
		{
			name: "moduleSource with a pin",
			call: func(ctx context.Context, t *testctx.T, tag string) string {
				return queryCaller(ctx, t, tag, "moduleSource", func(c *dagger.Client) error {
					return core.NewQuery(c).ModuleSource(address, core.ModuleSourceOpts{RefPin: commits[tag]}).AsModule().Serve(ctx)
				})
			},
		},
		{
			name: "module installed in the workspace",
			call: func(ctx context.Context, t *testctx.T, tag string) string {
				calls++
				out, err := goGitBase(t, c).
					WithDirectory(".", checkouts[tag]).
					WithNewFile("dagger.toml", fmt.Sprintf("[modules.caller]\nsource = %q\n", address+"@"+commits[tag])).
					WithEnvVariable("SERVE_MODULE_RUN", strconv.Itoa(calls)).
					With(daggerCallAt("caller", "message", "--loader", "installed")).
					Stdout(ctx)
				require.NoError(t, err)
				return out
			},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			first := tc.call(ctx, t, "v1")
			require.Contains(t, first, "hi from v1 at ")
			require.Equal(t, first, tc.call(ctx, t, "v1"), "another session at the same commit must share the result")

			second := tc.call(ctx, t, "v2")
			require.Contains(t, second, "hi from v2 at ", "a commit that changes only the served sibling must re-run the call")
			require.Equal(t, second, tc.call(ctx, t, "v2"))
		})
	}
}

const serveSettingsPrefsSource = `type Prefs {
  let jobs: Int! = 0
  let token: Secret = null
  let dir: Directory = null

  new(jobs: Int! = 1, token: Secret, dir: Directory) {
    self.jobs = jobs
    self.token = token
    self.dir = dir
    self
  }

  pub value: Int! { jobs }

  pub tokenState: String! {
    let t = token
    if (t == null) { "null" } else { if (t.plaintext == "s3cr3t") { "ok" } else { "wrong" } }
  }

  pub data: String! {
    let d = dir
    if (d == null) { "null" } else { d.file("x").contents }
  }
}
`

const serveSettingsGoCaller = `package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Caller struct{}

func (m *Caller) Lookup(
	ctx context.Context,
	path string,
	// +optional
	jobs int,
) (string, error) {
	if err := dag.ServeModule(ctx, "/prefs"); err != nil {
		return "", err
	}
	q := dag.QueryBuilder().Select("prefs")
	if jobs != 0 {
		q = q.Arg("jobs", jobs)
	}
	for _, field := range strings.Split(path, ".") {
		q = q.Select(field)
	}
	var out any
	if err := q.Bind(&out).Execute(ctx); err != nil {
		return "", err
	}
	return fmt.Sprint(out), nil
}

// Stamped adds the time the call ran, which a cache hit repeats.
func (m *Caller) Stamped(ctx context.Context, path string) (string, error) {
	out, err := m.Lookup(ctx, path, 0)
	return out + " at " + strconv.FormatInt(time.Now().UnixNano(), 10), err
}
`

const serveSettingsTypeScriptCaller = `import { dag, object, func } from "@dagger.io/dagger"

@object()
export class Caller {
  @func()
  async lookup(path: string): Promise<string> {
    await dag.serveModule("/prefs")
    const data: any = await dag.getGQLClient().request("{ prefs { " + path + " } }")
    return String(data.prefs[path])
  }
}
`

const serveSettingsRunScript = `auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
q() {
  wget -qO- --header "Authorization: Basic $auth" --header "Content-Type: application/json" \
    --post-data "$1" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
}
q '{"query":"{ serveModule(address: \"./prefs\") }"}' >/dev/null
q '{"query":"{ prefs { value } }"}'
`

const serveSettingsStampedScript = `auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
q() {
  wget -qO- --header "Authorization: Basic $auth" --header "Content-Type: application/json" \
    --post-data "$1" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
  echo
}
q '{"query":"{ serveModule(address: \"./caller\") }"}' >/dev/null
q '{"query":"{ caller { stamped(path: \"'"$1"'\") } }"}'
q '{"query":"{ caller { stamped(path: \"'"$1"'\") } }"}'
`

// A generated client serving a module the caller's workspace configures gets
// the [modules.<name>.settings] the CLI applies to its omitted constructor
// arguments. A module caller gets them only for a client its workspace scope
// declares.
func (ModuleLoadingSuite) TestServeModuleWorkspaceSettings(ctx context.Context, t *testctx.T) {
	const jobs8 = "\n[modules.prefs.settings]\njobs = 8\n"
	const jobs9 = "\n[modules.prefs.settings]\njobs = 9\n"
	prefsManifest := strings.ReplaceAll(serveModuleHelloManifest, "hello", "prefs")
	config := func(sdk, settings string) string {
		return fmt.Sprintf(`[modules.caller]
source = "caller"

[modules.prefs]
source = "prefs"
%s
[modules.%[2]s]
source = "%[2]s"

[sdks.%[2]s]
module = "%[2]s"

[sdks.%[2]s.scopes.caller]
is-module = true
clients = ["./prefs"]
`, settings, sdk)
	}
	workdir := func(t *testctx.T, c *dagger.Client, sdk, settings string) *core.Container {
		ctr := goGitBase(t, c).
			WithNewFile("dagger.toml", config(sdk, settings)).
			WithNewFile("prefs/dagger-module.toml", prefsManifest).
			WithNewFile("prefs/main.dang", serveSettingsPrefsSource)
		if sdk == "typescript" {
			return ctr.
				With(withModuleFixture(t, c, "caller", "typescript/base-minimal")).
				WithNewFile("caller/dagger.json", `{"name":"caller","engineVersion":"latest","sdk":{"source":"typescript"}}`).
				WithNewFile("caller/src/index.ts", serveSettingsTypeScriptCaller)
		}
		return ctr.
			WithNewFile("caller/dagger.json", serveTreeCallerManifest).
			WithNewFile("caller/main.go", serveSettingsGoCaller)
	}
	call := func(ctr *core.Container, args ...string) (string, error) {
		return ctr.With(daggerCallAt("caller", append([]string{"lookup"}, args...)...)).Stdout(ctx)
	}

	for _, sdk := range []string{"go", "typescript"} {
		t.Run(sdk+" client applies the settings", func(ctx context.Context, t *testctx.T) {
			out, err := call(workdir(t, connect(ctx, t), sdk, jobs8), "--path", "value")
			require.NoError(t, err)
			require.Equal(t, "8", out)
		})
	}

	t.Run("explicit argument wins", func(ctx context.Context, t *testctx.T) {
		out, err := call(workdir(t, connect(ctx, t), "go", jobs8), "--path", "value", "--jobs", "3")
		require.NoError(t, err)
		require.Equal(t, "3", out)
	})

	t.Run("constructor default without settings", func(ctx context.Context, t *testctx.T) {
		out, err := call(workdir(t, connect(ctx, t), "go", ""), "--path", "value")
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	t.Run("caller whose scope lists no client gets no settings", func(ctx context.Context, t *testctx.T) {
		undeclared := strings.Replace(config("go", jobs8), "clients = [\"./prefs\"]\n", "", 1)
		out, err := call(workdir(t, connect(ctx, t), "go", jobs8).WithNewFile("dagger.toml", undeclared), "--path", "value")
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	t.Run("entries sharing a source apply no settings", func(ctx context.Context, t *testctx.T) {
		shared := strings.Replace(config("go", ""), "[modules.prefs]\nsource = \"prefs\"\n",
			"[modules.a]\nsource = \"prefs\"\n\n[modules.a.settings]\njobs = 8\n\n[modules.b]\nsource = \"prefs\"\n\n[modules.b.settings]\njobs = 9\n", 1)
		out, err := call(workdir(t, connect(ctx, t), "go", "").WithNewFile("dagger.toml", shared), "--path", "value")
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	t.Run("secret setting reaches the served module", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), "go", "\n[modules.prefs.settings]\ntoken = \"env://PREFS_TOKEN\"\n").
			WithEnvVariable("PREFS_TOKEN", "s3cr3t")
		out, err := call(ctr, "--path", "tokenState")
		require.NoError(t, err)
		require.Equal(t, "ok", out)
	})

	t.Run("git caller gets no settings", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		// Not named caller: the workspace installs a module by that name.
		gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().
			WithNewFile("caller/dagger.json", `{"name":"remote","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`).
			WithNewFile("caller/main.go", strings.ReplaceAll(serveSettingsGoCaller, "Caller", "Remote")).
			WithNewFile("prefs/dagger-module.toml", prefsManifest).
			WithNewFile("prefs/main.dang", serveSettingsPrefsSource))
		gitHost, err := gitDaemon.Hostname(ctx)
		require.NoError(t, err)

		out, err := workdir(t, c, "go", jobs8).
			WithServiceBinding(gitHost, gitDaemon).
			With(daggerCallAt(repoURL+"#main:caller", "lookup", "--path", "value")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	t.Run("settings edit misses the cache", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), "go", jobs8).
			// A caller source of its own keeps earlier runs' cache entries out.
			WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n")
		stamped := func(ctr *core.Container, run string) string {
			out, err := ctr.
				WithEnvVariable("SERVE_SETTINGS_RUN", run).
				With(daggerCallAt("caller", "stamped", "--path", "value")).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}
		first := stamped(ctr, "1")
		require.Regexp(t, `^8 at \d+$`, first)
		require.Equal(t, first, stamped(ctr, "2"), "an unchanged config must hit the cache")
		require.Regexp(t, `^9 at \d+$`, stamped(ctr.WithNewFile("dagger.toml", config("go", jobs9)), "3"))
	})

	sessionStamp := func(t *testctx.T, ctr *core.Container, run, path string) string {
		out, err := ctr.
			WithEnvVariable("SERVE_SETTINGS_RUN", run).
			WithNewFile("/stamped.sh", serveSettingsStampedScript).
			With(daggerExec("run", "sh", "/stamped.sh", path)).
			Stdout(ctx)
		require.NoError(t, err)
		calls := regexp.MustCompile(`"stamped":"[^"]*"`).FindAllString(out, -1)
		require.Len(t, calls, 2, out)
		require.Equal(t, calls[0], calls[1], "a second call in the same session must hit the cache")
		return calls[0]
	}
	for _, tc := range []struct {
		name, path, before, after string
		change                    func(*core.Container) *core.Container
	}{
		{
			name: "secret value change re-runs the caller", path: "tokenState", before: "ok", after: "wrong",
			change: func(ctr *core.Container) *core.Container { return ctr.WithEnvVariable("PREFS_TOKEN", "changed") },
		},
		{
			name: "directory content change re-runs the caller", path: "data", before: "first", after: "second",
			change: func(ctr *core.Container) *core.Container { return ctr.WithNewFile("data/x", "second") },
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			ctr := workdir(t, connect(ctx, t), "go", "\n[modules.prefs.settings]\ntoken = \"env://PREFS_TOKEN\"\ndir = \"./data\"\n").
				// A caller source of its own keeps earlier runs' cache entries out.
				WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n").
				WithNewFile("data/x", "first").
				WithEnvVariable("PREFS_TOKEN", "s3cr3t")
			require.Contains(t, sessionStamp(t, ctr, "1", tc.path), `"stamped":"`+tc.before+` at `)
			// Both runs are clients of this test's session, so only a key per
			// client keeps the second from reusing the first's result.
			require.Contains(t, sessionStamp(t, tc.change(ctr), "2", tc.path), `"stamped":"`+tc.after+` at `)
		})
	}

	t.Run("dagger run program applies the settings", func(ctx context.Context, t *testctx.T) {
		out, err := workdir(t, connect(ctx, t), "go", jobs8).
			WithNewFile("/serve.sh", serveSettingsRunScript).
			With(daggerExec("run", "sh", "/serve.sh")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `"prefs":{"value":8}`)
	})
}
