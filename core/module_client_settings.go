package core

import (
	"bytes"
	"context"
	"encoding/json"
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
		_, val, _ := lookupConfigCaseInsensitive(mod.WorkspaceConfig, arg.Self().OriginalName, arg.Self().Name)
		if _, isEnv := envSettingName(arg.Self(), val); isEnv && !arg.Self().TypeDef.Self().Optional && arg.Self().DefaultValue == nil {
			mod.RequiredEnvSettings = append(mod.RequiredEnvSettings, arg.Self().Name)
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

// servedOptional reports whether arg is optional only because the workspace
// gives it a value: a null would reach a module that may need a value.
func (fn *ModuleFunction) servedOptional(arg *FunctionArg) bool {
	_, overlaid := fn.schemaOverlayDefault(arg)
	return overlaid || fn.metadata.Name == "" && fn.mod.Self().isClientSetting(arg)
}

// sdkDefaultInput is a setting that the engine fills at call time, where a
// client's schema holds no default. Its JSON is the default that
// ApplyWorkspaceDefaultsToTypeDefs gives a schema: a scalar's string form is
// quoted unless it is JSON.
func (fn *ModuleFunction) sdkDefaultInput(ctx context.Context, ud *UserDefault) (*FunctionCallArgValue, error) {
	if ud.Arg.TypeDef.Self().Kind == TypeDefKindScalar {
		value := []byte(ud.UserInput)
		if !json.Valid(value) {
			var err error
			if value, err = json.Marshal(ud.UserInput); err != nil {
				return nil, err
			}
		}
		return fn.sdkInput(ctx, ud.Arg.Name, value)
	}
	input, err := ud.CallInput(ctx)
	if err != nil || ud.IsObject() || isObjectListTypeDef(ud.Arg.TypeDef.Self()) {
		return input, err
	}
	return fn.sdkInput(ctx, ud.Arg.Name, input.Value)
}

// sdkInput hands value, the JSON of a default for the argument argName, to
// the SDK as dagql hands over a default that the schema holds: decoded by the
// argument's type, which normalizes a Platform, then converted as a value
// that the caller passed, which names an enum member as its module did.
func (fn *ModuleFunction) sdkInput(ctx context.Context, argName string, value []byte) (*FunctionCallArgValue, error) {
	arg, ok := fn.lookupArg(argName)
	if !ok {
		return nil, fmt.Errorf("find arg %q", argName)
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(value))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	input, err := arg.metadata.TypeDef.Self().ToInput().Decoder().DecodeInput(decoded)
	if err != nil {
		return nil, err
	}
	converted, err := arg.modType.ConvertToSDKInput(ctx, input)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(converted)
	if err != nil {
		return nil, err
	}
	return &FunctionCallArgValue{Name: arg.metadata.OriginalName, Value: encoded}, nil
}
