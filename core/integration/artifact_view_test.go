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
