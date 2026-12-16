package core

import (
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/stretchr/testify/require"
)

func TestArtifactCanonicalLocalPath(t *testing.T) {
	module := &ModTreeNode{Name: "docker", Parent: &ModTreeNode{}}
	compose := &ModTreeNode{Name: "compose", Parent: module}
	projects := &ModTreeNode{Name: "projects", Parent: compose}
	project := &ModTreeNode{Name: "get", Parent: projects, CollectionDimension: &ArtifactDimension{Identifier: "/docker/compose/projects"}}
	services := &ModTreeNode{Name: "services", Parent: project}
	service := &ModTreeNode{Name: "get", Parent: services, CollectionDimension: &ArtifactDimension{Identifier: "/docker/compose/projects/services"}}
	health := &ModTreeNode{Name: "healthCheck", Parent: service}
	check := &ModTreeNode{Name: "run", Parent: health}
	for _, tc := range []struct {
		name string
		node *ModTreeNode
		want []string
	}{
		{name: "module root", node: module},
		{name: "module field", node: compose, want: []string{"compose"}},
		{name: "direct item", node: service},
		{name: "nearest item and literal fields", node: check, want: []string{"healthCheck", "run"}},
		{name: "collection function", node: &ModTreeNode{Name: "allServices", Parent: services}, want: []string{"services", "allServices"}},
		{name: "bound root", node: &ModTreeNode{Name: "boundAlias"}},
		{name: "bound field", node: &ModTreeNode{Name: "healthCheck", Parent: &ModTreeNode{Name: "boundAlias"}}, want: []string{"healthCheck"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := &Artifact{ModuleName: "docker", Node: tc.node, Path: tc.node.CLIPath(), TypeName: "Check"}
			require.Equal(t, tc.want, entry.LocalPath())
		})
	}

	module.WorkspaceMain = true
	entry := &Artifact{ModuleName: "docker", Node: check, Path: check.CommandCLIPath(), TypeName: "Check"}
	require.Equal(t, "healthCheck.run", entry.StaticDimensionKey("name"))
	bound := &Artifact{Node: &ModTreeNode{Name: "boundAlias"}, Path: []string{"bound-alias"}, TypeName: "Check"}
	require.Empty(t, bound.LocalPath())
}

func TestArtifactCanonicalLoadFailure(t *testing.T) {
	entry := &Artifact{ModuleName: "app", TypeName: "Check", Path: []string{"app", "load"},
		LoadFailure: &ModuleLoadFailure{Name: "app", Message: "module unavailable"}}
	require.Equal(t, []flattening.Coordinate{
		{Dimension: "module", Key: "app"}, {Dimension: "name", Key: "load"},
	}, entry.CanonicalCoordinates())
}

func TestArtifactCanonicalNameFilters(t *testing.T) {
	all := &Artifacts{Entries: []*Artifact{
		{ModuleName: "app", Path: []string{"app", "unit", "check"}, TypeName: "Check"},
		{ModuleName: "app", Path: []string{"app", "slow", "check"}, TypeName: "Check"},
	}}
	all.AllDimensions = all.DimensionDefinitions()
	selected, err := all.FilterDimensionKeys("name", []string{"unit.check"}).SchemaSelection()
	require.NoError(t, err)
	require.Len(t, selected.Entries, 1)
	require.Equal(t, []string{"app", "unit", "check"}, selected.Entries[0].Path)
	require.Empty(t, collectionDimensions(selected.Entries[0]))
	require.True(t, artifact.IsStaticDimension("name"))
	union, err := all.FilterDimensions([]string{"name", "unknown"}).SchemaSelection()
	require.NoError(t, err)
	require.Len(t, union.Entries, 2)
	keys, err := all.ExpandDimensionKeys(t.Context(), "name")
	require.NoError(t, err)
	require.Empty(t, keys)
}

func TestArtifactCanonicalNameFiltersKeepLoadFailures(t *testing.T) {
	failure := &Artifact{ModuleName: "broken", Path: []string{"broken", "load"}, TypeName: "Check", LoadFailure: &ModuleLoadFailure{}}
	all := &Artifacts{Entries: []*Artifact{failure}}
	selected, err := all.FilterDimensionKeys("name", []string{"unit.check"}).SchemaSelection()
	require.NoError(t, err)
	require.Equal(t, all.Entries, selected.Entries)
	empty, err := all.FilterDimensionKeys("name", []string{}).SchemaSelection()
	require.NoError(t, err)
	require.Empty(t, empty.Entries)
	all.exact = true
	exact, err := all.FilterDimensionKeys("name", []string{"unit.check"}).SchemaSelection()
	require.NoError(t, err)
	require.Empty(t, exact.Entries)
}

func TestArtifactCollectionNameAliasReservesStaticName(t *testing.T) {
	dimension := (*ArtifactDimension)((flattening.Collection{Fields: []string{"names"}, ItemType: "Name"}).Dimension("app", nil, nil))
	entry := &Artifact{ModuleName: "app", TypeName: "Check", Node: &ModTreeNode{
		Name: "run", Parent: &ModTreeNode{CollectionDimension: dimension},
	}}
	all := &Artifacts{Entries: []*Artifact{entry}}
	all.AllDimensions = all.DimensionDefinitions()
	require.NoError(t, all.NameEntries())
	require.Equal(t, "app-name", entry.dimensionName(dimension.Identifier))
	resolved, err := all.ResolveDimension(entry.dimensionName(dimension.Identifier))
	require.NoError(t, err)
	require.Equal(t, dimension.Identifier, resolved)
	resolved, err = all.ResolveDimension("name")
	require.NoError(t, err)
	require.Equal(t, artifact.NameDimension, resolved)
}

func TestArtifactNameEntriesUsesCompleteSchema(t *testing.T) {
	module := &ModTreeNode{Name: "app", Parent: &ModTreeNode{}}
	entry := func(field, collectionType, itemType string) *Artifact {
		dimension := (*ArtifactDimension)((flattening.Collection{Type: collectionType, ItemType: itemType, OwnItem: true}).CanonicalDimension())
		collection := &ModTreeNode{Name: field, Parent: module}
		item := &ModTreeNode{Name: "get", Parent: collection, CollectionDimension: dimension}
		return &Artifact{ModuleName: "app", TypeName: "Check", Path: []string{"app", field, "check"}, Node: &ModTreeNode{Name: "check", Parent: item}}
	}
	packages := entry("packages", "Packages", "Package")
	dependencies := entry("dependencies", "Dependencies", "Package")
	tests := entry("tests", "Tests", "Test")
	all := &Artifacts{Entries: []*Artifact{packages, dependencies, tests}}
	all.AllDimensions = all.DimensionDefinitions()
	original := all.AllDimensions
	selected, err := all.FilterPath([]string{"app", "packages", "check"}).SchemaSelection()
	require.NoError(t, err)
	require.Len(t, selected.Entries, 1)
	require.NoError(t, selected.NameEntries())
	require.Equal(t, "packages", selected.Entries[0].dimensionName("Packages"))
	labels := map[string]string{}
	for _, dimension := range selected.AllDimensions {
		if dimension.Kind == "COLLECTION" {
			labels[dimension.Identifier] = dimension.Name
		}
	}
	require.Equal(t, map[string]string{"Packages": "packages", "Dependencies": "dependencies", "Tests": "test"}, labels)
	require.Equal(t, "package", packages.Node.Parent.CollectionDimension.Name)
	for _, dimension := range original {
		if dimension.Identifier == "Dependencies" {
			require.Equal(t, "package", dimension.Name)
		}
	}
	require.NoError(t, selected.NameEntries())
	require.Equal(t, "packages", selected.Entries[0].dimensionName("Packages"))
}

func TestArtifactNameEntriesRejectsUnresolvedColumnName(t *testing.T) {
	dimension := (*ArtifactDimension)((flattening.Collection{Type: "Name", ItemType: "Name"}).CanonicalDimension())
	all := &Artifacts{AllDimensions: artifact.Dimensions{dimension}}
	require.ErrorContains(t, all.NameEntries(), "conflicting dimension names")
}

func benchmarkCollectionArtifact(module, test string, fields ...string) *Artifact {
	root := &ModTreeNode{Name: "go", Parent: &ModTreeNode{}}
	modules := &ModTreeNode{Name: "modules", Parent: root}
	item := &ModTreeNode{Name: "get", Parent: modules, CollectionKey: &module,
		CollectionDimension: &ArtifactDimension{Identifier: "GoModules", CollectionType: "GoModules", ItemType: "GoModule"}}
	tests := &ModTreeNode{Name: "tests", Parent: item}
	node := &ModTreeNode{Name: "get", Parent: tests, CollectionKey: &test,
		CollectionDimension: &ArtifactDimension{Identifier: "GoTests", CollectionType: "GoTests", ItemType: "GoTest"}}
	for _, field := range fields {
		node = &ModTreeNode{Name: field, Parent: node}
	}
	return &Artifact{
		ModuleName: "go", TypeName: "Check", Node: node,
		Path: append([]string{"go", "modules", "tests"}, fields...),
		DimensionKeys: []*ArtifactDimensionKey{
			{Dimension: "GoModules", Key: module},
			{Dimension: "GoTests", Key: test},
		},
		DimensionNames: map[string]string{"GoModules": "go-module", "GoTests": "go-test"},
	}
}

// Benchmark canonical coordinates for an item in two collections.
func BenchmarkArtifactCanonicalCoordinates(b *testing.B) {
	item := benchmarkCollectionArtifact("api", "unit", "healthCheck", "runAll", "checkEverything")
	b.ReportAllocs()
	for b.Loop() {
		_ = item.CanonicalCoordinates()
	}
}

func BenchmarkModTreeNodePath(b *testing.B) {
	item := benchmarkCollectionArtifact("api", "unit", "healthCheck", "runAll", "checkEverything")
	b.ReportAllocs()
	for b.Loop() {
		_ = item.Node.Path()
	}
}
