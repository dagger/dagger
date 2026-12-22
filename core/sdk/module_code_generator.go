package sdk

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	telemetry "github.com/dagger/otel-go"
)

// A SDK module that implements the `CodeGenerator` interface
type codeGeneratorModule struct {
	mod *module
}

func (sdk *codeGeneratorModule) Codegen(
	ctx context.Context,
	deps *core.SchemaBuilder,
	source dagql.ObjectResult[*core.ModuleSource],
	sourceMapLinks bool,
) (_ *core.GeneratedCode, rerr error) {
	// Encapsulated: the SDK's work is its own, and only a step of it that
	// failed shows (see dagui's spanWalker.passesOnFailure).
	ctx, span := core.Tracer(ctx).Start(ctx, "generate "+source.Self().ModuleName, telemetry.Encapsulate())
	defer telemetry.EndWithCause(span, &rerr)

	sdkInst, err := sdk.mod.instantiate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize sdk module %s codegen: %w", sdk.mod.mod.Self().Name(), err)
	}
	dag := sdkInst.dag

	source, err = scopeSourceForSDKOperation(ctx, source, "codegen", dag)
	if err != nil {
		return nil, fmt.Errorf("failed to scope module source for sdk module %s codegen: %w", sdk.mod.mod.Self().Name(), err)
	}

	schemaJSONFileFor := deps.SchemaIntrospectionJSONFileForModule
	if sourceMapLinks {
		schemaJSONFileFor = deps.SchemaIntrospectionJSONFileForCodegen
	}
	schemaJSONFile, err := schemaJSONFileFor(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema introspection json during %s module sdk codegen: %w", sdk.mod.mod.Self().Name(), err)
	}
	sourceID, err := source.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get scoped module source ID for sdk module %s codegen: %w", sdk.mod.mod.Self().Name(), err)
	}
	schemaJSONFileID, err := schemaJSONFile.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get schema introspection json ID during %s module sdk codegen: %w", sdk.mod.mod.Self().Name(), err)
	}

	var inst dagql.Result[*core.GeneratedCode]
	err = sdkInst.selectSDK(ctx, &inst, dagql.Selector{
		Field: "codegen",
		Args: []dagql.NamedInput{
			{
				Name:  sdk.mod.argName("modSource"),
				Value: dagql.NewID[*core.ModuleSource](sourceID),
			},
			{
				Name:  sdk.mod.argName("introspectionJson"),
				Value: dagql.NewID[*core.File](schemaJSONFileID),
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to call sdk module codegen: %w", err)
	}
	return inst.Self(), nil
}
