// Package dangv2 evaluates Dagger modules written in Dang with the
// github.com/vito/dang/v2 library, which parses every Dang language version
// since 1.0: each module's source is parsed as the version it is written in
// (ModuleSource.DangVersion). See core/sdk/dang/README.md.
package dangv2

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	dangshared "github.com/dagger/dagger/core/sdk/dang/shared"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/vito/dang/v2/pkg/dang"
)

// Impl is the Dang implementation behind the dang SDK.
type Impl struct{}

func (Impl) ModuleTypes(
	ctx context.Context,
	deps *core.SchemaBuilder,
	src dagql.ObjectResult[*core.ModuleSource],
	scopedMod dagql.ObjectResult[*core.Module],
) (dagql.ObjectResult[*core.Module], error) {
	return moduleTypes(ctx, deps, src, scopedMod, "")
}

// moduleTypes is ModuleTypes, with mainOf as initDangModule takes it.
func moduleTypes(
	ctx context.Context,
	deps *core.SchemaBuilder,
	src dagql.ObjectResult[*core.ModuleSource],
	scopedMod dagql.ObjectResult[*core.Module],
	mainOf string,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag for dang module sdk module types: %w", err)
	}

	schemaJSONFile, err := deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get schema introspection json during dang module sdk module types: %w", err)
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, fmt.Errorf("current query: %w", err)
	}

	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return inst, err
	}

	runner := dangSourceRunner(func(ctx context.Context, modSrcDir string) (dang.ValueScope, error) {
		return dang.RunDir(ctx, modSrcDir, false)
	})
	// When self-calls are enabled the module's own types (and root fields like
	// `tuiQa`) only exist in the *runtime* schema, after this ModuleTypes pass
	// has installed them. So the declaration-only runner is required here: full
	// inference would try to resolve self-referencing bodies against the deps
	// schema, which does not yet carry the module's own API. The Dang SDK always
	// enables self-calls (AlwaysEnablesSelfCalls), so gate on SelfCallsEnabled
	// rather than the raw experimental flag.
	declareOnly := src.Self().SelfCallsEnabled()
	if isDang1Module(src.Self()) {
		// The SDK of the Dang v1 line declared only when the module enabled
		// self calls itself, and declaring alone types fewer fields (a `pub`
		// field with no annotation and a computed value has no type until
		// its body is inferred), so a Dang 1.0 module keeps that.
		sdk := src.Self().SDK
		declareOnly = sdk != nil && sdk.ExperimentalFeatureEnabled(core.ModuleSourceExperimentalFeatureSelfCalls)
	}
	if declareOnly {
		runner = runDangDirForModuleTypes
	}
	// Run the source from where it is staged, as its calls do, so its
	// errors name the same files.
	runner = func(run dangSourceRunner) dangSourceRunner {
		return func(ctx context.Context, modSrcDir string) (dang.ValueScope, error) {
			return runStagedDangSource(ctx, src.Self(), modSrcDir, func(ctx context.Context, source stagedDangSource, _ bool) (dang.ValueScope, error) {
				return run(ctx, source.dir)
			})
		}
	}(runner)

	err = typecheckDangModule(ctx, src.Self().ModuleName, func(ctx context.Context) error {
		_, err := evalDangSource(ctx, query, src, schemaJSONFile, nestedClientMetadata, true /* inert attachables */, nil, scopedMod, true /* for typedefs */, runner, func(ctx context.Context, env dang.ValueScope) ([]byte, error) {
			mod, err := initDangModule(ctx, dag, env, mainOf)
			if err != nil {
				return nil, err
			}
			inst = mod
			return nil, nil
		})
		return err
	})
	if err != nil {
		return inst, err
	}
	return inst, nil
}

// typecheckDangModule runs typecheck, the pass that reads the types of the
// module named moduleName from its Dang source, under a span of its own,
// "typecheck <module>". The pass's output, a report of the source's errors
// among it, is that span's (see evalDangSource), and the span is the origin
// of an error with none: a source that doesn't parse or type-check fails
// there, not on the engine's calls around it, such as
// ModuleSource._moduleTypesDefinition, whose title is the introspection
// schema the types are read with. The origin is set as the error is raised,
// so it holds for every load that shares the pass, and a dependency's error
// stays its own.
//
// The span is internal: shown only when it fails, as the engine's other
// steps of a load are.
func typecheckDangModule(ctx context.Context, moduleName string, typecheck func(context.Context) error) (rerr error) {
	ctx, span := core.Tracer(ctx).Start(ctx, "typecheck "+moduleName, telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	return typecheck(ctx)
}

func (Impl) Runtime(
	ctx context.Context,
	deps *core.SchemaBuilder,
	source dagql.ObjectResult[*core.ModuleSource],
) (core.ModuleRuntime, error) {
	return &runtime{
		deps:      deps,
		modSource: source,
	}, nil
}

// runtime is a native Dang runtime that doesn't use containers
type runtime struct {
	deps      *core.SchemaBuilder
	modSource dagql.ObjectResult[*core.ModuleSource]
}

func (r *runtime) AsContainer() (dagql.ObjectResult[*core.Container], bool) {
	// Dang runtime doesn't use containers
	return dagql.ObjectResult[*core.Container]{}, false
}

func (r *runtime) Call(
	ctx context.Context,
	_ *engineutil.ExecutionMetadata,
	fnCall *core.FunctionCall,
	moduleContext dagql.ObjectResult[*core.Module],
) (rerr error) {
	defer func() {
		if rerr != nil {
			rerr = convertError(rerr)
		}
	}()

	outputBytes, err := r.run(ctx, fnCall, moduleContext)
	if err != nil {
		return err
	}
	return fnCall.ReturnValue(ctx, core.JSON(outputBytes))
}

// run evaluates fnCall's function and returns its result, unconverted errors
// and all, for Call and for moduleReflect's call.
func (r *runtime) run(
	ctx context.Context,
	fnCall *core.FunctionCall,
	moduleContext dagql.ObjectResult[*core.Module],
) ([]byte, error) {
	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return nil, err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, fmt.Errorf("current query: %w", err)
	}
	schemaJSONFile, err := r.deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return nil, fmt.Errorf("get schema introspection: %w", err)
	}
	return r.eval(ctx, query, schemaJSONFile, nestedClientMetadata, true /* inert attachables */, fnCall, moduleContext)
}
