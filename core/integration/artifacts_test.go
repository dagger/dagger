package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/charmbracelet/x/ansi"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type ArtifactsSuite struct{}

func TestArtifacts(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ArtifactsSuite{})
}

func artifactSource(c *dagger.Client) *core.Directory {
	return artifactSourceWithInput(c, "dag://#Provider.marker")
}

func artifactSourceWithInput(c *dagger.Client, input string) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
settings.label = "configured"
[modules.consumer]
source = "./consumer"
settings.input = "`+input+`"
`).
		WithNewFile("marker.txt", "original").
		WithNewFile("provider/dagger-module.toml", `name = "provider"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("provider/main.dang", `type Provider {
  pub label: String!
  pub base(ws: Workspace!): Container! {
    container.withNewFile("/marker", label + ":" + ws.file("marker.txt").contents)
  }
  pub marker(ws: Workspace!): File! { base(ws).file("/marker") }
  pub docs: Docs! { Docs() }
  pub otherDocs: Docs! { Docs() }
  pub optionalDocs: Docs { null }
  pub docList: [Docs!]! { [Docs()] }
  pub broken: Container! { raise "artifact function was evaluated" }
  pub needsArgument(name: String!): Container! { container.withNewFile("/marker", name) }
}
type Docs {
  pub again: Docs! { self }
  pub source: Directory! { directory.withNewFile("readme", "docs") }
}`).
		WithNewFile("consumer/dagger-module.toml", `name = "consumer"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("consumer/main.dang", `type Consumer {
  pub input: File!
  pub base: Container! { container.withFile("/marker", input) }
  pub selected(ws: Workspace!): Artifacts! {
    ws.artifacts.filterPath(["base"])
  }
  pub single(ws: Workspace!): Artifact! { selected(ws).one }
  pub resolve(ws: Workspace!, address: String!): Address! { ws.resolve(address) }

}`)
}

func (ArtifactsSuite) TestSettingFunctionName(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := artifactSourceWithInput(c, "marker.txt").
		WithNewFile("provider/main.dang", `type Provider {
  pub label: String!
  pub marker: File! { directory.withNewFile("marker", label).file("marker") }
  pub needsArgument(name: String!): File! { directory.withNewFile("a", name).file("a") }
  pub base: Container! { container }
  pub note: File! { marker }
  pub provider: Nested! { Nested() }
}
type Nested {
  pub note: File! { directory.withNewFile("note", "nested").file("note") }
}`).
		WithNewFile("base", "wrong type").
		WithNewFile("needs-argument", "requires input").
		WithNewFile("note", "ambiguous")
	base := nativeWorkspaceBase(t, c).WithDirectory(".", src)
	// The qualified path of Provider.note is also the short path of
	// Provider.provider.note. Both must be candidates for this test.
	links, err := base.With(daggerExec("list", "-a", "-f=link", "provider/note")).Stdout(ctx)
	require.NoError(t, err)
	require.Len(t, strings.Fields(links), 2, links)

	for _, tc := range []struct{ value, want, contents string }{
		{"marker", "dag://#Provider.marker", "configured"},
		{"needs-argument", "needs-argument", "requires input"},
		{"base", "base", "wrong type"},
		{"note", "note", "ambiguous"},
	} {
		updated := base.With(daggerExec("settings", "consumer", "input", tc.value))
		cfg, err := updated.File("dagger.toml").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, cfg, `input = "`+tc.want+`"`)
		out, err := updated.With(daggerCall("consumer", "base", "file", "--path=/marker", "contents")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, tc.contents, strings.TrimSpace(out))
	}
}

func (ArtifactsSuite) TestResolveContainerWarning(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	run := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSource(c)).
		With(daggerQuery(`{ currentWorkspace {
			resolve(value: "dag://?module=provider&name=base") {
				container { file(path: "/marker") { contents } }
			}
		} }`))
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "configured:original")
	logs, err := run.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, logs, "Workspace.resolve: deprecated DAG link")
	require.Contains(t, logs, "dag://#Provider.base")
	require.NotContains(t, logs, "?module=provider")
}

func (ArtifactsSuite) TestSettingLinks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c)
	const current = "dag://#Provider.marker"
	for _, link := range []string{"dag://provider/marker", "dag+file://provider/marker", "dag://provider:marker", "dag://?file=marker", current} {
		t.Run(link, func(ctx context.Context, t *testctx.T) {
			run := base.WithDirectory(".", artifactSourceWithInput(c, link)).
				With(daggerCall("consumer", "base", "file", "--path=/marker", "contents"))
			out, err := run.Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "configured:original", strings.TrimSpace(out))
			logs, err := run.Stderr(ctx)
			require.NoError(t, err)
			if link == current {
				require.NotContains(t, logs, "deprecated DAG link")
				return
			}
			require.Equal(t, 1, strings.Count(logs, "deprecated DAG link"))
			require.Contains(t, logs, "dagger.toml:7")
			if strings.Contains(link, "?") {
				require.NotContains(t, logs, link)
			} else {
				require.Contains(t, logs, link)
			}
			require.Contains(t, logs, current)
		})
	}
}

func (ArtifactsSuite) TestSettingWarningWithBrokenModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := artifactSource(c).WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
settings.label = "configured"
[modules.consumer]
source = "./consumer"
settings.input = "dag://provider/marker"
[modules.unrelated]
source = "./not-installed"
`)
	run := nativeWorkspaceBase(t, c).WithDirectory(".", src).
		With(daggerCall("consumer", "base", "file", "--path=/marker", "contents"))
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "configured:original", strings.TrimSpace(out))
	logs, err := run.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, logs, "deprecated DAG link")
	// The setting's path include loads only provider, which supplies every
	// route of the Provider matrix, so the broken module neither loads nor
	// weakens the advice.
	require.Contains(t, logs, `Use "dag://#Provider.marker"`)
	require.NotContains(t, logs, "unrelated")
}

func (ArtifactsSuite) TestSettingWarningSources(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := artifactSource(c).
		WithNewFile("provider/main.dang", `type Provider {
  pub first: File! { directory.withNewFile("a", "a").file("a") }
  pub second: File! { directory.withNewFile("b", "b").file("b") }
}`).
		WithNewFile("consumer/main.dang", `type Consumer {
  pub input: File!
  pub copy: File!
  pub files: [File!]!
  pub both: String! { input.contents + copy.contents }
}`).
		WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
[modules.consumer]
source = "./consumer"
settings.INPUT = "dag://provider/first"
settings.copy = "dag://#Provider.second"
settings.files = ["dag://provider/first", "dag://provider/second", "dag://provider/first"]
[env.dev.modules.consumer.settings]
copy = "dag://provider/first"
`)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", src)
	for _, cmd := range [][]string{{"call", "consumer", "both"}, {"workspace", "doctor"}} {
		t.Run(cmd[0], func(ctx context.Context, t *testctx.T) {
			run := base.With(daggerExec(append([]string{"--env=dev"}, cmd...)...))
			out, err := run.Stdout(ctx)
			require.NoError(t, err)
			logs, err := run.Stderr(ctx)
			require.NoError(t, err)
			if cmd[0] == "call" {
				require.Equal(t, "aa", strings.TrimSpace(out), logs)
			}
			require.Equal(t, 3, strings.Count(logs, "deprecated DAG link"), logs)
			for _, line := range []int{6, 8, 10} {
				require.Contains(t, logs, fmt.Sprintf("dagger.toml:%d: deprecated DAG link", line))
			}
			require.Equal(t, 3, strings.Count(logs, "dag://#Provider.first"), logs)
			require.Equal(t, 1, strings.Count(logs, "dag://#Provider.second"), logs)
		})
	}
}

func (ArtifactsSuite) TestSettingWarningEnvironments(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c).WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
settings.label = "base"
[modules.consumer]
source = "./consumer"
settings.input = "dag://provider/marker"
[env.dev.modules.provider.settings]
label = "dev"
[env.dev.modules.consumer.settings]
input = "dag://provider/marker"
`)
	// Both settings have the same link. Read them in one client so that
	// deduplication by link or by module key would hide one warning.
	const sel = `resolve(value: "dag://#Consumer.base") { container { file(path: "/marker") { contents } } }`
	run := nativeWorkspaceBase(t, c).WithDirectory(".", source).
		With(daggerQuery(`{ host { directory(path: ".") { asWorkspace {
			%s
			withConfigEnvironment(name: "dev") { %s }
		} } } }`, sel, sel))
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "base:original")
	require.Contains(t, out, "dev:original")
	logs, err := run.Stderr(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(logs, "deprecated DAG link"), logs)
	require.Contains(t, logs, "dagger.toml:7: deprecated DAG link")
	require.Contains(t, logs, "dagger.toml:11: deprecated DAG link")
}

func (ArtifactsSuite) TestPersonalSettingWarning(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSourceWithInput(c, "dag://provider/marker")).
		WithExec([]string{"git", "remote", "add", "origin", "https://github.com/acme/user-config-test.git"}).
		WithEnvVariable("DAGGER_CONFIG", "/cfg/config.toml")
	for _, link := range []string{"dag://provider/marker", "dag://provider:marker"} {
		t.Run(link, func(ctx context.Context, t *testctx.T) {
			run := base.WithNewFile("/cfg/config.toml", `[workspaces."github.com/acme/user-config-test".env.personal.modules.consumer.settings]
input = "`+link+`"
`).With(daggerExec("--env=personal", "call", "consumer", "base", "file", "--path=/marker", "contents"))
			out, err := run.Stdout(ctx)
			require.NoError(t, err)
			logs, err := run.Stderr(ctx)
			require.NoError(t, err)
			require.Contains(t, out, "configured:original")
			require.Contains(t, logs, "user config: env.personal.modules.consumer.settings.input: deprecated DAG link")
			require.NotContains(t, logs, "dagger.toml:7: deprecated DAG link")
		})
	}
}

func (ArtifactsSuite) TestSettingWarningClients(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSourceWithInput(c, "dag://provider/marker"))
	for _, alias := range []string{"first", "second"} {
		run := base.With(daggerQuery(`{host { directory(path: ".") { asWorkspace { %s: resolve(value: "dag://#Consumer.base") { container { file(path: "/marker") { contents } } } } } } }`, alias))
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		logs, err := run.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "configured:original")
		require.Contains(t, logs, "dag://#Provider.marker", alias+" "+logs)
	}
}

// The CLI in the container reads a live workspace owned by its parent.
// Its own selected environment must not change the source of the warning.
func (ArtifactsSuite) TestInheritedSettingWarning(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	src := artifactSource(connect(ctx, t)).WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
settings.label = "owner"
[modules.consumer]
source = "./consumer"
settings.input = "dag://provider/marker"
[env.nested.modules.consumer.settings]
input = "dag://provider/marker"
`)
	_, err := src.Export(ctx, dir)
	require.NoError(t, err)
	initGitRepo(ctx, t, dir)
	owner := connect(ctx, t, dagger.WithWorkdir(dir), dagger.WithLoadWorkspaceModules())
	id, err := core.NewQuery(owner).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)
	// Make the owner's local module sources available at their absolute
	// paths. The CLI has a separate workspace in its working directory.
	run := nativeWorkspaceBase(t, owner).
		WithDirectory(dir, core.NewQuery(owner).Host().Directory(dir)).
		WithNewFile("dagger.toml", "[modules]\n[env.nested]\n").
		WithExec([]string{"dagger", "--env=nested", "query"}, core.ContainerWithExecOpts{
			Stdin: fmt.Sprintf(`{ node(id: %q) { ... on Workspace {
  resolve(value: "dag://#Consumer.base") { container { file(path: "/marker") { contents } } }
} } }`, id),
		})
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "owner:original")
	logs, err := run.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, logs, "dagger.toml:7: deprecated DAG link")
	require.Contains(t, logs, `Use "dag://#Provider.marker"`)
}

func (ArtifactsSuite) TestContainerFilterIncludesNewArtifacts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c)
	for _, extra := range []bool{false, true} {
		src := artifactSource(c)
		want := "dag://#Consumer.base\ndag://#Provider.base\ndag://#Provider.broken\n"
		if extra {
			src = src.WithNewFile("consumer/main.dang", `type Consumer {
  pub input: File!
  pub base: Container! { container.withFile("/marker", input) }
  pub added: Container! { container }
}`)
			want = "dag://#Consumer.added\n" + want
		}
		run := base.WithDirectory(".", src).With(daggerExec("list", "-a", "-f=link", "dag+container://"))
		out, err := run.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, want, out)
		logs, err := run.Stderr(ctx)
		require.NoError(t, err)
		require.NotContains(t, logs, "deprecated DAG link")
	}
}

func (ArtifactsSuite) TestMetadataAndFilters(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    types { name } uri
    containers: filterTypes(types: ["Container"]) { types { name } uri items { path dimensionKeys { dimension key } uri } }
    nested: filterPath(path: ["docs", "source"]) { uri items { uri typeName dimensionKeys { dimension key } } }
    sibling: filterPath(path: ["other-docs", "source"]) { items { uri } }
    optional: filterPath(path: ["optional-docs", "source"]) { items { uri } }
    list: filterPath(path: ["doc-list", "source"]) { items { uri } }
    cycle: filterPath(path: ["docs", "again", "source"]) { items { uri } }
    noType: filterTypes(types: []) { types { name } uri items { uri } }
    unknown: filterTypes(types: ["Unknown"]) { items { uri } }
    noDimension: filterDimensions(dimensions: ["missing"]) { uri items { uri } }
    noKey: filterDimensionKeys(dimension: "missing", keys: ["anything"]) { uri items { uri } }
    exact: filterPath(path: ["b*"]) { items { uri } }
    colon: filterPath(path: ["docs:source"]) { items { uri } }
    slash: filterPath(path: ["docs/source"]) { items { uri } }
    order: filterPath(path: ["source", "docs"]) { items { uri } }
    prefix: filterPath(path: ["docs"]) { items { uri } }
    first: filterTypes(types: ["Container", "Directory"]) { filterPath(path: ["base"]) { uri items { uri } } }
    second: filterPath(path: ["base"]) { filterTypes(types: ["Container", "Directory"]) { uri items { uri } } }
    contradiction: filterTypes(types: ["Container"]) { filterTypes(types: ["Directory"]) { uri items { uri } } }
    dimensions
    dimensionKeys(dimension: "missing")
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{
  "types":[{"name":"Artifact"},{"name":"Artifacts"},{"name":"Container"},{"name":"Directory"},{"name":"File"},{"name":"ProviderDocs"}],
  "uri":"dag://",
  "containers":{"types":[{"name":"Container"}],"uri":"dag+container://","items":[
    {"path":["base"],"dimensionKeys":[],"uri":"dag://#Provider.base"},
    {"path":["broken"],"dimensionKeys":[],"uri":"dag://#Provider.broken"},
    {"path":["consumer","base"],"dimensionKeys":[],"uri":"dag://#Consumer.base"}
  ]},
  "nested":{"uri":"dag://docs/source","items":[{"uri":"dag://#Provider.docs.source","typeName":"Directory","dimensionKeys":[]}]},
  "sibling":{"items":[{"uri":"dag://#Provider.otherDocs.source"}]},
  "optional":{"items":[]},"list":{"items":[]},"cycle":{"items":[]},
  "noType":{"types":[],"uri":"dag://{}","items":[]},"unknown":{"items":[]},
  "noDimension":{"uri":"dag://?missing","items":[]},"noKey":{"uri":"dag://?missing=anything","items":[]},
  "exact":{"items":[]},"colon":{"items":[]},"slash":{"items":[]},"order":{"items":[]},"prefix":{"items":[{"uri":"dag://#Provider.docs"}]},
  "first":{"filterPath":{"uri":"dag+container+directory://base","items":[{"uri":"dag://#Provider.base"}]}},
  "second":{"filterTypes":{"uri":"dag+container+directory://base","items":[{"uri":"dag://#Provider.base"}]}},
  "contradiction":{"filterTypes":{"uri":"dag://{}","items":[]}},"dimensions":[],"dimensionKeys":[]
}}}`, string(*got))
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterPath(path: ["absent"]) { one { uri } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, "no artifact matches dag://{}")
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterTypes(types: ["Container"]) { one { uri } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, "dag+container:// matches 3 artifacts:\ndag://#Provider.base\ndag://#Provider.broken\ndag://#Consumer.base")
}

func (ArtifactsSuite) TestURI(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    docs: filterUri(uri: "dag+provider-docs://#Provider.docs.again") { one { uri } }
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{
  "docs":{"one":{"uri":"dag://#Provider.docs.again"}}
}}}`, string(*got))

	replayed, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    filterUri(uri: "dag://base?type:Container=/base") { one { uri } }
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{"filterUri":{"one":{"uri":"dag://#Provider.base"}}}}}`, string(*replayed))
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterPath(path: ["base"]) { one { uri(absolute: true) } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, "no Git address")
}

func (ArtifactsSuite) TestAbsoluteURI(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c)
	provider, err := source.File("provider/main.dang").Contents(ctx)
	require.NoError(t, err)
	source = source.WithNewFile("provider/main.dang", strings.Replace(provider, "pub label:", `pub verify: Void @check { null }
  pub generate(ws: Workspace!): Changeset! @generate { ws.changes(ws) }
  pub web: Service! @up { container.from("nginx:alpine").asService }
  pub assistant(base: LLM!): LLM! @agent { base }
  pub label:`, 1))
	ref := workspaceSelectionRemoteRef(ctx, t, c, source)
	base := nativeWorkspaceBase(t, c)
	out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  artifacts { filterPath(path: ["base"]) { one { uri(absolute: true) } } }
} }`, "-W", ref, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	var got struct {
		CurrentWorkspace struct {
			Artifacts struct {
				FilterPath struct{ One struct{ URI string } }
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	uri := got.CurrentWorkspace.Artifacts.FilterPath.One.URI
	// http://<host>/repo.git@main becomes <host>/repo at the resolved commit.
	host := strings.TrimSuffix(strings.TrimPrefix(ref, "http://"), "/repo.git@main")
	require.Regexp(t, regexp.MustCompile(`^dag://`+regexp.QuoteMeta(host)+`/repo@[0-9a-f]{40}#Provider\.base$`), uri)

	out, err = base.With(workspaceSelectionDaggerExec("list", "-a", "-f=link", "dag://"+ref+":base")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#Provider.base\n", out)
	out, err = base.With(workspaceSelectionDaggerExec("check", "-l", "-f=cli", "dag://"+ref+":verify")).Stdout(ctx)
	require.NoError(t, err)
	// The provider's generate/stale check remains in the full workspace schema.
	require.Equal(t, "dagger check -W "+ref+" 'dag://#Provider.verify'\n", out)

	_, err = base.WithExec([]string{"sh", "-c", out}).Sync(ctx)
	require.NoError(t, err)
	for _, typ := range []string{"Expertise", "expertise"} {
		out, err := base.With(workspaceSelectionDaggerExec("-W", ref, "list", "-a", "-f=link", "--type", typ)).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "dag://#Provider.assistant\n", out)
	}

	for _, tc := range []struct {
		args  []string
		links []string
		paths [][]string
	}{
		{[]string{"list", "-a", "-f=link", "base"}, []string{"dag://#Provider.base"}, [][]string{{"base"}}},
		{[]string{"check", "-l", "-f=link", "verify"}, []string{"dag://#Provider.verify"}, [][]string{{"verify"}}},
		{[]string{"generate", "-l", "-f=link", "generate"}, []string{"dag://#Provider.generate"}, [][]string{{"generate"}}},
		{[]string{"start", "-l", "-f=link", "web"}, []string{"dag://#Provider.web"}, [][]string{{"web"}}},
		{[]string{"agent", "-l", "-f=link", "assistant"}, []string{"dag://#Provider.assistant"}, [][]string{{"assistant"}}},
		{[]string{"shell", "-l", "-f=link", "base"}, []string{"dag://#Provider.base"}, [][]string{{"base"}}},
		{[]string{"list", "containers", "-f=link"}, []string{"dag://#Consumer.base", "dag://#Provider.base", "dag://#Provider.broken"}, [][]string{{"consumer", "base"}, {"base"}, {"broken"}}},
	} {
		for _, flag := range []string{"--absolute", "--abs"} {
			t.Run(strings.Join(tc.args, " ")+" "+flag, func(ctx context.Context, t *testctx.T) {
				args := append([]string{"-W", ref}, tc.args...)
				args = append(args, flag)
				out, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
				require.NoError(t, err)
				source, err := dagaddress.Parse(uri)
				require.NoError(t, err)
				var want []string
				for _, link := range tc.links {
					address, err := dagaddress.Parse(link)
					require.NoError(t, err)
					address.Absolute, address.Workspace, address.Version = true, source.Workspace, source.Version
					want = append(want, address.String())
				}
				require.Equal(t, strings.Join(want, "\n")+"\n", out)

				for i, link := range want {
					replayed, err := base.With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{ currentWorkspace {
  artifacts { filterUri(uri: %q) { one { path } } }
} }`, link), "-W", ref, "-m", "core")).Stdout(ctx)
					require.NoError(t, err, link)
					path, err := json.Marshal(tc.paths[i])
					require.NoError(t, err)
					require.JSONEq(t, fmt.Sprintf(`{"currentWorkspace":{"artifacts":{"filterUri":{"one":{"path":%s}}}}}`, path), replayed)
				}
			})
		}
	}

	// The current workspace's own absolute address is accepted; any other is reserved.
	out, err = base.With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{ currentWorkspace {
  artifacts { filterUri(uri: %q) { items { uri } } }
  resolve(value: %q) { container { file(path: "/marker") { contents } } }
} }`, uri, uri), "-W", ref, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{
  "artifacts":{"filterUri":{"items":[{"uri":"dag://#Provider.base"}]}},
  "resolve":{"container":{"file":{"contents":"configured:original"}}}
}}`, out)
	_, err = base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  artifacts { filterUri(uri: "dag://github.com/dagger/dagger@main:base") { items { uri } } }
} }`, "-W", ref, "-m", "core")).Stdout(ctx)
	requireErrOut(t, err, "address selects another workspace; filters cannot change workspace: dag://github.com/dagger/dagger@main:base")
	for _, address := range []string{uri, "dag://github.com/acme/other@main:base"} {
		out, err := base.With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{ currentWorkspace {
  artifacts { filterTypes(types: []) {
    filterUri(uri: %q) { items { uri } }
    withoutUri(uri: %q) { items { uri } }
  } }
} }`, address, address), "-W", ref, "-m", "core")).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterTypes":{
  "filterUri":{"items":[]},"withoutUri":{"items":[]}
}}}}`, out)
	}
}

func (ArtifactsSuite) TestFilterURI(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	for _, tc := range []struct {
		uri  string
		want []string
	}{
		{"base", []string{"dag://#Provider.base"}},
		{"dag://base", []string{"dag://#Provider.base"}},
		{"provider/base", []string{"dag://#Provider.base"}},
		{"provider:base", []string{"dag://#Provider.base"}},
		{"dag://provider:docs:source", []string{"dag://#Provider.docs.source"}},
		{"docs", []string{"dag://#Provider.docs"}},
		{"docs/**", []string{"dag://#Provider.docs", "dag://#Provider.docs.again", "dag://#Provider.docs.source"}},
		{"**/source", []string{"dag://#Provider.docs.source", "dag://#Provider.otherDocs.source"}},
		{"{base,consumer/base}", []string{"dag://#Provider.base", "dag://#Consumer.base"}},
		{"dag+container://", []string{"dag://#Provider.base", "dag://#Provider.broken", "dag://#Consumer.base"}},
		{"dag+container+file://consumer/**", []string{"dag://#Consumer.base", "dag://#Consumer.input"}},
		{"dag://?module=provider&name=base", []string{"dag://#Provider.base"}},
		{"dag+container://?module=consumer", []string{"dag://#Consumer.base"}},
		{"dag://?name=otherDocs.source", []string{"dag://#Provider.otherDocs.source"}},
		{"dag+directory://base", nil},
		{"dag://base?missing=anything", nil},
		{"dag://?missing", nil},
		{"dag://", nil}, // all artifacts; checked by count below
	} {
		t.Run(tc.uri, func(ctx context.Context, t *testctx.T) {
			res, err := testutil.QueryWithClient[struct {
				Node struct {
					Artifacts struct {
						FilterURI struct{ Items []struct{ URI string } }
					}
				}
			}](c, t, `query($ws: ID!, $uri: String!) {
  node(id: $ws) { ... on Workspace { artifacts { filterUri(uri: $uri) { items { uri } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "uri": tc.uri}})
			require.NoError(t, err)
			var got []string
			for _, item := range res.Node.Artifacts.FilterURI.Items {
				got = append(got, item.URI)
			}
			if tc.uri == "dag://" {
				require.Len(t, got, 13)
				return
			}
			require.Equal(t, tc.want, got)
		})
	}
	for _, tc := range []struct{ uri, want string }{
		{"dag://github.com/dagger/dagger@main:base", "address selects another workspace; filters cannot change workspace: dag://github.com/dagger/dagger@main:base"},
		{"https://github.com/dagger/dagger", "not a DAG address"},
		{"dag://github.com/dagger/dagger@main", "tree addresses are not supported"},
	} {
		_, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $uri: String!) {
  node(id: $ws) { ... on Workspace { artifacts { filterUri(uri: $uri) { items { uri } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "uri": tc.uri}})
		require.ErrorContains(t, err, tc.want)
	}
}

// failedModuleWorkspace has a loaded module with expertise and two modules
// that fail to load, one named in snake case.
func failedModuleWorkspace(c *dagger.Client) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.good]\nsource = \"./good\"\n[modules.staff]\nsource = \"./staff\"\n[modules.my_mod]\nsource = \"./my_mod\"\n").
		WithNewFile("good/dagger-module.toml", "name = \"good\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("good/main.dang", "type Good {\n  pub helper(base: LLM!): LLM! @agent { base }\n}\n").
		WithNewFile("staff/dagger-module.toml", "name = \"staff\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("staff/main.dang", "invalid source").
		WithNewFile("my_mod/dagger-module.toml", "name = \"my_mod\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("my_mod/main.dang", "invalid source")
}

// A module that failed to load keeps its load failure when the module could
// hold what an address selects, so a lookup reports the failure instead of
// finding nothing.
func (ArtifactsSuite) TestFilterURIUnderFailedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := failedModuleWorkspace(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    path: filterUri(uri: "dag://staff/worker") { items { uri } }
    glob: filterUri(uri: "dag://**?expertise=staff/worker") { uri items { uri } }
    braces: filterUri(uri: "dag://{staff,good}/worker") { items { uri } }
    typeKey: filterUri(uri: "dag://?expertise=staff/worker") { items { uri } }
    typed: filterUri(uri: "dag+expertise://?expertise=staff/worker") { items { uri } }
    item: filterUri(uri: "dag://staff/members/worker?staff-member=chief") { items { uri } }
    keyOnly: filterUri(uri: "dag://?staff-member=chief") { items { uri } }
    snakeCase: filterUri(uri: "dag://my_mod/worker") { items { uri } }
    moduleKey: filterUri(uri: "dag://?module=my_mod") { items { uri } }
    otherModule: filterUri(uri: "dag://staff/worker?module=good") { items { uri } }
    otherKey: filterUri(uri: "dag://staff/worker?expertise=good/helper") { items { uri } }
    emptyChain: filterUri(uri: "dag://?expertise=staff/worker") { filterUri(uri: "dag://?expertise=staff/other") { uri items { uri } } }
    loaded: filterUri(uri: "dag://?expertise=good/helper") { items { uri } }
    loadedMatrix: filterUri(uri: "dag://#Good.helper") { items { uri } }
    failedInstall: filterUri(uri: "dag://#Good.helper&module=staff") { items { uri } }
    missingMatrix: filterUri(uri: "dag://#Unknown.helper&module=staff") { items { uri } }
    missing: filterUri(uri: "dag://?expertise=gone/worker") { items { uri } asExpertise { __typename } }
    withoutModule: withoutUri(uri: "dag://staff/**") { items { uri } }
    withoutModuleKey: withoutUri(uri: "dag://?module=my-mod") { items { uri } }
    withoutOne: withoutUri(uri: "dag://?expertise=staff/worker") { items { uri } }
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{
  "path":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "glob":{"uri":"dag://**?type:Expertise=staff/worker","items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "braces":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "typeKey":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "typed":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "item":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "keyOnly":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "snakeCase":{"items":[{"uri":"dag://my-mod/load?type:Check=/my-mod/load"}]},
  "moduleKey":{"items":[{"uri":"dag://my-mod/load?type:Check=/my-mod/load"}]},
  "otherModule":{"items":[]},
  "otherKey":{"items":[]},
  "emptyChain":{"filterUri":{"uri":"dag://{}","items":[]}},
  "loaded":{"items":[{"uri":"dag://#Good.helper"}]},
  "loadedMatrix":{"items":[{"uri":"dag://#Good.helper"}]},
  "failedInstall":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "missingMatrix":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "missing":{"items":[],"asExpertise":[]},
  "withoutModule":{"items":[{"uri":"dag://#Good.helper"},{"uri":"dag://my-mod/load?type:Check=/my-mod/load"}]},
  "withoutModuleKey":{"items":[{"uri":"dag://#Good.helper"},{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "withoutOne":{"items":[{"uri":"dag://#Good.helper"},{"uri":"dag://my-mod/load?type:Check=/my-mod/load"},{"uri":"dag://staff/load?type:Check=/staff/load"}]}
}}}`, string(*got))
	// Converting the selection reports the load failure.
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterUri(uri: "dag://?expertise=staff/worker") { asExpertise { __typename } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, `module "staff"`)
	// Resolving an address under the failed module names the failure.
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { resolve(value: "dag://staff/worker") { container { id } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, `no artifact matches; module "staff" failed to load`)

	// A failed workspace main's shorthand paths start with any name but another
	// module's.
	mainID, err := failedModuleWorkspace(c).
		WithNewFile("dagger.toml", "[modules.good]\nsource = \"./good\"\n[modules.staff]\nsource = \"./staff\"\nmain = true\n").
		AsWorkspace().ID(ctx)
	require.NoError(t, err)
	got, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    shorthand: filterUri(uri: "dag://worker") { items { uri } }
    other: filterUri(uri: "dag://good/helper") { items { uri } }
  }
  narrowed: artifacts(include: ["worker"]) {
    other: filterUri(uri: "dag://good/helper") { items { uri } }
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": mainID}})
	require.NoError(t, err)
	// Narrowing module loading does not make another module's address look
	// like a shorthand path.
	require.JSONEq(t, `{"node":{"artifacts":{
  "shorthand":{"items":[{"uri":"dag://staff/load?type:Check=/staff/load"}]},
  "other":{"items":[{"uri":"dag://#Good.helper"}]}
},"narrowed":{"other":{"items":[]}}}}`, string(*got))
}

func (ArtifactsSuite) TestArtifactWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.binder]\nsource = \"./binder\"\n").
		WithNewFile("binder/dagger-module.toml", "name = \"binder\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("binder/main.dang", `type Binder {
  pub docs: Directory! { directory.withNewFile("readme", "docs") }
  pub bound: Artifacts! { llm.withTools(currentNode).artifacts }
}`)
	const query = `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts {
    docs: filterUri(uri: "dag://binder/docs") { one { workspace { file(path: "marker.txt") { contents } } } }
    bound: filterUri(uri: "dag://binder/bound") { one { value { ... on Artifacts {
      filterUri(uri: "dag://binder/docs") { one { uri workspace { id } } }
    } } } }
  } } }
}`
	// Each artifact returns the workspace that discovered it.
	for _, marker := range []string{"first", "second"} {
		wsID, err := source.WithNewFile("marker.txt", marker).AsWorkspace().ID(ctx)
		require.NoError(t, err)
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, query, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
		require.NoError(t, err)
		// A bound tool object's artifact has no workspace of its own.
		require.JSONEq(t, `{"node":{"artifacts":{
  "docs":{"one":{"workspace":{"file":{"contents":"`+marker+`"}}}},
  "bound":{"one":{"value":{"filterUri":{"one":{"uri":"dag://#Binder.docs","workspace":null}}}}}
}}}`, string(*got))
	}
}

func (ArtifactsSuite) TestSelectorRoundTrip(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	type identity struct {
		Path          []string
		DimensionKeys []struct{ Dimension, Key string }
	}
	const sel = "{ selector: uri items { path dimensionKeys { dimension key } } }"
	for _, tc := range []struct {
		selection string
		uri       string
	}{
		{`artifacts ` + sel, "dag://"},
		{`artifacts(include: ["docs"]) ` + sel, "dag://docs/**"},
		{`artifacts(include: ["docs", "provider:base"]) ` + sel, "dag://{docs/**,provider/base/**}"},
		{`artifacts(include: ["**/source"]) ` + sel, "dag://**/source/**"},
		{`artifacts(include: ["d*"]) ` + sel, "dag://d*/**"},
		{`artifacts { filterTypes(types: ["Container", "Directory"]) ` + sel + ` }`, "dag+container+directory://"},
		{`artifacts { filterPath(path: ["docs", "source"]) ` + sel + ` }`, "dag://docs/source"},
		{`artifacts(include: ["docs"]) { filterPath(path: ["docs", "again"]) ` + sel + ` }`, "dag://docs/again"},
		{`artifacts(include: ["docs"]) { filterTypes(types: ["Directory"]) ` + sel + ` }`, "dag+directory://docs/**"},
		{`artifacts { filterUri(uri: "dag+container://consumer/**") ` + sel + ` }`, "dag+container://consumer/**"},
		{`artifacts { filterPath(path: ["base"]) { filterTypes(types: ["Directory"]) ` + sel + ` } }`, "dag+directory://base"},
		{`artifacts { filterTypes(types: []) ` + sel + ` }`, "dag://{}"},
		{`artifacts { filterPath(path: []) ` + sel + ` }`, "dag://{}"},
		{`artifacts { filterPath(path: ["docs", "Source"]) ` + sel + ` }`, "dag://{}"},
		{`artifacts { filterPath(path: ["docs", "*"]) ` + sel + ` }`, "dag://{}"},
		{`artifacts { filterUri(uri: "docs/**") { filterUri(uri: "consumer/**") ` + sel + ` } }`, "dag://{}"},
	} {
		t.Run(tc.uri, func(ctx context.Context, t *testctx.T) {
			got, err := testutil.QueryWithClient[json.RawMessage](c, t,
				`query($ws: ID!) { node(id: $ws) { ... on Workspace { `+tc.selection+` } } }`,
				&testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
			require.NoError(t, err)
			var selected struct {
				Selector string
				Items    []identity
			}
			var findSelection func(json.RawMessage) bool
			findSelection = func(data json.RawMessage) bool {
				var fields map[string]json.RawMessage
				if json.Unmarshal(data, &fields) != nil {
					return false
				}
				if _, ok := fields["selector"]; ok {
					require.NoError(t, json.Unmarshal(data, &selected))
					return true
				}
				for _, field := range fields {
					if findSelection(field) {
						return true
					}
				}
				return false
			}
			require.True(t, findSelection(*got))
			require.Equal(t, tc.uri, selected.Selector)

			again, err := testutil.QueryWithClient[struct {
				Node struct {
					Artifacts struct {
						FilterURI struct{ Items []identity }
					}
				}
			}](c, t, `query($ws: ID!, $uri: String!) {
  node(id: $ws) { ... on Workspace { artifacts { filterUri(uri: $uri) { items { path dimensionKeys { dimension key } } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "uri": selected.Selector}})
			require.NoError(t, err)
			require.Equal(t, selected.Items, again.Node.Artifacts.FilterURI.Items)
		})
	}
}

func (ArtifactsSuite) TestModuleObjects(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c)
	provider, err := source.File("provider/main.dang").Contents(ctx)
	require.NoError(t, err)
	source = source.WithNewFile("provider/main.dang", strings.Replace(provider, "pub label:", "pub instance: Provider! { self }\n  pub label:", 1))
	ws := source.AsWorkspace()
	for _, module := range []string{"provider", "consumer"} {
		items, err := ws.Artifacts().FilterPath([]string{module}).Items(ctx)
		require.NoError(t, err)
		require.Empty(t, items)
	}
	for _, tc := range []struct {
		path     []string
		typeName string
	}{
		{[]string{"instance"}, "Provider"},
		{[]string{"docs"}, "ProviderDocs"},
		{[]string{"docs", "again"}, "ProviderDocs"},
	} {
		artifact := ws.Artifacts().FilterPath(tc.path).One()
		id, err := artifact.ID(ctx)
		require.NoError(t, err)
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($id: ID!) {
  node(id: $id) { ... on Artifact { value { __typename id } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"id": id}})
		require.NoError(t, err)
		require.Contains(t, string(*got), `"__typename":"`+tc.typeName+`"`)
	}
}

func (ArtifactsSuite) TestValueAfterDiscoveringSessionEnds(ctx context.Context, t *testctx.T) {
	// Discovery caches the module tree with the server that discovered it.
	// Another session that adopts the cached artifact must still evaluate it
	// after the discovering session released its results.
	discoverer := connect(ctx, t)
	wsID, err := artifactSource(discoverer).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	discovered, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				FilterPath struct{ One struct{ ID core.ID } }
			}
		}
	}](discoverer, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { filterPath(path: ["base"]) { one { id } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	artifactID := discovered.Node.Artifacts.FilterPath.One.ID

	consumer := connect(ctx, t)
	got, err := testutil.QueryWithClient[json.RawMessage](consumer, t, `query($id: ID!) {
  node(id: $id) { ... on Artifact { uri } }
}`, &testutil.QueryOptions{Variables: map[string]any{"id": artifactID}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"uri":"dag://#Provider.base"}}`, string(*got))
	require.NoError(t, discoverer.Close())

	got, err = testutil.QueryWithClient[json.RawMessage](consumer, t, `query($id: ID!) {
  node(id: $id) { ... on Artifact { value { ... on Container { file(path: "/marker") { contents } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"id": artifactID}})
	require.NoError(t, err)
	require.Contains(t, string(*got), "configured:original")
}

func (ArtifactsSuite) TestInclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := artifactSource(c).AsWorkspace()
	for _, tc := range []struct {
		patterns []string
		want     []string
	}{
		{[]string{"docs"}, []string{"dag://#Provider.docs", "dag://#Provider.docs.again", "dag://#Provider.docs.source"}},
		{[]string{"provider/docs"}, []string{"dag://#Provider.docs", "dag://#Provider.docs.again", "dag://#Provider.docs.source"}},
		{[]string{"provider:docs"}, []string{"dag://#Provider.docs", "dag://#Provider.docs.again", "dag://#Provider.docs.source"}},
		{[]string{"**/source"}, []string{"dag://#Provider.docs.source", "dag://#Provider.otherDocs.source"}},
		{[]string{"**:source"}, []string{"dag://#Provider.docs.source", "dag://#Provider.otherDocs.source"}},
		{[]string{"base", "consumer/base"}, []string{"dag://#Provider.base", "dag://#Consumer.base"}},
	} {
		items, err := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: tc.patterns}).Items(ctx)
		require.NoError(t, err)
		got := []string{}
		for i := range items {
			uri, err := items[i].URI(ctx)
			require.NoError(t, err)
			got = append(got, uri)
		}
		require.Equal(t, tc.want, got)
	}
}

// An include selects what it selects of the whole workspace, whatever it is
// made of. A path can name an item of the workspace main, here docs/source of
// provider, whose first segment is another install, docs: the main's paths do
// not begin with its name, so the discovery cannot leave the main out because
// the include names another install.
func (ArtifactsSuite) TestMixedPathAndMatrixInclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c)
	config, err := source.File("dagger.toml").Contents(ctx)
	require.NoError(t, err)
	ws := source.
		WithNewFile("dagger.toml", config+"[modules.docs]\nsource = \"./docs\"\n").
		WithNewFile("docs/dagger-module.toml", "name = \"docs\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("docs/main.dang", "type Docs {\n  pub verify: Void @check {\n    null\n  }\n}\n").
		AsWorkspace()
	uris := func(ctx context.Context, t *testctx.T, include ...string) []string {
		t.Helper()
		items, err := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: include}).Items(ctx)
		require.NoError(t, err)
		got := []string{}
		for i := range items {
			uri, err := items[i].URI(ctx)
			require.NoError(t, err)
			got = append(got, uri)
		}
		return got
	}

	t.Run("a path and a matrix", func(ctx context.Context, t *testctx.T) {
		require.ElementsMatch(t, []string{"dag://#Provider.docs.source", "dag://#Consumer.base"}, uris(ctx, t, "docs/source", "dag://#Consumer.base"))
	})
	t.Run("a path", func(ctx context.Context, t *testctx.T) {
		require.ElementsMatch(t, []string{"dag://#Provider.docs.source"}, uris(ctx, t, "docs/source"))
	})
	t.Run("a path that selects the install of the same name", func(ctx context.Context, t *testctx.T) {
		// docs:source names the docs install by its first segment, and the item of
		// the workspace main whose path is docs/source.
		require.ElementsMatch(t, []string{"dag://#Provider.docs.source"}, uris(ctx, t, "docs:source"))
		got := uris(ctx, t, "docs")
		require.Contains(t, got, "dag://#Provider.docs.source")
		require.Contains(t, got, "dag://#Docs.verify")
	})
}

func (ArtifactsSuite) TestWorkspaceBindingAndIDs(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, address := range []string{"base", "consumer/base"} {
		t.Run(address, func(ctx context.Context, t *testctx.T) {
			var ids []core.ID
			for _, contents := range []string{"first", "second"} {
				wsID, err := artifactSource(c).WithNewFile("marker.txt", contents).AsWorkspace().ID(ctx)
				require.NoError(t, err)
				res, err := testutil.QueryWithClient[struct {
					Node struct {
						Artifacts struct {
							Selected struct{ Items []struct{ ID core.ID } }
						}
					}
				}](c, t, `query($ws: ID!, $path: [String!]!) {
  node(id: $ws) { ... on Workspace { artifacts {
    selected: filterPath(path: $path) { items { id } }
  } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "path": strings.Split(address, "/")}})
				require.NoError(t, err)
				require.Len(t, res.Node.Artifacts.Selected.Items, 1)
				ids = append(ids, res.Node.Artifacts.Selected.Items[0].ID)
			}
			require.NotEqual(t, ids[0], ids[1])
			for _, i := range []int{0, 1, 0} {
				got, err := testutil.QueryWithClient[struct {
					Node struct {
						Value struct{ File struct{ Contents string } }
					}
				}](c, t, `query($id: ID!) {
  node(id: $id) { ... on Artifact { value { ... on Container { file(path: "/marker") { contents } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"id": ids[i]}})
				require.NoError(t, err)
				require.Equal(t, "configured:"+[]string{"first", "second"}[i], got.Node.Value.File.Contents)
			}
		})
	}
}

func (ArtifactsSuite) TestModuleBoundary(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSource(c))
	out, err := base.With(daggerCall("consumer", "selected", "one", "uri")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#Provider.base", strings.TrimSpace(out))
	out, err = base.With(daggerCall("consumer", "resolve", "--address=dag://provider/base", "container", "file", "--path=/marker", "contents")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "configured:original")
}

func (ArtifactsSuite) TestLegacyAddress(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithNewFile("dep/dagger.json", `{"name":"dep","sdk":"dang","engineVersion":"v0.21.5"}`).
		WithNewFile("dep/main.dang", `type Dep {
  pub base: Container! { container.withNewFile("/marker", "legacy") }
}`).
		WithNewFile("legacy/dagger.json", `{"name":"legacy","sdk":"dang","engineVersion":"v0.21.5",
"dependencies":[{"name":"dep","source":"../dep"}]}`).
		WithNewFile("legacy/main.dang", `type Legacy {
  pub base: Container! { address("dep:base").container }
  pub missingService: Service! { address("missing:serve").service }
}`)
	out, err := base.With(daggerCallAt("./legacy", "base", "file", "--path=/marker", "contents")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "legacy", strings.TrimSpace(out))

	out, err = base.With(daggerExecFail("call", "-m", "./legacy", "missing-service", "hostname")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, `no installed module matches "missing"`)
	require.NotContains(t, out, "run 'dagger list -a -f link'")
}

func (ArtifactsSuite) TestAddressHints(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := core.NewQuery(c).Directory().AsWorkspace()
	_, err := ws.Resolve("missing:serve").Service().ID(ctx)
	require.ErrorContains(t, err, "run 'dagger list -a -f link'")

	_, err = core.NewQuery(c).Address("missing:serve").Service().ID(ctx)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "run 'dagger list -a -f link'")
	require.NotContains(t, err.Error(), "no installed module matches")

	_, err = ws.Resolve("missing:workspace").Workspace().ID(ctx)
	require.ErrorContains(t, err, "must be a DAG address such as dag://#Provider.workspace")
}

func (ArtifactsSuite) TestWorkspaceHelpDiscoveryFailures(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).With(nonNestedDevEngine(c))
	for _, fixture := range []struct {
		name string
		ctr  *core.Container
		err  string
	}{
		{name: "engine unavailable", ctr: base.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "invalid://"), err: `no driver for scheme "invalid"`},
		{name: "invalid workspace", ctr: base.WithNewFile("dagger.toml", "[modules\n"), err: "parse dagger.toml"},
	} {
		t.Run(fixture.name, func(ctx context.Context, t *testctx.T) {
			for _, args := range [][]string{
				{"workspace"}, {"ws", "--help"}, {"ws", "-h"}, {"help", "workspace"},
				{"__complete", "ws", ""}, {"__completeNoDesc", "ws", ""},
			} {
				t.Run(strings.Join(args, " "), func(ctx context.Context, t *testctx.T) {
					out, err := fixture.ctr.With(daggerNonNestedExec(args...)).Stdout(ctx)
					require.NoError(t, err)
					if strings.HasPrefix(args[0], "__complete") {
						require.Contains(t, out, "config")
						require.Contains(t, out, "root")
					} else {
						require.Contains(t, out, "Inspect or configure your workspace.")
					}
				})
			}
			t.Run("shortcut keeps discovery error", func(ctx context.Context, t *testctx.T) {
				out, err := fixture.ctr.With(daggerNonNestedExecFail("list", "containers")).CombinedOutput(ctx)
				require.NoError(t, err, out)
				require.NotContains(t, out, "unknown command")
				require.Contains(t, out, fixture.err)
				require.NotContains(t, out, "Error: exit code")
			})
		})
	}
}

func (ArtifactsSuite) TestHelpProgress(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSource(c)).
		WithEnvVariable("DAGGER_PROGRESS", "report")
	for _, command := range []string{"check", "generate", "start", "shell", "agent", "list"} {
		t.Run(command, func(ctx context.Context, t *testctx.T) {
			action := "Load " + command + " filters"
			if command == "list" {
				action = "Load available types"
			}
			for _, mode := range []string{"default", "verbose", "silent"} {
				args := []string{command, "--help"}
				ctr := base
				switch mode {
				case "verbose":
					args = append([]string{"-v"}, args...)
				case "silent":
					if command == "list" {
						ctr = ctr.WithEnvVariable("DAGGER_SILENT", "true")
					} else {
						args = append([]string{"--silent"}, args...)
					}
				}
				result := ctr.With(daggerExec(args...))
				out, err := result.Stdout(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "USAGE")
				require.NotContains(t, out, action)
				progress, err := result.Stderr(ctx)
				require.NoError(t, err)
				if mode == "verbose" && command == "list" {
					require.Contains(t, progress, action)
				} else {
					require.NotContains(t, progress, action)
				}
			}
		})
	}
	t.Run("completion stays silent", func(ctx context.Context, t *testctx.T) {
		result := base.With(daggerExec("-v", "__complete", "check", ""))
		out, err := result.CombinedOutput(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "Load check filters")
	})
	t.Run("execution after discovery", func(ctx context.Context, t *testctx.T) {
		result := base.With(daggerExec("-v", "list", "containers", "--by-provider", "-f=link"))
		out, err := result.Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "dag://#Provider.base")
		progress, err := result.Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, progress, "Load available types")
		plain := ansi.Strip(progress)
		require.Equal(t, 1, strings.Count(plain, "✔ connect "), plain)
		// The listing's session connects, then discovers its types.
		require.Less(t, strings.Index(plain, "✔ connect "), strings.Index(plain, "✔ Load available types "), plain)
		require.NotContains(t, progress, "exporter is shutdown")
	})
}

// A legacy caller's generated SDK must retain a check's authored return type.
func (ArtifactsSuite) TestLegacyCheckDependency(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithNewFile("dep/dagger.json", `{"name":"dep","sdk":"dang","engineVersion":"v0.21.5"}`).
		WithNewFile("dep/main.dang", `type Dep {
  pub verify: Container! @check { container.from("alpine:3.22").withExec(["echo", "legacy check"]) }
}`).
		With(withLegacyGoModule(t, c, "legacy", "legacy", "v0.21.5")).
		WithNewFile("legacy/dagger.json", `{"name":"legacy","sdk":"go","source":".","engineVersion":"v0.21.5",
"dependencies":[{"name":"dep","source":"../dep"}]}`).
		WithNewFile("legacy/main.go", `package main
import "context"
type Legacy struct{}
func (*Legacy) Output(ctx context.Context) (string, error) {
 return dag.Dep().Verify().Stdout(ctx)
}`)
	out, err := base.With(daggerCallAt("./legacy", "output")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "legacy check", strings.TrimSpace(out))
}

func (ArtifactsSuite) TestExplicitMain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSource(c)).
		WithNewFile("extra/dagger-module.toml", "name = \"extra\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("extra/main.dang", `type Extra {
  pub base: Container! { container.withNewFile("/marker", "extra") }
}`)
	out, err := base.With(daggerQueryAt("./extra", `{ currentWorkspace {
  resolve(value: "dag://base") { container { file(path: "/marker") { contents } } }
} }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{"resolve":{"container":{"file":{"contents":"extra"}}}}}`, out)
}

func (ArtifactsSuite) TestCoreSelection(ctx context.Context, t *testctx.T) {
	for _, mode := range []string{"local", "remote"} {
		t.Run(mode, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			source := artifactSource(c)
			base := nativeWorkspaceBase(t, c)
			ref := "/work/selected"
			if mode == "remote" {
				ref = workspaceSelectionRemoteRef(ctx, t, c, source)
			} else {
				base = base.WithDirectory(ref, source)
			}
			out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  artifacts { filterTypes(types: ["Container", "Directory"]) { items { path } } }
  resolve(value: "dag://consumer/base") { container { file(path: "/marker") { contents } } }
} }`, "-W", ref, "-m", "core")).Stdout(ctx)
			require.NoError(t, err)
			require.JSONEq(t, `{"currentWorkspace":{
  "artifacts":{"filterTypes":{"items":[
    {"path":["base"]}, {"path":["broken"]}, {"path":["consumer","base"]},
    {"path":["docs","source"]}, {"path":["other-docs","source"]}
  ]}},
  "resolve":{"container":{"file":{"contents":"configured:original"}}}
}}`, out)
		})
	}
}

// Resolve the links printed by the CLI in the workspace that supplied them.
func listedItemPaths(ctx context.Context, t *testctx.T, ws *core.Workspace, output string) []string {
	t.Helper()
	var paths []string
	for _, link := range strings.Fields(output) {
		fields, err := ws.Artifacts().FilterURI(link).One().Path(ctx)
		require.NoError(t, err, link)
		paths = append(paths, strings.Join(fields, "/"))
	}
	return paths
}

func (ArtifactsSuite) TestArtifactsCLI(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory("/work/selected", artifactSource(c))
	t.Run("list and expanded list use the item link", func(ctx context.Context, t *testctx.T) {
		for _, flags := range [][]string{nil, {"-a"}} {
			args := append([]string{"-W", "/work/selected", "list", "containers", "-f=link", "dag://provider/base"}, flags...)
			out, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#Provider.base\n", out)
		}
	})
	t.Run("list descriptions", func(ctx context.Context, t *testctx.T) {
		source, err := base.File("/work/selected/provider/main.dang").Contents(ctx)
		require.NoError(t, err)
		source = strings.Replace(source, "  pub broken:", "  \"\"\"A container that must not run.\nMore details.\"\"\"\n  pub broken:", 1)
		out, err := base.WithNewFile("/work/selected/provider/main.dang", source).
			With(workspaceSelectionDaggerExec("-W", "/work/selected", "list", "-a", "broken", "broken", "-f=cli")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "dagger list -W /work/selected 'dag://#Provider.broken'   # A container that must not run.\n", out)
	})

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list", "-a", "--type", "Container"}, "dag://#Consumer.base\ndag://#Provider.base\ndag://#Provider.broken\n"},
		{[]string{"list", "-a", "--type", "container"}, "dag://#Consumer.base\ndag://#Provider.base\ndag://#Provider.broken\n"},
		{[]string{"list", "-a", "--type", "ProviderDocs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.otherDocs\ndag://#Provider.otherDocs.again\n"},
		{[]string{"list", "-a", "--type", "provider-docs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.otherDocs\ndag://#Provider.otherDocs.again\n"},
		{[]string{"list", "-a", "--type="}, ""},
		{[]string{"list", "-a", "--type=", "--type=container"}, "dag://#Consumer.base\ndag://#Provider.base\ndag://#Provider.broken\n"},
		{[]string{"list", "-a", "consumer", "--type", "Container", "--type", "File"}, "dag://#Consumer.base\ndag://#Consumer.input\n"},
		{[]string{"list", "-a", "consumer", "--type", "container", "--type", "File"}, "dag://#Consumer.base\ndag://#Consumer.input\n"},
		{[]string{"list", "-a", "docs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.docs.source\n"},
		{[]string{"list", "-a", "dag://docs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.docs.source\n"},
		{[]string{"list", "-a", "provider/docs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.docs.source\n"},
		{[]string{"list", "-a", "provider:docs"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.docs.source\n"},
		{[]string{"list", "-a", "**/source"}, "dag://#Provider.docs.source\ndag://#Provider.otherDocs.source\n"},
		{[]string{"list", "-a", "base", "consumer/base"}, "dag://#Consumer.base\ndag://#Provider.base\n"},
		{[]string{"list", "-a", "dag+container://consumer"}, "dag://#Consumer.base\n"},
		{[]string{"list", "-a", "dag://consumer?missing=anything"}, ""},
		{[]string{"list", "-a", "dag://?go-module=sdk/go"}, ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(ctx context.Context, t *testctx.T) {
			args := append([]string{"-W", "/work/selected"}, tc.args...)
			args = append(args, "-f=link")
			out, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, out)
		})
	}
	for _, args := range [][]string{
		{"list", "-a", "--does-not-exist=x"},
		{"list", "-a", "--does-not-exist=x", "--help"},
	} {
		t.Run(strings.Join(args, " "), func(ctx context.Context, t *testctx.T) {
			args := append([]string{"-W", "/work/selected"}, args...)
			_, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
			requireErrOut(t, err, "unknown flag: --does-not-exist")
		})
	}

	reserved := base.
		WithNewFile("/work/selected/dagger.toml", `[modules.provider]
source = "./provider"
main = true
`).
		WithNewFile("/work/selected/provider/main.dang", `type Provider {
  pub types: Directory! { directory }
}`)
	out, err := reserved.With(workspaceSelectionDaggerExec("-W", "/work/selected", "list", "-a", "types", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#Provider.types\n", out)

	out, err = reserved.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  artifacts { filterUri(uri: "dag+directory://") { one { dimensionKeys { dimension key } } } }
} }`, "-W", "/work/selected", "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterUri":{"one":{"dimensionKeys":[]}}}}}`, out)
}

func (ArtifactsSuite) TestCLIAddressSelections(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory("/work/selected", artifactSource(c))
	for _, tc := range []struct {
		args      []string
		want      string
		wantError bool
	}{
		{[]string{"list", "-a", "dag+container://docs", "dag+directory://consumer"}, "", true},
		{[]string{"list", "-a", "dag+directory://docs", "dag+container://consumer"}, "", true},
		{[]string{"list", "-a", "dag://docs?missing=value", "consumer/base"}, "", true},
		{[]string{"list", "-a", "docs", "docs/source"}, "dag://#Provider.docs\ndag://#Provider.docs.again\ndag://#Provider.docs.source\n", false},
		{[]string{"list", "-a", "dag+directory://docs", "dag+container://consumer", "--type", "Directory"}, "", true},
	} {
		t.Run(strings.Join(tc.args, " "), func(ctx context.Context, t *testctx.T) {
			args := append([]string{"-W", "/work/selected"}, tc.args...)
			args = append(args, "-f=link")
			out, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
			if tc.wantError {
				requireErrOut(t, err, "addresses with different filters require a union of workspace views")
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, out)
			}
		})
	}
}

func (ArtifactsSuite) TestCLIExcludedModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c).WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
settings.label = "configured"
[modules.invalid]
source = "./does-not-exist"
`)
	base := nativeWorkspaceBase(t, c).WithDirectory("/work/selected", source)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list", "-a", "provider/docs", "--type", "Directory"}, "dag://#Provider.docs.source\n"},
	} {
		t.Run(strings.Join(tc.args, " "), func(ctx context.Context, t *testctx.T) {
			args := append([]string{"-W", "/work/selected"}, tc.args...)
			args = append(args, "-f=link")
			out, err := base.With(workspaceSelectionDaggerExec(args...)).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, out)
		})
	}
	out, err := base.With(workspaceSelectionDaggerExec("__complete", "-W", "/work/selected", "list", "-a", "provider/docs", "--type", "Dir")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "Directory\n")
}

func (ArtifactsSuite) TestResolution(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	for _, address := range []string{"dag://base", "dag://provider/base", "dag://consumer/base", "dag://provider:base", "dag://consumer:base", "dag+container://base", "dag://#Provider.base", "dag://#Consumer.base"} {
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $address: String!) {
  node(id: $ws) { ... on Workspace { resolve(value: $address) { container { file(path: "/marker") { contents } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "address": address}})
		require.NoError(t, err, address)
		require.Contains(t, string(*got), "configured:original")
	}
	for _, address := range []string{"dag://docs/source", "dag://provider/docs/source", "dag://docs:source", "dag://provider:docs:source", "dag+directory://docs/source"} {
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $address: String!) {
  node(id: $ws) { ... on Workspace { resolve(value: $address) { directory { file(path: "readme") { contents } } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "address": address}})
		require.NoError(t, err, address)
		require.Contains(t, string(*got), `"contents":"docs"`)
	}
	for _, tc := range []struct{ address, want string }{
		{"dag://provider/", "no artifact matches"},
		{"dag://provider/missing", "no artifact matches"},
		{"dag://provider/docs/missing", "no artifact matches"},
		{"dag://provider/marker", "artifact is a File, not a Container"},
		{"dag://provider/needs-argument", "no artifact matches"},
		{"dag://provider:missing", "no artifact matches"},
		{"dag://broken", "artifact function was evaluated"},
		{"dag+container://docs/source", "no artifact matches"},
		{"dag+directory://docs/source", "artifact is a Directory, not a Container"},
		{"dag://**/source", "matches 2 artifacts:\ndag://#Provider.docs.source\ndag://#Provider.otherDocs.source"},
		{"dag://", "matches 13 artifacts:\n"},
		{"dag://github.com/dagger/dagger@main:base", "address selects another workspace; filters cannot change workspace"},
	} {
		_, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $address: String!) {
  node(id: $ws) { ... on Workspace { resolve(value: $address) { container { id } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "address": tc.address}})
		require.Error(t, err, tc.address)
		require.Contains(t, err.Error(), tc.want, tc.address)
		require.NotContains(t, err.Error(), "docker.io", tc.address)
	}
	// Without the scheme, a value keeps its external meaning.
	for _, image := range []string{alpineImage, "docker.io/library/" + alpineImage} {
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $image: String!) {
  node(id: $ws) { ... on Workspace { resolve(value: $image) { container { imageRef } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "image": image}})
		require.NoError(t, err)
		require.Contains(t, string(*got), "alpine")
	}
	for _, address := range []string{"base", "provider/base", "provider:base"} {
		_, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!, $address: String!) {
  node(id: $ws) { ... on Workspace { resolve(value: $address) { container { id } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "address": address}})
		require.Error(t, err, address)
		require.NotContains(t, err.Error(), "artifact", address)
	}
}

func (ArtifactsSuite) TestAddressIDs(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	var ids []core.ID
	for _, contents := range []string{"first", "second"} {
		wsID, err := artifactSource(c).WithNewFile("marker.txt", contents).AsWorkspace().ID(ctx)
		require.NoError(t, err)
		got, err := testutil.QueryWithClient[struct {
			Node struct{ Resolve struct{ ID core.ID } }
		}](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { resolve(value: "dag://consumer/base") { id } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
		require.NoError(t, err)
		ids = append(ids, got.Node.Resolve.ID)
	}
	require.NotEqual(t, ids[0], ids[1])
	for _, i := range []int{0, 1, 0} {
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($id: ID!) {
  node(id: $id) { ... on Address { container { file(path: "/marker") { contents } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"id": ids[i]}})
		require.NoError(t, err)
		require.Contains(t, string(*got), "configured:"+[]string{"first", "second"}[i])
	}
}

func (ArtifactsSuite) TestWorkspaceEdits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).WithDirectory(".", artifactSource(c))
	for _, query := range []string{
		`{ currentWorkspace { withNewFile(path: "marker.txt", contents: "edited") { artifacts { filterPath(path: ["base"]) { one { value { ... on Container { file(path: "/marker") { contents } } } } } } } } }`,
		`{ currentWorkspace { withNewFile(path: "marker.txt", contents: "edited") { resolve(value: "dag://consumer/base") { container { file(path: "/marker") { contents } } } } } }`,
	} {
		out, err := base.With(daggerQuery(query)).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "configured:edited")
	}
	config := `[modules.provider]
source = "./provider"
main = true
settings.label = "changed"
[modules.consumer]
source = "./consumer"
settings.input = "dag://provider:marker"
`
	out, err := base.With(daggerQuery(`{ currentWorkspace { withNewFile(path: "dagger.toml", contents: %q) {
  resolve(value: "dag://consumer/base") { container { file(path: "/marker") { contents } } }
} } }`, config)).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "changed:original")
	out, err = base.With(daggerQuery(`{ currentWorkspace { withNewFile(path: "dagger.toml", contents: "[modules]\n") {
  artifacts { items { uri } }
} } }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{"withNewFile":{"artifacts":{"items":[]}}}}`, out)
	// A module removed in the session that has listed the workspace's
	// artifacts is not in what is listed and resolved after.
	out, err = base.With(daggerQuery(`{ currentWorkspace {
  before: artifacts { filterUri(uri: "dag://consumer/base") { items { uri } } }
  withoutModule(name: "consumer") {
    removed: artifacts { filterUri(uri: "dag://consumer/base") { items { uri } } }
  }
} }`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"currentWorkspace":{
  "before":{"filterUri":{"items":[{"uri":"dag://#Consumer.base"}]}},
  "withoutModule":{"removed":{"filterUri":{"items":[]}}}
}}`, out)
	_, err = base.With(daggerQuery(`{ currentWorkspace {
  before: resolve(value: "dag://provider/base") { container { file(path: "/marker") { contents } } }
  withoutModule(name: "provider") {
    after: resolve(value: "dag://provider/base") { container { id } }
  }
} }`)).Stdout(ctx)
	requireErrOut(t, err, "no artifact matches")
	_, err = base.With(daggerQuery(`{ address(value: "provider/marker") { file { contents } } }`)).Stdout(ctx)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "artifact")
	_, err = base.With(daggerQuery(`{ address(value: "dag://provider/marker") { file { contents } } }`)).Stdout(ctx)
	requireErrOut(t, err, "a DAG address needs a workspace; use Workspace.resolve")
	// The git decoders must not read a DAG address as a local path on the
	// caller's host: path cleaning turns "dag://../.." into a traversal.
	_, err = base.With(daggerQuery(`{ address(value: "dag://../../../../../../..") { gitRepository { head { commit } } } }`)).Stdout(ctx)
	requireErrOut(t, err, "a DAG address needs a workspace; use Workspace.resolve")
	_, err = base.With(daggerQuery(`{ address(value: "dag+git-ref://../../../../../../..#main") { gitRef { commit } } }`)).Stdout(ctx)
	requireErrOut(t, err, "a DAG address needs a workspace; use Workspace.resolve")
}

func (ArtifactsSuite) TestAliasAndShorthandSetting(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).WithNewFile("dagger.toml", `[modules.provider]
source = "./provider"
main = true
settings.label = "configured"
[modules.alias]
source = "./provider"
settings.label = "aliased"
[modules.consumer]
source = "./consumer"
settings.input = "dag://marker"
`).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	for address, want := range map[string]string{"dag://alias/base": "aliased:original", "dag://consumer/base": "configured:original"} {
		got, err := testutil.QueryWithClient[json.RawMessage](c, t, fmt.Sprintf(`query($ws: ID!) {
  node(id: $ws) { ... on Workspace { resolve(value: %q) { container { file(path: "/marker") { contents } } } } }
}`, address), &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
		require.NoError(t, err)
		require.Contains(t, string(*got), want)
	}
}

func (ArtifactsSuite) TestAmbiguousMains(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	wsID, err := artifactSource(c).WithNewFile("dagger.toml", `[modules.first]
source = "./provider"
main = true
settings.label = "first"
[modules.second]
source = "./provider"
main = true
settings.label = "second"
`).AsWorkspace().ID(ctx)
	require.NoError(t, err)
	_, err = testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
  node(id: $ws) { ... on Workspace { artifacts { items { path } } } }
}`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.ErrorContains(t, err, "ambiguous artifact path")
}

func (ArtifactsSuite) TestCheckReturnTypes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name, returnType, body string
		invalid, fails         bool
	}{
		{name: "void", returnType: "Void", body: "null"},
		{name: "failed void", returnType: "Void", body: `raise "check failed"`, fails: true},
		{name: "string", returnType: "String!", body: `"ok"`, invalid: true},
		{name: "nullable string", returnType: "String", body: `"ok"`, invalid: true},
		{name: "null string", returnType: "String", body: "null", invalid: true},
		{name: "integer", returnType: "Int!", body: "42", invalid: true},
		{name: "boolean", returnType: "Boolean!", body: "true", invalid: true},
		{name: "object", returnType: "Container!", body: "container", invalid: true},
		{name: "string list", returnType: "[String!]!", body: `["ok"]`, invalid: true},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			src := core.NewQuery(c).Directory().WithNewFile("dagger.toml", `[modules.example]
source = "./example"
main = true
`).WithNewFile("example/dagger-module.toml", `name = "example"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).WithNewFile("example/main.dang", fmt.Sprintf("type Example { pub verify: %s @check { %s } }", tc.returnType, tc.body))
			checkArtifact := src.AsWorkspace().Artifacts().FilterDirectives([]string{"check"}).One()
			loadError, err := checkArtifact.LoadError(ctx)
			require.NoError(t, err)
			if tc.invalid {
				require.Contains(t, loadError, "must return Void")
				return
			}
			require.Empty(t, loadError)
			check := artifactValue[*core.Check](ctx, t, c, checkArtifact)
			pass, err := check.Pass(ctx)
			require.NoError(t, err)
			require.Equal(t, !tc.fails, pass)
			if tc.fails {
				checkErr, err := check.Error(ctx)
				require.NoError(t, err)
				require.NotNil(t, checkErr)
				message, err := checkErr.Message(ctx)
				require.NoError(t, err)
				require.Contains(t, message, "check failed")
			}
		})
	}
}

// A check that returns a CheckResult keeps its files whether it passes or
// fails, and 'dagger check -y' writes them.
func (ArtifactsSuite) TestCheckResult(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := func(version string) *core.Container {
		return nativeWorkspaceBase(t, c).
			WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\n").
			WithNewFile("probe/dagger-module.toml", "name = \"probe\"\n").
			WithNewFile("probe/dang.toml", "dang = \"2.5\"\n\n[imports.Dagger]\ndagger = \""+version+"\"\n").
			WithNewFile("probe/main.dang", `type Probe {
 let file(path: String!, content: String!): Changeset! { directory.withNewFile(path, content).changes(directory) }
 pub failing: CheckResult! @check {
   checkResult(exitCode: 3, message: "2 tests failed")
     .withChanges(file("reports/junit.xml", "junit"))
     .withChanges(file("fixed.txt", "fixed"))
 }
 pub unexplained: CheckResult! @check { checkResult(exitCode: 3) }
 pub passing: CheckResult! @check { checkResult(message: "12 tests\n3 suites").withChanges(file("reports/passing.xml", "passed")) }
}
`)
	}
	base := module("v1.0.1")

	t.Run("API", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerQuery(`{
	 currentWorkspace { artifacts { filterTypes(types: ["Check"]) { items { uri value { ... on Check {
	  pass error { message } changes { addedPaths }
	 } } } } } }
	}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"filterTypes":{"items":[
	 {"uri":"dag://#Probe.failing","value":{"pass":false,"error":{"message":"2 tests failed"},"changes":{"addedPaths":["fixed.txt","reports/","reports/junit.xml"]}}},
	 {"uri":"dag://#Probe.passing","value":{"pass":true,"error":null,"changes":{"addedPaths":["reports/","reports/passing.xml"]}}},
	 {"uri":"dag://#Probe.unexplained","value":{"pass":false,"error":{"message":"check failed with exit code 3"},"changes":null}}
	]}}}}`, out)
	})

	t.Run("apply", func(ctx context.Context, t *testctx.T) {
		// A generator's staleness check gives the changes of the generator.
		base := base.
			WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\n\n[modules.gen]\nsource = \"./gen\"\n").
			WithNewFile("gen/dagger-module.toml", "name = \"gen\"\n").
			WithNewFile("gen/dang.toml", "dang = \"2.5\"\n\n[imports.Dagger]\ndagger = \"v1.0.1\"\n").
			WithNewFile("gen/main.dang", `type Gen {
 pub code: Changeset! @generate { directory.withNewFile("generated.txt", "new").changes(directory) }
}
`).
			WithNewFile("sub/keep", "")
		for _, run := range []struct {
			dir       string
			args      []string
			generated string
		}{
			{".", []string{"check", "--auto-apply"}, "generated.txt"},
			// A generator's changes start at the current directory, those of a check at the root.
			{"sub", []string{"check", "-y"}, "sub/generated.txt"},
			{".", []string{"check", "-y", "--changed=probe", "--changed=gen"}, "generated.txt"},
		} {
			ran := base.WithWorkdir(run.dir).With(daggerExecFail(run.args...)).WithWorkdir("/work")
			for path, content := range map[string]string{
				"fixed.txt":           "fixed",
				"reports/junit.xml":   "junit",
				"reports/passing.xml": "passed",
				run.generated:         "new",
			} {
				actual, err := ran.File(path).Contents(ctx)
				require.NoError(t, err, "%v in %s", run.args, run.dir)
				require.Equal(t, content, actual)
			}
		}

		// A later run replaces the files of an earlier one.
		replaced, err := base.WithNewFile("reports/junit.xml", "old").With(daggerExecFail("check", "-y")).File("reports/junit.xml").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "junit", replaced)

		skipped := base.With(daggerExecFail("check", "--progress=report"))
		out, err := skipped.CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "pass -y/--auto-apply to write them")
		exists, err := skipped.Exists(ctx, "reports")
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("message", func(ctx context.Context, t *testctx.T) {
		// The second run reuses the result of the first.
		once := base.With(daggerExecFail("check", "probe/passing", "probe/failing", "--progress=report"))
		for _, ran := range []*core.Container{once, once.WithEnvVariable("AGAIN", "1").With(daggerExecFail("check", "probe/passing", "probe/failing", "--progress=report"))} {
			out, err := ran.CombinedOutput(ctx)
			require.NoError(t, err)
			require.Regexp(t, `Probe\.passing .*OK\S*\n.* 12 tests\n.* 3 suites\n`, out)
			require.Contains(t, out, "2 tests failed")
		}

		// Displays that show logs, and not the report, have it too.
		plain, err := once.With(daggerExec("check", "probe/passing", "--progress=plain")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, plain, "12 tests")
	})

	t.Run("conflict", func(ctx context.Context, t *testctx.T) {
		ran := base.WithNewFile("probe/main.dang", `type Probe {
 let file(path: String!, content: String!): Changeset! { directory.withNewFile(path, content).changes(directory) }
 pub one: CheckResult! @check { checkResult.withChanges(file("junit.xml", "one")).withChanges(file("one.txt", "one")) }
 pub two: CheckResult! @check { checkResult.withChanges(file("junit.xml", "two")) }
}
`).With(daggerExecFail("check", "-y", "--progress=report"))
		out, err := ran.CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "some checks change the same files in different ways")
		require.Contains(t, out, "junit.xml: dag://#Probe.one, dag://#Probe.two")
		for _, path := range []string{"junit.xml", "one.txt"} {
			exists, err := ran.Exists(ctx, path)
			require.NoError(t, err)
			require.False(t, exists, path)
		}
	})

	t.Run("shared file", func(ctx context.Context, t *testctx.T) {
		// Equal files, and edits of different lines of one file, are no conflict.
		ran := base.WithNewFile("code.txt", "a\nb\nc\nd\ne\nf\ng\nh\n").WithNewFile("probe/main.dang", `type Probe {
 let edit(ws: Workspace!, content: String!): CheckResult! {
   let before = ws.directory("/", include: ["code.txt"])
   checkResult.withChanges(before.withNewFile("code.txt", content).withNewFile("same.txt", "same").changes(before))
 }
 pub first(ws: Workspace!): CheckResult! @check { edit(ws, "A\nb\nc\nd\ne\nf\ng\nh\n") }
 pub last(ws: Workspace!): CheckResult! @check { edit(ws, "a\nb\nc\nd\ne\nf\ng\nH\n") }
}
`).With(daggerExec("check", "-y"))
		code, err := ran.File("code.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "A\nb\nc\nd\ne\nf\ng\nH\n", code)
		same, err := ran.File("same.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "same", same)
	})

	t.Run("older module", func(ctx context.Context, t *testctx.T) {
		out, err := module("v1.0.0").With(daggerExecFail("check", "--progress=report")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `type "CheckResult" not found`)
	})
}

func (ArtifactsSuite) TestCheckProjection(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	src := core.NewQuery(c).Directory().WithNewFile("dagger.toml", `[modules.example]
source = "./example"
main = true
`).WithNewFile("example/dagger-module.toml", `name = "example"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).WithNewFile("example/main.dang", `type Example {
 pub passing: Void @check { null }
 pub failing: Void @check { raise "check failed" }
 """Generate clean files."""
 pub clean(ws: Workspace!): Changeset! @generate { ws.changes(ws) }
 """Regenerate dirty files:
More details."""
 pub dirty(ws: Workspace!): Changeset! @generate { ws.withNewFile("generated", "new").changes(ws) }
 pub broken: Container! { raise "metadata evaluated a leaf" }
 pub edit(ws: Workspace!): Changeset! { ws.withNewFile("edited", "new").changes(ws) }
 pub brokenEdit: Changeset! { raise "unmarked Changeset was evaluated" }
}`)
	wsID, err := src.AsWorkspace().ID(ctx)
	require.NoError(t, err)
	opts := &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}}
	// Staleness belongs to Generator. An ordinary Changeset has no stale check.
	unmarked, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
 node(id: $ws) { ... on Workspace { artifacts { filterUri(uri: "dag://{edit,broken-edit}/stale") {
 items { uri directives }
 } } } }
}`, opts)
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{"filterUri":{"items":[]}}}}`, string(*unmarked))

	metadata, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($ws: ID!) {
 node(id: $ws) { ... on Workspace { artifacts { filterDirectives(directives: ["check"]) { items { uri directives } } } } }
}`, opts)
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"artifacts":{"filterDirectives":{"items":[
 {"uri":"dag://#Example.clean.stale","directives":["check"]},
 {"uri":"dag://#Example.dirty.stale","directives":["check"]},
 {"uri":"dag://#Example.failing","directives":["check"]},
 {"uri":"dag://#Example.passing","directives":["check"]}
 ]}}}}`, string(*metadata))
	selected := core.Ref[*core.Workspace](core.NewQuery(c), wsID).Artifacts().FilterTypes([]string{"Check"})
	selectionID, err := selected.ID(ctx)
	require.NoError(t, err)
	opts = &testutil.QueryOptions{Variables: map[string]any{"selection": selectionID}}
	results, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($selection: ID!) {
 node(id: $selection) { ... on Artifacts {
 items { uri value { ... on Check { pass error { message } } } }
 } }
}`, opts)
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"items":[
 {"uri":"dag://#Example.clean.stale","value":{"pass":true,"error":null}},
 {"uri":"dag://#Example.dirty.stale","value":{"pass":false,"error":{"message":"generated files are not up to date"}}},
 {"uri":"dag://#Example.failing","value":{"pass":false,"error":{"message":"check failed"}}},
 {"uri":"dag://#Example.passing","value":{"pass":true,"error":null}}
 ]}}`, string(*results))
	checks, err := testutil.QueryWithClient[json.RawMessage](c, t, `query($selection: ID!) {
 node(id: $selection) { ... on Artifacts {
 asChecks { sync { pass error { message } } }
 } }
}`, opts)
	require.NoError(t, err)
	require.JSONEq(t, `{"node":{"asChecks":[
 {"sync":{"pass":true,"error":null}},
 {"sync":{"pass":false,"error":{"message":"generated files are not up to date"}}},
 {"sync":{"pass":false,"error":{"message":"check failed"}}},
 {"sync":{"pass":true,"error":null}}
 ]}}`, string(*checks))

	base := nativeWorkspaceBase(t, c).WithDirectory(".", src).With(nonNestedDevEngine(c))
	for _, command := range []string{"generate", "check"} {
		t.Run(command+" list", func(ctx context.Context, t *testctx.T) {
			out, err := base.With(daggerNonNestedExec(command, "-l", "-f=cli")).Stdout(ctx)
			require.NoError(t, err)
			require.Contains(t, out, "dag://#Example.clean")
			require.Contains(t, out, "dag://#Example.dirty")
			if command == "check" {
				require.Contains(t, out, `# staleness check: generate clean files`)
				require.Contains(t, out, `# staleness check: regenerate dirty files`)
			}
			require.NotContains(t, out, "edit")
		})
	}

	// Generator objects are lazy. Explicit generation executes the stored function.
	generators, err := core.Ref[*core.Workspace](core.NewQuery(c), wsID).Artifacts().FilterTypes([]string{"Generator"}).AsGenerators(ctx)
	require.NoError(t, err)
	require.Len(t, generators, 2)
	clean, err := generators[0].Stale().Pass(ctx)
	require.NoError(t, err)
	require.True(t, clean)
	_, err = base.With(daggerNonNestedExec("generate", "--generator=clean")).Sync(ctx)
	require.NoError(t, err)
	for _, flag := range []string{"", "--generated=true", "--generated=false"} {
		t.Run("check "+flag, func(ctx context.Context, t *testctx.T) {
			args := []string{"check", "--skip=failing", "--skip=dirty"}
			if flag != "" {
				args = append(args, flag)
			}
			out, err := base.With(daggerNonNestedExec(args...)).CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.NotContains(t, out, "edit")
		})
	}
}

func (ArtifactsSuite) TestCommandFilters(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	config := `check-generated = false
[modules.probe]
source = "./probe"
main = true
check.skip = ["skipped", "scan?"]
generate.skip = ["skipped-generate"]
up.skip = ["skipped-service", "skipped-unmarked-service"]
`
	source := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", config).
		WithNewFile("probe/dagger-module.toml", "name = \"probe\"\nengineVersion = \"latest\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("probe/main.dang", `type Probe {
 pub verify: Void @check { raise "must not run" }
 pub skipped: Void @check { raise "must not run" }
 pub scana: Void @check { raise "must not run" }
 pub scanb: Void @check { raise "must not run" }
 pub gen: Changeset! @generate { raise "must not run" }
 pub skippedGenerate: Changeset! @generate { raise "must not run" }
 pub edit: Changeset! { raise "must not run" }
 pub serve: Service! @up { raise "must not run" }
 pub skippedService: Service! @up { raise "must not run" }
 pub unmarkedService: Service! { raise "must not run" }
 pub skippedUnmarkedService: Service! { raise "must not run" }
 pub assistant(base: LLM!): LLM! @agent { raise "must not run" }
}`)
	all := source.AsWorkspace().Artifacts()
	id, err := all.ID(ctx)
	require.NoError(t, err)
	got, err := testutil.QueryWithClient[struct {
		Node map[string]struct{ Items []struct{ URI string } }
	}](c, t, `query($id: ID!) { node(id: $id) { ... on Artifacts {
 rawChecks: filterDirectives(directives: ["check"]) { items { uri } }
 rawGenerators: filterDirectives(directives: ["generate"]) { items { uri } }
 rawServices: filterDirectives(directives: ["up"]) { items { uri } }
 checkPaths: filterTypes(types: ["Check"]) { items { uri } }
 servicePaths: filterTypes(types: ["Service"]) { items { uri } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"id": id}})
	require.NoError(t, err)
	// Workspace artifacts omit what the skip settings skip, for every consumer.
	// check-generated is a command default, so staleness checks remain.
	raw := map[string][]string{
		"rawChecks":     {"dag://#Probe.gen.stale", "dag://#Probe.verify"},
		"rawGenerators": {"dag://#Probe.gen"},
		"rawServices":   {"dag://#Probe.serve"},
		"checkPaths":    {"dag://#Probe.gen.stale", "dag://#Probe.verify"},
		"servicePaths":  {"dag://#Probe.serve", "dag://#Probe.unmarkedService"},
	}
	for name, want := range raw {
		var names []string
		for _, item := range got.Node[name].Items {
			names = append(names, item.URI)
		}
		require.Equal(t, want, names, name)
	}
	// Commands apply the workspace settings.
	expected := map[string][]string{
		"checks":           {"verify"},
		"withGenerated":    {"gen/stale", "verify"},
		"withoutGenerated": {"verify"},
		"generators":       {"gen"},
		"services":         {"serve", "unmarked-service"},
		"agents":           {"assistant"},
	}
	base := nativeWorkspaceBase(t, c).WithDirectory(".", source).With(nonNestedDevEngine(c))
	for _, tc := range []struct{ command, flag, expected string }{
		{"check", "", "checks"},
		{"check", "--generated=true", "withGenerated"},
		{"check", "--generated=false", "withoutGenerated"},
		{"generate", "", "generators"},
		{"start", "", "services"},
		{"agent", "", "agents"},
	} {
		t.Run(tc.command+tc.flag, func(ctx context.Context, t *testctx.T) {
			args := []string{tc.command, "-l", "-f=link"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			out, err := base.With(daggerNonNestedExec(args...)).Stdout(ctx)
			require.NoError(t, err)
			require.ElementsMatch(t, expected[tc.expected], listedItemPaths(ctx, t, source.AsWorkspace(), out))
		})
	}
}

func (ArtifactsSuite) TestParentFilters(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := artifactSource(c)
	provider, err := source.File("provider/main.dang").Contents(ctx)
	require.NoError(t, err)
	source = source.WithNewFile("provider/main.dang", strings.Replace(provider, "pub label:", `"""Generate assets."""
  pub gen: Changeset! @generate { raise "metadata evaluated generator" }
  pub edit: Changeset! { raise "metadata evaluated edit" }
  pub label:`, 1))
	all := source.AsWorkspace().Artifacts()
	description, err := all.FilterURI("dag://gen/stale").One().Description(ctx)
	require.NoError(t, err)
	require.Equal(t, `staleness check: generate assets`, description)
	uris := func(ctx context.Context, t *testctx.T, selection *core.Artifacts) []string {
		id, err := selection.ID(ctx)
		require.NoError(t, err)
		got, err := testutil.QueryWithClient[struct {
			Node struct{ Items []struct{ URI string } }
		}](c, t, `query($id: ID!) { node(id: $id) { ... on Artifacts { items { uri } } } }`,
			&testutil.QueryOptions{Variables: map[string]any{"id": id}})
		require.NoError(t, err)
		result := []string{}
		for _, item := range got.Node.Items {
			result = append(result, item.URI)
		}
		return result
	}
	allURIs := uris(ctx, t, all)
	for _, tc := range []struct {
		name   string
		filter func([]string, bool) *core.Artifacts
		match  string
		want   []string
	}{
		{"types", func(names []string, exclude bool) *core.Artifacts {
			return all.FilterTypes(names, core.ArtifactsFilterTypesOpts{Exclude: exclude})
		}, "Changeset", []string{"dag://#Provider.edit"}},
		{"directives", func(names []string, exclude bool) *core.Artifacts {
			return all.FilterDirectives(names, core.ArtifactsFilterDirectivesOpts{Exclude: exclude})
		}, "check", []string{"dag://#Provider.gen.stale"}},
		{"parent types", func(names []string, exclude bool) *core.Artifacts {
			return all.FilterParentTypes(names, core.ArtifactsFilterParentTypesOpts{Exclude: exclude})
		}, "Generator", []string{"dag://#Provider.gen.stale"}},
		{"parent directives", func(names []string, exclude bool) *core.Artifacts {
			return all.FilterParentDirectives(names, core.ArtifactsFilterParentDirectivesOpts{Exclude: exclude})
		}, "generate", []string{"dag://#Provider.gen.stale"}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			included := tc.filter([]string{tc.match}, false)
			excluded := tc.filter([]string{tc.match}, true)
			require.Equal(t, tc.want, uris(ctx, t, included))
			for _, uri := range uris(ctx, t, excluded) {
				require.NotContains(t, tc.want, uri)
			}
			require.ElementsMatch(t, allURIs, append(uris(ctx, t, included), uris(ctx, t, excluded)...))
			for _, names := range [][]string{{}, {"Unknown"}} {
				require.Empty(t, uris(ctx, t, tc.filter(names, false)))
				require.Equal(t, allURIs, uris(ctx, t, tc.filter(names, true)))
			}
		})
	}
}

func artifactValue[T core.Loadable[T]](ctx context.Context, t *testctx.T, c *dagger.Client, artifact *core.Artifact) T {
	t.Helper()
	id, err := artifact.Value().ID(ctx)
	require.NoError(t, err)
	return core.Ref[T](core.NewQuery(c), id)
}

func composeArtifactAgents(ctx context.Context, c *dagger.Client, ws *core.Workspace, artifacts *core.Artifacts, base ...*core.LLM) (*core.LLM, error) {
	if artifacts == nil {
		artifacts = ws.Artifacts()
	}
	failures, err := artifacts.FilterURI("*/load").Items(ctx)
	if err != nil {
		return nil, err
	}
	for _, artifact := range failures {
		message, err := artifact.LoadError(ctx)
		if err != nil {
			return nil, err
		}
		if message != "" {
			return nil, fmt.Errorf("%s", message)
		}
	}
	agents, err := artifacts.FilterTypes([]string{"Expertise"}).AsExpertise(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]*core.Expertise, len(agents))
	for i := range agents {
		refs[i] = &agents[i]
	}
	llm := core.NewQuery(c).LLM().WithWorkspace(ws)
	if len(base) > 0 {
		llm = base[0]
	}
	// Composition runs as an agent: spawn one composed with the entries and
	// use its seed, the composed conversation.
	agent, err := llm.Spawn(ctx, core.LLMSpawnOpts{Expertise: refs})
	if err != nil {
		return nil, err
	}
	composed := agent.Snapshot()
	id, err := composed.ID(ctx)
	if err != nil {
		return nil, err
	}
	return core.Ref[*core.LLM](core.NewQuery(c), id), nil
}

// What a check reads is part of its identity: two overlays of one checkout
// that differ in a file the check reads through its +defaultPath argument have
// two checks, each with its own result.
func (ArtifactsSuite) TestChecksOfOverlaysReadTheirOwnFiles(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	for path, contents := range map[string]string{
		"dagger.toml":             "[modules.tool]\nsource = \"./tool\"\n",
		"tool/dagger-module.toml": "name = \"tool\"\nengineVersion = \"v1.0.0-beta.31\"\n[runtime]\nsource = \"dang\"\n",
		"tool/main.dang": `type Tool {
  verify(src: Directory! @defaultPath(path: "/src")): Void @check {
    if (src.file("a.txt").contents != "ok") { raise "a.txt does not say ok" }
    null
  }
}`,
		"src/a.txt": "ok",
	} {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(contents), 0o600))
	}
	// A directory outside a git checkout is a workspace with no modules.
	initGitRepo(ctx, t, dir)
	c := connect(ctx, t, dagger.WithWorkdir(dir))
	checkout := core.NewQuery(c).CurrentWorkspace()
	check := func(contents string) (core.ID, bool) {
		overlay := checkout.WithNewFile("src/a.txt", contents)
		check := artifactValue[*core.Check](ctx, t, c, overlay.Artifacts().FilterURI("dag://tool/verify").One())
		id, err := check.ID(ctx)
		require.NoError(t, err)
		pass, err := check.Pass(ctx)
		require.NoError(t, err)
		return id, pass
	}
	passingID, passing := check("ok")
	failingID, failing := check("not ok")
	require.NotEqual(t, passingID, failingID)
	require.True(t, passing)
	require.False(t, failing)
}

// Two sessions, each with a checkout of its own bound to the same tool, plan
// one and the same check and generator. Each gets a label of its own, which
// holds its checkout, over the plan the two share. The session that runs one
// must not need the session that planned it.
func (ArtifactsSuite) TestSessionsRunTheChecksTheyShare(ctx context.Context, t *testctx.T) {
	type planned struct {
		client    *dagger.Client
		check     *core.Check
		generator *core.Generator
		ids       []core.ID
	}
	plan := func() planned {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("a checkout"), 0o600))
		c := connect(ctx, t, dagger.WithWorkdir(dir))
		dag := core.NewQuery(c)
		source := dag.Directory().
			WithNewFile("dagger.toml", "[modules.tool]\nsource = \"./tool\"\n").
			WithNewFile("tool/dagger-module.toml", "name = \"tool\"\nengineVersion = \"v1.0.0-beta.31\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("tool/main.dang", `type Tool {
  tools: LLM! { llm.withTools(currentNode) }
  verify: Void @check { null }
  generate: Changeset! @generate { directory.withNewFile("out.txt", "out").changes(directory) }
}`)
		tools := artifactValue[*core.LLM](ctx, t, c, source.AsWorkspace().Artifacts().FilterURI("dag://tool/tools").One())
		bound := tools.WithWorkspace(dag.CurrentWorkspace()).Artifacts()
		p := planned{
			client:    c,
			check:     artifactValue[*core.Check](ctx, t, c, bound.FilterURI("dag://tool/verify").One()),
			generator: artifactValue[*core.Generator](ctx, t, c, bound.FilterURI("dag://tool/generate").One()),
		}
		checkID, err := p.check.ID(ctx)
		require.NoError(t, err)
		generatorID, err := p.generator.ID(ctx)
		require.NoError(t, err)
		p.ids = []core.ID{checkID, generatorID}
		return p
	}
	first := plan()
	second := plan()
	for i, what := range []string{"check", "generator"} {
		require.NotEqual(t, first.ids[i], second.ids[i], "the two sessions label the %s with their own checkouts", what)
	}
	pairs, raw := recipeDifferences(t, second.client, []string{string(first.ids[0]), string(first.ids[1])}, []string{string(second.ids[0]), string(second.ids[1])})
	require.Len(t, pairs, 2, raw)
	for i, what := range []string{"check", "generator"} {
		require.Empty(t, pairs[i].Error, raw)
		require.True(t, pairs[i].Same, "the two sessions plan different %ss: %s", what, raw)
	}

	requireCheckPasses(ctx, t, second.check)
	empty, err := second.generator.Changeset().IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)

	// The second session loads the labels of the first by their IDs, which hold
	// the first's checkout. It has no record of the client that supplied that
	// checkout, so it runs them in its own context.
	requireCheckPasses(ctx, t, core.Ref[*core.Check](core.NewQuery(second.client), first.ids[0]))
	empty, err = core.Ref[*core.Generator](core.NewQuery(second.client), first.ids[1]).Changeset().IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)
}

// Sibling clients of one session plan one and the same check and generator of
// a module that runs as a container. One client plans and exits. Another plans
// them too, to compare, and later clients run them first. A client that runs them
// must run them as itself, though the first planned them.
func (ArtifactsSuite) TestSiblingClientsRunThePlansTheyShare(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	env, err := checksTestEnv(t, c)
	require.NoError(t, err)
	checkout := env.WithWorkdir("hello-with-generate-checks")
	// Each exec is a client of its own, and the env variable keeps two execs
	// that are otherwise equal from sharing one result.
	client := func(name string) *core.Container { return checkout.WithEnvVariable("CLIENT", name) }
	type planned struct{ Check, Generator string }
	plan := func(ctr *core.Container) planned {
		t.Helper()
		out, err := ctr.With(daggerQuery(`{currentWorkspace{artifacts{
  check: filterUri(uri:"dag://#HelloWithGenerateChecks.passingCheck"){one{value{id}}}
  generator: filterUri(uri:"dag://#HelloWithGenerateChecks.nonEmptyGenerate"){one{value{id}}}
}}}`)).Stdout(ctx)
		require.NoError(t, err)
		var res struct {
			CurrentWorkspace struct {
				Artifacts struct {
					Check, Generator struct {
						One struct{ Value struct{ ID string } }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		artifacts := res.CurrentWorkspace.Artifacts
		return planned{Check: artifacts.Check.One.Value.ID, Generator: artifacts.Generator.One.Value.ID}
	}
	first := plan(client("first"))
	second := plan(client("second"))

	// Each client labels the plans with its own workspace, and the plans are one.
	require.NotEqual(t, first.Check, second.Check, "the two clients label the check with their own workspaces")
	require.NotEqual(t, first.Generator, second.Generator, "the two clients label the generator with their own workspaces")
	pairs, raw := recipeDifferences(t, c, []string{first.Check, first.Generator}, []string{second.Check, second.Generator})
	require.Len(t, pairs, 2, raw)
	for _, pair := range pairs {
		require.Empty(t, pair.Error, raw)
		require.True(t, pair.Same, "the two clients plan different checks or generators: %s", raw)
	}

	// run is a nested dagger command that must succeed, and says why when it
	// does not: its output, which the exec's own error leaves out.
	run := func(ctx context.Context, t *testctx.T, ctr *core.Container, args ...string) (*core.Container, string) {
		t.Helper()
		ran := ctr.WithExec(append([]string{"dagger"}, args...), core.ContainerWithExecOpts{Expect: core.ReturnTypeAny})
		out, err := ran.CombinedOutput(ctx)
		require.NoError(t, err)
		code, err := ran.ExitCode(ctx)
		require.NoError(t, err)
		require.Zero(t, code, out)
		return ran, out
	}

	t.Run("check", func(ctx context.Context, t *testctx.T) {
		_, out := run(ctx, t, client("second"), "--progress=report", "check", "passing-check")
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck .*OK`, out)
	})

	t.Run("generator", func(ctx context.Context, t *testctx.T) {
		generated, _ := run(ctx, t, client("second"), "generate", "non-empty-generate", "-y")
		contents, err := generated.File("generated.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this file was generated", contents)
	})
}

// A check's run sees what its planning saw: an optional Git argument that the
// bound workspace has no checkout for stays absent when the check runs, though
// the module's own source has one.
func (ArtifactsSuite) TestCheckKeepsAnAbsentGitArgument(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := core.NewQuery(c)
	source := dag.Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/src").
		WithNewFile("dagger.toml", "[modules.tool]\nsource = \"./tool\"\n").
		WithNewFile("tool/dagger-module.toml", "name = \"tool\"\nengineVersion = \"v1.0.0-beta.31\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("tool/main.dang", `type Tool {
  tools: LLM! { llm.withTools(currentNode) }
  verify(repo: GitRepository @defaultPath(path: ".")): Void @check {
    if (repo != null) { raise "the git argument was filled in" }
    null
  }
}`).
		WithExec([]string{"sh", "-c", "git init -q && git add . && git -c user.name=test -c user.email=test@example.com commit -q -m source"}).
		Directory("/src")
	tools := artifactValue[*core.LLM](ctx, t, c, source.AsWorkspace().Artifacts().FilterURI("dag://tool/tools").One())
	bound := dag.Directory().WithNewFile("README.md", "no checkout").AsWorkspace()
	planned := artifactValue[*core.Check](ctx, t, c, tools.WithWorkspace(bound).Artifacts().FilterURI("dag://tool/verify").One())
	id, err := planned.ID(ctx)
	require.NoError(t, err)
	requireCheckPasses(ctx, t, core.Ref[*core.Check](dag, id))
}

func requireCheckPasses(ctx context.Context, t *testctx.T, check *core.Check) {
	t.Helper()
	pass, err := check.Pass(ctx)
	require.NoError(t, err)
	if !pass {
		checkErr, err := check.Error(ctx)
		require.NoError(t, err)
		message, err := checkErr.Message(ctx)
		require.NoError(t, err)
		require.Fail(t, "the check failed", message)
	}
}

func (ArtifactsSuite) TestCheckCachePolicy(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\n").
		WithNewFile("probe/dagger.json", `{"name":"probe","engineVersion":"v1.0.0-beta.20","sdk":"go"}`).
		WithNewFile("probe/go.mod", "module dagger/probe\n\ngo 1.26.6\n").
		WithNewFile("probe/main.go", `package main
import ("crypto/rand"; "fmt")
type Probe struct{}
// +check
func (*Probe) Once() error { return fmt.Errorf("once %s", rand.Text()) }
// +check
// +cache="never"
func (*Probe) Every() error { return fmt.Errorf("every %s", rand.Text()) }
`)
	t.Run("cached checks share direct and artifact execution", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerQuery(`{
	 a: once { error { message } }
	 b: once { error { message } }
	 currentWorkspace { artifacts(include: ["once"]) { one { value { ... on Check { error { message } } } } } }
	}`)).Stdout(ctx)
		require.NoError(t, err)
		var direct struct {
			A, B             struct{ Error struct{ Message string } }
			CurrentWorkspace struct {
				Artifacts struct {
					One struct {
						Value struct{ Error struct{ Message string } }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &direct))
		require.NotEmpty(t, direct.A.Error.Message)
		require.Equal(t, direct.A.Error.Message, direct.B.Error.Message)
		require.Equal(t, direct.A.Error.Message, direct.CurrentWorkspace.Artifacts.One.Value.Error.Message)
	})
	t.Run("uncached checks retain each sync result", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerQuery(`{
	 currentWorkspace { artifacts(include: ["every"]) {
	  a: asChecks { sync { error { message } again: sync { error { message } } } }
	  b: asChecks { sync { error { message } } }
	 } }
	}`)).Stdout(ctx)
		require.NoError(t, err)
		var repeated struct {
			CurrentWorkspace struct {
				Artifacts struct {
					A, B []struct {
						Sync struct {
							Error struct{ Message string }
							Again struct{ Error struct{ Message string } }
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &repeated))
		require.Len(t, repeated.CurrentWorkspace.Artifacts.A, 1)
		require.Len(t, repeated.CurrentWorkspace.Artifacts.B, 1)
		require.Equal(t, repeated.CurrentWorkspace.Artifacts.A[0].Sync.Error.Message, repeated.CurrentWorkspace.Artifacts.A[0].Sync.Again.Error.Message)
		require.NotEqual(t, repeated.CurrentWorkspace.Artifacts.A[0].Sync.Error.Message, repeated.CurrentWorkspace.Artifacts.B[0].Sync.Error.Message)
	})
	t.Run("uncached checks run once for every read of one check", func(ctx context.Context, t *testctx.T) {
		// pass and error each run the check when it has no retained result,
		// as an SDK's Pass and Error calls do.
		out, err := base.With(daggerQuery(`{
	 currentWorkspace { artifacts(include: ["every"]) {
	  asChecks { pass a: error { message } b: error { message } }
	 } }
	}`)).Stdout(ctx)
		require.NoError(t, err)
		var reads struct {
			CurrentWorkspace struct {
				Artifacts struct {
					AsChecks []struct {
						Pass bool
						A, B struct{ Message string }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &reads))
		require.Len(t, reads.CurrentWorkspace.Artifacts.AsChecks, 1)
		check := reads.CurrentWorkspace.Artifacts.AsChecks[0]
		require.False(t, check.Pass)
		require.NotEmpty(t, check.A.Message)
		require.Equal(t, check.A.Message, check.B.Message)
	})
}

// Materialization errors belong to each result, before consumers read its value.
func (ArtifactsSuite) TestLazyValueFailures(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\n").
		WithNewFile("probe/dagger-module.toml", "name = \"probe\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("probe/main.dang", `type Probe {
 pub brokenDirectory: Void @check { container.from("alpine:3.22").withExec(["sh", "-c", "exit 42"]).rootfs.sync; null }
 pub brokenFile: Void @check { container.from("alpine:3.22").withExec(["sh", "-c", "exit 43"]).file("/missing").sync; null }
 pub good: Void @check { directory.withNewFile("ok", "ok").sync; null }
}`)
	out, err := base.With(daggerExecFail("--progress=report", "check")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "exit code: 42")
	require.Contains(t, out, "exit code: 43")
	require.Contains(t, out, "1 passed")
}

func (ArtifactsSuite) TestCheckScaleOut(ctx context.Context, t *testctx.T) {
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, append(sink.clientOpts(),
		dagger.WithEnvironmentVariable("_EXPERIMENTAL_DAGGER_SHUTDOWN_TIMEOUT", "60s"),
	)...)
	target := devEngineContainerAsService(devEngineContainer(c))
	source := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding("scaleout-engine", target).
			WithEnvVariable("_DAGGER_TESTS_CLOUD_RUNNER_HOST", "tcp://scaleout-engine:1234")
	}))
	base := engineClientContainer(ctx, t, c, source).
		WithWorkdir("/work").
		WithExec([]string{"apk", "add", "git"}).
		WithExec([]string{"git", "init"}).
		WithNewFile("dagger.toml", `[modules.good]
source = "./good"
settings.expected = "bound"
[modules.bad]
source = "./bad"
main = true
`).
		WithNewFile("marker", "bound").
		WithNewFile("good/dagger-module.toml", "name = \"good\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("good/main.dang", `type Good {
 pub expected: String! = "default"
 pub verify(ws: Workspace!): Void @check {
  if (ws.file("marker").contents != expected) { raise "workspace binding lost" }
  null
 }
 pub verifyOverlay(ws: Workspace!, expectedMarker: String! = "default"): Void @check {
  if (expectedMarker != "overlay") { raise "explicit argument lost" }
  if (ws.file("marker").contents != expectedMarker) { raise "workspace overlay lost" }
  null
 }
 pub verifyObjects(source: Directory = null, files: [File!]! = [], absent: File = null, text: String! = ""): Void @check {
  if (source == null) { raise "directory argument lost" }
  if (source.file("marker").contents != "objects") { raise "wrong directory" }
  if (files.length != 1) { raise "file list lost" }
  let file = files[0]
  if (file == null) { raise "file argument lost" }
  if (file.contents != "objects") { raise "wrong file" }
  if (absent != null) { raise "null argument changed" }
  if (source.file("id-text").contents != text) { raise "string argument changed" }
  null
 }
 pub fail: Void @check { raise "remote assertion" }
}`).
		WithNewFile("bad/dagger-module.toml", "name = \"bad\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("bad/main.dang", "invalid source")
	out, err := base.With(daggerNonNestedExec("check", "--scale-out", "dag://good/verify")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "Good.verify")
	out, err = base.With(daggerNonNestedExecFail("check", "--scale-out", "dag://good/fail")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "remote assertion")
	// -m adds a module outside the workspace configuration.
	standalone := base.WithNewFile("dagger.toml", "[modules]\n").WithNewFile("marker", "default")
	listed, err := standalone.With(daggerNonNestedExec("-m", "./good", "check", "-la", "-f=link", "dag://verify")).Stdout(ctx)
	require.NoError(t, err)
	link := strings.TrimSpace(listed)
	require.Equal(t, "dag://#Good.verify", link)
	out, err = standalone.With(daggerNonNestedExec("-m", "./good", "check", "--scale-out", link)).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "Good.verify")
	// The remote query must preserve explicit arguments and the selected overlay.
	out, err = base.WithEnvVariable("_EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT", "1").
		WithNewFile("scaleout.graphql", `{
 currentWorkspace {
  host: file(path: "marker") { contents }
  withNewFile(path: "marker", contents: "overlay") {
   artifacts(include: ["good/verify-overlay"]) {
    one { value(arguments: "{\"expectedMarker\":\"overlay\"}") { ... on Check { sync { pass error { message } } } } }
   }
  }
 }
}`).
		With(daggerNonNestedExec("query", "--no-load-module", "--doc", "scaleout.graphql")).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"currentWorkspace":{"host":{"contents":"bound"},"withNewFile":{"artifacts":{"one":{"value":{"sync":{"pass":true,"error":null}}}}}}}`, out)
	// Keep source object handles alive while the remote check consumes them.
	out, err = base.WithEnvVariable("_EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT", "1").
		WithExec([]string{"apk", "add", "python3"}).
		WithNewFile("object-arguments.py", `import base64, json, os, urllib.request

def query(document, variables=None):
    request = urllib.request.Request(
        "http://127.0.0.1:" + os.environ["DAGGER_SESSION_PORT"] + "/query",
        data=json.dumps({"query": document, "variables": variables or {}}).encode(),
        headers={
            "Content-Type": "application/json",
            "Authorization": "Basic " + base64.b64encode((os.environ["DAGGER_SESSION_TOKEN"] + ":").encode()).decode(),
        },
    )
    with urllib.request.urlopen(request) as response:
        result = json.load(response)
    assert not result.get("errors"), result
    return result["data"]

file_id = query('{ directory { withNewFile(path: "marker", contents: "objects") { file(path: "marker") { id } } } }')["directory"]["withNewFile"]["file"]["id"]
directory_id = query('query($text: String!) { directory { withNewFile(path: "marker", contents: "objects") { withNewFile(path: "id-text", contents: $text) { id } } } }', {"text": file_id})["directory"]["withNewFile"]["withNewFile"]["id"]
print(json.dumps(query('query($args: JSON!) { currentWorkspace { artifacts(include: ["good/verify-objects"]) { one { value(arguments: $args) { ... on Check { sync { pass error { message } } } } } } } }', {
    "args": json.dumps({"source": directory_id, "files": [file_id], "absent": None, "text": file_id}),
})))
`).
		With(daggerNonNestedExec("--no-load-module", "run", "python3", "object-arguments.py")).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"currentWorkspace":{"artifacts":{"one":{"value":{"sync":{"pass":true,"error":null}}}}}}`, out)
	require.NoError(t, c.Close())
	sink.read(func(db *dagui.DB) {
		connections := 0
		for _, span := range db.Spans.Map {
			if span.Name == "starting scale-out session" && !span.IsRunning() {
				connections++
			}
		}
		require.Equal(t, 5, connections)
	})
}

// Artifact discovery validates the environment even without automatic module loading.
func (ArtifactsSuite) TestUnknownEnvironment(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithDirectory(".", artifactSource(c))
	for _, command := range [][]string{
		{"list", "-a", "--type=Check"}, {"check", "-l"}, {"generate", "-l"},
		{"start", "-l"}, {"shell", "-l"}, {"agent", "-l"},
	} {
		t.Run(strings.Join(command, " "), func(ctx context.Context, t *testctx.T) {
			args := append([]string{"--env", "missing"}, command...)
			out, err := base.With(daggerExecFail(args...)).CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.Contains(t, out, `env "missing" is not defined`)
		})
	}
}

func (ArtifactsSuite) TestGeneratorCachePolicy(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := nativeWorkspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \"./probe\"\nmain = true\n").
		WithNewFile("probe/dagger.json", `{"name":"probe","engineVersion":"v1.0.0-beta.20","sdk":"go"}`).
		WithNewFile("probe/main.go", `package main
import ("crypto/rand"; "fmt"; "dagger/probe/internal/dagger")
type Probe struct{}
// +generate
// +cache="never"
func (*Probe) Fresh() *dagger.Changeset {
 return dag.Directory().WithNewFile("nonce", rand.Text()).Changes(dag.Directory())
}
// +generate
// +cache="never"
func (*Probe) Broken() (*dagger.Changeset, error) { return nil, fmt.Errorf("generation %s", rand.Text()) }
`)
	out, err := base.With(daggerQuery(`{
 currentWorkspace { artifacts(include: ["fresh"]) { filterTypes(types: ["Generator"]) {
  a: items { value { ... on Generator { sync { first: changeset { after { file(path: "nonce") { contents } } } second: changeset { after { file(path: "nonce") { contents } } } } } } }
  b: items { value { ... on Generator { sync { first: changeset { after { file(path: "nonce") { contents } } } second: changeset { after { file(path: "nonce") { contents } } } } } } }
 } } }
}`)).Stdout(ctx)
	require.NoError(t, err)
	type result struct {
		Value struct {
			Sync struct {
				First, Second struct {
					After struct{ File struct{ Contents string } }
				}
			}
		}
	}
	var got struct {
		CurrentWorkspace struct {
			Artifacts struct{ FilterTypes struct{ A, B []result } }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	a, b := got.CurrentWorkspace.Artifacts.FilterTypes.A, got.CurrentWorkspace.Artifacts.FilterTypes.B
	require.Len(t, a, 1)
	require.Len(t, b, 1)
	for _, run := range []result{a[0], b[0]} {
		require.NotEmpty(t, run.Value.Sync.First.After.File.Contents)
		require.Equal(t, run.Value.Sync.First.After.File.Contents, run.Value.Sync.Second.After.File.Contents)
	}
	require.NotEqual(t, a[0].Value.Sync.First.After.File.Contents, b[0].Value.Sync.First.After.File.Contents)
	out, err = base.With(daggerQuery(`{
 currentWorkspace { artifacts(include: ["broken/stale"]) { one { value { ... on Check {
  a: error { message }
  b: error { message }
 } } } } }
}`)).Stdout(ctx)
	require.NoError(t, err)
	var failed struct {
		CurrentWorkspace struct {
			Artifacts struct {
				One struct {
					Value struct{ A, B struct{ Message string } }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &failed))
	messages := failed.CurrentWorkspace.Artifacts.One.Value
	require.Contains(t, messages.A.Message, "generation ")
	require.Contains(t, messages.B.Message, "generation ")
	require.NotEqual(t, messages.A.Message, messages.B.Message)
}

// nilObjectsSource has functions that declare an object and return nil.
const nilObjectsSource = `package main

import "dagger/app/internal/dagger"

type App struct{}

func (*App) Sub() *Sub { return nil }

func (*App) Missing() *dagger.Directory { return nil }

func (*App) Cases() *Cases { return nil }

type Sub struct{}

// +check
func (*Sub) Verify() error { return nil }

func (*Sub) Cases() *Cases { return &Cases{Names: []string{"a"}} }

// +collection
type Cases struct {
	// +keys
	Names []string
}

// +get
func (*Cases) Lookup(name string) *Case { return &Case{Name: name} }

type Case struct{ Name string }

// +check
func (*Case) Seen() error { return nil }
`

func nilObjectsWorkspace(c *dagger.Client) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\n").
		WithNewFile("app/dagger.json", `{"name":"app","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("app/go.mod", "module dagger/app\n\ngo 1.26.6\n").
		WithNewFile("app/main.go", nilObjectsSource)
}

// queryArtifacts asks fields of a selection of artifacts.
func queryArtifacts(ctx context.Context, t *testctx.T, c *dagger.Client, selection *core.Artifacts, fields string, res any) error {
	t.Helper()
	id, err := selection.ID(ctx)
	require.NoError(t, err)
	return c.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Artifacts { ` + fields + ` } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: res})
}

// A function can return nil for an object it declares. What is that object, or
// is under it, has no value: asking for one is an error, not the engine's end.
func (ArtifactsSuite) TestNilObjects(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	artifacts := nilObjectsWorkspace(c).AsWorkspace().Artifacts()

	t.Run("a check under a nil object", func(ctx context.Context, t *testctx.T) {
		var res struct {
			Node struct {
				AsChecks []struct {
					Sync struct{ Error *struct{ Message string } }
				}
			}
		}
		require.NoError(t, queryArtifacts(ctx, t, c, artifacts.FilterPath([]string{"app", "sub", "verify"}), `asChecks { sync { error { message } } }`, &res))
		require.Len(t, res.Node.AsChecks, 1)
		require.NotNil(t, res.Node.AsChecks[0].Sync.Error)
		require.Contains(t, res.Node.AsChecks[0].Sync.Error.Message, "is null")
	})

	t.Run("an artifact that is nil", func(ctx context.Context, t *testctx.T) {
		var res struct{}
		require.ErrorContains(t, queryArtifacts(ctx, t, c, artifacts.FilterPath([]string{"app", "missing"}), `items { value { id } }`, &res), "is null")
	})

	t.Run("a nil collection", func(ctx context.Context, t *testctx.T) {
		_, err := artifacts.FilterPath([]string{"app", "cases", "seen"}).Items(ctx)
		require.ErrorContains(t, err, "is null")
	})

	t.Run("a collection under a nil object", func(ctx context.Context, t *testctx.T) {
		_, err := artifacts.FilterPath([]string{"app", "sub", "cases", "seen"}).Items(ctx)
		require.ErrorContains(t, err, "is null")
	})
}
