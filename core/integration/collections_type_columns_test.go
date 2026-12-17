package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"mvdan.cc/sh/v3/shell"
)

func (CollectionsSuite) TestDirectNestedCollectionTypeColumns(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main

type Collections struct{}
func (*Collections) Rows() *Rows { return &Rows{Keys: []string{"top", "bottom"}} }

// +collection
type Rows struct {
  // +keys
  Keys []string
}
func (*Rows) Get(row string) *Row {
  return &Row{Name: row, Columns: []string{"left", "right"}}
}

// +collection
type Row struct {
  Name string
  // +keys
  Columns []string
}
func (r *Row) Get(column string) *Cell { return &Cell{Row: r.Name, Column: column} }

type Cell struct { Row string; Column string }
// +check
func (*Cell) Check() error { panic("check must stay deferred") }
`
	base := goGitBase(t, c).
		WithDirectory("/work", collectionSource(c).WithNewFile("collections/main.go", source)).
		WithWorkdir("/work")
	type key struct{ Dimension, Key string }
	type item struct {
		URI           string
		DimensionKeys []key
	}
	var response struct {
		CurrentWorkspace struct {
			Artifacts struct {
				Cells struct {
					Dimensions []string
					Items      []item
				}
				Checks struct {
					Items    []item
					Matrices []struct {
						Name       string
						Dimensions []string
						Count      int
					}
					FilterURI struct {
						Items    []item
						Matrices []struct{ Count int }
					}
				}
			}
		}
	}
	out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace { artifacts {
  cells: filterTypes(types: ["CollectionsCell"]) {
    dimensions(all: true)
    items { uri dimensionKeys { dimension key } }
  }
  checks: filterTypes(types: ["Check"]) {
    matrices { name dimensions count }
    filterUri(uri: "dag://#CollectionsCell.check&collections-row=top") {
      items { uri }
      matrices { count }
    }
    items { uri dimensionKeys { dimension key } }
  }
} } }`, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	cells := response.CurrentWorkspace.Artifacts.Cells
	require.Equal(t, []string{"CollectionsRow", "CollectionsRows"}, cells.Dimensions)
	require.Len(t, cells.Items, 4)
	checks := response.CurrentWorkspace.Artifacts.Checks
	require.Len(t, checks.Matrices, 1)
	require.Equal(t, "CollectionsCell.check", checks.Matrices[0].Name)
	require.Equal(t, cells.Dimensions, checks.Matrices[0].Dimensions)
	require.Len(t, checks.Items, 4)
	require.Equal(t, len(checks.Items), checks.Matrices[0].Count)
	require.Len(t, checks.FilterURI.Items, 2)
	require.Len(t, checks.FilterURI.Matrices, 1)
	require.Equal(t, len(checks.FilterURI.Items), checks.FilterURI.Matrices[0].Count)
	want := []map[string]string{}
	for _, row := range []string{"top", "bottom"} {
		for _, column := range []string{"left", "right"} {
			want = append(want, map[string]string{"CollectionsRows": row, "CollectionsRow": column})
		}
	}
	coordinateMaps := func(items []item) []map[string]string {
		result := make([]map[string]string, len(items))
		for i, item := range items {
			result[i] = map[string]string{}
			for _, coordinate := range item.DimensionKeys {
				_, duplicate := result[i][coordinate.Dimension]
				require.False(t, duplicate, "repeated coordinate: %s", coordinate.Dimension)
				result[i][coordinate.Dimension] = coordinate.Key
			}
		}
		return result
	}
	require.ElementsMatch(t, want, coordinateMaps(cells.Items))
	require.ElementsMatch(t, want, coordinateMaps(response.CurrentWorkspace.Artifacts.Checks.Items))
	out, err = base.With(daggerExec("list", "collections-cells", "-a")).Stdout(ctx)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 9)
	require.Equal(t, []string{"CollectionsCell", "4"}, strings.Fields(lines[0]))
	require.Equal(t, []string{"COLLECTIONS-ROW", "COLLECTIONS-CELL"}, strings.Fields(lines[1]))
	require.Equal(t, []string{"bottom", "left"}, strings.Fields(lines[3]))
	require.Equal(t, []string{"right"}, strings.Fields(lines[4]))
	require.Equal(t, []string{"top", "left"}, strings.Fields(lines[5]))
	require.Equal(t, []string{"right"}, strings.Fields(lines[6]))
	out, err = base.With(daggerExec("list", "collections-cells", "-a", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	links := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, links, 4)
	group, err := base.With(daggerExec("list", "--type=CollectionsCell", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Len(t, strings.Fields(group), 1)
	replayedGroup, err := base.With(daggerExec("list", "-a", "-f=link", strings.TrimSpace(group))).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, links, strings.Fields(replayedGroup))
	apiByLink := map[string]item{}
	for _, cell := range cells.Items {
		apiByLink[cell.URI] = cell
	}
	require.Len(t, apiByLink, 4)
	for _, link := range links {
		expected, exists := apiByLink[link]
		require.True(t, exists, "CLI link is absent from API rows: %s", link)

		out, err := base.With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{ currentWorkspace { artifacts {
  filterUri(uri: %q) { items { uri dimensionKeys { dimension key } } }
} } }`, link), "-m", "core")).Stdout(ctx)
		require.NoError(t, err)
		var replay struct {
			CurrentWorkspace struct {
				Artifacts struct{ FilterURI struct{ Items []item } }
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &replay))
		require.Len(t, replay.CurrentWorkspace.Artifacts.FilterURI.Items, 1)
		require.ElementsMatch(t, expected.DimensionKeys, replay.CurrentWorkspace.Artifacts.FilterURI.Items[0].DimensionKeys)
	}

	out, err = base.With(daggerExec("list", "collections-cells", "-a", "-f=cli")).Stdout(ctx)
	require.NoError(t, err)
	commands := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, commands, 4)
	replayed := []string{}
	for _, command := range commands {
		args, err := shell.Fields(command, nil)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(args), 3)
		require.Equal(t, []string{"dagger", "list", "collections-cells"}, args[:3])
		args = append(args[1:], "-a", "-f=link")
		out, err := base.With(daggerExec(args...)).Stdout(ctx)
		require.NoError(t, err)
		selected := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, selected, 1)
		replayed = append(replayed, selected[0])
	}
	require.ElementsMatch(t, links, replayed)
}

func (CollectionsSuite) TestCrossModuleCollectionLabelsStayStable(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main
import "dagger/%s/internal/dagger"

type %s struct{}
func (*%s) %s() *%s { return &%s{Keys: []string{"one", "two"}} }

// +collection
type %s struct {
  // +keys
  Keys []string
}
func (*%s) Get(name string) *dagger.File { panic("file must stay deferred") }
`
	dir := collectionSource(c).
		WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n[modules.beta]\nsource = \"./beta\"\n")
	for _, module := range []struct{ name, root, collection string }{
		{"alpha", "Alpha", "Packages"}, {"beta", "Beta", "Dependencies"},
	} {
		dir = dir.
			WithNewFile(module.name+"/dagger.json", fmt.Sprintf(`{"name":%q,"engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`, module.name)).
			WithNewFile(module.name+"/go.mod", "module dagger/"+module.name+"\n\ngo 1.26.6\n").
			WithNewFile(module.name+"/main.go", fmt.Sprintf(source, module.name, module.root, module.root, module.collection, module.collection, module.collection, module.collection, module.collection))
	}
	base := goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work")
	type definition struct{ Identifier, Name, Kind string }
	type selection struct {
		Dimensions           []string
		DimensionDefinitions []definition
		Items                []struct {
			URI           string
			DimensionKeys []struct{ Dimension, Key string }
		}
	}
	out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  all: artifacts { filterTypes(types: ["File"]) {
    dimensions(all: true)
    dimensionDefinitions { identifier name kind }
    items { uri dimensionKeys { dimension key } }
  } }
  module: artifacts { filterUri(uri: "dag://?module=alpha") { filterTypes(types: ["File"]) {
    dimensions(all: true)
    dimensionDefinitions { identifier name kind }
    items { uri dimensionKeys { dimension key } }
  } } }
  source: artifacts(include: ["alpha"]) { filterTypes(types: ["File"]) {
    dimensions(all: true)
    dimensionDefinitions { identifier name kind }
    items { uri dimensionKeys { dimension key } }
  } }
  betaSource: artifacts(include: ["beta"]) { filterTypes(types: ["File"]) {
    dimensions(all: true)
    dimensionDefinitions { identifier name kind }
    items { uri dimensionKeys { dimension key } }
  } }
  empty: artifacts { filterDimensionKeys(dimension: "module", keys: []) {
    dimensions(all: true)
    items { uri dimensionKeys { dimension key } }
  } }
} }`, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	var decoded struct {
		CurrentWorkspace struct {
			All    struct{ FilterTypes selection }
			Module struct {
				FilterURI struct{ FilterTypes selection }
			}
			Source     struct{ FilterTypes selection }
			BetaSource struct{ FilterTypes selection }
			Empty      struct{ FilterDimensionKeys selection }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	all := decoded.CurrentWorkspace.All.FilterTypes
	module := decoded.CurrentWorkspace.Module.FilterURI.FilterTypes
	sourceSelection := decoded.CurrentWorkspace.Source.FilterTypes
	require.Len(t, all.Items, 4)
	empty := decoded.CurrentWorkspace.Empty.FilterDimensionKeys
	require.Empty(t, empty.Items)
	require.ElementsMatch(t, []string{"AlphaPackages", "BetaDependencies"}, all.Dimensions)
	require.Empty(t, empty.Dimensions)
	for _, selected := range []selection{module, sourceSelection} {
		require.Equal(t, []string{"AlphaPackages"}, selected.Dimensions)
	}
	// Fields of one query resolve at once. Each includes its own module, and
	// reads the modules the other loads no more than the workspace's.
	betaSelection := decoded.CurrentWorkspace.BetaSource.FilterTypes
	require.Equal(t, []string{"BetaDependencies"}, betaSelection.Dimensions)
	require.Len(t, betaSelection.Items, 2)
	for _, item := range betaSelection.Items {
		require.NotEmpty(t, item.DimensionKeys)
		for _, key := range item.DimensionKeys {
			require.Equal(t, "BetaDependencies", key.Dimension)
		}
	}
	for _, selected := range []selection{all, module, sourceSelection} {
		labels := map[string]string{}
		for _, definition := range selected.DimensionDefinitions {
			if definition.Kind == "COLLECTION" {
				labels[definition.Identifier] = definition.Name
			}
		}
		require.Equal(t, "alpha-packages", labels["AlphaPackages"])
		if len(selected.Items) == 4 {
			require.Equal(t, "beta-dependencies", labels["BetaDependencies"])
		}
	}
	for _, selected := range []selection{module, sourceSelection} {
		require.Len(t, selected.Items, 2)
		for _, item := range selected.Items {
			found := false
			for _, candidate := range all.Items {
				if slices.Equal(candidate.DimensionKeys, item.DimensionKeys) {
					require.Equal(t, candidate.URI, item.URI)
					found = true
				}
			}
			require.True(t, found, "filtered coordinates are absent from full selection: %v", item.DimensionKeys)
		}
	}
	out, err = base.With(daggerExec("list", "files", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#File\n", out)

	out, err = base.With(daggerExec("list", "alpha-packages", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	link := strings.TrimSpace(out)
	require.Equal(t, "dag://#File&alpha-packages", link)

	rows, err := base.With(daggerExec("list", "alpha-packages", "-a", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{module.Items[0].URI, module.Items[1].URI}, strings.Fields(rows))
	out, err = base.With(daggerExec("list", "-a", "-f=link", link)).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, strings.Fields(rows), strings.Fields(out))

	for _, tc := range []struct {
		args, columns []string
	}{
		{[]string{"list", "files", "-a"}, []string{"ALPHA-PACKAGES", "BETA-DEPENDENCIES"}},
		{[]string{"list", "files", "-a", "--module=alpha"}, []string{"ALPHA-PACKAGES"}},
	} {
		out, err := base.With(daggerExec(tc.args...)).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.SplitN(out, "\n", 3)
		require.Len(t, lines, 3)
		require.ElementsMatch(t, tc.columns, strings.Fields(lines[1]))
	}

	// A workspace of alpha alone labels and addresses the collection as the
	// workspace of alpha and beta does: installing beta renames nothing.
	alone := base.WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n")
	out, err = alone.With(daggerExec("list", "alpha-packages", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, link, strings.TrimSpace(out))
	out, err = alone.With(daggerExec("list", "alpha-packages", "-a", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, strings.Fields(rows), strings.Fields(out))
	out, err = alone.With(daggerExec("list", "files", "-a")).Stdout(ctx)
	require.NoError(t, err)
	lines := strings.SplitN(out, "\n", 3)
	require.Len(t, lines, 3)
	require.ElementsMatch(t, []string{"ALPHA-PACKAGES"}, strings.Fields(lines[1]))
}

var loadedModulePattern = regexp.MustCompile(`load module: (\S+)`)

// loadedModules lists the workspace modules that the session of a plain
// progress output loaded, once each and sorted.
func loadedModules(out string, modules ...string) []string {
	var loaded []string
	for _, match := range loadedModulePattern.FindAllStringSubmatch(out, -1) {
		if slices.Contains(modules, match[1]) && !slices.Contains(loaded, match[1]) {
			loaded = append(loaded, match[1])
		}
	}
	slices.Sort(loaded)
	return loaded
}

// A discovery with an include loads only the modules it includes. A module that
// the include does not name is neither loaded nor reported when it is broken,
// and a discovery with no include loads every module.
func (CollectionsSuite) TestIncludedDiscoveryLoadsOnlyTheIncludedModules(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	check := func(name string) string {
		return fmt.Sprintf("package main\ntype %s struct{}\n// +check\nfunc (*%s) Verify() error { panic(\"check must stay deferred\") }\n", name, name)
	}
	dir := collectionSource(c).
		WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n[modules.beta]\nsource = \"./beta\"\n[modules.gamma]\nsource = \"./gamma\"\n")
	for _, module := range []struct{ name, source string }{
		{"alpha", check("Alpha")},
		{"beta", "package main\ntype Beta struct{}\nthis is invalid Go\n"},
		{"gamma", check("Gamma")},
	} {
		dir = dir.
			WithNewFile(module.name+"/dagger.json", fmt.Sprintf(`{"name":%q,"engineVersion":"v1.0.0-beta.26","sdk":{"source":"go"},"source":"."}`, module.name)).
			WithNewFile(module.name+"/go.mod", "module dagger/"+module.name+"\n\ngo 1.26.6\n").
			WithNewFile(module.name+"/main.go", module.source)
	}
	base := goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work").WithEnvVariable("NO_COLOR", "1")
	discover := func(ctx context.Context, t *testctx.T, artifacts string) string {
		t.Helper()
		out, err := base.WithExec([]string{"dagger", "--progress=plain", "-vvv", "query", "-m", "core"}, core.ContainerWithExecOpts{
			Stdin: `{ currentWorkspace { ` + artifacts + ` { items { path loadError } } } }`,
		}).CombinedOutput(ctx)
		require.NoError(t, err, out)
		return out
	}

	t.Run("one module", func(ctx context.Context, t *testctx.T) {
		out := discover(ctx, t, `artifacts(include: ["alpha"])`)
		require.Equal(t, []string{"alpha"}, loadedModules(out, "alpha", "beta", "gamma"), out)
		require.NotContains(t, out, "this is invalid Go")
	})
	t.Run("two modules", func(ctx context.Context, t *testctx.T) {
		out := discover(ctx, t, `artifacts(include: ["alpha", "gamma"])`)
		require.Equal(t, []string{"alpha", "gamma"}, loadedModules(out, "alpha", "beta", "gamma"), out)
	})
	t.Run("no include", func(ctx context.Context, t *testctx.T) {
		out := discover(ctx, t, `artifacts`)
		require.Equal(t, []string{"alpha", "beta", "gamma"}, loadedModules(out, "alpha", "beta", "gamma"), out)
	})
}

// Two installs of one module supply checks, and the settings skip all the
// checks of one. The rows that remain are the same whether the whole workspace
// or only the install that remains is loaded.
func (CollectionsSuite) TestSkippedInstallLeavesTheScopedListingEqualToTheWholeWorkspaces(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main

type Coll struct{}
func (*Coll) Samples() *Samples { return &Samples{Keys: []string{"one", "two"}} }

// +collection
type Samples struct {
  // +keys
  Keys []string
}
func (*Samples) Get(name string) *Sample { return &Sample{} }

type Sample struct{}
// +check
func (*Sample) Verify() error { panic("check must stay deferred") }
`
	dir := core.NewQuery(c).Directory().
		WithNewFile("coll/dagger.json", `{"name":"coll","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("coll/go.mod", "module dagger/coll\n\ngo 1.26.6\n").
		WithNewFile("coll/main.go", source)
	base := goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work")
	type listing struct{ Items []struct{ URI string } }
	rows := func(config string) (full, first listing) {
		out, err := base.WithNewFile("dagger.toml", config).With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  full: artifacts { filterTypes(types: ["Check"]) { items { uri } } }
  first: artifacts(include: ["first"]) { filterTypes(types: ["Check"]) { items { uri } } }
} }`, "-m", "core")).Stdout(ctx)
		require.NoError(t, err)
		var decoded struct {
			CurrentWorkspace struct {
				Full  struct{ FilterTypes listing }
				First struct{ FilterTypes listing }
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		return decoded.CurrentWorkspace.Full.FilterTypes, decoded.CurrentWorkspace.First.FilterTypes
	}

	t.Run("both installs supply the matrix", func(ctx context.Context, t *testctx.T) {
		full, _ := rows("[modules.first]\nsource = \"./coll\"\n[modules.second]\nsource = \"./coll\"\n")
		require.Len(t, full.Items, 4)
		for _, item := range full.Items {
			require.Regexp(t, `^dag://#(First|Second)Sample\.verify&(first|second)-sample=(one|two)$`, item.URI)
		}
	})
	t.Run("one install's checks are skipped", func(ctx context.Context, t *testctx.T) {
		full, first := rows("[modules.first]\nsource = \"./coll\"\n[modules.second]\nsource = \"./coll\"\ncheck.skip = [\"samples\"]\n")
		require.Len(t, full.Items, 2)
		require.Equal(t, full, first)
		for _, item := range full.Items {
			require.Regexp(t, `^dag://#FirstSample\.verify&first-sample=(one|two)$`, item.URI)
		}
	})
}

// A collection of core items, such as Files, is labelled by its collection
// type. Its item type's name still binds as an input to the collection, as it
// did when that name labelled it: ?file=one selects the key one of the only
// collection of Files, and does not bind to the File type, which expects a path.
func (CollectionsSuite) TestItemTypeNameBindsToTheOnlyCollectionOfThatItem(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main

import "dagger/alpha/internal/dagger"

type Alpha struct{}
func (*Alpha) Packages() *Packages { return &Packages{Keys: []string{"one", "two"}} }

// +collection
type Packages struct {
  // +keys
  Keys []string
}
func (*Packages) Get(name string) *dagger.File {
	return dag.Directory().WithNewFile(name+".txt", name).File(name + ".txt")
}
`
	base := goGitBase(t, c).WithDirectory("/work", core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n").
		WithNewFile("alpha/dagger.json", `{"name":"alpha","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("alpha/go.mod", "module dagger/alpha\n\ngo 1.26.6\n").
		WithNewFile("alpha/main.go", source)).WithWorkdir("/work")
	out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace { artifacts { filterTypes(types: ["File"]) {
  dimensionDefinitions { identifier name kind }
  all: items { uri }
  bound: filterUri(uri: "?file=one") { items { uri dimensionKeys { dimension key } } }
} } } }`, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	var decoded struct {
		CurrentWorkspace struct {
			Artifacts struct {
				FilterTypes struct {
					DimensionDefinitions []struct{ Identifier, Name, Kind string }
					All                  []struct{ URI string }
					Bound                struct {
						Items []struct {
							URI           string
							DimensionKeys []struct{ Dimension, Key string }
						}
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	selection := decoded.CurrentWorkspace.Artifacts.FilterTypes
	labels := map[string]string{}
	for _, definition := range selection.DimensionDefinitions {
		if definition.Kind == "COLLECTION" {
			labels[definition.Identifier] = definition.Name
		}
	}
	require.Equal(t, map[string]string{"AlphaPackages": "alpha-packages"}, labels, "the label stays the collection type's")
	require.Len(t, selection.All, 2)
	require.Len(t, selection.Bound.Items, 1, "file=one binds to the collection, not to the File type")
	require.Len(t, selection.Bound.Items[0].DimensionKeys, 1)
	require.Equal(t, "AlphaPackages", selection.Bound.Items[0].DimensionKeys[0].Dimension)
	require.Equal(t, "one", selection.Bound.Items[0].DimensionKeys[0].Key)
}

// A collection is labelled by its item type only when its own module defines
// both types and defines no other collection type of that item type. Two
// collection types of one module that share an item type are each labelled by
// their collection type.
func (CollectionsSuite) TestCollectionsSharingAnItemTypeKeepTheirTypeLabels(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const members = `package main

type Staff struct{}
func (*Staff) Members() *Members { return &Members{Keys: []string{"one"}} }

// +collection
type Members struct {
  // +keys
  Keys []string
}
func (*Members) Get(name string) *Member { return &Member{} }

type Member struct{}
// +check
func (*Member) Verify() error { panic("check must stay deferred") }
`
	const peers = `
func (*Staff) Peers() *PeerMembers { return &PeerMembers{Keys: []string{"two"}} }

// +collection
type PeerMembers struct {
  // +keys
  Keys []string
}
func (*PeerMembers) Get(name string) *Member { return &Member{} }
`
	labels := func(ctx context.Context, t *testctx.T, source string) map[string]string {
		t.Helper()
		dir := collectionSource(c).
			WithNewFile("dagger.toml", "[modules.staff]\nsource = \"./staff\"\n").
			WithNewFile("staff/dagger.json", `{"name":"staff","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
			WithNewFile("staff/go.mod", "module dagger/staff\n\ngo 1.26.6\n").
			WithNewFile("staff/main.go", source)
		out, err := goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work").
			With(workspaceSelectionDaggerQuery(`{ currentWorkspace { artifacts {
  dimensionDefinitions { identifier name kind }
} } }`, "-m", "core")).Stdout(ctx)
		require.NoError(t, err)
		var decoded struct {
			CurrentWorkspace struct {
				Artifacts struct {
					DimensionDefinitions []struct{ Identifier, Name, Kind string }
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		got := map[string]string{}
		for _, definition := range decoded.CurrentWorkspace.Artifacts.DimensionDefinitions {
			if definition.Kind == "COLLECTION" {
				got[definition.Identifier] = definition.Name
			}
		}
		return got
	}

	t.Run("one collection type of the item type", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, map[string]string{"StaffMembers": "staff-member"}, labels(ctx, t, members))
	})
	t.Run("two collection types of the item type", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, map[string]string{
			"StaffMembers":     "staff-members",
			"StaffPeerMembers": "staff-peer-members",
		}, labels(ctx, t, members+peers))
	})
}

func (CollectionsSuite) TestFullSchemaIncludesExcludeUnrelatedLoadFailure(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := collectionSource(c).
		WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n[modules.beta]\nsource = \"./beta\"\n").
		WithNewFile("alpha/dagger.json", `{"name":"alpha","engineVersion":"v1.0.0-beta.26","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("alpha/go.mod", "module dagger/alpha\n\ngo 1.26.6\n").
		WithNewFile("alpha/main.go", `package main
type Alpha struct{}
// +check
func (*Alpha) Verify() error { panic("check must stay deferred") }
`).
		WithNewFile("beta/dagger.json", `{"name":"beta","engineVersion":"v1.0.0-beta.26","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("beta/go.mod", "module dagger/beta\n\ngo 1.26.6\n").
		WithNewFile("beta/main.go", "package main\ntype Beta struct{}\nthis is invalid Go\n")
	base := goGitBase(t, c).WithDirectory("/work", source).WithWorkdir("/work")
	out, err := base.With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  alpha: artifacts(include: ["alpha"]) { items { path loadError } }
  full: artifacts { items { path loadError } }
} }`, "-m", "core")).Stdout(ctx)
	require.NoError(t, err)
	type item struct {
		Path      []string
		LoadError string
	}
	var response struct {
		CurrentWorkspace struct {
			Alpha, Full struct{ Items []item }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	require.Equal(t, []item{{Path: []string{"alpha", "verify"}}}, response.CurrentWorkspace.Alpha.Items)
	require.Len(t, response.CurrentWorkspace.Full.Items, 2)
	foundBeta := false
	for _, row := range response.CurrentWorkspace.Full.Items {
		if row.Path[0] == "beta" {
			foundBeta = true
			require.Equal(t, []string{"beta", "load"}, row.Path)
			require.NotEmpty(t, row.LoadError)
		} else {
			require.Equal(t, item{Path: []string{"alpha", "verify"}}, row)
		}
	}
	require.True(t, foundBeta, "full discovery must retain the beta load failure")

	t.Run("load diagnostics leave collection fields deferred", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			WithNewFile("dagger.toml", "[modules.collections]\nsource = \"./collections\"\nmain = true\n[modules.beta]\nsource = \"./beta\"\n").
			WithNewFile("collections/main.go", collectionGoSource+`
func (*Collections) Unreadable() *Items { panic("unrelated collection evaluated") }
func (*Item) Load() *dagger.File { return nil }
`).
			With(daggerExecFail("generate", "-l", "--require-load")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
		require.Contains(t, out, `loading module "/work/beta"`)
		require.NotContains(t, out, "unrelated collection evaluated")
	})
}

func (CollectionsSuite) TestSharedRowAndCellCheckAddresses(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main

type Collections struct{}
func (*Collections) Rows() *Rows { return &Rows{Keys: []string{"top"}} }

// +collection
type Rows struct {
  // +keys
  Keys []string
}
func (*Rows) Get(row string) *Row { return &Row{Keys: []string{"left", "right"}} }

// +collection
type Row struct {
  // +keys
  Keys []string
}
func (*Row) Get(column string) *Cell { return &Cell{} }
// +check
func (*Row) Check() { panic("row check must stay deferred") }

type Cell struct{}
// +check
func (*Cell) Check() { panic("cell check must stay deferred") }
`
	base := goGitBase(t, c).
		WithDirectory("/work", collectionSource(c).WithNewFile("collections/main.go", source)).
		WithWorkdir("/work")
	for _, expanded := range []bool{false, true} {
		t.Run(fmt.Sprintf("expanded=%t", expanded), func(ctx context.Context, t *testctx.T) {
			args := []string{"check", "-l"}
			want := []string{"dag://#CollectionsRow.check", "dag://#CollectionsCell.check"}
			if expanded {
				args = append(args, "-a")
				want = []string{
					"dag://#CollectionsRow.check&collections-row=top",
					"dag://#CollectionsCell.check&collections-row=top&collections-cell=left",
					"dag://#CollectionsCell.check&collections-row=top&collections-cell=right",
				}
			}
			out, err := base.With(daggerExec(append(slices.Clone(args), "-f=link")...)).Stdout(ctx)
			require.NoError(t, err)
			links := strings.Split(strings.TrimSpace(out), "\n")
			require.ElementsMatch(t, want, links)
			for _, link := range links {
				out, err := base.With(daggerExec(append(slices.Clone(args), "-f=link", link)...)).Stdout(ctx)
				require.NoError(t, err)
				require.Equal(t, link+"\n", out)
				if expanded {
					out, err := base.With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{ currentWorkspace { artifacts {
  filterUri(uri: %q) { items { uri } }
} } }`, link), "-m", "core")).Stdout(ctx)
					require.NoError(t, err)
					var response struct {
						CurrentWorkspace struct {
							Artifacts struct {
								FilterURI struct{ Items []struct{ URI string } }
							}
						}
					}
					require.NoError(t, json.Unmarshal([]byte(out), &response))
					require.Len(t, response.CurrentWorkspace.Artifacts.FilterURI.Items, 1)
					require.Equal(t, link, response.CurrentWorkspace.Artifacts.FilterURI.Items[0].URI)
				}
			}
			out, err = base.With(daggerExec(append(slices.Clone(args), "-f=cli")...)).Stdout(ctx)
			require.NoError(t, err)
			commands := strings.Split(strings.TrimSpace(out), "\n")
			require.Len(t, commands, len(want))
			replayed := []string{}
			for _, command := range commands {
				commandArgs, err := shell.Fields(command, nil)
				require.NoError(t, err)
				require.Equal(t, []string{"dagger", "check"}, commandArgs[:2])
				commandArgs = append(commandArgs[1:], "-l", "-f=link")
				if expanded {
					commandArgs = append(commandArgs, "-a")
				}
				out, err := base.With(daggerExec(commandArgs...)).Stdout(ctx)
				require.NoError(t, err)
				selected := strings.Split(strings.TrimSpace(out), "\n")
				require.Len(t, selected, 1)
				replayed = append(replayed, selected[0])
			}
			require.ElementsMatch(t, links, replayed)
		})
	}
}

// Two installs whose names join at a word boundary share a schema type name:
// alpha's TeamSamples and alpha-team's Samples are both AlphaTeamSamples. The
// engine does not detect it. The whole workspace then qualifies the keys of the
// collection with the install names, and a listing that loads one install
// cannot, so the address of a row depends on what the session loads. A skipped
// install does not change that: its checks leave the listing, and the other
// install's keys keep their qualifier in the whole workspace.
//
// A matrix include loads both installs, because the names of both begin the
// matrix's type, so its rows are the whole workspace's. A matrix of the type
// that alpha's nested collection of Parts holds starts with alpha only: it
// loads alpha alone, and lists the outer key without the install's qualifier.
func (CollectionsSuite) TestCollidingInstallNamesQualifyKeysOnlyInTheWholeWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const source = `package main

type %[1]s struct{}
func (*%[1]s) Samples() *%[2]s { return &%[2]s{Keys: []string{"one", "two"}} }

// +collection
type %[2]s struct {
  // +keys
  Keys []string
}
func (*%[2]s) Get(name string) *%[3]s { return &%[3]s{} }

type %[3]s struct{}
// +check
func (*%[3]s) Verify() error { panic("check must stay deferred") }
%[4]s`
	const parts = `
func (*TeamSample) Parts() *Parts { return &Parts{Keys: []string{"x", "y"}} }

// +collection
type Parts struct {
  // +keys
  Keys []string
}
func (*Parts) Get(name string) *Part { return &Part{} }

type Part struct{}
// +check
func (*Part) Verify() error { panic("check must stay deferred") }
`
	base := goGitBase(t, c).WithDirectory("/work", core.NewQuery(c).Directory()).WithWorkdir("/work")
	for _, module := range []struct{ name, root, collection, item, extra string }{
		{"alpha", "Alpha", "TeamSamples", "TeamSample", parts},
		{"alpha-team", "AlphaTeam", "Samples", "Sample", ""},
	} {
		base = base.
			WithNewFile(module.name+"/dagger.json", fmt.Sprintf(`{"name":%q,"engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`, module.name)).
			WithNewFile(module.name+"/go.mod", "module dagger/"+module.name+"\n\ngo 1.26.6\n").
			WithNewFile(module.name+"/main.go", fmt.Sprintf(source, module.root, module.collection, module.item, module.extra))
	}
	// rows lists the checks of the whole workspace and of each install, and the
	// matrices of the sample and of the part, with the module the session loaded.
	type rowSet struct{ full, alpha, team, matrix, nested []string }
	rows := func(config string) rowSet {
		out, err := base.WithNewFile("dagger.toml", config).With(workspaceSelectionDaggerQuery(`{ currentWorkspace {
  full: artifacts { filterTypes(types: ["Check"]) { items { uri } } }
  alpha: artifacts(include: ["alpha"]) { filterTypes(types: ["Check"]) { items { uri } } }
  team: artifacts(include: ["alpha-team"]) { filterTypes(types: ["Check"]) { items { uri } } }
  matrix: artifacts(include: ["dag://#AlphaTeamSample.verify"]) { items { uri } }
  nested: artifacts(include: ["dag://#AlphaPart.verify"]) { items { uri } }
} }`, "-m", "core")).Stdout(ctx)
		require.NoError(t, err)
		uris := matrixURIs(t, out)
		return rowSet{uris["full"], uris["alpha"], uris["team"], uris["matrix"], uris["nested"]}
	}
	// samples keeps the rows of the sample matrix, as the parts' rows are
	// listed beside them.
	samples := func(uris []string) []string {
		kept := []string{}
		for _, uri := range uris {
			if strings.HasPrefix(uri, "dag://#AlphaTeamSample.verify") {
				kept = append(kept, uri)
			}
		}
		return kept
	}
	partRows := func(uris []string) []string {
		kept := []string{}
		for _, uri := range uris {
			if strings.HasPrefix(uri, "dag://#AlphaPart.verify") {
				kept = append(kept, uri)
			}
		}
		return kept
	}
	const row = "dag://#AlphaTeamSample.verify&alpha-team-sample="
	bare := []string{row + "one", row + "two"}

	t.Run("both installs", func(ctx context.Context, t *testctx.T) {
		got := rows("[modules.alpha]\nsource = \"./alpha\"\n[modules.alpha-team]\nsource = \"./alpha-team\"\n")
		qualified := []string{row + "alpha.one", row + "alpha.two", row + "alpha-team.one", row + "alpha-team.two"}
		require.ElementsMatch(t, qualified, samples(got.full))
		require.ElementsMatch(t, bare, samples(got.alpha))
		require.ElementsMatch(t, bare, samples(got.team))
		require.ElementsMatch(t, qualified, got.matrix, "the matrix loads both installs, as the whole workspace does")

		// The nested matrix starts with alpha's name only, so it loads alpha
		// alone and its outer key has no qualifier. The whole workspace's has it.
		require.Len(t, partRows(got.full), 4)
		for _, uri := range partRows(got.full) {
			require.Regexp(t, `alpha-team-sample=alpha\.(one|two)&`, uri)
		}
		require.Len(t, got.nested, 4)
		for _, uri := range got.nested {
			require.Regexp(t, `alpha-team-sample=(one|two)&`, uri)
		}
		require.ElementsMatch(t, partRows(got.alpha), got.nested)
	})
	t.Run("one install's checks are skipped", func(ctx context.Context, t *testctx.T) {
		got := rows("[modules.alpha]\nsource = \"./alpha\"\n[modules.alpha-team]\nsource = \"./alpha-team\"\ncheck.skip = [\"samples\"]\n")
		require.ElementsMatch(t, []string{row + "alpha.one", row + "alpha.two"}, samples(got.full))
		require.ElementsMatch(t, bare, samples(got.alpha))
		require.Empty(t, got.team)
		require.ElementsMatch(t, samples(got.full), got.matrix)
	})
}

// matrixModule is a Go module of a workspace for the discovery tests.
type matrixModule struct{ name, source string }

// matrixWorkspace is a workspace that installs each module from its own
// directory, with config after the installs.
func matrixWorkspace(t *testctx.T, c *dagger.Client, config string, modules ...matrixModule) *core.Container {
	t.Helper()
	dir := core.NewQuery(c).Directory()
	toml := ""
	for _, module := range modules {
		toml += fmt.Sprintf("[modules.%s]\nsource = \"./%[1]s\"\n", module.name)
		dir = dir.
			WithNewFile(module.name+"/dagger.json", fmt.Sprintf(`{"name":%q,"engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`, module.name)).
			WithNewFile(module.name+"/go.mod", "module dagger/"+module.name+"\n\ngo 1.26.6\n").
			WithNewFile(module.name+"/main.go", module.source)
	}
	dir = dir.WithNewFile("dagger.toml", toml+config)
	return goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work").WithEnvVariable("NO_COLOR", "1")
}

// matrixDiscovery runs the query in a new session of ctr, and returns its
// result and its plain progress, which lists the modules the session loads.
func matrixDiscovery(ctx context.Context, t *testctx.T, ctr *core.Container, query string, args ...string) (result, progress string) {
	t.Helper()
	ran := ctr.WithExec(append([]string{"dagger", "--progress=plain", "-vvv", "query", "-m", "core"}, args...), core.ContainerWithExecOpts{Stdin: query})
	result, err := ran.Stdout(ctx)
	require.NoError(t, err)
	progress, err = ran.Stderr(ctx)
	require.NoError(t, err)
	return result, progress
}

// matrixURIs decodes the uris of the listings that a discovery query aliases.
func matrixURIs(t *testctx.T, result string) map[string][]string {
	t.Helper()
	var decoded struct {
		CurrentWorkspace map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal([]byte(result), &decoded), result)
	uris := map[string][]string{}
	for alias, raw := range decoded.CurrentWorkspace {
		var listing struct {
			FilterTypes *struct{ Items []struct{ URI string } }
			Items       []struct{ URI string }
		}
		require.NoError(t, json.Unmarshal(raw, &listing), alias)
		items := listing.Items
		if listing.FilterTypes != nil {
			items = listing.FilterTypes.Items
		}
		uris[alias] = []string{}
		for _, item := range items {
			uris[alias] = append(uris[alias], item.URI)
		}
	}
	return uris
}

// A discovery of a matrix loads the installs that can supply it: every type of
// a module starts with the module's name, so the matrix of AlphaSample can
// come from an install named alpha, and from none that the type's name does not
// begin with. A broken install that cannot supply it is neither loaded nor
// reported, so the rows are the ones that the install's own discovery lists.
func (CollectionsSuite) TestMatrixIncludeLoadsOnlyTheModulesThatCanSupplyIt(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const alpha = `package main

type Alpha struct{}
func (*Alpha) Samples() *Samples { return &Samples{Keys: []string{"one", "two"}} }

// +collection
type Samples struct {
  // +keys
  Keys []string
}
func (*Samples) Get(name string) *Sample { return &Sample{} }

type Sample struct{}
// +check
func (*Sample) Verify() error { panic("check must stay deferred") }
`
	const gamma = `package main

type Gamma struct{}
// +check
func (*Gamma) Verify() error { panic("check must stay deferred") }
`
	base := matrixWorkspace(t, c, "",
		matrixModule{"alpha", alpha},
		matrixModule{"beta", "package main\ntype Beta struct{}\nthis is invalid Go\n"},
		matrixModule{"gamma", gamma})
	all := []string{"alpha", "beta", "gamma"}
	want := []string{"dag://#AlphaSample.verify&alpha-sample=one", "dag://#AlphaSample.verify&alpha-sample=two"}

	t.Run("a matrix of one module", func(ctx context.Context, t *testctx.T) {
		query := `{ currentWorkspace {
  matrix: artifacts(include: ["dag://#AlphaSample.verify"]) { items { uri } }
  scoped: artifacts(include: ["alpha"]) { filterTypes(types: ["Check"]) { items { uri } } }
} }`
		result, progress := matrixDiscovery(ctx, t, base, query)
		require.Equal(t, []string{"alpha"}, loadedModules(progress, all...), progress)
		require.NotContains(t, progress, "this is invalid Go")
		uris := matrixURIs(t, result)
		require.ElementsMatch(t, want, uris["matrix"])
		require.ElementsMatch(t, want, uris["scoped"], "the rows are the install's own")
	})
	t.Run("the command line", func(ctx context.Context, t *testctx.T) {
		// dagger check includes the matrix of its address, and filters the
		// rows of the address after.
		ran := base.WithExec([]string{"dagger", "--progress=plain", "-vvv", "check", "-l", "--all", "-f=link", "dag://#AlphaSample.verify"})
		out, err := ran.Stdout(ctx)
		require.NoError(t, err)
		progress, err := ran.Stderr(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"alpha"}, loadedModules(progress, all...), progress)
		require.ElementsMatch(t, want, strings.Fields(out))
	})
	t.Run("a matrix and a path load every module", func(ctx context.Context, t *testctx.T) {
		// A path can name an item of a workspace main, whose module the loader
		// leaves out when the path's first segment is another install.
		_, progress := matrixDiscovery(ctx, t, base, `{ currentWorkspace {
  artifacts(include: ["gamma", "dag://#AlphaSample.verify"]) { items { path } }
} }`)
		require.Equal(t, all, loadedModules(progress, all...), progress)
	})
	t.Run("a matrix that no install supplies loads every module", func(ctx context.Context, t *testctx.T) {
		result, progress := matrixDiscovery(ctx, t, base, `{ currentWorkspace {
  artifacts(include: ["dag://#Typo.verify"]) { items { path loadError } }
} }`)
		require.Equal(t, all, loadedModules(progress, all...), progress)
		var decoded struct {
			CurrentWorkspace struct {
				Artifacts struct{ Items []struct{ LoadError *string } }
			}
		}
		require.NoError(t, json.Unmarshal([]byte(result), &decoded), result)
		require.True(t, slices.ContainsFunc(decoded.CurrentWorkspace.Artifacts.Items, func(item struct{ LoadError *string }) bool {
			return item.LoadError != nil && *item.LoadError != ""
		}), "the broken module's failure is listed, as it is in the whole workspace: %s", result)
	})
}

// A matrix that starts with a core type can come from any module, whatever the
// installs are named: a module named fi has the name that File starts with, and
// supplies none of the Files. Every module loads, so the Files of the other
// modules are listed as the whole workspace lists them.
func (CollectionsSuite) TestMatrixIncludeOfACoreTypeLoadsEveryModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const files = `package main

import "dagger/%s/internal/dagger"

type %s struct{}
func (*%s) %s() *%s { return &%s{Keys: []string{"one", "two"}} }

// +collection
type %s struct {
  // +keys
  Keys []string
}
func (*%s) Get(name string) *dagger.File {
	return dag.Directory().WithNewFile(name+".txt", name).File(name + ".txt")
}
`
	const fi = `package main

type Fi struct{}
// +check
func (*Fi) Verify() error { panic("check must stay deferred") }
`
	base := matrixWorkspace(t, c, "",
		matrixModule{"alpha", fmt.Sprintf(files, "alpha", "Alpha", "Alpha", "Packages", "Packages", "Packages", "Packages", "Packages")},
		matrixModule{"beta", fmt.Sprintf(files, "beta", "Beta", "Beta", "Dependencies", "Dependencies", "Dependencies", "Dependencies", "Dependencies")},
		matrixModule{"fi", fi})
	result, progress := matrixDiscovery(ctx, t, base, `{ currentWorkspace {
  matrix: artifacts(include: ["dag://#File"]) { items { uri } }
  whole: artifacts { filterTypes(types: ["File"]) { items { uri } } }
} }`)
	require.Equal(t, []string{"alpha", "beta", "fi"}, loadedModules(progress, "alpha", "beta", "fi"), progress)
	uris := matrixURIs(t, result)
	require.Len(t, uris["matrix"], 4)
	require.ElementsMatch(t, uris["whole"], uris["matrix"])
}

// A built-in SDK is installed as a module of the workspace whose source is a
// runtime name, and it provides an SDK. It is no module to load, and it has no
// types: a matrix of GoTests names go-tests as a candidate, and not the install
// named go, which would make the loader load every module.
func (CollectionsSuite) TestMatrixIncludeIgnoresABuiltinSDKInstall(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const goTests = `package main

type GoTests struct{}
// +check
func (*GoTests) Verify() error { panic("check must stay deferred") }
`
	base := matrixWorkspace(t, c, `
[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes."go-tests"]
is-module = true
`,
		matrixModule{"go-tests", goTests},
		matrixModule{"broken", "package main\ntype Broken struct{}\nthis is invalid Go\n"})
	result, progress := matrixDiscovery(ctx, t, base, `{ currentWorkspace {
  matrix: artifacts(include: ["dag://#GoTests.verify"]) { items { uri } }
} }`)
	require.Equal(t, []string{"go-tests"}, loadedModules(progress, "go-tests", "broken"), progress)
	require.Equal(t, []string{"dag://#GoTests.verify"}, matrixURIs(t, result)["matrix"])
}

// A module the client serves beside the workspace's installs (dagger -m) is no
// install of the workspace. A matrix of its types still lists it, when an
// install's name also begins the type's name.
func (CollectionsSuite) TestMatrixIncludeKeepsTheModulesOfTheClient(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := func(name, typeName string) *core.Directory {
		return core.NewQuery(c).Directory().
			WithNewFile("dagger.json", `{"name":"`+name+`","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", "\ntype "+typeName+" {\n  pub verify: Void @check {\n    null\n  }\n}\n")
	}
	base := goGitBase(t, c).
		WithDirectory("/work", core.NewQuery(c).Directory().
			WithNewFile("dagger.toml", "[modules.extra]\nsource = \"./extra\"\n").
			WithDirectory("extra", module("extra", "Extra"))).
		WithDirectory("/extra-a", module("extra-a", "ExtraA")).
		WithWorkdir("/work").WithEnvVariable("NO_COLOR", "1")
	// The client's module is the main module of the session, so its paths are
	// short (verify), and its address names it.
	ran := base.WithExec([]string{"dagger", "--progress=plain", "-vvv", "query", "-m", "/extra-a"}, core.ContainerWithExecOpts{
		Stdin: `{ currentWorkspace {
  matrix: artifacts(include: ["dag://#ExtraA.verify"]) { items { uri } }
  whole: artifacts { items { uri } }
} }`,
	})
	result, err := ran.Stdout(ctx)
	require.NoError(t, err)
	uris := matrixURIs(t, result)
	require.Contains(t, uris["whole"], "dag://#ExtraA.verify", "the whole workspace lists the client's module")
	require.Equal(t, []string{"dag://#ExtraA.verify"}, uris["matrix"])
}

// A path include that names an install keeps the module the client serves as
// its main: the paths of the main begin with an item of the module, not with
// its name, so a path that names the install docs can also be the main's own
// docs check.
func (CollectionsSuite) TestPathIncludeKeepsTheMainOfTheClient(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := func(name, source string) *core.Directory {
		return core.NewQuery(c).Directory().
			WithNewFile("dagger.json", `{"name":"`+name+`","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", source)
	}
	base := goGitBase(t, c).
		WithDirectory("/work", core.NewQuery(c).Directory().
			WithNewFile("dagger.toml", "[modules.docs]\nsource = \"./docs\"\n").
			WithDirectory("docs", module("docs", "\ntype Docs {\n  pub verify: Void @check {\n    null\n  }\n}\n"))).
		WithDirectory("/provider", module("provider", "\ntype Provider {\n  pub docs: Void @check {\n    null\n  }\n}\n")).
		WithWorkdir("/work").WithEnvVariable("NO_COLOR", "1")
	result, err := base.WithExec([]string{"dagger", "--progress=plain", "-vvv", "query", "-m", "/provider"}, core.ContainerWithExecOpts{
		Stdin: `{ currentWorkspace {
  path: artifacts(include: ["docs"]) { items { uri } }
  whole: artifacts { items { uri } }
} }`,
	}).Stdout(ctx)
	require.NoError(t, err)
	uris := matrixURIs(t, result)
	require.Contains(t, uris["whole"], "dag://#Provider.docs", "the whole workspace lists the client's module")
	require.ElementsMatch(t, []string{"dag://#Provider.docs", "dag://#Docs.verify"}, uris["path"])
}

// A setting names a File by the item type that the module's own collection
// of Files was labelled by: ?file=one binds to the only collection of Files,
// and the module that reads the setting evaluates it to the file's contents.
func (CollectionsSuite) TestItemTypeNameAliasResolvesInASetting(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const alpha = `package main

import "dagger/alpha/internal/dagger"

type Alpha struct{}
func (*Alpha) Packages() *Packages { return &Packages{Keys: []string{"one", "two"}} }

// +collection
type Packages struct {
  // +keys
  Keys []string
}
func (*Packages) Get(name string) *dagger.File {
	return dag.Directory().WithNewFile(name+".txt", name).File(name + ".txt")
}
`
	for _, tc := range []struct{ name, address string }{
		{"a path with the item type name", "dag+file://alpha/packages?file=one"},
		{"a matrix of the core type", "dag://#File&alpha-packages=one"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			dir := core.NewQuery(c).Directory().
				WithNewFile("dagger.toml", "[modules.alpha]\nsource = \"./alpha\"\n[modules.consumer]\nsource = \"./consumer\"\nsettings.input = \""+tc.address+"\"\n").
				WithNewFile("alpha/dagger.json", `{"name":"alpha","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
				WithNewFile("alpha/go.mod", "module dagger/alpha\n\ngo 1.26.6\n").
				WithNewFile("alpha/main.go", alpha).
				WithNewFile("consumer/dagger-module.toml", "name = \"consumer\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
				WithNewFile("consumer/main.dang", "type Consumer {\n  pub input: File!\n  pub contents: String! { input.contents }\n}\n")
			out, err := goGitBase(t, c).WithDirectory("/work", dir).WithWorkdir("/work").
				With(daggerExec("call", "consumer", "contents")).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "one", strings.TrimSpace(out))
		})
	}
}
