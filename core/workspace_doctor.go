package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql"
)

// ValidateWorkspaceModuleSettings checks explicitly configured constructor
// and function settings without calling the module's functions. Object
// settings use the same address resolver as calls, including sibling
// workspace module wiring.
func ValidateWorkspaceModuleSettings(ctx context.Context, mod dagql.ObjectResult[*Module]) []error {
	obj, ok := mod.Self().MainObject()
	if !ok {
		obj = &ObjectTypeDef{}
	}
	var constructor *Function
	if obj.Constructor.Valid {
		constructor = obj.Constructor.Value.Self()
	}
	errs := validateFunctionSettings(ctx, mod, obj, constructor, "", mod.Self().WorkspaceConfig)
	objects := mod.Self().WorkspaceFunctionConfig
	for _, objName := range slices.Sorted(maps.Keys(objects)) {
		fnObj, prefix := obj, ""
		if objName != "" {
			fnObj, prefix = &ObjectTypeDef{}, objName+"."
			for _, def := range mod.Self().ObjectDefs {
				if candidate := def.Self().AsObject; candidate.Valid && (strings.EqualFold(objName, candidate.Value.Self().Name) || strings.EqualFold(objName, candidate.Value.Self().OriginalName)) {
					fnObj = candidate.Value.Self()
				}
			}
			if fnObj.OriginalName != "" && fnObj.OriginalName == obj.OriginalName {
				errs = append(errs, fmt.Errorf("objects.%s: set the main object's functions under functions.<function>.settings", objName))
				continue
			}
		}
		for _, fnName := range slices.Sorted(maps.Keys(objects[objName].Functions)) {
			var fn *Function
			for _, candidate := range fnObj.Functions {
				if strings.EqualFold(fnName, candidate.Self().Name) || strings.EqualFold(fnName, candidate.Self().OriginalName) {
					fn = candidate.Self()
				}
			}
			errs = append(errs, validateFunctionSettings(ctx, mod, fnObj, fn, prefix+fnName+".", objects[objName].Functions[fnName].Settings)...)
		}
	}
	return errs
}

// A nil metadata has no arguments, so each of its settings is unknown.
func validateFunctionSettings(ctx context.Context, mod dagql.ObjectResult[*Module], obj *ObjectTypeDef, metadata *Function, prefix string, settings map[string]any) []error {
	// Only the metadata and module identity are needed by the default resolver.
	fn := &ModuleFunction{mod: mod, objDef: obj, metadata: metadata}
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		var arg *FunctionArg
		if metadata != nil {
			for _, candidate := range metadata.Args {
				a := candidate.Self()
				if strings.EqualFold(key, a.Name) || strings.EqualFold(key, a.OriginalName) {
					arg = a
					break
				}
			}
		}
		if arg == nil {
			errs = append(errs, fmt.Errorf("unknown setting %q", prefix+key))
			continue
		}
		if err := validateWorkspaceSetting(ctx, fn, arg, settings[key]); err != nil {
			errs = append(errs, fmt.Errorf("setting %q: %w", prefix+key, err))
		}
	}
	return errs
}

func validateWorkspaceSetting(ctx context.Context, fn *ModuleFunction, arg *FunctionArg, setting any) error {
	var value *FunctionCallArgValue
	var err error
	// Enum/scalar defaults have already been encoded by
	// ApplyWorkspaceDefaultsToTypeDefs, including bare string values.
	if (arg.TypeDef.Self().Kind == TypeDefKindEnum || arg.TypeDef.Self().Kind == TypeDefKindScalar) && arg.DefaultValue != nil {
		value = &FunctionCallArgValue{Value: arg.DefaultValue}
	} else {
		value, err = fn.newUserDefault(arg, configValueToString(setting)).CallInput(ctx)
		if err != nil {
			return err
		}
	}
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(value.Value))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	input, err := arg.TypeDef.Self().ToInput().Decoder().DecodeInput(decoded)
	if err != nil {
		return err
	}
	modType, found, err := NewUserMod(fn.mod).ModTypeFor(ctx, arg.TypeDef.Self(), true)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("setting type not found")
	}
	_, err = modType.ConvertToSDKInput(ctx, input)
	return err
}
