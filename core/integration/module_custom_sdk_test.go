package core

// These tests cover modules whose `sdk` points to another Dagger module instead
// of a built-in SDK. They verify local and Git-backed SDK modules, runtime and
// codegen hooks, and SDK modules that implement only part of the provider API.
//
// See also:
// - module_go_test.go: built-in Go SDK behavior.
// - module_python_test.go: built-in Python SDK behavior.
// - module_typescript_test.go: built-in TypeScript SDK behavior.

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func customSDKRuntimeFixture(t *testctx.T, c *dagger.Client, sdkDir string) *core.Container {
	t.Helper()

	return workspaceFixture(t, c, "custom-sdk/runtime").
		With(withTestdataFixture(t, c, "sdk", "sdks", sdkDir))
}

func customSDKLocalFixture(t *testctx.T, c *dagger.Client) *core.Container {
	t.Helper()

	return goGitBase(t, c).
		With(withModuleFixture(t, c, ".", "go/custom-sdk-test-local")).
		With(withModuleFixture(t, c, "coolsdk", "go/custom-sdk-cool-sdk"))
}

func customSDKInitFixture(t *testctx.T, c *dagger.Client) *core.Container {
	t.Helper()

	return goGitBase(t, c).
		With(withModuleFixture(t, c, ".", "go/custom-sdk-init-test")).
		With(withModuleFixture(t, c, "coolsdk", "go/custom-sdk-init-sdk"))
}

func customSDKGitFixture(t *testctx.T, c *dagger.Client, sdkSource string) *core.Container {
	t.Helper()

	cfg := fmt.Sprintf(`{
  "name": "test",
  "engineVersion": "latest",
  "sdk": {
    "source": %q
  },
  "source": "."
}`, sdkSource)

	return goGitBase(t, c).
		With(withTestdataFile(t, c, "main.go", "modules", "go", "custom-sdk-test-git", "main.go")).
		WithNewFile("dagger.json", cfg)
}

func (ModuleSuite) TestCustomSDKRuntime(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	out, err := customSDKRuntimeFixture(t, c, "only-runtime").
		With(daggerCall("hello-world")).
		CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "Hello world")
}

func (ModuleSuite) TestPartialCustomSDKRuntime(ctx context.Context, t *testctx.T) {
	t.Run("only codegen rejects runtime calls", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := customSDKRuntimeFixture(t, c, "only-codegen").
			With(daggerExec("call", "foo")).
			Sync(ctx)
		requireErrOut(t, err, `"./sdk" SDK does not support defining and executing functions`)
	})

	t.Run("only runtime exposes functions", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr := customSDKRuntimeFixture(t, c, "only-runtime")
		out, err := ctr.With(daggerFunctions()).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "hello-world")

		out, err = ctr.With(daggerCall("hello-world")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "Hello world")
	})
}

func (ModuleSuite) TestCustomSDK(ctx context.Context, t *testctx.T) {
	t.Run("local", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		out, err := customSDKLocalFixture(t, c).
			With(daggerCall("fn")).
			Stdout(ctx)

		require.NoError(t, err)
		require.Equal(t, "true", strings.TrimSpace(out))
	})

	testOnMultipleVCS(t, func(ctx context.Context, t *testctx.T, tc vcsTestCase) {
		skipBitbucketWorkspaceDeactivated(t, tc.gitTestRepoRef)
		t.Run("git", func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			privateSetup, cleanup := privateRepoSetup(c, t, tc)
			defer cleanup()

			out, err := customSDKGitFixture(t, c, testGitModuleRef(tc, "cool-sdk")).
				With(privateSetup).
				With(daggerCall("fn")).
				Stdout(ctx)

			require.NoError(t, err)
			require.Equal(t, "true", strings.TrimSpace(out))
		})
	})

	t.Run("module types", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Verify that SDKs can create an exec and call CurrentModule().Source
		// while producing module type definitions.
		out, err := customSDKInitFixture(t, c).
			With(daggerFunctions()).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `cool-fn`)
	})
}

// A function of a module at one commit, whose SDK is a module of another Git
// repository, is answered again until the SDK's branch moves. The branch name
// in the module's dagger.json is the same at the commit it is called at, so the
// SDK's files, which are not in the module's context directory, are what tells
// the calls apart: the module's implementation digest has to take them from the
// SDK module's source. Each call is a session of its own, so only the cache
// connects one to the next, and the function returns a random value after the
// SDK's, so that a call answered from the cache is told from one that ran.
func (ModuleSuite) TestCustomSDKGitBranchMovesUnderAModuleAtOneCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	sdkDir := testDataPath(t, "modules", "go", "custom-sdk-cool-sdk")
	sdkMain, err := os.ReadFile(filepath.Join(sdkDir, "main.go"))
	require.NoError(t, err)
	require.Contains(t, string(sdkMain), `"COOL", "true"`)
	// sdkMainAt is the SDK module's code with a runtime that sets COOL to value
	sdkMainAt := func(value string) string {
		return strings.Replace(string(sdkMain), `"COOL", "true"`, `"COOL", "`+value+`"`, 1)
	}

	// The SDK's repository is a service that takes pushes, so that the test
	// can move its branch.
	sdkSrv, _ := gitService(ctx, t, c, core.NewQuery(c).Host().Directory(sdkDir).WithNewFile("main.go", sdkMainAt("one")))
	sdkRepo := "git://" + startedServiceIP(ctx, t, c, sdkSrv) + "/repo.git"

	// The module is another repository, called at its one commit.
	module := core.NewQuery(c).Directory().
		WithNewFile("main.go", `package main

import (
	"crypto/rand"
	"os"
)

type Test struct{}

func (m *Test) Fn() string {
	return os.Getenv("COOL") + " " + rand.Text()
}
`).
		WithNewFile("dagger.json", fmt.Sprintf(`{
  "name": "test",
  "engineVersion": "latest",
  "sdk": {
    "source": %q
  },
  "source": "."
}`, sdkRepo+"#main"))
	moduleRepo := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, module, "main"))
	commit, err := core.NewQuery(c).Git(moduleRepo).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	call := func() string {
		t.Helper()
		out, err := goGitBase(t, c).
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "call", "-m", moduleRepo + "#" + commit, "fn"}, core.ContainerWithExecOpts{
				DaggerInDaggerNewSession: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}

	first := call()
	require.True(t, strings.HasPrefix(first, "one "), first)
	require.Equal(t, first, call(), "the SDK did not move, so the call is answered from the cache")

	_, err = core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithServiceBinding("sdk", sdkSrv).
		WithEnvVariable("CACHE_BUST", rand.Text()).
		WithExec([]string{"git", "clone", "git://sdk/repo.git", "/src"}).
		WithWorkdir("/src").
		WithNewFile("main.go", sdkMainAt("two")).
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm two && git push origin HEAD:main"}).
		Sync(ctx)
	require.NoError(t, err)

	moved := call()
	require.True(t, strings.HasPrefix(moved, "two "), "the SDK moved, so the call runs again with it: %s", moved)
	require.NotEqual(t, first, moved)
	require.Equal(t, moved, call(), "the call at the SDK's new commit is answered from the cache")
}

// TestUnbundleSDK verifies that you can implement a SDK without
// having to implements the full interface but only the ones you want.
// cc: https://github.com/dagger/dagger/issues/7707
func (ModuleSuite) TestUnbundleSDK(ctx context.Context, t *testctx.T) {
	t.Run("only codegen", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr := customSDKRuntimeFixture(t, c, "only-codegen")

		t.Run("explicit error on dagger call", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.With(daggerExec("call", "foo")).Sync(ctx)

			requireErrOut(t, err, `"./sdk" SDK does not support defining and executing functions`)
		})

		t.Run("explicit error on dagger functions", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.With(daggerFunctions()).Sync(ctx)

			requireErrOut(t, err, `"./sdk" SDK does not support defining and executing functions`)
		})
	})

	t.Run("only runtime", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr := customSDKRuntimeFixture(t, c, "only-runtime")

		t.Run("can run dagger functions", func(ctx context.Context, t *testctx.T) {
			out, err := ctr.With(daggerFunctions()).Stdout(ctx)

			require.NoError(t, err)
			require.Contains(t, out, "hello-world")
		})

		t.Run("can run dagger call", func(ctx context.Context, t *testctx.T) {
			out, err := ctr.With(daggerCall("hello-world")).Stdout(ctx)

			require.NoError(t, err)
			require.Contains(t, out, "Hello world")
		})
	})
}
