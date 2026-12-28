package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func artifactViewWorkspace(t *testctx.T, c *dagger.Client, source string) *core.Container {
	t.Helper()
	return nativeWorkspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.view]\nsource = \"./view\"\nmain = true\n").
		WithNewFile("view/dagger-module.toml", "name = \"view\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("view/main.dang", source)
}

const nestedArtifactViewSource = `type View {
  packages: Packages! { Packages(names: ["left", "right", "unused"]) }
}
type Packages @collection {
  pub names: [String!]! @keys
  pub selection: CollectionDelta @delta
  lookup(name: String!): Package! @get { Package(name: name, parent: self) }
  removed: [String!]! { selection!.removedKeys }
}
type Package {
  pub name: String!
  pub parent: Packages!
  tests: Cases! {
    if (name == "unused") { raise "excluded parent evaluated" }
    if (name == "left") { Cases(names: ["Foo", "Bar", "Other"], parent: self) }
    else { Cases(names: ["Bar", "Other"], parent: self) }
  }
}
type Cases @collection {
  pub names: [String!]! @keys
  pub parent: Package!
  pub selection: CollectionDelta @delta
  lookup(name: String!): Case! @get { Case(name: name, parent: self) }
  removed: [String!]! { selection!.removedKeys }
  owner: Package! { parent }
  results: Container! { container.withNewFile("/selected", names[0]!) }
}
type Case {
  pub name: String!
  pub parent: Cases!
  verify: Void @check {
    if (parent.owner.parent.names.length != 2) { raise "parent view lost" }
    if (parent.owner.name == "left" and parent.names.length != 2) { raise "case view lost" }
    if (parent.owner.name == "right" and parent.names.length != 1) { raise "case view lost" }
    parent.results.file("/selected").contents
    if (name == "Bar") { raise "Bar assertion failed" }
    null
  }
}`

func (ArtifactsSuite) TestFilteredViewReferences(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, nestedArtifactViewSource)
	out, err := base.With(daggerQuery(`{
 currentWorkspace { artifacts { filterTypes(types: ["ViewCase"]) {
  filterDimensionKeys(dimension: "ViewPackages", keys: ["left", "right"]) {
   selected: filterDimensionKeys(dimension: "ViewCases", keys: ["Foo", "Bar", "absent"]) {
    items { value { ... on ViewCase {
     name parent { keys removed results { id } owner { name parent { keys removed } } }
    } } }
    withoutUri(uri: "?name=.&ViewPackages=left&ViewCases=Bar") {
     items { value { ... on ViewCase { name parent { keys results { id } } } } }
    }
    intersection: filterDimensionKeys(dimension: "ViewCases", keys: ["Bar"]) {
     items { value { ... on ViewCase { name parent { keys removed } } } }
    }
    empty: filterDimensionKeys(dimension: "ViewCases", keys: ["Other"]) { items { uri } }
   }
   other: filterDimensionKeys(dimension: "ViewCases", keys: ["Other"]) {
    items { value { ... on ViewCase { name parent { keys removed } } } }
   }
  }
 } } }
 packages { keys removed get(key: "left") { tests { keys removed } } }
}`)).Stdout(ctx)
	require.NoError(t, err, out)
	type item struct {
		Value struct {
			Name   string
			Parent struct {
				Keys, Removed []string
				Results       struct{ ID string }
				Owner         struct {
					Name   string
					Parent struct{ Keys, Removed []string }
				}
			}
		}
	}
	var got struct {
		CurrentWorkspace struct {
			Artifacts struct {
				FilterTypes struct {
					FilterDimensionKeys struct {
						Selected struct {
							Items        []item
							WithoutURI   struct{ Items []item }
							Intersection struct{ Items []item }
							Empty        struct{ Items []item }
						}
						Other struct{ Items []item }
					}
				}
			}
		}
		Packages struct {
			Keys, Removed []string
			Get           struct {
				Tests struct{ Keys, Removed []string }
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	views := got.CurrentWorkspace.Artifacts.FilterTypes.FilterDimensionKeys
	require.Len(t, views.Selected.Items, 3)
	for i, entry := range views.Selected.Items {
		parent := entry.Value.Parent
		require.Equal(t, []string{"left", "right"}, parent.Owner.Parent.Keys)
		require.Equal(t, []string{"unused"}, parent.Owner.Parent.Removed)
		require.Equal(t, []string{"Other"}, parent.Removed)
		if i < 2 {
			require.Equal(t, "left", parent.Owner.Name)
			require.Equal(t, []string{"Foo", "Bar"}, parent.Keys)
		} else {
			require.Equal(t, "right", parent.Owner.Name)
			require.Equal(t, []string{"Bar"}, parent.Keys)
		}
	}
	shared := views.Selected.Items[0].Value.Parent.Results.ID
	require.NotEmpty(t, shared)
	require.Equal(t, shared, views.Selected.Items[1].Value.Parent.Results.ID)
	require.Len(t, views.Selected.WithoutURI.Items, 2)
	require.Equal(t, "Foo", views.Selected.WithoutURI.Items[0].Value.Name)
	require.Equal(t, []string{"Foo", "Bar"}, views.Selected.WithoutURI.Items[0].Value.Parent.Keys)
	require.Equal(t, shared, views.Selected.WithoutURI.Items[0].Value.Parent.Results.ID)
	require.Empty(t, views.Selected.Empty.Items)
	for _, view := range []struct {
		items []item
		key   string
	}{{views.Selected.Intersection.Items, "Bar"}, {views.Other.Items, "Other"}} {
		require.Len(t, view.items, 2)
		for _, entry := range view.items {
			require.Equal(t, view.key, entry.Value.Name)
			require.Equal(t, []string{view.key}, entry.Value.Parent.Keys)
		}
	}
	require.Equal(t, []string{"left", "right", "unused"}, got.Packages.Keys)
	require.Empty(t, got.Packages.Removed)
	require.Equal(t, []string{"Foo", "Bar", "Other"}, got.Packages.Get.Tests.Keys)
	require.Empty(t, got.Packages.Get.Tests.Removed)
}

func (ArtifactsSuite) TestFilteredViewCollectionOrigins(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  pub shared: Cases! = Cases(names: ["a", "b", "c"])
  first: Cases! { shared }
  second: Cases! { Cases(names: ["b", "c", "d"], other: shared) }
  alias: Cases! { first }
}
type Cases @collection {
  pub names: [String!]! @keys
  pub selection: CollectionDelta @delta
  other: Cases = null
  peer: [String!]! { other!.names }
  lookup(name: String!): Case! @get { Case(name: name, parent: self, alias: self) }
  removed: [String!]! { selection!.removedKeys }
  bound: LLM! { llm.withTools(currentNode) }
}
type Case {
  pub name: String!
  pub parent: Cases!
  pub alias: Cases!
}
`)

	out, err := base.With(daggerQuery(`{
 currentWorkspace { artifacts { filterTypes(types: ["ViewCase"]) {
  first: filterUri(uri: "?ViewCases=first.a&ViewCases=first.b") {
   items { value { ... on ViewCase { name alias { keys } parent {
    keys removed narrow: subset(keys: ["b"]) { keys removed }
   } } } }
  }
  second: filterUri(uri: "?ViewCases=second.b&ViewCases=second.d") {
   items { value { ... on ViewCase { name alias { keys } parent { keys removed peer } } } }
  }
 } } }
 second { keys }
 first { keys subset(keys: ["b", "c"]) { bound { artifacts { filterTypes(types: ["ViewCase"]) {
  filterDimensionKeys(dimension: "ViewCases", keys: ["c", "absent"]) {
   items { value { ... on ViewCase { name parent { keys removed } } } }
  }
 } } } } }
}`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{
 "currentWorkspace":{"artifacts":{"filterTypes":{
  "first":{"items":[
   {"value":{"name":"a","alias":{"keys":["a","b"]},"parent":{"keys":["a","b"],"removed":["c"],"narrow":{"keys":["b"],"removed":["a","c"]}}}},
   {"value":{"name":"b","alias":{"keys":["a","b"]},"parent":{"keys":["a","b"],"removed":["c"],"narrow":{"keys":["b"],"removed":["a","c"]}}}}
  ]},
  "second":{"items":[
   {"value":{"name":"b","alias":{"keys":["b","d"]},"parent":{"keys":["b","d"],"removed":["c"],"peer":[]}}},
   {"value":{"name":"d","alias":{"keys":["b","d"]},"parent":{"keys":["b","d"],"removed":["c"],"peer":[]}}}
  ]}
 }}},
 "second":{"keys":["b","c","d"]},
 "first":{"keys":["a","b","c"],"subset":{"bound":{"artifacts":{"filterTypes":{"filterDimensionKeys":{"items":[
  {"value":{"name":"c","parent":{"keys":["c"],"removed":["a","b"]}}}
 ]}}}}}}
}`, out)
}

// Two functions that give one collection are two routes to it. The collection
// keeps what either of them selects, also when the view has them run again.
func (ArtifactsSuite) TestFilteredViewCollectionOnTwoRoutes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  pub shared: Cases! = Cases(names: ["a", "b", "c"])
  first: Cases! { shared }
  second: Cases! { shared }
}
type Cases @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Case! @get { Case(name: name, parent: self) }
}
type Case {
  pub name: String!
  pub parent: Cases!
}
`)
	out, err := base.With(daggerQuery(`{
 currentWorkspace { artifacts { filterTypes(types: ["ViewCase"]) {
  filterUri(uri: "?ViewCases=first.a&ViewCases=second.b") {
   items { value { ... on ViewCase { name parent { keys } } } }
  }
 } } }
 first { keys }
}`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterTypes":{"filterUri":{"items":[
 {"value":{"name":"a","parent":{"keys":["a","b"]}}},
 {"value":{"name":"b","parent":{"keys":["a","b"]}}}
 ]}}}},"first":{"keys":["a","b","c"]}}`, out)
}

func (ArtifactsSuite) TestCollectionRouteListing(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  before: Cases! { Cases(names: ["unit"]) }
  after: Cases! { Cases(names: ["unit"]) }
}
type Cases @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Case! @get { Case(name: name) }
}
type Case {
  pub name: String!
  verify: Void @check { null }
}
`)
	out, err := base.With(daggerExec("check", "-l")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "MATRIX           ITEMS  DESCRIPTION\nViewCase.verify  *\n", out)
	out, err = base.With(daggerExec("check", "-la")).Stdout(ctx)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 7)
	require.Equal(t, "ViewCase.verify  2", lines[0])
	require.Equal(t, "VIEW-CASE", lines[1])
	require.ElementsMatch(t, []string{"before.unit", "after.unit"}, lines[3:5])
	out, err = base.With(daggerExec("check", "-la", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"dag://#ViewCase.verify&view-case=before.unit", "dag://#ViewCase.verify&view-case=after.unit"}, strings.Fields(out))
}

func (ArtifactsSuite) TestFilteredViewChecks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, nestedArtifactViewSource)
	selection := "?name=verify&view-package=left&view-package=right&view-case=Foo&view-case=Bar"
	out, err := base.With(daggerExec("check", "-la", "-f=link", selection)).Stdout(ctx)
	require.NoError(t, err, out)
	links := strings.Fields(out)
	require.Len(t, links, 3)

	var query strings.Builder
	query.WriteString("{ currentWorkspace { artifacts {")
	for i, link := range links {
		fmt.Fprintf(&query, "copy%d: filterUri(uri: %q) { one { dimensionKeys { dimension key } } }", i, link)
	}
	query.WriteString("} } }")
	out, err = base.With(daggerQuery(query.String())).Stdout(ctx)
	require.NoError(t, err, out)
	var copied struct {
		CurrentWorkspace struct {
			Artifacts map[string]struct {
				One struct {
					DimensionKeys []struct{ Dimension, Key string }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &copied))
	var copiedCoordinates []map[string]string
	for _, item := range copied.CurrentWorkspace.Artifacts {
		coordinates := map[string]string{}
		for _, key := range item.One.DimensionKeys {
			coordinates[key.Dimension] = key.Key
		}
		copiedCoordinates = append(copiedCoordinates, coordinates)
	}
	require.ElementsMatch(t, []map[string]string{
		{"ViewPackages": "left", "ViewCases": "Foo"},
		{"ViewPackages": "left", "ViewCases": "Bar"},
		{"ViewPackages": "right", "ViewCases": "Bar"},
	}, copiedCoordinates)

	pathSelection := "packages/tests/verify?view-package=left&view-package=right&view-case=Foo&view-case=Bar"
	out, err = base.With(daggerExec("check", "-la", "-f=link", pathSelection)).Stdout(ctx)
	require.NoError(t, err, out)
	require.ElementsMatch(t, links, strings.Fields(out))
	out, err = base.With(daggerQuery(`{
 currentWorkspace { artifacts { filterUri(uri: "` + selection + `") {
  asChecks { sync { pass error { message } } }
 } } }
}`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterUri":{"asChecks":[
 {"sync":{"pass":true,"error":null}},
 {"sync":{"pass":false,"error":{"message":"Bar assertion failed"}}},
 {"sync":{"pass":false,"error":{"message":"Bar assertion failed"}}}
 ]}}}}`, out)
	out, err = base.With(daggerExecFail("--progress=report", "check", "--generated=false", "packages/tests/verify",
		"--view-package=left", "--view-package=right", "--view-case=Foo", "--view-case=Bar")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "Bar assertion failed")
	require.NotContains(t, out, "view lost")
	require.Contains(t, out, "1 passed")

	t.Run("cloud retains the whole view for each item", func(ctx context.Context, t *testctx.T) {
		target := devEngineContainerAsService(devEngineContainer(c))
		source := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
			return ctr.WithServiceBinding("scaleout-engine", target).
				WithEnvVariable("_DAGGER_TESTS_CLOUD_RUNNER_HOST", "tcp://scaleout-engine:1234")
		}))
		out, err := engineClientContainer(ctx, t, c, source).
			WithDirectory("/work", base.Directory("/work")).WithWorkdir("/work").
			With(daggerNonNestedExecFail("--progress=report", "check", "--scale-out", "--generated=false", selection)).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "Bar assertion failed")
		require.NotContains(t, out, "view lost")
		require.Contains(t, out, "1 passed")
	})
}

// A filtered check run is reused by the next session, although the workspace
// argument of the module's collections differs in every session, and runs
// again when what it checks changes. The two routes hold equal content.
func (ArtifactsSuite) TestFilteredViewChecksAcrossSessions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// Each case records its runs in a cache volume of this test's own.
	mod := artifactViewWorkspace(t, c, strings.ReplaceAll(`type View {
  unit(ws: Workspace!): Packages! { Packages(names: ["left", "right"], suites: ws.directory("suites")) }
  integration(ws: Workspace!): Packages! { Packages(names: ["left", "right"], suites: ws.directory("suites")) }
  runs: String! @cache(policy: FunctionCachePolicy.NEVER) {
    container.from("alpine:3").withMountedCache("/runs", cacheVolume("NONCE")).
      withEnvVariable("RUN", UUID.v7).
      withExec(["sh", "-c", "sort /runs/log | uniq -c | awk '{print $2, $1}'"]).stdout
  }
}
type Packages @collection {
  pub names: [String!]! @keys
  suites: Directory!
  lookup(name: String!): Package! @get { Package(name: name, dir: suites.directory(name)) }
}
type Package {
  pub name: String!
  dir: Directory!
  tests: Cases! { Cases(names: dir.entries, pkg: name, dir: dir) }
}
type Cases @collection {
  pub names: [String!]! @keys
  pkg: String!
  dir: Directory!
  lookup(name: String!): Case! @get { Case(name: name, label: pkg + "/" + name, file: dir.file(name)) }
}
type Case {
  pub name: String!
  label: String!
  file: File!
  verify: Void @check {
    container.from("alpine:3").withMountedCache("/runs", cacheVolume("NONCE")).
      withMountedFile("/case", file).
      withEnvVariable("RUN", UUID.v7).
      withExec(["sh", "-c", "echo " + label + " >> /runs/log; grep -qx pass /case"]).sync
    null
  }
}
`, "NONCE", "view-runs-"+rand.Text())).
		WithNewFile("suites/left/a", "pass\n").
		WithNewFile("suites/left/b", "pass\n").
		WithNewFile("suites/right/a", "pass\n")
	// The two packages routes hold equal content. The filter selects its own
	// package on each, so neither may get the other's selection.
	check := func(mod *core.Container, expect core.ReturnType, integration string) string {
		return checkCachingRun(ctx, t, mod, expect, "check", "--generated=false",
			"--view-package=unit.left", "--view-package=integration."+integration)
	}

	check(mod, core.ReturnTypeSuccess, "right")
	require.Equal(t, "left/a 1\nleft/b 1\nright/a 1", checkCachingRuns(ctx, t, mod))
	check(mod, core.ReturnTypeSuccess, "right")
	require.Equal(t, "left/a 1\nleft/b 1\nright/a 1", checkCachingRuns(ctx, t, mod),
		"an unchanged session must reuse the checks")

	added := mod.
		WithNewFile("suites/left/c", "pass\n").
		WithNewFile("suites/right/b", "pass\n")
	check(added, core.ReturnTypeSuccess, "left")
	runs := checkCachingRuns(ctx, t, added)
	require.Contains(t, runs, "left/c 1", "a new case selected under both routes must run once")
	require.NotContains(t, runs, "right/b", "cases outside the filter must not run")

	failing := added.WithNewFile("suites/left/a", "fail\n")
	out := check(failing, core.ReturnTypeFailure, "left")
	require.Contains(t, out, "2 failed", "a changed case must run again, and it fails under both routes")
}

// The checked module reaches the tool's module only through a dependency, so its
// schema lacks the type that the tool returns.
func (ArtifactsSuite) TestFilteredViewIndirectTool(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	call := func(id, name string) []core.LLMContentBlockInput {
		return []core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindToolCall, CallID: id, ToolName: name}}
	}
	model := cannedRecordingModel(ctx, t, c, core.NewQuery(c).LLM().
		WithPrompt("count").
		WithResponse(call("call_1", "bump")).WithToolResult("call_1", "", false).
		WithResponse(call("call_2", "bump")).WithToolResult("call_2", "", false).
		WithResponse(call("call_3", "read")).WithToolResult("call_3", "", false).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "done"}}))
	manifest := func(name, dependency string) string {
		return fmt.Sprintf("name = %q\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n[[dependencies]]\nname = %q\nsource = \"../%s\"\n", name, dependency, dependency)
	}
	base := artifactViewWorkspace(t, c, `type View {
  cases: Cases! { Cases(names: ["a", "b"]) }
}
type Cases @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Case! @get { Case(name: name) }
}
type Case {
  pub name: String!
  verify: Void @check {
    let transcript = middle.agent.withPrompt("count").loop.transcript
    if (transcript.contains("count from 1 to 2") == false) { raise "wrong state: " + transcript }
    if (transcript.contains("count is 2") == false) { raise "wrong state: " + transcript }
    null
  }
}
`).
		WithNewFile("view/dagger-module.toml", manifest("view", "middle")).
		WithNewFile("middle/dagger-module.toml", manifest("middle", "counter")).
		WithNewFile("middle/main.dang", fmt.Sprintf(`type Middle {
  agent: LLM! { llm(model: %q).withTools(counter) }
}
`, model)).
		WithNewFile("counter/dagger-module.toml", "name = \"counter\"\nengineVersion = \"v1.0.0\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("counter/main.dang", `type Counter {
  let count: Int! = 0
  bump: Counter! @cache(policy: FunctionCachePolicy.NEVER) {
    print("count from " + toString(count) + " to " + toString(count + 1))
    count += 1
    self
  }
  read: String! { "count is " + toString(count) }
}
`)
	for _, args := range [][]string{nil, {"--view-case=a"}} {
		out, err := base.With(daggerExec(append([]string{"--progress=report", "check", "--generated=false"}, args...)...)).CombinedOutput(ctx)
		require.NoError(t, err, out)
	}
}

// A filter finds the collection a function gets from a helper.
func (ArtifactsSuite) TestFilteredViewOfAHelpersCollection(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  direct(ws: Workspace!): Packages! { Packages(names: ["left", "right"], of: "direct") }
  plain: Packages! { let me = self; me.make(of: "plain") }
  given(ws: Workspace!): Packages! { let me = self; me.make(of: "given") }
  make(of: String!): Packages! { Packages(names: ["left", "right"], of: of) }
}
type Packages @collection {
  pub names: [String!]! @keys
  pub of: String!
  lookup(name: String!): Package! @get { Package(name: name) }
}
type Package {
  pub name: String!
  verify: Void @check { null }
}
`)
	// One after the other: sessions that start together share an equal View.
	for _, route := range []string{"given", "direct", "plain"} {
		out := checkCachingRun(ctx, t, base, core.ReturnTypeSuccess,
			"check", "--generated=false", "--view-package="+route+".right")
		require.Contains(t, out, "1 passed", route)
	}
}

// The filtered checks of a helper's collection are reused by the next session,
// before and after an edit. Each collection here comes from a helper in a way of
// its own: one is given a directory of the workspace, one that and null for a
// workspace, one another function's object, and one is a helper of an object
// made from the keys that a filtered collection kept.
func (ArtifactsSuite) TestFilteredViewHelperChecksAcrossSessions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := artifactViewWorkspace(t, c, strings.ReplaceAll(`type View {
  given(ws: Workspace!): Packages! { let me = self; me.make(dir: ws.directory("suites")) }
  listed(ws: Workspace!): Packages! { let me = self; me.list(dir: ws.directory("suites"), ws: null) }
  taken(ws: Workspace!): Packages! { let me = self; me.take(info: me.info(ws)) }
  info(ws: Workspace!): Info! { Info(route: "info", suites: ws.directory("suites"), siblings: []) }
  groups(ws: Workspace!): Groups! { Groups(names: ["a", "b"]) }
  make(dir: Directory!): Packages! { Packages(names: dir.entries, route: "given", suites: dir) }
  list(dir: Directory!, ws: Workspace): Packages! { Packages(names: dir.entries, route: "listed", suites: dir) }
  take(info: Info!): Packages! { Packages(names: info.suites.entries, route: "taken", suites: info.suites) }
  runs: String! @cache(policy: FunctionCachePolicy.NEVER) {
    container.from("alpine:3").withMountedCache("/runs", cacheVolume("NONCE")).
      withEnvVariable("RUN", UUID.v7).
      withExec(["sh", "-c", "sort /runs/log | uniq -c | awk '{print $2, $1}'"]).stdout
  }
}
type Groups @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Group! @get { Group(name: name, parent: self) }
}
type Group {
  pub name: String!
  parent: Groups!
  info(ws: Workspace!): Info! { Info(route: "helped", suites: ws.directory("suites"), siblings: parent.names) }
}
type Info {
  route: String!
  pub suites: Directory!
  siblings: [String!]!
  helped(ws: Workspace!): Packages! { let me = self; me.make }
  make: Packages! { Packages(names: suites.entries, route: route, suites: suites) }
}
type Packages @collection {
  pub names: [String!]! @keys
  route: String!
  suites: Directory!
  lookup(name: String!): Package! @get { Package(label: route + "/" + name, file: suites.file(name)) }
}
type Package {
  label: String!
  file: File!
  verify: Void @check {
    container.from("alpine:3").withMountedCache("/runs", cacheVolume("NONCE")).
      withMountedFile("/case", file).
      withEnvVariable("RUN", UUID.v7).
      withExec(["sh", "-c", "echo " + label + " >> /runs/log; grep -q pass /case"]).sync
    null
  }
}
`, "NONCE", "view-runs-"+rand.Text())).
		WithNewFile("suites/left", "pass\n").
		WithNewFile("suites/right", "pass\n")
	check := func(mod *core.Container) {
		for _, filters := range [][]string{
			{"--view-package=given.left", "--view-package=listed.right", "--view-package=taken.right"},
			{"--view-group=a", "--view-package=info.helped.right"},
		} {
			out := checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess,
				append([]string{"check", "--generated=false"}, filters...)...)
			require.Contains(t, out, "passed")
		}
	}

	ran := "given/left 1\nhelped/right 1\nlisted/right 1\ntaken/right 1"
	check(mod)
	require.Equal(t, ran, checkCachingRuns(ctx, t, mod))
	check(mod)
	require.Equal(t, ran, checkCachingRuns(ctx, t, mod), "an unchanged session must reuse the checks")

	edited := mod.WithNewFile("suites/left", "pass again\n")
	check(edited)
	ran = checkCachingRuns(ctx, t, edited)
	require.Contains(t, ran, "given/left 2", "a changed case must run again")
	check(edited)
	require.Equal(t, ran, checkCachingRuns(ctx, t, edited), "an unchanged session must reuse the checks")
}

// An edit can change what a helper is given and not what it returns, so that
// the cache takes the collection of one session for that of the next. A filter
// still finds it in the session after the edit and in the one after that. The
// other collection is there so that a key names its route.
func (ArtifactsSuite) TestFilteredViewAfterEdit(ctx context.Context, t *testctx.T) {
	// A helper with no required arguments is a route of its own too.
	const route = `
  pub src: Directory! @defaultPath(path: "/packages")
  listed(ws: Workspace!): Packages! { let me = self; me.list }
  list: Packages! { Packages(names: src.entries) }`
	for _, tc := range []struct {
		name, source string
		also         []string // further packages to select
	}{
		{name: "helper given a directory", source: `
  listed(ws: Workspace!): Packages! { let me = self; me.list(dir: ws.directory("packages")) }
  list(dir: Directory!): Packages! { Packages(names: dir.entries) }`},
		{name: "helper given null for a workspace", source: `
  listed(ws: Workspace!): Packages! { let me = self; me.list(dir: ws.directory("packages"), ws: null) }
  list(dir: Directory!, ws: Workspace): Packages! { Packages(names: dir.entries) }`},
		{name: "helper given a string", source: `
  listed(ws: Workspace!): Packages! { let me = self; me.list(dir: ws.directory("packages"), note: ws.file("packages/right").contents) }
  list(dir: Directory!, note: String!): Packages! { Packages(names: dir.entries) }`},
		{name: "helper of a helper", source: `
  listed(ws: Workspace!): Packages! { let me = self; me.outer(dir: ws.directory("packages")) }
  outer(dir: Directory!): Packages! { let me = self; me.list(dir: dir) }
  list(dir: Directory!): Packages! { Packages(names: dir.entries) }`},
		{name: "helper that is a route", source: route},
		{name: "helper that is a route, both selected", source: route, also: []string{"list.left"}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			mod := artifactViewWorkspace(t, c, `type View {
  fixed: Packages! { Packages(names: ["other"]) }`+tc.source+`
}
type Packages @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Package! @get { Package(name: name) }
}
type Package {
  pub name: String!
  verify: Void @check { null }
}
`).
				WithNewFile("packages/left", "1").
				WithNewFile("packages/right", "1")
			edited := mod.WithNewFile("packages/right", "2")
			// The edit is reverted, then a key appears and goes again.
			grown := mod.WithNewFile("packages/third", "1")
			args := []string{"check", "--generated=false", "--view-package=listed.right"}
			for _, also := range tc.also {
				args = append(args, "--view-package="+also)
			}
			passed := fmt.Sprintf("%d passed", 1+len(tc.also))
			for i, session := range []*core.Container{mod, edited, edited, mod, grown, grown, mod} {
				t.Logf("session %d", i)
				out := checkCachingRun(ctx, t, session, core.ReturnTypeSuccess, args...)
				require.Contains(t, out, passed, "session %d", i)
			}
		})
	}
}

// Two collections that helpers made equal from different directories are both
// found, although the cache takes them for each other: selected together, or one
// in a session and the other in the next.
func (ArtifactsSuite) TestFilteredViewEqualHelperCollections(ctx context.Context, t *testctx.T) {
	// A helper that takes the Workspace declares its content as it returns,
	// before the helper that called it does.
	const workspace = "ws: Workspace!, "
	for _, tc := range []struct{ name, second, param, arg string }{
		{name: "one helper", second: "make"},
		{name: "two helpers", second: "other"},
		{name: "one helper given the workspace", second: "make", param: workspace, arg: "ws: ws, "},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			mod := artifactViewWorkspace(t, c, `type View {
  one(ws: Workspace!): Packages! { let me = self; me.make(`+tc.arg+`dir: ws.directory("one")) }
  two(ws: Workspace!): Packages! { let me = self; me.`+tc.second+`(`+tc.arg+`dir: ws.directory("two")) }
  make(`+tc.param+`dir: Directory!): Packages! { Packages(names: dir.entries) }
  other(dir: Directory!): Packages! { Packages(names: dir.entries) }
}
type Packages @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Package! @get { Package(name: name) }
}
type Package {
  pub name: String!
  verify: Void @check { null }
}
`).
				WithNewFile("one/left", "1").
				WithNewFile("one/right", "1").
				WithNewFile("two/left", "2").
				WithNewFile("two/right", "2")
			for _, selected := range [][]string{{"one.left"}, {"two.right"}, {"one.left", "two.right"}} {
				args := []string{"check", "--generated=false"}
				for _, filter := range selected {
					args = append(args, "--view-package="+filter)
				}
				out := checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, args...)
				require.Contains(t, out, fmt.Sprintf("%d passed", len(selected)), "%v", selected)
			}
		})
	}
}

// A route whose collection holds the same as a selected one is not given its
// keys.
func (ArtifactsSuite) TestFilteredViewEqualRoutes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := artifactViewWorkspace(t, c, `type View {
  one(ws: Workspace!): Packages! { Packages(names: ["left", "right"], view: self) }
  two(ws: Workspace!): Packages! { Packages(names: ["left", "right"], view: self) }
}
type Packages @collection {
  pub names: [String!]! @keys
  view: View!
  lookup(name: String!): Package! @get { Package(name: name, view: view) }
}
type Package {
  pub name: String!
  view: View!
  verify(ws: Workspace!): Void @check {
    let root = view
    let kept = root.two(ws: ws).names.join(",")
    if (kept != "") { raise "two kept " + kept }
    null
  }
}
`)
	out := checkCachingRun(ctx, t, mod, core.ReturnTypeSuccess, "check", "--generated=false", "--view-package=one.left")
	require.Contains(t, out, "1 passed")
}

func (ArtifactsSuite) TestFilteredViewPrivateCollection(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  cases: Cases! { Cases(names: ["a", "b", "c"]) }
}
type Cases @collection {
  pub names: [String!]! @keys
  pub selection: CollectionDelta @delta
  lookup(name: String!): Case! @get { Case(name: name, parent: self) }
}
type Case {
  pub name: String!
  parent: Cases!
  selected: [String!]! { parent.names }
  removed: [String!]! { parent.selection!.removedKeys }
}
`)
	out, err := base.With(daggerQuery(`{
 currentWorkspace { artifacts { filterTypes(types: ["ViewCase"]) {
  filterDimensionKeys(dimension: "ViewCases", keys: ["b"]) {
   items { value { ... on ViewCase { name selected removed } } }
  }
 } } }
 cases { keys }
}`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterTypes":{"filterDimensionKeys":{"items":[{"value":{"name":"b","selected":["b"],"removed":["a","c"]}}]}}}},"cases":{"keys":["a","b","c"]}}`, out)
}

func (ArtifactsSuite) TestCollectionArgumentCheckUnderInstalledName(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := `type View {
  packages: Pkgs! { Pkgs(names: ["a", "b"]) }
}
type Pkgs @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Pkg! @get { Pkg(name: name) }
}
type Pkg {
  pub name: String!
  test(selection: Pkgs!): Void @check {
    if (selection.names.join(",") != "a,b") { raise "wrong selection: " + selection.names.join(",") }
    null
  }
}`
	for _, name := range []string{"view", "renamed"} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			base := artifactViewWorkspace(t, c, source).
				WithNewFile("dagger.toml", fmt.Sprintf("[modules.%s]\nsource = \"./view\"\n", name))
			out, err := base.With(daggerExec("check", "-l", "--all", "-f=link")).Stdout(ctx)
			require.NoError(t, err, out)
			require.Equal(t, 2, strings.Count(out, "dag://#"), out)
			out, err = base.With(daggerExec("check")).CombinedOutput(ctx)
			require.NoError(t, err, out)
		})
	}
}
