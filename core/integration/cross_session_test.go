package core

// These tests cover values reused after one Dagger session ends and another
// begins. They verify module function caching, services, context directories,
// Git auth, sockets, secrets, LLM calls, interfaces, and Dockerfile/Git socket
// use across session boundaries.
//
// See also:
// - cache_test.go: core cache volume and cache-key behavior.
// - engine_persistence_test.go: engine state across restarts.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/dagql/call"
	fscopy "github.com/dagger/dagger/internal/fsutil/copy"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// The cache takes results with equal content for one another, so it must not
// compare objects by their fields alone. They may be of two types, as when one
// module is installed under two names, or of the same-named types of two
// modules, and behave differently.
func (ModuleSuite) TestCrossSessionObjectIdentity(ctx context.Context, t *testctx.T) {
	config := func(name string, deps ...string) string {
		out := fmt.Sprintf("name = %q\nengineVersion = \"v1.0.0-beta.30\"\n\n[runtime]\n  source = \"dang\"\n", name)
		for i := 0; i < len(deps); i += 2 {
			out += fmt.Sprintf("\n[[dependencies]]\n  name = %q\n  source = %q\n", deps[i], deps[i+1])
		}
		return out
	}
	// The objects hold the same content in both modules.
	dep := func(hello string) string {
		return fmt.Sprintf(`type Dep {
  source: Directory!
  new(ws: Workspace!) {
    self.source = ws.directory("/", include: ["data.txt"])
    self
  }
  hello: String! { %q }
  with(dir: Directory!): Directory! { dir.withDirectory("dep", source) }
}
`, hello)
	}
	user := `interface Duck {
  hello: String!
}

type User {
  greet(duck: Duck!): String! { duck.hello }
}
`

	t.Run("one module under two names", func(ctx context.Context, t *testctx.T) {
		// Both modules run in one session, as checks do.
		c := connect(ctx, t)
		base := goGitBase(t, c).
			WithNewFile("dagger.toml", "[modules.one]\nsource = \"one\"\n\n[modules.two]\nsource = \"two\"\n").
			WithNewFile("data.txt", rand.Text()).
			WithNewFile("dep/dagger-module.toml", config("dep")).
			WithNewFile("dep/main.dang", dep("hello"))
		for _, name := range []string{"one", "two"} {
			typ := strings.ToUpper(name[:1]) + name[1:]
			base = base.
				WithNewFile(name+"/dagger-module.toml", config(name, "dep-"+name, "../dep")).
				WithNewFile(name+"/main.dang", fmt.Sprintf(`type %s {
  let ws: Workspace!
  new(ws: Workspace!) {
    self.ws = ws
    self
  }
  run: Void @check {
    dep%s(ws: self.ws).with(directory.withNewFile("x", %q)).sync
    null
  }
}
`, typ, typ, name))
		}
		out, err := base.With(daggerExec("check", "--progress=report")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `dag\+check://\?module=one .*OK`, out)
		require.Regexp(t, `dag\+check://\?module=two .*OK`, out)
	})

	t.Run("two modules under one name", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := goGitBase(t, c).
			WithNewFile("data.txt", rand.Text()).
			WithNewFile("user/dagger-module.toml", config("user")).
			WithNewFile("user/main.dang", user)
		for _, name := range []string{"one", "two"} {
			typ := strings.ToUpper(name[:1]) + name[1:]
			base = base.
				WithNewFile("dep-"+name+"/dagger-module.toml", config("dep")).
				WithNewFile("dep-"+name+"/main.dang", dep(name)).
				WithNewFile(name+"/dagger-module.toml", config(name, "dep", "../dep-"+name, "user", "../user")).
				WithNewFile(name+"/main.dang", fmt.Sprintf(`type %s {
  let ws: Workspace!
  new(ws: Workspace!) {
    self.ws = ws
    self
  }
  run: String! { user.greet(duck: dep(ws: self.ws)) }
}
`, typ))
		}
		for _, name := range []string{"one", "two"} {
			out, err := base.
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				With(daggerCallAt("./"+name, "run")).
				Stdout(ctx)
			require.NoError(t, err, name)
			require.Equal(t, name, strings.TrimSpace(out))
		}
	})
}

// TODO: add more tests for longer chains of cache hits that then diverge (i.e. constructor + some function cache hit, then diverge)
func (ModuleSuite) TestCrossSessionFunctionCaching(ctx context.Context, t *testctx.T) {
	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client) (string, error) {
			return moduleFixture(t, c, "go/cross-session-function-basic").
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				With(daggerCall("fn")).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		out1, err := callMod(c1)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		out2, err := callMod(c2)
		require.NoError(t, err)

		require.Equal(t, out1, out2)
	})

	t.Run("args", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client, parentArg *string, i *int, s *string) (string, error) {
			args := []string{"fn"}
			if parentArg != nil {
				args = append([]string{"--parentArg", *parentArg}, args...)
			}
			if i != nil {
				args = append(args, "--i", strconv.Itoa(*i))
			}
			if s != nil {
				args = append(args, "--s", *s)
			}
			return moduleFixture(t, c, "go/cross-session-function-args").
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				With(daggerCall(args...)).
				Stdout(ctx)
		}

		for _, tc := range []struct {
			name           string
			parentArg1     *string
			parentArg2     *string
			i1             *int
			i2             *int
			s1             *string
			s2             *string
			expectCacheHit bool
		}{
			// NOTE: be careful to not make the same function call in different test cases,
			// it can result in timing of cache hits that interferes with the isolated test
			{
				name:           "unset",
				expectCacheHit: true,
			},
			{
				name:           "unset but diff parent",
				parentArg1:     ptr("p2"),
				parentArg2:     ptr("p3"),
				expectCacheHit: false,
			},
			{
				name:           "same",
				i1:             ptr(1),
				i2:             ptr(1),
				s1:             ptr("1"),
				s2:             ptr("1"),
				expectCacheHit: true,
			},
			{
				name:           "same but diff parent",
				parentArg1:     ptr("p4"),
				i1:             ptr(2),
				i2:             ptr(2),
				s1:             ptr("2"),
				s2:             ptr("2"),
				expectCacheHit: false,
			},
			{
				name:           "all different",
				i1:             ptr(3),
				i2:             ptr(4),
				s1:             ptr("3"),
				s2:             ptr("4"),
				expectCacheHit: false,
			},
			{
				name:           "some different",
				i1:             ptr(5),
				i2:             ptr(5),
				s1:             ptr("5"),
				s2:             ptr("6"),
				expectCacheHit: false,
			},
		} {
			t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
				c1 := connect(ctx, t)
				out1, err := callMod(c1, tc.parentArg1, tc.i1, tc.s1)
				require.NoError(t, err)

				c2 := connect(ctx, t)
				out2, err := callMod(c2, tc.parentArg2, tc.i2, tc.s2)
				require.NoError(t, err)

				if tc.expectCacheHit {
					require.Equal(t, out1, out2)
				} else {
					require.NotEqual(t, out1, out2)
				}
			})
		}
	})

	t.Run("module object field id rebinds on function-cache hit", func(ctx context.Context, t *testctx.T) {
		t.Skip("caller-specific ID rebinding is intentionally removed for now")
	})

	t.Run("same schema but different implementations", func(ctx context.Context, t *testctx.T) {
		// right now calls are cached by module source digest via the `asModule` custom cache key plus
		// the fact that IDs include the module ResultID, verify that behavior works as expected
		callMod := func(c *dagger.Client, fixture string) (string, error) {
			return moduleFixture(t, c, fixture).
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				With(daggerCall("fn")).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		out1, err := callMod(c1, "go/cross-session-impl-one")
		require.NoError(t, err)
		require.Equal(t, "1", out1)

		c2 := connect(ctx, t)
		out2, err := callMod(c2, "go/cross-session-impl-two")
		require.NoError(t, err)
		require.Equal(t, "2", out2)
	})

	t.Run("same source different clients and first disconnects", func(ctx context.Context, t *testctx.T) {
		tmpdir1 := t.TempDir()
		copyTestdataFixture(ctx, t, tmpdir1, "modules", "go", "cross-session-same-source")

		tmpdir2 := t.TempDir()
		err := fscopy.Copy(ctx, tmpdir1, "/", tmpdir2, "/")
		require.NoError(t, err)

		c1 := connect(ctx, t)
		mod1, err := core.NewQuery(c1).ModuleSource(tmpdir1).AsModule().Sync(ctx)
		require.NoError(t, err)
		modID1, err := mod1.ID(ctx)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		mod2, err := core.NewQuery(c2).ModuleSource(tmpdir2).AsModule().Sync(ctx)
		require.NoError(t, err)
		modID2, err := mod2.ID(ctx)
		require.NoError(t, err)

		require.NotEqual(t, modID1, modID2)

		randArg := rand.Text()

		err = mod1.Serve(ctx)
		require.NoError(t, err)
		res1, err := testutil.QueryWithClient[struct {
			Test struct {
				Fn string
			}
		}](c1, t, `{test{fn(rand: "`+randArg+`")}}`, nil)
		require.NoError(t, err)
		require.NotEmpty(t, res1.Test.Fn)

		err = mod2.Serve(ctx)
		require.NoError(t, err)

		res2A, err := testutil.QueryWithClient[struct {
			Test struct {
				Fn string
			}
		}](c2, t, `{test{fn(rand: "`+randArg+`")}}`, nil)
		require.NoError(t, err)
		require.NotEmpty(t, res2A.Test.Fn)

		require.Equal(t, res1.Test.Fn, res2A.Test.Fn)

		require.NoError(t, c1.Close())
		err = os.RemoveAll(tmpdir1)
		require.NoError(t, err)

		randArg = rand.Text()
		res2B, err := testutil.QueryWithClient[struct {
			Test struct {
				Fn string
			}
		}](c2, t, `{test{fn(rand: "`+randArg+`")}}`, nil)
		require.NoError(t, err)
		require.NotEmpty(t, res2B.Test.Fn)

		require.NotEqual(t, res1.Test.Fn, res2B.Test.Fn)
	})
}

// A module object can store another object in a private (undeclared) field.
// The stored value is an engine-result handle, and the cached parent object
// state can be reused by later sessions through default function caching, so
// the handle must keep the referenced result retained for as long as the
// parent result lives. dagql dependency tracking must include private-field
// handles, so a later session's cache hit can still resolve the referenced
// result after its owning session closes. The referenced
// credential result here is produced and read only by never-cached functions,
// so nothing else retains it across sessions.
func (ModuleSuite) TestCrossSessionPrivateFieldResultRetention(ctx context.Context, t *testctx.T) {
	// The same seed in both sessions makes the second holder call a cache hit
	// while keeping this test run isolated from any earlier engine state.
	seed := rand.Text()
	callMod := func(c *dagger.Client, salt string) (string, error) {
		return moduleFixture(t, c, "go/cross-session-private-field").
			With(withModuleFixture(t, c, "cred", "go/cross-session-private-field-cred")).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			With(daggerCall("holder", "--seed", seed, "use", "--salt", salt)).
			Stdout(ctx)
	}

	c1 := connect(ctx, t)
	salt1 := rand.Text()
	out1, err := callMod(c1, salt1)
	require.NoError(t, err)
	gotSalt1, token1, ok := strings.Cut(strings.TrimSpace(out1), ":")
	require.True(t, ok, "unexpected output %q", out1)
	require.Equal(t, salt1, gotSalt1)
	require.NotEmpty(t, token1)

	// Close the first session so the credential result loses its session
	// ownership; only the cached holder result's dependency edge can keep it
	// alive now.
	require.NoError(t, c1.Close())

	c2 := connect(ctx, t)
	salt2 := rand.Text()
	out2, err := callMod(c2, salt2)
	require.NoError(t, err)
	gotSalt2, token2, ok := strings.Cut(strings.TrimSpace(out2), ":")
	require.True(t, ok, "unexpected output %q", out2)
	require.Equal(t, salt2, gotSalt2)

	// Same token proves the second session reused the cached holder state and
	// the private-field credential result was still resolvable.
	require.Equal(t, token1, token2)
}

// A module object cached by one session keeps its module's class usable by
// later sessions after the first session closes: the cached object owns the
// operational module, and every call scopes that module in the calling
// session. The method runs in the module's container runtime and exercises
// the operational context that must survive: currentModule, a contextual
// default path, and a module-scoped cache volume.
func (ModuleSuite) TestCrossSessionHolderRuntimeAfterSessionClose(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	callMod := func(c *dagger.Client, salt string) (string, error) {
		return moduleFixture(t, c, "go/cross-session-holder-runtime").
			WithNewFile("marker.txt", "marker-"+seed).
			WithNewFile("data/hello.txt", "hello-"+seed).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			With(daggerCall("holder", "--seed", seed, "use", "--salt", salt)).
			Stdout(ctx)
	}
	type holderOutput struct {
		seed, nonce, salt, marker, contextual, seen string
	}
	parse := func(out string) holderOutput {
		t.Helper()
		parts := strings.Split(strings.TrimSpace(out), "|")
		require.Len(t, parts, 6, "unexpected output %q", out)
		return holderOutput{parts[0], parts[1], parts[2], parts[3], parts[4], parts[5]}
	}

	c1 := connect(ctx, t)
	salt1 := rand.Text()
	out1, err := callMod(c1, salt1)
	require.NoError(t, err)
	first := parse(out1)
	require.Equal(t, seed, first.seed)
	require.NotEmpty(t, first.nonce)
	require.Equal(t, salt1, first.salt)
	require.Equal(t, "marker-"+seed, first.marker)
	require.Equal(t, "hello-"+seed, first.contextual)
	require.Equal(t, salt1, first.seen)

	// Close the first session: the module it loaded and installed loses its
	// session ownership, and only the cached holder result can retain it.
	require.NoError(t, c1.Close())

	c2 := connect(ctx, t)
	salt2 := rand.Text()
	out2, err := callMod(c2, salt2)
	require.NoError(t, err)
	second := parse(out2)
	require.Equal(t, seed, second.seed)
	require.Equal(t, first.nonce, second.nonce, "the second session must reuse the cached holder, not reconstruct it")
	require.Equal(t, salt2, second.salt)
	require.Equal(t, "marker-"+seed, second.marker, "currentModule must resolve the module source")
	require.Equal(t, "hello-"+seed, second.contextual, "the contextual default must resolve from the module context")
	require.Equal(t, salt1+","+salt2, second.seen, "the module-scoped cache volume must be shared across sessions")
}

func ptr[T any](v T) *T {
	return &v
}

func (ModuleSuite) TestCrossSessionServices(ctx context.Context, t *testctx.T) {
	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client, rand string) (string, error) {
			return moduleFixture(t, c, "go/cross-session-services").
				With(daggerCall("fn", "--rand", rand)).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		rand1 := rand.Text()
		out1, err := callMod(c1, rand1)
		require.NoError(t, err)
		require.Equal(t, rand1, out1)

		c2 := connect(ctx, t)
		rand2 := rand.Text()
		out2, err := callMod(c2, rand2)
		require.NoError(t, err)
		require.Equal(t, rand2, out2)

		require.NotEqual(t, out1, out2)

		require.NoError(t, c1.Close())

		c3 := connect(ctx, t)
		rand3 := rand.Text()
		out3, err := callMod(c3, rand3)
		require.NoError(t, err)
		require.Equal(t, rand3, out3)

		require.NotEqual(t, out1, out3)
		require.NotEqual(t, out2, out3)
	})
}

// A Directory argument with +defaultPath="/" must
// resolve from the module source context even after the client that first
// loaded the module has closed, so the second client cannot depend on the first
// client's in-memory module/context lookup state.
func (ModuleSuite) TestCrossSessionContextDirectoryDefaultPath(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-context-directory-default")

	callEntries := func(c *dagger.Client, cacheBust string) []string {
		mod, err := core.NewQuery(c).ModuleSource(modDir).AsModule().Sync(ctx)
		require.NoError(t, err)
		require.NoError(t, mod.Serve(ctx))

		res, err := testutil.QueryWithClient[struct {
			Test struct {
				Entries []string
			}
		}](c, t, `query Entries($cacheBust: String!) { test { entries(cacheBust: $cacheBust) } }`, &testutil.QueryOptions{
			Operation: "Entries",
			Variables: map[string]any{
				"cacheBust": cacheBust,
			},
		})
		require.NoError(t, err)
		return res.Test.Entries
	}

	c1 := connect(ctx, t)
	entries1 := callEntries(c1, rand.Text())
	require.Contains(t, entries1, "dagger-module.toml")
	require.Contains(t, entries1, "foo.txt")
	require.NoError(t, c1.Close())

	c2 := connect(ctx, t)
	entries2 := callEntries(c2, rand.Text())
	require.Contains(t, entries2, "dagger-module.toml")
	require.Contains(t, entries2, "foo.txt")
}

// TestCrossSessionWorkspaceDockerfileRecipe covers a host-directory recipe
// crossing a session boundary through module wiring. The first CLI session
// persists the provider's host-backed Workspace.directory result. The second
// session resolves a different provider function through settings and passes
// a fresh, content-equivalent directory through the Dockerfile converter.
// Loading that converted Container ID must not reuse the first session's
// Host.directory call in the provider module's client context, which has no
// host filesync attachable.
func (ModuleSuite) TestCrossSessionWorkspaceDockerfileRecipe(ctx context.Context, t *testctx.T) {
	root := t.TempDir()
	initGitRepo(ctx, t, root)
	copyTestdataFixture(ctx, t, filepath.Join(root, "workspace-container-provider"), "services", "workspace-container-provider")
	copyTestdataFixture(ctx, t, filepath.Join(root, "service-ref-consumer"), "services", "service-ref-consumer")
	app := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(app, "context"), 0o755))
	unique := rand.Text()
	require.NoError(t, os.WriteFile(filepath.Join(app, "marker.txt"), []byte(unique), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(app, "context", "Dockerfile"), []byte("FROM scratch\nCOPY marker.txt /marker.txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(app, "context", "marker.txt"), []byte(unique), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(app, "dagger.toml"), []byte(`[modules.workspace-container-provider]
source = "../workspace-container-provider"

[modules.service-ref-consumer]
source = "../service-ref-consumer"
settings.base = "dag://workspace-container-provider/dockerfile-image"
`), 0o644))

	prime, err := hostDaggerExecRaw(ctx, t, app, "--silent", "call", "workspace-container-provider", "context-directory", "entries")
	require.NoError(t, err, string(prime))

	out, err := hostDaggerOutput(ctx, t, app, "--silent", "call", "service-ref-consumer", "container-provided-by")
	require.NoError(t, err, string(out))
	require.Equal(t, "workspace-container-provider:dockerfile", strings.TrimSpace(string(out)))
}

func (SecretSuite) TestCrossSessionGitAuthScoping(ctx context.Context, t *testctx.T) {
	t.Run("core git", func(ctx context.Context, t *testctx.T) {
		authTokenTestCase := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.NotEmpty(t, authTokenTestCase.encodedToken)

		sshTestCase := getVCSTestCase(t, "ssh://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.True(t, sshTestCase.sshKey)

		runTest := func(ctx context.Context, t *testctx.T, testCase vcsTestCase, expectedErr string) {
			var err error

			// sanity test fail when no auth given
			c1 := connect(ctx, t)
			_, err = goGitBase(t, c1).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(daggerExecRaw("core",
					"git",
					"--url", testCase.gitTestRepoRef,
					"head",
					"tree",
				)).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)

			// pull the git repo with auth, get it into the cache
			c2 := connect(ctx, t)
			withRepo, withRepoCleanup := privateRepoSetup(c2, t, testCase)
			t.Cleanup(withRepoCleanup)
			_, err = goGitBase(t, c2).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(withRepo).
				With(daggerExecRaw("core",
					"git",
					"--url", testCase.gitTestRepoRef,
					"head",
					"tree",
				)).
				Sync(ctx)
			require.NoError(t, err)

			// try again with no auth, should fail
			c3 := connect(ctx, t)
			_, err = goGitBase(t, c3).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(daggerExecRaw("core",
					"git",
					"--url", testCase.gitTestRepoRef,
					"head",
					"tree",
				)).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)

			// try again on same session but with auth, should succeed now
			withRepo, withRepoCleanup = privateRepoSetup(c3, t, testCase)
			t.Cleanup(withRepoCleanup)
			_, err = goGitBase(t, c3).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(withRepo).
				With(daggerExecRaw("core",
					"git",
					"--url", testCase.gitTestRepoRef,
					"head",
					"tree",
				)).
				Sync(ctx)
			require.NoError(t, err)
		}

		t.Run("auth token", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, authTokenTestCase, "Authentication failed")
		})
		t.Run("ssh key", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, sshTestCase, "SSH URLs are not supported without an SSH socket")
		})
	})

	t.Run("git module source", func(ctx context.Context, t *testctx.T) {
		authTokenTestCase := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.NotEmpty(t, authTokenTestCase.encodedToken)

		sshTestCase := getVCSTestCase(t, "ssh://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.True(t, sshTestCase.sshKey)

		runTest := func(ctx context.Context, t *testctx.T, testCase vcsTestCase, expectedErr string) {
			var err error
			fixture := "go/private-git-dep-http"
			if testCase.sshKey {
				fixture = "go/private-git-dep-ssh"
			}

			// sanity test fail when no auth given
			c1 := connect(ctx, t)
			_, err = moduleFixture(t, c1, fixture).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(daggerCallAt(".", "fn")).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)

			// pull the git repo with auth, get it into the cache
			c2 := connect(ctx, t)
			withRepo, withRepoCleanup := privateRepoSetup(c2, t, testCase)
			t.Cleanup(withRepoCleanup)
			_, err = moduleFixture(t, c2, fixture).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(withRepo).
				With(daggerCallAt(".", "fn")).
				Sync(ctx)
			require.NoError(t, err)

			// try again with no auth, should fail
			c3 := connect(ctx, t)
			_, err = moduleFixture(t, c3, fixture).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(daggerCallAt(".", "fn")).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)

			// try again on same session but with auth, should succeed now
			withRepo, withRepoCleanup = privateRepoSetup(c3, t, testCase)
			t.Cleanup(withRepoCleanup)
			_, err = moduleFixture(t, c3, fixture).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(withRepo).
				With(daggerCallAt(".", "fn")).
				Sync(ctx)
			require.NoError(t, err)
		}

		t.Run("auth token", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, authTokenTestCase, "Authentication failed")
		})
		t.Run("ssh key", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, sshTestCase, "SSH URLs are not supported without an SSH socket")
		})
	})

	// A remote workspace selected by a commit SHA, as native CI selects one:
	// a session without credentials can't read a private workspace another
	// session read with them.
	t.Run("remote workspace at a commit", func(ctx context.Context, t *testctx.T) {
		authTokenTestCase := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.NotEmpty(t, authTokenTestCase.encodedToken)

		sshTestCase := getVCSTestCase(t, "ssh://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.True(t, sshTestCase.sshKey)

		runTest := func(ctx context.Context, t *testctx.T, testCase vcsTestCase, expectedErr string) {
			workspaceRef := testCase.gitTestRepoRef + "@" + testCase.gitTestRepoCommit
			read := workspaceSelectionDaggerQuery(`{currentWorkspace{directory(path: "."){entries}}}`, "-W", workspaceRef)
			var err error

			// sanity test fail when no auth given
			c1 := connect(ctx, t)
			_, err = goGitBase(t, c1).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(read).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)

			// read the workspace with auth, get it into the cache
			c2 := connect(ctx, t)
			withRepo, withRepoCleanup := privateRepoSetup(c2, t, testCase)
			t.Cleanup(withRepoCleanup)
			_, err = goGitBase(t, c2).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(withRepo).
				With(read).
				Sync(ctx)
			require.NoError(t, err)

			// try again with no auth, should fail
			c3 := connect(ctx, t)
			_, err = goGitBase(t, c3).
				WithEnvVariable("CACHEBUST", rand.Text()).
				With(read).
				Sync(ctx)
			requireErrOut(t, err, expectedErr)
		}

		t.Run("auth token", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, authTokenTestCase, "Authentication failed")
		})
		t.Run("ssh key", func(ctx context.Context, t *testctx.T) {
			runTest(ctx, t, sshTestCase, "SSH URLs are not supported without an SSH socket")
		})
	})
}

func (GitSuite) TestCrossSessionGitRepositoryIdentity(ctx context.Context, t *testctx.T) {
	// Query.git discovers implicit credentials per client, but once those are
	// resolved the repository is described entirely by its explicit inputs. A
	// public repository has none, so separate sessions must share one result;
	// otherwise everything derived from it (bundle imports, checkouts, snapshot
	// reconstruction) re-executes for every new CLI process.
	const repoURL = "https://github.com/dagger/dagger"

	newPinnedClient := func(commit string) *dagger.Client {
		workdir := t.TempDir()
		hostGitInit(t, workdir)
		writeEmptyWorkspaceConfig(t, workdir)
		writeGitRefLock(t, workdir, "git.ref", "main", commit)
		return connect(ctx, t, dagger.WithWorkdir(workdir))
	}
	c1 := newPinnedClient(lockTestGitBranchCommit)
	id1, err := core.NewQuery(c1).Git(repoURL).ID(ctx)
	require.NoError(t, err)

	c2 := newPinnedClient(lockTestGitStaleCommit)
	id2, err := core.NewQuery(c2).Git(repoURL).ID(ctx)
	require.NoError(t, err)

	// Clients receive handle-form IDs that reference one engine-local cached
	// result, so equal IDs mean both sessions share the same repository.
	require.Equal(t, id1, id2)

	// A ref pinned by full SHA never consults a workspace lock, so it is
	// shared too: workspace snapshots pin their refs this way.
	const sha = "0b46ea3c49b5d67509f67747742e5d8b24be9ef7"
	ref1, err := core.NewQuery(c1).Git(repoURL).Ref(sha).ID(ctx)
	require.NoError(t, err)
	ref2, err := core.NewQuery(c2).Git(repoURL).Ref(sha).ID(ctx)
	require.NoError(t, err)
	require.Equal(t, ref1, ref2)

	// Named refs must consult each client's workspace lock. Equal pins may
	// share a result, but these different pins must resolve to different commits.
	commit1, err := core.NewQuery(c1).Git(repoURL).Ref("main").CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, lockTestGitBranchCommit, commit1)
	commit2, err := core.NewQuery(c2).Git(repoURL).Ref("main").CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, lockTestGitStaleCommit, commit2)
	require.NotEqual(t, commit1, commit2)
	main1, err := core.NewQuery(c1).Git(repoURL).Ref("main").ID(ctx)
	require.NoError(t, err)
	main2, err := core.NewQuery(c2).Git(repoURL).Ref("main").ID(ctx)
	require.NoError(t, err)
	require.NotEqual(t, main1, main2)
}

func (ModuleSuite) TestCrossSessionSockets(ctx context.Context, t *testctx.T) {
	tmp := t.TempDir()
	sock := filepath.Join(tmp, "test.sock")

	l, err := net.Listen("unix", sock)
	require.NoError(t, err)

	defer l.Close()

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Logf("accept: %s", err)
					panic(err)
				}
				return
			}

			n, err := io.Copy(c, c)
			if err != nil {
				t.Logf("hello: %s", err)
				panic(err)
			}

			t.Logf("copied %d bytes", n)

			err = c.Close()
			if err != nil {
				t.Logf("close: %s", err)
				panic(err)
			}
		}
	}()

	modTmpdir := filepath.Join(tmp, "mod")
	copyTestdataFixture(ctx, t, modTmpdir, "modules", "go", "cross-session-socket")

	c1 := connect(ctx, t)
	err = core.NewQuery(c1).ModuleSource(modTmpdir).AsModule().Serve(ctx)
	require.NoError(t, err)
	sockID1, err := core.NewQuery(c1).Host().UnixSocket(sock).ID(ctx)
	require.NoError(t, err)
	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c1, t, `{test{fn(sock: "`+string(sockID1)+`", msg: "blah")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "blah", res1.Test.Fn)

	c2 := connect(ctx, t)
	err = core.NewQuery(c2).ModuleSource(modTmpdir).AsModule().Serve(ctx)
	require.NoError(t, err)
	sockID2, err := core.NewQuery(c2).Host().UnixSocket(sock).ID(ctx)
	require.NoError(t, err)
	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c2, t, `{test{fn(sock: "`+string(sockID2)+`", msg: "blah")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "blah", res2.Test.Fn)

	require.NoError(t, c1.Close())

	res2b, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c2, t, `{test{fn(sock: "`+string(sockID2)+`", msg: "omg")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "omg", res2b.Test.Fn)
}

func (ModuleSuite) TestCrossSessionSecrets(ctx context.Context, t *testctx.T) {
	// verify that setSecret-producing calls do not transfer cached secrets across
	// sessions; each session should rerun and produce a fresh secret value
	t.Run("cached set-secret transfers", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client) (string, error) {
			return moduleFixture(t, c, "go/cross-session-secret-set").
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				With(daggerCall("make", "plaintext")).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		out1, err := callMod(c1)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		out2, err := callMod(c2)
		require.NoError(t, err)

		require.NotEqual(t, out1, out2)

		// close original client and ensure a later session still reruns rather than
		// reusing either earlier secret value
		require.NoError(t, c1.Close())

		c3 := connect(ctx, t)
		out3, err := callMod(c3)
		require.NoError(t, err)

		require.NotEqual(t, out1, out3)
		require.NotEqual(t, out2, out3)
	})

	t.Run("different secrets with same name do not cache", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client, val string) (string, error) {
			return moduleFixture(t, c, "go/cross-session-secret-same-name").
				With(daggerCall("fn", "--val", val)).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		randVal1 := rand.Text()
		out1, err := callMod(c1, randVal1)
		require.NoError(t, err)
		require.Equal(t, randVal1, out1)

		c2 := connect(ctx, t)
		randVal2 := rand.Text()
		out2, err := callMod(c2, randVal2)
		require.NoError(t, err)
		require.Equal(t, randVal2, out2)

		require.NotEqual(t, out1, out2)
	})

	t.Run("secret uris", func(ctx context.Context, t *testctx.T) {
		tmpdir := t.TempDir()
		copyTestdataFixture(ctx, t, tmpdir, "modules", "go", "cross-session-secret-uri-container")

		c1 := connect(ctx, t)
		err := core.NewQuery(c1).ModuleSource(tmpdir).AsModule().Serve(ctx)
		require.NoError(t, err)

		secretID1, err := core.NewQuery(c1).Secret("cmd://echo -n foo").ID(ctx)
		require.NoError(t, err)

		res1, err := testutil.QueryWithClient[struct {
			Test struct {
				Fn struct {
					ID core.ID
				}
			}
		}](c1, t, `{test{fn(secret:"`+string(secretID1)+`"){id}}}`, nil)
		require.NoError(t, err)
		ctrID1 := res1.Test.Fn.ID
		require.NotEmpty(t, ctrID1)
		ctr1, err := core.Load[*core.Container](ctx, core.NewQuery(c1), ctrID1)
		require.NoError(t, err)
		_, err = ctr1.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"true"}).
			Stdout(ctx)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		err = core.NewQuery(c2).ModuleSource(tmpdir).AsModule().Serve(ctx)
		require.NoError(t, err)

		secretID2, err := core.NewQuery(c2).Secret("cmd://echo -n foo").ID(ctx)
		require.NoError(t, err)

		res2, err := testutil.QueryWithClient[struct {
			Test struct {
				Fn struct {
					ID core.ID
				}
			}
		}](c2, t, `{test{fn(secret:"`+string(secretID2)+`"){id}}}`, nil)
		require.NoError(t, err)
		ctrID2 := res2.Test.Fn.ID
		require.NotEmpty(t, ctrID2)

		require.NoError(t, c1.Close())

		ctr2, err := core.Load[*core.Container](ctx, core.NewQuery(c2), ctrID2)
		require.NoError(t, err)
		_, err = ctr2.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"true"}).
			Stdout(ctx)
		require.NoError(t, err)
	})

	t.Run("secret uri plaintext", func(ctx context.Context, t *testctx.T) {
		callMod := func(c *dagger.Client, val string) (string, error) {
			return moduleFixture(t, c, "go/cross-session-secret-plaintext").
				WithEnvVariable("DASECRET", val).
				With(daggerCall(
					"check-plaintext",
					"--s", "env://DASECRET",
					"--expected", val,
				)).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		randVal1 := rand.Text()
		_, err := callMod(c1, randVal1)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		randVal2 := rand.Text()
		_, err = callMod(c2, randVal2)
		require.NoError(t, err)
	})

	t.Run("contenthash cache hit with secrets", func(ctx context.Context, t *testctx.T) {
		authTokenTestCase := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")
		require.NotEmpty(t, authTokenTestCase.encodedToken)

		callMod := func(c *dagger.Client, cacheBust string) (string, error) {
			return moduleFixture(t, c, "go/cross-session-secret-contenthash").
				With(daggerCall(
					"fn",
					"--cache-bust", cacheBust,
					"--username", authTokenTestCase.httpAuthUsername,
					"--token-plaintext", authTokenTestCase.token(),
					"stdout",
				)).
				Stdout(ctx)
		}

		c1 := connect(ctx, t)
		randVal1 := rand.Text()
		_, err := callMod(c1, randVal1)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		randVal2 := rand.Text()
		_, err = callMod(c2, randVal2)
		require.NoError(t, err)
	})
}

func (LLMSuite) TestCrossSessionLLM(ctx context.Context, t *testctx.T) {
	// verify that llm settings read from clients don't cache across sessions
	c1 := connect(ctx, t)
	out, err := goGitBase(t, c1).
		WithEnvVariable("ANTHROPIC_MODEL", "claude-3-5-sonnet-latest").
		With(daggerExecRaw("core", "llm", "model")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "claude-3-5-sonnet-latest", out)

	c2 := connect(ctx, t)
	out, err = goGitBase(t, c2).
		WithEnvVariable("OPENAI_MODEL", "gpt-4.1").
		With(daggerExecRaw("core", "llm", "model")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "gpt-4.1", out)
}

func (ModuleSuite) TestCrossSessionContextualDirWithPrivate(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-contextual-private")

	err := os.MkdirAll(filepath.Join(modDir, "crap"), 0755)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "crap", "foo.txt"), []byte(rand.Text()), 0644))

	c1 := connect(ctx, t)
	mod1, err := core.NewQuery(c1).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod1.Serve(ctx)
	require.NoError(t, err)

	c2 := connect(ctx, t)
	mod2, err := core.NewQuery(c2).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod2.Serve(ctx)
	require.NoError(t, err)

	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Nop string
		}
	}](c1, t, `{test{nop}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "nop", res1.Test.Nop)

	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Nop2 string
		}
	}](c2, t, `{test{nop2}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "nop2", res2.Test.Nop2)

	require.NoError(t, c1.Close())
	time.Sleep(1 * time.Second)

	res3, err := testutil.QueryWithClient[struct {
		Test struct {
			Obj struct {
				Ents []string
			}
		}
	}](c2, t, `{test{obj{ents}}}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res3.Test.Obj.Ents)
}

func (ModuleSuite) TestCrossSessionContextualDirChange(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-contextual-change")

	err := os.MkdirAll(filepath.Join(modDir, "crap"), 0755)
	require.NoError(t, err)
	rand1 := rand.Text()
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "crap", "foo.txt"), []byte(rand1), 0644))

	c1 := connect(ctx, t)
	mod1, err := core.NewQuery(c1).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod1.Serve(ctx)
	require.NoError(t, err)

	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Obj struct {
				Foo string
			}
		}
	}](c1, t, `{test{obj{foo}}}`, nil)
	require.NoError(t, err)
	require.Equal(t, rand1, res1.Test.Obj.Foo)

	rand2 := rand.Text()
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "crap", "foo.txt"), []byte(rand2), 0644))

	c2 := connect(ctx, t)
	mod2, err := core.NewQuery(c2).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod2.Serve(ctx)
	require.NoError(t, err)

	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Obj struct {
				Foo string
			}
		}
	}](c2, t, `{test{obj{foo}}}`, nil)
	require.NoError(t, err)
	require.Equal(t, rand2, res2.Test.Obj.Foo)
}

func (ModuleSuite) TestCrossSessionContextualDirCacheHit(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-contextual-cache-hit")

	err := os.MkdirAll(filepath.Join(modDir, "crap"), 0755)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "crap", "foo.txt"), []byte(rand.Text()), 0644))

	c1 := connect(ctx, t)
	mod1, err := core.NewQuery(c1).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod1.Serve(ctx)
	require.NoError(t, err)

	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Rand string
		}
	}](c1, t, `{test{rand}}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res1.Test.Rand)

	c2 := connect(ctx, t)
	mod2, err := core.NewQuery(c2).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod2.Serve(ctx)
	require.NoError(t, err)

	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Rand string
		}
	}](c2, t, `{test{rand}}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res2.Test.Rand)

	require.Equal(t, res1.Test.Rand, res2.Test.Rand)

	require.NoError(t, os.WriteFile(filepath.Join(modDir, "crap", "foo.txt"), []byte(rand.Text()), 0644))

	c3 := connect(ctx, t)
	mod3, err := core.NewQuery(c3).ModuleSource(modDir).AsModule().Sync(ctx)
	require.NoError(t, err)
	err = mod3.Serve(ctx)
	require.NoError(t, err)

	res3, err := testutil.QueryWithClient[struct {
		Test struct {
			Rand string
		}
	}](c3, t, `{test{rand}}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res3.Test.Rand)

	require.NotEqual(t, res1.Test.Rand, res3.Test.Rand)
}

// TestCrossSessionSecretURIRecipeReplay distinguishes replaying a secret's
// construction from rebinding new credentials under its old content identity.
// The latter would incorrectly make the old container output usable again.
func (SecretSuite) TestCrossSessionSecretURIRecipeReplay(ctx context.Context, t *testctx.T) {
	for _, customCacheKey := range []bool{false, true} {
		name := "content identity changes"
		if customCacheKey {
			name = "explicit cache equivalence"
		}
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			source, sink := connectWithTrace(ctx, t, engineconn.Config{
				ExtraEnv: []string{"REPLAY_SECRET=before"},
			})
			opts := core.SecretOpts{}
			if customCacheKey {
				opts.CacheKey = rand.Text()
			}
			secret := core.NewQuery(source).Secret("env://REPLAY_SECRET", opts)
			secretID, err := secret.ID(ctx)
			require.NoError(t, err)
			ctr := core.NewQuery(source).Container().From(alpineImage).
				WithSecretVariable("VALUE", secret).
				WithExec([]string{"sh", "-c", `printf '%s' "$VALUE" | base64`})
			before, err := ctr.Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "YmVmb3Jl\n", before)
			id, err := ctr.ID(ctx)
			require.NoError(t, err)
			var binding struct {
				LLM struct {
					WithTools struct{ ID string }
				}
			}
			require.NoError(t, source.Do(ctx, &dagger.Request{
				Query:     `query($id: ID!) { llm { withTools(object: $id) { id } } }`,
				Variables: map[string]any{"id": string(id)},
			}, &dagger.Response{Data: &binding}))
			portable, err := sink.captureLLMRecipe(ctx, t, source,
				core.Ref[*core.LLM](core.NewQuery(source), core.ID(binding.LLM.WithTools.ID)))
			require.NoError(t, err)
			llmRecipe := new(call.ID)
			require.NoError(t, llmRecipe.Decode(string(unownedRecipe(t, portable))))
			require.Equal(t, "withTools", llmRecipe.Field())
			var receiver *call.ID
			for _, arg := range llmRecipe.Args() {
				if arg.Name() == "object" {
					receiver = arg.Value().(*call.LiteralID).Value()
				}
			}
			require.NotNil(t, receiver)
			require.False(t, receiver.IsHandle())
			recipe, err := receiver.Encode()
			require.NoError(t, err)

			// The source stays connected so the target cannot accidentally pass
			// by falling back to the original client's still-live attachables.
			target, _ := connectWithTrace(ctx, t, engineconn.Config{
				ExtraEnv: []string{"REPLAY_SECRET=after"},
			})
			after, err := core.Ref[*core.Container](core.NewQuery(target), core.ID(recipe)).Stdout(ctx)
			require.NoError(t, err)
			plaintext, secretErr := core.Ref[*core.Secret](core.NewQuery(target), secretID).Plaintext(ctx)
			if customCacheKey {
				// Explicit cache keys deliberately equate different plaintexts.
				// The new binding supplies B, but cached computations still use A.
				require.Equal(t, before, after)
				require.NoError(t, secretErr)
				require.Equal(t, "after", plaintext)
			} else {
				require.Equal(t, "YWZ0ZXI=\n", after)
				// Replaying must not authorize the old A-content handle.
				require.ErrorContains(t, secretErr, "has not bound the session resources")
			}
		})
	}
}

func (SecretSuite) TestCrossSessionSecretURICaching(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	err := fscopy.Copy(ctx, testDataPath(t, "modules", "go", "secret-uri-caching"), "/", modDir, "/")
	require.NoError(t, err)

	t.Run("default plaintext based cache key", func(ctx context.Context, t *testctx.T) {
		c1 := connect(ctx, t, dagger.WithEnvironmentVariable("FOO", "1"))
		c2 := connect(ctx, t, dagger.WithEnvironmentVariable("FOO", "2"))

		err := core.NewQuery(c1).ModuleSource(modDir).AsModule().Serve(ctx)
		require.NoError(t, err)

		err = core.NewQuery(c2).ModuleSource(modDir).AsModule().Serve(ctx)
		require.NoError(t, err)

		s1 := core.NewQuery(c1).Secret("env://FOO")
		s1id, err := s1.ID(ctx)
		require.NoError(t, err)
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn string
				}
			}](c1, t, `{test{fn(secret: "`+string(s1id)+`")}}`, nil)
			require.NoError(t, err)
			require.Equal(t, "1", res.Test.Fn)
		}
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn2 struct {
						Stdout string
					}
				}
			}](c1, t, `{test{fn2(secret: "`+string(s1id)+`"){stdout}}}`, nil)
			require.NoError(t, err)
			out1, err := base64.StdEncoding.DecodeString(res.Test.Fn2.Stdout)
			require.NoError(t, err)
			require.Equal(t, "1", string(out1))
		}

		s2 := core.NewQuery(c2).Secret("env://FOO")
		s2id, err := s2.ID(ctx)
		require.NoError(t, err)
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn string
				}
			}](c2, t, `{test{fn(secret: "`+string(s2id)+`")}}`, nil)
			require.NoError(t, err)
			require.Equal(t, "2", res.Test.Fn)
		}
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn2 struct {
						Stdout string
					}
				}
			}](c2, t, `{test{fn2(secret: "`+string(s2id)+`"){stdout}}}`, nil)
			require.NoError(t, err)
			out2, err := base64.StdEncoding.DecodeString(res.Test.Fn2.Stdout)
			require.NoError(t, err)
			require.Equal(t, "2", string(out2))
		}
	})

	t.Run("custom cache key", func(ctx context.Context, t *testctx.T) {
		c1 := connect(ctx, t, dagger.WithEnvironmentVariable("FOO", "1"))
		c2 := connect(ctx, t, dagger.WithEnvironmentVariable("FOO", "2"))

		err := core.NewQuery(c1).ModuleSource(modDir).AsModule().Serve(ctx)
		require.NoError(t, err)

		err = core.NewQuery(c2).ModuleSource(modDir).AsModule().Serve(ctx)
		require.NoError(t, err)

		cacheKey := rand.Text()

		s1 := core.NewQuery(c1).Secret("env://FOO", core.SecretOpts{CacheKey: cacheKey})
		s1id, err := s1.ID(ctx)
		require.NoError(t, err)
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn string
				}
			}](c1, t, `{test{fn(secret: "`+string(s1id)+`")}}`, nil)
			require.NoError(t, err)
			require.Equal(t, "1", res.Test.Fn)
		}
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn2 struct {
						Stdout string
					}
				}
			}](c1, t, `{test{fn2(secret: "`+string(s1id)+`"){stdout}}}`, nil)
			require.NoError(t, err)
			out1, err := base64.StdEncoding.DecodeString(res.Test.Fn2.Stdout)
			require.NoError(t, err)
			require.Equal(t, "1", string(out1))
		}

		s2 := core.NewQuery(c2).Secret("env://FOO", core.SecretOpts{CacheKey: cacheKey})
		s2id, err := s2.ID(ctx)
		require.NoError(t, err)
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn string
				}
			}](c2, t, `{test{fn(secret: "`+string(s2id)+`")}}`, nil)
			require.NoError(t, err)
			require.Equal(t, "1", res.Test.Fn)
		}
		{
			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Fn2 struct {
						Stdout string
					}
				}
			}](c2, t, `{test{fn2(secret: "`+string(s2id)+`"){stdout}}}`, nil)
			require.NoError(t, err)
			out2, err := base64.StdEncoding.DecodeString(res.Test.Fn2.Stdout)
			require.NoError(t, err)
			require.Equal(t, "1", string(out2))
		}
	})

	t.Run("dagger call default cache key", func(ctx context.Context, t *testctx.T) {
		c1 := connect(ctx, t)
		c2 := connect(ctx, t)

		{
			out, err := goGitBase(t, c1).
				WithMountedDirectory("/src", core.NewQuery(c1).Host().Directory(modDir)).
				WithWorkdir("/src").
				WithEnvVariable("FOO", "1").
				With(daggerCallAt(".", "fn-2", "--secret", "env://FOO", "stdout")).
				Stdout(ctx)
			require.NoError(t, err)
			outDecoded, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err, out)
			require.Equal(t, "1", string(outDecoded))
		}
		{
			out, err := goGitBase(t, c2).
				WithMountedDirectory("/src", core.NewQuery(c2).Host().Directory(modDir)).
				WithWorkdir("/src").
				WithEnvVariable("FOO", "2").
				With(daggerCallAt(".", "fn-2", "--secret", "env://FOO", "stdout")).
				Stdout(ctx)
			require.NoError(t, err, out)
			outDecoded, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err, out)
			require.Equal(t, "2", string(outDecoded))
		}
	})

	t.Run("dagger call custom cache key", func(ctx context.Context, t *testctx.T) {
		t.Run("env", func(ctx context.Context, t *testctx.T) {
			c1 := connect(ctx, t)
			c2 := connect(ctx, t)

			cacheKey := rand.Text()
			plaintext := rand.Text()
			{
				out, err := goGitBase(t, c1).
					WithMountedDirectory("/src", core.NewQuery(c1).Host().Directory(modDir)).
					WithWorkdir("/src").
					WithEnvVariable("FOO", plaintext).
					With(daggerCallAt(".", "fn-2", "--secret", "env://FOO?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
			{
				out, err := goGitBase(t, c2).
					WithMountedDirectory("/src", core.NewQuery(c2).Host().Directory(modDir)).
					WithWorkdir("/src").
					WithEnvVariable("FOO", rand.Text()).
					With(daggerCallAt(".", "fn-2", "--secret", "env://FOO?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err, out)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
		})

		// run some more to ensure that other providers parse correctly

		t.Run("file", func(ctx context.Context, t *testctx.T) {
			c1 := connect(ctx, t)
			c2 := connect(ctx, t)

			cacheKey := rand.Text()
			plaintext := rand.Text()
			{
				out, err := goGitBase(t, c1).
					WithMountedDirectory("/src", core.NewQuery(c1).Host().Directory(modDir)).
					WithWorkdir("/src").
					WithNewFile("/foo.txt", plaintext).
					With(daggerCallAt(".", "fn-2", "--secret", "file:///foo.txt?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err, out)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
			{
				out, err := goGitBase(t, c2).
					WithMountedDirectory("/src", core.NewQuery(c2).Host().Directory(modDir)).
					WithWorkdir("/src").
					WithNewFile("/bar.txt", rand.Text()).
					With(daggerCallAt(".", "fn-2", "--secret", "file:///bar.txt?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err, out)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
		})

		t.Run("cmd", func(ctx context.Context, t *testctx.T) {
			c1 := connect(ctx, t)
			c2 := connect(ctx, t)

			cacheKey := rand.Text()
			plaintext := rand.Text()
			{
				secretCommand := "echo -n " + plaintext
				out, err := goGitBase(t, c1).
					WithMountedDirectory("/src", core.NewQuery(c1).Host().Directory(modDir)).
					WithWorkdir("/src").
					With(daggerCallAt(".", "fn-2", "--secret", "cmd://"+secretCommand+"?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err, out)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
			{
				secretCommand := "echo -n " + rand.Text()
				out, err := goGitBase(t, c2).
					WithMountedDirectory("/src", core.NewQuery(c2).Host().Directory(modDir)).
					WithWorkdir("/src").
					With(daggerCallAt(".", "fn-2", "--secret", "cmd://"+secretCommand+"?cacheKey="+cacheKey, "stdout")).
					Stdout(ctx)
				require.NoError(t, err, out)
				outDecoded, err := base64.StdEncoding.DecodeString(out)
				require.NoError(t, err, out)
				require.Equal(t, plaintext, string(outDecoded))
			}
		})
	})

	t.Run("dagger call custom cache key, different keys", func(ctx context.Context, t *testctx.T) {
		c1 := connect(ctx, t)
		c2 := connect(ctx, t)

		{
			out, err := goGitBase(t, c1).
				WithMountedDirectory("/src", core.NewQuery(c1).Host().Directory(modDir)).
				WithWorkdir("/src").
				WithEnvVariable("FOO", "1").
				With(daggerCallAt(".", "fn-2", "--secret", "env://FOO?cacheKey="+rand.Text(), "stdout")).
				Stdout(ctx)
			require.NoError(t, err, out)
			outDecoded, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err, out)
			require.Equal(t, "1", string(outDecoded))
		}
		{
			out, err := goGitBase(t, c2).
				WithMountedDirectory("/src", core.NewQuery(c2).Host().Directory(modDir)).
				WithWorkdir("/src").
				WithEnvVariable("FOO", "2").
				With(daggerCallAt(".", "fn-2", "--secret", "env://FOO?cacheKey="+rand.Text(), "stdout")).
				Stdout(ctx)
			require.NoError(t, err, out)
			outDecoded, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err, out)
			require.Equal(t, "2", string(outDecoded))
		}
	})
}

func (ModuleSuite) TestPrivateGitRepoArgCaching(ctx context.Context, t *testctx.T) {
	// Call a function with a directory arg sourced from a private git repo that uses
	// an auth token. Do this from two different clients with different tokens for the
	// same repo. Ensure that even though the git repo is cached between the two, we
	// don't hit errors about missing auth tokens.

	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-private-git-arg")

	tc := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")

	gitConfigDir1 := t.TempDir()
	gitConfigFile1 := filepath.Join(gitConfigDir1, "config")
	err := os.WriteFile(
		gitConfigFile1,
		[]byte(makeGitCredentials("https://"+tc.expectedHost, tc.httpAuthUsername, decodedGitToken(tc.encodedToken))),
		0644,
	)
	require.NoError(t, err)
	c1 := connect(ctx, t, dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", gitConfigFile1))

	err = core.NewQuery(c1).ModuleSource(modDir).AsModule().Serve(ctx)
	require.NoError(t, err)

	gitRepoID1, err := core.NewQuery(c1).Address(tc.gitTestRepoRef).Directory().ID(ctx)
	require.NoError(t, err)

	rand1 := rand.Text()
	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn []string
		}
	}](c1, t, `{test{fn(dir: "`+string(gitRepoID1)+`", rand: "`+rand1+`")}}`, nil)
	require.NoError(t, err)

	gitConfigDir2 := t.TempDir()
	gitConfigFile2 := filepath.Join(gitConfigDir2, "config")
	err = os.WriteFile(
		gitConfigFile2,
		[]byte(makeGitCredentials("https://"+tc.expectedHost, tc.httpAuthUsername2, decodedGitToken(tc.encodedToken2))),
		0644,
	)
	require.NoError(t, err)
	c2 := connect(ctx, t, dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", gitConfigFile2))

	err = core.NewQuery(c2).ModuleSource(modDir).AsModule().Serve(ctx)
	require.NoError(t, err)

	gitRepoID2, err := core.NewQuery(c2).Address(tc.gitTestRepoRef).Directory().ID(ctx)
	require.NoError(t, err)

	rand2 := rand.Text()
	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn []string
		}
	}](c2, t, `{test{fn(dir: "`+string(gitRepoID2)+`", rand: "`+rand2+`")}}`, nil)
	require.NoError(t, err)

	require.Equal(t, res1.Test.Fn, res2.Test.Fn)
}

func (InterfaceSuite) TestCrossSessionInterfaceCaching(ctx context.Context, t *testctx.T) {
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", "cross-session-interface")

	callCmd1 := hostDaggerCommandRaw(ctx, t, modDir, "call", "-m", ".", "drive-rolls-royce")
	callOutput1, err := callCmd1.CombinedOutput()
	require.NoError(t, err, string(callOutput1))

	callCmd2 := hostDaggerCommandRaw(ctx, t, modDir, "call", "-m", ".", "drive-rolls-royce")
	callOutput2, err := callCmd2.CombinedOutput()
	require.NoError(t, err, string(callOutput2))
}

func (DirectorySuite) TestContentHashedDirectoryFile(ctx context.Context, t *testctx.T) {
	// create two dirs with identical contents, but at different subpaths

	rando := rand.Text()

	rootA := t.TempDir()
	fileA := filepath.Join(rootA, "subdirA", rando)
	require.NoError(t, os.MkdirAll(filepath.Dir(fileA), 0755))
	require.NoError(t, os.WriteFile(fileA, []byte(rando), 0644))

	rootB := t.TempDir()
	fileB := filepath.Join(rootB, "subdirB", rando)
	require.NoError(t, os.MkdirAll(filepath.Dir(fileB), 0755))
	require.NoError(t, os.WriteFile(fileB, []byte(rando), 0644))

	c1 := connect(ctx, t)
	c2 := connect(ctx, t)

	// populate engine with cache entry from dir A
	_, err := core.NewQuery(c1).Host().Directory(rootA).Directory("subdirA").Entries(ctx)
	require.NoError(t, err)

	// Try to load the subdir from B and read the file, it should succeed.
	// The error case the engine needs to avoid is:
	// 1. cache hit between rootB/subdirB + rootA/subdirA, using rootA/subdirA because it came first
	// 2. try to read "subdirB/rando" from rootA, which doesn't exist
	contents, err := core.NewQuery(c2).Host().Directory(rootB).Directory("subdirB").File(rando).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, rando, contents)
}

func (DockerfileSuite) TestCrossSessionDockerbuildSockets(ctx context.Context, t *testctx.T) {
	tmp := t.TempDir()
	sock := filepath.Join(tmp, "test.sock")

	l, err := net.Listen("unix", sock)
	require.NoError(t, err)

	defer l.Close()

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Logf("accept: %s", err)
					panic(err)
				}
				return
			}

			n, err := io.Copy(c, c)
			if err != nil {
				t.Logf("copy: %s", err)
				panic(err)
			}

			t.Logf("copied %d bytes", n)

			err = c.Close()
			if err != nil {
				t.Logf("close: %s", err)
				panic(err)
			}
		}
	}()

	modTmpdir := filepath.Join(tmp, "mod")
	copyTestdataFixture(ctx, t, modTmpdir, "modules", "go", "cross-session-dockerbuild-socket")

	c1 := connect(ctx, t)
	err = core.NewQuery(c1).ModuleSource(modTmpdir).AsModule().Serve(ctx)
	require.NoError(t, err)
	sockID1, err := core.NewQuery(c1).Host().UnixSocket(sock).ID(ctx)
	require.NoError(t, err)
	res1, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c1, t, `{test{fn(sock: "`+string(sockID1)+`", msg: "blah")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "blah", res1.Test.Fn)

	c2 := connect(ctx, t)
	err = core.NewQuery(c2).ModuleSource(modTmpdir).AsModule().Serve(ctx)
	require.NoError(t, err)
	sockID2, err := core.NewQuery(c2).Host().UnixSocket(sock).ID(ctx)
	require.NoError(t, err)
	res2, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c2, t, `{test{fn(sock: "`+string(sockID2)+`", msg: "blah")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "blah", res2.Test.Fn)

	require.NoError(t, c1.Close())

	res2b, err := testutil.QueryWithClient[struct {
		Test struct {
			Fn string
		}
	}](c2, t, `{test{fn(sock: "`+string(sockID2)+`", msg: "omg")}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "omg", res2b.Test.Fn)
}

func (ModuleSuite) TestCrossSessionGitSockets(ctx context.Context, t *testctx.T) {
	tc := getVCSTestCase(t, "git@ssh.bitbucket.org:dagger-modules/private-modules-test.git")
	skipBitbucketWorkspaceDeactivated(t, tc.gitTestRepoRef)
	url := tc.gitTestRepoRef
	ref := tc.gitTestRepoCommit

	agentSockPath1, cleanup1 := setupPrivateRepoSSHAgent(t)
	c1 := connect(ctx, t, dagger.WithEnvironmentVariable("SSH_AUTH_SOCK", agentSockPath1))
	ref1ID, err := core.NewQuery(c1).Git(url).Ref(ref).ID(ctx)
	require.NoError(t, err)
	var id1 call.ID
	err = id1.Decode(string(ref1ID))
	require.NoError(t, err)

	agentSockPath2, _ := setupPrivateRepoSSHAgent(t)
	c2 := connect(ctx, t, dagger.WithEnvironmentVariable("SSH_AUTH_SOCK", agentSockPath2))
	ref2ID, err := core.NewQuery(c2).Git(url).Ref(ref).ID(ctx)
	require.NoError(t, err)
	var id2 call.ID
	err = id2.Decode(string(ref2ID))
	require.NoError(t, err)

	cleanup1()
	require.NoError(t, c1.Close())

	gitRef, err := core.Load[*core.GitRef](ctx, core.NewQuery(c2), ref2ID)
	require.NoError(t, err)
	_, err = gitRef.Tree().Sync(ctx)
	require.NoError(t, err)
}
