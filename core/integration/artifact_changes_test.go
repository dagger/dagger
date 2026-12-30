package core

// These tests cover Artifacts.changes, which compares a selection of artifacts
// against an earlier one. The CLI's use of it is covered by the
// checks_affected_*_test.go files.

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type ArtifactChangesSuite struct{}

func TestArtifactChanges(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ArtifactChangesSuite{})
}

// dangModuleWorkspace is a workspace of the Dang modules, each at a directory of
// its own name.
func dangModuleWorkspace(c *dagger.Client, modules map[string]string) *core.Directory {
	dir := core.NewQuery(c).Directory()
	var config strings.Builder
	for _, name := range slices.Sorted(maps.Keys(modules)) {
		config.WriteString("[modules." + name + "]\nsource = \"./" + name + "-module\"\n\n")
		dir = dir.
			WithNewFile(name+"-module/dagger-module.toml", "name = \""+name+"\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile(name+"-module/main.dang", modules[name])
	}
	return dir.WithNewFile("dagger.toml", config.String())
}

const changesAppSource = `type App {
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!src"])
  pub lint: Void @check { source.file("src/a.txt").contents; null }
  pub binary: File! { source.file("src/a.txt") }
  pub tutor(base: LLM!): LLM! @agent { base }
}`

const changesDocsSource = `type Docs {
  pub source: Directory! @defaultPath(path: "/") @ignorePatterns(patterns: ["*", "!docs"])
  pub spelling: Void @check { source.file("docs/readme.md").contents; null }
  pub pages: Directory! { source.directory("docs") }
  pub format: Changeset! @generate { source.withNewFile("formatted", "x").changes(source) }
}`

type artifactURIs struct {
	Items []struct{ URI string }
}

func (a artifactURIs) uris() []string {
	uris := make([]string, len(a.Items))
	for i, item := range a.Items {
		uris[i] = item.URI
	}
	return uris
}

// comparison is what Artifacts.changes answers.
type comparison struct {
	AffectedCount, UnchangedCount, RemovedCount int
	Items                                       []struct {
		Kind, Reason string
		Artifact     struct{ URI string }
	}
	Affected, Removed artifactURIs
}

// entries are the kind and reason of each entry, by the artifact's address.
func (c comparison) entries() map[string][2]string {
	entries := map[string][2]string{}
	for _, item := range c.Items {
		entries[item.Artifact.URI] = [2]string{item.Kind, item.Reason}
	}
	return entries
}

// compareArtifactSelections compares after with before, and returns the answer.
func compareArtifactSelections(ctx context.Context, t *testctx.T, c *dagger.Client, after, before *core.Artifacts) (comparison, error) {
	t.Helper()
	afterID, err := after.ID(ctx)
	require.NoError(t, err)
	beforeID, err := before.ID(ctx)
	require.NoError(t, err)
	var res struct {
		Node struct{ Changes comparison }
	}
	// Do, and not testutil's query helper, as a test ends this one by its
	// context.
	err = c.Do(ctx, &dagger.Request{
		Query: `query($after: ID!, $before: ID!) { node(id: $after) { ... on Artifacts {
  changes(from: $before) {
    affectedCount unchangedCount removedCount
    items { kind reason artifact { uri } }
    affected { items { uri } }
    removed { items { uri } }
  }
} } }`,
		Variables: map[string]any{"after": afterID, "before": beforeID},
	}, &dagger.Response{Data: &res})
	return res.Node.Changes, err
}

// An artifact is affected when what it is made from differs.
func (ArtifactChangesSuite) TestKinds(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modules := map[string]string{"app": changesAppSource, "docs": changesDocsSource}
	before := dangModuleWorkspace(c, modules).
		WithNewFile("src/a.txt", "a").
		WithNewFile("docs/readme.md", "docs").
		AsWorkspace()
	items, err := before.Artifacts().Items(ctx)
	require.NoError(t, err)
	total := len(items)

	t.Run("an edit", func(ctx context.Context, t *testctx.T) {
		after := before.WithNewFile("src/a.txt", "changed")
		got, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), before.Artifacts())
		require.NoError(t, err)
		entries := got.entries()
		require.Equal(t, [2]string{"MODIFIED", "depends on `src/a.txt`"}, entries["dag://#App.lint"])
		require.Equal(t, [2]string{"MODIFIED", "depends on `src/a.txt`"}, entries["dag://#App.binary"])
		require.Equal(t, "UNCOMPARABLE", entries["dag://#App.tutor"][0])
		require.Contains(t, entries["dag://#App.tutor"][1], "takes a conversation")
		for _, uri := range []string{"dag://#Docs.spelling", "dag://#Docs.pages", "dag://#Docs.format"} {
			require.NotContains(t, entries, uri)
		}
		require.Zero(t, got.RemovedCount)
		require.Equal(t, total, got.AffectedCount+got.UnchangedCount)
		require.Len(t, got.Items, got.AffectedCount)
		require.Len(t, got.Affected.Items, got.AffectedCount)
	})

	t.Run("nothing but what takes a conversation when nothing changed", func(ctx context.Context, t *testctx.T) {
		got, err := compareArtifactSelections(ctx, t, c, before.Artifacts(), before.Artifacts())
		require.NoError(t, err)
		require.Equal(t, []string{"dag://#App.tutor"}, got.Affected.uris())
		require.Equal(t, total-1, got.UnchangedCount)
	})

	t.Run("an added and a removed artifact", func(ctx context.Context, t *testctx.T) {
		after := before.WithNewFile("app-module/main.dang", strings.Replace(changesAppSource, "pub lint:", "pub vet:", 1))
		got, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), before.Artifacts())
		require.NoError(t, err)
		entries := got.entries()
		require.Equal(t, [2]string{"ADDED", "new check"}, entries["dag://#App.vet"])
		require.Equal(t, [2]string{"REMOVED", "removed check"}, entries["dag://#App.lint"])
		// The module's code changed, but binary gives the same file as before.
		require.NotContains(t, entries, "dag://#App.binary")
		require.NotContains(t, entries, "dag://#Docs.spelling")
		require.Equal(t, []string{"dag://#App.lint"}, got.Removed.uris())
		require.Equal(t, 1, got.RemovedCount)
		require.NotContains(t, got.Affected.uris(), "dag://#App.lint")
	})

	t.Run("the address of what is affected or removed selects no other artifact", func(ctx context.Context, t *testctx.T) {
		addresses := func(after, before *core.Artifacts) (affected, removed string) {
			afterID, err := after.ID(ctx)
			require.NoError(t, err)
			beforeID, err := before.ID(ctx)
			require.NoError(t, err)
			res, err := testutil.QueryWithClient[struct {
				Node struct {
					Changes struct{ Affected, Removed struct{ URI string } }
				}
			}](c, t, `query($after: ID!, $before: ID!) { node(id: $after) { ... on Artifacts {
  changes(from: $before) { affected { uri } removed { uri } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"after": afterID, "before": beforeID}})
			require.NoError(t, err)
			return res.Node.Changes.Affected.URI, res.Node.Changes.Removed.URI
		}
		selected := func(selection *core.Artifacts, address string) []string {
			items, err := selection.FilterURI(address).Items(ctx)
			require.NoError(t, err)
			uris := make([]string, len(items))
			for i := range items {
				uris[i], err = items[i].URI(ctx)
				require.NoError(t, err)
			}
			return uris
		}

		renamed := before.WithNewFile("app-module/main.dang", strings.Replace(changesAppSource, "pub lint:", "pub vet:", 1))
		affected, removed := addresses(renamed.Artifacts(), before.Artifacts())
		require.ElementsMatch(t, []string{"dag://#App.tutor", "dag://#App.vet"}, selected(renamed.Artifacts(), affected))
		require.Equal(t, []string{"dag://#App.lint"}, selected(before.Artifacts(), removed))

		checks := func(ws *core.Workspace) *core.Artifacts {
			return ws.Artifacts().FilterTypes([]string{"Check"})
		}
		affected, removed = addresses(checks(before.WithNewFile("README.md", "readme")), checks(before))
		require.Equal(t, "dag://{}", affected)
		require.Equal(t, "dag://{}", removed)
	})

	t.Run("the affected checks run", func(ctx context.Context, t *testctx.T) {
		after := before.WithNewFile("src/a.txt", "changed")
		afterID, err := after.Artifacts().ID(ctx)
		require.NoError(t, err)
		beforeID, err := before.Artifacts().ID(ctx)
		require.NoError(t, err)
		res, err := testutil.QueryWithClient[struct {
			Node struct {
				Changes struct {
					Affected struct {
						FilterTypes struct {
							AsChecks []struct{ Sync struct{ Pass bool } }
						}
					}
				}
			}
		}](c, t, `query($after: ID!, $before: ID!) { node(id: $after) { ... on Artifacts {
  changes(from: $before) { affected { filterTypes(types: ["Check"]) { asChecks { sync { pass } } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"after": afterID, "before": beforeID}})
		require.NoError(t, err)
		checks := res.Node.Changes.Affected.FilterTypes.AsChecks
		require.Len(t, checks, 1)
		require.True(t, checks[0].Sync.Pass)
	})
}

// A selection picked by collection keys is compared item by item, and what is
// affected keeps the pick.
func (ArtifactChangesSuite) TestCollectionPicks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := dangModuleWorkspace(c, map[string]string{"view": nestedArtifactViewSource}).AsWorkspace()
	edited := func(old, new string) *core.Workspace {
		require.Contains(t, nestedArtifactViewSource, old)
		return before.WithNewFile("view-module/main.dang", strings.Replace(nestedArtifactViewSource, old, new, 1))
	}
	picked := func(ws *core.Workspace) *core.Artifacts {
		return ws.Artifacts().
			FilterTypes([]string{"Check"}).
			FilterDimensionKeys("ViewPackages", []string{"left", "right"}).
			FilterDimensionKeys("ViewCases", []string{"Foo", "Bar"})
	}

	t.Run("an edit that changes no artifact", func(ctx context.Context, t *testctx.T) {
		after := before.WithNewFile("README.md", "readme")
		got, err := compareArtifactSelections(ctx, t, c, picked(after), picked(before))
		require.NoError(t, err)
		require.Zero(t, got.AffectedCount)
		require.Zero(t, got.RemovedCount)
		require.Equal(t, 3, got.UnchangedCount)
	})

	t.Run("what is affected keeps the pick", func(ctx context.Context, t *testctx.T) {
		after := edited("packages: Packages! {", "extra: String! { \"x\" }\n  packages: Packages! {")
		afterID, err := picked(after).ID(ctx)
		require.NoError(t, err)
		beforeID, err := picked(before).ID(ctx)
		require.NoError(t, err)
		res, err := testutil.QueryWithClient[struct {
			Node struct {
				Changes struct {
					AffectedCount int
					Affected      struct {
						Items    []struct{ URI string }
						AsChecks []struct {
							Sync struct {
								Pass  bool
								Error *struct{ Message string }
							}
						}
						FilterDimensionKeys artifactURIs
					}
				}
			}
		}](c, t, `query($after: ID!, $before: ID!) { node(id: $after) { ... on Artifacts {
  changes(from: $before) {
    affectedCount
    affected {
      items { uri }
      asChecks { sync { pass error { message } } }
      filterDimensionKeys(dimension: "ViewCases", keys: ["Foo", "Other"]) { items { uri } }
    }
  }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"after": afterID, "before": beforeID}})
		require.NoError(t, err)
		changes := res.Node.Changes
		require.Equal(t, 3, changes.AffectedCount)
		// The checks say for themselves that their collections hold the picked
		// keys: each raises an error otherwise.
		require.Len(t, changes.Affected.AsChecks, 3)
		var failed int
		for _, check := range changes.Affected.AsChecks {
			if !check.Sync.Pass {
				failed++
				require.Contains(t, check.Sync.Error.Message, "Bar assertion failed")
			}
		}
		require.Equal(t, 2, failed)
		// A further pick narrows the first, and does not widen it.
		require.Len(t, changes.Affected.FilterDimensionKeys.Items, 1)
		require.Contains(t, changes.Affected.FilterDimensionKeys.uris()[0], "view-case=Foo")
	})

	t.Run("a side whose collections cannot be listed", func(ctx context.Context, t *testctx.T) {
		// Without a pick, the side that does list has no package that raises.
		listed := edited(`"right", "unused"`, `"right"`)
		broken := edited("packages: Packages! {", "packages: Packages! {\n    raise \"no packages here\"\n   ")
		_, err := compareArtifactSelections(ctx, t, c, listed.Artifacts(), broken.Artifacts())
		require.ErrorContains(t, err, "list the artifacts of the baseline selection")
		require.ErrorContains(t, err, "no packages here")
		_, err = compareArtifactSelections(ctx, t, c, broken.Artifacts(), listed.Artifacts())
		require.ErrorContains(t, err, "list the artifacts of the selection")
		require.ErrorContains(t, err, "no packages here")
	})
}

// changesAliasedSource has one collection on two routes, whose items' checks
// say what their collection holds.
const changesAliasedSource = `type View {
  pub shared: Cases! = Cases(names: ["a", "b", "c"])
  first: Cases! { shared }
  second: Cases! { shared }
}
type Cases @collection {
  pub names: [String!]! @keys
  pub selection: CollectionDelta @delta
  lookup(name: String!): Case! @get { Case(name: name, parent: self) }
  removed: [String!]! { selection!.removedKeys }
}
type Case {
  pub name: String!
  pub parent: Cases!
  pub seen: Void @check { raise "keys=" + JSON.encode(parent.names) + " removed=" + JSON.encode(parent.removed) }
}
`

// What is affected or removed keeps the pick's view of its collections, on every
// route to them, also when it is picked from again.
func (ArtifactChangesSuite) TestAliasedCollectionPicks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := dangModuleWorkspace(c, map[string]string{"view": changesAliasedSource}).AsWorkspace()
	edited := func(names string) *core.Workspace {
		const old = `Cases(names: ["a", "b", "c"])`
		require.Contains(t, changesAliasedSource, old)
		return before.WithNewFile("view-module/main.dang", strings.Replace(changesAliasedSource, old, "Cases(names: "+names+")", 1))
	}
	checks := func(ws *core.Workspace) *core.Artifacts {
		return ws.Artifacts().FilterTypes([]string{"Check"})
	}
	picked := func(ws *core.Workspace) *core.Artifacts {
		return checks(ws).FilterURI("?ViewCases=first.a&ViewCases=first.b")
	}

	type ran struct {
		AsChecks []struct {
			Sync struct{ Error *struct{ Message string } }
		}
	}
	type narrowable struct {
		ran
		Narrowed ran
	}
	type answer struct {
		narrowable
		Changes struct {
			Affected narrowable
			Removed  ran
		}
	}
	compare := func(ctx context.Context, t *testctx.T, after, before *core.Artifacts) answer {
		afterID, err := after.ID(ctx)
		require.NoError(t, err)
		beforeID, err := before.ID(ctx)
		require.NoError(t, err)
		res, err := testutil.QueryWithClient[struct{ Node answer }](c, t, `fragment seen on Artifacts {
  asChecks { sync { error { message } } }
}
query($after: ID!, $before: ID!) { node(id: $after) { ... on Artifacts {
  ...seen
  narrowed: filterDimensionKeys(dimension: "ViewCases", keys: ["first.b"]) { ...seen }
  changes(from: $before) {
    affected {
      ...seen
      narrowed: filterDimensionKeys(dimension: "ViewCases", keys: ["first.b"]) { ...seen }
    }
    removed { ...seen }
  }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"after": afterID, "before": beforeID}})
		require.NoError(t, err)
		return res.Node
	}
	// saw are what the checks saw, one for each.
	saw := func(t *testctx.T, got ran, want ...string) {
		t.Helper()
		require.Len(t, got.AsChecks, len(want))
		for i, check := range got.AsChecks {
			require.NotNil(t, check.Sync.Error)
			require.Contains(t, check.Sync.Error.Message, want[i])
		}
	}
	const (
		both = `keys=["a","b"] removed=["e"]`
		one  = `keys=["b"] removed=["a","e"]`
	)

	t.Run("a pick", func(ctx context.Context, t *testctx.T) {
		after := edited(`["a", "b", "e"]`)
		got := compare(ctx, t, picked(after), picked(before))
		saw(t, got.ran, both, both)
		saw(t, got.Narrowed, one)
		saw(t, got.Changes.Affected.ran, both, both)
		saw(t, got.Changes.Affected.Narrowed, one)
	})

	t.Run("a pick made from what is affected", func(ctx context.Context, t *testctx.T) {
		after := edited(`["a", "b", "e"]`)
		got := compare(ctx, t, checks(after).FilterURI("?ViewCases=first.a&ViewCases=first.b&ViewCases=second.a"), checks(before))
		saw(t, got.Changes.Affected.Narrowed, one)
	})

	t.Run("what is removed", func(ctx context.Context, t *testctx.T) {
		got := compare(ctx, t, picked(edited(`["a", "c"]`)), picked(before))
		saw(t, got.Changes.Removed, `keys=["a","b"] removed=["c"]`)
	})
}

// What is a nil object, or is under one, cannot be compared. A selection that
// cannot be listed because of one fails the comparison.
func (ArtifactChangesSuite) TestNilObjects(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := nilObjectsWorkspace(c).AsWorkspace()
	after := before.WithNewFile("README.md", "readme")
	compare := func(ctx context.Context, t *testctx.T, path ...string) (comparison, error) {
		t.Helper()
		return compareArtifactSelections(ctx, t, c, after.Artifacts().FilterPath(path), before.Artifacts().FilterPath(path))
	}

	for name, tc := range map[string]struct {
		uri  string
		path []string
	}{
		"a check under a nil object": {"dag://#App.sub.verify", []string{"app", "sub", "verify"}},
		"an artifact that is nil":    {"dag://#App.missing", []string{"app", "missing"}},
	} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			got, err := compare(ctx, t, tc.path...)
			require.NoError(t, err)
			entry := got.entries()[tc.uri]
			require.Equal(t, "UNCOMPARABLE", entry[0], "%v", got.entries())
			require.Contains(t, entry[1], "is null")
		})
	}

	t.Run("a nil collection", func(ctx context.Context, t *testctx.T) {
		_, err := compare(ctx, t, "app", "cases", "seen")
		require.ErrorContains(t, err, "is null")
	})
}

// baseAndFeatureRepo is a repository whose branch main holds base, and whose branch
// feature holds what the shell script edit makes of it.
func baseAndFeatureRepo(c *dagger.Client, base *core.Directory, edit string) *core.Directory {
	return core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithDirectory("/src", base).
		WithWorkdir("/src").
		WithExec([]string{"sh", "-ec", `
			git init -q -b main; git add -Af; git commit -qm base
			git checkout -qb feature
			` + edit + `
			git add -Af; git commit -qm feature
			git checkout -q main
		`}).
		Directory("/src")
}

// gitSideRefs serves repo, and gives the ref of each of its branches.
func gitSideRefs(ctx context.Context, t *testctx.T, c *dagger.Client, repo *core.Directory) func(string) *core.GitRef {
	svc, url := gitService(ctx, t, c, repo)
	git := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: svc})
	return func(branch string) *core.GitRef { return git.Branch(branch) }
}

// sideOf is the workspace of a ref as check --since builds a side of a change
// to a Git URL: of the tree of its commit, with no URL.
func sideOf(ref *core.GitRef) *core.Workspace {
	return ref.Tree().AsGit().Head().AsWorkspace()
}

// filteredCopies are the copies a session's trace shows of what include
// selects, by the digest of their call.
func filteredCopies(db *dagui.DB, include string) map[string]bool {
	copies := map[string]bool{}
	for _, span := range db.Spans.Order {
		call := span.Call()
		if call == nil || call.Field != "withDirectory" {
			continue
		}
		for _, arg := range call.Args {
			if arg.Name == "include" && slices.ContainsFunc(arg.GetValue().GetList().GetValues(), func(v *callpbv1.Literal) bool {
				return v.GetString_() == include
			}) {
				copies[span.CallDigest] = true
			}
		}
	}
	return copies
}

// A filtered read that selects none of the files a change touches is made from
// the baseline's tree, so comparing copies it once, and not from each tree.
func (ArtifactChangesSuite) TestReadsFromTheBaseline(ctx context.Context, t *testctx.T) {
	for _, side := range []struct {
		name string
		edit func(*core.Workspace) *core.Workspace
	}{
		{name: "a commit", edit: func(ws *core.Workspace) *core.Workspace { return ws }},
		{name: "a commit with edits", edit: func(ws *core.Workspace) *core.Workspace {
			return ws.WithNewFile("edited.txt", "e")
		}},
	} {
		t.Run(side.name, func(ctx context.Context, t *testctx.T) {
			sink := newAgentTraceSink(t)
			c := connect(ctx, t, sink.clientOpts()...)

			base := dangModuleWorkspace(c, map[string]string{"app": `type App {
  pub kept: Directory!
  new(ws: Workspace!) {
    self.kept = ws.directory("/", include: ["kept/**"])
    self
  }
  pub verifyKept: Void @check { kept.file("kept/a.txt").contents; null }
}`}).
				WithNewFile("kept/a.txt", rand.Text()).
				WithNewFile("other.txt", "one\n")
			ref := gitSideRefs(ctx, t, c, baseAndFeatureRepo(c, base, "echo two > other.txt"))

			got, err := compareArtifactSelections(ctx, t, c, side.edit(sideOf(ref("feature"))).Artifacts(), sideOf(ref("main")).Artifacts())
			require.NoError(t, err)
			// The check, and the field that keeps the read.
			require.Zero(t, got.AffectedCount)
			require.Equal(t, 2, got.UnchangedCount)

			// Closing the session flushes its telemetry.
			require.NoError(t, c.Close())
			var copies map[string]bool
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				sink.read(func(db *dagui.DB) { copies = filteredCopies(db, "kept/**") })
				assert.NotEmpty(ct, copies, "the session's trace shows no copy of the read")
			}, time.Minute, 100*time.Millisecond)
			require.Len(t, copies, 1, "the read was copied from both trees")
		})
	}
}

// permissionsOf is the permissions of what dir holds at path.
func permissionsOf(ctx context.Context, t *testctx.T, dir *core.Directory, path string) int {
	t.Helper()
	stat, err := dir.Stat(ctx, path)
	require.NoError(t, err)
	permissions, err := stat.Permissions(ctx)
	require.NoError(t, err)
	return permissions
}

// Two directories can differ in a directory's mode alone, which their changes
// don't list, and a read still has the mode of the workspace's own.
func (ArtifactChangesSuite) TestReadsAfterComparingDirectories(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := dangModuleWorkspace(c, map[string]string{"app": `type App {
  pub verify: Void @check { null }
}`}).
		WithNewFile("private/x", "x")
	changed := core.NewQuery(c).Container().From(alpineImage).
		WithDirectory("/src", base).
		WithExec([]string{"chmod", "700", "/src/private"}).
		Directory("/src")
	after := changed.AsWorkspace()

	_, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), base.AsWorkspace().Artifacts())
	require.NoError(t, err)

	for _, include := range []string{"private", "private/x"} {
		read := after.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{include}})
		require.Equal(t, 0o700, permissionsOf(ctx, t, read, "private"), "include %q", include)
	}
}

// The checkouts of a remote's commit and of a directory's repository don't give
// a directory the same mode, so neither is read from the other.
func (ArtifactChangesSuite) TestReadsAfterComparingRepositories(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := dangModuleWorkspace(c, map[string]string{"app": `type App {
  pub verify: Void @check { null }
}`}).
		WithNewFile("target", "t").
		WithSymlink("../target", "links/link")
	ref := gitSideRefs(ctx, t, c, baseAndFeatureRepo(c, base, "echo changed > target"))
	after := sideOf(ref("feature"))

	_, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), ref("main").AsWorkspace().Artifacts())
	require.NoError(t, err)

	plain := ref("feature").Tree().AsGit().Head().Tree(core.GitRefTreeOpts{DiscardGitDir: true})
	read := after.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"links"}})
	require.Equal(t, permissionsOf(ctx, t, plain, "links"), permissionsOf(ctx, t, read, "links"))
}

// Two commits made on one parent can check the same directory out with different
// modes: one keeps the parent's, the other empties it and makes it again.
func (ArtifactChangesSuite) TestReadsAfterComparingCommits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := dangModuleWorkspace(c, map[string]string{"app": `type App {
  pub verify: Void @check { null }
}`}).
		WithNewFile("src/old", "old")
	parent := gitSideRefs(ctx, t, c, baseAndFeatureRepo(c, base, "echo unused > unused"))("main")
	tree := parent.Tree(core.GitRefTreeOpts{DiscardGitDir: true})
	commit := func(message string, edited *core.Directory) *core.GitRef {
		return parent.WithCommit(edited.Changes(tree), message, workspaceCommitDate, "Author", "author@example.com")
	}
	keeps := commit("add", tree.WithNewFile("src/x", "x"))
	remakes := commit("replace", tree.WithNewFile("src/x", "x").WithoutFile("src/old"))
	plain := func(ref *core.GitRef) *core.Directory { return ref.Tree(core.GitRefTreeOpts{DiscardGitDir: true}) }
	want := permissionsOf(ctx, t, plain(remakes), "src")
	// The checkouts must differ in the mode of src for the test to check anything.
	require.NotEqual(t, permissionsOf(ctx, t, plain(keeps), "src"), want)

	after := remakes.AsWorkspace()
	_, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), keeps.AsWorkspace().Artifacts())
	require.NoError(t, err)

	read := after.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"src/x"}})
	require.Equal(t, want, permissionsOf(ctx, t, read, "src"))
}

// A .gitignore can be a symlink, so its rules can change in a file that isn't
// called one.
func (ArtifactChangesSuite) TestGitignoreReadsAfterComparing(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := dangModuleWorkspace(c, map[string]string{"app": `type App {
  pub verify: Void @check { null }
}`}).
		WithNewFile("rules", "x.txt").
		WithSymlink("rules", ".gitignore").
		WithNewFile("kept/x.txt", "x").
		WithNewFile("kept/y.txt", "y")
	ref := gitSideRefs(ctx, t, c, baseAndFeatureRepo(c, base, "echo y.txt > rules"))
	after := sideOf(ref("feature"))

	_, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), sideOf(ref("main")).Artifacts())
	require.NoError(t, err)

	entries, err := after.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"kept/**"}, Gitignore: true}).
		Glob(ctx, "kept/*")
	require.NoError(t, err)
	require.Equal(t, []string{"kept/x.txt"}, entries)
}

// Reading from the baseline's tree doesn't change what a read gives, or what is
// affected.
func (ArtifactChangesSuite) TestReadsOfAChangedWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := func(name, dir string) string {
		return `type ` + name + ` {
  pub inputs: Directory!
  new(ws: Workspace!) {
    self.inputs = ws.directory("/", include: ["` + dir + `/**"])
    self
  }
  pub verify: Void @check { inputs.file("` + dir + `/a.txt").contents; null }
}`
	}
	base := dangModuleWorkspace(c, map[string]string{
		"kept":     module("Kept", "kept"),
		"modified": module("Modified", "modified"),
	}).
		WithNewFile("kept/a.txt", rand.Text()).
		WithNewFile("modified/a.txt", "a").
		WithNewFile("added/a.txt", "a").
		WithNewFile("removed/a.txt", "a").
		WithNewFile("removed/b.txt", "b").
		WithNewFile("link/a.txt", "a").
		WithNewFile("link/b.txt", "b").
		WithSymlink("a.txt", "link/link").
		WithNewFile("mode/run.sh", "true").
		WithNewFile("ignore/.gitignore", "x.txt").
		WithNewFile("ignore/x.txt", "x").
		WithNewFile("ignore/y.txt", "y")
	ref := gitSideRefs(ctx, t, c, baseAndFeatureRepo(c, base, `
		echo changed > modified/a.txt
		echo b > added/b.txt
		rm removed/b.txt
		ln -sfn b.txt link/link
		chmod +x mode/run.sh
		echo y.txt > ignore/.gitignore
	`))
	after := sideOf(ref("feature"))

	got, err := compareArtifactSelections(ctx, t, c, after.Artifacts(), sideOf(ref("main")).Artifacts())
	require.NoError(t, err)
	require.Equal(t, []string{"dag://#Modified.inputs", "dag://#Modified.verify"}, got.Affected.uris())
	require.Equal(t, 2, got.UnchangedCount)

	digestOf := func(ctx context.Context, t *testctx.T, dir *core.Directory) string {
		digest, err := dir.Digest(ctx)
		require.NoError(t, err)
		return digest
	}
	// plain is the same read of a branch's tree, the one its workspace reads,
	// which no comparison touches.
	plain := func(branch string, opts core.DirectoryWithDirectoryOpts) *core.Directory {
		tree := ref(branch).Tree().AsGit().Head().Tree(core.GitRefTreeOpts{DiscardGitDir: true})
		return core.NewQuery(c).Directory().WithDirectory("/", tree, opts)
	}
	for _, read := range []struct {
		name    string
		opts    core.WorkspaceDirectoryOpts
		changed bool
	}{
		{name: "unchanged", opts: core.WorkspaceDirectoryOpts{Include: []string{"kept/**"}}},
		{name: "modified", opts: core.WorkspaceDirectoryOpts{Include: []string{"modified/**"}}, changed: true},
		{name: "added", opts: core.WorkspaceDirectoryOpts{Include: []string{"added/**"}}, changed: true},
		{name: "removed", opts: core.WorkspaceDirectoryOpts{Include: []string{"removed/**"}}, changed: true},
		{name: "symlink", opts: core.WorkspaceDirectoryOpts{Include: []string{"link/**"}}, changed: true},
		{name: "permissions", opts: core.WorkspaceDirectoryOpts{Include: []string{"mode/**"}}, changed: true},
		{name: "gitignore", opts: core.WorkspaceDirectoryOpts{Include: []string{"ignore/**"}, Gitignore: true}, changed: true},
		{name: "exclude", opts: core.WorkspaceDirectoryOpts{Exclude: []string{".git", "modified", "added", "removed", "link", "mode", "ignore"}}},
	} {
		t.Run(read.name, func(ctx context.Context, t *testctx.T) {
			opts := core.DirectoryWithDirectoryOpts{Include: read.opts.Include, Exclude: read.opts.Exclude, Gitignore: read.opts.Gitignore}
			want := digestOf(ctx, t, plain("feature", opts))
			require.Equal(t, want, digestOf(ctx, t, after.Directory("/", read.opts)))
			// Only where the two trees give different reads could one from the
			// wrong tree be told.
			require.Equal(t, read.changed, want != digestOf(ctx, t, plain("main", opts)))
		})
	}
}

// A comparison cut short says nothing of its artifacts, so it is made again when
// it is asked again.
func (ArtifactChangesSuite) TestCanceled(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// The constructor, which both sides run to build their check, takes a while.
	source := `type Slow {
  pub waited: String! = container.from("` + alpineImage + `").withEnvVariable("NONCE", "` + rand.Text() + `").withExec(["sleep", "4"]).stdout
  pub verify: Void @check { null }
}`
	before := dangModuleWorkspace(c, map[string]string{"slow": source}).AsWorkspace()
	after := before.WithNewFile("README.md", "readme")
	checks := func(ws *core.Workspace) *core.Artifacts {
		return ws.Artifacts().FilterTypes([]string{"Check"})
	}

	// Loading the module and pulling the image come first, so that the timeout
	// falls in an evaluation.
	_, err := core.NewQuery(c).Container().From(alpineImage).Sync(ctx)
	require.NoError(t, err)
	for _, ws := range []*core.Workspace{before, after} {
		_, err = checks(ws).Items(ctx)
		require.NoError(t, err)
	}
	canceled, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = compareArtifactSelections(canceled, t, c, checks(after), checks(before))
	require.Error(t, err)
	require.Error(t, canceled.Err(), "the comparison failed before it was cut short: %v", err)

	got, err := compareArtifactSelections(ctx, t, c, checks(after), checks(before))
	require.NoError(t, err)
	require.Zero(t, got.AffectedCount, "%v", got.entries())
	require.Equal(t, 1, got.UnchangedCount)
}
