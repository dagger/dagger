package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// A filtered view holds concrete installed objects, even when two installations
// share the same source and receiver content. Their cache keys must differ.
func TestArtifactViewCacheSeparatesInstalledTypes(t *testing.T) {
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
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "view-client", SessionID: "view-session"})
	source := newTypeDefAttachedResult(t, ctx, cache, srv, "view-source", &ModuleSource{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{ContextDirectoryPath: "/test"}})
	keys := make([]string, 0, 3)
	for _, name := range []string{"GoPackages", "RenamedPackages", "GoPackages"} {
		mod := newTypeDefAttachedResult(t, ctx, cache, srv, "view-module-"+name, &Module{NameField: name, OriginalName: "Go", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(root, nil)})
		obj := &ModuleObject{Module: mod, TypeDef: NewObjectTypeDef(name, "", nil)}
		field, err := obj.artifactViewField()
		require.NoError(t, err)
		// The content-addressed receiver and view input are otherwise identical.
		req := &dagql.CallRequest{ResultCall: moduleObjectTestSyntheticCall("same-view-content", dagql.String(""))}
		if field.Spec.GetDynamicInput != nil {
			require.NoError(t, field.Spec.GetDynamicInput(ctx, nil, nil, "", req))
		}
		key, err := req.ResultCall.ContentPreferredDigest(ctx)
		require.NoError(t, err)
		keys = append(keys, string(key))
	}
	require.NotEqual(t, keys[0], keys[1], "renamed installation must not load the original installed type")
	require.Equal(t, keys[0], keys[2], "the same installed type must retain a stable cache key")
}

// artifactViewRoutes returns a server with a field for each route, which all
// return a collection of the same content, and the view that keeps the keys. It
// calls applying, if there is one, before it applies the view to a collection.
func artifactViewRoutes(t *testing.T, applying func(), keys []string, routes ...string) (context.Context, *dagql.Server, *ModuleObject, *ArtifactView) {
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
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "routes-client", SessionID: "routes-session"})
	obj, _ := collectionTestObject(t, TypeDefKindString, []any{"a", "b", "c"})
	obj.TypeDef = newTypeDefAttachedResult(t, ctx, cache, srv, "routes-type", obj.TypeDef).Self()
	source := newTypeDefAttachedResult(t, ctx, cache, srv, "routes-source", &ModuleSource{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{ContextDirectoryPath: "/test"}})
	obj.Module = newTypeDefAttachedResult(t, ctx, cache, srv, "routes-module", &Module{NameField: "test", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(nil, nil)})
	class := dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: obj})
	viewField, err := obj.artifactViewField()
	require.NoError(t, err)
	viewField.Spec.Module, viewField.Spec.ModuleProvider = nil, nil
	if apply := viewField.Func; applying != nil {
		viewField.Func = func(ctx context.Context, self dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
			applying()
			return apply(ctx, self, args, view)
		}
	}
	class.Install(viewField)
	srv.InstallObject(class)

	for _, route := range routes {
		dagql.Fields[*Query]{{
			Spec: &dagql.FieldSpec{Name: route, Type: obj},
			Func: func(ctx context.Context, _ dagql.ObjectResult[*Query], _ map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
				result, err := dagql.NewObjectResultForCurrentCall(ctx, srv, &ModuleObject{Module: obj.Module, TypeDef: obj.TypeDef, Fields: map[string]any{"Keys": []any{"a", "b", "c"}}})
				if err != nil {
					return nil, err
				}
				return result.WithContentDigestAny(ctx, digest.FromString("routes-content"))
			},
		}}.Install(srv)
	}
	state := artifactViewState{Rules: []artifactViewRule{{Dimension: "/cases", Type: obj.TypeDef.Name, Keys: keys, UniqueType: true}}}
	for _, route := range routes {
		state.Paths = append(state.Paths, artifactViewPath{Dimension: "/cases", CollectionType: obj.TypeDef.Name, Route: []string{route}, Fields: []artifactViewPathField{{Name: route, Type: obj.TypeDef.Name}}})
	}
	view, err := newArtifactView(state)
	require.NoError(t, err)
	return ctx, srv, obj, view
}

// Two routes can hold equal collections and select different keys of them.
// Equal content must not give one route the other's subset.
func TestArtifactViewCacheSeparatesSelections(t *testing.T) {
	ctx, srv, obj, view := artifactViewRoutes(t, nil, []string{"unit.a", "integration.c", "e2e.a"}, "unit", "integration", "e2e")
	input, err := view.input()
	require.NoError(t, err)

	keysOf := func(result dagql.AnyResult) []string {
		t.Helper()
		collection, ok := dagql.UnwrapAs[*ModuleObject](result)
		require.True(t, ok)
		keys, err := collection.collectionKeys(ctx)
		require.NoError(t, err)
		var texts []string
		for _, key := range keys {
			texts = append(texts, key.text)
		}
		return texts
	}
	filtered := func(route string) dagql.AnyObjectResult {
		t.Helper()
		var producer, result dagql.AnyObjectResult
		require.NoError(t, srv.Select(ctx, srv.Root(), &producer, dagql.Selector{Field: route}))
		require.NoError(t, srv.Select(ctx, producer, &result, dagql.Selector{Field: artifactViewField, Args: []dagql.NamedInput{{Name: "view", Value: input}}}))
		return result
	}
	resultID := func(result dagql.AnyResult) uint64 {
		t.Helper()
		id, err := result.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}

	unit := filtered("unit")
	require.Equal(t, []string{"a"}, keysOf(unit))
	// A lazy reference records no selection, and loading it must not match the
	// wrapper the other route recorded.
	deferred, err := view.ApplyToID(ctx, srv, call.New().Append(obj.Type(), "integration"))
	require.NoError(t, err)
	loaded, err := srv.Load(ctx, deferred)
	require.NoError(t, err)
	require.Equal(t, []string{"c"}, keysOf(loaded))
	require.Equal(t, []string{"c"}, keysOf(filtered("integration")))
	// A handle names one route's result, even where the other's is equal.
	var integration dagql.AnyObjectResult
	require.NoError(t, srv.Select(ctx, srv.Root(), &integration, dagql.Selector{Field: "integration"}))
	handle, err := integration.ID()
	require.NoError(t, err)
	bound, err := view.ApplyToID(ctx, srv, handle)
	require.NoError(t, err)
	require.Equal(t, "integration", bound.Receiver().Field())
	require.Equal(t, resultID(unit), resultID(filtered("e2e")), "equal selections of equal content share one result")

	// Binding a result the view already wraps adds no second wrapper.
	wrapped, err := unit.ID()
	require.NoError(t, err)
	again, err := view.ApplyToID(ctx, srv, wrapped)
	require.NoError(t, err)
	require.Equal(t, artifactViewField, again.Field())
	require.NotEqual(t, artifactViewField, again.Receiver().Field())
}

// A module can hold an object whose type its own schema lacks, as one that a
// dependency got from its own dependency. The view applies to it all the same.
func TestArtifactViewAppliesToTypeOutsideSchema(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	installed := newCoreDagqlServerForTest(t, root)
	server.dag = installed
	installModuleObjectTestModuleClass(installed)
	installTypeDefTestClasses(installed)
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "foreign-view-client", SessionID: "foreign-view-session"})
	source := newTypeDefAttachedResult(t, ctx, cache, installed, "foreign-view-source", &ModuleSource{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{ContextDirectoryPath: "/test"}})
	typeDef := NewObjectTypeDef("Test", "", nil)
	objDef := newTypeDefAttachedResult(t, ctx, cache, installed, "foreign-view-object", typeDef)
	mod := newTypeDefAttachedResult(t, ctx, cache, installed, "foreign-view-module", &Module{
		NameField: "Test", OriginalName: "Test", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(root, nil),
		ObjectDefs: dagql.ObjectResultArray[*TypeDef]{newTypeDefAttachedResult(t, ctx, cache, installed, "foreign-view-type", (&TypeDef{}).WithObjectTypeDef(objDef))},
	})
	require.NoError(t, (&ModuleObject{Module: mod, TypeDef: typeDef}).Install(ctx, installed, InstallOpts{SkipConstructor: true}))
	object := func(op, count string) dagql.ObjectResult[*ModuleObject] {
		return newTypeDefAttachedResult(t, ctx, cache, installed, op, &ModuleObject{Module: mod, TypeDef: typeDef, Fields: map[string]any{"count": count}})
	}

	foreign := newCoreDagqlServerForTest(t, root)
	installModuleObjectTestModuleClass(foreign)
	installTypeDefTestClasses(foreign)
	_, known := foreign.ObjectType("Test")
	require.False(t, known)

	for name, srv := range map[string]*dagql.Server{"installed": installed, "foreign": foreign} {
		t.Run(name, func(t *testing.T) {
			view, err := newArtifactView(artifactViewState{Rules: []artifactViewRule{{Dimension: "/" + name, Type: "Cases", Keys: []string{"a"}, UniqueType: true}}})
			require.NoError(t, err)
			requireViewed := func(result dagql.AnyResult, count string) {
				t.Helper()
				obj, ok := result.(dagql.ObjectResult[*ModuleObject])
				require.True(t, ok, "got %T", result)
				require.Equal(t, "Test", obj.ObjectType().TypeName())
				require.Same(t, view, obj.Self().ArtifactView)
				require.Equal(t, count, obj.Self().Fields["count"])
			}

			viewed, err := view.Apply(ctx, srv, object(name, "0"))
			require.NoError(t, err)
			requireViewed(viewed, "0")
			again, err := view.Apply(ctx, srv, viewed)
			require.NoError(t, err)
			id, err := viewed.ID()
			require.NoError(t, err)
			againID, err := again.ID()
			require.NoError(t, err)
			require.Equal(t, id.EngineResultID(), againID.EngineResultID(), "a second application must add no wrapper")

			// The cached result is an object too: selecting the view again
			// finds it, as does loading its ID.
			cached, err := view.Apply(ctx, srv, object(name, "0"))
			require.NoError(t, err)
			require.True(t, cached.HitCache())
			requireViewed(cached, "0")
			loaded, err := srv.LoadType(ctx, id)
			require.NoError(t, err)
			requireViewed(loaded, "0")

			// A tool's same-type return records its state on the viewed object,
			// and the next return records on that.
			for _, count := range []string{"1", "2"} {
				viewed, err = WithModuleObjectFields(ctx, srv, viewed, object(name+"-"+count, count))
				require.NoError(t, err)
				requireViewed(viewed, count)
			}
		})
	}
}

// Two checks can filter equal collections at the same moment. Each then gets a
// result of its own, and what one computes over its result still answers for the
// other: the two results hold the same.
func TestArtifactViewsAppliedAtOnceHoldTheSame(t *testing.T) {
	routes, both := []string{"unit", "e2e"}, make(chan struct{})
	var arrived atomic.Int32
	ctx, srv, _, view := artifactViewRoutes(t, func() {
		if int(arrived.Add(1)) == len(routes) {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			t.Error("one view waits for the other")
		}
	}, []string{"unit.a", "e2e.a"}, routes...)
	input, err := view.input()
	require.NoError(t, err)

	filtered := make([]dagql.AnyObjectResult, len(routes))
	var group errgroup.Group
	for i, route := range routes {
		group.Go(func() error {
			return srv.Select(ctx, srv.Root(), &filtered[i], dagql.Selector{Field: route},
				dagql.Selector{Field: artifactViewField, Args: []dagql.NamedInput{{Name: "view", Value: input}}})
		})
	}
	require.NoError(t, group.Wait())
	results, held := map[uint64]bool{}, map[digest.Digest]bool{}
	for _, result := range filtered {
		id, err := result.ID()
		require.NoError(t, err)
		results[id.EngineResultID()] = true
		dig, err := dagql.HeldDigest(ctx, result)
		require.NoError(t, err)
		held[dig] = true
	}
	require.Len(t, results, 2)
	require.Len(t, held, 1)
}

func TestArtifactViewLazyReferenceDefersProducerAndRetainsSelection(t *testing.T) {
	// Both engines install the same schema, but share no cached results.
	setup := func() (context.Context, *dagql.Server, *int, *ModuleObject) {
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
		ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "lazy-view-client", SessionID: "lazy-view-session"})
		obj, _ := collectionTestObject(t, TypeDefKindString, []any{"a", "b", "c"})
		obj.TypeDef = newTypeDefAttachedResult(t, ctx, cache, srv, "lazy-view-type", obj.TypeDef).Self()
		source := newTypeDefAttachedResult(t, ctx, cache, srv, "lazy-view-source", &ModuleSource{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{ContextDirectoryPath: "/test"}})
		obj.Module = newTypeDefAttachedResult(t, ctx, cache, srv, "lazy-view-module", &Module{NameField: "test", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(nil, nil)})
		class := dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: obj})
		viewField, err := obj.artifactViewField()
		require.NoError(t, err)
		viewField.Spec.Module, viewField.Spec.ModuleProvider = nil, nil
		class.Install(viewField)
		srv.InstallObject(class)
		calls := new(int)
		dagql.Fields[*Query]{{
			Spec: &dagql.FieldSpec{Name: "lazyCollection", Type: obj},
			Func: func(ctx context.Context, _ dagql.ObjectResult[*Query], _ map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
				*calls++
				return dagql.NewObjectResultForCurrentCall(ctx, srv, &ModuleObject{Module: obj.Module, TypeDef: obj.TypeDef, Fields: map[string]any{"Keys": []any{"a", "b", "c"}}})
			},
		}}.Install(srv)
		return ctx, srv, calls, obj
	}
	ctx, srv, calls, obj := setup()
	view, err := newArtifactView(artifactViewState{Rules: []artifactViewRule{{Dimension: "/cases", Type: obj.TypeDef.Name, Keys: []string{"b"}, UniqueType: true}}})
	require.NoError(t, err)
	producer := call.New().Append(obj.Type(), "lazyCollection")
	deferred, err := view.ApplyToID(ctx, srv, producer)
	require.NoError(t, err)
	require.Equal(t, 0, *calls, "binding must not run the producer")
	require.Equal(t, artifactViewField, deferred.Field())
	again, err := view.ApplyToID(ctx, srv, deferred)
	require.NoError(t, err)
	require.Equal(t, deferred.Digest(), again.Digest(), "the second argument pass must not add another wrapper")
	encoded, err := deferred.Encode()
	require.NoError(t, err)
	var restored call.ID
	require.NoError(t, restored.Decode(encoded))
	freshCtx, freshServer, freshCalls, _ := setup()
	result, err := freshServer.Load(freshCtx, &restored)
	require.NoError(t, err)
	require.Equal(t, 1, *freshCalls, "explicit loading runs the producer once")
	selected, ok := dagql.UnwrapAs[*ModuleObject](result)
	require.True(t, ok)
	keys, err := selected.collectionKeys(freshCtx)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, "b", keys[0].text)
	delta, err := selected.collectionDelta(freshCtx)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c"}, delta.RemovedKeys)
	require.Equal(t, 0, *calls, "the original engine must never evaluate the producer")
}
