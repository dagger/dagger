package core

// These tests cover `dagger generate`, which runs module generator functions
// that write files back to the caller's workspace. They verify listing and
// running generators from SDK modules, legacy compat blueprints, and
// workspace-installed modules.
//
// See also:
// - checks_test.go: check discovery and execution.
// - workspace_modules_test.go: installing modules into workspaces.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/containerd/continuity/fs"
	"github.com/creack/pty"
	workspacecfg "github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/dagger/util/lockfile"
	"github.com/dagger/testctx"
	"github.com/iancoleman/strcase"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type GeneratorsSuite struct{}

func TestGenerators(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(GeneratorsSuite{})
}

func (GeneratorsSuite) TestGenerateWithRootModuleFlagTTY(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	modDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "dagger-module.toml"), []byte(`name = "writer"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "main.dang"), []byte(`type Writer {
  pub write(ws: Workspace!): Changeset! @generate {
    let before = ws.directory(".")
    before.withNewFile("generated.txt", "generated\n").changes(before)
  }
}
`), 0o644))

	console, err := newTUIConsole(t, 30*time.Second)
	require.NoError(t, err)
	defer console.Close()
	tty := console.Tty()
	require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 24, Cols: 120}))
	cmd := hostDaggerCommandRaw(ctx, t, workdir, "--workspace", workdir, "-m", modDir, "generate", "-y")
	cmd.Env = append(cmd.Env, "DAGGER_PROGRESS=tty")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	require.NoError(t, cmd.Start())
	go console.ExpectEOF()

	// The broken CLI finishes discovery, then waits forever in a second Run
	// on the same frontend. Bound the process rather than the output reader:
	// the TUI can keep redrawing while the command makes no progress.
	timedOut := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	err = cmd.Wait()
	require.True(t, timedOut.Stop(), "generate hung after filter discovery")
	require.NoError(t, err)
	contents, err := os.ReadFile(filepath.Join(workdir, "generated.txt"))
	require.NoError(t, err)
	require.Equal(t, "generated\n", string(contents))
}

func generatorsTestEnv(t *testctx.T, c *dagger.Client) (*core.Container, error) {
	return specificTestEnv(t, c, "generators")
}

// SDK-scope generation needs a complete workspace view, but the host side of
// that view must still prune ignored content before filesync walks it.
func (GeneratorsSuite) TestGenerateDoesNotUploadGitignoredFiles(ctx context.Context, t *testctx.T) {
	fixture, err := filepath.Abs("testdata/workspaces/sdk-scope-generation")
	require.NoError(t, err)
	workdir := t.TempDir()
	require.NoError(t, fs.CopyDir(workdir, fixture))
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(
		filepath.Join(workdir, ".gitignore"),
		[]byte("**/.venv/\n"),
		0o644,
	))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, ".venv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".venv", "should-not-upload"), []byte("ignored\n"), 0o644))
	sdkCache := filepath.Join(workdir, ".dagger", "modules", "scope-sdk", ".venv")
	require.NoError(t, os.Mkdir(sdkCache, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sdkCache, "should-not-upload-inside-sdk"), []byte("ignored\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".dagger/modules/scope-sdk/dagger.json"), []byte(`{
  "name": "scope-sdk", "engineVersion": "v1.0.0-beta.11", "sdk": "dang",
  "dependencies": [{"name": "shared", "source": "../shared"}]
}`), 0o644))
	shared := filepath.Join(workdir, ".dagger/modules/shared")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "dagger.json"), []byte(`{"name":"shared","sdk":"dang"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "main.dang"), []byte("type Shared { pub value: String! { \"ok\" } }\n"), 0o644))

	// Inspect the context loaded for the SDK itself, before it generates files.
	sdkFile := filepath.Join(workdir, ".dagger/modules/scope-sdk/main.dang")
	sdkCode, err := os.ReadFile(sdkFile)
	require.NoError(t, err)
	sdkCode = []byte(strings.Replace(string(sdkCode), "let generated = if (isModule)", `let generated = if (currentModule.contextDirectory.exists(".dagger/modules/scope-sdk/.venv/should-not-upload-inside-sdk")) {
      raise "generation loaded the nested ignored cache"
    } else if (!currentModule.contextDirectory.exists(".dagger/modules/scope-sdk/main.dang")) {
      raise "generation context is missing the SDK source"
    } else if (isModule)`, 1))
	require.NoError(t, os.WriteFile(sdkFile, sdkCode, 0644))

	var logs safeBuffer
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, append(sink.clientOpts(), dagger.WithWorkdir(workdir), dagger.WithLogOutput(&logs), dagger.WithVerbosity(2))...)
	empty, err := core.NewQuery(c).CurrentWorkspace().SDK("test").Generate().Changeset().IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)
	require.NoError(t, c.Close())
	require.NotRegexp(t, `(?m)^\d+\s+:\s+(?:┆\s+)*\.venv(?:\s+DONE.*)?$`, logs.String(), "generate must not upload gitignored content")

	// A host read without an include makes the client walk every gitignored
	// file. Only the local SDK's context directory needs the whole root.
	var wholeRootReads int
	sink.read(func(db *dagui.DB) {
		for _, span := range db.Spans.Order {
			// A call's exec span repeats the call's name and arguments.
			if span.Name != "Host.directory" || span.Passthrough {
				continue
			}
			args := map[string]bool{}
			for _, arg := range span.Call().GetArgs() {
				args[arg.GetName()] = true
			}
			if args["gitignore"] && !args["include"] {
				wholeRootReads++
			}
		}
	})
	require.Equal(t, 1, wholeRootReads)
}

func (GeneratorsSuite) TestGeneratorsDirectSDK(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-generators"},
		{"typescript", "hello-with-generators-ts"},
		{"python", "hello-with-generators-py"},
		{"java", "hello-with-generators-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			modGen, err := generatorsTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.WithWorkdir(tc.path)

			t.Run("list", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerExec("generate", "-l", "-f=link")).
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "generateFiles")
				require.Contains(t, out, "generateOtherFiles")
				require.Contains(t, out, "emptyChangeset")
				require.Contains(t, out, "changesetFailure")
				require.Contains(t, out, "otherGenerators.genThings")
			})

			t.Run("generate single", func(ctx context.Context, t *testctx.T) {
				modGen := modGen
				exists, err := modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.False(t, exists)

				modGen = modGen.
					With(daggerExec("generate", "generate-files", "-y", "--progress=plain"))
				out, err := modGen.
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.NotContains(t, out, "no changes to apply")

				exists, err = modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.True(t, exists)
			})

			t.Run("generate multiple", func(ctx context.Context, t *testctx.T) {
				modGen := modGen
				exists, err := modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.False(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.False(t, exists)

				modGen = modGen.
					With(daggerExec("generate", "generate-*", "-y", "--progress=plain"))
				out, err := modGen.
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.NotContains(t, out, "no changes to apply")

				exists, err = modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.True(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.True(t, exists)
			})

			t.Run("empty changeset", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerExec("generate", "empty-changeset", "-y", "--progress=plain")).
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "no changes to apply")
			})

			t.Run("error", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					WithExec([]string{"dagger", "generate", "changeset-failure", "-y", "--progress=plain"}, core.ContainerWithExecOpts{
						Expect: core.ReturnTypeAny,
					}).
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.Regexp(t, strcase.ToCamel(tc.path)+`\.changesetFailure.*ERROR`, out)
				require.Contains(t, out, "could not generate the changeset")
			})
		})
	}
}

func (GeneratorsSuite) TestGenerateValidationRejectsBadSignature(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("wrong return type", func(ctx context.Context, t *testctx.T) {
		modGen, err := generatorsTestEnv(t, c)
		require.NoError(t, err)
		modGen = modGen.WithWorkdir("badgenerate-return")

		// badgenerate-return's @generate returns Directory!, which must be
		// rejected at module load.
		out, err := modGen.
			With(daggerExecFail("functions")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "@generate functions must return the core Changeset! type")

		// generate tolerates load failures by default (best-effort), but
		// --require-load turns the skipped module fatal.
		out, err = modGen.
			With(daggerExecFail("generate", "-l", "--require-load")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "could not be loaded")
	})

	t.Run("required arg", func(ctx context.Context, t *testctx.T) {
		modGen, err := generatorsTestEnv(t, c)
		require.NoError(t, err)
		modGen = modGen.WithWorkdir("badgenerate-arg")

		// badgenerate-arg's @generate declares a required `name: String!`, which
		// must be rejected at module load.
		out, err := modGen.
			With(daggerExecFail("functions")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "@generate functions must be callable with no arguments")
	})
}

func (GeneratorsSuite) TestGenerateApplyDisposition(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)
	modGen = modGen.WithWorkdir("hello-with-generators")
	agent := modGen.WithEnvVariable("CODEX_CI", "1")

	t.Run("agent requires an explicit choice before running", func(ctx context.Context, t *testctx.T) {
		failed := agent.With(daggerExecFail("generate", "generate-files"))
		out, err := failed.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "requires an explicit changeset choice")
		require.Contains(t, out, "-y/--auto-apply")
		require.Contains(t, out, "--no-apply")

		exists, err := failed.Exists(ctx, "foo")
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("agent list mode does not require a choice", func(ctx context.Context, t *testctx.T) {
		out, err := agent.
			With(daggerExec("generate", "-l", "-f=link")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "generateFiles")
	})

	t.Run("no apply previews without exporting", func(ctx context.Context, t *testctx.T) {
		previewed := agent.With(daggerExec("generate", "generate-files", "--no-apply"))
		out, err := previewed.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "foo")
		require.Contains(t, out, "Generated changes were not applied (--no-apply).")

		exists, err := previewed.Exists(ctx, "foo")
		require.NoError(t, err)
		require.False(t, exists)
	})

	for _, progress := range []string{"report", "plain"} {
		t.Run(progress+" mode cannot wait for confirmation", func(ctx context.Context, t *testctx.T) {
			failed := modGen.With(daggerExecFail("generate", "generate-files", "--progress="+progress))
			out, err := failed.CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.Contains(t, out, "interactive prompts are unavailable in this session")
			require.Contains(t, out, "-y/--auto-apply")
			require.Contains(t, out, "--no-apply")

			exists, err := failed.Exists(ctx, "foo")
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}

// A generator whose changeset evaluates lazily and whose backing exec fails must
// surface that failure -- the command, its stderr, and its exit code -- to the
// user of `dagger generate`, rather than a bare "exit code: N" with the detail
// hidden. Artifact evaluation must keep the generator's execution visible.
// Regression for #13606; the rendered-attribution half (a red generator row)
// is pinned by the generate-fail golden in dagql/idtui.
func (GeneratorsSuite) TestGeneratorLazyExecFailureSurfacesStderr(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)
	modGen = modGen.WithWorkdir("hello-with-generators")

	out, err := modGen.
		WithExec([]string{"dagger", "generate", "lazy-exec-failure", "-y", "--progress=plain"}, core.ContainerWithExecOpts{
			Expect: core.ReturnTypeAny,
		}).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "STDERR_ONLY_MARKER") // stderr surfaced
	require.Contains(t, out, "exit code: 3")       // exit code surfaced
	require.Contains(t, out, "sh -c")              // failed command surfaced
}

func (GeneratorsSuite) TestGeneratorsViaLegacyBlueprintConfig(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-generators"},
		{"typescript", "hello-with-generators-ts"},
		{"python", "hello-with-generators-py"},
		{"java", "hello-with-generators-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			modGen, err := generatorsTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.WithWorkdir("app").
				WithNewFile("dagger.json", `{"name":"app","blueprint":{"name":"blueprint","source":"../`+tc.path+`"}}`)

			t.Run("list", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerExec("generate", "-l", "-f=link")).
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "generateFiles")
				require.Contains(t, out, "generateOtherFiles")
			})

			t.Run("generate", func(ctx context.Context, t *testctx.T) {
				modGen := modGen
				exists, err := modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.False(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.False(t, exists)

				modGen = modGen.
					With(daggerExec("generate", "generate-*", "-y", "--progress=plain"))
				out, err := modGen.
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.NotContains(t, out, "no changes to apply")

				exists, err = modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.True(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.True(t, exists)
			})
		})
	}
}

func (GeneratorsSuite) TestGeneratorsInstalledInWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-generators"},
		{"typescript", "hello-with-generators-ts"},
		{"python", "hello-with-generators-py"},
		{"java", "hello-with-generators-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			modGen, err := generatorsTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.
				WithWorkdir("app").
				// Installing a module creates the workspace.
				With(daggerExec("module", "install", "../"+tc.path))

			t.Run("list", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerExec("generate", "-l", "-f=link")).
					CombinedOutput(ctx)
				require.NoError(t, err)
				prefix := "dag://#" + strcase.ToCamel(tc.path) + "."
				require.Contains(t, out, prefix+"generateFiles")
				require.Contains(t, out, prefix+"generateOtherFiles")
			})

			t.Run("generate", func(ctx context.Context, t *testctx.T) {
				modGen := modGen
				exists, err := modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.False(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.False(t, exists)

				modGen = modGen.
					With(daggerExec("generate", tc.path+":generate-*", "-y", "--progress=plain"))
				out, err := modGen.
					CombinedOutput(ctx)
				require.NoError(t, err)
				require.NotContains(t, out, "no changes to apply")

				exists, err = modGen.Exists(ctx, "foo")
				require.NoError(t, err)
				require.True(t, exists)
				exists, err = modGen.Exists(ctx, "bar")
				require.NoError(t, err)
				require.True(t, exists)
			})
		})
	}
}

func (GeneratorsSuite) TestGeneratorArtifactsSyncWithNestedSDKCodegen(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-lifecycle")
	require.NoError(t, err)

	modGen := goGitBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithDirectory(".dagger/modules/module-max-lifecycle", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("dagger.toml", `[modules.consumer]
source = ".dagger/modules/consumer"
main = true

[modules.go-sdk]
source = ".dagger/modules/module-max-lifecycle"

[modules.target-alias]
source = "target"

[modules.leaf]
source = "leaf"

[sdks.go]
module = "go-sdk"

[sdks.go.scopes."."]
is-module = true
name = "demo"
clients = ["./target"]

[sdks.go.scopes.target]
is-module = true
name = "target"
clients = ["./leaf"]

[sdks.go.scopes.leaf]
is-module = true
name = "leaf"
`).
		WithNewFile(".dagger/modules/consumer/dagger.json", `{
  "name": "consumer",
  "engineVersion": "latest",
  "sdk": { "source": "go" },
  "source": "."
}`).
		WithNewFile(".dagger/modules/consumer/main.go", `package main

import (
	"context"

	"dagger/consumer/internal/dagger/core"
)

type Consumer struct{}

func (m *Consumer) SyncGenerators(ctx context.Context, workspace *core.Workspace) (string, error) {
	items, err := workspace.Artifacts().FilterTypes([]string{"Generator"}).AsGenerators(ctx)
	if err != nil { return "", err }
	var changes []*core.Changeset
	for _, generator := range items {
		changes = append(changes, generator.Changeset())
	}
	_, err = dag.Changeset().WithChangesets(changes).Sync(ctx)
	if err != nil { return "", err }

	return "ok", nil
}
`)

	// One synthetic generator reconciles complete SDK scopes. The target scope
	// runs before the root scope because the root client targets it.
	listOut, err := modGen.
		With(daggerNonNestedExec("generate", "-l", "-f=link")).
		Stdout(ctx)
	require.NoError(t, err)
	var goSDKGenerators []string
	for _, path := range listedItemPaths(ctx, t, modGen.Directory("/work").AsWorkspace(), listOut) {
		if strings.HasPrefix(path, "go-sdk/") {
			goSDKGenerators = append(goSDKGenerators, path)
		}
	}
	require.Equal(t, []string{"go-sdk/generate"}, goSDKGenerators)

	synced := modGen.With(daggerNonNestedExec("call", "sync-generators"))
	out, err := synced.CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "ok")

	generated := modGen.With(daggerNonNestedExec("generate", "-y"))
	rootMarker, err := generated.File("internal/dagger/sdk-module-max.gen.txt").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, rootMarker, "for demo")
	targetMarker, err := generated.File("target/internal/dagger/sdk-module-max.gen.txt").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, targetMarker, "for target")
	clientMarker, err := generated.File("internal/dagger/clients/target.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, clientMarker, "Code generated by module-max-lifecycle")

	// Workspace update must run the target scope before the root scope. The
	// target scope is a client scope too, and the root cannot load it after its
	// module manifest is removed until that scope runs again.
	withoutGeneratedTarget := generated.WithoutFile("target/dagger-module.toml")
	workspaceUpdated := withoutGeneratedTarget.
		WithEnvVariable("DAGGER_PROGRESS", "plain").
		With(daggerNonNestedExec("lock", "update"))
	out, err = workspaceUpdated.CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "update lock entries")
	require.Contains(t, out, "generate go scope target")
	require.Contains(t, out, "generate go scope .")
	clientMarker, err = workspaceUpdated.File("internal/dagger/clients/target.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, clientMarker, "Code generated by module-max-lifecycle")
	_, err = workspaceUpdated.File("target/dagger-module.toml").Contents(ctx)
	require.NoError(t, err)

	withoutClientMarker := generated.WithoutFile("internal/dagger/clients/target.gen.go")

	workspaceUpdatedWithoutGeneration := withoutClientMarker.With(daggerNonNestedExec("lock", "update", "--no-generate"))
	exists, err := workspaceUpdatedWithoutGeneration.Exists(ctx, "internal/dagger/clients/target.gen.go")
	require.NoError(t, err)
	require.False(t, exists)

	moduleUpdated := withoutClientMarker.With(daggerNonNestedExec("module", "update", "target-alias"))
	clientMarker, err = moduleUpdated.File("internal/dagger/clients/target.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, clientMarker, "Code generated by module-max-lifecycle")

	removed := generated.With(daggerNonNestedExec("module", "client", "rm", "./target", "-y"))
	exists, err = removed.Exists(ctx, "internal/dagger/clients/target.gen.go")
	require.NoError(t, err)
	require.False(t, exists)

	added := removed.With(daggerNonNestedExec("module", "client", "add", "--sdk=go", "./target", "-y"))
	config, err := added.File("dagger.toml").Contents(ctx)
	require.NoError(t, err)
	addedCfg, err := workspacecfg.ParseConfig([]byte(config))
	require.NoError(t, err)
	require.Equal(t, []string{"./target"}, addedCfg.SDKs["go"].Scopes["."].Clients)
	clientMarker, err = added.File("internal/dagger/clients/target.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, clientMarker, "Code generated by module-max-lifecycle")

	clientUpdated := added.
		WithoutFile("internal/dagger/clients/target.gen.go").
		With(daggerNonNestedExec("module", "client", "update", "./target", "-y"))
	clientMarker, err = clientUpdated.File("internal/dagger/clients/target.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, clientMarker, "Code generated by module-max-lifecycle")
}

// A freshly initialized module scope must accept a client without an
// intervening `dagger generate`. Both `module init` and `module client add`
// return a workspace that the CLI reloads by ID before diffing it, so the
// client path must carry that workspace's overlay back for the CLI to see and
// write the changes.
func (GeneratorsSuite) TestSDKModuleClientAddAfterInit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-lifecycle")
	require.NoError(t, err)

	base := goGitBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithDirectory("go-sdk", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("dep/dagger-module.toml", `name = "dep"
engineVersion = "latest"

[runtime]
  source = "dang"
`).
		WithNewFile("dep/main.dang", `type Dep {
  hello: String! = "hello"
}
`).
		WithNewFile("dagger.toml", `[modules.go-sdk]
source = "go-sdk"

[sdks.go]
module = "go-sdk"
`)

	requireScopeClients := func(ctx context.Context, t *testctx.T, ctr *core.Container, scope string, clients []string) {
		t.Helper()
		contents, err := ctr.File("/work/dagger.toml").Contents(ctx)
		require.NoError(t, err)
		cfg, err := workspacecfg.ParseConfig([]byte(contents))
		require.NoError(t, err)
		require.Equal(t, clients, cfg.SDKs["go"].Scopes[scope].Clients)
	}

	t.Run("workspace root scope", func(ctx context.Context, t *testctx.T) {
		added := base.
			With(daggerNonNestedExec("--auto-apply", "module", "init", "go", "--name", "app", "--path", ".")).
			With(daggerNonNestedExec("--auto-apply", "module", "client", "add", "--sdk=go", "./dep"))

		out, err := added.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "no changes to apply")

		requireScopeClients(ctx, t, added, ".", []string{"./dep"})
		client, err := added.File("/work/internal/dagger/clients/dep.gen.go").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, client, "Code generated by module-max-lifecycle")

		// The generator path resolves the recorded target from
		// Artifact.value rather than from Workspace.withClient.
		regenerated := added.
			WithoutFile("/work/internal/dagger/clients/dep.gen.go").
			With(daggerNonNestedExec("generate", "-y"))
		out, err = regenerated.CombinedOutput(ctx)
		require.NoError(t, err, out)
		client, err = regenerated.File("/work/internal/dagger/clients/dep.gen.go").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, client, "Code generated by module-max-lifecycle")
	})

	t.Run("subdirectory scope", func(ctx context.Context, t *testctx.T) {
		added := base.
			With(daggerNonNestedExec("--auto-apply", "module", "init", "go", "--name", "app2")).
			WithWorkdir("/work/.dagger/modules/app2").
			With(daggerNonNestedExec("--auto-apply", "module", "client", "add", "--sdk=go", "../../../dep"))

		out, err := added.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "no changes to apply")

		requireScopeClients(ctx, t, added, ".dagger/modules/app2", []string{"./dep"})
		client, err := added.File("/work/.dagger/modules/app2/internal/dagger/clients/dep.gen.go").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, client, "Code generated by module-max-lifecycle")
	})
}

func (GeneratorsSuite) TestSDKModuleClientUpdateRefreshesLockAndRegenerates(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-lifecycle")
	require.NoError(t, err)

	// Both updates must resolve the same branch tip. Public main can advance
	// between them, so serve a repository owned by this test instead.
	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger-module.toml", `name = "wolfi"

[runtime]
source = "dang"
`).
		WithNewFile("main.dang", `type Wolfi {
  pub hello: String! { "hello" }
}
`))
	gitDaemon, err = gitDaemon.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := gitDaemon.Stop(stopCtx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err, "stop client-update git fixture")
	})
	gitHost, err := gitDaemon.Hostname(ctx)
	require.NoError(t, err)
	// The CLI uses a separate engine session, so its Git resolver does not
	// inherit the fixture's DNS search domain.
	gitIP := resolveServiceIP(ctx, t, c, gitHost)
	target := strings.Replace(repoURL, gitHost, gitIP, 1) + "#main"
	base := goGitBase(t, c).
		WithServiceBinding(gitHost, gitDaemon).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithDirectory(".dagger/modules/module-max-lifecycle", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("dagger.toml", `[modules.go-sdk]
source = ".dagger/modules/module-max-lifecycle"

[sdks.go]
module = "go-sdk"

[sdks.go.scopes."."]
name = "demo"
clients = ["`+target+`"]
`)

	seeded := base.With(daggerNonNestedExec("module", "client", "update", target, "-y"))
	out, err := seeded.CombinedOutput(ctx)
	require.NoError(t, err, out)
	initialLock, err := seeded.File("dagger.lock").Contents(ctx)
	require.NoError(t, err)

	parsed, err := lockfile.Parse([]byte(initialLock))
	require.NoError(t, err)
	stale := lockfile.New()
	staleCommit := strings.Repeat("0", 40)
	var resolvedCommit string
	for _, entry := range parsed.Entries() {
		value := entry.Value
		if resolvedCommit == "" && len(value) == 40 && strings.HasPrefix(entry.Operation, "git") {
			for _, input := range entry.Inputs {
				input, ok := input.(string)
				if ok && strings.Contains(input, gitIP) {
					resolvedCommit = value
					value = staleCommit
					break
				}
			}
		}
		require.NoError(t, stale.Set(entry.Namespace, entry.Operation, entry.Inputs, value))
	}
	require.NotEmpty(t, resolvedCommit, initialLock)
	staleLockBytes, err := stale.Marshal()
	require.NoError(t, err)
	staleLock := string(staleLockBytes)
	require.Contains(t, staleLock, staleCommit)
	updated := seeded.
		WithNewFile("dagger.lock", staleLock).
		WithoutFile("internal/dagger/clients/wolfi.gen.go").
		With(daggerNonNestedExec("module", "client", "update", target, "-y"))
	out, err = updated.CombinedOutput(ctx)
	require.NoError(t, err, out)

	marker, err := updated.File("internal/dagger/clients/wolfi.gen.go").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, marker, "Code generated by module-max-lifecycle")

	updatedLock, err := updated.File("dagger.lock").Contents(ctx)
	require.NoError(t, err)
	require.NotContains(t, updatedLock, staleCommit)
	require.Contains(t, updatedLock, resolvedCommit)
}

func (GeneratorsSuite) TestSDKModuleInitDefaults(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-lifecycle")
	require.NoError(t, err)

	const config = `[modules.go-sdk]
source = ".dagger/modules/module-max-lifecycle"

[modules.target-alias]
source = "target"

[sdks.go]
module = "go-sdk"
`

	base := goGitBase(t, c).
		WithDirectory("/work/apps/shop/.dagger/modules/module-max-lifecycle", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("/work/apps/shop/dagger.toml", config).
		WithNewFile("/work/apps/shop/target/dagger-module.toml", `name = "target"
engineVersion = "latest"

[runtime]
source = "dang"
`).
		WithNewFile("/work/apps/shop/target/main.dang", `type Target {
  hello: String! { "hello" }
}
`).
		WithNewFile("/work/apps/shop/internal/.keep", "").
		WithWorkdir("/work/apps/shop/internal").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))

	t.Run("lists installed SDKs", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerNonNestedExec("module", "init", "--help")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "Initialize a new module for development with an SDK")
		require.Contains(t, out, "dagger module init SDK [flags]")
		require.Contains(t, out, "AVAILABLE SDKs")
		require.NotContains(t, out, "dagger module recommend")
		require.NotContains(t, out, "AVAILABLE COMMANDS")
		require.Contains(t, out, "go")
		require.NotContains(t, out, "EXAMPLES")

		out, err = base.With(daggerNonNestedExec("module", "client", "add", "--help")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "AVAILABLE COMMANDS")
		require.Contains(t, out, "--sdk SDK")
		require.Contains(t, out, "available: go")
		require.NotContains(t, out, "EXAMPLES")
	})

	requireSDKGuidance := func(t *testctx.T, out string) {
		t.Helper()
		require.Contains(t, out, "dagger module recommend")
		require.Contains(t, out, "dagger module search --sdk")
		require.Contains(t, out, "dagger module install dagger.io/sdk/dang")
	}

	const configPath = "/work/apps/shop/dagger.toml"
	empty := base.WithNewFile(configPath, "")
	t.Run("explains when no SDK is installed", func(ctx context.Context, t *testctx.T) {
		for _, args := range [][]string{{"module", "init", "--help"}, {"module", "init"}} {
			out, err := empty.With(daggerNonNestedExec(args...)).CombinedOutput(ctx)
			require.NoError(t, err, out)
			requireSDKGuidance(t, out)
			require.NotContains(t, out, "AVAILABLE COMMANDS")
		}
	})

	t.Run("lists no SDKs and explains how to find one on stderr", func(ctx context.Context, t *testctx.T) {
		for _, workspace := range []*core.Container{base.WithoutFile(configPath), empty} {
			listed := workspace.With(daggerNonNestedExec("sdk", "list"))
			out, err := listed.Stdout(ctx)
			require.NoError(t, err)
			require.Empty(t, out)
			stderr, err := listed.Stderr(ctx)
			require.NoError(t, err)
			requireSDKGuidance(t, stderr)
		}
	})

	t.Run("lists SDK sources", func(ctx context.Context, t *testctx.T) {
		listed := base.With(daggerNonNestedExec("sdk", "list"))
		out, err := listed.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "SDK  SOURCE\ngo   .dagger/modules/module-max-lifecycle\n", out)
		stderr, err := listed.Stderr(ctx)
		require.NoError(t, err)
		require.NotContains(t, stderr, "dagger module recommend")
	})

	t.Run("client add prefers a deeper detected scope", func(ctx context.Context, t *testctx.T) {
		added := base.
			WithNewFile("/work/apps/shop/dagger.toml", config+`
[sdks.go.scopes."."]
`).
			WithNewFile("/work/apps/shop/internal/go.mod", "module example.com/internal\n\ngo 1.25\n").
			With(daggerNonNestedExec("module", "client", "add", "--sdk=go", "../target", "-y"))
		out, err := added.CombinedOutput(ctx)
		require.NoError(t, err, out)

		contents, err := added.File("/work/apps/shop/dagger.toml").Contents(ctx)
		require.NoError(t, err)
		cfg, err := workspacecfg.ParseConfig([]byte(contents))
		require.NoError(t, err)
		require.Empty(t, cfg.SDKs["go"].Scopes["."].Clients)
		require.Equal(t, []string{"./target"}, cfg.SDKs["go"].Scopes["internal"].Clients)
	})

	t.Run("scope information prefers a deeper recorded scope", func(ctx context.Context, t *testctx.T) {
		selected := base.
			WithNewFile("/work/apps/shop/dagger.toml", config+`
[sdks.go.scopes."internal/project"]
is-module = true
name = "project"
`).
			WithNewFile("/work/apps/shop/go.mod", "module example.com/shop\n\ngo 1.25\n").
			WithNewFile("/work/apps/shop/internal/project/subdir/.keep", "").
			WithWorkdir("/work/apps/shop/internal/project/subdir")

		out, err := selected.
			With(daggerNonNestedExec("module", "client", "scope", "--sdk", "go")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "apps/shop/internal/project\n", out)
	})

	t.Run("requires an installed SDK", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerNonNestedExecFail("module", "init", "missing", "-y")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `unknown command "missing" for "dagger module init"`)
	})

	t.Run("infers name and path", func(ctx context.Context, t *testctx.T) {
		initialized := base.
			WithNewFile("/work/apps/shop/go.mod", "module example.com/shop\n\ngo 1.25\n").
			With(daggerNonNestedExec("module", "init", "go", "-y"))
		out, err := initialized.CombinedOutput(ctx)
		require.NoError(t, err, out)

		require.Contains(t, out, `Automatically installed module "shop-dev" as the workspace main.`)

		moduleRoot := "/work/apps/shop/.dagger/modules/shop-dev"
		_, err = initialized.File(moduleRoot + "/dagger-module.toml").Contents(ctx)
		require.NoError(t, err)
		marker, err := initialized.File(moduleRoot + "/internal/dagger/sdk-module-max.gen.txt").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, marker, "for shop-dev")

		config, err := initialized.File("/work/apps/shop/dagger.toml").Contents(ctx)
		require.NoError(t, err)
		parsed, err := workspacecfg.ParseConfig([]byte(config))
		require.NoError(t, err)
		require.True(t, parsed.Modules["shop-dev"].Main)
		require.Contains(t, config, `[sdks.go.scopes.".dagger/modules/shop-dev"]`)
		require.NotContains(t, config, `name = "shop-dev"`)
		require.Empty(t, parsed.SDKs["go"].Scopes[".dagger/modules/shop-dev"].Name)

		regenerated := initialized.
			WithoutFile(moduleRoot + "/internal/dagger/sdk-module-max.gen.txt").
			WithWorkdir("/work/apps/shop").
			With(daggerNonNestedExec("generate", "-y"))
		marker, err = regenerated.File(moduleRoot + "/internal/dagger/sdk-module-max.gen.txt").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, marker, "for shop-dev")
	})

	t.Run("rejects a second inferred main", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			WithNewFile("/work/apps/shop/dagger.toml", config+`
[modules.existing]
source = "target"
main = true
`).
			With(daggerNonNestedExecFail("module", "init", "go", "-y")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `workspace already has main module "existing"; pass --name to initialize an additional namespaced module`)
	})
}

func (GeneratorsSuite) TestSDKModuleCanWriteAboveScope(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-workspace-writer")
	require.NoError(t, err)

	workspace := goGitBase(t, c).
		WithDirectory("/work/sdk", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("/work/app/dagger.toml", `[modules.workspace-writer]
source = "../sdk"

[sdks.test]
module = "workspace-writer"

[sdks.test.scopes."generated/demo"]
is-module = true
name = "demo"
`).
		WithWorkdir("/work/app").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))

	workspace = workspace.WithNewFile("/work/app/generated/demo/sub/.keep", "")
	for _, cwd := range []string{"/work/app", "/work/app/generated/demo", "/work/app/generated/demo/sub"} {
		t.Run(cwd, func(ctx context.Context, t *testctx.T) {
			base := workspace.WithWorkdir(cwd)
			preview := base.With(daggerNonNestedExec("generate", "--no-apply"))
			out, err := preview.CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.Contains(t, out, "go.mod")
			exists, err := preview.Exists(ctx, "/work/app/go.mod")
			require.NoError(t, err)
			require.False(t, exists)

			generated := base.With(daggerNonNestedExec("generate", "-y"))
			out, err = generated.CombinedOutput(ctx)
			require.NoError(t, err, out)
			goMod, err := generated.File("/work/app/go.mod").Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, goMod, "module example.com/demo")
			_, err = generated.File("/work/app/generated/demo/dagger-module.toml").Contents(ctx)
			require.NoError(t, err)

			// Its staleness check gives the same files, at the same place.
			fixed := base.With(daggerNonNestedExecFail("check", "-y"))
			out, err = fixed.CombinedOutput(ctx)
			require.NoError(t, err, out)
			goMod, err = fixed.File("/work/app/go.mod").Contents(ctx)
			require.NoError(t, err, out)
			require.Contains(t, goMod, "module example.com/demo")
		})
	}

	config, err := workspace.File("/work/app/dagger.toml").Contents(ctx)
	require.NoError(t, err)
	mixed := workspace.
		WithNewFile("/work/app/dagger.toml", config+`
[modules.regular]
source = "../regular"
`).WithNewFile("/work/regular/dagger-module.toml", `name = "regular"
engineVersion = "latest"
[runtime]
source = "dang"
`).WithNewFile("/work/regular/main.dang", `type Regular {
  output: String! = "regular.txt"
  pub generate(ws: Workspace!): Changeset! @generate {
    let cwd = ws.directory(".")
    cwd.withNewFile(output, "regular output").changes(cwd)
  }
}`)
	for _, cwd := range []string{"/work/app", "/work/app/generated/demo/sub"} {
		t.Run("mixed generators at "+cwd, func(ctx context.Context, t *testctx.T) {
			generated := mixed.WithWorkdir(cwd).With(daggerNonNestedExec("generate", "-y"))
			out, err := generated.CombinedOutput(ctx)
			require.NoError(t, err, out)
			contents, err := generated.File(filepath.Join(cwd, "regular.txt")).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "regular output", contents)
			_, err = generated.File("/work/app/go.mod").Contents(ctx)
			require.NoError(t, err)
		})
	}
	t.Run("one-off module replaces the SDK main", func(ctx context.Context, t *testctx.T) {
		const cwd = "/work/app/generated/demo/sub"
		config := strings.Replace(config, `source = "../sdk"`, `source = "../sdk"
main = true`, 1)
		generated := mixed.WithNewFile("/work/app/dagger.toml", config).
			WithWorkdir(cwd).
			WithEnvVariable("DAGGER_MODULE", "/work/regular").
			With(daggerNonNestedExec("generate", "-y"))
		out, err := generated.CombinedOutput(ctx)
		require.NoError(t, err, out)
		contents, err := generated.File(cwd + "/regular.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "regular output", contents)
		_, err = generated.File("/work/app/go.mod").Contents(ctx)
		require.NoError(t, err)
	})
	t.Run("mixed generator conflict", func(ctx context.Context, t *testctx.T) {
		failed := mixed.WithNewFile("/work/app/dagger.toml", config+`
[modules.regular]
source = "../regular"
settings.output = "go.mod"
`).With(daggerNonNestedExecFail("generate", "-y"))
		out, err := failed.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "conflict")
		exists, err := failed.Exists(ctx, "/work/app/go.mod")
		require.NoError(t, err)
		require.False(t, exists)
	})
}

func (GeneratorsSuite) TestSDKModuleDefaultModulePath(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-workspace-writer")
	require.NoError(t, err)

	workspace := goGitBase(t, c).
		WithDirectory("/work/sdk", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("/work/app/dagger.toml", `[modules.workspace-writer]
source = "../sdk"

[sdks.test]
module = "workspace-writer"
`).
		WithWorkdir("/work/app").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))

	initialized := workspace.With(daggerNonNestedExec("module", "init", "test", "--name", "demo", "-y"))
	out, err := initialized.CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.NotContains(t, out, "Custom path; module was not installed.")

	_, err = initialized.File("/work/generated/demo/dagger-module.toml").Contents(ctx)
	require.NoError(t, err)
	goMod, err := initialized.File("/work/go.mod").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, goMod, "module example.com/demo")
	config, err := initialized.File("/work/app/dagger.toml").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, config, "[modules.demo]\nsource = \"../generated/demo\"")
	parsed, err := workspacecfg.ParseConfig([]byte(config))
	require.NoError(t, err)
	require.False(t, parsed.Modules["demo"].Main)
	require.Contains(t, config, `[sdks.test.scopes."../generated/demo"]`)
	require.Contains(t, config, `name = "demo"`)

	defaulted := workspace.With(daggerNonNestedExec("module", "init", "test", "-y"))
	out, err = defaulted.CombinedOutput(ctx)
	require.NoError(t, err, out)
	config, err = defaulted.File("/work/app/dagger.toml").Contents(ctx)
	require.NoError(t, err)
	parsed, err = workspacecfg.ParseConfig([]byte(config))
	require.NoError(t, err)
	require.True(t, parsed.Modules["app-dev"].Main)
	require.Equal(t, "../generated/app-dev", parsed.Modules["app-dev"].Source)
	require.Empty(t, parsed.SDKs["test"].Scopes["../generated/app-dev"].Name)

	custom := workspace.With(daggerNonNestedExec(
		"module", "init", "test", "--name", "custom", "--path", "custom", "-y",
	))
	out, err = custom.CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "Initialized module custom\nCustom path; module was not installed.\n")
	config, err = custom.File("/work/app/dagger.toml").Contents(ctx)
	require.NoError(t, err)
	require.NotContains(t, config, "[modules.custom]")
	require.Contains(t, config, `[sdks.test.scopes.custom]`)

	t.Run("inferred names survive generation with the same SDK-selected path", func(ctx context.Context, t *testctx.T) {
		source, err := core.NewQuery(c).Host().File(filepath.Join(sdkModulePath, "main.dang")).Contents(ctx)
		require.NoError(t, err)
		fixedPath := workspace.WithNewFile("/work/sdk/main.dang", strings.Replace(source, `"generated/" + name`, `"generated/api"`, 1))
		for _, test := range []struct {
			name string
			args []string
		}{
			{name: "app-dev"},
			{name: "api", args: []string{"--path=/generated/api"}},
		} {
			t.Run(test.name, func(ctx context.Context, t *testctx.T) {
				args := append([]string{"module", "init", "test", "-y"}, test.args...)
				initialized := fixedPath.With(daggerNonNestedExec(args...))
				config, err := initialized.File("/work/app/dagger.toml").Contents(ctx)
				require.NoError(t, err)
				parsed, err := workspacecfg.ParseConfig([]byte(config))
				require.NoError(t, err)
				require.True(t, parsed.SDKs["test"].Scopes["../generated/api"].IsModule)
				require.Empty(t, parsed.SDKs["test"].Scopes["../generated/api"].Name)
				moduleConfig, err := initialized.File("/work/generated/api/dagger-module.toml").Contents(ctx)
				require.NoError(t, err)
				require.Contains(t, moduleConfig, `name = "`+test.name+`"`)

				regenerated := initialized.
					WithNewFile("/work/app/internal/.keep", "").
					WithWorkdir("/work/app/internal").
					With(daggerNonNestedExec("generate", "-y"))
				moduleConfig, err = regenerated.File("/work/generated/api/dagger-module.toml").Contents(ctx)
				require.NoError(t, err)
				require.Contains(t, moduleConfig, `name = "`+test.name+`"`)
				config, err = regenerated.File("/work/app/dagger.toml").Contents(ctx)
				require.NoError(t, err)
				parsed, err = workspacecfg.ParseConfig([]byte(config))
				require.NoError(t, err)
				require.Empty(t, parsed.SDKs["test"].Scopes["../generated/api"].Name)
			})
		}
	})
}

// TestSDKScopeGenerationRepairsLocalDependency starts with invalid source in
// the root module. The nested scope needs that module's client schema. The
// engine must generate the root scope before it loads the root module for the
// nested client. This also covers the former root-dependency recursion: one
// top-level graph run must terminate without starting nested generation.
func (GeneratorsSuite) TestSDKScopeGenerationRepairsLocalDependency(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := workspaceFixture(t, c, "sdk-scope-generation").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	generated := base.With(daggerNonNestedExec("generate", "-y"))
	out, err := generated.CombinedOutput(runCtx)
	require.NoError(t, err, out)

	rootSource, err := generated.File("main.dang").Contents(ctx)
	require.NoError(t, err)
	require.NotContains(t, rootSource, "intentionally invalid")

	clientSchema, err := generated.File("nested/generated/root.schema.json").Contents(ctx)
	require.NoError(t, err)
	// The SDK got this file from ModuleSource.clientSchemaIntrospectionJSON.
	// Materializing it loads the generated root module. Other tests cover the
	// contents of the client schema; this test only requires a valid schema.
	require.Contains(t, parseSchemaContents(t, clientSchema).typeNames(), "Query")
}

// TestSDKScopeGenerationRunsIndependentScopesAtOnce generates two scopes that
// do not depend on each other and a third that generates clients for both.
// The fixture's SDK fails left or right unless the other one generates at the
// same time, and top needs both of their generated modules.
func (GeneratorsSuite) TestSDKScopeGenerationRunsIndependentScopesAtOnce(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fixture := func() *core.Container {
		bust := rand.Text()
		return workspaceFixture(t, c, "sdk-scope-concurrent").
			WithNewFile("left/bust.txt", bust).
			WithNewFile("right/bust.txt", bust).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c))
	}

	t.Run("independent scopes generate at once", func(ctx context.Context, t *testctx.T) {
		generated := fixture().With(daggerNonNestedExec("generate", "-y"))
		out, err := generated.CombinedOutput(ctx)
		require.NoError(t, err, out)

		for _, scope := range []string{"left", "right", "top"} {
			manifest, err := generated.File(scope + "/dagger-module.toml").Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, manifest, `name = "`+scope+`"`)
		}
		// Each client schema comes from loading the module its scope generated.
		for _, client := range []string{"left", "right"} {
			schema, err := generated.File("top/generated/" + client + ".schema.json").Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, parseSchemaContents(t, schema).typeNames(), "Query")
		}
	})

	t.Run("a failed scope fails the run with its error", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			WithNewFile("right/fail.txt", "").
			With(daggerNonNestedExecFail("generate", "-y")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "right cannot generate")
		// left met right and generated; only right failed.
		require.NotContains(t, out, "did not generate")
	})
}

// TestWorkspaceListsSyntheticGeneratorWithoutLoadingSDK proves that generator
// discovery uses only workspace configuration. The SDK can be temporarily
// invalid because generation can be the operation that repairs it.
func (GeneratorsSuite) TestWorkspaceListsSyntheticGeneratorWithoutLoadingSDK(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	workspace := workspaceFixture(t, c, "generators-broken").
		WithNewFile("dagger.toml", `[modules.good]
source = ".dagger/modules/good"

[modules.bad]
source = ".dagger/modules/bad"

[sdks.bad]
module = "bad"
`).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))

	out, err := workspace.
		With(daggerNonNestedExec("generate", "-l", "-f=link")).
		Stdout(ctx)
	require.NoError(t, err, out)
	require.Contains(t, strings.Fields(out), "dag://#WorkspaceSDK.generate")

	out, err = workspace.
		WithNewFile(".dagger/modules/bad/main.dang", `type Bad { pub info: String! { "healthy provider" } }`).
		With(daggerNonNestedExec("generate", "-l", "-f=link", "--by-bad")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#WorkspaceSDK.generate\n", out)
}

func (GeneratorsSuite) TestWorkspaceGenerateNarrowsToRequestedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken")

	t.Run("listing only the healthy module skips the broken one", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("generate", "-l", "good")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("matrix patterns respect --require-load", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("generate", "-l", "*.generate")).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "Good.generate")
		_, err = base.With(daggerExec("generate", "-l", "*.generate", "--require-load")).Stdout(ctx)
		requireErrOut(t, err, "workspace modules could not be loaded")
	})

	t.Run("generating only the healthy module succeeds", func(ctx context.Context, t *testctx.T) {
		// generate -y is multi-request (list, then run+apply); the later
		// requests must keep recognizing the already-loaded module instead of
		// falling back to loading everything.
		out, err := base.
			With(daggerExec("generate", "good", "-y", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "no changes to apply")
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("listing across all modules enumerates the healthy generators despite a broken module", func(ctx context.Context, t *testctx.T) {
		listed := base.
			With(daggerExec("generate", "-l", "-f=link"))
		out, err := listed.Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, listedItemPaths(ctx, t, base.Directory("/work").AsWorkspace(), out), "good/generate")
		out, err = listed.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "SKIPPED MODULES")
	})

	t.Run("unscoped generate runs healthy generators despite a broken module", func(ctx context.Context, t *testctx.T) {
		// -l only lists; this exercises the run+apply path. The broken module is
		// reported as a skipped-module span, but the healthy `good` generator
		// still runs and applies -- it writes generated.txt with a known marker.
		ctr := base.With(daggerExec("generate", "-y", "--progress=plain"))
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "no changes to apply")
		// In run mode the output is zoomed to the generators span; the
		// skipped-module span is revealed into that view so the user still sees
		// it (its load error names the broken module).
		require.Contains(t, out, "modules/bad")
		// grep -rl exits non-zero if the marker was never written, so NoError
		// proves the healthy generator applied.
		_, err = ctr.WithExec([]string{"grep", "-rl", "hello from good", "."}).Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("--require-load makes a load failure fatal", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("generate", "-l", "--require-load")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
	})

	t.Run("--require-load also catches an explicitly-selected unloadable module", func(ctx context.Context, t *testctx.T) {
		// Loading is best-effort even for an explicit selector; --require-load
		// turns its load failure into a hard error.
		out, err := base.
			With(daggerExecFail("generate", "bad", "--require-load")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
		require.Contains(t, out, "modules/bad")
	})
}

// TestWorkspaceGenerateSkipsBrokenMain is a regression test for
// https://github.com/dagger/dagger/issues/13742: a workspace main module that
// cannot load (e.g. a migrated v1 module whose local dependencies are missing
// their generated files) must not abort `dagger generate` — generate is often
// the repair for exactly that state. The generators listing already loads
// best-effort, but the CLI's follow-up queries are rooted at `node(id:)` (every
// post-Sync SDK handle is), so an unrecognized `node` root field must not
// strictly (re)load the pending main, which would fail every generate
// mode.
func (GeneratorsSuite) TestWorkspaceGenerateSkipsBrokenMain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken-main")

	t.Run("listing enumerates healthy generators despite a broken main", func(ctx context.Context, t *testctx.T) {
		listed := base.
			With(daggerExec("generate", "-l", "-f=link"))
		out, err := listed.Stdout(ctx)
		require.NoError(t, err, out)
		require.Contains(t, listedItemPaths(ctx, t, base.Directory("/work").AsWorkspace(), out), "good/generate")
	})

	t.Run("unscoped generate runs healthy generators despite a broken main", func(ctx context.Context, t *testctx.T) {
		ctr := base.With(daggerExec("generate", "-y", "--progress=plain"))
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "no changes to apply")
		// The broken main is surfaced as a skipped-module span, not a
		// fatal error.
		require.Contains(t, out, "modules/bad")
		_, err = ctr.WithExec([]string{"grep", "-rl", "hello from good", "."}).Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("generate --no-apply previews despite a broken main", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("generate", "--no-apply", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "no changes to apply")
	})

	t.Run("--require-load still makes the main load failure fatal", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("generate", "-l", "--require-load")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
	})
}

// TestWorkspaceGenerateReportsLoadFailureDetail covers what best-effort
// `dagger generate` says about the modules it skips
// (https://github.com/dagger/dagger/issues/13973): the skip must carry the
// reason a user can act on, not a bare exit code, and must not tell them to run
// the command they are running.
//
//   - broken-build: a Go module whose source does not compile. The compiler
//     output lives in the SDK runtime's `go build` exec, hidden under the
//     internal module-load spans; the skipped-module report inlines it.
//   - ungenerated: a dagger-module.toml Go module with no committed generated
//     files. Its strict-load error says "run `dagger generate`" — generate
//     itself reports the missing file without that advice. The regen generator
//     writes an unrelated file there, so this also covers an incomplete repair.
//   - stale-build: does not compile either, and the regen generator writes
//     into its directory this run — so generate loads it again with the
//     changes applied. It still does not compile: the report shows the
//     post-generation error, not a hedge.
//   - fixable: does not compile until the fixer generator rewrites its
//     main.go this run. Loaded again with the changes applied it works: the
//     report says so and drops its pre-generation compiler output.
func (GeneratorsSuite) TestWorkspaceGenerateReportsLoadFailureDetail(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generate-load-failures")

	requireSkipDetail := func(t *testctx.T, out string) {
		t.Helper()
		// The compile error is the reason broken-build was skipped: the
		// compiler's output follows the load error, with the exit code of the
		// compile, which the Go SDK runs per package.
		require.Contains(t, out, "modules/broken-build")
		require.Contains(t, out, "exit code: 2")
		require.Contains(t, out, "undefined: intentionallyUndefinedSymbol")
		// Missing generated files: skipped, without the misleading hint.
		require.Contains(t, out, "modules/ungenerated")
		require.Contains(t, out, `generated file ".dagger/modules/ungenerated/dagger.gen.go" is missing`)
	}

	t.Run("report", func(ctx context.Context, t *testctx.T) {
		// The default non-interactive frontend renders the persisted SKIPPED
		// MODULES report section after the generators.
		out, err := base.
			With(daggerExec("generate", "--no-apply")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "Good.generate")
		require.Contains(t, out, "SKIPPED MODULES")
		requireSkipDetail(t, out)
		// Only the skipped-module rows describe the failures, and they never
		// tell the user to run the command they are running.
		require.NotContains(t, out, "run `dagger generate`")
		// fixable was rewritten by the fixer generator and loads with the
		// changes applied: reported as such, pre-generation error dropped.
		require.Contains(t, out, "REGENERATED")
		require.Contains(t, out, "could not load before this run's changes; loads with them applied")
		require.NotContains(t, out, "fixableUndefinedSymbol")
		// stale-build was touched too but still does not compile: the report
		// carries the post-generation error (same compiler output, once) next
		// to the untouched broken-build's original one.
		require.Contains(t, out, "still fails to load with this run's changes")
		require.Equal(t, 2, strings.Count(out, "undefined: intentionallyUndefinedSymbol"), out)
	})

	t.Run("listing cannot classify, so it reports every skip", func(ctx context.Context, t *testctx.T) {
		listed := base.
			With(daggerExec("generate", "-l", "-f=link"))
		out, err := listed.Stdout(ctx)
		require.NoError(t, err, out)
		require.Contains(t, listedItemPaths(ctx, t, base.Directory("/work").AsWorkspace(), out), "good/generate")
		out, err = listed.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "modules/stale-build")
		require.Equal(t, 2, strings.Count(out, "undefined: intentionallyUndefinedSymbol"), out)
		require.Contains(t, out, "fixableUndefinedSymbol")
		require.NotContains(t, out, "REGENERATED")
	})

	t.Run("plain progress", func(ctx context.Context, t *testctx.T) {
		// Plain progress prints the skipped-module span's status inline on the
		// run path (the listing never shows skips). It also streams the raw
		// load spans as they fail, so the SDK's own message is visible too;
		// what matters is that the skip row carries the detail.
		out, err := base.
			With(daggerExec("generate", "--no-apply", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		requireSkipDetail(t, out)
	})

	t.Run("--require-load reports the detail through the API", func(ctx context.Context, t *testctx.T) {
		// loadFailures carries the same described messages, so an API consumer
		// (or --require-load's telemetry) sees the compiler output too.
		out, err := base.
			With(daggerExecFail("generate", "-l", "--require-load", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
		require.Contains(t, out, "undefined: intentionallyUndefinedSymbol")
	})

	t.Run("strict load keeps the run-dagger-generate hint", func(ctx context.Context, t *testctx.T) {
		// Only generate rewrites the hint; a call that needs the module loaded
		// should still point the user at generate.
		out, err := base.
			With(daggerExecFail("call", "ungenerated", "hello")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "run `dagger generate`")
	})
}

// TestWorkspaceCheckNarrowsToRequestedModule mirrors
// TestWorkspaceGenerateNarrowsToRequestedModule for `dagger check`: an unrelated
// broken/stale workspace module must not be loaded just to enumerate or run a
// healthy module's checks, so it cannot block checking that module.
func (GeneratorsSuite) TestWorkspaceCheckNarrowsToRequestedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken")

	t.Run("listing only the healthy module skips the broken one", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("check", "-l", "good")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("running only the healthy module's checks succeeds", func(ctx context.Context, t *testctx.T) {
		// --generated=false runs only annotated checks; generate-as-checks are
		// excluded because the healthy module's generator legitimately reports
		// pending output (covered by the generate narrowing test), which is
		// unrelated to whether the broken module was loaded.
		out, err := base.
			With(daggerExec("check", "good", "--generated=false", "--progress=report")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("checking across all modules still loads the broken module", func(ctx context.Context, t *testctx.T) {
		// Listing is best-effort (see TestChecksReportUnloadableModules),
		// so it succeeds and names the broken module instead of aborting.
		out, err := base.
			With(daggerExec("check", "-l")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "bad")
	})
}

// TestWorkspaceUpNarrowsToRequestedModule mirrors
// TestWorkspaceGenerateNarrowsToRequestedModule for `dagger start`: an unrelated
// broken/stale workspace module must not be loaded just to enumerate a healthy
// module's services. `dagger start` starts services and blocks, so the assertions
// use list mode (-l), which still loads workspace modules to enumerate services
// and thus exercises the same narrowing.
func (GeneratorsSuite) TestWorkspaceUpNarrowsToRequestedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken")

	t.Run("listing only the healthy module skips the broken one", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("start", "-l", "good")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("listing across all modules still loads the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("start", "-l")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "bad")
	})
}

// TestWorkspaceCallNarrowsToRequestedModule mirrors
// TestWorkspaceGenerateNarrowsToRequestedModule for `dagger api call`:
// targeting a healthy module's function must not load every workspace module
// just to build the command tree. The CLI forwards its leading token as the
// workspace_module_scope client metadata hint and the engine narrows the
// currentTypeDefs introspection to that module, so an unrelated broken/stale
// module cannot block the call.
func (GeneratorsSuite) TestWorkspaceCallNarrowsToRequestedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken")

	t.Run("calling a healthy module's function skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "call", "good", "verify", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("scoped help skips the broken module", func(ctx context.Context, t *testctx.T) {
		// --help builds the same command tree without executing, so it
		// exercises the narrowed introspection on its own.
		out, err := base.
			With(daggerExec("api", "call", "good", "--help")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("listing the healthy module's functions skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "functions", "good")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("listing all workspace functions still loads the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("api", "functions")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "bad")
	})
}

// TestWorkspaceCallNarrowsByCliNameAndMain covers the two demand shapes
// TestWorkspaceCallNarrowsToRequestedModule cannot see with its single-word
// module names:
//
//   - the CLI targets modules by their kebab-case command name, so a module
//     declared as "goodMod" is called as `dagger api call good-mod ...` and
//     the engine must normalize both sides the same way to narrow loading;
//   - with a workspace main configured, the first argument may be one of
//     the main's root-proxied functions rather than a module name, in
//     which case the main module must load — and suffice — to resolve
//     the call.
//
// In both cases the broken sibling module must stay unloaded.
func (GeneratorsSuite) TestWorkspaceCallNarrowsByCliNameAndMain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "call-narrowing")

	t.Run("kebab-case module target skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "call", "good-mod", "ping", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "pong from goodMod")
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("main function target skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "call", "greet", "--progress=plain")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "hello from workspace main")
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("main constructor flag skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "call", "--greeting=hi", "greet")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hi from workspace main", out)
	})

	t.Run("kebab-case functions listing skips the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("api", "functions", "good-mod")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("kebab-case generate listing skips the broken module", func(ctx context.Context, t *testctx.T) {
		// The selector resolvers (generate/check/up) match include patterns
		// kebab-normalized; on-demand loading must normalize the same way.
		out, err := base.
			With(daggerExec("generate", "-l", "good-mod")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "intentionally invalid")
	})

	t.Run("listing all workspace functions still loads the broken module", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("api", "functions")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "bad")
	})

	t.Run("scope is one-shot within a session", func(ctx context.Context, t *testctx.T) {
		// Two invocations in one exec share the nested client: the first scoped
		// introspection narrows; the second, bare listing must widen to every
		// remaining module and surface the broken one.
		out, err := base.
			WithExec([]string{"sh", "-c", "set -e; dagger api call good-mod ping; if dagger api functions >/dev/null 2>&1; then echo BARE_LISTING_PASSED; else echo BARE_LISTING_FAILED; fi"}).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "pong from goodMod")
		require.Contains(t, out, "BARE_LISTING_FAILED")
	})
}

func (GeneratorsSuite) TestWorkspaceGenerateSkip(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.WithNewFile("dagger.toml", `[modules.hello-with-generators]
source = "hello-with-generators"
generate.skip = ["generate-other-files", "other-generators:*"]
`)

	listOut, err := ctr.With(daggerExec("generate", "-l", "-f=link")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, listOut, "generateFiles")
	require.NotContains(t, listOut, "generateOtherFiles")
	require.NotContains(t, listOut, "otherGenerators.genThings")
}

// A module whose +defaultPath context is the workspace (legacy-default-path)
// inherits the generate.skip of the raw install of its source, and replaces it
// in the workspace's generators. Listing the contextual module alone lists what
// the whole workspace lists of it.
func (GeneratorsSuite) TestScopedGenerateKeepsInheritedSkip(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.WithNewFile("dagger.toml", `[modules.raw]
source = "hello-with-generators"
generate.skip = ["generate-other-files", "other-generators:*"]

[modules.project]
source = "hello-with-generators"
legacy-default-path = true
`)

	full, err := ctr.With(daggerExec("generate", "-l", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, full, "generateFiles")
	require.NotContains(t, full, "generateOtherFiles")

	scoped, err := ctr.With(daggerExec("generate", "-l", "-f=link", "project")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, full, scoped)
}

// The raw install and the contextual module of a value workspace (a Directory
// or Git ref as a workspace) are loaded from its own tree, and the contextual
// module inherits the raw install's generate.skip there too.
func (GeneratorsSuite) TestScopedGenerateKeepsInheritedSkipInAValueWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	ws := modGen.Directory("/work/modules").WithNewFile("dagger.toml", `[modules.raw]
source = "hello-with-generators"
generate.skip = ["generate-other-files", "other-generators:*"]

[modules.project]
source = "hello-with-generators"
legacy-default-path = true
`).AsWorkspace()

	uris := func(artifacts *core.Artifacts) []string {
		t.Helper()
		items, err := artifacts.FilterTypes([]string{"Generator"}).Items(ctx)
		require.NoError(t, err)
		uris := make([]string, len(items))
		for i := range items {
			uris[i], err = items[i].URI(ctx)
			require.NoError(t, err)
		}
		return uris
	}
	full := uris(ws.Artifacts().FilterURI("project/**"))
	require.NotEmpty(t, full)
	for _, uri := range full {
		require.NotContains(t, uri, "generateOtherFiles")
	}
	require.ElementsMatch(t, full, uris(ws.Artifacts(core.WorkspaceArtifactsOpts{Include: []string{"project"}})))
}

// A scoped listing keeps the workspace main, whose paths do not begin with its
// name: the item generate-other-files of the main project is selected by the
// install of that name. The main is contextual, so it inherits the generate.skip
// of the raw install of its source, though raw is not included.
func (GeneratorsSuite) TestScopedGenerateKeepsTheInheritedSkipOfAMainOutsideTheInclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	newWorkspace := func(rawSettings string) *core.Workspace {
		return modGen.Directory("/work/modules").
			WithNewFile("dagger.toml", `[modules.raw]
source = "hello-with-generators"
`+rawSettings+`
[modules.project]
source = "hello-with-generators"
legacy-default-path = true
main = true

[modules.generate-other-files]
source = "./generate-other-files"
`).
			WithNewFile("generate-other-files/dagger-module.toml", "name = \"generate-other-files\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("generate-other-files/main.dang", "type GenerateOtherFiles {\n  pub verify: Void @check {\n    null\n  }\n}\n").
			AsWorkspace()
	}
	uris := func(ws *core.Workspace, include ...string) []string {
		t.Helper()
		items, err := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: include}).FilterTypes([]string{"Generator"}).Items(ctx)
		require.NoError(t, err)
		uris := []string{}
		for i := range items {
			uri, err := items[i].URI(ctx)
			require.NoError(t, err)
			uris = append(uris, uri)
		}
		return uris
	}

	t.Run("without the skip the main's item is selected", func(ctx context.Context, t *testctx.T) {
		got := uris(newWorkspace(""), "generate-other-files")
		require.Len(t, got, 1)
		require.Contains(t, got[0], "generateOtherFiles")
	})
	t.Run("with the skip of the install of its source", func(ctx context.Context, t *testctx.T) {
		ws := newWorkspace(`generate.skip = ["generate-other-files", "other-generators:*"]`)
		for _, uri := range uris(ws) {
			require.NotContains(t, uri, "generateOtherFiles", "the whole workspace skips it")
		}
		require.Empty(t, uris(ws, "generate-other-files"), "so does the scoped listing")
	})
}

// A workspace with a contextual module (legacy-default-path) lists a scoped
// command for the modules it names, and reports no failure of another module,
// even when another module has a generate.skip that the listing then reads.
func (GeneratorsSuite) TestScopedGenerateWithAContextualInstallIgnoresABrokenSibling(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := workspaceFixture(t, c, "call-narrowing")

	for name, config := range map[string]string{
		"no skip anywhere": `[modules.goodMod]
source = ".dagger/modules/goodMod"
legacy-default-path = true

[modules.entry]
source = ".dagger/modules/entry"
entrypoint = true

[modules.bad]
source = ".dagger/modules/bad"
`,
		"a sibling with a skip": `[modules.goodMod]
source = ".dagger/modules/goodMod"
legacy-default-path = true

[modules.entry]
source = ".dagger/modules/entry"
entrypoint = true
generate.skip = ["anything"]

[modules.bad]
source = ".dagger/modules/bad"
`,
	} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			out, err := base.WithNewFile("dagger.toml", config).With(daggerExec("generate", "-l", "good-mod")).CombinedOutput(ctx)
			require.NoError(t, err)
			require.NotContains(t, out, "intentionally invalid")
		})
	}
}

func (GeneratorsSuite) TestWorkspaceGeneratorsVisibleFromModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)

	out, err := modGen.
		WithWorkdir("hello-with-generators").
		WithNewFile("dagger.toml", `[modules.hello-with-generators]
source = "."
main = true

[modules.toolchain-generators]
source = "toolchain"
`).
		With(daggerCall("workspace-generators-empty")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "false", strings.TrimSpace(out))
}

func (GeneratorsSuite) TestGeneratorArtifactEvaluation(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := generatorsTestEnv(t, c)
	require.NoError(t, err)
	out, err := modGen.WithWorkdir("hello-with-generators").With(daggerQuery(`{
 currentWorkspace { artifacts(include: ["generate-files"]) { filterTypes(types: ["Generator"]) {
  items { value { ... on Generator { changeset { isEmpty } } } }
 } } }
}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterTypes":{"items":[{"value":{"changeset":{"isEmpty":false}}}]}}}}`, out)
}

func (GeneratorsSuite) TestCollectionAndItemGenerators(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  packages: Pkgs! { Pkgs(names: ["a", "b", "c"]) }
}
type Pkgs @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Pkg! @get { Pkg(name: name) }
  generate: Changeset! @generate {
    directory.withNewFile("batch-" + names.join("-") + ".txt", "x").changes(directory)
  }
}
type Pkg {
  pub name: String!
  generate: Changeset! @generate {
    directory.withNewFile("item-" + name + ".txt", "x").changes(directory)
  }
}`).WithNewFile("view/dagger-module.toml", `name = "view"
engineVersion = "v1.0.0-beta.21"
[runtime]
source = "dang"
`)
	files, err := base.With(daggerExec("generate", "-y")).Directory(".").Entries(ctx)
	require.NoError(t, err)
	require.Subset(t, files, []string{"batch-a-b-c.txt", "item-a.txt", "item-b.txt", "item-c.txt"})

	checks, err := base.Directory(".").AsWorkspace().Artifacts().FilterTypes([]string{"Check"}).AsChecks(ctx)
	require.NoError(t, err)
	require.Len(t, checks, 4)
}

func (GeneratorsSuite) TestGeneratorCollectionField(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	fixture := artifactViewWorkspace(t, c, `type View {
   other: Other! { Other }
   packages: Packages! { Packages(names: ["sample"]) }
 }
 type Other { packages: Packages! { Packages(names: ["sample"]) } }
 type Packages @collection {
   pub names: [String!]! @keys
   lookup(name: String!): Package! @get { Package(name: name) }
 }
 interface Writer { pub generate(text: String! = "fail"): Changeset! }
 type Package implements Writer {
   pub name: String!
   pub generate(text: String! = "fail"): Changeset! @generate {
     if (text == "fail") { raise "generator ran early" }
     let before = directory
     before.withNewFile(name, text).changes(before)
   }
 }`).WithNewFile("view/dagger-module.toml", "name = \"view\"\nengineVersion = \"v1.0.0-beta.26\"\n[runtime]\nsource = \"dang\"\n")
	out, err := fixture.With(daggerQuery(`{
   currentWorkspace { artifacts { filterUri(uri:"packages/generate/stale") { one {
      value(arguments:"{\"text\":\"via artifact\"}") { ... on Check { error {message} } }
   } } } }
   packages { get(key: "sample") {
     deferred: generate { __typename stale { __typename } }
     generate(text: "provided") { changeset { layer { file(path: "sample") { contents } } } stale { pass } }
   } }
 }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterUri":{"one":{"value":{"error":{"message":"generated files are not up to date"}}}}}},"packages":{"get":{"deferred":{"__typename":"Generator","stale":{"__typename":"Check"}},"generate":{"changeset":{"layer":{"file":{"contents":"provided"}}},"stale":{"pass":false}}}}}`, out)

	var fix string
	require.Eventually(t, func() bool {
		sink.read(func(db *dagui.DB) {
			for _, span := range db.Spans.Order {
				if span.CheckGenerator != "" {
					fix = span.CheckGenerator
				}
			}
		})
		return fix != ""
	}, time.Minute, 100*time.Millisecond)
	out, err = fixture.With(daggerQuery(`{currentWorkspace{artifacts{filterUri(uri:%q){one{path uri}}}}}`, fix)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"currentWorkspace":{"artifacts":{"filterUri":{"one":{"path":["packages","generate"],"uri":%q}}}}}`, fix), out)

	out, err = fixture.WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", "v1.0.0-beta.31").
		With(daggerQuery(`{ packages { get(key:"sample") { ... on ViewWriter { generate(text:"legacy") {layer {file(path:"sample") {contents}}} } } } }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"packages":{"get":{"generate":{"layer":{"file":{"contents":"legacy"}}}}}}`, out)
}

// TestGeneratorChangesetSpanIsVisible covers the changeset Generator.sync
// selects to run a generator: it's the work sync was asked for, so its span
// is not internal, and frontends that hide internal spans don't hide the
// generator's function beneath it. The CLI's introspection of the artifact's
// type, which it runs beside the generator, emits no spans.
func (GeneratorsSuite) TestGeneratorChangesetSpanIsVisible(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	fixture := artifactViewWorkspace(t, c, `type View {
  write(ws: Workspace!): Changeset! @generate {
    let before = ws.directory(".")
    before.withNewFile("generated.txt", "generated\n").changes(before)
  }
}`).WithEnvVariable("CACHEBUSTER", rand.Text())

	_, err := fixture.With(daggerExec("generate", "write", "-y")).Sync(ctx)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		sink.read(func(db *dagui.DB) {
			var changesets []*dagui.Span
			for _, span := range db.Spans.Order {
				call := span.Call()
				if call == nil || span.IsRunning() {
					continue
				}
				if call.Field == "__type" || strings.HasPrefix(span.Name, "__Type.") || strings.HasPrefix(span.Name, "__Field.") {
					assert.Failf(ct, "introspection span", "%s is emitted", span.Name)
				}
				if span.Name == "Generator.changeset" {
					changesets = append(changesets, span)
				}
			}
			if !assert.NotEmpty(ct, changesets, "the generator's changeset span") {
				return
			}
			// The CLI reads the completed generator's changeset too, which
			// runs nothing: one of them runs the function.
			var fn bool
			for _, changeset := range changesets {
				assert.False(ct, changeset.Internal, "the changeset span is not internal")
				assert.False(ct, changeset.Passthrough, "the changeset span keeps its row")
				for _, child := range changeset.ChildSpans.Spans() {
					if call := child.Call(); call != nil && call.Field == "write" {
						fn = true
						assert.False(ct, child.Internal, "the generator's function is not internal")
					}
				}
			}
			assert.True(ct, fn, "the generator's function runs beneath its changeset")
		})
	}, time.Minute, 100*time.Millisecond)
}

// TestClientSchemaIntrospectionJSON locks in that
// moduleSource.clientSchemaIntrospectionJSON returns the *client-facing* schema
// -- the one client codegen consumes. Unlike the module-facing
// introspectionSchemaJSON, it hides no core types (Host and the Engine* family
// stay visible) and installs the bound module namespaced on Query
// (Query.minimal), so a client reaches its functions via dag.minimal -- never a
// promoted root field (no Query.hello). The two schemas are deliberately
// different; feeding the module-facing one to client codegen would produce an
// incomplete client.
func (GeneratorsSuite) TestClientSchemaIntrospectionJSON(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/minimal")

	clientTypes, clientQueryFields := introspectModuleSourceSchema(ctx, t, modGen, "clientSchemaIntrospectionJson")
	moduleTypes, moduleQueryFields := introspectModuleSourceSchema(ctx, t, modGen, "introspectionSchemaJson")

	// No hidden types in the client-facing schema: Host and Engine* (both hidden
	// from the module-facing schema) are present.
	require.Contains(t, clientTypes, "Host")
	require.Contains(t, clientTypes, "EngineCache")
	require.NotContains(t, moduleTypes, "Host")
	require.NotContains(t, moduleTypes, "EngineCache")

	// The bound module is namespaced on Query (dag.minimal), never promoted to
	// the root: `minimal` is a Query field but its function `hello` is not.
	require.Contains(t, clientQueryFields, "minimal")
	require.NotContains(t, clientQueryFields, "hello")
	// The module-facing schema installs neither the module nor its functions.
	require.NotContains(t, moduleQueryFields, "minimal")
	require.NotContains(t, moduleQueryFields, "hello")
}

// introspectModuleSourceSchema selects the named introspection-schema field on
// the module source at ".", returning the schema's type names and its Query
// root field names.
func introspectModuleSourceSchema(ctx context.Context, t *testctx.T, ctr *core.Container, field string) (typeNames, queryFields []string) {
	t.Helper()
	out, err := ctr.
		With(daggerQuery(`{moduleSource(refString:"."){%s{contents}}}`, field)).
		Stdout(ctx)
	require.NoError(t, err)

	var resp struct {
		ModuleSource map[string]struct {
			Contents string `json:"contents"`
		} `json:"moduleSource"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	contents := resp.ModuleSource[field].Contents
	require.NotEmpty(t, contents)

	schema := parseSchemaContents(t, contents)
	for _, typ := range schema.Schema.Types {
		if typ.Name == "Query" {
			for _, f := range typ.Fields {
				queryFields = append(queryFields, f.Name)
			}
		}
	}
	return schema.typeNames(), queryFields
}

// TestWorkspaceGeneratorsSeeOverlayEdits locks in that a generator run via
// Workspace.artifacts observes the workspace it was called on — including
// overlay edits (Workspace.withNewFile, or an agent's applied changesets) —
// rather than the session's frozen current workspace.
//
// The generator-workspace-sync fixture's `repro/gen` reads input.txt from the
// workspace and writes output.txt = "generated from: <input>", so the output
// reveals which workspace the generator actually read.
func (GeneratorsSuite) TestWorkspaceGeneratorsSeeOverlayEdits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generator-workspace-sync")

	t.Run("baseline reads input.txt from the workspace", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerQuery(`{currentWorkspace{artifacts(include:["repro/gen"]){filterTypes(types:["Generator"]){one{value{... on Generator {changeset{layer{file(path:"output.txt"){contents}}}}}}}}}}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "generated from: A")
	})

	t.Run("generator sees an overlay edit applied to the workspace", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerQuery(`{currentWorkspace{withNewFile(path:"input.txt",contents:"B-OVERLAY"){artifacts(include:["repro/gen"]){filterTypes(types:["Generator"]){one{value{... on Generator {changeset{layer{file(path:"output.txt"){contents}}}}}}}}}}}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "generated from: B-OVERLAY")
	})
}

func (GeneratorsSuite) TestGenerateRecreatesRemovedScope(ctx context.Context, t *testctx.T) {
	for _, state := range []string{"existing", "removed", "child removed", "recreated", "parent removed"} {
		t.Run(state, func(ctx context.Context, t *testctx.T) {
			fixture, err := filepath.Abs("testdata/workspaces/sdk-scope-generation")
			require.NoError(t, err)
			workdir := t.TempDir()
			require.NoError(t, fs.CopyDir(workdir, fixture))
			initGitRepo(ctx, t, workdir)
			scope := "nested"
			if state == "parent removed" {
				scope = "nested/child"
				config := filepath.Join(workdir, "dagger.toml")
				data, err := os.ReadFile(config)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(config, []byte(strings.ReplaceAll(string(data), ".scopes.nested]", `.scopes."nested/child"]`)), 0o644))
			}
			require.NoError(t, os.MkdirAll(filepath.Join(workdir, scope), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, scope, "old.txt"), []byte("old"), 0o644))
			sdkPath := filepath.Join(workdir, ".dagger/modules/scope-sdk/main.dang")
			data, err := os.ReadFile(sdkPath)
			require.NoError(t, err)
			// Read the scope before the first generated file creates it.
			data = []byte(strings.Replace(string(data), "ws\n        .withNewFile(", "ws\n        .withNewFile(\"previous.txt\", JSON.encode(ws.directory(\".\").entries))\n        .withNewFile(", 1))
			require.NoError(t, os.WriteFile(sdkPath, data, 0o644))
			c := connect(ctx, t, dagger.WithWorkdir(workdir))
			ws := core.NewQuery(c).CurrentWorkspace()
			want := []string{}
			switch state {
			case "existing":
				want = []string{"old.txt"}
			case "removed", "parent removed":
				ws = ws.WithoutDirectory("nested")
			case "child removed":
				ws = ws.WithoutFile("nested/old.txt")
			case "recreated":
				ws = ws.WithoutDirectory("nested").WithNewFile("nested/new.txt", "new")
				want = []string{"new.txt"}
			}
			previous, err := ws.SDK("test").Generate().Changeset().Layer().File(scope + "/previous.txt").Contents(ctx)
			require.NoError(t, err)
			var entries []string
			require.NoError(t, json.Unmarshal([]byte(previous), &entries))
			require.Equal(t, want, entries)
		})
	}
}

func (GeneratorsSuite) TestGenerateFromModuleDirectoryExportPaths(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sdkModulePath, err := filepath.Abs("testdata/sdks/module-max-workspace-writer")
	require.NoError(t, err)
	moduleDir := "/work/.dagger/modules/foo"
	workspace := goGitBase(t, c).
		WithDirectory("/work/sdk", core.NewQuery(c).Host().Directory(sdkModulePath)).
		WithNewFile("/work/dagger.toml", `[modules.workspace-writer]
source = "./sdk"

[sdks.test]
module = "workspace-writer"

[sdks.test.scopes.".dagger/modules/foo"]
is-module = true
name = "foo"
`).
		WithNewFile(moduleDir+"/.keep", "").
		WithWorkdir(moduleDir).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c))
	generated := workspace.With(daggerNonNestedExec("generate", "-y"))
	out, err := generated.CombinedOutput(ctx)
	require.NoError(t, err, out)
	manifest, err := generated.File(moduleDir + "/dagger-module.toml").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, manifest, `name = "foo"`)
	// The fixture also writes ../../go.mod, above the invocation directory.
	goMod, err := generated.File("/work/.dagger/go.mod").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, goMod, "module example.com/foo")
	nested, err := generated.Exists(ctx, moduleDir+"/.dagger")
	require.NoError(t, err)
	require.False(t, nested, "export must not prefix the module directory twice")
}

// generatorViewWorkspace connects a client to a workspace whose main module
// uses the supplied source. It returns the client and the workspace ID.
func generatorViewWorkspace(ctx context.Context, t *testctx.T, source string, files map[string]string) (*dagger.Client, string) {
	t.Helper()
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	all := map[string]string{
		"dagger.toml":             "[modules.view]\nsource = \"./view\"\nmain = true\n",
		"view/dagger-module.toml": "name = \"view\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n",
		"view/main.dang":          source,
	}
	maps.Copy(all, files)
	for path, contents := range all {
		path = filepath.Join(workdir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	res, err := testutil.QueryWithClient[struct{ CurrentWorkspace struct{ ID string } }](c, t, `{ currentWorkspace { id } }`, nil)
	require.NoError(t, err)
	return c, res.CurrentWorkspace.ID
}

// writtenIn returns a copy of the workspace ws with one file written.
func writtenIn(t *testctx.T, c *dagger.Client, ws, path, contents string) string {
	t.Helper()
	res, err := testutil.QueryWithClient[struct {
		Node struct{ WithNewFile struct{ ID string } }
	}](c, t, `query($ws: ID!, $path: String!, $contents: String!) {
  node(id: $ws) { ... on Workspace { withNewFile(path: $path, contents: $contents) { id } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": ws, "path": path, "contents": contents}})
	require.NoError(t, err)
	return res.Node.WithNewFile.ID
}

// madeAlike reports whether the engine holds the two objects to be made by the
// same calls, as a change's selection compares them: the workspaces their calls
// are bound to aside.
func madeAlike(t *testctx.T, c *dagger.Client, a, b string) bool {
	t.Helper()
	pairs, raw := recipeDifferences(t, c, []string{a}, []string{b})
	require.Len(t, pairs, 1, raw)
	require.Empty(t, pairs[0].Error, raw)
	return pairs[0].Same
}

// generatorIDs plans the generator named generate in the workspace ws, and
// returns its ID and its staleness check's. IDs compare only within a session.
func generatorIDs(t *testctx.T, c *dagger.Client, ws string) (generator, stale string) {
	t.Helper()
	type items struct {
		Items []struct{ Value struct{ ID string } }
	}
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct{ Generator, Stale items }
		}
	}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace { artifacts(include: ["generate"]) {
  generator: filterTypes(types: ["Generator"]) { items { value { id } } }
  stale: filterTypes(types: ["Check"]) { items { value { id } } }
} } } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": ws}})
	require.NoError(t, err)
	planned := res.Node.Artifacts
	require.Len(t, planned.Generator.Items, 1)
	require.Len(t, planned.Stale.Items, 1)
	return planned.Generator.Items[0].Value.ID, planned.Stale.Items[0].Value.ID
}

// A module's generation function is planned as a call on its receiver, so
// workspaces that make the same call give a Generator and a staleness check
// made alike, and another receiver or argument gives others.
func (GeneratorsSuite) TestGeneratorIdentity(ctx context.Context, t *testctx.T) {
	const source = `type View {
  generate(content: String! = "generated"): Changeset! @generate {
    directory.withNewFile("generated.txt", content).changes(directory)
  }
}`
	c, ws := generatorViewWorkspace(ctx, t, source, map[string]string{"unrelated.txt": "one"})
	generator, stale := generatorIDs(t, c, ws)

	sameGenerator, sameStale := generatorIDs(t, c, writtenIn(t, c, ws, "unrelated.txt", "two"))
	require.True(t, madeAlike(t, c, generator, sameGenerator), "the same call in a copy of the workspace")
	require.True(t, madeAlike(t, c, stale, sameStale), "the same call in a copy of the workspace")

	otherGenerator, otherStale := generatorIDs(t, c,
		writtenIn(t, c, ws, "view/main.dang", strings.Replace(source, `"generated"`, `"changed"`, 1)))
	require.False(t, madeAlike(t, c, generator, otherGenerator), "generator with another receiver")
	require.False(t, madeAlike(t, c, stale, otherStale), "staleness check with another receiver")

	// A staleness check takes no arguments of its own, so only the Generator is
	// planned with one.
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				FilterTypes struct {
					Items []struct{ Value struct{ ID string } }
				}
			}
		}
	}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace { artifacts(include: ["generate"]) {
  filterTypes(types: ["Generator"]) { items { value(arguments: "{\"content\":\"other\"}") { id } } }
} } } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": ws}})
	require.NoError(t, err)
	require.Len(t, res.Node.Artifacts.FilterTypes.Items, 1)
	require.False(t, madeAlike(t, c, generator, res.Node.Artifacts.FilterTypes.Items[0].Value.ID), "generator with another argument")
}

// A completed generator has an identity of its own. Each completion of a
// generator runs it again, so two completions are not made alike, and neither is
// made like the generator it completes, though __recipeDifferences looks through
// the label of a generator to the plan under it.
func (GeneratorsSuite) TestCompletedGeneratorsHaveTheirOwnIdentity(ctx context.Context, t *testctx.T) {
	c, ws := generatorViewWorkspace(ctx, t, `type View {
  generate: Changeset! @generate { directory.withNewFile("generated.txt", "generated").changes(directory) }
}`, nil)
	generator, _ := generatorIDs(t, c, ws)
	complete := func() string {
		res, err := testutil.QueryWithClient[struct {
			Node struct{ Sync struct{ ID string } }
		}](c, t, `query($id: ID!) { node(id: $id) { ... on Generator { sync { id } } } }`,
			&testutil.QueryOptions{Variables: map[string]any{"id": generator}})
		require.NoError(t, err)
		return res.Node.Sync.ID
	}
	first, second := complete(), complete()
	require.NotEqual(t, first, second, "each completion is a call of its own")
	require.False(t, madeAlike(t, c, first, second), "two completions of one generator")
	require.False(t, madeAlike(t, c, generator, first), "a generator and its completion")
}

// A generator's identity covers the arguments the engine fills in: of two
// copies of the workspace, a change under a +defaultPath directory gives
// another Generator and staleness check, and a change outside it does not.
func (GeneratorsSuite) TestGeneratorIdentityDefaultPath(ctx context.Context, t *testctx.T) {
	c, ws := generatorViewWorkspace(ctx, t, `type View {
  generate(source: Directory! @defaultPath(path: "/data")): Changeset! @generate {
    source.withNewFile("generated.txt", "generated").changes(source)
  }
}`, map[string]string{"data/input.txt": "one", "unrelated.txt": "one"})
	copied := writtenIn(t, c, ws, "unrelated.txt", "two")
	generator, stale := generatorIDs(t, c, copied)

	insideGenerator, insideStale := generatorIDs(t, c, writtenIn(t, c, copied, "data/input.txt", "two"))
	require.False(t, madeAlike(t, c, generator, insideGenerator), "generator with a changed default directory")
	require.False(t, madeAlike(t, c, stale, insideStale), "staleness check with a changed default directory")

	outsideGenerator, outsideStale := generatorIDs(t, c, writtenIn(t, c, ws, "unrelated.txt", "three"))
	require.True(t, madeAlike(t, c, generator, outsideGenerator), "a change outside the default directory")
	require.True(t, madeAlike(t, c, stale, outsideStale), "a change outside the default directory")
}

// A generator whose receiver cannot be constructed is still listed, and fails
// with the constructor's error when it runs.
func (GeneratorsSuite) TestGeneratorBelowFailingReceiver(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fixture := artifactViewWorkspace(t, c, `type View {
  broken: Broken! { raise "receiver is broken" }
  fine: Changeset! @generate { directory.changes(directory) }
}
type Broken {
  generate: Changeset! @generate { directory.changes(directory) }
}`)

	out, err := fixture.With(daggerExec("check", "-l")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "broken")
	require.Contains(t, out, "fine")

	out, err = fixture.With(daggerExecFail("--progress=report", "check")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "receiver is broken")
	require.Regexp(t, `fine\.stale.*OK`, out)

	out, err = fixture.With(daggerExecFail("--progress=report", "generate", "broken/generate", "-y")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "receiver is broken")
}
