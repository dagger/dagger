package core

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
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

// artifactViewTestCalls attaches results as the calls their frames describe.
// attach takes a module object or a value, ref refers to an attached result, and
// object attaches a copy of base.
func artifactViewTestCalls(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, base dagql.ObjectResult[*ModuleObject]) (
	attach func(dagql.Typed, *dagql.ResultCall) dagql.AnyResult,
	ref func(dagql.AnyResult) *dagql.ResultCallRef,
	object func(*dagql.ResultCall) dagql.ObjectResult[*ModuleObject],
) {
	attach = func(value dagql.Typed, frame *dagql.ResultCall) dagql.AnyResult {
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
	ref = func(result dagql.AnyResult) *dagql.ResultCallRef {
		t.Helper()
		id, err := result.ID()
		require.NoError(t, err)
		return &dagql.ResultCallRef{ResultID: id.EngineResultID()}
	}
	object = func(frame *dagql.ResultCall) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		copy := *base.Self()
		return attach(&copy, frame).(dagql.ObjectResult[*ModuleObject])
	}
	return attach, ref, object
}

// Discovery reads what a collection holds only where a helper made it: the
// collections that fields of a route made are found by their calls and paths.
// The route that is the helper itself shares its keys with what the helper made.
func TestArtifactViewRecordsWhatHelpersCollectionsHold(t *testing.T) {
	ctx, cache, srv, base := artifactViewTestCollection(t)
	attach, ref, _ := artifactViewTestCalls(t, ctx, cache, srv, base)
	// Each value is a collection of its own, not a subset of base.
	object := func(frame *dagql.ResultCall) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		copy := *base.Self()
		copy.CollectionBase = nil
		return attach(&copy, frame).(dagql.ObjectResult[*ModuleObject])
	}

	typeDef := newTypeDefAttachedResult(t, ctx, cache, srv, "held-view-object", base.Self().TypeDef)
	nodeType := newTypeDefAttachedResult(t, ctx, cache, srv, "held-view-type", (&TypeDef{}).WithObjectTypeDef(typeDef))
	bound := object(&dagql.ResultCall{Field: "bound"})
	declared := func(frame *dagql.ResultCall) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		frame.Receiver = ref(bound)
		value := object(frame)
		_, err := value.WithContentAloneAny(ctx, func(dagql.InputDigests) (digest.Digest, error) { return digest.FromString(frame.Field), nil })
		require.NoError(t, err)
		return value
	}
	direct := declared(&dagql.ResultCall{Field: "direct"})
	helped := declared(&dagql.ResultCall{Field: "make", Args: []*dagql.ResultCallArg{{
		Name: "dir", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: "other"},
	}}})
	helper := object(&dagql.ResultCall{Field: "make", Receiver: ref(bound)})

	discovery := &artifactViewDiscovery{
		rules: []artifactViewRule{{Dimension: "Items", Type: "Items", Keys: []string{"direct.a", "helped.b", "make.c"}, UniqueType: true}},
	}
	record := func(route, field string, value dagql.ObjectResult[*ModuleObject]) {
		t.Helper()
		node := &ModTreeNode{
			Parent:              &ModTreeNode{Name: field, Type: nodeType, Parent: &ModTreeNode{RootValue: bound, Parent: &ModTreeNode{}}},
			CollectionDimension: &ArtifactDimension{Identifier: "Items", CollectionType: "Items"},
			CollectionRoute:     []string{route},
		}
		keys, err := value.Self().collectionKeys(ctx)
		require.NoError(t, err)
		require.NoError(t, discovery.record(ctx, value, node, keys))
	}
	record("direct", "direct", direct)
	record("helped", "helped", helped)
	record("make", "make", helper)
	view, err := discovery.buildView(ctx, nil)
	require.NoError(t, err)

	selected := func(value dagql.AnyResult) []string {
		t.Helper()
		origin, err := (&artifactViewOrigins{}).of(ctx, value)
		require.NoError(t, err)
		return view.state.Selections[origin]
	}
	require.Equal(t, []string{"a"}, selected(direct))
	require.Equal(t, []string{"b", "c"}, selected(helped))
	require.Equal(t, []string{"b", "c"}, selected(helper))
	require.Len(t, view.state.ByContent, 1, "a route's own collection is not read")
	frame, err := helped.ResultCall()
	require.NoError(t, err)
	producer, err := artifactViewProducer(ctx, frame)
	require.NoError(t, err)
	require.Len(t, view.state.ByContent[producer], 1)
	for _, keys := range view.state.ByContent[producer] {
		require.Equal(t, []string{"b", "c"}, keys)
	}
}

// A bound object's collection stays on its route when one of the object's inputs
// learns its content after discovery, as a lazy Git tree does.
func TestArtifactViewBoundRootLearnsContent(t *testing.T) {
	ctx, cache, srv, base := artifactViewTestCollection(t)
	attach, ref, object := artifactViewTestCalls(t, ctx, cache, srv, base)

	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	tree := attach(&Directory{}, &dagql.ResultCall{Field: "tree"})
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

// Sources that share an origin, or what made them and what they hold, share the
// union of their keys, so the view is the same whatever order discovery met
// them in.
func TestArtifactViewMergesSourcesOfOneIdentity(t *testing.T) {
	keys := func(key string) map[string][]string { return map[string][]string{"Items": {key}} }
	base := artifactViewIdentity{origin: "base"}
	listed := artifactViewMade{producer: "list", held: "equal"}
	sources := []*artifactViewSource{
		{identity: base, required: keys("a")},
		{identity: base, required: keys("b")},
		{values: []artifactViewIdentity{{origin: "value", made: listed}}, selected: keys("d")},
		{values: []artifactViewIdentity{{origin: "value"}}, selected: keys("c")},
		{values: []artifactViewIdentity{{origin: "other", made: listed}}, selected: keys("e")},
		{values: []artifactViewIdentity{{origin: "third", made: artifactViewMade{producer: "two", held: "equal"}}}, selected: keys("f")},
	}
	var forward *ArtifactView
	for range 2 {
		view, err := (&artifactViewDiscovery{sources: sources}).buildView(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, map[string][]string{"base": {"a", "b"}, "value": {"c", "d", "e"}, "other": {"d", "e"}, "third": {"f"}}, view.state.Selections)
		require.Equal(t, map[string]map[string][]string{"list": {"equal": {"d", "e"}}, "two": {"equal": {"f"}}}, view.state.ByContent)
		if forward != nil {
			require.Same(t, forward, view)
		}
		forward = view
		slices.Reverse(sources)
	}
}

// A collection whose content cannot be collected is found by its call and path
// alone, rather than failing the call that looks it up.
func TestArtifactViewSelectionSkipsUnloadableContent(t *testing.T) {
	ctx, _, srv, base := artifactViewTestCollection(t)
	// A reference that the engine does not hold.
	missing, err := call.NewEngineResultID(1<<40, call.NewType(base.Type())).Encode()
	require.NoError(t, err)
	obj := *base.Self()
	obj.Fields = maps.Clone(obj.Fields)
	obj.Fields["privateRef"] = missing
	// Left detached: attaching it would load the reference.
	value, err := dagql.NewObjectResultForCall(&obj, srv, &dagql.ResultCall{
		Kind: dagql.ResultCallKindField, Field: "unloadable", Type: dagql.NewResultCallType(obj.Type()),
	})
	require.NoError(t, err)
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	require.Error(t, typ.CollectContent(ctx, value, NewCollectedContent(new(dagql.HeldDigests))))

	frame, err := value.ResultCall()
	require.NoError(t, err)
	producer, err := artifactViewProducer(ctx, frame)
	require.NoError(t, err)
	view, err := newArtifactView(artifactViewState{
		Selections: map[string][]string{"elsewhere": {"a"}},
		ByContent:  map[string]map[string][]string{producer: {"held": {"a"}}},
	})
	require.NoError(t, err)
	_, found, err := view.collectionSelection(ctx, &artifactViewOrigins{}, value)
	require.NoError(t, err)
	require.False(t, found)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = view.collectionSelection(canceled, &artifactViewOrigins{}, value)
	require.ErrorIs(t, err, context.Canceled)
}
