package schema

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestArtifactDimensionViews(t *testing.T) {
	for _, version := range []string{"v1.0.0-beta.25", "v1.0.0-beta.31", "v1.0.0"} {
		view := call.View(engine.APIViewVersion(version))
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		row := schema.Types["Artifact"]
		require.Empty(t, row.Fields.ForName("dimensionKeys").Arguments)
		require.Len(t, row.Fields.ForName("uri").Arguments, 1)
		require.NotNil(t, row.Fields.ForName("uri").Arguments.ForName("absolute"))
		selection := schema.Types["Artifacts"]
		require.Nil(t, selection.Fields.ForName("pathDefinitions"))
		require.Nil(t, selection.Fields.ForName("dimensionItems"))
		require.NotNil(t, selection.Fields.ForName("matrices"))
		require.NotNil(t, selection.Fields.ForName("filterDimensions").Arguments.ForName("exclude"))
	}
}

func TestArtifactDimensionSnapshot(t *testing.T) {
	for _, initialRows := range []int{1, 2} {
		t.Run(fmt.Sprint(initialRows), func(t *testing.T) {
			ctx, srv := newNestingTestServer(t, call.View("v1.0.0-beta.32"))
			selection := &core.Artifacts{AllDimensions: artifact.Dimensions{{Identifier: "Items", CollectionType: "Items", ItemType: "AppItem", Kind: "COLLECTION"}}}
			dagql.Fields[*core.Query]{dagql.Func("selection", func(context.Context, *core.Query, struct{}) (*core.Artifacts, error) { return selection, nil })}.Install(srv)
			var discoveries atomic.Int32
			dagql.Fields[*core.Artifacts]{dagql.Func("items", func(context.Context, *core.Artifacts, struct{}) ([]*core.Artifact, error) {
				count := initialRows
				if discoveries.Add(1) > 1 {
					count = 3 - initialRows
				}
				snapshot := &core.Artifacts{}
				for i := range count {
					snapshot.Entries = append(snapshot.Entries, dimensionViewItem(fmt.Sprint(i)))
				}
				return snapshot.Entries, nil
			}).View(core.AllVersion)}.Install(srv)

			_, err := srv.Query(ctx, `{ selection { dimensions(all:true) } }`, nil)
			require.NoError(t, err)
			require.Zero(t, discoveries.Load())
			_, err = srv.Query(ctx, `{ selection { dimensions items { dimensionKeys { dimension key } } } }`, nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, discoveries.Load())
			var columns dagql.Array[dagql.String]
			require.NoError(t, srv.Select(ctx, srv.Root(), &columns, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "dimensions", View: srv.View}))
			require.Len(t, columns, 1)
			var rows dagql.ObjectResultArray[*core.Artifact]
			require.NoError(t, srv.Select(ctx, srv.Root(), &rows, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "items", View: srv.View}))
			require.Len(t, rows, initialRows)
			for _, row := range rows {
				require.Len(t, row.Self().MatrixDimensionKeys(), 1)
			}
			var one dagql.ObjectResult[*core.Artifact]
			err = srv.Select(ctx, srv.Root(), &one, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "one", View: srv.View})
			if initialRows == 1 {
				require.NoError(t, err)
				require.Len(t, one.Self().MatrixDimensionKeys(), 1)
			} else {
				require.ErrorContains(t, err, "matches 2 artifacts")
			}
			require.EqualValues(t, 1, discoveries.Load())
		})
	}
}

func TestArtifactDimensionDefinitionsUseGlobalLabels(t *testing.T) {
	ctx, srv := newNestingTestServer(t, call.View("v1.0.0-beta.32"))
	collection := func(typ, itemType string) *core.ArtifactDimension {
		return &core.ArtifactDimension{
			Identifier: typ, Kind: "COLLECTION", CollectionType: typ,
			ItemType: itemType, Name: strings.ToLower(itemType), KeyName: "name", OwnItem: true,
		}
	}
	packages := collection("Packages", "Package")
	dependencies := collection("Dependencies", "Package")
	tests := collection("Tests", "Test")
	checks := collection("Checks", "Check")
	selection := &core.Artifacts{}
	var all []*core.Artifact
	for _, dimension := range []*core.ArtifactDimension{packages, dependencies, tests, checks} {
		entry := &core.Artifact{
			ModuleName: "app", TypeName: "Check",
			Node: &core.ModTreeNode{CollectionDimension: dimension},
		}
		all = append(all, entry)
		if dimension != dependencies {
			selection.Entries = append(selection.Entries, entry)
		}
	}
	dagql.Fields[*core.Query]{dagql.Func("selection", func(ctx context.Context, _ *core.Query, _ struct{}) (*core.Artifacts, error) {
		return selection, selection.SetSchema(ctx, all)
	})}.Install(srv)
	var definitions dagql.Array[*core.ArtifactDimension]
	require.NoError(t, srv.Select(ctx, srv.Root(), &definitions,
		dagql.Selector{Field: "selection"}, dagql.Selector{Field: "dimensionDefinitions", View: srv.View}))
	byID := map[string]*core.ArtifactDimension{}
	for _, definition := range definitions {
		byID[definition.Identifier] = definition
	}
	require.NotContains(t, byID, "Dependencies")
	require.Contains(t, byID, "Packages")
	require.Equal(t, "packages", byID["Packages"].Name)
	require.Equal(t, "test", byID["Tests"].Name)

	require.Equal(t, "check", byID["Checks"].Name)
	require.Equal(t, "COLLECTION", byID["Checks"].Kind)
	require.NotContains(t, byID, "type:Check")
	require.NotContains(t, byID, "module")
	require.NotContains(t, byID, "name")
}

func dimensionViewItem(key string) *core.Artifact {
	root := &core.ModTreeNode{Name: "app", Parent: &core.ModTreeNode{}}
	items := &core.ModTreeNode{Name: "items", Parent: root}
	return &core.Artifact{
		ModuleName: "app", TypeName: "AppItem", Path: []string{"app", "items"},
		Node: &core.ModTreeNode{Name: "get", Parent: items, CollectionKey: &key,
			CollectionDimension: &core.ArtifactDimension{Identifier: "Items", CollectionType: "Items", ItemType: "AppItem"}},
	}
}
