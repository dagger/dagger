package dangv2

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/sdk/entrypoint"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/vektah/gqlparser/v2/ast"
)

func init() {
	core.SDKEntrypointMods = append(core.SDKEntrypointMods, &reflectMod{})
}

const (
	moduleReflectType  = "ModuleReflect"
	moduleReflectField = "moduleReflect"
)

// ModuleReflect runs the Dang program of the current module's code directory
// (entrypoint.CodeDir) as the native Dang SDK runs a module's, for an
// entrypoint whose types and call forward to it.
type ModuleReflect struct{}

func (*ModuleReflect) Type() *ast.Type {
	return &ast.Type{NamedType: moduleReflectType, NonNull: true}
}

func (*ModuleReflect) TypeDescription() string {
	return "The Dang program of the current module, run as a native Dang module for the module's entrypoint."
}

// reflectMod installs Query.moduleReflect, which only SDK entrypoint clients
// see (core.SchemaBuilder.ForSDKEntrypoint).
type reflectMod struct{}

var _ core.Mod = (*reflectMod)(nil)

func (*reflectMod) Name() string { return moduleReflectField }

func (*reflectMod) Same(other core.Mod) (bool, error) {
	_, ok := other.(*reflectMod)
	return ok, nil
}

func (*reflectMod) View() (call.View, bool) { return "", false }

// SchemaASTCacheKey says that every install is the same, so the schemas of
// SDK entrypoints are shared as their modules' are.
func (*reflectMod) SchemaASTCacheKey() string { return moduleReflectField }

func (*reflectMod) Install(_ context.Context, dag *dagql.Server, _ ...core.InstallOpts) error {
	// SDK entrypoint schemas install these last (ForSDKEntrypoint), so a
	// type or field of the module or a dependency with the same name, which
	// would make the install panic or be dropped, is refused here.
	if _, taken := dag.ObjectType(moduleReflectType); taken {
		return fmt.Errorf("type %s is reserved for SDK entrypoints", moduleReflectType)
	}
	if _, taken := dag.Root().ObjectType().FieldSpec(moduleReflectField, dag.View); taken {
		return fmt.Errorf("field Query.%s is reserved for SDK entrypoints", moduleReflectField)
	}
	dagql.Fields[*core.Query]{
		dagql.Func(moduleReflectField, func(context.Context, *core.Query, struct{}) (*ModuleReflect, error) {
			return &ModuleReflect{}, nil
		}).
			DoNotCacheRead("Depends on the current module.").
			Doc("The Dang program of the current module, for the module's entrypoint."),
	}.Install(dag)
	dagql.Fields[*ModuleReflect]{
		// Dang types an API list of objects as GraphQL[T!]!, which it can
		// return or iterate only by selecting fields of each object
		// (https://github.com/vito/dang/blob/93ab1e4eea38/pkg/dang/types.go#L361-L366),
		// so an entrypoint can't return it as its own [TypeDef!]!: it maps
		// these indexes to typeDef instead.
		dagql.Func("typeDefIndexes", reflectTypeDefIndexes).
			DoNotCacheRead("Depends on the current module.").
			Doc("The indexes of the module's type definitions, to select each with typeDef."),
		dagql.Func("typeDef", reflectTypeDef).
			DoNotCacheRead("Depends on the current module.").
			Doc("The module's type definition at an index from typeDefIndexes.").
			Args(dagql.Arg("index").Doc("An index from typeDefIndexes.")),
		dagql.Func("description", reflectDescription).
			DoNotCacheRead("Depends on the current module.").
			Doc("The module's description."),
		dagql.Func("call", reflectCall).
			DoNotCache("Runs the current function call.").
			Doc("Runs the module's function for the current function call, as the entrypoint's call receives it, and returns its result.").
			Args(
				dagql.Arg("receiverType").Doc("The name of the object the function belongs to."),
				dagql.Arg("receiverValue").Doc("The receiver's state, as the entrypoint's call receives it."),
				dagql.Arg("fnName").Doc("The function's name; empty for the constructor."),
				dagql.Arg("fnArgs").Doc("The function's arguments, as one JSON object keyed by their names."),
			),
	}.Install(dag)
	return nil
}

func (*reflectMod) ModTypeFor(context.Context, *core.TypeDef, bool) (core.ModType, bool, error) {
	return nil, false, nil
}

func (*reflectMod) TypeDefs(context.Context, *dagql.Server) (dagql.ObjectResultArray[*core.TypeDef], error) {
	return nil, nil
}

func (*reflectMod) GetSource() *core.ModuleSource { return &core.ModuleSource{} }

func (*reflectMod) FieldModule() (*dagql.ResultCallModule, dagql.FieldModuleProvider, error) {
	return nil, nil, nil
}

func (*reflectMod) ModuleResult() dagql.ObjectResult[*core.Module] {
	return dagql.ObjectResult[*core.Module]{}
}

// moduleProgramSource is the module's source with its code directory as its
// source directory, which a manifest with an entrypoint sets none of.
func moduleProgramSource(ctx context.Context, dag *dagql.Server, mod *core.Module) (dagql.ObjectResult[*core.ModuleSource], error) {
	src := mod.Source.Value.Self().Clone()
	local, err := entrypoint.IsLocalSource(ctx, src)
	if err != nil {
		return dagql.ObjectResult[*core.ModuleSource]{}, err
	}
	src.SourceSubpath = filepath.Join(cmp.Or(src.SourceRootSubpath, "."), entrypoint.CodeDir(src.Entrypoint.Source, local))
	return dagql.NewObjectResultForCurrentCall(ctx, dag, src)
}

// reflectedModule is the module that the native path builds from the current
// module's Dang program. The session keeps it, so that typeDefIndexes, the
// typeDef calls that follow it, and description evaluate the program once.
func reflectedModule(ctx context.Context) (dagql.ObjectResult[*core.Module], error) {
	var inst dagql.ObjectResult[*core.Module]
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	mod, err := query.CurrentModule(ctx)
	if err != nil {
		return inst, fmt.Errorf("moduleReflect: %w", err)
	}
	modID, err := mod.ID()
	if err != nil {
		return inst, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, err
	}
	// Arbitrary values are found by key alone, so the key carries the session.
	key := fmt.Sprintf("module-reflect:%s:%d", metadata.SessionID, modID.EngineResultID())
	res, err := cache.GetOrInitArbitrary(ctx, metadata.SessionID, key, func(ctx context.Context) (any, error) {
		dag, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		src, err := moduleProgramSource(ctx, dag, mod.Self())
		if err != nil {
			return nil, err
		}
		return moduleTypes(ctx, mod.Self().Deps, src, mod, cmp.Or(mod.Self().OriginalName, mod.Self().Name()))
	})
	if err != nil {
		return inst, err
	}
	inst, ok := res.Value().(dagql.ObjectResult[*core.Module])
	if !ok {
		return inst, fmt.Errorf("invalid moduleReflect module %T", res.Value())
	}
	return inst, nil
}

func reflectTypeDefs(ctx context.Context) (dagql.ObjectResultArray[*core.TypeDef], error) {
	inst, err := reflectedModule(ctx)
	if err != nil {
		return nil, err
	}
	return slices.Concat(inst.Self().ObjectDefs, inst.Self().InterfaceDefs, inst.Self().EnumDefs), nil
}

func reflectTypeDefIndexes(ctx context.Context, _ *ModuleReflect, _ struct{}) (dagql.Array[dagql.Int], error) {
	defs, err := reflectTypeDefs(ctx)
	if err != nil {
		return nil, err
	}
	indexes := make([]int, len(defs))
	for i := range defs {
		indexes[i] = i
	}
	return dagql.NewIntArray(indexes...), nil
}

func reflectTypeDef(ctx context.Context, _ *ModuleReflect, args struct{ Index int }) (dagql.ObjectResult[*core.TypeDef], error) {
	defs, err := reflectTypeDefs(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.TypeDef]{}, err
	}
	if args.Index < 0 || args.Index >= len(defs) {
		return dagql.ObjectResult[*core.TypeDef]{}, fmt.Errorf("moduleReflect: no type definition at index %d", args.Index)
	}
	return defs[args.Index], nil
}

func reflectDescription(ctx context.Context, _ *ModuleReflect, _ struct{}) (dagql.String, error) {
	inst, err := reflectedModule(ctx)
	if err != nil {
		return "", err
	}
	return dagql.String(inst.Self().Description), nil
}

type reflectCallArgs struct {
	ReceiverType  string
	ReceiverValue dagql.Optional[core.JSON]
	FnName        string
	FnArgs        core.JSON
}

func reflectCall(ctx context.Context, _ *ModuleReflect, args reflectCallArgs) (core.JSON, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	mod, err := query.CurrentModule(ctx)
	if err != nil {
		return nil, fmt.Errorf("moduleReflect: %w", err)
	}
	outer, err := query.CurrentFunctionCall(ctx)
	if err != nil {
		return nil, fmt.Errorf("moduleReflect: %w", err)
	}
	// A member, such as prebuild, runs with a call that names no receiver,
	// which may also count as the module's process (see markMemberProcess).
	if outer.ParentName == "" {
		return nil, fmt.Errorf("moduleReflect: call runs only from the entrypoint's call")
	}
	fnCall := outer.WithoutModuleProcess()
	fnCall.ParentName = args.ReceiverType
	fnCall.Name = args.FnName
	fnCall.Parent = core.JSON("{}")
	if args.ReceiverValue.Valid && len(args.ReceiverValue.Value) > 0 {
		fnCall.Parent = args.ReceiverValue.Value
	}
	var fnArgs map[string]json.RawMessage
	if err := json.Unmarshal(args.FnArgs, &fnArgs); err != nil {
		return nil, fmt.Errorf("moduleReflect: decode fnArgs: %w", err)
	}
	fnCall.InputArgs = nil
	for _, name := range slices.Sorted(maps.Keys(fnArgs)) {
		fnCall.InputArgs = append(fnCall.InputArgs, &core.FunctionCallArgValue{Name: name, Value: core.JSON(fnArgs[name])})
	}

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	src, err := moduleProgramSource(ctx, dag, mod.Self())
	if err != nil {
		return nil, err
	}
	out, err := (&runtime{deps: mod.Self().Deps, modSource: src}).run(ctx, fnCall, mod)
	if err != nil {
		return nil, convertError(err)
	}
	return core.JSON(out), nil
}
