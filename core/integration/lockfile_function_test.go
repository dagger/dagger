package core

// These tests cover locked functions: module functions with the cache policy
// LOCK, whose returned string the workspace's lock holds for their arguments.
//
// Every module here says in what its locked function returns which run returned
// it, so an equal value is one that was not computed again.
//
// See also:
// - lockfile_test.go: the lock's other lookups.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const lockedWorkspaceConfig = `[modules.pkgs]
source = "./pkgs"
main = true
`

// lockedModule is the module "pkgs" in the SDK, unique to the caller. Plan is
// locked. What it returns are the packages, the Alpine release that the module's
// own Release found when Plan called it, the release of an image that Plan
// pulled itself, and which run it was. Install calls Plan, and says which run of
// Install it was. NormalFirst and LockedFirst call both Release and Plan, in the
// two orders.
func lockedModule(sdk string) map[string]string {
	nonce := rand.Text()
	switch sdk {
	case "go":
		return map[string]string{
			"dagger.json": `{"name":"pkgs","engineVersion":"v1.0.2","sdk":{"source":"go"},"source":"."}`,
			"main.go": `package main

import (
	"context"
	"crypto/rand"
	"strings"
)

const nonce = "` + nonce + `"

type Pkgs struct{}

func (*Pkgs) Release(ctx context.Context) (string, error) {
	return release(ctx, "alpine:latest")
}

// +cache="lock"
func (*Pkgs) Plan(ctx context.Context, packages []string) (string, error) {
	var helper string
	if err := dag.QueryBuilder().Select("pkgs").Select("release").Bind(&helper).Execute(ctx); err != nil {
		return "", err
	}
	own, err := release(ctx, "alpine:3.20")
	return strings.Join(packages, ",") + " " + helper + " " + own + " " + rand.Text(), err
}

func (*Pkgs) Install(ctx context.Context, packages []string) (string, error) {
	plan, err := selfPlan(ctx, packages)
	return plan + " | " + rand.Text(), err
}

func (*Pkgs) NormalFirst(ctx context.Context, packages []string) (string, error) {
	current, err := selfRelease(ctx)
	if err != nil {
		return "", err
	}
	plan, err := selfPlan(ctx, packages)
	return current + " / " + plan, err
}

func (*Pkgs) LockedFirst(ctx context.Context, packages []string) (string, error) {
	plan, err := selfPlan(ctx, packages)
	if err != nil {
		return "", err
	}
	current, err := selfRelease(ctx)
	return current + " / " + plan, err
}

func release(ctx context.Context, image string) (string, error) {
	contents, err := dag.Container().From(image).File("/etc/alpine-release").Contents(ctx)
	return strings.TrimSpace(contents), err
}

// selfPlan and selfRelease call the functions of the object that the call is on.
func selfPlan(ctx context.Context, packages []string) (string, error) {
	var out string
	err := dag.QueryBuilder().Select("currentNode").InlineFragment("Pkgs").
		Select("plan").Arg("packages", packages).Bind(&out).Execute(ctx)
	return out, err
}

func selfRelease(ctx context.Context) (string, error) {
	var out string
	err := dag.QueryBuilder().Select("currentNode").InlineFragment("Pkgs").
		Select("release").Bind(&out).Execute(ctx)
	return out, err
}
`,
		}
	case "dang":
		return lockedDangModule("pkgs", `# `+nonce+`
type Pkgs {
  pub release: String! {
    Dagger.container.from("alpine:latest").file("/etc/alpine-release").contents.trimSpace
  }

  pub plan(packages: [String!]!): String! @cache(policy: FunctionCachePolicy.LOCK) {
    let own = Dagger.container.from("alpine:3.20").file("/etc/alpine-release").contents.trimSpace
    packages.join(",") + " " + Dagger.pkgs.release + " " + own + " " + Random.string
  }

  pub install(packages: [String!]!): String! {
    currentNode.{{... on Dagger.Pkgs!}}.plan(packages: packages) + " | " + Random.string
  }

  pub normalFirst(packages: [String!]!): String! {
    let node = currentNode.{{... on Dagger.Pkgs!}}
    let current = node.release
    current + " / " + node.plan(packages: packages)
  }

  pub lockedFirst(packages: [String!]!): String! {
    let node = currentNode.{{... on Dagger.Pkgs!}}
    let planned = node.plan(packages: packages)
    node.release + " / " + planned
  }
}
`)
	default:
		panic("unknown SDK " + sdk)
	}
}

// lockedDangModule is the files of a Dang module.
func lockedDangModule(name, source string) map[string]string {
	return map[string]string{
		"dagger-module.toml": fmt.Sprintf("name = %q\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n", name),
		"main.dang":          source,
	}
}

// newLockedWorkspace is a checkout on the host whose workspace has the module of
// files in ./pkgs as its main module.
func newLockedWorkspace(ctx context.Context, t *testctx.T, files map[string]string) string {
	t.Helper()
	workdir := newWorkspaceConfigWorkdir(ctx, t, lockedWorkspaceConfig)
	writeModuleFiles(t, filepath.Join(workdir, "pkgs"), files)
	return workdir
}

func writeModuleFiles(t *testctx.T, dir string, files map[string]string) {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	}
}

// newRemoteLockedWorkspace is a workspace of a Git ref that has the module of
// files as newLockedWorkspace does, and the lock committed with it.
func newRemoteLockedWorkspace(ctx context.Context, t *testctx.T, c *dagger.Client, files map[string]string, lock string) remoteLockWorkspace {
	t.Helper()
	dir := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", lockedWorkspaceConfig).
		WithNewFile(workspace.LockFileName, lock)
	for name, contents := range files {
		dir = dir.WithNewFile("pkgs/"+name, contents)
	}
	return newRemoteWorkspace(ctx, t, c, dir)
}

// lockedRows are the entries that the lock of the checkout at workdir has for
// locked functions.
func lockedRows(t *testctx.T, workdir string) []workspace.LookupEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	lock, err := workspace.ParseLock(data)
	require.NoError(t, err)
	var rows []workspace.LookupEntry
	for _, entry := range lock.Entries() {
		if entry.Namespace != workspace.CoreLockNamespace {
			rows = append(rows, entry)
		}
	}
	return rows
}

// lockedRow is the value of the one entry that the lock has for the module's
// Plan with the package.
func lockedRow(t *testctx.T, workdir, pkg string) string {
	t.Helper()
	var values []string
	for _, row := range lockedRows(t, workdir) {
		require.Equal(t, "./pkgs", row.Namespace)
		require.Equal(t, "plan", row.Operation)
		inputs, err := json.Marshal(row.Inputs)
		require.NoError(t, err)
		if string(inputs) == fmt.Sprintf(`[["packages",[%q]]]`, pkg) {
			values = append(values, row.Value)
		}
	}
	require.Len(t, values, 1, "rows for %s", pkg)
	return values[0]
}

// requireLivePlan checks a value of the module's Plan in a workspace that pins
// alpine:latest to Alpine 3.19: the lookups that Plan made, and those of the
// Release that it called, were live.
func requireLivePlan(t *testctx.T, plan, pkg string) {
	t.Helper()
	fields := strings.Fields(plan)
	require.Len(t, fields, 4, plan)
	require.Equal(t, pkg, fields[0])
	require.False(t, strings.HasPrefix(fields[1], "3.19."), "Release was answered by the workspace's pin: %q", plan)
	require.True(t, strings.HasPrefix(fields[2], "3.20."), plan)
}

func (LockfileSuite) TestLockedFunction(ctx context.Context, t *testctx.T) {
	for _, sdk := range []string{"go", "dang"} {
		t.Run(sdk, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			files := lockedModule(sdk)

			// The workspace pins alpine:latest to 3.19, which tells a lookup made as
			// the lock says from a live one.
			imageRef, err := core.NewQuery(c).Container().From("alpine:3.19").ImageRef(ctx)
			require.NoError(t, err)
			_, digest319, found := strings.Cut(imageRef, "@")
			require.True(t, found, "expected canonical image ref with digest: %q", imageRef)
			pinned := mustMarshalOCISHALock(t, digest319)

			workdir := newLockedWorkspace(ctx, t, files)
			require.NoError(t, os.WriteFile(filepath.Join(workdir, workspace.LockFileName), []byte(pinned), 0o600))

			callIn := func(dir string, args ...string) string {
				t.Helper()
				out, err := hostDaggerOutput(ctx, t, dir, append([]string{"--silent"}, args...)...)
				require.NoError(t, err)
				return strings.TrimSpace(string(out))
			}
			call := func(args ...string) string {
				t.Helper()
				return callIn(workdir, append([]string{"call"}, args...)...)
			}
			requireImagePins := func() {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
				require.NoError(t, err)
				require.Equal(t, digest319, requireOCISHALockValue(t, data, "docker.io/library/alpine:latest"))
				require.NotContains(t, string(data), "alpine:3.20", "what Plan looked up must not be recorded")
			}

			// With no entry, Plan runs and the lock records what it returned. The
			// entry is all that the call adds to the lock.
			installed := call("install", "--packages=curl")
			plan, _, ok := strings.Cut(installed, " | ")
			require.True(t, ok, installed)
			requireLivePlan(t, plan, "curl")
			require.Equal(t, plan, lockedRow(t, workdir, "curl"))
			requireImagePins()

			// The next session reads the entry: neither Plan nor its caller runs.
			require.Equal(t, installed, call("install", "--packages=curl"))

			// A workspace of a Git ref reads the entry committed with it, by the
			// name that the checkout on the host wrote it under.
			lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
			require.NoError(t, err)
			committed := strings.Replace(string(lockBytes), plan, "committed plan", 1)
			require.NotEqual(t, string(lockBytes), committed)
			remote := newRemoteLockedWorkspace(ctx, t, c, files, committed)
			elsewhere := t.TempDir()
			require.Equal(t, "committed plan", callIn(elsewhere, "-W", remote.commitRef, "call", "plan", "--packages=curl"))
			require.True(t, strings.HasPrefix(callIn(elsewhere, "-W", remote.commitRef, "call", "install", "--packages=curl"), "committed plan | "))
			requireRemoteLockUnchanged(ctx, t, c, remote, committed)

			// Where the lock can't be written, Plan and its caller run once in each
			// session.
			readOnly := newRemoteLockedWorkspace(ctx, t, c, files, pinned)
			queryPath := writeQueryDoc(t, elsewhere, "query.graphql",
				`{ install(packages: ["curl"]) plan(packages: ["curl"]) }`)
			session := func() (install, plan string) {
				t.Helper()
				// The main module's functions are fields of Query.
				var out struct{ Install, Plan string }
				require.NoError(t, json.Unmarshal([]byte(callIn(elsewhere, "-W", readOnly.commitRef, "query", "--doc", queryPath)), &out))
				require.True(t, strings.HasPrefix(out.Install, out.Plan+" | "), "Plan ran twice in a session: %+v", out)
				return out.Install, out.Plan
			}
			firstInstall, firstPlan := session()
			secondInstall, secondPlan := session()
			require.NotEqual(t, firstPlan, secondPlan)
			require.NotEqual(t, firstInstall, secondInstall)
			requireRemoteLockUnchanged(ctx, t, c, readOnly, pinned)

			// An update runs Plan again, and then the caller runs again.
			_, err = hostDaggerExec(ctx, t, workdir, "lock", "update", "./pkgs#plan")
			require.NoError(t, err)
			updatedPlan := lockedRow(t, workdir, "curl")
			require.NotEqual(t, plan, updatedPlan)
			requireLivePlan(t, updatedPlan, "curl")
			requireImagePins()
			updated := call("install", "--packages=curl")
			require.True(t, strings.HasPrefix(updated, updatedPlan+" | "), updated)
			require.NotEqual(t, installed, updated)
			require.Equal(t, updated, call("install", "--packages=curl"))

			// Release has the default cache policy. Plan's call of it and another
			// caller's don't answer each other, whichever comes first.
			for fn, pkg := range map[string]string{"normal-first": "git", "locked-first": "jq"} {
				out := call(fn, "--packages="+pkg)
				current, plan, ok := strings.Cut(out, " / ")
				require.True(t, ok, out)
				require.True(t, strings.HasPrefix(current, "3.19."), "%s: Release was answered by a live lookup: %q", fn, out)
				requireLivePlan(t, plan, pkg)
			}
			require.True(t, strings.HasPrefix(call("release"), "3.19."))
			requireImagePins()
		})
	}
}

// Two addresses of one commit are two names in the lock, and a session that
// reaches the module by both records an entry for each.
func (LockfileSuite) TestLockedFunctionTwoAddresses(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := core.NewQuery(c).Directory()
	for name, contents := range lockedModule("dang") {
		module = module.WithNewFile(name, contents)
	}
	repo := newRemoteWorkspace(ctx, t, c, module)

	workdir := newWorkspaceConfigWorkdir(ctx, t, fmt.Sprintf(`[modules.pkgs]
source = %q

[modules.wrapper]
source = "./wrapper"
`, repo.branchRef))
	writeModuleFiles(t, filepath.Join(workdir, "wrapper"), map[string]string{
		"dagger-module.toml": fmt.Sprintf("name = \"wrapper\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n[[dependencies]]\nname = \"pkgs\"\nsource = %q\n", repo.commitRef),
		"main.dang": `type Wrapper {
  pub install(packages: [String!]!): String! {
    Dagger.pkgs.install(packages: packages)
  }
}
`,
	})
	queryPath := writeQueryDoc(t, workdir, "query.graphql",
		`{ pkgs { install(packages: ["curl"]) } wrapper { install(packages: ["curl"]) } }`)

	stdout, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	var out struct {
		Pkgs, Wrapper struct{ Install string }
	}
	require.NoError(t, json.Unmarshal(stdout, &out))

	plans := map[string]string{}
	for _, row := range lockedRows(t, workdir) {
		require.Equal(t, "plan", row.Operation)
		plans[row.Namespace] = row.Value
	}
	require.Len(t, plans, 2, "rows: %v", plans)
	require.True(t, strings.HasPrefix(out.Pkgs.Install, plans[repo.branchRef]+" | "), "%v: %v", out, plans)
	require.True(t, strings.HasPrefix(out.Wrapper.Install, plans[repo.commitRef]+" | "), "%v: %v", out, plans)
}

// What the lock can't hold is refused, or not recorded.
func (LockfileSuite) TestLockedFunctionLimits(ctx context.Context, t *testctx.T) {
	nonce := rand.Text()

	t.Run("field read and URL credentials", func(ctx context.Context, t *testctx.T) {
		workdir := newLockedWorkspace(ctx, t, lockedDangModule("pkgs", `# `+nonce+`
type Pkgs {
  pub arch: String! = "amd64"

  pub archPlan: String! @cache(policy: FunctionCachePolicy.LOCK) { arch }

  pub plan(repository: String!): String! @cache(policy: FunctionCachePolicy.LOCK) {
    "plan " + Random.string
  }

  pub credentialed: String! @cache(policy: FunctionCachePolicy.LOCK) {
    "https://user:secret@example.com/" + Random.string
  }
}
`))

		_, err := hostDaggerExec(ctx, t, workdir, "call", "arch-plan")
		require.ErrorContains(t, err, `so it can't read the field "arch"`)

		// Neither a URL with credentials in an argument nor one in the result is
		// written to the lock, so the next session runs the function again.
		for _, args := range [][]string{
			{"--silent", "call", "plan", "--repository=https://user:secret@example.com/alpine"},
			{"--silent", "call", "credentialed"},
		} {
			first, err := hostDaggerOutput(ctx, t, workdir, args...)
			require.NoError(t, err)
			second, err := hostDaggerOutput(ctx, t, workdir, args...)
			require.NoError(t, err)
			require.NotEqual(t, string(first), string(second), "%v", args)
			require.Empty(t, lockedRows(t, workdir), "%v", args)
		}
	})

	t.Run("File argument", func(ctx context.Context, t *testctx.T) {
		workdir := newLockedWorkspace(ctx, t, lockedDangModule("pkgs", `# `+nonce+`
type Pkgs {
  pub plan(source: File!): String! @cache(policy: FunctionCachePolicy.LOCK) { "plan" }
}
`))
		_, err := hostDaggerExec(ctx, t, workdir, "call", "plan", "--source=dagger.toml")
		require.ErrorContains(t, err, `argument "source" is no scalar or list of scalars`)
	})
}

// A locked function's lookups are live also where a caller with another cache
// policy makes the identical call, in either order, and where they are those of
// a module's code that lists artifacts.
func (LockfileSuite) TestLockedFunctionLiveLookups(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	imageRef, err := core.NewQuery(c).Container().From("alpine:3.19").ImageRef(ctx)
	require.NoError(t, err)
	_, digest319, found := strings.Cut(imageRef, "@")
	require.True(t, found, "expected canonical image ref with digest: %q", imageRef)

	pinned := mustMarshalOCISHALock(t, digest319)

	// A process that execRelease starts has the workspace of its own container,
	// which pins alpine:latest as the session's workspace does.
	workdir := newLockedWorkspace(ctx, t, lockedDangModule("pkgs", `# `+rand.Text()+`
type Pkgs {
  # The keys of the collection are the release that the image's tag has.
  pub packages: Packages! {
    Packages(names: [Dagger.container.from("alpine:latest").file("/etc/alpine-release").contents.trimSpace])
  }

  pub ttlRelease(token: String!): String! @cache(ttl: "5m") {
    Dagger.container.from("alpine:latest").file("/etc/alpine-release").contents.trimSpace
  }

  let execRelease(token: String!): String! {
    Dagger.container.from("`+alpineImage+`")
      .withWorkdir("/work")
      .withNewFile("/work/.git/HEAD", contents: "ref: refs/heads/main\n")
      .withNewFile("/work/dagger.toml", contents: "")
      .withNewFile("/work/dagger.lock", contents: `+strconv.Quote(pinned)+`)
      .withEnvVariable("TOKEN", token)
      .withExec(["sh", "-c", `+strconv.Quote(nestedAlpineReleaseScript)+`], experimentalPrivilegedNesting: true)
      .file("/result.json")
      .contents
      .trimSpace
  }

  pub lockedTtl(token: String!): String! @cache(policy: FunctionCachePolicy.LOCK) {
    Dagger.pkgs.ttlRelease(token: token)
  }

  pub lockedExec(token: String!): String! @cache(policy: FunctionCachePolicy.LOCK) {
    execRelease(token)
  }

  # Both lookups, through a function with the default cache policy.
  pub helper(token: String!): String! {
    currentNode.{{... on Dagger.Pkgs!}}.ttlRelease(token: token) + " " + execRelease(token)
  }

  pub lockedHelper(token: String!): String! @cache(policy: FunctionCachePolicy.LOCK) {
    Dagger.pkgs.helper(token: token)
  }

  pub normalFirst(token: String!): String! {
    let node = currentNode.{{... on Dagger.Pkgs!}}
    let ttl = node.ttlRelease(token: token)
    let exec = execRelease(token)
    let helped = node.helper(token: token + "-helper")
    ttl + " " + exec + " " + helped + " / " +
      node.lockedTtl(token: token) + " " + node.lockedExec(token: token) + " " + node.lockedHelper(token: token + "-helper")
  }

  pub lockedFirst(token: String!): String! {
    let node = currentNode.{{... on Dagger.Pkgs!}}
    let lockedTtlOut = node.lockedTtl(token: token)
    let lockedExecOut = node.lockedExec(token: token)
    node.ttlRelease(token: token) + " " + execRelease(token) + " / " + lockedTtlOut + " " + lockedExecOut
  }
}

type Packages @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Package! @get { Package(name: name) }
}

type Package {
  pub name: String!
}
`))
	// A second module lists the collection from a locked function. Its code is in
	// Go, whose queries can select the current workspace.
	writeModuleFiles(t, filepath.Join(workdir, "lister"), map[string]string{
		"dagger.json": `{"name":"lister","engineVersion":"v1.0.2","sdk":{"source":"go"},"source":"."}`,
		"main.go": `package main

import (
	"context"
	"strings"
)

// ` + rand.Text() + `
type Lister struct{}

// +cache="lock"
func (*Lister) Listed(ctx context.Context) (string, error) {
	var items []struct{ URI string }
	err := dag.QueryBuilder().Select("currentWorkspace").Select("artifacts").
		Select("filterTypes").Arg("types", []string{"PkgsPackage"}).
		Select("items").SelectMultiple("uri").Bind(&items).Execute(ctx)
	var uris []string
	for _, item := range items {
		uris = append(uris, item.URI)
	}
	return strings.Join(uris, " "), err
}
`,
	})
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"),
		[]byte(lockedWorkspaceConfig+"\n[modules.lister]\nsource = \"./lister\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, workspace.LockFileName), []byte(pinned), 0o600))
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  currentWorkspace { artifacts { filterTypes(types: ["PkgsPackage"]) { items { uri } } } }
  lister { listed }
  normalFirst(token: "normal")
  lockedFirst(token: "locked")
}`)

	stdout, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	var out struct {
		CurrentWorkspace struct {
			Artifacts struct {
				FilterTypes struct{ Items []struct{ URI string } }
			}
		}
		Lister                   struct{ Listed string }
		NormalFirst, LockedFirst string
	}
	require.NoError(t, json.Unmarshal(stdout, &out))

	items := out.CurrentWorkspace.Artifacts.FilterTypes.Items
	require.Len(t, items, 1, string(stdout))
	require.Contains(t, items[0].URI, "3.19.", "the session's listing follows the lock")
	require.Contains(t, out.Lister.Listed, "3.")
	require.NotContains(t, out.Lister.Listed, "3.19.", "the locked function's listing is live")

	for _, order := range []struct {
		name, got string
		lookups   int
	}{
		{"normalFirst", out.NormalFirst, 4},
		{"lockedFirst", out.LockedFirst, 2},
	} {
		// what the caller got, then what the locked functions got
		normal, locked, ok := strings.Cut(strings.ReplaceAll(order.got, `"`, ""), " / ")
		require.True(t, ok, "%s: %q", order.name, order.got)
		require.Len(t, strings.Fields(normal), order.lookups, "%s: %q", order.name, order.got)
		require.Len(t, strings.Fields(locked), order.lookups, "%s: %q", order.name, order.got)
		for _, release := range strings.Fields(normal) {
			require.True(t, strings.HasPrefix(release, "3.19."), "%s: a lookup of the caller was live: %q", order.name, order.got)
		}
		for _, release := range strings.Fields(locked) {
			require.False(t, strings.HasPrefix(release, "3.19."), "%s: a lookup of a locked function was pinned: %q", order.name, order.got)
		}
	}

	data, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	require.Equal(t, digest319, requireOCISHALockValue(t, data, "docker.io/library/alpine:latest"))
}

// An update leaves, with a warning, the entries that no call can use any more,
// and fails as a whole if a module doesn't load.
func (LockfileSuite) TestLockedFunctionUpdate(ctx context.Context, t *testctx.T) {
	nonce := rand.Text()
	pkgs := func(packages string) map[string]string {
		return lockedDangModule("pkgs", `# `+nonce+`
type Pkgs {
  pub plan(packages: `+packages+`): String! @cache(policy: FunctionCachePolicy.LOCK) { Random.string }
}
`)
	}
	extra := lockedDangModule("extra", `# `+nonce+`
type Extra {
  pub plan: String! @cache(policy: FunctionCachePolicy.LOCK) { Random.string }
}
`)
	workdir := newWorkspaceConfigWorkdir(ctx, t, lockedWorkspaceConfig+"\n[modules.extra]\nsource = \"./extra\"\n")
	pkgsDir, extraDir := filepath.Join(workdir, "pkgs"), filepath.Join(workdir, "extra")
	writeModuleFiles(t, pkgsDir, pkgs("String!"))
	writeModuleFiles(t, extraDir, extra)
	for _, args := range [][]string{{"call", "plan", "--packages=curl"}, {"call", "extra", "plan"}} {
		_, err := hostDaggerExec(ctx, t, workdir, args...)
		require.NoError(t, err)
	}

	values := func() map[string]string {
		t.Helper()
		values := map[string]string{}
		for _, row := range lockedRows(t, workdir) {
			values[row.Namespace] = row.Value
		}
		require.Len(t, values, 2)
		return values
	}
	// update updates the lock, which leaves the entry of the module "left" as it
	// is and refreshes the other.
	update := func(left, refreshed string) {
		t.Helper()
		before := values()
		out, err := hostDaggerExec(ctx, t, workdir, "lock", "update")
		require.NoError(t, err)
		require.Contains(t, string(out), "ignoring unsupported workspace lock entry")
		after := values()
		require.Equal(t, before[left], after[left], left)
		require.NotEqual(t, before[refreshed], after[refreshed], refreshed)
	}

	// The argument that the entry has a value for has another type by now.
	writeModuleFiles(t, pkgsDir, pkgs("[String!]!"))
	update("./pkgs", "./extra")

	// The workspace's module is gone.
	writeModuleFiles(t, pkgsDir, pkgs("String!"))
	require.NoError(t, os.RemoveAll(extraDir))
	update("./extra", "./pkgs")

	// The module is there and doesn't load.
	writeModuleFiles(t, extraDir, lockedDangModule("extra", "type Extra {\n"))
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	before, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	_, err = hostDaggerExec(ctx, t, workdir, "lock", "update")
	require.Error(t, err)
	after, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// The sibling that a module of a Git repository serves has its entries under
// its own address in the repository, at the commit.
func (LockfileSuite) TestLockedFunctionGitSibling(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nonce := rand.Text()
	tree := core.NewQuery(c).Directory().
		WithNewFile("wrapper/dagger.json", `{"name":"wrapper","engineVersion":"v1.0.2","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("wrapper/main.go", `package main

import "context"

// `+nonce+`
type Wrapper struct{}

func (*Wrapper) Plan(ctx context.Context) (string, error) {
	if err := dag.ServeModule(ctx, "../packages"); err != nil {
		return "", err
	}
	var out string
	err := dag.QueryBuilder().Select("packages").Select("plan").Bind(&out).Execute(ctx)
	return out, err
}
`)
	for name, contents := range lockedDangModule("packages", `# `+nonce+`
type Packages {
  pub plan: String! @cache(policy: FunctionCachePolicy.LOCK) { Random.string }
}
`) {
		tree = tree.WithNewFile("packages/"+name, contents)
	}
	repo := newRemoteWorkspace(ctx, t, c, tree)

	workdir := newWorkspaceConfigWorkdir(ctx, t, "")
	call := func() string {
		t.Helper()
		out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "-m", repo.repoURL+"/wrapper@"+repo.commit, "call", "plan")
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}

	planned := call()
	rows := lockedRows(t, workdir)
	require.Len(t, rows, 1)
	require.Equal(t, repo.repoURL+"/packages@"+repo.commit, rows[0].Namespace)
	require.Equal(t, planned, rows[0].Value)

	// The next session reads the entry.
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(lockPath, []byte(strings.Replace(string(lockBytes), planned, "edited plan", 1)), 0o600))
	require.Equal(t, "edited plan", call())
}

// lockedInputs is the inputs, as JSON, of the one entry that the lock has with
// the value.
func lockedInputs(t *testctx.T, workdir, value string) string {
	t.Helper()
	var found []string
	for _, row := range lockedRows(t, workdir) {
		if row.Value != value {
			continue
		}
		inputs, err := json.Marshal(row.Inputs)
		require.NoError(t, err)
		found = append(found, string(inputs))
	}
	require.Len(t, found, 1, "rows with the value %q", value)
	return found[0]
}

// The entry of a call that leaves an argument out says what the default was, so
// that another default is another entry. A default that isn't a literal is
// refused.
func (LockfileSuite) TestLockedFunctionDefaults(ctx context.Context, t *testctx.T) {
	nonce := rand.Text()
	dang := func(params string) map[string]string {
		return lockedDangModule("pkgs", `# `+nonce+`
type Pkgs {
  pub plan(`+params+`): String! @cache(policy: FunctionCachePolicy.LOCK) {
    packages.join(",") + " " + Random.string
  }
}
`)
	}
	typeScript := func(params string) map[string]string {
		files := map[string]string{
			"dagger.json": `{"name":"pkgs","engineVersion":"v1.0.2","sdk":{"source":"typescript"}}`,
			"src/index.ts": `import { float, object, func } from "@dagger.io/dagger"

export enum Channel {
  Stable = "stable",
  Edge = "edge",
}

// ` + nonce + `
@object()
export class Pkgs {
  @func({ cache: "lock" })
  plan(` + params + `): string {
    return [packages.join(","), ratio, channels.join(","), Math.random().toString(36)].join(" ")
  }
}
`,
		}
		for _, name := range []string{"package.json", "tsconfig.json"} {
			contents, err := os.ReadFile(testDataPath(t, "modules", "typescript", "base-minimal", name))
			require.NoError(t, err)
			files[name] = string(contents)
		}
		return files
	}
	const tsParams = `packages: string[] = ["curl"], ratio: float = %s, channels: Channel[] = [Channel.Stable]`

	for _, sdk := range []struct {
		name  string
		files func(params string) map[string]string
		// the parameters of plan with one default, with another, and with a
		// default that isn't a literal
		params, edited, computed string
		// the flag that passes the first default of a list
		passed string
		// how plan's value starts with each of the two defaults
		value, editedValue string
		// what the entry of each call says of the default
		input, editedInput string
	}{
		{
			name:        "dang",
			files:       dang,
			params:      `packages: [String!]! = ["curl"]`,
			edited:      `packages: [String!]! = ["git"]`,
			computed:    `packages: [String!]! = ["cu" + "rl"]`,
			passed:      "--packages=curl",
			value:       "curl ",
			editedValue: "git ",
			input:       `["packages",["curl"]]`,
			editedInput: `["packages",["git"]]`,
		},
		{
			name:        "typescript",
			files:       typeScript,
			params:      fmt.Sprintf(tsParams, "0.5"),
			edited:      fmt.Sprintf(tsParams, "0.75"),
			computed:    fmt.Sprintf(tsParams, "0.5") + ", branch: string = `v${\"3\"}`",
			passed:      "--channels=STABLE",
			value:       "curl 0.5 stable ",
			editedValue: "curl 0.75 stable ",
			input:       `["ratio",0.5]`,
			editedInput: `["ratio",0.75]`,
		},
	} {
		t.Run(sdk.name, func(ctx context.Context, t *testctx.T) {
			workdir := newLockedWorkspace(ctx, t, sdk.files(sdk.params))
			moduleDir := filepath.Join(workdir, "pkgs")
			call := func(args ...string) string {
				t.Helper()
				out, err := hostDaggerOutput(ctx, t, workdir, append([]string{"--silent", "call", "plan"}, args...)...)
				require.NoError(t, err)
				return strings.TrimSpace(string(out))
			}

			plan := call()
			require.True(t, strings.HasPrefix(plan, sdk.value), plan)
			require.Contains(t, lockedInputs(t, workdir, plan), sdk.input)
			// Passing a default is the same call as leaving its argument out.
			require.Equal(t, plan, call(sdk.passed))
			require.Len(t, lockedRows(t, workdir), 1)

			// The entry decides the value, and no cached result of the run that
			// wrote it.
			lockPath := filepath.Join(workdir, workspace.LockFileName)
			lockBytes, err := os.ReadFile(lockPath)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(lockPath, []byte(strings.Replace(string(lockBytes), plan, "edited plan", 1)), 0o600))
			require.Equal(t, "edited plan", call())

			writeModuleFiles(t, moduleDir, sdk.files(sdk.edited))
			other := call()
			require.True(t, strings.HasPrefix(other, sdk.editedValue), other)
			require.Contains(t, lockedInputs(t, workdir, other), sdk.editedInput)
			require.Contains(t, lockedInputs(t, workdir, "edited plan"), sdk.input)
			require.Len(t, lockedRows(t, workdir), 2)

			writeModuleFiles(t, moduleDir, sdk.files(sdk.computed))
			_, err = hostDaggerExec(ctx, t, workdir, "call", "plan")
			require.ErrorContains(t, err, "must be a literal")
		})
	}
}
