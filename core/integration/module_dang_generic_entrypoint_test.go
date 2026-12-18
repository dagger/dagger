package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"dagger.io/dagger/core"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// genericEntrypoint is an entrypoint that serves any Dang module: its types,
// description and call forward to moduleReflect, which runs the module's own
// Dang program as a native module's runs. Its sources is in another file,
// genericEntrypointSources, which the whole entrypoint type-checks with.
const genericEntrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub sources(workspace: Workspace!): Directory! {
    moduleSources(workspace)
  }

  pub types: [TypeDef!]! {
    moduleReflect.typeDefIndexes.map { i => moduleReflect.typeDef(index: i) }
  }

  pub description: String! {
    moduleReflect.description
  }

  pub call(receiverType: String!, receiverValue: JSON, fnName: String!, fnArgs: JSON!, callDigest: String): JSON! {
    (moduleReflect.call(
      receiverType: receiverType,
      receiverValue: (receiverValue :: Dagger.JSON),
      fnName: fnName,
      fnArgs: (fnArgs :: Dagger.JSON!),
    ) :: JSON!)
  }
}
`

const genericEntrypointSources = `pub moduleSources(workspace: Workspace!): Directory! {
  directory
    .withDirectory(workspace.cwd, workspace.directory(".", gitignore: true))
    .withDirectory(workspace.cwd, workspace.directory(".", include: ["**/dang.toml"], gitignore: false))
}
`

const genericEntrypointVersions = "dang = \"2.5\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.33\"\n"

// cachedFunction appends an entry to a cache volume and lists what it holds,
// with the image for its exec.
const cachedFunction = `
  """
  Appends an entry to a cache volume and lists what it holds.
  """
  pub cached(volume: String!, entry: String!): String! {
    container.from(%[1]q)
      .withMountedCache("/cache", cacheVolume(volume))
      .withEnvVariable("ENTRY", entry)
      .withExec(["sh", "-c", "echo $ENTRY >> /cache/log; sort /cache/log | tr '\\n' ' '"])
      .stdout
  }
`

// genericEntrypointProgram is one Dang program that the tests run through the
// generic entrypoint and as a native module, with the image for its execs.
const genericEntrypointProgram = `"""
Runs the same through a generic entrypoint and natively.
"""
type App {
  """
  Says hello.
  """
  pub greet(name: String! = "world"): String! {
    "Hello, " + name + "!"
  }

  """
  Greets through the dependency the module's dang.toml declares.
  """
  pub viaDep(name: String!): String! {
    dep.greet(name: name)
  }

  """
  Returns an object.
  """
  pub counter(start: Int! = 1): Counter! {
    Counter(value: start)
  }

  """
  Runs an exec.
  """
  pub run(msg: String!): String! {
    container.from(%[1]q).withExec(["sh", "-c", "echo ran: " + msg]).stdout
  }
` + cachedFunction + `
  """
  Fails.
  """
  pub fails: String! {
    raise "it failed"
  }

  """
  The greeting works.
  """
  pub greets: Void @check {
    if (greet(name: "check") != "Hello, check!") {
      raise "unexpected greeting"
    }
    null
  }
}

"""
A counter.
"""
type Counter {
  pub value: Int!

  """
  The next counter.
  """
  pub next: Counter! {
    Counter(value: value + 1)
  }
}
`

// otherProgram is a module named other, which shares a cache volume name
// with genericEntrypointProgram's.
const otherProgram = "type Other {" + cachedFunction + "}\n"

// withGenericEntrypoint writes a module named name in dir whose code is in
// its codeDir, run through the generic entrypoint, with the module's own
// dang.toml when moduleDangToml is set.
func withGenericEntrypoint(dir, name, codeDir, program, moduleDangToml string) core.WithContainerFunc {
	return func(c *core.Container) *core.Container {
		entrypointDir := path.Join(codeDir, "internal/dagger/entrypoint")
		c = c.
			WithNewFile(path.Join(dir, "dagger-module.toml"), fmt.Sprintf("name = %q\n\n[entrypoint]\nkind = \"dang\"\nsource = %q\n", name, entrypointDir)).
			WithNewFile(path.Join(dir, entrypointDir, "dang.toml"), genericEntrypointVersions).
			WithNewFile(path.Join(dir, entrypointDir, "entrypoint.dang"), genericEntrypoint).
			WithNewFile(path.Join(dir, entrypointDir, "sources.dang"), genericEntrypointSources).
			WithNewFile(path.Join(dir, codeDir, "main.dang"), program)
		if moduleDangToml != "" {
			c = c.WithNewFile(path.Join(dir, codeDir, "dang.toml"), moduleDangToml)
		}
		return c
	}
}

// A Dang module whose generic entrypoint forwards to moduleReflect runs as
// the same module does natively: the same functions, calls, dependencies,
// execs, checks and errors. Its code's cache volumes are its own, as a native
// module's are. Its code can be in a subdirectory, and it needs no dang.toml
// of its own. Its own dang.toml's dependencies feed its code, and its
// entrypoint's feed the entrypoint alone. A module can't take the names that
// moduleReflect serves its entrypoint.
func (DangSuite) TestGenericEntrypoint(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	program := fmt.Sprintf(genericEntrypointProgram, alpineImage)
	dependsOnDep := func(source string) string {
		return genericEntrypointVersions + fmt.Sprintf("\n[imports.Dagger.modules.dep]\nsource = %q\n", source)
	}
	ctr := goGitBase(t, c).
		WithNewFile("dep/dagger-module.toml", "name = \"dep\"\n\n[entrypoint]\nkind = \"native\"\n").
		WithNewFile("dep/dang.toml", genericEntrypointVersions).
		WithNewFile("dep/main.dang", "type Dep {\n  pub greet(name: String!): String! {\n    \"Hello from dep, \" + name + \"!\"\n  }\n}\n").
		With(withGenericEntrypoint("generic", "app", ".", program, dependsOnDep("../dep"))).
		WithNewFile("native/dagger-module.toml", "name = \"app\"\n\n[entrypoint]\nkind = \"native\"\n").
		WithNewFile("native/dang.toml", dependsOnDep("../dep")).
		WithNewFile("native/main.dang", program).
		With(withGenericEntrypoint("subdir", "app", "src", program, dependsOnDep("../../dep"))).
		With(withGenericEntrypoint("other", "other", ".", fmt.Sprintf(otherProgram, alpineImage), ""))

	// Each kind's per-call time, measured before the parallel subtests run,
	// on calls whose results nothing caches, alternating kinds so that both
	// see the same engine load.
	const calls = 5
	durations := map[string]time.Duration{}
	for _, mod := range []string{"generic", "native"} {
		_, err := ctr.With(daggerFunctions("-m", mod)).Sync(ctx)
		require.NoError(t, err)
	}
	run := rand.Text()
	for i := range calls {
		for _, mod := range []string{"generic", "native"} {
			name := fmt.Sprintf("%s-%s-%d", run, mod, i)
			began := time.Now()
			out, err := ctr.With(daggerCallAt(mod, "greet", "--name", name)).Stdout(ctx)
			durations[mod] += time.Since(began)
			require.NoError(t, err)
			require.Equal(t, "Hello, "+name+"!", strings.TrimSpace(out))
		}
	}
	generic, native := durations["generic"]/calls, durations["native"]/calls
	t.Logf("per-call time: generic entrypoint %s, native %s", generic, native)

	// Each of these runs on both kinds, which return the same.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "call with arguments", args: []string{"greet", "--name", "Yves"}, want: "Hello, Yves!"},
		{name: "call with defaults", args: []string{"greet"}, want: "Hello, world!"},
		{name: "object", args: []string{"counter", "--start", "41", "next", "value"}, want: "42"},
		{name: "dependency", args: []string{"via-dep", "--name", "dep"}, want: "Hello from dep, dep!"},
		{name: "exec", args: []string{"run", "--msg", "parity"}, want: "ran: parity"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			for _, mod := range []string{"generic", "native", "subdir"} {
				out, err := ctr.With(daggerCallAt(mod, tc.args...)).Stdout(ctx)
				require.NoError(t, err, mod)
				require.Equal(t, tc.want, strings.TrimSpace(out), mod)
			}
		})
	}

	t.Run("functions", func(ctx context.Context, t *testctx.T) {
		native, err := ctr.With(daggerFunctions("-m", "native")).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, native, "via-dep")
		generic, err := ctr.With(daggerFunctions("-m", "generic")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, native, generic)
	})

	t.Run("check", func(ctx context.Context, t *testctx.T) {
		for _, mod := range []string{"generic", "native"} {
			out, err := ctr.With(daggerExec("--progress=report", "check", "-m", mod, "--generated=false", "app:greets")).CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.Contains(t, out, "1 passed", mod)
		}
	})

	t.Run("function error", func(ctx context.Context, t *testctx.T) {
		for _, mod := range []string{"generic", "native"} {
			_, err := ctr.With(daggerCallAt(mod, "fails")).Sync(ctx)
			requireErrOut(t, err, "it failed")
		}
	})

	t.Run("type error", func(ctx context.Context, t *testctx.T) {
		const broken = "type App {\n  pub greet: String! {\n    notDefinedAnywhere\n  }\n}\n"
		for _, mod := range []string{"generic", "native"} {
			_, err := ctr.WithNewFile(mod+"/main.dang", broken).With(daggerCallAt(mod, "greet")).Sync(ctx)
			requireErrOut(t, err, `"notDefinedAnywhere" not found`)
		}
	})

	t.Run("cache volumes", func(ctx context.Context, t *testctx.T) {
		volume := "generic-entrypoint-" + rand.Text()
		for _, step := range []struct{ mod, entry, want string }{
			{mod: "generic", entry: "a", want: "a"},
			{mod: "generic", entry: "b", want: "a b"},
			{mod: "other", entry: "c", want: "c"},
		} {
			out, err := ctr.With(daggerCallAt(step.mod, "cached", "--volume", volume, "--entry", step.entry)).Stdout(ctx)
			require.NoError(t, err, step.mod)
			require.Equal(t, step.want, strings.TrimSpace(out), step.mod)
		}
	})

	t.Run("own and entrypoint dependencies", func(ctx context.Context, t *testctx.T) {
		// The entrypoint's dang.toml declares tool, for the entrypoint alone,
		// and the module's own declares dep, for the module's code.
		hybrid := ctr.
			WithNewFile("tool/dagger-module.toml", "name = \"tool\"\n\n[entrypoint]\nkind = \"native\"\n").
			WithNewFile("tool/dang.toml", genericEntrypointVersions).
			WithNewFile("tool/main.dang", "type Tool {\n  pub hi: String! {\n    \"hi\"\n  }\n}\n").
			With(withGenericEntrypoint("hybrid", "app", ".", program, dependsOnDep("../dep"))).
			WithNewFile("hybrid/internal/dagger/entrypoint/dang.toml", genericEntrypointVersions+"\n[imports.Dagger.modules.tool]\nsource = \"../../../../tool\"\n")
		out, err := hybrid.With(daggerCallAt("hybrid", "via-dep", "--name", "both")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello from dep, both!", strings.TrimSpace(out))

		out, err = hybrid.With(daggerQuery(`{moduleSource(refString:"hybrid"){introspectionSchemaJson{contents}}}`)).Stdout(ctx)
		require.NoError(t, err)
		var resp struct {
			ModuleSource struct {
				IntrospectionSchemaJSON struct {
					Contents string `json:"contents"`
				} `json:"introspectionSchemaJson"`
			} `json:"moduleSource"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		types := parseSchemaContents(t, resp.ModuleSource.IntrospectionSchemaJSON.Contents).typeNames()
		require.Contains(t, types, "Dep", "the module's schema holds its own dependency")
		require.NotContains(t, types, "Tool", "the module's schema doesn't hold its entrypoint's dependency")

		_, err = hybrid.
			WithNewFile("hybrid/internal/dagger/entrypoint/dang.toml", dependsOnDep("../../../../dep")).
			With(daggerCallAt("hybrid", "greet")).
			Sync(ctx)
		requireErrOut(t, err, `dependency "dep" is declared in both hybrid/internal/dagger/entrypoint/dang.toml and hybrid/dang.toml`)
	})

	t.Run("gitignored dang.toml", func(ctx context.Context, t *testctx.T) {
		// The module's code runs from what the entrypoint's sources returns,
		// which holds the dang.toml files whatever .gitignore says.
		out, err := ctr.
			WithNewFile(".gitignore", "dang.toml\n").
			With(withGenericEntrypoint("ignored", "app", ".", program, dependsOnDep("../dep"))).
			With(daggerCallAt("ignored", "via-dep", "--name", "ignored")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello from dep, ignored!", strings.TrimSpace(out))
	})

	t.Run("gitignored entrypoint dang.toml", func(ctx context.Context, t *testctx.T) {
		// Before sources, the entrypoint's own dang.toml is ignored, so the
		// module's governs the entrypoint, and its dependency feeds the
		// entrypoint alone, not both.
		out, err := ctr.
			WithNewFile(".gitignore", "partial/internal/dagger/entrypoint/dang.toml\n").
			With(withGenericEntrypoint("partial", "app", ".", "type App {\n  pub greet: String! {\n    \"hello\"\n  }\n}\n", dependsOnDep("../dep"))).
			With(daggerCallAt("partial", "greet")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(out))
	})

	t.Run("reserved names", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.
			With(withGenericEntrypoint("reserved", "module-reflect", ".", "type ModuleReflect {\n  pub hi: String! {\n    \"hi\"\n  }\n}\n", "")).
			With(daggerCallAt("reserved", "hi")).
			Sync(ctx)
		requireErrOut(t, err, "type ModuleReflect is reserved for SDK entrypoints")
	})

	t.Run("only an entrypoint sees moduleReflect", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.With(daggerQuery(`{moduleReflect{typeDefIndexes}}`)).Sync(ctx)
		requireErrOut(t, err, "moduleReflect")
		_, err = ctr.
			WithNewFile("native/main.dang", "type App {\n  pub reach: [Int!]! {\n    moduleReflect.typeDefIndexes\n  }\n}\n").
			With(daggerCallAt("native", "reach")).
			Sync(ctx)
		requireErrOut(t, err, `"moduleReflect" not found`)
	})
}
