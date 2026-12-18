package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"dagger.io/dagger/core"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// dependencyEntrypoint is a Dang entrypoint whose call returns a dependency's
// value, with an optional member spliced in with %s. Its types and call take
// a nullable workspace, which the engine passes only without sources.
const dependencyEntrypoint = `type Entrypoint implements ModuleEntrypoint {
%s
  pub types(workspace: Workspace): [TypeDef!]! {
    [
      typeDef
        .withObject("App")
        .withConstructor(function("", typeDef.withObject("App")))
        .withFunction(function("Greet", typeDef.withKind(TypeDefKind.STRING_KIND))),
    ]
  }

  pub call(
    workspace: Workspace,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else if (fnName == "Greet") {
      (JSON.encode(dep.greeting) :: JSON!)
    } else {
      raise "unknown function: " + fnName
    }
  }
}
`

// A version 2 manifest lists the dependencies of its module's entrypoint,
// and the entrypoint's schema holds them, so its calls reach them: a Go
// module's generated entrypoint builds the module with dagger/go this way.
// With a sources member, the engine type-checks the whole entrypoint when it
// evaluates the sources, against a schema that holds them too.
func (ModuleSuite) TestDangModuleEntrypointDependencies(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name   string
		member string
	}{
		{name: "call"},
		{name: "with sources", member: `  pub sources(workspace: Workspace!): Directory! {
    directory.withDirectory(workspace.cwd, workspace.directory(".", gitignore: true))
  }
`},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			out, err := goGitBase(t, c).
				WithNewFile("dagger.toml", `[modules.app]
source = ".dagger/modules/app"
`).
				WithNewFile(".dagger/modules/dep/dagger-module.toml", `name = "dep"

[runtime]
source = "dang"
`).
				WithNewFile(".dagger/modules/dep/main.dang", `type Dep {
  pub greeting: String! {
    "hello from dep"
  }
}
`).
				WithNewFile(".dagger/modules/app/dagger-module.toml", `name = "app"

[[dependencies]]
name = "dep"
source = "../dep"

[entrypoint]
kind = "dang"
source = "./entrypoint"
`).
				WithNewFile(".dagger/modules/app/entrypoint/main.dang", fmt.Sprintf(dependencyEntrypoint, tc.member)).
				With(daggerCallAt("app", "greet")).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "hello from dep", strings.TrimSpace(out))
		})
	}
}

// An entrypoint's dependencies feed only the entrypoint: its calls reach
// them, but the module's own schema, which its code and generated bindings
// see, holds the core alone, and the module doesn't list them. So a Go
// module whose entrypoint builds it with dagger/go doesn't take dagger/go's
// names, such as go, into its own schema, or its callers'.
func (ModuleSuite) TestDangModuleEntrypointDependenciesFeedOnlyTheEntrypoint(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := goGitBase(t, c).
		WithNewFile("dagger.toml", `[modules.app]
source = ".dagger/modules/app"
`).
		WithNewFile(".dagger/modules/dep/dagger-module.toml", `name = "dep"

[runtime]
source = "dang"
`).
		WithNewFile(".dagger/modules/dep/main.dang", `type Dep {
  pub greeting: String! {
    "hello from dep"
  }
}
`).
		WithNewFile(".dagger/modules/app/dagger-module.toml", `name = "app"

[[dependencies]]
name = "dep"
source = "../dep"

[entrypoint]
kind = "dang"
source = "./entrypoint"
`).
		WithNewFile(".dagger/modules/app/entrypoint/main.dang", fmt.Sprintf(dependencyEntrypoint, ""))
	requireEntrypointOnlyDependency(ctx, t, ctr)
}

// An entrypoint's dang.toml can declare its dependencies too, as a native
// module's does, and they feed only the entrypoint. They come from the
// dang.toml that governs the entrypoint: the modules of a file above the
// module don't leak in, and a module's own dang.toml that declares none keeps
// them there. The modules that the module's own declares feed its code, as a
// Go module's root dang.toml does. A relative source is relative to the file.
// A name the manifest declares too is refused.
func (ModuleSuite) TestDangModuleEntrypointDangTomlDependencies(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const ghost = "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n\n[imports.Dagger.modules.ghost]\nsource = \"./ghost\"\n"
	const manifest = "name = \"app\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n"
	ctr := goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.app]\nsource = \".dagger/modules/app\"\n").
		WithNewFile(".dagger/modules/dang.toml", ghost).
		WithNewFile(".dagger/modules/dep/dagger-module.toml", "name = \"dep\"\n\n[runtime]\nsource = \"dang\"\n").
		WithNewFile(".dagger/modules/dep/main.dang", "type Dep {\n  pub greeting: String! {\n    \"hello from dep\"\n  }\n}\n").
		WithNewFile(".dagger/modules/app/dagger-module.toml", manifest).
		WithNewFile(".dagger/modules/app/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n").
		WithNewFile(".dagger/modules/app/entrypoint/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n\n[imports.Dagger.modules.dep]\nsource = \"../../dep\"\n").
		WithNewFile(".dagger/modules/app/entrypoint/main.dang", fmt.Sprintf(dependencyEntrypoint, ""))
	requireEntrypointOnlyDependency(ctx, t, ctr)

	t.Run("declared in the manifest too", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.
			WithNewFile(".dagger/modules/app/dagger-module.toml", "name = \"app\"\n\n[[dependencies]]\nname = \"dep\"\nsource = \"../dep\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
			With(daggerCallAt("app", "greet")).
			Sync(ctx)
		requireErrOut(t, err, `dependency "dep" is declared in both dagger-module.toml and`)
	})

	t.Run("declared in the module's own dang.toml", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithNewFile(".dagger/modules/other/dagger-module.toml", "name = \"other\"\n\n[runtime]\nsource = \"dang\"\n").
			WithNewFile(".dagger/modules/other/main.dang", "type Other {\n  pub greeting: String! {\n    \"hello from other\"\n  }\n}\n").
			WithNewFile(".dagger/modules/app/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n\n[imports.Dagger.modules.other]\nsource = \"../other\"\n").
			With(daggerQuery(`{moduleSource(refString:".dagger/modules/app"){asModule{dependencies{name}}}}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `"other"`, "the module lists its own dang.toml's dependency")
		require.NotContains(t, out, `"dep"`, "the module doesn't list its entrypoint's dependency")
	})
}

// requireEntrypointOnlyDependency asserts that the app module's entrypoint
// reaches its dependency dep, which the module's own schema and dependencies
// leave out.
func requireEntrypointOnlyDependency(ctx context.Context, t *testctx.T, ctr *core.Container) {
	t.Helper()
	out, err := ctr.With(daggerCallAt("app", "greet")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "hello from dep", strings.TrimSpace(out), "the entrypoint reaches its dependency")

	out, err = ctr.With(daggerQuery(`{moduleSource(refString:".dagger/modules/app"){introspectionSchemaJson{contents} asModule{dependencies{name}}}}`)).Stdout(ctx)
	require.NoError(t, err)
	var resp struct {
		ModuleSource struct {
			IntrospectionSchemaJSON struct {
				Contents string `json:"contents"`
			} `json:"introspectionSchemaJson"`
			AsModule struct {
				Dependencies []struct {
					Name string `json:"name"`
				} `json:"dependencies"`
			} `json:"asModule"`
		} `json:"moduleSource"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	var deps []string
	for _, dep := range resp.ModuleSource.AsModule.Dependencies {
		deps = append(deps, dep.Name)
	}
	// A Dang module lists itself among its dependencies.
	require.NotContains(t, deps, "dep", "the module doesn't list its entrypoint's dependency")
	types := parseSchemaContents(t, resp.ModuleSource.IntrospectionSchemaJSON.Contents).typeNames()
	require.Contains(t, types, "Container", "the module's schema holds the core")
	require.NotContains(t, types, "Dep", "the module's schema doesn't hold its entrypoint's dependency")
}
