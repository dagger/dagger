package core

// These tests cover how a check's result is cached: like any other function,
// as its @cache policy says, across sessions and engines. A failure is never
// cached, like a failed call: a failing check runs again on the next request,
// in the same session or the next. Each check's body
// records its runs, so the tests count how often it really ran.
//
// See also:
// - checks_test.go: running and listing checks.
// - engine_persistence_test.go: a cached check across an engine restart.
//
// From a Git workspace, a check run's planning is reused across sessions too
// (TestCheckPlanningFromGitAcrossSessions).

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkCachingModule is the fixture module at dir, made unique to this test,
// so neither its checks' results nor its record of runs are shared with
// another test.
func checkCachingModule(env *core.Container, dir string) *core.Container {
	return env.
		WithWorkdir(dir).
		WithNewFile("nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n")
}

// checkCachingRun runs the dagger CLI in a new session, so only the cache
// connects one run to the next.
func checkCachingRun(ctx context.Context, t *testctx.T, mod *core.Container, expect core.ReturnType, args ...string) string {
	t.Helper()
	out, err := mod.
		WithEnvVariable("CACHE_BUST", rand.Text()).
		WithExec(append([]string{"dagger", "--progress=report"}, args...), core.ContainerWithExecOpts{
			Expect:                   expect,
			DaggerInDaggerNewSession: true,
		}).
		CombinedOutput(ctx)
	require.NoError(t, err)
	return out
}

// checkCachingRuns returns how often the body of check name has run.
func checkCachingRuns(ctx context.Context, t *testctx.T, mod *core.Container, args ...string) string {
	t.Helper()
	out, err := mod.
		WithEnvVariable("CACHE_BUST", rand.Text()).
		WithExec(append([]string{"dagger", "call", "runs"}, args...), core.ContainerWithExecOpts{
			DaggerInDaggerNewSession: true,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	return strings.TrimSpace(out)
}

func (ChecksSuite) TestChecksCachedAcrossSessions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	env, err := checksTestEnv(t, c)
	require.NoError(t, err)

	t.Run("a passing check is reused in a new session", func(ctx context.Context, t *testctx.T) {
		mod := checkCachingModule(env, "check-caching")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "pass")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "pass")
		require.Equal(t, "1", checkCachingRuns(ctx, t, mod, "--name", "pass"))
	})

	// The check reads a file at the repository root, outside the module, so
	// changing it changes only the check's input.
	t.Run("a check runs again when its input changes", func(ctx context.Context, t *testctx.T) {
		mod := checkCachingModule(env, "check-caching").
			WithNewFile("/work/input/value.txt", "a")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "input")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "input")
		require.Equal(t, "1", checkCachingRuns(ctx, t, mod, "--name", "input"),
			"the same input must reuse the check's result")

		changed := mod.WithNewFile("/work/input/value.txt", "b")
		checkCachingRun(ctx, t, changed, core.ReturnTypeSuccess, "check", "input")
		require.Equal(t, "2", checkCachingRuns(ctx, t, changed, "--name", "input"),
			"a changed input must run the check again")
	})

	t.Run("a failing check runs again in the next session", func(ctx context.Context, t *testctx.T) {
		mod := checkCachingModule(env, "check-caching")
		checkCachingRun(ctx, t, mod, core.ReturnTypeFailure, "check", "fail")
		checkCachingRun(ctx, t, mod, core.ReturnTypeFailure, "check", "fail")
		require.Equal(t, "2", checkCachingRuns(ctx, t, mod, "--name", "fail"))
	})

	// Asking for the same check twice in one session runs it once, unless it
	// is never cached or it failed.
	t.Run("within a session", func(ctx context.Context, t *testctx.T) {
		for _, tc := range []struct {
			check string
			want  string
		}{
			{"fail", "2"},
			{"per-session", "1"},
			{"never", "2"},
		} {
			t.Run(tc.check, func(ctx context.Context, t *testctx.T) {
				mod := checkCachingModule(env, "check-caching")
				checkCachingRun(ctx, t, mod, core.ReturnTypeAny, "-c", tc.check+" | pass; "+tc.check+" | pass")
				require.Equal(t, tc.want, checkCachingRuns(ctx, t, mod, "--name", tc.check))
			})
		}
	})

	t.Run("a per-session check runs once in each session", func(ctx context.Context, t *testctx.T) {
		mod := checkCachingModule(env, "check-caching")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "per-session")
		checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "per-session")
		require.Equal(t, "2", checkCachingRuns(ctx, t, mod, "--name", "per-session"))
	})

	// A check from a module written before v1.0 may return a container,
	// which the check then runs. When the container fails, the next session
	// runs the check's body again, not only the container.
	t.Run("a failing returned container reruns the check's body", func(ctx context.Context, t *testctx.T) {
		mod := checkCachingModule(env, "check-caching-legacy")
		checkCachingRun(ctx, t, mod, core.ReturnTypeFailure, "check", "failing-container")
		checkCachingRun(ctx, t, mod, core.ReturnTypeFailure, "check", "failing-container")
		require.Equal(t, "2", checkCachingRuns(ctx, t, mod))
	})
}

// checkCachingRemote serves the check-caching module, made unique to this
// test, as the main module of a Git workspace, and returns its address.
func checkCachingRemote(ctx context.Context, t *testctx.T, c *dagger.Client) string {
	t.Helper()
	return workspaceSelectionRemoteRef(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.check-caching]\nsource = \".dagger/modules/check-caching\"\nmain = true\n").
		WithDirectory(".dagger/modules/check-caching", core.NewQuery(c).Host().Directory(testDataPath(t, "checks", "check-caching"))).
		WithNewFile(".dagger/modules/check-caching/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n"))
}

// planningCollectionModule is the main module of a Git workspace whose
// collection gets a new key each time its producer runs, cached as policy
// says, or by default when it's empty. Each item's check records its key, so
// a test can tell which items a run checked. Its runs log to a cache volume
// named by a nonce of its own.
func planningCollectionModule(t testing.TB, c *dagger.Client, policy string) *core.Directory {
	fixture := "go/planning-collection"
	if policy != "" {
		fixture += "-" + policy
	}
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\n").
		WithDirectory("probe", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", fixture))).
		WithNewFile("probe/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n")
}

// planningImageCollectionModule is the main module of a Git workspace whose
// constructor takes an image from a module setting set to a tag, and whose
// collection is cached by default.
func planningImageCollectionModule(t testing.TB, c *dagger.Client) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\nsettings.base = \"alpine:latest\"\n").
		WithDirectory("probe", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go/planning-image-collection")))
}

// planningDirectoryCollectionModule is the main module of a Git workspace
// whose constructor takes a directory from a module setting set to a remote
// Git branch, and whose collection is cached by default.
func planningDirectoryCollectionModule(t testing.TB, c *dagger.Client, branch string) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\nsettings.src = \""+branch+"\"\n").
		WithDirectory("probe", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go/planning-directory-collection")))
}

// planningListingOutcomes lists the checks of the Git workspace at remoteRef
// in two sessions of one engine, and returns the cache outcome of each
// listing of their items, as the engine reports it to Cloud.
func planningListingOutcomes(ctx context.Context, t *testctx.T, c *dagger.Client, remoteRef string) []string {
	t.Helper()
	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngineWithoutCloud(c, devEngineContainer(c))).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = engine.Stop(ctx) })
	for range 2 {
		_, err := telemetrySplitClient(ctx, t, c, daggerCliFile(t, c), engine, cloud).
			WithNewFile("/query.graphql", `{currentWorkspace{artifacts{items{uri}}}}`).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"/bin/dagger", "query", "--doc", "/query.graphql", "-W", remoteRef}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
	}
	type span struct {
		Name  string            `json:"name"`
		Attrs map[string]string `json:"attrs"`
	}
	var outcomes []string
	for _, s := range readTelemetrySplitLines[span](ctx, t, cloud, "v1/traces.json.spans") {
		if s.Name == "Artifacts.items" {
			outcomes = append(outcomes, s.Attrs["dagger.io/cache.outcome"])
		}
	}
	t.Logf("listing outcomes: %v", outcomes)
	return outcomes
}

// From a Git workspace, a check run's planning is reused across sessions:
// the workspace's artifacts, the listed items and each check's run. These
// tests cover what must still run again in the next session.
func (ChecksSuite) TestCheckPlanningFromGitAcrossSessions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty")

	runs := func(ctx context.Context, t *testctx.T, remoteRef, name string) string {
		return workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "runs", "--name", name)
	}

	t.Run("a failing check runs again in the next session", func(ctx context.Context, t *testctx.T) {
		remoteRef := checkCachingRemote(ctx, t, c)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeFailure, "check", "-W", remoteRef, "fail")
		checkCachingRun(ctx, t, ctr, core.ReturnTypeFailure, "check", "-W", remoteRef, "fail")
		require.Equal(t, "2", runs(ctx, t, remoteRef, "fail"))
	})

	t.Run("a failing check runs again in a session open beside the one that ran it", func(ctx context.Context, t *testctx.T) {
		remoteRef := checkCachingRemote(ctx, t, c)
		// This client joins the test's own session, which stays open.
		_, err := ctr.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "--progress=report", "check", "-W", remoteRef, "fail"}, core.ContainerWithExecOpts{
				Expect: core.ReturnTypeFailure,
			}).
			CombinedOutput(ctx)
		require.NoError(t, err)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeFailure, "check", "-W", remoteRef, "fail")
		require.Equal(t, "2", runs(ctx, t, remoteRef, "fail"))
	})

	t.Run("a passing check is reused in the next session", func(ctx context.Context, t *testctx.T) {
		remoteRef := checkCachingRemote(ctx, t, c)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef, "pass")
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef, "pass")
		require.Equal(t, "1", runs(ctx, t, remoteRef, "pass"))
	})

	t.Run("a per-session check runs once in each session", func(ctx context.Context, t *testctx.T) {
		remoteRef := checkCachingRemote(ctx, t, c)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef, "per-session")
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef, "per-session")
		require.Equal(t, "2", runs(ctx, t, remoteRef, "per-session"))
	})

	// Listing a collection's items calls its producer. A producer cached
	// across sessions gives the same items, so the next session's listing is
	// a cache hit. The engine reports each call's cache outcome to Cloud.
	t.Run("items of a collection cached by default are listed once across sessions", func(ctx context.Context, t *testctx.T) {
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningCollectionModule(t, c, ""))
		require.Contains(t, planningListingOutcomes(ctx, t, c, remoteRef), "hit", "the second session must reuse the listing")
	})

	// A module setting set to an image tag resolves while listing. The
	// workspace lock can pin the tag, so the listing is reused; an unpinned
	// tag may move, so the next session lists the items again.
	t.Run("a listing over an image tag", func(ctx context.Context, t *testctx.T) {
		imageRef, err := core.NewQuery(c).Container().From("alpine:latest").ImageRef(ctx)
		require.NoError(t, err)
		_, pin, found := strings.Cut(imageRef, "@")
		require.True(t, found, "expected an image ref with a digest: %q", imageRef)

		t.Run("pinned by the lock is reused in the next session", func(ctx context.Context, t *testctx.T) {
			remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningImageCollectionModule(t, c).
				WithNewFile(workspace.LockFileName, mustMarshalOCISHALock(t, pin)))
			require.Contains(t, planningListingOutcomes(ctx, t, c, remoteRef), "hit", "a pinned tag must not keep the listing from being reused")
		})
		t.Run("without a pin is listed again", func(ctx context.Context, t *testctx.T) {
			remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningImageCollectionModule(t, c))
			outcomes := planningListingOutcomes(ctx, t, c, remoteRef)
			require.NotEmpty(t, outcomes)
			require.NotContains(t, outcomes, "hit", "an unpinned tag may move, so the listing must not be reused")
		})
	})

	// A module setting set to a remote Git branch resolves while listing. The
	// branch may move, so the next session lists the items again.
	t.Run("a listing over a remote branch is listed again", func(ctx context.Context, t *testctx.T) {
		branchRepo := workspaceSelectionRemoteRef(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README", "branch"))
		branch := strings.TrimSuffix(branchRepo, "@main") + "#main"
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningDirectoryCollectionModule(t, c, branch))
		outcomes := planningListingOutcomes(ctx, t, c, remoteRef)
		require.NotEmpty(t, outcomes)
		require.NotContains(t, outcomes, "hit", "a branch may move, so the listing must not be reused")
	})

	// A collection's items come from its producer. When the producer isn't
	// cached across sessions, the next session lists the items it returns
	// then, not the ones listed before.
	for _, policy := range []string{"session", "never"} {
		t.Run("items of a collection cached per "+policy+" are listed again", func(ctx context.Context, t *testctx.T) {
			remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningCollectionModule(t, c, policy))
			first := workspaceIdentityExec(ctx, t, ctr, true, "check", "-W", remoteRef, "-l", "--all", "-f=cli")
			second := workspaceIdentityExec(ctx, t, ctr, true, "check", "-W", remoteRef, "-l", "--all", "-f=cli")
			require.Contains(t, first, "dag://#ProbeBatch.verify&probe-batch=")
			require.NotEqual(t, first, second, "the second session must list the producer's new item")
		})
	}

	// Checking an item evaluates its collection again, so only a producer
	// cached for the session can be checked: one never cached returns other
	// keys.
	t.Run("items of a collection cached per session are checked again", func(ctx context.Context, t *testctx.T) {
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningCollectionModule(t, c, "session"))
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef)
		out, err := ctr.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "call", "-W", remoteRef, "checked"}, core.ContainerWithExecOpts{
				DaggerInDaggerNewSession: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Len(t, strings.Fields(out), 2, "each session must check the item its producer returned then")
	})

	// A listing of a producer cached per session belongs to its session,
	// even while that session is still open: another session checks the
	// items its own producer returns.
	t.Run("items of a collection cached per session are not planned from an open session's listing", func(ctx context.Context, t *testctx.T) {
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, planningCollectionModule(t, c, "session"))
		// This client joins the test's own session, which stays open.
		workspaceIdentityExec(ctx, t, ctr, false, "check", "-W", remoteRef)
		checkCachingRun(ctx, t, ctr, core.ReturnTypeSuccess, "check", "-W", remoteRef)
	})
}

// observedQueryScript reads the file read of the observed directory whose ID is
// in DATA, as a Dagger client in an exec does. The nonce is in the recipe of its
// exec, so that the engine runs the exec, and observes it, for this nonce.
func observedQueryScript(nonce string) string {
	return `set -e
auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
query='{ container { from(address: \"` + alpineImage + `\") { withEnvVariable(name: \"NONCE\", value: \"` + nonce + `\") { withMountedObservedDirectory(path: \"/src\", source: \"'"$DATA"'\") { withExec(args: [\"cat\", \"/src/read\"]) { stdout } } } } } }'
wget -qO /out --header "Authorization: Basic $auth" --header 'Content-Type: application/json' \
	--post-data "{\"query\": \"$query\"}" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
grep -q '"stdout"' /out || { cat /out; exit 1; }
`
}

// observedCompareScript compares, in a nested Dagger session, the observed
// directories whose IDs are $DATA and $NONE.
const observedCompareScript = `set -e
auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
query='{ __recipeDifferences(a: [\"'"$DATA"'\"], b: [\"'"$NONE"'\"]) }'
wget -qO /out --header "Authorization: Basic $auth" --header 'Content-Type: application/json' \
	--post-data "{\"query\": \"$query\"}" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
if grep -q '"error' /out || ! grep -q '__recipeDifferences' /out; then cat /out; exit 1; fi
`

// observedChecksWorkspace is a workspace of a module whose checks use the
// observed directory input in different ways, each recording that its body ran.
// One reads it only through a function of the module reader, two pass only its
// ID on: to that module, and to a Dagger client in an exec, and one only has it
// compared. One asks the module wrap, whose function was already answered by
// the reader's.
//
// The modules serving and asking each have one check, of a directory only a
// Dagger client in a service reads: the first runs the service, and the second
// takes what a function that asked it answered earlier. Each is checked in a
// session of its own, as a service running beside a check says nothing of it.
//
// The nonce keeps this test's runs, and its record of them, apart from any
// other's. It is in the recipe of each exec that mounts an observed directory,
// so that a workspace of a new nonce makes the engine run them, and observe them,
// again.
func observedChecksWorkspace(t testing.TB, c *dagger.Client, nonce string) *core.Container {
	t.Helper()
	toml := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n"
	}
	exec := `container.from("` + alpineImage + `").withEnvVariable("NONCE", "` + nonce + `").withMountedObservedDirectory("/src", `
	runs := `container.from("` + alpineImage + `").withMountedCache("/runs", cacheVolume("observed-` + nonce + `"))`
	return gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		WithNewFile("dagger.toml", "[modules.observed]\nsource = \"./observed\"\n[modules.serving]\nsource = \"./serving\"\n[modules.asking]\nsource = \"./asking\"\n").
		WithNewFile("reader/dagger-module.toml", toml("reader")).
		WithNewFile("reader/main.dang", "# "+nonce+"\n"+`type Reader {
  """Returns a directory it chooses by what it reads of src."""
  pub choose(src: ObservedDirectory!): Directory! {
    let read = `+exec+`src).withExec(["cat", "/src/read"]).stdout
    if (read == "one") { directory } else { directory.withNewFile("other", "") }
  }

  """Reads the observed directory it is given the ID of."""
  pub readById(id: String!): String! {
    let src = node(id: id :: ID!).{{ ... on ObservedDirectory! }}
    `+exec+`src).withExec(["cat", "/src/read"]).stdout
  }

  """Asks a service, whose Dagger client reads src, for what it read."""
  pub askService(src: ObservedDirectory!, query: File!): String! {
    # nc -lk keeps listening between connections: the engine's port health check connects once before the client does, and a nc that serves one connection is gone by then.
    let reading = container.from("`+alpineImage+`").
      withFile("/query.sh", query).
      withEnvVariable("DATA", toString(src.id)).
      withNewFile("/resp.sh", "printf 'HTTP/1.0 200 OK\\r\\nContent-Length: %s\\r\\n\\r\\n' $(wc -c </out); cat /out").
      withExposedPort(8080).
      asService(args: ["sh", "-c", "sh /query.sh && exec nc -lk -p 8080 -e sh /resp.sh"])
    container.from("`+alpineImage+`").
      withServiceBinding("reading", reading).
      withExec(["wget", "-qO-", "http://reading:8080/"]).
      stdout
  }

  pub holding(src: ObservedDirectory!): Holding! { Holding(reading: Reading(src: src)) }

  pub readings(src: ObservedDirectory!): [Reading!]! { [Reading(src: src)] }
}

type Holding {
  pub reading: Reading!
}

type Reading {
  let src: ObservedDirectory!

  pub read: String! {
    `+exec+`src).withExec(["cat", "/src/read"]).stdout
  }
}`).
		WithNewFile("wrap/dagger-module.toml", toml("wrap")+"[[dependencies]]\nname = \"reader\"\nsource = \"../reader\"\n").
		WithNewFile("wrap/main.dang", "# "+nonce+"\n"+`type Wrap {
  pub wrapById(id: String!): String! { "wrapped " + reader.readById(id) }
}`).
		WithNewFile("observed/dagger-module.toml", toml("observed")+"[[dependencies]]\nname = \"reader\"\nsource = \"../reader\"\n[[dependencies]]\nname = \"wrap\"\nsource = \"../wrap\"\n").
		WithNewFile("observed/query.sh", observedQueryScript(nonce)).
		WithNewFile("observed/compare.sh", observedCompareScript).
		WithNewFile("observed/main.dang", "# "+nonce+"\n"+`type Observed {
  let data: ObservedDirectory!
  let query: File!
  let compare: File!

  new(ws: Workspace!) {
    self.data = ws.directory("input").observed
    self.query = ws.file("observed/query.sh")
    self.compare = ws.file("observed/compare.sh")
    self
  }

  """Has the data compared with an empty directory, which says what it holds."""
  pub compared: Void @check {
    record("compared")
    container.from("`+alpineImage+`").
      withFile("/compare.sh", compare).
      withEnvVariable("DATA", toString(data.id)).
      withEnvVariable("NONE", toString(directory.observed.id)).
      withExec(["sh", "/compare.sh"]).
      sync
    null
  }

  """Gives another module's function only the data's ID."""
  pub byId: Void @check {
    record("byid")
    reader.readById(toString(data.id))
    null
  }

  """Has the reader's answer for the data's ID cached, then the wrapper's."""
  pub warm: String! {
    reader.readById(toString(data.id))
    wrap.wrapById(toString(data.id))
  }

  """Gives only the data's ID to a function that was already answered."""
  pub wrapped: Void @check {
    record("wrapped")
    wrap.wrapById(toString(data.id))
    null
  }

  """A Dagger client in its exec is given the data's ID."""
  pub nested: Void @check {
    record("nested")
    container.from("`+alpineImage+`").
      withFile("/query.sh", query).
      withEnvVariable("DATA", toString(data.id)).
      withExec(["sh", "/query.sh"]).
      sync
    null
  }

  """Its exec reaches it only as a string."""
  pub scalar: Void @check {
    record("scalar")
    run("cat /src/read").stdout
    null
  }

  """Reads the data only through another module's function."""
  pub inner(other: Directory! @defaultPath(path: "/other")): Void @check {
    record("inner")
    reader.choose(data).entries
    other.file("value").contents
    null
  }

  """Passes though an exec of it failed."""
  pub rescued: Void @check {
    record("rescued")
    let failure: String = { run("cat /src/read; exit 1").sync; "" } rescue { err: Error! => err.message }
    null
  }

  """Reads the data through a field of what another module returned."""
  pub fielded: Void @check {
    record("fielded")
    reader.holding(data).reading.read
    null
  }

  """Reads the data through each item of a list another module returned."""
  pub listed: Void @check {
    record("listed")
    reader.readings(data).{{ read }}
    null
  }

  """Loads an item of such a list by its ID, and reads the data through it."""
  pub itemized: Void @check {
    record("itemized")
    let item = reader.readings(data).{{ id }}[0]!
    node(id: item.id).{{ ... on ReaderReading! }}.read
    null
  }

  """Lists the checks that ran, one line each time."""
  pub runs(at: String!): String! {
    `+runs+`.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  let run(script: String!): Container! {
    `+exec+`data).withExec(["sh", "-c", script])
  }

  let record(name: String!): Void {
    `+runs+`.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo " + name + " >> /runs/log"]).sync
    null
  }
}
`).
		WithNewFile("serving/dagger-module.toml", toml("serving")).
		WithNewFile("serving/main.dang", "# "+nonce+"\n"+`type Serving {
  let served: ObservedDirectory!
  let query: File!

  new(ws: Workspace!) {
    self.served = ws.directory("served").observed
    self.query = ws.file("observed/query.sh")
    self
  }

  """Lists the checks that ran, one line each time."""
  pub runs(at: String!): String! {
    `+runs+`.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  """Reads the directory only through a service."""
  pub service: Void @check {
    `+runs+`.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo served >> /runs/log"]).sync
    let reading = container.from("`+alpineImage+`").
      withFile("/query.sh", query).
      withEnvVariable("DATA", toString(served.id)).
      withExposedPort(8080).
      asService(args: ["sh", "-c", "sh /query.sh && while true; do nc -l -p 8080 </dev/null; done"])
    container.from("`+alpineImage+`").
      withServiceBinding("reading", reading).
      withEnvVariable("AT", currentTimestamp).
      withExec(["true"]).
      sync
    null
  }
}`).
		WithNewFile("asking/dagger-module.toml", toml("asking")+"[[dependencies]]\nname = \"reader\"\nsource = \"../reader\"\n").
		WithNewFile("asking/main.dang", "# "+nonce+"\n"+`type Asking {
  let served: ObservedDirectory!
  let query: File!

  new(ws: Workspace!) {
    self.served = ws.directory("served").observed
    self.query = ws.file("observed/query.sh")
    self
  }

  """Lists the checks that ran, one line each time."""
  pub runs(at: String!): String! {
    `+runs+`.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  """Has the reader's answer cached, in a session of its own."""
  pub warm: String! { reader.askService(served, query) }

  """Takes that answer, which needs no service."""
  pub cached: Void @check {
    `+runs+`.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo cached >> /runs/log"]).sync
    reader.askService(served, query)
    null
  }
}`)
}

// A check over an observed directory passes without running while what its work
// read of the directory holds.
//
// Each run reuses what the runs before it recorded, so the test needs a record
// of every exec of the first four. Where the engine reports one as observed
// incompletely, the test starts again from a workspace of a new nonce (see
// observationSink.settle). The runs are in nested CLIs, whose telemetry the
// script sends to the sink.
func (ChecksSuite) TestChecksReusedWhileWhatTheyReadHolds(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sink := newObservationSink(ctx, t, c)
	// inputs are the files of the runs: read, unread, other and served.
	inputs := [][4]string{
		{"one", "one", "a", "one"},
		{"one", "one", "b", "one"},
		{"one", "two", "b", "one"},
		{"two", "two", "b", "one"},
		{"two", "two", "b", "two"},
	}
	got := make([][]string, len(inputs))
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		base := observedChecksWorkspace(t, c, a.nonce).With(sink.bound)
		// ran runs every check in a new session and returns those whose bodies ran,
		// once for each time. Each module keeps its own list of those that did.
		seen := map[string]int{}
		ran := func(read, unread, other, served string) []string {
			out, err := base.
				WithNewFile("input/read", read).
				WithNewFile("input/unread", unread).
				WithNewFile("other/value", other).
				WithNewFile("served/read", served).
				WithEnvVariable("XDG_STATE_HOME", "/tmp").
				WithMountedTemp("/tmp").
				WithEnvVariable("CACHE_BUST", rand.Text()).
				// A check that fails doesn't stop the count.
				WithExec([]string{"sh", "-c", sink.exports() + `dagger call observed warm >&2 && dagger call asking warm >&2 || exit 1
for others in "serving asking" "observed asking" "observed serving"; do
	set -- $others
	dagger --progress=report check --skip="dag://?module=$1" --skip="dag://?module=$2" >&2
done
for module in observed serving asking; do dagger call $module runs --at=` + rand.Text() + `; echo; done`}, core.ContainerWithExecOpts{
					DisableDaggerInDagger: true,
				}).
				Stdout(ctx)
			require.NoError(t, err)
			listed := map[string]int{}
			for _, name := range strings.Fields(out) {
				listed[name]++
			}
			var names []string
			for name, n := range listed {
				for range n - seen[name] {
					names = append(names, name)
				}
			}
			seen = listed
			slices.Sort(names)
			return names
		}
		for i, input := range inputs {
			got[i] = ran(input[0], input[1], input[2], input[3])
			// The last run's records are no one's premise.
			if i < len(inputs)-1 && !a.complete() {
				return false
			}
		}
		return true
	})

	assert.Equal(t, []string{"byid", "cached", "compared", "fielded", "inner", "itemized", "listed", "nested", "rescued", "scalar", "served", "wrapped"}, got[0])
	// Only inner takes other. The function it calls takes the same data, so it
	// doesn't run again, and inner keeps what it had read.
	assert.Equal(t, []string{"inner"}, got[1])
	// A failed exec may have read anything, and so may a comparison.
	assert.Equal(t, []string{"compared", "rescued"}, got[2], "an unread file changed")
	assert.Equal(t, []string{"byid", "compared", "fielded", "inner", "itemized", "listed", "nested", "rescued", "scalar", "wrapped"}, got[3], "the file read changed")
	assert.Equal(t, []string{"cached", "served"}, got[4], "the file a service read changed")
}
