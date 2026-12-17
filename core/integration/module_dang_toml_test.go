package core

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

// dangTomlModule is a Git workspace holding the Dang SDK module tiny at tiny/,
// declaring engineVersion in its dagger.json, with main.dang holding source,
// plus extra files under the module directory, such as a dang.toml. A path
// starting with / is at the workspace root instead.
func dangTomlModule(t *testctx.T, c *dagger.Client, engineVersion, source string, files map[string]string) *core.Container {
	t.Helper()
	ctr := goGitBase(t, c).
		WithNewFile("tiny/dagger.json", `{"name":"tiny","engineVersion":"`+engineVersion+`","sdk":{"source":"dang"}}`).
		WithNewFile("tiny/main.dang", source)
	for path, contents := range files {
		if rootPath, ok := strings.CutPrefix(path, "/"); ok {
			ctr = ctr.WithNewFile(rootPath, contents)
			continue
		}
		ctr = ctr.WithNewFile("tiny/"+path, contents)
	}
	return ctr
}

// dangSelection is a Dang module that selects fields of an object with open
// and close, `.{ }` in Dang 1.0 and `.{{ }}` from Dang 2.0 on.
func dangSelection(open, close string) string {
	return `type Tiny {
  pub size: Int! {
    let info = Dagger.directory.withNewFile("hello.txt", "some text").file("hello.txt").` + open + `contents, size` + close + `
    info.size
  }
}
`
}

// A Dang SDK module's dang.toml wins over the engineVersion of its dagger.json:
// `[imports.Dagger] dagger` is its engine version. Without one, the
// engineVersion stays. The nearest dang.toml from the source directory up to
// the module directory counts, never one above it.
func (DangSuite) TestDangTomlEngineVersion(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := dangSelection("{{", "}}")

	for _, tc := range []struct {
		name     string
		manifest string
		files    map[string]string
		version  string
	}{
		{
			name:     "no dang.toml",
			manifest: "v0.21.9",
			version:  "v0.21.9",
		},
		{
			name:     "dang.toml without a Dagger import",
			manifest: "v0.21.9",
			files:    map[string]string{"dang.toml": "dang = \"2.1\"\n"},
			version:  "v0.21.9",
		},
		{
			name:     "dagger = true follows engineVersion",
			manifest: "v0.21.9",
			files:    map[string]string{"dang.toml": "[imports.Dagger]\ndagger = true\n"},
			version:  "v0.21.9",
		},
		{
			name:     "declared",
			manifest: "v0.21.9",
			files:    map[string]string{"dang.toml": "[imports.Dagger]\ndagger = \"v1.0.0-beta.20\"\n"},
			version:  "v1.0.0-beta.20",
		},
		{
			name:     "declared older than engineVersion",
			manifest: "v1.0.0-beta.20",
			files:    map[string]string{"dang.toml": "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \"0.21.9\"\n"},
			version:  "v0.21.9",
		},
		{
			name:     "a dang.toml above the module directory does not count",
			manifest: "v0.21.9",
			files:    map[string]string{"/dang.toml": "[imports.Dagger]\ndagger = \"v1.0.0-beta.20\"\n"},
			version:  "v0.21.9",
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := dangTomlModule(t, c, tc.manifest, source, tc.files).
				With(daggerExec("core", "module-source", "--ref-string", "tiny", "engine-version")).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.version, strings.TrimSpace(out))
		})
	}

	t.Run("module directory above a source directory", func(ctx context.Context, t *testctx.T) {
		out, err := goGitBase(t, c).
			WithNewFile("tiny/dagger.json", `{"name":"tiny","engineVersion":"v0.21.9","sdk":{"source":"dang"},"source":"src"}`).
			WithNewFile("tiny/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.20\"\n").
			WithNewFile("tiny/src/main.dang", source).
			With(daggerExec("core", "module-source", "--ref-string", "tiny", "engine-version")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "v1.0.0-beta.20", strings.TrimSpace(out))
	})

	t.Run("directory source ignores a dang.toml above the module", func(ctx context.Context, t *testctx.T) {
		version, err := core.NewQuery(c).Directory().
			WithNewFile("dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.20\"\n").
			WithNewFile("tiny/dagger.json", `{"name":"tiny","engineVersion":"v0.21.9","sdk":{"source":"dang"}}`).
			WithNewFile("tiny/main.dang", source).
			AsModuleSource(core.DirectoryAsModuleSourceOpts{SourceRootPath: "tiny"}).
			EngineVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, "v0.21.9", version)
	})

	// The engine version a dang.toml declares wins on load, but a config
	// write keeps the manifest's own, and the caching default that follows
	// from it.
	t.Run("config write keeps engineVersion", func(ctx context.Context, t *testctx.T) {
		for _, declared := range []string{"v1.0.0-beta.20", "v0.19.0"} {
			contents, err := core.NewQuery(c).Directory().
				WithNewFile("dagger.json", `{"name":"tiny","engineVersion":"v0.21.9","sdk":{"source":"dang"}}`).
				WithNewFile("dang.toml", "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \""+declared+"\"\n").
				WithNewFile("main.dang", source).
				AsModuleSource().
				WithName("renamed").
				GeneratedContextChangeset().
				Layer().
				File("dagger.json").
				Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, contents, `"engineVersion": "v0.21.9"`)
			require.NotContains(t, contents, declared)
			require.NotContains(t, contents, "disableDefaultFunctionCaching")
		}
	})

	t.Run("too new", func(ctx context.Context, t *testctx.T) {
		_, err := dangTomlModule(t, c, "v0.21.9", source, map[string]string{
			"dang.toml": "[imports.Dagger]\ndagger = \"v999.0.0\"\n",
		}).
			With(daggerCallAt("tiny", "size")).
			Sync(ctx)
		requireErrOut(t, err, "module requires dagger v999.0.0, but you have")
	})

	t.Run("mismatch warns", func(ctx context.Context, t *testctx.T) {
		var logs safeBuffer
		c := connect(ctx, t, dagger.WithLogOutput(&logs))
		modDir := t.TempDir()
		for name, contents := range map[string]string{
			"dagger.json": `{"name":"tiny","engineVersion":"v0.21.9","sdk":{"source":"dang"}}`,
			"dang.toml":   "[imports.Dagger]\ndagger = \"v1.0.0-beta.20\"\n",
			// Unique, so the module source is loaded, not cached.
			"main.dang": source + "# " + rand.Text() + "\n",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(modDir, name), []byte(contents), 0o644))
		}
		version, err := core.NewQuery(c).ModuleSource(modDir).EngineVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, "v1.0.0-beta.20", version)
		require.NoError(t, c.Close()) // close + flush logs
		require.Contains(t, logs.String(), `WARNING: module "tiny": dang.toml declares dagger v1.0.0-beta.20, but dagger.json declares engineVersion v0.21.9; using v1.0.0-beta.20 from dang.toml`)
	})
}

// Source and SDK mutations re-read the governing config, while an explicit
// engine override survives even when it originally equals the resolved version.
func (DangSuite) TestDangTomlVersionMutations(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const oldVersion = "v0.20.6"
	const manifestVersion = "v0.21.9"
	dir := core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{"name":"tiny","engineVersion":"`+manifestVersion+`","sdk":{"source":"dang"},"source":"a"}`).
		WithNewFile("a/dang.toml", "[imports.Dagger]\ndagger = \""+oldVersion+"\"\n").
		WithNewFile("a/main.dang", dangSelection("{", "}")).
		WithNewFile("b/dang.toml", "dang = \"1.0\"\n[imports.Dagger]\ndagger = \""+manifestVersion+"\"\n").
		WithNewFile("b/main.dang", dangSelection("{", "}")).
		WithNewFile("default/main.dang", dangSelection("{{", "}}")).
		WithNewFile("legacy/main.dang", dangSelection("{", "}"))
	src := dir.AsModuleSource()
	version := func(ctx context.Context, t *testctx.T, src *core.ModuleSource, want string) {
		t.Helper()
		got, err := src.EngineVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	loads := func(ctx context.Context, t *testctx.T, src *core.ModuleSource) {
		t.Helper()
		_, err := src.AsModule().Sync(ctx)
		require.NoError(t, err)
	}
	version(ctx, t, src, oldVersion)
	loads(ctx, t, src)

	t.Run("source config and manifest fallback", func(ctx context.Context, t *testctx.T) {
		version(ctx, t, src.WithSourceSubpath("b"), manifestVersion)
		loads(ctx, t, src.WithSourceSubpath("b")) // declared 1.0, despite the newer API
		version(ctx, t, src.WithSourceSubpath("default"), manifestVersion)
		loads(ctx, t, src.WithSourceSubpath("default")) // no config: default grammar is new
		version(ctx, t, src, oldVersion)                // mutations leave their receiver unchanged
	})

	t.Run("SDK switch and removal", func(ctx context.Context, t *testctx.T) {
		for _, sdk := range []string{"go", ""} {
			switched := src.WithSDK(sdk)
			version(ctx, t, switched, manifestVersion)
			version(ctx, t, switched.WithSDK("dang"), oldVersion)
			loads(ctx, t, switched.WithSDK("dang"))
			version(ctx, t, src.WithEngineVersion(oldVersion).WithSDK(sdk), oldVersion)
		}
	})

	t.Run("equal override survives source changes and config writes", func(ctx context.Context, t *testctx.T) {
		// Warm the ordinary chain first: equal effective versions must not
		// cause the override-bearing source to reuse its later mutations.
		version(ctx, t, src.WithSourceSubpath("b"), manifestVersion)
		overridden := src.WithEngineVersion(oldVersion).WithSourceSubpath("b")
		version(ctx, t, overridden, oldVersion)
		loads(ctx, t, overridden) // a declared grammar survives the override
		version(ctx, t, src.WithSourceSubpath("b").WithEngineVersion(oldVersion), oldVersion)

		layer := overridden.GeneratedContextChangeset().Layer()
		contents, err := layer.File("dagger.json").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, contents, `"engineVersion": "`+oldVersion+`"`)
		require.NotContains(t, contents, "disableDefaultFunctionCaching")
		// Reloading reads b/dang.toml again, not the API chain's override.
		fresh := dir.WithDirectory(".", layer).AsModuleSource()
		version(ctx, t, fresh, manifestVersion)
		loads(ctx, t, fresh)
	})

	t.Run("only default grammar follows the override", func(ctx context.Context, t *testctx.T) {
		// b declares 1.0; raising its engine version must not raise its grammar.
		loads(ctx, t, src.WithSourceSubpath("b").WithEngineVersion(engine.IdentifierCasingVersion))
		// Without a declaration, the final effective engine selects the grammar.
		loads(ctx, t, src.WithEngineVersion(oldVersion).WithSourceSubpath("legacy"))
		_, err := src.WithSourceSubpath("legacy").AsModule().Sync(ctx)
		require.Error(t, err, "the manifest's default grammar rejects legacy selection")
		_, err = src.WithEngineVersion(oldVersion).WithSourceSubpath("default").AsModule().Sync(ctx)
		require.Error(t, err, "the override's default grammar rejects modern selection")
	})
}

// The Dagger version a dang.toml declares selects the module's naming rules,
// like an engineVersion: a module whose dagger.json predates the naming cut
// (engine.IdentifierCasingVersion) gets the new rules from a dang.toml that
// declares the cut.
func (DangSuite) TestDangTomlNamingCut(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := `type Tiny {
  pub client: HttpClient! { HttpClient }
}

type HttpClient {
  pub ping: String! { "pong" }
}
`
	const workspace = "[modules.tiny]\nsource = \"tiny\"\n"
	for _, tc := range []struct {
		name     string
		files    map[string]string
		typeName string
	}{
		{name: "engineVersion before the cut", files: map[string]string{"/dagger.toml": workspace}, typeName: "TinyHttpClient"},
		{
			name: "dang.toml declares the cut",
			files: map[string]string{
				"/dagger.toml": workspace,
				"dang.toml":    "[imports.Dagger]\ndagger = \"" + engine.IdentifierCasingVersion + "\"\n",
			},
			typeName: "TinyHTTPClient",
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := dangTomlModule(t, c, "v1.0.0-beta.20", source, tc.files).
				With(daggerQuery(`{tiny{client{__typename ping}}}`)).
				Stdout(ctx)
			require.NoError(t, err)
			require.JSONEq(t, `{"tiny":{"client":{"__typename":"`+tc.typeName+`","ping":"pong"}}}`, out)
		})
	}
}

// A Dang SDK module is parsed as the Dang version its dang.toml declares.
// Without one, a module whose engineVersion predates Dang 2
// (engine.MinimumDangV2ModuleVersion) is Dang 1.0, where `.{ }` is selection,
// and a later one is Dang 2, where it is `.{{ }}`. The engine version a
// dang.toml declares picks that default too.
func (DangSuite) TestDangTomlDangVersion(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	legacy := dangSelection("{", "}")
	current := dangSelection("{{", "}}")

	for _, tc := range []struct {
		name     string
		manifest string
		source   string
		files    map[string]string
	}{
		{name: "old engineVersion is Dang 1.0", manifest: "v0.20.6", source: legacy},
		{name: "new engineVersion is current Dang", manifest: "v0.21.9", source: current},
		{
			name:     "old engineVersion, dang.toml without keys",
			manifest: "v0.20.6",
			source:   legacy,
			files:    map[string]string{"dang.toml": ""},
		},
		{
			name:     "old engineVersion declares Dang 2.1",
			manifest: "v0.20.6",
			source:   current,
			files:    map[string]string{"dang.toml": "dang = \"2.1\"\n"},
		},
		{
			name:     "new engineVersion declares Dang 1.0",
			manifest: "v0.21.9",
			source:   legacy,
			files:    map[string]string{"dang.toml": "dang = \"1.0\"\n"},
		},
		{
			name:     "old engineVersion, dang.toml declares a new engine",
			manifest: "v0.20.6",
			source:   current,
			files:    map[string]string{"dang.toml": "[imports.Dagger]\ndagger = \"v0.21.9\"\n"},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := dangTomlModule(t, c, tc.manifest, tc.source, tc.files).
				With(daggerCallAt("tiny", "size")).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "9", strings.TrimSpace(out))
		})
	}

	for _, tc := range []struct {
		name     string
		manifest string
		source   string
		files    map[string]string
	}{
		{name: "old engineVersion rejects Dang 2 selection", manifest: "v0.20.6", source: current},
		{name: "new engineVersion rejects Dang 1.0 selection", manifest: "v0.21.9", source: legacy},
		{
			name:     "declared Dang 2.1 rejects Dang 1.0 selection",
			manifest: "v0.20.6",
			source:   legacy,
			files:    map[string]string{"dang.toml": "dang = \"2.1\"\n"},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := dangTomlModule(t, c, tc.manifest, tc.source, tc.files).
				With(daggerCallAt("tiny", "size")).
				Sync(ctx)
			require.Error(t, err)
		})
	}

	t.Run("too new", func(ctx context.Context, t *testctx.T) {
		_, err := dangTomlModule(t, c, "v0.21.9", current, map[string]string{"dang.toml": "dang = \"99.0\"\n"}).
			With(daggerCallAt("tiny", "size")).
			Sync(ctx)
		requireErrOut(t, err, "module requires Dang 99.0, but this Dagger engine supports Dang")
		requireErrOut(t, err, "upgrade Dagger")
	})

	// Dang reads a dang.toml above the module directory, which the engine
	// does not: the module's own versions decide all the same.
	t.Run("directory source ignores a dang version above the module", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Directory().
			WithNewFile("dang.toml", "dang = \"1.0\"\n").
			WithNewFile("tiny/dagger.json", `{"name":"tiny","engineVersion":"v0.21.9","sdk":{"source":"dang"}}`).
			WithNewFile("tiny/main.dang", current).
			AsModuleSource(core.DirectoryAsModuleSourceOpts{SourceRootPath: "tiny"}).
			AsModule().
			Sync(ctx)
		require.NoError(t, err)
	})

	// Fields without a type annotation are typed by inferring their values,
	// which the SDK of the Dang v1 line did when loading a module's types.
	t.Run("Dang 1.0 fields typed by their values", func(ctx context.Context, t *testctx.T) {
		out, err := dangTomlModule(t, c, "v0.20.6", `type Tiny {
  pub tags = ["a", "b"]
  pub greeting = "hello, " + "world"
}
`, nil).
			With(daggerCallAt("tiny", "greeting")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello, world", strings.TrimSpace(out))
	})

	// Names later versions took: `rescue` was an ordinary identifier before
	// Dang 2.1 reserved it, and a module's own `loop` shadows the builtin.
	t.Run("Dang 1.0 names later versions took", func(ctx context.Context, t *testctx.T) {
		out, err := dangTomlModule(t, c, "v0.20.6", `let loop = 2

type Tiny {
  pub rescue: Int! = 1
  pub total(rescue: Int! = 3): Int! { rescue + loop }
}
`, map[string]string{"/dagger.toml": "[modules.tiny]\nsource = \"tiny\"\n"}).
			With(daggerQuery(`{tiny{total rescue}}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"tiny":{"total":5,"rescue":1}}`, out)
	})
}

// dangTypePattern is a Dang module whose rescue clause has the type pattern
// pattern, `e: Error` before Dang 2.4 and `e: Error!` from Dang 2.4 on.
func dangTypePattern(pattern string) string {
	return `type Tiny {
  pub size: Int! {
    (Dagger.directory.withNewFile("hello.txt", "some text").file("hello.txt").size) rescue {
      ` + pattern + ` => 0
    }
  }
}
`
}

// dangInterpolation is a Dang module whose size is the length of a string
// with `${...}` in it: 9 from Dang 2.5 on, which interpolates it, and 12
// before, which keeps it literal.
const dangInterpolation = `type Tiny {
  pub size: Int! { "${12345}6789".length }
}
`

// A Dang SDK module that declares no Dang version is pinned to the one the
// engines of its engineVersion evaluated it as: Dang 2.1 before
// v1.0.0-beta.28, where a type pattern may leave out the `!`, and Dang 2.5
// from it on, where it must not and strings interpolate `${...}`.
// v1.0.0-beta.27 is the last version before the cut.
//
// An engine caps a module's view, and so its default Dang version, at its own
// version, so the modules run on a nested dev engine that reports
// v1.0.0-beta.28, as an engine of that release will.
func (DangSuite) TestDangTomlTypePatternVersion(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const before, from = "v1.0.0-beta.27", "v1.0.0-beta.28"
	bare := dangTypePattern("e: Error")
	banged := dangTypePattern("e: Error!")
	onEngine := withDevEngineVersion(ctx, t, c, from)
	call := func(ctr *core.Container) *core.Container {
		return ctr.WithExec([]string{"dagger", "call", "-m", "tiny", "size"}, core.ContainerWithExecOpts{
			DisableDaggerInDagger: true,
		})
	}

	for _, tc := range []struct {
		name     string
		manifest string
		source   string
		files    map[string]string
		want     string // empty: "9"
	}{
		{name: "before Dang 2.5, bare", manifest: before, source: bare},
		{name: "before Dang 2.5, bare, dang.toml without keys", manifest: before, source: bare, files: map[string]string{"dang.toml": ""}},
		{name: "before Dang 2.5, banged", manifest: before, source: banged},
		{name: "before Dang 2.5, no interpolation", manifest: before, source: dangInterpolation, want: "12"},
		{name: "Dang 2.5, banged", manifest: from, source: banged},
		{name: "Dang 2.5, banged, dang.toml without keys", manifest: from, source: banged, files: map[string]string{"dang.toml": ""}},
		{name: "Dang 2.5, interpolation", manifest: from, source: dangInterpolation},
		{name: "Dang 2.5 engine declares Dang 2.1, bare", manifest: from, source: bare, files: map[string]string{"dang.toml": "dang = \"2.1\"\n"}},
		{name: "Dang 2.5 engine declares Dang 2.4, no interpolation", manifest: from, source: dangInterpolation, files: map[string]string{"dang.toml": "dang = \"2.4\"\n"}, want: "12"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := dangTomlModule(t, c, tc.manifest, tc.source, tc.files).
				With(onEngine).
				With(call).
				Stdout(ctx)
			require.NoError(t, err)
			want := tc.want
			if want == "" {
				want = "9"
			}
			require.Equal(t, want, strings.TrimSpace(out))
		})
	}

	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{name: "Dang 2.5, bare"},
		{name: "Dang 2.5, bare, dang.toml without keys", files: map[string]string{"dang.toml": ""}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := dangTomlModule(t, c, from, bare, tc.files).
				With(onEngine).
				With(call).
				Sync(ctx)
			requireErrOut(t, err, "write `e: Error! =>`")
		})
	}
}

// withDevEngineVersion points a container's dagger CLI at a nested dev engine
// that reports version, as futureClient does. Its execs must disable nesting
// (DisableDaggerInDagger) to reach that engine.
func withDevEngineVersion(ctx context.Context, t *testctx.T, c *dagger.Client, version string) core.WithContainerFunc {
	t.Helper()
	devEngine := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", version)
	}))
	endpoint, err := devEngine.Endpoint(ctx, core.ServiceEndpointOpts{Port: 1234, Scheme: "tcp"})
	require.NoError(t, err)
	return func(ctr *core.Container) *core.Container {
		return ctr.
			WithServiceBinding("dev-engine", devEngine).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", endpoint).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", version)
	}
}

// A module whose manifest has a native entrypoint runs on the Dang SDK. Its
// dang.toml declares its Dagger version and, under that import, the modules it
// depends on, which its code calls by name. Its main object is the type named
// after it, whatever type comes first.
func (DangSuite) TestNativeModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const manifest = "name = \"ci\"\n\n[entrypoint]\nkind = \"native\"\n"

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("greeter/dagger-module.toml", "name = \"greeter\"\n\n[entrypoint]\nkind = \"native\"\n").
		WithNewFile("greeter/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n\n[imports.Dagger.modules.word]\nsource = \"../word\"\n").
		WithNewFile("greeter/main.dang", "type Greeter {\n  hello: String! {\n    word.value\n  }\n}\n").
		WithNewFile("word/dagger-module.toml", "name = \"word\"\n\n[entrypoint]\nkind = \"native\"\n").
		WithNewFile("word/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n").
		WithNewFile("word/main.dang", "type Word {\n  value: String! {\n    \"hello\"\n  }\n}\n"))
	gitHost, err := gitDaemon.Hostname(ctx)
	require.NoError(t, err)
	greeterPin, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	ctr := goGitBase(t, c).
		WithServiceBinding(gitHost, gitDaemon).
		WithNewFile("dagger.toml", "[modules.ci]\nsource = \".dagger/modules/ci\"\n").
		WithNewFile(".dagger/modules/prefs/dagger-module.toml", "name = \"prefs\"\n\n[runtime]\nsource = \"dang\"\n").
		WithNewFile(".dagger/modules/prefs/main.dang", "type Prefs {\n  pub name: String! {\n    \"team\"\n  }\n}\n").
		WithNewFile(".dagger/modules/ci/dagger-module.toml", manifest).
		WithNewFile(".dagger/modules/ci/dang.toml", `[imports.Dagger]
dagger = "v1.0.0-beta.32"

[imports.Dagger.modules.prefs]
source = "../prefs"

[imports.Dagger.modules.greeter]
source = "`+repoURL+`#main:greeter"
pin = "`+greeterPin+`"
`).
		WithNewFile(".dagger/modules/ci/main.dang", `type Alpha {
  value: String! {
    "alpha"
  }
}

type Ci {
  greeting: String! {
    greeter.hello + ", " + prefs.name
  }
}
`)

	t.Run("call", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.With(daggerCallAt("ci", "greeting")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello, team", strings.TrimSpace(out))
	})

	t.Run("functions", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.With(daggerFunctions("-m", "ci")).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "greeting")
		require.NotContains(t, out, "value")
	})

	t.Run("dependency by name from inside the module", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.WithWorkdir(".dagger/modules/ci").With(daggerCallAt("prefs", "name")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "team", strings.TrimSpace(out))
	})

	t.Run("engine version", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.With(daggerQuery(`{moduleSource(refString: ".dagger/modules/ci") {engineVersion withSdk(source: "") {engineVersion}}}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"moduleSource": {"engineVersion": "v1.0.0-beta.32", "withSdk": {"engineVersion": "v1.0.0-beta.32"}}}`, out)
	})

	t.Run("no dang.toml", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.WithoutFile(".dagger/modules/ci/dang.toml").With(daggerCallAt("ci", "greeting")).Sync(ctx)
		requireErrOut(t, err, "a native module requires dang.toml")
	})
}
