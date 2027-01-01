package core

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// moduleOwnershipRuntime is an in-process stand-in for a container runtime. It
// scopes the module it is handed exactly as Container.WithExec does, so a call
// through a stale operational module fails the same way it would in the
// engine, and it records which operational module executed each call.
type moduleOwnershipRuntime struct {
	moduleSourceAttachTestSDK

	selfCalls bool
	getResult JSON
	// during, if set, runs at the start of every call, with the context the
	// runtime was called with. It stands for a function that takes as long as
	// its caller lets it.
	during func(ctx context.Context) error
	// building, if set, is what the build of the runtime does for a call.
	building func(ctx context.Context)
	// newResult, if set, is what the constructor returns.
	newResult JSON

	mu               sync.Mutex
	constructorCalls int
	executedModules  []uint64
}

func (sdk *moduleOwnershipRuntime) AlwaysEnablesSelfCalls() bool { return sdk.selfCalls }

func (sdk *moduleOwnershipRuntime) AsRuntime() (Runtime, bool)             { return sdk, true }
func (sdk *moduleOwnershipRuntime) CloneForModuleSource(*ModuleSource) SDK { return sdk }
func (sdk *moduleOwnershipRuntime) Runtime(ctx context.Context, _ *SchemaBuilder, _ dagql.ObjectResult[*ModuleSource]) (ModuleRuntime, error) {
	if sdk.building != nil {
		sdk.building(ctx)
	}
	return sdk, nil
}

func (*moduleOwnershipRuntime) AsContainer() (dagql.ObjectResult[*Container], bool) {
	return dagql.ObjectResult[*Container]{}, false
}

func (sdk *moduleOwnershipRuntime) Call(ctx context.Context, _ *engineutil.ExecutionMetadata, fnCall *FunctionCall, mod dagql.ObjectResult[*Module]) error {
	if sdk.during != nil {
		if err := sdk.during(ctx); err != nil {
			return err
		}
	}
	if _, err := ImplementationScopedModule(ctx, mod); err != nil {
		return err
	}
	modID, err := mod.ID()
	if err != nil {
		return err
	}
	sdk.mu.Lock()
	sdk.executedModules = append(sdk.executedModules, modID.EngineResultID())
	if fnCall.Name == "" {
		sdk.constructorCalls++
	}
	sdk.mu.Unlock()
	switch fnCall.Name {
	case "", "copy":
		if fnCall.Name == "" && sdk.newResult != nil {
			return fnCall.ReturnValue(ctx, sdk.newResult)
		}
		return fnCall.ReturnValue(ctx, JSON(`{"message":"from runtime"}`))
	case "Get":
		if sdk.getResult != nil {
			return fnCall.ReturnValue(ctx, sdk.getResult)
		}
		return fnCall.ReturnValue(ctx, JSON(`{"message":`+string(fnCall.InputArgs[0].Value)+`}`))
	case "check":
		for _, arg := range fnCall.InputArgs {
			if arg.Name == "label" {
				return fnCall.ReturnValue(ctx, arg.Value)
			}
		}
		return fnCall.ReturnValue(ctx, JSON(`"ok"`))
	default:
		return fmt.Errorf("unexpected function %q", fnCall.Name)
	}
}

func (sdk *moduleOwnershipRuntime) executed() []uint64 {
	sdk.mu.Lock()
	defer sdk.mu.Unlock()
	return append([]uint64(nil), sdk.executedModules...)
}

func (sdk *moduleOwnershipRuntime) constructed() int {
	sdk.mu.Lock()
	defer sdk.mu.Unlock()
	return sdk.constructorCalls
}

// installModuleOwnershipTestClasses installs the Module classes with an
// implementation-scoped resolver that follows the production shape: a clone of
// the operational module under a content digest derived only from the
// implementation and variant, never from the operational module's identity.
func installModuleOwnershipTestClasses(dag *dagql.Server) {
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Module]{Typed: &Module{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
	// the context directories of the modules' sources, whose digests key the
	// modules' implementations
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	dagql.Fields[*Directory]{
		dagql.Func("digest", func(_ context.Context, dir *Directory, _ struct{}) (dagql.String, error) {
			return dagql.String(dir.filesDigest), nil
		}),
	}.Install(dag)
	dagql.Fields[*Module]{
		dagql.NodeFunc("_implementationScoped", func(ctx context.Context, mod dagql.ObjectResult[*Module], _ struct{}) (dagql.ObjectResult[*Module], error) {
			res, err := dagql.NewObjectResultForCurrentCall(ctx, dag, mod.Self().Clone())
			if err != nil {
				return res, err
			}
			return res.WithContentDigest(ctx, digest.FromString("Module._implementationScoped:test-implementation:"+mod.Self().AsModuleVariantDigest))
		}),
	}.Install(dag)
}

// moduleOwnershipTypeDef declares an object with a string field, a function
// taking an argument, a function returning the object type, and optionally an
// explicit constructor that goes through the runtime.
func moduleOwnershipTypeDef(t testing.TB, dag *dagql.Server, objectName string, explicitConstructor bool) dagql.ObjectResult[*TypeDef] {
	t.Helper()
	prefix := "ownership-" + objectName
	stringType := newTypeDefDetachedResult(t, dag, prefix+"-string", &TypeDef{Kind: TypeDefKindString})
	objectRef := newTypeDefDetachedResult(t, dag, prefix+"-ref", NewObjectTypeDef(objectName, "", nil))
	objectType := newTypeDefDetachedResult(t, dag, prefix+"-ref-type", (&TypeDef{}).WithObjectTypeDef(objectRef))
	obj := NewObjectTypeDef(objectName, "", nil)
	obj.Fields = dagql.ObjectResultArray[*FieldTypeDef]{
		newTypeDefDetachedResult(t, dag, prefix+"-message", NewFieldTypeDef("message", stringType, "", nil)),
	}
	check := NewFunction("check", stringType)
	check.Args = dagql.ObjectResultArray[*FunctionArg]{
		newTypeDefDetachedResult(t, dag, prefix+"-label", NewFunctionArg("label", stringType, "", nil, "", "", nil, nil)),
	}
	obj.Functions = dagql.ObjectResultArray[*Function]{
		newTypeDefDetachedResult(t, dag, prefix+"-check", check),
		newTypeDefDetachedResult(t, dag, prefix+"-copy", NewFunction("copy", objectType)),
	}
	if explicitConstructor {
		obj.Constructor = dagql.NonNull(newTypeDefDetachedResult(t, dag, prefix+"-constructor", NewFunction("", objectType)))
	}
	objRes := newTypeDefDetachedResult(t, dag, prefix+"-def", obj)
	return newTypeDefDetachedResult(t, dag, prefix+"-type", (&TypeDef{}).WithObjectTypeDef(objRes))
}

type moduleOwnershipTest struct {
	t           testing.TB
	cache       *dagql.Cache
	root        *Query
	dag         *dagql.Server
	runtime     *moduleOwnershipRuntime
	moduleCount int
}

func newModuleOwnershipTest(t testing.TB, opts ...dagql.CacheOption) *moduleOwnershipTest {
	t.Helper()
	cache, err := dagql.NewCache(t.Context(), "", nil, nil, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	root := &Query{}
	testSrv := &moduleObjectTestServer{
		mockServer: &mockServer{moduleSource: &ModuleSource{Kind: ModuleSourceKindDir}},
		cache:      cache,
		root:       root,
	}
	root.Server = testSrv
	dag := newCoreDagqlServerForTest(t, root)
	testSrv.dag = dag
	installModuleOwnershipTestClasses(dag)
	installTypeDefTestClasses(dag)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*LLM]{Typed: &LLM{}}))
	// A module source's .env user defaults are a Secret (SetUserDefaults).
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Secret]{Typed: &Secret{}}))
	return &moduleOwnershipTest{t: t, cache: cache, root: root, dag: dag, runtime: &moduleOwnershipRuntime{}}
}

// publishLLM publishes an LLM value carrying the given bindings as a cache
// row in the session of ctx, exactly as a resolver returning it would, so the
// row's dependency attachment runs.
func (f *moduleOwnershipTest) publishLLM(ctx context.Context, mcp *MCP) dagql.ObjectResult[*LLM] {
	f.t.Helper()
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(f.t, err)
	llm := &LLM{mcp: mcp}
	llmCall := moduleObjectTestSyntheticCall("ownership-llm-"+md.SessionID, llm)
	detached, err := dagql.NewObjectResultForCall(llm, f.dag, llmCall)
	require.NoError(f.t, err)
	publishedAny, err := f.cache.GetOrInitCall(ctx, md.SessionID, f.dag, &dagql.CallRequest{ResultCall: llmCall}, dagql.ValueFunc(detached))
	require.NoError(f.t, err)
	published, ok := publishedAny.(dagql.ObjectResult[*LLM])
	require.True(f.t, ok)
	return published
}

func (f *moduleOwnershipTest) session(id string) context.Context {
	ctx := engine.ContextWithClientMetadata(f.t.Context(), &engine.ClientMetadata{ClientID: id, SessionID: id})
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, f.cache), f.root)
	f.t.Cleanup(func() { _ = f.cache.ReleaseSession(context.Background(), id) })
	return ctx
}

// scopedSession is a session whose client holds a lifecycle lease under the
// given authority, as the engine's own clients do, so the session's closing
// can begin while its calls run.
func (f *moduleOwnershipTest) scopedSession(id string, authority *engine.ClientScopeAuthority) context.Context {
	f.t.Helper()
	ctx := f.session(id)
	// A call that starts a shared run clones the lease of its scope, as the
	// session's own leases do, and the clone keeps the session's authority.
	var newLease func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLeaseWithDelegation(kind, owner, func() {},
			func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
				return newLease(kind, owner), nil
			}, nil, authority)
	}
	lease := newLease(engine.ClientLeaseRequest, id)
	f.t.Cleanup(lease.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: id, SessionID: id}, lease)
	require.NoError(f.t, err)
	ctx, err = engine.ContextWithClientScope(ctx, scope)
	require.NoError(f.t, err)
	return ctx
}

func (f *moduleOwnershipTest) release(ctx context.Context) {
	f.t.Helper()
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(f.t, err)
	require.NoError(f.t, f.cache.ReleaseSession(ctx, md.SessionID))
}

type moduleOwnershipModuleOpts struct {
	variant string
	// installedAs installs the module under another name than its source's.
	installedAs string
	// revision, if set, gives the module's source a context directory of its
	// own, whose digest is made from it, and keys the source by it. Without
	// it the source has a context directory common to the modules of a test.
	revision            string
	explicitConstructor bool
	// objects are the types of the module besides its main object's.
	objects []*ObjectTypeDef
	// git makes the module's source a Git module's, so that its calls carry
	// the commit it is loaded at.
	git         bool
	deps        []Mod
	includeSelf bool
}

// module builds and attaches an operational module in the given session. Its
// main object is named after the module so the default or explicit constructor
// lands on Query.
func (f *moduleOwnershipTest) module(ctx context.Context, name string, opts moduleOwnershipModuleOpts) dagql.ObjectResult[*Module] {
	f.t.Helper()
	src := &ModuleSource{
		Kind:               ModuleSourceKindDir,
		ModuleName:         name,
		ModuleOriginalName: name,
		SDKImpl:            f.runtime,
	}
	if opts.git {
		src.Kind = ModuleSourceKindGit
		src.Git = &GitModuleSource{Commit: "0123456789abcdef0123456789abcdef01234567"}
	}
	srcOp := "ownership-source-" + name
	// Every module's source has a context directory, which the hook of its
	// functions reads the module's implementation from. It has the operation that
	// makes an empty directory, so that the module can be exported.
	contextRevision := "unversioned"
	if opts.revision != "" {
		srcOp += "-" + opts.revision
		contextRevision = opts.revision
	}
	src.ContextDirectory = newTypeDefDetachedResult(f.t, f.dag, "ownership-context-"+contextRevision, &Directory{
		Dir:         new(LazyAccessor[string, *Directory]),
		Snapshot:    new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		Platform:    Platform{OS: "linux", Architecture: "amd64"},
		Lazy:        &DirectoryScratchLazy{LazyState: NewLazyState()},
		filesDigest: digest.FromString(contextRevision),
	})
	srcRes := newTypeDefDetachedResult(f.t, f.dag, srcOp, src)
	installed := name
	if opts.installedAs != "" {
		installed = opts.installedAs
	}
	mod := &Module{
		NameField:             installed,
		OriginalName:          name,
		Source:                dagql.NonNull(srcRes),
		Deps:                  NewSchemaBuilder(f.root, opts.deps),
		ObjectDefs:            dagql.ObjectResultArray[*TypeDef]{moduleOwnershipTypeDef(f.t, f.dag, name, opts.explicitConstructor)},
		AsModuleVariantDigest: opts.variant,
		IncludeSelfInDeps:     opts.includeSelf,
	}
	for _, def := range opts.objects {
		mod.ObjectDefs = append(mod.ObjectDefs, newTypeDefDetachedResult(f.t, f.dag, "ownership-"+name+"-"+def.Name+"-type",
			(&TypeDef{}).WithObjectTypeDef(newTypeDefDetachedResult(f.t, f.dag, "ownership-"+name+"-"+def.Name, def))))
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(f.t, err)
	// Each call produces a distinct operational module row, even for the same
	// name in the same session: the operational identity is per producer.
	f.moduleCount++
	modCall := moduleObjectTestSyntheticCall(fmt.Sprintf("ownership-module-%s-%s-%d", name, md.SessionID, f.moduleCount), mod)
	detached, err := dagql.NewObjectResultForCall(mod, f.dag, modCall)
	require.NoError(f.t, err)
	attachedAny, err := f.cache.GetOrInitCall(ctx, md.SessionID, f.dag, &dagql.CallRequest{ResultCall: modCall}, dagql.ValueFunc(detached))
	require.NoError(f.t, err)
	attached, ok := attachedAny.(dagql.ObjectResult[*Module])
	require.True(f.t, ok)
	return attached
}

func (f *moduleOwnershipTest) install(ctx context.Context, dag *dagql.Server, mod dagql.ObjectResult[*Module]) *ObjectTypeDef {
	f.t.Helper()
	objDef := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	require.NoError(f.t, (&ModuleObject{Module: mod, TypeDef: objDef}).Install(ctx, dag))
	return objDef
}

// assertReleased prunes persisted retention roots (constructors and functions
// are persistable) and then requires that nothing else retains any row: the
// ownership edges added by holders must not form cycles.
func (f *moduleOwnershipTest) assertReleased(msg string) {
	f.t.Helper()
	_, err := f.cache.Prune(f.t.Context(), []dagql.CachePrunePolicy{{All: true}})
	require.NoError(f.t, err)
	require.Equal(f.t, 0, f.cache.Size(), msg)
}

func resultID(t testing.TB, res dagql.AnyResult) uint64 {
	t.Helper()
	id, err := res.ID()
	require.NoError(t, err)
	require.NotNil(t, id)
	return id.EngineResultID()
}

func loadable(ctx context.Context, dag *dagql.Server, res dagql.AnyResult) error {
	id, err := res.ID()
	if err != nil {
		return err
	}
	_, err = dag.Load(ctx, id)
	return err
}

func (f *moduleOwnershipTest) batchType(ctx context.Context) *ModuleObject {
	t := f.t
	mod := f.module(ctx, "item", moduleOwnershipModuleOpts{})
	f.install(ctx, f.dag, mod)
	list := newTypeDefDetachedResult(t, f.dag, "list", &ListTypeDef{ElementTypeDef: mod.Self().ObjectDefs[0]})
	items := newTypeDefDetachedResult(t, f.dag, "items", (&TypeDef{}).WithListOf(list))
	def := NewObjectTypeDef("Batch", "", nil)
	def.Fields = append(def.Fields, newTypeDefDetachedResult(t, f.dag, "field", NewFieldTypeDef("items", items, "", nil)))
	shape := &ModuleObject{Module: mod, TypeDef: def}
	require.NoError(t, shape.Install(ctx, f.dag))
	return shape
}

// A function can expire its result before dependency attachment. It must
// still be usable as its fields' receiver.
func TestModuleObjectInlineListExpiredAtPublication(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("producer")
	shape := f.batchType(ctx)
	batch := dagql.NodeFunc("batch", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*ModuleObject], error) {
		obj := &ModuleObject{Module: shape.Module, TypeDef: shape.TypeDef, Fields: map[string]any{
			"items": []any{map[string]any{"message": "one"}},
		}}
		dagql.ExpireBy(ctx, 1)
		dagql.DeclinePersistence(ctx)
		return dagql.NewObjectResultForCurrentCall(ctx, f.dag, obj)
	}).WithInput(dagql.PerCallInput)
	batch.Spec.Type = shape
	dagql.Fields[*Query]{batch}.Install(f.dag)
	for i := range 4 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			var batch dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &batch, dagql.Selector{Field: "batch"}))
			require.Equal(t, []any{map[string]any{"message": "one"}}, batch.Self().Fields["items"])
		})
	}
}

// The same recipe can publish different results. Each parent must keep
// its own inline data, even while the previous session still holds its copy.
func TestModuleObjectInlineListSameRecipe(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	shape := f.batchType(f.session("install"))
	frame := moduleObjectTestSyntheticCall("batch", shape)
	for _, session := range []string{"first", "second"} {
		ctx := f.session(session)
		published, err := f.cache.GetOrInitCall(ctx, session, f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
			dagql.DeclineReuse(ctx)
			return dagql.NewObjectResultForCall(&ModuleObject{Module: shape.Module, TypeDef: shape.TypeDef, Fields: map[string]any{
				"items": []any{map[string]any{"message": session}},
			}}, f.dag, frame)
		})
		require.NoError(t, err)
		batch := published.(dagql.ObjectResult[*ModuleObject])
		require.Equal(t, []any{map[string]any{"message": session}}, batch.Self().Fields["items"])

		view, err := newArtifactView(artifactViewState{})
		require.NoError(t, err)
		viewed, err := view.Apply(ctx, f.dag, batch)
		require.NoError(t, err)
		fields, err := moduleFunctionReceiverFields(ctx, &CallOpts{ParentTyped: viewed})
		require.NoError(t, err)
		require.Equal(t, batch.Self().Fields, fields)

		var item dagql.ObjectResult[*ModuleObject]
		require.NoError(t, f.dag.Select(ctx, batch, &item, dagql.Selector{Field: "items", Nth: 1}))
		require.Equal(t, session, item.Self().Fields["message"])
	}
}

// Reading a stored handle must not teach two distinct items the same alias.
func TestModuleObjectExpiredStoredHandle(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("producer")
	mod := f.module(ctx, "item", moduleOwnershipModuleOpts{})
	f.install(ctx, f.dag, mod)
	itemType := mod.Self().ObjectDefs[0]
	def := NewObjectTypeDef("Holder", "", nil)
	def.Fields = append(def.Fields, newTypeDefDetachedResult(t, f.dag, "field", NewFieldTypeDef("item", itemType, "", nil)))
	shape := &ModuleObject{Module: mod, TypeDef: def}
	require.NoError(t, shape.Install(ctx, f.dag))
	frame := moduleObjectTestSyntheticCall("holder", shape)
	for _, message := range []string{"first", "second"} {
		item := &ModuleObject{Module: mod, TypeDef: itemType.Self().AsObject.Value.Self(), Fields: map[string]any{"message": message}}
		child, err := dagql.NewObjectResultForCall(item, f.dag, moduleObjectTestSyntheticCall(message, item))
		require.NoError(t, err)
		attached, err := f.cache.AttachResult(ctx, "producer", f.dag, child)
		require.NoError(t, err)
		id, err := attached.ID()
		require.NoError(t, err)
		encoded, err := id.Encode()
		require.NoError(t, err)
		parent, err := f.cache.GetOrInitCall(ctx, "producer", f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
			dagql.DeclineReuse(ctx)
			return dagql.NewObjectResultForCall(&ModuleObject{Module: mod, TypeDef: def, Fields: map[string]any{"item": encoded}}, f.dag, frame)
		})
		require.NoError(t, err)
		var selected dagql.ObjectResult[*ModuleObject]
		require.NoError(t, f.dag.Select(ctx, parent.(dagql.AnyObjectResult), &selected, dagql.Selector{Field: "item"}))
		require.Equal(t, message, selected.Self().Fields["message"])
		loaded, err := f.dag.Load(ctx, id)
		require.NoError(t, err)
		require.Equal(t, resultID(t, attached), resultID(t, loaded))
	}
}

func (f *moduleOwnershipTest) publishExpired(ctx context.Context, shape *ModuleObject, fields map[string]any) dagql.ObjectResult[*ModuleObject] {
	f.t.Helper()
	frame := moduleObjectTestSyntheticCall("expired", shape)
	published, err := f.cache.GetOrInitCall(ctx, "holder", f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
		dagql.DeclineReuse(ctx)
		return dagql.NewObjectResultForCall(&ModuleObject{Module: shape.Module, TypeDef: shape.TypeDef, Fields: fields}, f.dag, frame)
	})
	require.NoError(f.t, err)
	return published.(dagql.ObjectResult[*ModuleObject])
}

func TestModuleObjectExpiredStateSelectors(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("holder")
	shape := f.batchType(ctx)
	previous, err := dagql.NewObjectResultForCall(shape, f.dag, moduleObjectTestSyntheticCall("previous", shape))
	require.NoError(t, err)
	attached, err := f.cache.AttachResult(ctx, "holder", f.dag, previous)
	require.NoError(t, err)
	id, err := attached.ID()
	require.NoError(t, err)
	value, err := stateValueInput("updated")
	require.NoError(t, err)
	for _, message := range []string{"one", "two"} {
		batch := f.publishExpired(ctx, shape, map[string]any{"default": message})
		for _, sel := range []dagql.Selector{
			{Field: rebindModuleObjectStateField, Args: []dagql.NamedInput{{Name: "previous", Value: dagql.NewAnyID(id)}}},
			{Field: withModuleObjectFieldName, Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("other")}, {Name: "value", Value: value}}},
		} {
			t.Run(message+"/"+sel.Field, func(t *testing.T) {
				var result dagql.ObjectResult[*ModuleObject]
				require.NoError(t, f.dag.Select(ctx, batch, &result, sel))
				require.Equal(t, message, result.Self().Fields["default"])
			})
		}
	}
}

func TestModuleObjectRebindRepublishedPrevious(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("holder")
	shape := f.batchType(ctx)
	target, err := dagql.NewObjectResultForCall(shape, f.dag, moduleObjectTestSyntheticCall("target", shape))
	require.NoError(t, err)
	attached, err := f.cache.AttachResult(ctx, "holder", f.dag, target)
	require.NoError(t, err)
	for _, message := range []string{"one", "two"} {
		previous := f.publishExpired(ctx, shape, map[string]any{"other": message})
		id, err := previous.ID()
		require.NoError(t, err)
		var result dagql.ObjectResult[*ModuleObject]
		require.NoError(t, f.dag.Select(ctx, attached.(dagql.AnyObjectResult), &result, dagql.Selector{
			Field: rebindModuleObjectStateField, Args: []dagql.NamedInput{{Name: "previous", Value: dagql.NewAnyID(id)}},
		}))
		require.Equal(t, message, result.Self().Fields["other"])
	}
}

func TestModuleObjectCollectionGetStoredHandle(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("holder")
	mod := f.module(ctx, "item", moduleOwnershipModuleOpts{})
	item := &ModuleObject{Module: mod, TypeDef: f.install(ctx, f.dag, mod), Fields: map[string]any{"message": "one"}}
	child, err := dagql.NewObjectResultForCall(item, f.dag, moduleObjectTestSyntheticCall("item", item))
	require.NoError(t, err)
	attached, err := f.cache.AttachResult(ctx, "holder", f.dag, child)
	require.NoError(t, err)
	id, err := attached.ID()
	require.NoError(t, err)
	encoded, err := id.Encode()
	require.NoError(t, err)
	f.runtime.getResult = JSON(fmt.Sprintf("%q", encoded))

	items, _ := collectionTestObject(t, TypeDefKindString, nil)
	items.TypeDef.Functions[0].Self().CachePolicy = FunctionCachePolicyPerSession
	shape := &ModuleObject{Module: mod, TypeDef: items.TypeDef, Fields: map[string]any{"Keys": []any{"one"}}}
	require.NoError(t, shape.Install(ctx, f.dag))
	collection, err := dagql.NewObjectResultForCall(shape, f.dag, moduleObjectTestSyntheticCall("collection", shape))
	require.NoError(t, err)
	parent, err := f.cache.AttachResult(ctx, "holder", f.dag, collection)
	require.NoError(t, err)
	for i, session := range []context.Context{ctx, f.session("other")} {
		for range 2 {
			var got dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(session, parent.(dagql.AnyObjectResult), &got, dagql.Selector{Field: "get", Args: []dagql.NamedInput{{Name: "key", Value: dagql.String("one")}}}))
			require.Equal(t, resultID(t, attached), resultID(t, got))
		}
		require.Len(t, f.runtime.executed(), i+1)
	}
}

func TestModuleObjectExpiredCollectionSelectors(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("holder")
	mod := f.module(ctx, "item", moduleOwnershipModuleOpts{})
	f.install(ctx, f.dag, mod)
	items, _ := collectionTestObject(t, TypeDefKindString, nil)
	shape := &ModuleObject{Module: mod, TypeDef: items.TypeDef}
	require.NoError(t, shape.Install(ctx, f.dag))
	for _, key := range []string{"first", "second"} {
		collection := f.publishExpired(ctx, shape, map[string]any{"Keys": []any{"shared", key}, "state": key})
		t.Run(key+"/keys", func(t *testing.T) {
			var keys []dagql.String
			require.NoError(t, f.dag.Select(ctx, collection, &keys, dagql.Selector{Field: "keys"}))
			require.Equal(t, []dagql.String{"shared", dagql.String(key)}, keys)
		})
		t.Run(key+"/subset", func(t *testing.T) {
			var subset dagql.ObjectResult[*ModuleObject]
			keys := dagql.DynamicArrayInput{Elem: dagql.String(""), Values: []dagql.Input{dagql.String("shared")}}
			require.NoError(t, f.dag.Select(ctx, collection, &subset, dagql.Selector{Field: "subset", Args: []dagql.NamedInput{{Name: "keys", Value: keys}}}))
			require.Equal(t, key, subset.Self().Fields["state"])
		})
		t.Run(key+"/get", func(t *testing.T) {
			var item dagql.ObjectResult[*ModuleObject]
			err := f.dag.Select(ctx, collection, &item, dagql.Selector{Field: "get", Args: []dagql.NamedInput{{Name: "key", Value: dagql.String("first")}}})
			if key == "first" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "does not contain key")
			}
		})
		t.Run(key+"/list", func(t *testing.T) {
			var list []dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(ctx, collection, &list, dagql.Selector{Field: "list"}))
			require.Len(t, list, 2)
			require.Equal(t, key, list[1].Self().Fields["message"])
		})
	}
}

// A class installed in one session keeps dispatching after that session ends,
// as long as some cache row holds the operational module. A cached module
// object is such a holder: it owns its module, the module is scoped again in
// the calling session, and the runtime still executes the exact operational
// module the class captured.
func TestModuleObjectMethodsDispatchAfterInstallingSessionRelease(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "default constructor", true: "explicit constructor"}[explicit], func(t *testing.T) {
			f := newModuleOwnershipTest(t)
			producer, consumer := f.session("producer"), f.session("consumer")
			mod := f.module(producer, "example", moduleOwnershipModuleOpts{explicitConstructor: explicit})
			modID := resultID(t, mod)
			f.install(producer, f.dag, mod)

			var first dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(producer, f.dag.Root(), &first, dagql.Selector{Field: "example"}))
			require.Equal(t, modID, resultID(t, first.Self().Module), "the payload captures the operational module")
			firstFrame, err := first.ResultCall()
			require.NoError(t, err)
			require.Equal(t, "example", firstFrame.Module.Name)
			require.Equal(t, !explicit, firstFrame.FollowsFromInputs, "the default constructor runs nothing; a constructor function does")
			scopedID := firstFrame.Module.ResultRef.ResultID
			require.NotZero(t, scopedID)
			require.NotEqual(t, modID, scopedID, "calls are keyed by the scoped module, not the operational one")

			// The consumer retains the object before the producer leaves.
			firstID, err := first.ID()
			require.NoError(t, err)
			heldAny, err := f.dag.Load(consumer, firstID)
			require.NoError(t, err)
			held, ok := heldAny.(dagql.ObjectResult[*ModuleObject])
			require.True(t, ok)
			f.release(producer)
			require.NoError(t, loadable(consumer, f.dag, mod), "the object must keep its module alive")

			var out string
			require.NoError(t, f.dag.Select(consumer, held, &out, dagql.Selector{
				Field: "check",
				Args:  []dagql.NamedInput{{Name: "label", Value: dagql.String("from consumer")}},
			}))
			require.Equal(t, "from consumer", out)
			executed := f.runtime.executed()
			require.Equal(t, modID, executed[len(executed)-1], "the runtime executes the captured operational module")

			var copied dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(consumer, held, &copied, dagql.Selector{Field: "copy"}))
			require.Equal(t, modID, resultID(t, copied.Self().Module), "results keep the operational module")
			copiedFrame, err := copied.ResultCall()
			require.NoError(t, err)
			require.NotZero(t, copiedFrame.Module.ResultRef.ResultID)
			// What a module function returns is named by its content; the
			// default constructor runs no function.
			require.NotEmpty(t, copiedFrame.ContentDigest())
			require.Equal(t, explicit, firstFrame.ContentDigest() != "")
			require.NoError(t, f.dag.Select(consumer, copied, &out, dagql.Selector{Field: "message"}))
			require.Equal(t, "from runtime", out)

			// Equivalent scoping across sessions: a fresh session re-scopes the
			// module and lands on the same implementation identity.
			later := f.session("later")
			copiedID, err := copied.ID()
			require.NoError(t, err)
			_, err = f.dag.Load(later, copiedID)
			require.NoError(t, err)
			var again dagql.ObjectResult[*ModuleObject]
			require.NoError(t, f.dag.Select(later, held, &again, dagql.Selector{Field: "copy"}))
			require.Equal(t, resultID(t, copied), resultID(t, again), "warm dispatch reuses the cached result")

			f.release(consumer)
			f.release(later)
			f.assertReleased("object, scoped rows, and module must all be released together")
		})
	}
}

// Retaining a module object retains the module it embeds, including for empty
// objects, and the module never retains the object in return.
func TestModuleObjectRetainsEmbeddedModule(t *testing.T) {
	for _, withFields := range []bool{false, true} {
		t.Run(fmt.Sprintf("fields=%v", withFields), func(t *testing.T) {
			f := newModuleOwnershipTest(t)
			producer, reader := f.session("producer"), f.session("reader")
			mod := f.module(producer, "owner", moduleOwnershipModuleOpts{})
			modID := resultID(t, mod)
			objDef := f.install(producer, f.dag, mod)

			obj := &ModuleObject{Module: mod, TypeDef: objDef}
			if withFields {
				obj.Fields = map[string]any{"message": "value"}
			}
			// Deliberately omit module provenance from the call: the payload's
			// module must be owned even when the frame references nothing.
			objCall := moduleObjectTestSyntheticCall("ownership-object", obj)
			objRes, err := dagql.NewObjectResultForCall(obj, f.dag, objCall)
			require.NoError(t, err)
			objAny, err := f.cache.GetOrInitCall(producer, "producer", f.dag, &dagql.CallRequest{ResultCall: objCall}, dagql.ValueFunc(objRes))
			require.NoError(t, err)
			objID, err := objAny.ID()
			require.NoError(t, err)
			_, err = f.dag.Load(reader, objID)
			require.NoError(t, err)

			f.release(producer)
			require.NoError(t, loadable(reader, f.dag, mod), "retaining the object must retain its embedded module")
			f.release(reader)
			f.assertReleased("the module must not retain the object in return")
			_ = modID
		})
	}
}

// A module owns its dependency modules, so its dependency schema stays
// dispatchable after the session that first built it ends: a later session
// builds its own from the module's Deps, and the dependency's class scopes
// the dependency module in the calling session.
func TestModuleDependencySchemaDispatchesAfterInstallingSessionRelease(t *testing.T) {
	f := newModuleOwnershipTest(t)
	producer, consumer := f.session("producer"), f.session("consumer")
	dep := f.module(producer, "dep", moduleOwnershipModuleOpts{})
	depID := resultID(t, dep)
	owner := f.module(producer, "owner", moduleOwnershipModuleOpts{deps: []Mod{NewUserMod(dep)}})

	depSchema, err := owner.Self().Deps.Schema(producer)
	require.NoError(t, err)
	_, ok := depSchema.Root().ObjectType().FieldSpec("dep", "")
	require.True(t, ok, "the dependency's constructor is installed in the owner's schema")

	require.NoError(t, loadable(consumer, f.dag, owner))
	f.release(producer)
	require.NoError(t, loadable(consumer, f.dag, dep), "the owner keeps its dependency alive")

	consumerSchema, err := owner.Self().Deps.Schema(consumer)
	require.NoError(t, err)
	require.NotSame(t, depSchema, consumerSchema, "the module keeps no schema of its own")

	var obj dagql.ObjectResult[*ModuleObject]
	require.NoError(t, consumerSchema.Select(consumer, consumerSchema.Root(), &obj, dagql.Selector{Field: "dep"}))
	require.Equal(t, depID, resultID(t, obj.Self().Module))
	var out string
	require.NoError(t, consumerSchema.Select(consumer, obj, &out, dagql.Selector{
		Field: "check",
		Args:  []dagql.NamedInput{{Name: "label", Value: dagql.String("through owner")}},
	}))
	require.Equal(t, "through owner", out)
	executed := f.runtime.executed()
	require.Equal(t, depID, executed[len(executed)-1])

	f.release(consumer)
	f.assertReleased("owner, dependency, schema objects, and scoped rows must all be released")
}

// A module that includes itself in its dependency schema installs its own
// class there, capturing itself. That self entry stays a non-owning reference,
// so the module, its schema, and objects created through it are collectible.
func TestModuleSelfDependencySchemaIsCollectible(t *testing.T) {
	f := newModuleOwnershipTest(t)
	producer := f.session("producer")
	f.runtime.selfCalls = true
	mod := f.module(producer, "selfish", moduleOwnershipModuleOpts{includeSelf: true})
	modID := resultID(t, mod)
	var selfEntry bool
	for _, dep := range mod.Self().Deps.Mods() {
		if resultID(t, dep.ModuleResult()) == modID {
			selfEntry = true
		}
	}
	require.True(t, selfEntry, "attachment appends the module to its own dependencies")

	selfSchema, err := mod.Self().Deps.Schema(producer)
	require.NoError(t, err)
	var obj dagql.ObjectResult[*ModuleObject]
	require.NoError(t, selfSchema.Select(producer, selfSchema.Root(), &obj, dagql.Selector{Field: "selfish"}))
	require.Equal(t, modID, resultID(t, obj.Self().Module))
	var out string
	require.NoError(t, selfSchema.Select(producer, obj, &out, dagql.Selector{
		Field: "check",
		Args:  []dagql.NamedInput{{Name: "label", Value: dagql.String("self")}},
	}))
	require.Equal(t, "self", out)

	f.release(producer)
	f.assertReleased("the self entry must not create an ownership cycle")
}

// Bound tools dispatch through the class they were composed with, so the LLM
// row holding the binding owns that class's module for eager and lazy bindings
// alike. A lazy binding never constructs its receiver until a tool runs, the
// module is never reloaded, and an eager binding keeps the composition-time
// class even when the receiver was loaded through another same-named class.
func TestBoundToolsOwnCompositionClassModule(t *testing.T) {
	for _, lazy := range []bool{false, true} {
		t.Run(map[bool]string{false: "eager", true: "lazy"}[lazy], func(t *testing.T) {
			f := newModuleOwnershipTest(t)
			producer, publisher, consumer := f.session("producer"), f.session("publisher"), f.session("consumer")
			mod := f.module(producer, "example", moduleOwnershipModuleOpts{explicitConstructor: true})
			modID := resultID(t, mod)
			f.install(producer, f.dag, mod)
			objType, ok := f.dag.ObjectType("Example")
			require.True(t, ok)
			classModule, ok := ModuleObjectTypeModule(objType)
			require.True(t, ok)
			require.Equal(t, modID, resultID(t, classModule))

			runnerID := call.New().Append(objType.Typed().Type(), "example")
			var mcp *MCP
			if lazy {
				mcp = newMCP().WithLazyTools(runnerID, objType, f.dag.Schema(), nil)
			} else {
				runner, err := f.dag.Load(publisher, runnerID)
				require.NoError(t, err)
				mcp = newMCP().WithTools(runner, f.dag.Schema(), nil)
				require.Equal(t, 1, f.runtime.constructed())
			}

			// The LLM row is published by one session and retained by another;
			// the module must survive both the producer and the publisher.
			published := f.publishLLM(publisher, mcp)
			publishedID, err := published.ID()
			require.NoError(t, err)
			heldAny, err := f.dag.Load(consumer, publishedID)
			require.NoError(t, err)
			held, ok := heldAny.(dagql.ObjectResult[*LLM])
			require.True(t, ok)
			if lazy {
				require.Zero(t, f.runtime.constructed(), "publishing and loading the binding must not construct the receiver")
			}
			f.release(producer)
			f.release(publisher)
			require.NoError(t, loadable(consumer, f.dag, mod), "the LLM row keeps the class's module alive")

			toolsets, err := held.Self().mcp.boundToolsets(f.dag)
			require.NoError(t, err)
			require.Len(t, toolsets, 1)
			var check LLMTool
			for _, tool := range toolsets[0].tools {
				if tool.Name == "check" {
					check = tool
				}
			}
			require.NotEmpty(t, check.Name)
			if lazy {
				require.Zero(t, f.runtime.constructed(), "listing tools must not construct the receiver")
			}
			out, err := check.Call(consumer, map[string]any{"label": "still active"})
			require.NoError(t, err)
			require.Equal(t, "still active", out)
			require.Equal(t, 1, f.runtime.constructed(), "the receiver is constructed exactly once")
			for _, executed := range f.runtime.executed() {
				require.Equal(t, modID, executed, "every call executes the composition-time module")
			}
			out, err = check.Call(consumer, map[string]any{"label": "still active"})
			require.NoError(t, err)
			require.Equal(t, "still active", out)
			require.Equal(t, 1, f.runtime.constructed())

			f.release(consumer)
			f.assertReleased("the module is released with the LLM row's final owner")
		})
	}

	t.Run("receiver loaded through another class", func(t *testing.T) {
		f := newModuleOwnershipTest(t)
		producer, publisher := f.session("producer"), f.session("publisher")
		composed := f.module(producer, "example", moduleOwnershipModuleOpts{variant: "composed"})
		composedID := resultID(t, composed)
		f.install(producer, f.dag, composed)
		composedType, ok := f.dag.ObjectType("Example")
		require.True(t, ok)

		// A second schema defines the same type from a distinct operational
		// module of the same implementation family.
		other := f.module(producer, "example", moduleOwnershipModuleOpts{variant: "other"})
		otherID := resultID(t, other)
		require.NotEqual(t, composedID, otherID, "the receiver's module must be a distinct producer")
		otherDag := newCoreDagqlServerForTest(t, f.root)
		installModuleOwnershipTestClasses(otherDag)
		f.install(producer, otherDag, other)
		var runner dagql.ObjectResult[*ModuleObject]
		require.NoError(t, otherDag.Select(producer, otherDag.Root(), &runner, dagql.Selector{Field: "example"}))
		require.Equal(t, otherID, resultID(t, runner.Self().Module))

		// The binding was composed with the first class and then rebound with
		// a receiver wrapped by the other class, as a state-returning tool
		// loaded through another schema would be.
		bound, err := composedType.New(runner)
		require.NoError(t, err)
		mcp := newMCP().WithTools(bound, f.dag.Schema(), nil)
		require.NoError(t, mcp.rebindBoundTool("Example", runner))
		published := f.publishLLM(publisher, mcp)
		ownedModule, ok := ModuleObjectTypeModule(published.Self().mcp.boundTools[0].objType)
		require.True(t, ok)
		require.Equal(t, composedID, resultID(t, ownedModule), "the binding keeps the composition-time class")

		f.release(producer)
		require.NoError(t, loadable(publisher, f.dag, composed), "the LLM row owns the composition-time class's module")
		require.NoError(t, loadable(publisher, f.dag, other), "the rewrapped receiver still owns its own module")
		f.release(publisher)
		f.assertReleased("both modules are released with the LLM row")
	})
}

// A decoded module object declares the module its decoding class supplied, so
// the cache can make the decoded row own it.
func TestModuleObjectDecodeDeclaresDecodingModule(t *testing.T) {
	f := newModuleOwnershipTest(t)
	producer := f.session("producer")
	mod := f.module(producer, "example", moduleOwnershipModuleOpts{})
	objDef := f.install(producer, f.dag, mod)
	objType, ok := f.dag.ObjectType("Example")
	require.True(t, ok)
	template, ok := objType.Typed().(*ModuleObject)
	require.True(t, ok)
	require.Equal(t, resultID(t, mod), resultID(t, template.Module))

	decoded, err := template.DecodePersistedObject(producer, dagql.NewPersistDecodeContext(f.dag, 0, nil), []byte(`{}`))
	require.NoError(t, err)
	withDeps, ok := decoded.(dagql.HasDecodedDependencyResults)
	require.True(t, ok)
	deps := withDeps.DecodedDependencyResults()
	require.Len(t, deps, 1)
	require.Equal(t, resultID(t, mod), resultID(t, deps[0]))

	require.Nil(t, (&ModuleObject{TypeDef: objDef}).DecodedDependencyResults())
	require.Nil(t, (*ModuleObject)(nil).DecodedDependencyResults())
}

// An inline item of an object that declined reuse when it was published holds a stored
// handle, and a getter of the item returns that handle, a result the cache
// already holds. A second session publishes the same recipe with a handle of
// its own: its getter must return that one, and not the first session's.
func TestModuleObjectInlineItemStoredHandleOfDeclinedBatch(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	installCtx := f.session("install")
	mod := f.module(installCtx, "item", moduleOwnershipModuleOpts{})
	itemDef := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	peerRef := newTypeDefDetachedResult(t, f.dag, "peer-ref", NewObjectTypeDef("item", "", nil))
	peerType := newTypeDefDetachedResult(t, f.dag, "peer-ref-type", (&TypeDef{}).WithObjectTypeDef(peerRef))
	itemDef.Fields = append(itemDef.Fields, newTypeDefDetachedResult(t, f.dag, "peer-field", NewFieldTypeDef("peer", peerType, "", nil)))
	f.install(installCtx, f.dag, mod)
	itemList := newTypeDefDetachedResult(t, f.dag, "list", &ListTypeDef{ElementTypeDef: mod.Self().ObjectDefs[0]})
	itemsType := newTypeDefDetachedResult(t, f.dag, "items", (&TypeDef{}).WithListOf(itemList))
	batchDef := NewObjectTypeDef("Batch", "", nil)
	batchDef.Fields = append(batchDef.Fields, newTypeDefDetachedResult(t, f.dag, "field", NewFieldTypeDef("items", itemsType, "", nil)))
	shape := &ModuleObject{Module: mod, TypeDef: batchDef}
	require.NoError(t, shape.Install(installCtx, f.dag))
	frame := moduleObjectTestSyntheticCall("batch", shape)

	for _, session := range []string{"first", "second"} {
		ctx := f.session(session)
		peer := &ModuleObject{Module: mod, TypeDef: itemDef, Fields: map[string]any{"message": session}}
		peerResult, err := dagql.NewObjectResultForCall(peer, f.dag, moduleObjectTestSyntheticCall(session, peer))
		require.NoError(t, err)
		held, err := f.cache.AttachResult(ctx, session, f.dag, peerResult)
		require.NoError(t, err)
		heldID, err := held.ID()
		require.NoError(t, err)
		encoded, err := heldID.Encode()
		require.NoError(t, err)
		fields := map[string]any{"items": []any{map[string]any{"message": session, "peer": encoded}}}
		batch, err := f.cache.GetOrInitCall(ctx, session, f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
			dagql.DeclineReuse(ctx)
			return dagql.NewObjectResultForCall(&ModuleObject{Module: mod, TypeDef: batchDef, Fields: fields}, f.dag, frame)
		})
		require.NoError(t, err)

		var item, selected dagql.ObjectResult[*ModuleObject]
		require.NoError(t, f.dag.Select(ctx, batch.(dagql.AnyObjectResult), &item, dagql.Selector{Field: "items", Nth: 1}))
		require.Equal(t, session, item.Self().Fields["message"])
		require.NoError(t, f.dag.Select(ctx, item, &selected, dagql.Selector{Field: "peer"}))
		require.Equal(t, resultID(t, held), resultID(t, selected), "the %s session's getter returned a handle of another session", session)
		require.Equal(t, session, selected.Self().Fields["message"])
	}
}

// A module function's runtime is stopped when the session that called the
// function begins closing, whatever the runtime is: a container's process, a
// native evaluation, or a stand-in such as this one. Otherwise the function
// runs on, through the client of a session that is going away, while every
// call waiting for its result waits too.
func TestModuleFunctionCallStopsWhenItsSessionBeginsClosing(t *testing.T) {
	f := newModuleOwnershipTest(t)
	authority := engine.NewClientScopeAuthority()
	ctx := f.scopedSession("caller", authority)
	mod := f.module(ctx, "example", moduleOwnershipModuleOpts{explicitConstructor: true})
	f.install(ctx, f.dag, mod)

	started := make(chan struct{})
	causes := make(chan error, 1)
	f.runtime.during = func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		causes <- context.Cause(ctx)
		return context.Cause(ctx)
	}
	done := make(chan error, 1)
	go func() {
		var constructed dagql.ObjectResult[*ModuleObject]
		done <- f.dag.Select(ctx, f.dag.Root(), &constructed, dagql.Selector{Field: "example"})
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime was not called")
	}
	authority.BeginClosing()
	select {
	case cause := <-causes:
		require.ErrorIs(t, cause, engine.ErrSessionClosing, "the runtime's context was canceled for another reason")
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime kept running after its session began closing")
	}
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not end after its runtime stopped")
	}
}
