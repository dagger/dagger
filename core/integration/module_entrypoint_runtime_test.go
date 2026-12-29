package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"dagger.io/dagger/core"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// runtimeEntrypoint is a module entrypoint with a runtime member, whose body
// is spliced in with %[1]s, and a call argument for it, spliced in with
// %[2]s. Its Built function returns the runtime's /built file and a random
// string of the call's own.
const runtimeEntrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub sources(workspace: Workspace!): Directory! {
    directory.withDirectory(workspace.cwd, workspace.directory(".", gitignore: true))
  }

  pub runtime: Container! {
    %[1]s
  }

  pub types: [TypeDef!]! {
    let str = typeDef.withKind(TypeDefKind.STRING_KIND)
    [
      typeDef
        .withObject("Shared")
        .withConstructor(function("", typeDef.withObject("Shared")))
        .withFunction(function("Built", str).withArg("tag", str)),
    ]
  }

  pub call(receiverType: String!, receiverValue: JSON, fnName: String!, fnArgs: JSON!%[2]s): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else {
      (JSON.encode(%[3]s + "@" + Random.string) :: JSON!)
    }
  }
}
`

// takesRuntime is the entrypoint whose call takes the runtime it declares.
func takesRuntime(body string) string {
	return fmt.Sprintf(runtimeEntrypoint, body, ", runtime: Container",
		`(if (runtime == null) { "no runtime" } else { runtime.file("/built").contents })`)
}

// randomRuntime differs each time the engine evaluates the member.
const randomRuntime = `container.withNewFile("/built", Random.string)`

const runtimeModuleManifest = `name = "shared"

[entrypoint]
kind = "dang"
source = "./entrypoint"
`

func runtimeModule(ctr *core.Container, entrypoint string) *core.Container {
	return ctr.
		WithNewFile("shared/dagger-module.toml", runtimeModuleManifest).
		WithNewFile("shared/entrypoint/main.dang", entrypoint)
}

// runtimeModuleDangToml pins the versions of the module's entrypoint.
func runtimeModuleDangToml(dang, api string) string {
	return fmt.Sprintf("dang = %q\n\n[imports.Dagger]\ndagger = %q\n", dang, api)
}

// callBuilt calls the module's function in a session of its own, and returns
// the runtime's file and the random string of the call.
func callBuilt(ctx context.Context, t *testctx.T, ctr *core.Container, tag string) (runtime, call string) {
	t.Helper()
	out, err := ctr.With(daggerCallAt("shared", "built", "--tag", tag)).Stdout(ctx)
	require.NoError(t, err)
	runtime, call, ok := strings.Cut(strings.TrimSpace(out), "@")
	require.True(t, ok, out)
	require.NotEqual(t, "no runtime", runtime)
	return runtime, call
}

// The engine evaluates an entrypoint's runtime member once for the module, not
// once a call: calls that differ, in sessions of their own, get the same
// container, until the module changes.
func (ModuleSuite) TestModuleEntrypointRuntimeOnceForItsCalls(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// The nonce keeps the module apart from an earlier run's.
	ctr := runtimeModule(goGitBase(t, c), takesRuntime(randomRuntime)).
		WithNewFile("shared/nonce", rand.Text())

	first, firstCall := callBuilt(ctx, t, ctr, "one")
	second, secondCall := callBuilt(ctx, t, ctr, "two")
	require.NotEqual(t, firstCall, secondCall, "both calls ran")
	require.Equal(t, first, second, "the calls got one runtime")
}

// A module's runtime is never another version of the module's: whatever of the
// module changes, its calls get a runtime of its own. What sources doesn't
// return isn't the module's, and changes nothing.
func (ModuleSuite) TestModuleEntrypointRuntimeFollowsItsModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const ownFiles = `workspace.directory(".", gitignore: true))`
	entrypoint := strings.Replace(takesRuntime(randomRuntime), ownFiles, ownFiles+`.withFile("common/lib.txt", workspace.file("/common/lib.txt"))`, 1)
	ctr := runtimeModule(goGitBase(t, c), entrypoint).
		WithNewFile("shared/entrypoint/dang.toml", runtimeModuleDangToml("2.1", namingCut)).
		WithNewFile("shared/nonce", rand.Text()).
		WithNewFile("common/lib.txt", "one")
	first, _ := callBuilt(ctx, t, ctr, "one")

	for _, tc := range []struct {
		name, path, contents string
		kept                 bool
	}{
		{name: "a file of the module", path: "shared/data.txt", contents: "new"},
		{name: "the entrypoint", path: "shared/entrypoint/main.dang", contents: entrypoint + "\n# edited\n"},
		{name: "a file sources adds from outside the module", path: "common/lib.txt", contents: "two"},
		{name: "the manifest", path: "shared/dagger-module.toml", contents: "# edited\n" + runtimeModuleManifest},
		{name: "the entrypoint's API version", path: "shared/entrypoint/dang.toml", contents: runtimeModuleDangToml("2.1", "v1.0.0")},
		{name: "the entrypoint's Dang version", path: "shared/entrypoint/dang.toml", contents: runtimeModuleDangToml("2.4", namingCut)},
		{name: "a file that isn't the module's", path: "common/other.txt", contents: "new", kept: true},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			runtime, _ := callBuilt(ctx, t, ctr.WithNewFile(tc.path, tc.contents), "one")
			if tc.kept {
				require.Equal(t, first, runtime)
			} else {
				require.NotEqual(t, first, runtime)
			}
		})
	}
}

// A runtime can serve the clients that the workspace's config declares for the
// module, which the module's own files don't cover: it is built again when a
// declared client changes, and when its declaration goes.
func (ModuleSuite) TestModuleEntrypointRuntimeFollowsDeclaredClients(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	config := func(clients string) string {
		return `[modules.shared]
source = "shared"

[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes."shared"]
is-module = true
` + clients
	}
	ctr := runtimeModule(goGitBase(t, c), takesRuntime(randomRuntime)).
		WithNewFile("shared/nonce", rand.Text()).
		WithNewFile("dagger.toml", config(`clients = ["./hello"]`)).
		WithNewFile("hello/dagger-module.toml", serveModuleHelloManifest).
		WithNewFile("hello/main.dang", serveModuleHelloSource)
	editHello := func(ctr *core.Container) *core.Container {
		return ctr.WithNewFile("hello/main.dang", serveModuleHelloSource+"\n# edited\n")
	}

	declared, _ := callBuilt(ctx, t, ctr, "one")
	edited, _ := callBuilt(ctx, t, ctr.With(editHello), "one")
	require.NotEqual(t, declared, edited, "the declared client changed")

	ctr = ctr.WithNewFile("dagger.toml", config(""))
	undeclared, _ := callBuilt(ctx, t, ctr, "one")
	require.NotContains(t, []string{declared, edited}, undeclared, "the declaration went")
	still, _ := callBuilt(ctx, t, ctr.With(editHello), "two")
	require.Equal(t, undeclared, still, "a module that isn't a client changed")
}

// A runtime follows the workspace's lock, which sits outside the module: it is
// built again when the image that the lock pins a tag to changes. A lookup that
// a session records itself builds nothing again within the session.
func (ModuleSuite) TestModuleEntrypointRuntimeFollowsWorkspaceLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	pin := func(address string) string {
		imageRef, err := core.NewQuery(c).Container().From(address).ImageRef(ctx)
		require.NoError(t, err)
		_, digest, found := strings.Cut(imageRef, "@")
		require.True(t, found, imageRef)
		return mustMarshalOCISHALock(t, digest)
	}
	ctr := runtimeModule(goGitBase(t, c), takesRuntime(`container
      .from("alpine:latest")
      .withNewFile("/random", Random.string)
      .withExec(["sh", "-c", "cat /etc/alpine-release /random | tr '\\n' '-' > /built"])`)).
		WithNewFile("shared/nonce", rand.Text()).
		WithNewFile("dagger.toml", "[modules.twice]\nsource = \"./twice\"\n").
		WithNewFile("twice/dagger-module.toml", `name = "twice"

[runtime]
source = "dang"

[[dependencies]]
name = "shared"
source = "../shared"
`).
		WithNewFile("twice/main.dang", `type Twice {
  pub built: String! {
    let first = shared.built(tag: "twice")
    first + "|" + shared.built(tag: first)
  }
}
`)

	pinned := ctr.WithNewFile(workspace.LockFileName, pin("alpine:3.19"))
	first, _ := callBuilt(ctx, t, pinned, "one")
	require.Regexp(t, `^3\.19\.`, first)
	again, _ := callBuilt(ctx, t, pinned, "two")
	require.Equal(t, first, again, "the lock is the same")
	repinned, _ := callBuilt(ctx, t, ctr.WithNewFile(workspace.LockFileName, pin("alpine:3.20")), "three")
	require.Regexp(t, `^3\.20\.`, repinned, "only the lock changed")

	// The first call's build looks the tag up and records what it found.
	ctr = ctr.With(daggerCallAt("twice", "built"))
	out, err := ctr.Stdout(ctx)
	require.NoError(t, err)
	one, two, ok := strings.Cut(strings.TrimSpace(out), "|")
	require.True(t, ok, out)
	require.NotEqual(t, one, two, "both calls ran")
	require.Equal(t, strings.Split(one, "@")[0], strings.Split(two, "@")[0], "the calls of a session got one runtime")
	lock, err := ctr.File(workspace.LockFileName).Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, lock, "alpine:latest", "the session recorded its lookup")
}

// A runtime that asks the user something is the call's own, and so is what the
// call returns: the same call in another session asks again, rather than get
// the first one's answer.
func (ModuleSuite) TestModuleEntrypointRuntimePrompt(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// Nobody can be asked here, so the answer is the default.
	ctr := runtimeModule(goGitBase(t, c), takesRuntime(`container.withNewFile("/built", prompt(message: "Build label").string(default: Random.string))`)).
		WithNewFile("shared/entrypoint/dang.toml", runtimeModuleDangToml("2.1", "v1.0.0")).
		WithNewFile("shared/nonce", rand.Text())
	first, firstCall := callBuilt(ctx, t, ctr.WithEnvVariable("RUN", "1"), "one")
	second, secondCall := callBuilt(ctx, t, ctr.WithEnvVariable("RUN", "2"), "one")
	require.NotEqual(t, first, second, "each call's runtime has its own answer")
	require.NotEqual(t, firstCall, secondCall, "both calls ran")
}

// Only the engine selects a module's runtime, for a call that takes it: a
// client can neither have a runtime built that no call would get, nor have one
// module's built as another's.
func (ModuleSuite) TestModuleEntrypointRuntimeIsTheEngines(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct{ name, args, err string }{
		{"without the module", "", "is built only for a call of the module"},
		{"with a module", `(module: "another")`, `cannot use internal argument "module"`},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := testutil.QueryWithClient[any](c, t, fmt.Sprintf(
				`{directory{withNewFile(path: "dagger-module.toml", contents: %q){withNewFile(path: "entrypoint/main.dang", contents: %q){asModuleSource{asModule{_entrypointRuntime%s{id}}}}}}}`,
				runtimeModuleManifest, takesRuntime(`raise "evaluated the runtime"`), tc.args,
			), nil)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// An entrypoint can declare both a runtime and a prebuild file: its calls get
// the one and find the other built.
func (ModuleSuite) TestModuleEntrypointRuntimeWithPrebuild(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const types = "  pub types: [TypeDef!]! {"
	entrypoint := fmt.Sprintf(runtimeEntrypoint, randomRuntime, ", runtime: Container",
		`(if (runtime == null) { "no runtime" } else { runtime.file("/built").contents + "+" + prebuild.contents.trimSpace })`)
	entrypoint = strings.Replace(entrypoint, types, fmt.Sprintf(`  pub prebuild: File! {
    container.from(%q).withExec(["sh", "-c", "cat /proc/sys/kernel/random/uuid > /pre"]).file("/pre")
  }

`, alpineImage)+types, 1)
	ctr := runtimeModule(goGitBase(t, c), entrypoint).WithNewFile("shared/nonce", rand.Text())

	first, firstCall := callBuilt(ctx, t, ctr, "one")
	require.Regexp(t, `^.+\+[0-9a-f-]{36}$`, first)
	second, secondCall := callBuilt(ctx, t, ctr, "two")
	require.NotEqual(t, firstCall, secondCall, "both calls ran")
	require.Equal(t, first, second)
}

// An entrypoint without sources is given the caller's workspace, which no key
// of the module covers: the engine neither evaluates its runtime nor passes
// one.
func (ModuleSuite) TestModuleEntrypointRuntimeNeedsSources(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	entrypoint := takesRuntime(`raise "evaluated the runtime"`)
	start, end := strings.Index(entrypoint, "  pub sources("), strings.Index(entrypoint, "  pub runtime:")
	entrypoint = strings.NewReplacer(
		"pub types:", "pub types(workspace: Workspace!):",
		"pub call(", "pub call(workspace: Workspace!, ",
	).Replace(entrypoint[:start] + entrypoint[end:])
	out, err := runtimeModule(goGitBase(t, c), entrypoint).
		With(daggerCallAt("shared", "built", "--tag", "x")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "no runtime@")
}

// One module loaded under two names has one implementation, but the names the
// engine gives its declarations differ, and a runtime can be built from them.
func (ModuleSuite) TestModuleEntrypointRuntimeByName(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dependent := func(ctr *core.Container, name, alias, field string) *core.Container {
		return ctr.
			WithNewFile(name+"/dagger-module.toml", fmt.Sprintf(`name = %[1]q
engineVersion = %[3]q
source = "."

[runtime]
source = "dang"

[[dependencies]]
name = %[2]q
source = "../shared"
`, name, alias, namingCut)).
			WithNewFile(name+"/main.dang", fmt.Sprintf(`type %s {
  pub built: String! {
    %s.built(tag: "x").split("@").takeFirst(1).join("")
  }
}
`, strings.ToUpper(name[:1])+name[1:], field))
	}
	// The API of the entrypoint's own version is the one with naming.
	ctr := runtimeModule(goGitBase(t, c), takesRuntime(`container.withNewFile("/built", currentModule.naming.typeNames(names: ["Thing"]).join(","))`)).
		WithNewFile("shared/entrypoint/dang.toml", runtimeModuleDangToml("2.1", namingCut)).
		WithNewFile("dagger.toml", "[modules.pa]\nsource = \"./pa\"\n[modules.pb]\nsource = \"./pb\"\n")
	ctr = dependent(ctr, "pa", "alias-one", "aliasOne")
	ctr = dependent(ctr, "pb", "alias-two", "aliasTwo")
	out, err := ctr.With(daggerQuery(`{ pa { built } pb { built } }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"pa": {"built": "AliasOneThing"}, "pb": {"built": "AliasTwoThing"}}`, out)
}

// An entrypoint whose call takes no runtime builds its own: the engine neither
// evaluates the member nor passes its result.
func (ModuleSuite) TestModuleEntrypointRuntimeNotTaken(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out, err := runtimeModule(goGitBase(t, c), fmt.Sprintf(runtimeEntrypoint, `raise "evaluated the runtime"`, "", `"own"`)).
		With(daggerCallAt("shared", "built", "--tag", "x")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "own@")
}

// A runtime that fails to build fails the call with the build's own error,
// values and all, under a span that names the module. The failure isn't kept: a
// later call builds the runtime again, and gets it once the module is fixed.
func (ModuleSuite) TestModuleEntrypointRuntimeBuildError(ctx context.Context, t *testctx.T) {
	entrypoint := takesRuntime(fmt.Sprintf(`container
      .from(%q)
      .withMountedDirectory("/src", currentModule.source)
      .withNewFile("/attempt", Random.string)
      .withExec(["sh", "-c", "test -f /src/fixed || { cat /attempt; echo no such package >&2; exit 7; }; echo fixed > /built"])`, alpineImage))

	t.Run("its values", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		mod := core.NewQuery(c).Directory().
			WithNewFile("dagger-module.toml", runtimeModuleManifest).
			WithNewFile("entrypoint/main.dang", entrypoint).
			WithNewFile("nonce", rand.Text())
		require.NoError(t, mod.AsModuleSource().AsModule().Serve(ctx))
		attempts := map[string]bool{}
		for _, tag := range []string{"one", "two"} {
			_, err := testutil.QueryWithClient[struct{ Shared struct{} }](c, t, fmt.Sprintf(`{shared{built(tag: %q)}}`, tag), nil)
			var execErr *core.ExecError
			require.ErrorAs(t, err, &execErr)
			require.Equal(t, 7, execErr.ExitCode)
			require.Equal(t, "no such package", execErr.Stderr)
			require.NotEmpty(t, execErr.Stdout)
			attempts[execErr.Stdout] = true
		}
		require.Len(t, attempts, 2, "each call built the runtime")
	})

	t.Run("its span, and a fixed module", func(ctx context.Context, t *testctx.T) {
		ctr := runtimeModule(goGitBase(t, connect(ctx, t)), entrypoint).WithNewFile("shared/nonce", rand.Text())
		logs, err := ctr.WithEnvVariable("NO_COLOR", "1").With(daggerExecFail("--progress=plain", "call", "-m", "shared", "built", "--tag", "one")).Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, logs, "build shared ERROR")
		require.Contains(t, logs, "no such package")

		runtime, _ := callBuilt(ctx, t, ctr.WithNewFile("shared/fixed", ""), "one")
		require.Equal(t, "fixed", strings.TrimSpace(runtime))
	})
}
