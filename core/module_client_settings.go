package core

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql"
)

// ApplyClientSettingNames serves each constructor argument of the main object
// that a client setting backs as optional, with no default: a client may omit
// it, and its generated code depends on which arguments have a setting, never
// on their values.
func (mod *Module) ApplyClientSettingNames(ctx context.Context, dag *dagql.Server) error {
	if len(mod.ClientSettingNames) == 0 {
		return nil
	}
	objDef, ok := mod.mainObjectTypeDefResult()
	if !ok || !objDef.Self().AsObject.Value.Self().Constructor.Valid {
		return nil
	}
	constructor := objDef.Self().AsObject.Value.Self().Constructor.Value
	updated := constructor
	for _, arg := range constructor.Self().Args {
		if !mod.isClientSetting(arg.Self()) {
			continue
		}
		var err error
		updated, _, err = mod.patchFunctionArg(ctx, dag, updated, arg.Self().Name, func(arg dagql.ObjectResult[*FunctionArg]) (dagql.ObjectResult[*FunctionArg], error) {
			return optionalWithoutDefault(ctx, dag, arg)
		})
		if err != nil {
			return fmt.Errorf("client setting %q: %w", arg.Self().Name, err)
		}
	}
	if sameAttachedResult(updated, constructor) {
		return nil
	}
	return mod.replaceFunction(ctx, dag, objDef, updated, true)
}

func (mod *Module) isClientSetting(arg *FunctionArg) bool {
	return slices.ContainsFunc(mod.ClientSettingNames, func(name string) bool {
		return strings.EqualFold(name, arg.OriginalName) || strings.EqualFold(name, arg.Name)
	})
}

func optionalWithoutDefault(ctx context.Context, dag *dagql.Server, arg dagql.ObjectResult[*FunctionArg]) (dagql.ObjectResult[*FunctionArg], error) {
	updated := arg
	if !arg.Self().TypeDef.Self().Optional {
		var optional dagql.ObjectResult[*TypeDef]
		if err := dag.Select(ctx, arg.Self().TypeDef, &optional, dagql.Selector{
			Field: "withOptional",
			Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
		}); err != nil {
			return arg, err
		}
		optionalID, err := ResultIDInput(optional)
		if err != nil {
			return arg, err
		}
		if err := dag.Select(ctx, updated, &updated, dagql.Selector{
			Field: "__withTypeDef",
			Args:  []dagql.NamedInput{{Name: "typeDef", Value: optionalID}},
		}); err != nil {
			return arg, err
		}
	}
	if arg.Self().DefaultValue == nil {
		return updated, nil
	}
	// A default in a client's schema would defeat the setting: PHP clients
	// always send it, and Python ones drop a passed value equal to it.
	if err := dag.Select(ctx, updated, &updated, dagql.Selector{Field: "__withoutDefaultValue"}); err != nil {
		return arg, err
	}
	return updated, nil
}
