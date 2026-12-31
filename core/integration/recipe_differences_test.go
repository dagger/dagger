package core

// These tests cover the hidden Query.__recipeDifferences call, which says where
// the recipes that made two objects part. They use workspaces made from
// directories, with their objects planned the way `dagger check` plans them.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/recipediff"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

type RecipeDifferencesSuite struct{}

func TestRecipeDifferences(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(RecipeDifferencesSuite{})
}

// recipeWorkspace is a workspace of two modules, each with one check that reads
// a filtered part of the workspace. app reads src, docs reads docs.
func recipeWorkspace(c *dagger.Client) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"
`).
		WithNewFile("src/a.txt", "a").
		WithNewFile("src/b.txt", "b").
		WithNewFile("docs/readme.md", "docs").
		WithNewFile("README.md", "readme").
		WithNewFile("app/dagger-module.toml", `name = "app"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("app/main.dang", `type App {
  pub greeting: String!
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  pub verify: Void @check { source.file("src/a.txt").contents; null }
}`).
		WithNewFile("docs-module/dagger-module.toml", `name = "docs"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("docs-module/main.dang", `type Docs {
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!docs"])
  pub verify: Void @check { source.file("docs/readme.md").contents; null }
}`)
}

// recipeChecks plans the checks of a workspace and returns the handle of each
// module's check value. Each fixture module has one check.
func recipeChecks(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) map[string]string {
	t.Helper()
	id, err := ws.ID(ctx)
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				FilterTypes struct {
					Items []struct {
						ModuleName string
						Value      struct{ ID string }
					}
				}
			}
		}
	}](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterTypes(types: ["Check"]) {
    items { moduleName value { id } }
  } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": id}})
	require.NoError(t, err)
	checks := map[string]string{}
	for _, item := range res.Node.Artifacts.FilterTypes.Items {
		require.NotContains(t, checks, item.ModuleName)
		checks[item.ModuleName] = item.Value.ID
	}
	return checks
}

// recipePair is one pair's answer.
type recipePair struct {
	recipediff.Diff
	Error string `json:"error"`
}

func recipeDifferences(t *testctx.T, c *dagger.Client, a, b []string) (pairs []recipePair, raw string) {
	t.Helper()
	res, err := testutil.QueryWithClient[struct {
		Differences string `json:"__recipeDifferences"`
	}](c, t, `query($a: [ID!]!, $b: [ID!]!) { __recipeDifferences(a: $a, b: $b) }`,
		&testutil.QueryOptions{Variables: map[string]any{"a": a, "b": b}})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(res.Differences), &pairs))
	return pairs, res.Differences
}

// moduleNameOf loads a module from the handle of a difference and gives its
// name.
func moduleNameOf(t *testctx.T, c *dagger.Client, id string) string {
	t.Helper()
	res, err := testutil.QueryWithClient[struct {
		Node struct{ Name string }
	}](c, t, fmt.Sprintf(`query { node(id: %q) { ... on Module { name } } }`, id), nil)
	require.NoError(t, err)
	return res.Node.Name
}

// changedPaths loads two directories from the handles of a difference and asks
// what changed from the first to the second.
func changedPaths(t *testctx.T, c *dagger.Client, from, to string) []string {
	t.Helper()
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Changes struct {
				ModifiedPaths []string
				AddedPaths    []string
				RemovedPaths  []string
			}
		}
	}](c, t, fmt.Sprintf(`query { node(id: %q) { ... on Directory {
  changes(from: %q) { modifiedPaths addedPaths removedPaths }
} } }`, to, from), nil)
	require.NoError(t, err)
	changes := res.Node.Changes
	return append(append(changes.ModifiedPaths, changes.AddedPaths...), changes.RemovedPaths...)
}

// An edit to one file of a filtered directory is a difference between two
// directories. Reading them says which file changed, and the check that reads
// something else is the same.
func (RecipeDifferencesSuite) TestFilteredDirectoryEdit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := recipeWorkspace(c).AsWorkspace()
	after := before.WithNewFile("src/a.txt", "changed")
	checksBefore := recipeChecks(ctx, t, c, before)
	checksAfter := recipeChecks(ctx, t, c, after)

	appBefore, appAfter := checksBefore["app"], checksAfter["app"]
	docsBefore, docsAfter := checksBefore["docs"], checksAfter["docs"]
	require.NotEqual(t, appBefore, docsBefore)
	require.NotEqual(t, appBefore, appAfter)

	pairs, raw := recipeDifferences(t, c, []string{appBefore, docsBefore}, []string{appAfter, docsAfter})
	t.Logf("an edit to src/a.txt, which app reads and docs does not:\n%s", raw)
	require.Len(t, pairs, 2)

	require.False(t, pairs[0].Same)
	require.Len(t, pairs[0].Differences, 1)
	d := pairs[0].Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.True(t, strings.HasPrefix(d.Type, "Directory"), d.Type)
	require.NotEmpty(t, d.Path)
	require.False(t, d.Lazy)
	require.NotEmpty(t, d.A)
	require.NotEmpty(t, d.B)
	require.NotEqual(t, d.A, d.B)
	require.Equal(t, []string{"src/a.txt"}, changedPaths(t, c, d.A, d.B))
	require.NotContains(t, raw, "hello")

	// What docs reads is the same on both sides.
	require.True(t, pairs[1].Same, "docs reads nothing the edit touched")
	require.Empty(t, pairs[1].Differences)
}

// A setting of a module is a value given to the module's constructor.
func (RecipeDifferencesSuite) TestModuleSettingChange(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := recipeWorkspace(c)
	before := src.AsWorkspace()
	after := src.WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "goodbye"

[modules.docs]
source = "./docs-module"
`).AsWorkspace()
	appBefore := recipeChecks(ctx, t, c, before)["app"]
	appAfter := recipeChecks(ctx, t, c, after)["app"]

	pairs, raw := recipeDifferences(t, c, []string{appBefore}, []string{appAfter})
	t.Logf("a change of app's greeting setting:\n%s", raw)
	require.Len(t, pairs, 1)
	require.Len(t, pairs[0].Differences, 1)
	d := pairs[0].Differences[0]
	// A module's settings are part of the module, which both sides identify by
	// its content: the module is what differs.
	require.Equal(t, recipediff.Objects, d.Kind)
	require.True(t, strings.HasPrefix(d.Type, "Module"), d.Type)
	require.NotEmpty(t, d.A)
	require.NotEmpty(t, d.B)
	require.Equal(t, "app", moduleNameOf(t, c, d.B))
	// The values a setting was given are not shown.
	require.NotContains(t, raw, "hello")
	require.NotContains(t, raw, "goodbye")
}

// The code of a module is part of what its objects are made by.
func (RecipeDifferencesSuite) TestModuleCodeChange(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := recipeWorkspace(c)
	before := src.AsWorkspace()
	after := src.WithNewFile("app/main.dang", `type App {
  pub greeting: String!
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  pub verify: Void @check { source.file("src/b.txt").contents; null }
}`).AsWorkspace()
	appBefore := recipeChecks(ctx, t, c, before)["app"]
	appAfter := recipeChecks(ctx, t, c, after)["app"]

	pairs, raw := recipeDifferences(t, c, []string{appBefore}, []string{appAfter})
	t.Logf("a change of app's code:\n%s", raw)
	require.Len(t, pairs, 1)
	require.False(t, pairs[0].Same)
	require.NotEmpty(t, pairs[0].Differences)
	var modules int
	for _, d := range pairs[0].Differences {
		if d.Kind == recipediff.Objects && strings.HasPrefix(d.Type, "Module") {
			modules++
		}
	}
	require.Equal(t, 1, modules, "the module that differs is reported once, as a module")
}

// recipeChecksByAddress is recipeChecks for a workspace whose modules have more
// than one check: it names each check by its address.
func recipeChecksByAddress(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) map[string]string {
	t.Helper()
	id, err := ws.ID(ctx)
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				FilterTypes struct {
					Items []struct {
						URI   string
						Value struct{ ID string }
					}
				}
			}
		}
	}](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterTypes(types: ["Check"]) {
    items { uri value { id } }
  } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": id}})
	require.NoError(t, err)
	checks := map[string]string{}
	for _, item := range res.Node.Artifacts.FilterTypes.Items {
		require.NotContains(t, checks, item.URI)
		checks[item.URI] = item.Value.ID
	}
	return checks
}

// Two workspaces that hold the same module each load it, so the engine holds
// two results for the module, which the cache keeps apart. A check whose recipe
// names both, as the module of its receiver and as its own, gets the module that
// changed reported once, not once for each.
func (RecipeDifferencesSuite) TestTwoLoadsOfAModuleAreOneDifference(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// The module's code differs from run to run, so that each run makes its
	// objects anew.
	salt := rand.Text()
	const plain = "[modules.app]\nsource = \"./app\"\nsettings.greeting = \"hello\"\n"
	workspace := func(config, verifies string) *core.Workspace {
		return core.NewQuery(c).Directory().
			WithNewFile("dagger.toml", config).
			WithNewFile("src/a.txt", "a").
			WithNewFile("src/b.txt", "b").
			WithNewFile("app/dagger-module.toml", `name = "app"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
			WithNewFile("app/main.dang", "# "+salt+"\n"+`type App {
  pub greeting: String!
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  pub verify: Void @check { source.file("src/`+verifies+`").contents; null }
  pub other: Void @check { source.file("src/b.txt").contents; null }
}`).AsWorkspace()
	}
	verify := func(checks map[string]string) string {
		for address, id := range checks {
			if strings.Contains(address, "verify") {
				return id
			}
		}
		t.Fatalf("no verify check among %v", checks)
		return ""
	}

	// In this order: a workspace that skips verify plans the module's other
	// check, then a workspace that skips nothing plans verify.
	skipped := recipeChecksByAddress(ctx, t, c, workspace(plain+"check.skip = [\"verify\"]\n", "a.txt"))
	require.Len(t, skipped, 1)
	appBefore := verify(recipeChecksByAddress(ctx, t, c, workspace(plain, "a.txt")))
	appAfter := verify(recipeChecksByAddress(ctx, t, c, workspace(plain, "b.txt")))

	pairs, raw := recipeDifferences(t, c, []string{appBefore}, []string{appAfter})
	t.Logf("a change of app's code, after another workspace planned its other check:\n%s", raw)
	require.Len(t, pairs, 1)
	require.False(t, pairs[0].Same)
	var modules int
	for _, d := range pairs[0].Differences {
		if d.Kind == recipediff.Objects && strings.HasPrefix(d.Type, "Module") {
			modules++
		}
	}
	require.Equal(t, 1, modules, "the module that differs is reported once, as a module")
}

// Two different inputs are both reported, though they stop at calls of the
// same kind.
func (RecipeDifferencesSuite) TestTwoInputsAreBothReported(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := recipeWorkspace(c).
		WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.docs]
source = "./docs-module"

[modules.both]
source = "./both"
`).
		WithNewFile("both/dagger-module.toml", `name = "both"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("both/main.dang", `type Both {
  pub src: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  pub docs: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!docs"])
  pub verify: Void @check { src.file("src/a.txt").contents; docs.file("docs/readme.md").contents; null }
}`)
	before := src.AsWorkspace()
	after := before.WithNewFile("src/a.txt", "changed").WithNewFile("docs/readme.md", "changed")
	beforeID := recipeChecks(ctx, t, c, before)["both"]
	afterID := recipeChecks(ctx, t, c, after)["both"]

	pairs, raw := recipeDifferences(t, c, []string{beforeID}, []string{afterID})
	t.Logf("edits to two filtered directories of one check:\n%s", raw)
	require.Len(t, pairs, 1)
	require.Len(t, pairs[0].Differences, 2)
	var changed []string
	for _, d := range pairs[0].Differences {
		require.Equal(t, recipediff.Objects, d.Kind)
		changed = append(changed, changedPaths(t, c, d.A, d.B)...)
	}
	require.ElementsMatch(t, []string{"src/a.txt", "docs/readme.md"}, changed)
}

// An object can hold what its constructor computed from an input. The input says
// why two such objects differ, and what they hold does not.
func (RecipeDifferencesSuite) TestObjectComputedFromAnInput(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\n").
		WithNewFile("src/a.txt", "a").
		WithNewFile("app/dagger-module.toml", `name = "app"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("app/main.dang", `type App {
  pub names: String!

  new(source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])) {
    self.names = source.directory("src").entries.join(",")
    self
  }

  pub verify: Void @check { names; null }
}`).AsWorkspace()
	after := before.WithNewFile("src/b.txt", "b")

	pairs, raw := recipeDifferences(t, c,
		[]string{recipeChecks(ctx, t, c, before)["app"]},
		[]string{recipeChecks(ctx, t, c, after)["app"]})
	t.Logf("an edit to a directory whose names app keeps:\n%s", raw)
	require.Len(t, pairs, 1)
	require.Len(t, pairs[0].Differences, 1)
	d := pairs[0].Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Contains(t, changedPaths(t, c, d.A, d.B), "src/b.txt")
}

// An object that a function returned from a workspace is identified by what it
// holds alone, whichever call made it. What else that call was given is no reason
// for two of them to differ.
func (RecipeDifferencesSuite) TestObjectReturnedFromAWorkspace(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct{ name, functions string }{
		{"by a call of the module", `
  pub checks(ws: Workspace!): Checks! {
    let me = self
    me.make(source: ws.directory("/", include: ["src/*"]), unused: ws.directory("/", include: ["docs/*"]))
  }
  pub make(source: Directory!, unused: Directory!): Checks! { Checks(source: source) }`},
		{"that was left out", `
  let source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  let unused: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!docs"])
  pub checks: Checks! {
    let me = self
    me.make(source: source, unused: unused, ws: null)
  }
  pub make(source: Directory!, unused: Directory!, ws: Workspace): Checks! { Checks(source: source) }`},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			before := core.NewQuery(c).Directory().
				WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\n").
				WithNewFile("src/a.txt", "a").
				WithNewFile("docs/readme.md", "docs").
				WithNewFile("app/dagger-module.toml", `name = "app"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
				WithNewFile("app/main.dang", `type App {`+tc.functions+`
}

type Checks {
  pub source: Directory!
  pub verify: Void @check { source.file("src/a.txt").contents; null }
}`).AsWorkspace()
			after := before.WithNewFile("src/a.txt", "changed").WithNewFile("docs/readme.md", "changed")

			pairs, raw := recipeDifferences(t, c,
				[]string{recipeChecks(ctx, t, c, before)["app"]},
				[]string{recipeChecks(ctx, t, c, after)["app"]})
			t.Logf("an edit to what the object keeps, and to what it doesn't:\n%s", raw)
			require.Len(t, pairs, 1)
			require.Len(t, pairs[0].Differences, 1)
			d := pairs[0].Differences[0]
			require.Equal(t, recipediff.Objects, d.Kind)
			require.Equal(t, []string{"src/a.txt"}, changedPaths(t, c, d.A, d.B))
		})
	}
}

// A module object that a check's object keeps in a field is shared by two
// workspaces that give it the same inputs, and is read by its fields only on
// the side of the load of the module that made it. That says nothing about
// whether the two sides differ. The workspaces are planned one after another,
// so that which load makes each object is fixed.
func (RecipeDifferencesSuite) TestKeptObjectOfAnotherLoad(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\n").
		WithNewFile("src/a.txt", "a").
		WithNewFile("lib/b.txt", "b").
		WithNewFile("app/dagger-module.toml", `name = "app"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("app/main.dang", `type App {
  pub lib: Directory! @defaultPath(path: "/lib")
  pub engine(ws: Workspace!): Checks! { Checks(app: self, ws: ws) }
}

type Checks {
  let app: App!
  let source: Directory!

  new(app: App!, ws: Workspace!) {
    self.app = app
    self.source = ws.directory("/src")
    self
  }

  pub verify: Void @check { source.file("a.txt").contents; null }
}`).AsWorkspace()
	plan := func(ws *core.Workspace) string {
		checks := recipeChecks(ctx, t, c, ws)
		require.Len(t, checks, 1)
		for _, id := range checks {
			return id
		}
		return ""
	}
	before := plan(base)
	// src is edited: the kept App is the one that was planned already.
	src := base.WithNewFile("src/a.txt", "changed")
	srcCheck := plan(src)
	// lib is edited, then src too: the App of both edits is the one lib's edit
	// made, and it differs from the first.
	lib := base.WithNewFile("lib/b.txt", "changed")
	plan(lib)
	both := plan(lib.WithNewFile("src/a.txt", "changed"))

	pairs, raw := recipeDifferences(t, c, []string{before, before}, []string{srcCheck, both})
	t.Logf("a kept object of another load:\n%s", raw)
	require.Len(t, pairs, 2)
	// kept holds, for each pair, the differences found inside the App the check
	// keeps.
	var kept [2][]recipediff.Difference
	for i, pair := range pairs {
		require.False(t, pair.Same)
		require.Empty(t, pair.Error)
		require.NotEmpty(t, pair.Differences)
		for _, d := range pair.Differences {
			require.False(t, d.Field, "no field of a module's object is a difference by itself")
			if slices.ContainsFunc(d.Path, func(s recipediff.Step) bool { return s.Via == `field "app"` }) {
				kept[i] = append(kept[i], d)
			}
		}
	}
	require.Empty(t, kept[0], "the App both workspaces share is no difference")
	require.Len(t, kept[1], 1)
	require.Equal(t, []string{"b.txt"}, changedPaths(t, c, kept[1][0].A, kept[1][0].B))
}

// Two results the cache holds interchangeable are the same, whatever made them.
func (RecipeDifferencesSuite) TestEquivalentResultsAreTheSame(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	seed := rand.Text()
	// A command's output. salt changes the recipe and nothing the command
	// writes, and keying the file by content makes the engine hold the two
	// files interchangeable.
	made := func(salt string) *core.File {
		return core.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("SALT", salt).
			WithExec([]string{"sh", "-c", "mkdir /out && echo " + seed + " > /out/a"}).
			Directory("/out").
			File("a")
	}
	one, other := made("one"), made("other")
	for _, file := range []*core.File{one, other} {
		_, err := file.Sync(ctx, core.FileSyncOpts{KeyByContent: true})
		require.NoError(t, err)
	}
	oneID, err := one.ID(ctx)
	require.NoError(t, err)
	otherID, err := other.ID(ctx)
	require.NoError(t, err)
	require.NotEqual(t, oneID, otherID)

	for range 3 {
		pairs, raw := recipeDifferences(t, c, []string{string(oneID)}, []string{string(otherID)})
		require.Len(t, pairs, 1, raw)
		require.True(t, pairs[0].Same, raw)
		require.Empty(t, pairs[0].Differences)
	}

	// One result is the same as itself.
	pairs, _ := recipeDifferences(t, c, []string{string(oneID)}, []string{string(oneID)})
	require.True(t, pairs[0].Same)
}

// A directory that is not yet made is not read to answer: the walk goes through
// it to the calls that make it, and nothing runs.
func (RecipeDifferencesSuite) TestLazyDirectoryIsNotEvaluated(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ran := core.NewQuery(c).CacheVolume("recipe-lazy-" + rand.Text())
	lazy := func(arg string) *core.Directory {
		return core.NewQuery(c).Container().From(alpineImage).
			WithMountedCache("/ran", ran).
			WithExec([]string{"sh", "-c", "touch /ran/" + arg + "; mkdir /out; exit 1"}).
			Directory("/out")
	}
	a, err := lazy("a").ID(ctx)
	require.NoError(t, err)
	b, err := lazy("b").ID(ctx)
	require.NoError(t, err)

	pairs, raw := recipeDifferences(t, c, []string{string(a)}, []string{string(b)})
	t.Logf("two directories made by commands that were not run:\n%s", raw)
	require.Len(t, pairs, 1)
	require.False(t, pairs[0].Same)
	require.NotEmpty(t, pairs[0].Differences)
	for _, d := range pairs[0].Differences {
		if d.Kind == recipediff.Objects {
			require.True(t, d.Lazy || d.Note != "", "an object pair that cannot be read says so: %+v", d)
			if d.Lazy {
				require.Empty(t, d.A, "a lazy pair has no handles to load: %+v", d)
				require.Empty(t, d.B, "a lazy pair has no handles to load: %+v", d)
			}
		}
	}

	// Neither command ran: they would have left their marks.
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedCache("/ran", ran).
		WithExec([]string{"ls", "/ran"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Empty(t, strings.TrimSpace(out))
}

func (RecipeDifferencesSuite) TestRefusals(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	oneID, err := core.NewQuery(c).Directory().WithNewFile("a", "x").ID(ctx)
	require.NoError(t, err)

	t.Run("IDs that are not handles", func(ctx context.Context, t *testctx.T) {
		recipe, err := call.New().Append(&ast.Type{NamedType: "Directory", NonNull: true}, "directory").Encode()
		require.NoError(t, err)
		_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($a: [ID!]!, $b: [ID!]!) { __recipeDifferences(a: $a, b: $b) }`,
			&testutil.QueryOptions{Variables: map[string]any{"a": []string{recipe}, "b": []string{string(oneID)}}})
		require.ErrorContains(t, err, "must be a handle")
	})

	t.Run("lists of different lengths", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($a: [ID!]!, $b: [ID!]!) { __recipeDifferences(a: $a, b: $b) }`,
			&testutil.QueryOptions{Variables: map[string]any{"a": []string{string(oneID)}, "b": []string{}}})
		require.ErrorContains(t, err, "compared in pairs")
	})
}

// A comparison that fails after a recorded run held for the first check keeps
// what that run read, and does not name a changed path it did not read. The test
// needs a record of that run, so it makes the run again where the engine reports
// its exec as observed incompletely (see observationSink.settle).
func (RecipeDifferencesSuite) TestFailedComparisonKeepsTheReads(ctx context.Context, t *testctx.T) {
	c, traces := connectWithTrace(ctx, t)
	sink := observationSinkOf(traces, c)
	var checksBefore, checksAfter map[string]string
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		src := core.NewQuery(c).Directory().
			WithNewFile("dagger.toml", "[modules.reader]\nsource = \"./reader-module\"\n").
			WithNewFile("reader-module/dagger-module.toml", "name = \"reader\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("reader-module/main.dang", `type Reader {
  let data: ObservedDirectory!
  new(ws: Workspace!) {
    self.data = ws.directory(".", include: ["data/**"]).observed
    self
  }
  """Reads data/sub/a."""
  pub verify: Void @check {
    container.from("`+alpineImage+`").
      withEnvVariable("NONCE", "`+a.nonce+`").
      withMountedObservedDirectory("/src", data).
      withExec(["cat", "/src/data/sub/a"]).
      sync
    null
  }
}`).
			WithNewFile("data/sub/a", "one").
			WithNewFile("data/unread", "one")
		before := src.AsWorkspace()
		// Where the check read data/sub/a, the second workspace has a loop of links, so
		// that its files can't be compared with the record.
		after := src.WithoutDirectory("data/sub").WithSymlink("sub", "data/sub").WithNewFile("data/unread", "two").AsWorkspace()

		checksBefore = recipeChecks(ctx, t, c, before)
		// Running the check keeps a record of what it read.
		_, err := testutil.QueryWithClient[struct{ Node struct{ Pass bool } }](c, t,
			fmt.Sprintf(`query { node(id: %q) { ... on Check { pass } } }`, checksBefore["reader"]), nil)
		require.NoError(t, err)
		if !a.complete() {
			return false
		}
		checksAfter = recipeChecks(ctx, t, c, after)
		return true
	})

	pairs, raw := recipeDifferences(t, c, []string{checksBefore["reader"]}, []string{checksAfter["reader"]})
	t.Logf("a loop of links where the check read, and an edit it did not read:\n%s", raw)
	require.Len(t, pairs, 1)
	require.False(t, pairs[0].Same)
	require.NotEmpty(t, pairs[0].Differences)
	for _, d := range pairs[0].Differences {
		// The paths are those the first run read, and no more.
		require.False(t, d.Unread)
		require.Contains(t, d.Paths, "data/sub")
		require.NotContains(t, d.Paths, "data/unread")
	}
}
