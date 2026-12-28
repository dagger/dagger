package core

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// artifactViewTestCollection returns a base collection of module objects with
// the keys a, b and c.
func artifactViewTestCollection(t *testing.T) (context.Context, *dagql.Cache, *dagql.Server, dagql.ObjectResult[*ModuleObject]) {
	t.Helper()
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	srv := newCoreDagqlServerForTest(t, root)
	server.dag = srv
	installModuleObjectTestModuleClass(srv)
	installTypeDefTestClasses(srv)
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "subset-view-client", SessionID: "subset-view-session"})
	obj, _ := collectionTestObject(t, TypeDefKindString, []any{"a", "b", "c"})
	obj.CollectionBase = nil
	obj.TypeDef = newTypeDefAttachedResult(t, ctx, cache, srv, "subset-view-type", obj.TypeDef).Self()
	source := newTypeDefAttachedResult(t, ctx, cache, srv, "subset-view-source", &ModuleSource{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{ContextDirectoryPath: "/test"}})
	obj.Module = newTypeDefAttachedResult(t, ctx, cache, srv, "subset-view-module", &Module{NameField: "test", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(root, nil)})
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: obj}))
	return ctx, cache, srv, newTypeDefAttachedResult(t, ctx, cache, srv, "subset-view-base", obj)
}

func TestArtifactViewKeepsDistinctCollectionStates(t *testing.T) {
	ctx, cache, srv, base := artifactViewTestCollection(t)
	makeValue := func(name string, keys []string, state string) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		copy := *base.Self()
		copy.Fields = maps.Clone(copy.Fields)
		values := make([]any, len(keys))
		for i, key := range keys {
			values[i] = key
		}
		copy.Fields["Keys"] = values
		copy.Fields["privateState"] = state
		return newTypeDefAttachedResult(t, ctx, cache, srv, name, &copy)
	}
	for _, tc := range []struct {
		name                  string
		unit, integration     []string
		unitState, otherState string
		selected              []string
		wantUnit, wantOther   []string
	}{
		{
			name: "overlapping subsets", unit: []string{"a", "b"}, integration: []string{"b", "c"},
			selected: []string{"unit.b", "integration.c"}, wantUnit: []string{"b"}, wantOther: []string{"c"},
		},
		{
			name: "empty selection", unit: []string{"a", "b"}, integration: []string{"b", "c"},
			selected: []string{"integration.c"}, wantOther: []string{"c"},
		},
		{
			name: "aliases of one subset", unit: []string{"a", "b"}, integration: []string{"a", "b"},
			selected: []string{"unit.a", "integration.b"}, wantUnit: []string{"a", "b"}, wantOther: []string{"a", "b"},
		},
		{
			name: "aliases of the base", unit: []string{"a", "b", "c"}, integration: []string{"a", "b", "c"},
			unitState: "retained", otherState: "retained", selected: []string{"unit.b", "integration.c"},
			wantUnit: []string{"b", "c"}, wantOther: []string{"b", "c"},
		},
		{
			name: "base and subset", unit: []string{"a", "b", "c"}, integration: []string{"b", "c"},
			unitState: "retained", otherState: "retained", selected: []string{"unit.b", "integration.c"},
			wantUnit: []string{"b"}, wantOther: []string{"c"},
		},
		{
			name: "different state with identical keys", unit: []string{"a", "b", "c"}, integration: []string{"a", "b", "c"},
			unitState: "unit", otherState: "integration", selected: []string{"unit.b", "integration.c"},
			wantUnit: []string{"b"}, wantOther: []string{"c"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forward *ArtifactView
			for _, reverse := range []bool{false, true} {
				values := []struct {
					name  string
					value dagql.ObjectResult[*ModuleObject]
					want  []string
				}{
					{name: "unit", value: makeValue(tc.name+"-unit", tc.unit, tc.unitState), want: tc.wantUnit},
					{name: "integration", value: makeValue(tc.name+"-integration", tc.integration, tc.otherState), want: tc.wantOther},
				}
				if reverse {
					slices.Reverse(values)
				}
				discovery := &artifactViewDiscovery{
					rules: []artifactViewRule{{Dimension: "Items", Type: "Items", Keys: tc.selected, UniqueType: true}},
				}
				for i := range values {
					value := &values[i]
					node := &ModTreeNode{CollectionDimension: &ArtifactDimension{Identifier: "Items", CollectionType: "Items"}, CollectionRoute: []string{value.name}}
					keys, err := value.value.Self().collectionKeys(ctx)
					require.NoError(t, err)
					require.NoError(t, discovery.record(ctx, value.value, node, keys))
				}
				view, err := discovery.buildView(ctx, nil)
				require.NoError(t, err)
				if reverse {
					require.Equal(t, forward.encoded, view.encoded, "discovery order must not change the view state")
					require.Same(t, forward, view, "one state must have one view")
				} else {
					forward = view
				}
				// The base must retain enough keys to construct both values.
				baseKeys, bound, err := view.collectionSelection(ctx, &artifactViewOrigins{}, base)
				require.NoError(t, err)
				require.True(t, bound)
				wantBase := append(slices.Clone(tc.wantUnit), tc.wantOther...)
				slices.Sort(wantBase)
				require.Equal(t, slices.Compact(wantBase), baseKeys)
				for _, value := range values {
					// A scoped call keeps its producer binding despite a new result ID.
					for _, replay := range []bool{false, true} {
						result := value.value
						if replay {
							copy := *result.Self()
							producer, err := result.ResultCall()
							require.NoError(t, err)
							frame := &dagql.ResultCall{
								Kind: dagql.ResultCallKindField, Field: artifactViewField,
								Type:     dagql.NewResultCallType(copy.Type()),
								Receiver: &dagql.ResultCallRef{Call: producer},
							}
							detached, err := dagql.NewObjectResultForCall(&copy, srv, frame)
							require.NoError(t, err)
							attached, err := cache.GetOrInitCall(ctx, "typedef-test-session", srv, &dagql.CallRequest{ResultCall: frame}, dagql.ValueFunc(detached))
							require.NoError(t, err)
							result = attached.(dagql.ObjectResult[*ModuleObject])
						}
						callCtx := dagql.ContextWithCall(ctx, moduleObjectTestSyntheticCall("scope-"+value.name, result.Self()))
						filtered, err := applyModuleObjectView(callCtx, result, view)
						require.NoError(t, err)
						collection, ok := dagql.UnwrapAs[*ModuleObject](filtered)
						require.True(t, ok)
						keys, err := collection.collectionKeys(ctx)
						require.NoError(t, err)
						var got []string
						for _, key := range keys {
							got = append(got, key.text)
						}
						require.Equal(t, value.want, got, "route=%s replay=%v reverse=%v", value.name, replay, reverse)
					}
				}
			}
		})
	}
}

// A bound object's collection stays on its route when one of the object's inputs
// learns its content after discovery, as a lazy Git tree does.
func TestArtifactViewBoundRootLearnsContent(t *testing.T) {
	ctx, cache, srv, base := artifactViewTestCollection(t)
	attach := func(value dagql.Typed, frame *dagql.ResultCall) dagql.AnyResult {
		t.Helper()
		frame.Kind, frame.Type = dagql.ResultCallKindField, dagql.NewResultCallType(value.Type())
		var detached dagql.AnyResult
		var err error
		if obj, ok := value.(*ModuleObject); ok {
			detached, err = dagql.NewObjectResultForCall(obj, srv, frame)
		} else {
			detached, err = dagql.NewResultForCall(value, frame)
		}
		require.NoError(t, err)
		attached, err := cache.GetOrInitCall(ctx, "typedef-test-session", srv, &dagql.CallRequest{ResultCall: frame}, dagql.ValueFunc(detached))
		require.NoError(t, err)
		return attached
	}
	ref := func(result dagql.AnyResult) *dagql.ResultCallRef {
		t.Helper()
		id, err := result.ID()
		require.NoError(t, err)
		return &dagql.ResultCallRef{ResultID: id.EngineResultID()}
	}

	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	tree := attach(&Directory{}, &dagql.ResultCall{Field: "tree"})
	object := func(frame *dagql.ResultCall) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		copy := *base.Self()
		return attach(&copy, frame).(dagql.ObjectResult[*ModuleObject])
	}
	bound := object(&dagql.ResultCall{Field: "bound", Args: []*dagql.ResultCallArg{{
		Name: "source", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref(tree)},
	}}})
	value := object(&dagql.ResultCall{Field: "unit", Receiver: ref(bound)})

	typeDef := newTypeDefAttachedResult(t, ctx, cache, srv, "bound-view-object", base.Self().TypeDef)
	nodeType := newTypeDefAttachedResult(t, ctx, cache, srv, "bound-view-type", (&TypeDef{}).WithObjectTypeDef(typeDef))
	unit := &ModTreeNode{Name: "unit", Type: nodeType, Parent: &ModTreeNode{RootValue: bound, Parent: &ModTreeNode{}}}
	node := &ModTreeNode{Parent: unit, CollectionDimension: &ArtifactDimension{Identifier: "Items", CollectionType: "Items"}, CollectionRoute: []string{"unit"}}
	discovery := &artifactViewDiscovery{
		rules: []artifactViewRule{{Dimension: "Items", Type: "Items", Keys: []string{"unit.b"}, UniqueType: true}},
	}
	keys, err := value.Self().collectionKeys(ctx)
	require.NoError(t, err)
	require.NoError(t, discovery.record(ctx, value, node, keys))
	view, err := discovery.buildView(ctx, []*Artifact{{Node: node}})
	require.NoError(t, err)

	require.NoError(t, cache.TeachContentDigest(ctx, tree, digest.FromString("tree")))
	// The value's own selection is no longer found, so its route has to be.
	_, found, err := view.collectionSelection(ctx, &artifactViewOrigins{}, value)
	require.NoError(t, err)
	require.False(t, found)

	callCtx := dagql.ContextWithCall(ctx, moduleObjectTestSyntheticCall("bound-scope", value.Self()))
	filtered, err := applyModuleObjectView(callCtx, value, view)
	require.NoError(t, err)
	collection, ok := dagql.UnwrapAs[*ModuleObject](filtered)
	require.True(t, ok)
	got, err := collection.collectionKeys(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "b", got[0].text)
}

// Sources that share an origin share the union of their keys, so the view is
// the same whatever order discovery met them in.
func TestArtifactViewMergesSourcesOfOneOrigin(t *testing.T) {
	keys := func(key string) map[string][]string { return map[string][]string{"Items": {key}} }
	sources := []*artifactViewSource{
		{origin: "base", required: keys("a")},
		{origin: "base", required: keys("b")},
		{valueOrigins: []string{"value"}, selected: keys("d")},
		{valueOrigins: []string{"value"}, selected: keys("c")},
	}
	var forward *ArtifactView
	for range 2 {
		view, err := (&artifactViewDiscovery{sources: sources}).buildView(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, map[string][]string{"base": {"a", "b"}, "value": {"c", "d"}}, view.state.Selections)
		if forward != nil {
			require.Same(t, forward, view)
		}
		forward = view
		slices.Reverse(sources)
	}
}
