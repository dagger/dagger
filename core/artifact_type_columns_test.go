package core

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func TestArtifactDirectNestedCollectionTypeColumns(t *testing.T) {
	rowKey, columnKey := "top", "left"
	module := &ModTreeNode{Name: "grid", Parent: &ModTreeNode{}}
	rows := &ModTreeNode{Name: "rows", Parent: module}
	row := &ModTreeNode{Name: "get", Parent: rows, CollectionKey: &rowKey, CollectionDimension: &ArtifactDimension{
		Identifier: "/grid/rows", CollectionType: "Rows", ItemType: "Row", KeyName: "row",
	}}
	cell := &ModTreeNode{Name: "get", Parent: row, CollectionKey: &columnKey, CollectionDimension: &ArtifactDimension{
		Identifier: "/grid/rows", CollectionType: "Row", ItemType: "Cell", KeyName: "column",
	}}
	entry := &Artifact{ModuleName: "grid", TypeName: "Cell", Path: []string{"grid", "rows"}, Node: cell}
	field := entry.ProjectionField()
	require.Equal(t, flattening.Field{
		Module: "grid", Type: "Cell", LocalPath: []string{},
		Collections: []flattening.Collection{
			{Fields: []string{"rows"}, Type: "Rows", ItemType: "Row", KeyName: "row"},
			{Fields: []string{}, Type: "Row", ItemType: "Cell", KeyName: "column"},
		},
	}, field)
	schema, err := flattening.NewSchema([]flattening.Field{field})
	require.NoError(t, err)
	want := []flattening.Coordinate{
		{Dimension: "module", Key: "grid"}, {Dimension: "Rows", Key: "top"},
		{Dimension: "Row", Key: "left"}, {Dimension: "name", Key: "."},
	}
	projected, err := schema.Coordinates(field, rowKey, columnKey)
	require.NoError(t, err)
	require.Equal(t, want, projected)
	require.Equal(t, want, entry.CanonicalCoordinates())

	other := *entry
	other.Path = []string{"grid", "otherRows"}
	require.Equal(t, entry.CanonicalCoordinates(), other.CanonicalCoordinates())
	require.NotEqual(t, entry.Path, other.Path)
}

func TestArtifactCollectionTypeFilterKeepsModuleLoadFailure(t *testing.T) {
	failed := &Artifact{
		ModuleName: "app", TypeName: "Check", Path: []string{"app", "load"},
		LoadFailure: &ModuleLoadFailure{Name: "app", Message: "app failed", Entrypoint: false},
	}
	all := &Artifacts{Entries: []*Artifact{failed}}
	selected, err := all.FilterDimensionKeys("AppTests", []string{"unit"}).SchemaSelection()
	require.NoError(t, err)
	require.Equal(t, []*Artifact{failed}, selected.Entries)
}

func TestArtifactSnapshotRejectsStaleProjectionMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, version string
	}{
		{"old snapshot without version", ""},
		{"old snapshot without matrix shape", `"Version":5,`},
		{"old dimension metadata", `"Version":2,`},
		{"unsupported future snapshot", fmt.Sprintf(`"Version":%d,`, artifactSnapshotVersion+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := json.RawMessage(fmt.Sprintf(`{%s"Entries":[{
  "Node":12345,"ModuleName":"app","TypeName":"Check","Path":["app","tests","check"],
  "DimensionNames":{"Tests":"old-label"},
  "AddressPlans":{"Typed":{"Keys":[{"Dimension":"name","Key":"old-local-name"}]}}
}]}`, tc.version))
			decoded, err := decodeArtifacts(t.Context(), nil, payload)
			require.ErrorContains(t, err, "unsupported artifact snapshot version")
			require.Nil(t, decoded)
		})
	}
}

func TestArtifactRecursiveCollectionRoute(t *testing.T) {
	for _, tc := range []struct {
		name, view         string
		collection, reject bool
	}{
		{"collection", "v1.0.0-beta.29", true, true},
		{"legacy collection", "v1.0.0-beta.28", true, true},
		{"ordinary object", "v1.0.0-beta.29", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collection, srv := collectionTestObject(t, TypeDefKindString, []any{"one"})
			collection.TypeDef.SourceModuleName = "app"
			obj := newTypeDefDetachedResult(t, srv, "recursive-object", collection.TypeDef)
			typ := newTypeDefDetachedResult(t, srv, "recursive-type", (&TypeDef{}).WithObjectTypeDef(obj))
			members, err := collection.TypeDef.CollectionMembers()
			require.NoError(t, err)
			members.Get.ReturnType = typ
			if !tc.collection {
				collection.TypeDef.Collection = nil
				collection.TypeDef.Fields = nil
				members.Get.Args = nil
			}
			mod, err := dagql.NewResultForCall(&Module{NameField: "app"}, moduleObjectTestSyntheticCall("recursive-module", &Module{}))
			require.NoError(t, err)
			ctx := dagql.ContextWithCall(t.Context(), &dagql.ResultCall{View: call.View(tc.view)})
			var nodes []*ModTreeNode
			err = walkArtifactNodes(ctx, &ModTreeNode{Name: "app", Type: typ, DagqlServer: srv, Module: dagql.ObjectResult[*Module]{Result: mod}}, func(node *ModTreeNode) {
				nodes = append(nodes, node)
			}, map[string]bool{})
			if tc.reject {
				require.ErrorContains(t, err, "collection type Items repeats on one artifact route")
			} else {
				require.NoError(t, err)
				require.Len(t, nodes, 2)
			}
		})
	}
}

func TestArtifactCollectionParentReference(t *testing.T) {
	collection, srv := collectionTestObject(t, TypeDefKindString, []any{"one"})
	collection.TypeDef.SourceModuleName = "app"
	obj := newTypeDefDetachedResult(t, srv, "parent-collection-object", collection.TypeDef)
	typ := newTypeDefDetachedResult(t, srv, "parent-collection-type", (&TypeDef{}).WithObjectTypeDef(obj))
	members, err := collection.TypeDef.CollectionMembers()
	require.NoError(t, err)
	item := members.Get.ReturnType.Self().AsObject.Value.Self()
	item.SourceModuleName = "app"
	item.Fields = dagql.ObjectResultArray[*FieldTypeDef]{
		newTypeDefDetachedResult(t, srv, "parent-field", &FieldTypeDef{Name: "parent", OriginalName: "Parent", TypeDef: typ}),
	}
	ctx := dagql.ContextWithCall(t.Context(), &dagql.ResultCall{View: call.View("v1.0.0-beta.29")})
	var visited []string
	err = walkArtifactNodes(ctx, &ModTreeNode{Name: "app", Type: typ, DagqlServer: srv}, func(node *ModTreeNode) {
		visited = append(visited, node.ObjectType().Name)
	}, map[string]bool{})
	require.NoError(t, err)
	require.Equal(t, []string{"Items", "Item", "Items"}, visited)
}

func TestArtifactScopeKeepsCompiledDimensions(t *testing.T) {
	ctx := dagql.ContextWithCall(t.Context(), &dagql.ResultCall{View: call.View("v1.0.0-beta.29")})
	item := func(module, field, collection string) *Artifact {
		root := &ModTreeNode{Name: module, Parent: &ModTreeNode{}}
		return &Artifact{ModuleName: module, TypeName: "File", Path: []string{module, field},
			Node: &ModTreeNode{Name: "get", Parent: &ModTreeNode{Name: field, Parent: root},
				CollectionDimension: &ArtifactDimension{Identifier: collection, CollectionType: collection, ItemType: "File", Kind: "COLLECTION", OwnItem: true}},
		}
	}
	bound := []*Artifact{item("tools", "dependencies", "Dependencies")}
	workspace := &Artifacts{Entries: []*Artifact{item("app", "packages", "Packages")}}
	require.NoError(t, workspace.SetSchema(ctx, workspace.Entries))
	for _, ws := range []*Artifacts{{}, workspace} {
		scope, err := mergeScopeArtifacts(ctx, bound, nil, nil, ws, nil)
		require.NoError(t, err)
		labels := map[string]string{}
		for _, dimension := range scope.AllDimensions {
			labels[dimension.Identifier] = dimension.Name
		}
		require.Equal(t, "name", labels["name"])
		if ws == workspace {
			require.Equal(t, "dependencies", labels["Dependencies"])
			require.Equal(t, "packages", labels["Packages"])
		} else {
			require.Equal(t, "file", labels["Dependencies"])
		}
	}
}

// A selection names its columns from every module's schema it is given, but
// keeps collection roots, and so holds results, only of the modules it holds
// artifacts of: a workspace's discovery with an include gives every module's
// artifacts for the names, and a stored selection that kept the others' roots
// would hold modules nothing in it can reach.
func TestArtifactSchemaKeepsOnlySelectedModulesCollections(t *testing.T) {
	ctx := t.Context()
	item := func(module, field, collection string) *Artifact {
		root := &ModTreeNode{Name: module, Parent: &ModTreeNode{}}
		return &Artifact{ModuleName: module, TypeName: "File", Path: []string{module, field},
			Node: &ModTreeNode{Name: "get", Parent: &ModTreeNode{Name: field, Parent: root},
				CollectionDimension: &ArtifactDimension{Identifier: collection, CollectionType: collection, ItemType: "File", Kind: "COLLECTION", OwnItem: true}},
		}
	}
	app := item("app", "packages", "Packages")
	selection := &Artifacts{Entries: []*Artifact{app}}
	require.NoError(t, selection.SetSchema(ctx, []*Artifact{app, item("tools", "dependencies", "Dependencies")}))

	labels := map[string]string{}
	for _, dimension := range selection.AllDimensions {
		labels[dimension.Identifier] = dimension.Name
	}
	require.Equal(t, "packages", labels["Packages"])
	require.Equal(t, "dependencies", labels["Dependencies"])

	encoded, err := selection.EncodePersistedObject(ctx, nil)
	require.NoError(t, err)
	var stored persistedArtifacts
	require.NoError(t, json.Unmarshal(encoded.JSON, &stored))
	var roots, nodes []string
	for _, root := range stored.CollectionRoots {
		roots = append(roots, root.ModuleName)
	}
	for _, node := range stored.Tree.Nodes {
		nodes = append(nodes, node.Name)
	}
	require.Equal(t, []string{"app"}, roots)
	require.NotContains(t, nodes, "tools")
	require.NotContains(t, nodes, "dependencies")
}

func TestArtifactMatrixSelectsInstallAndRoute(t *testing.T) {
	ctx := dagql.ContextWithCall(t.Context(), &dagql.ResultCall{View: call.View("v1.0.0-beta.32")})
	var entries []*Artifact
	for _, install := range []string{"first", "second"} {
		for _, field := range []string{"before", "after"} {
			module := &ModTreeNode{Name: install, Parent: &ModTreeNode{}}
			collection := &ModTreeNode{Name: field, Parent: module}
			key := "same"
			item := &ModTreeNode{Parent: collection, Name: "get", CollectionKey: &key, CollectionDimension: &ArtifactDimension{
				Kind: "COLLECTION", Identifier: "Samples", CollectionType: "Samples", ItemType: "Sample", KeyName: "name", OwnItem: true,
			}}
			entries = append(entries, &Artifact{ModuleName: install, TypeName: "File", Path: []string{install, field, "test-file"}, Node: &ModTreeNode{Name: "testFile", Parent: item}})
		}
	}
	all := &Artifacts{Entries: entries, CompleteSchema: true}
	require.NoError(t, all.SetSchema(ctx, entries))
	for _, entry := range entries {
		uri, err := entry.URI(false)
		require.NoError(t, err)
		require.Equal(t, "dag://#Sample.testFile&sample="+entry.ModuleName+"."+entry.Node.Parent.Parent.Name+".same", uri)
		addr, err := dagaddress.Parse(uri)
		require.NoError(t, err)
		hit, err := all.FilterURI(addr)
		require.NoError(t, err)
		resolved, err := hit.expand(ctx, nil)
		require.NoError(t, err)
		require.Len(t, resolved.Entries, 1)
		require.Equal(t, entry.Path, resolved.Entries[0].Path)
		rest, err := all.WithoutURI(addr)
		require.NoError(t, err)
		rest, err = rest.expand(ctx, nil)
		require.NoError(t, err)
		require.Len(t, rest.Entries, 3)
	}
	item := *entries[0]
	item.Node = item.Node.Parent
	item.Path = []string{item.ModuleName, "before"}
	item.TypeName = "Sample"
	collection := item
	collection.Node = item.Node.Parent
	collection.TypeName = "Samples"
	endpoints := &Artifacts{Entries: []*Artifact{&collection, &item}}
	remaining, err := endpoints.WithoutURI(&dagaddress.Address{Matrix: "Sample"})
	require.NoError(t, err)
	require.Len(t, remaining.Entries, 1)
	require.Equal(t, "Samples", remaining.Entries[0].TypeName)
	_, err = remaining.URI()
	require.ErrorContains(t, err, "cannot express exclusion")
	old, err := dagaddress.Parse("dag://?sample=before.same")
	require.NoError(t, err)
	selected, err := all.FilterURI(old)
	require.NoError(t, err)
	matrix, err := selected.FilterURI(&dagaddress.Address{Matrix: "Sample.testFile"})
	require.NoError(t, err)
	matrix, err = matrix.BindDimensions()
	require.NoError(t, err)
	require.Equal(t, "dag://#Sample.testFile&sample=first.before.same&sample=second.before.same", mustSelectionURI(t, matrix))
	selected, err = selected.expand(ctx, nil)
	require.NoError(t, err)
	require.Len(t, selected.Entries, 2)

	ws := &Artifacts{Entries: entries[2:]}
	require.NoError(t, ws.SetSchema(ctx, ws.Entries))
	scope, err := mergeScopeArtifacts(ctx, entries[:2], nil, nil, ws, nil)
	require.NoError(t, err)
	for _, row := range scope.Entries {
		keys := row.MatrixDimensionKeys()
		require.Len(t, keys, 1)
		require.Equal(t, row.ModuleName+"."+row.Node.Parent.Parent.Name+".same", keys[0].Key)
	}
}

// A module's type definition can spell out functions of a core object (the
// SDKs emit its name only). They are not the core object's, so a collection of
// core items contributes the items and nothing under them: only the engine's
// own trees, such as the workspace SDKs', hold a core object's functions.
func TestArtifactCollectionOfCoreItemsHasNothingUnderItems(t *testing.T) {
	for _, tc := range []struct {
		name, itemModule string
		visited          []string
	}{
		{"a module's own item type has its functions", "app", []string{"Items", "Sdk", "Generator"}},
		{"a core item type has none of the functions a module spells out", "", []string{"Items", "Sdk"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collection, srv := collectionTestObject(t, TypeDefKindString, []any{"one"})
			collection.TypeDef.SourceModuleName = "app"
			obj := newTypeDefDetachedResult(t, srv, "core-items-object", collection.TypeDef)
			typ := newTypeDefDetachedResult(t, srv, "core-items-type", (&TypeDef{}).WithObjectTypeDef(obj))
			members, err := collection.TypeDef.CollectionMembers()
			require.NoError(t, err)
			item := members.Get.ReturnType.Self().AsObject.Value.Self()
			item.Name = "Sdk"
			item.SourceModuleName = tc.itemModule
			generator := newTypeDefDetachedResult(t, srv, "core-items-generator-object", NewObjectTypeDef("Generator", "", nil))
			generatorType := newTypeDefDetachedResult(t, srv, "core-items-generator-type", (&TypeDef{}).WithObjectTypeDef(generator))
			item.Functions = dagql.ObjectResultArray[*Function]{
				newTypeDefDetachedResult(t, srv, "core-items-generate", &Function{Name: "generate", OriginalName: "Generate", IsGenerator: true, ReturnType: generatorType}),
			}
			ctx := dagql.ContextWithCall(t.Context(), &dagql.ResultCall{View: call.View("v1.0.0-beta.29")})
			var visited []string
			err = walkArtifactNodes(ctx, &ModTreeNode{Name: "app", Type: typ, DagqlServer: srv}, func(node *ModTreeNode) {
				visited = append(visited, node.ObjectType().Name)
			}, map[string]bool{})
			require.NoError(t, err)
			require.Equal(t, tc.visited, visited)
		})
	}
}
