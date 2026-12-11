package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/client/secretprovider"
)

// ApplySchemaOverlay gives the arguments that the entries target their new
// default values. A scalar default is patched into the argument's typedef, so
// every caller of this instance sees it. An object default has no schema form:
// it is kept in SchemaOverlay and resolved when a call omits the argument.
func (mod *Module) ApplySchemaOverlay(ctx context.Context, dag *dagql.Server, entries []workspace.SchemaOverlayEntry) error {
	var targets []workspace.SchemaOverlayEntry
	for i, entry := range entries {
		target, err := mod.applySchemaOverlayEntry(ctx, dag, entry)
		if err == nil && slices.ContainsFunc(targets, func(other workspace.SchemaOverlayEntry) bool {
			return other.Object == target.Object && other.Function == target.Function && other.Argument == target.Argument
		}) {
			err = errors.New("another entry targets the same argument")
		}
		if err != nil {
			return fmt.Errorf("modules.%s.schema-overlay[%d]: %w", mod.Name(), i, err)
		}
		targets = append(targets, target)
	}
	return nil
}

func (mod *Module) applySchemaOverlayEntry(ctx context.Context, dag *dagql.Server, entry workspace.SchemaOverlayEntry) (target workspace.SchemaOverlayEntry, _ error) {
	if entry.Function == "" {
		return target, errors.New("function is required: a constructor argument takes a module setting instead")
	}
	if entry.Object == "" || entry.Argument == "" {
		return target, errors.New("object and argument are required")
	}
	objDef, ok := mod.objectTypeDefResultByOriginalName(entry.Object)
	if !ok {
		objDef, ok = mod.objectTypeDefResultByName(entry.Object)
	}
	if !ok {
		return target, fmt.Errorf("object %q not found in module %q", entry.Object, mod.Name())
	}
	obj := objDef.Self().AsObject.Value.Self()
	fn, ok := functionResultByOriginalName(mod.Namer(), obj, entry.Function)
	if !ok {
		return target, fmt.Errorf("function %q not found on object %q", entry.Function, entry.Object)
	}
	arg, ok := functionArgResultByName(mod.Namer(), fn.Self(), entry.Argument)
	if !ok {
		return target, fmt.Errorf("argument %q not found", entry.Argument)
	}
	argSelf := arg.Self()
	if argRequired(argSelf) {
		return target, fmt.Errorf("argument %q is required: only an optional argument or one with a default value can be overlaid", entry.Argument)
	}
	target = workspace.SchemaOverlayEntry{Object: obj.OriginalName, Function: fn.Self().OriginalName, Argument: argSelf.OriginalName, DefaultValue: entry.DefaultValue}

	typeDef := argSelf.TypeDef.Self()
	if typeDef.Kind == TypeDefKindObject || isObjectListTypeDef(typeDef) {
		if err := checkObjectOverlayValue(dag, typeDef, entry.DefaultValue); err != nil {
			return target, fmt.Errorf("argument %q: %w", entry.Argument, err)
		}
		mod.SchemaOverlay = append(mod.SchemaOverlay, target)
		return target, nil
	}
	value, err := mod.schemaOverlayDefaultValue(typeDef, entry.DefaultValue)
	if err != nil {
		return target, fmt.Errorf("argument %q: %w", entry.Argument, err)
	}
	updatedFn, changed, err := mod.patchFunctionArg(ctx, dag, fn, entry.Argument, func(arg dagql.ObjectResult[*FunctionArg]) (dagql.ObjectResult[*FunctionArg], error) {
		err := dag.Select(ctx, arg, &arg, dagql.Selector{
			Field: "__withDefaultValue",
			Args:  []dagql.NamedInput{{Name: "defaultValue", Value: value}},
		})
		return arg, err
	})
	if err != nil || !changed {
		return target, err
	}
	return target, mod.replaceFunction(ctx, dag, objDef, updatedFn, false)
}

// checkObjectOverlayValue accepts the string forms that settings and CLI
// flags accept for an object argument, resolved by Address.
func checkObjectOverlayValue(dag *dagql.Server, typeDef *TypeDef, value any) error {
	values := []any{value}
	if typeDef.Kind == TypeDefKindList {
		list, ok := value.([]any)
		if !ok {
			return fmt.Errorf("a list needs an array of strings, not %T", value)
		}
		values = list
		typeDef = typeDef.AsList.Value.Self().ElementTypeDef.Self()
	}
	typeName := typeDef.ToType().Name()
	addressType, ok := dag.ObjectType("Address")
	if ok {
		_, ok = addressType.FieldSpec(LegacyNamer.FieldName(typeName), dag.View)
	}
	if !ok {
		return fmt.Errorf("type %s has no string form", typeName)
	}
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("a %s needs a string, not %T", typeName, v)
		}
		if typeName != "Secret" || dagaddress.IsAddress(s) {
			continue
		}
		// The provider's error is not wrapped: it echoes the value, which may
		// be a plaintext secret.
		if _, _, err := secretprovider.ResolverForID(s); err != nil {
			return errors.New("a Secret must be a reference such as env://NAME, never plain text")
		}
	}
	return nil
}

// schemaOverlayDefaultValue encodes a scalar, enum or list default for
// typeDef. It does not coerce: "8" is no Int.
func (mod *Module) schemaOverlayDefaultValue(typeDef *TypeDef, value any) (JSON, error) {
	if !schemaOverlayValueFits(typeDef, value) {
		return nil, fmt.Errorf("%s does not fit type %s", configValueToString(value), typeDef.ToType())
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if name, ok := value.(string); ok {
		if name, err = mod.enumUserInput(typeDef, name); err != nil {
			return nil, err
		}
		encoded, err = json.Marshal(name)
	} else if typeDef.Kind == TypeDefKindList {
		var list string
		list, err = mod.enumUserInput(typeDef, string(encoded))
		encoded = []byte(list)
	}
	if err != nil {
		return nil, err
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	if _, err := typeDef.ToInput().Decoder().DecodeInput(decoded); err != nil {
		return nil, err
	}
	return JSON(encoded), nil
}

// schemaOverlayValueFits rejects the kinds that have no scalar default, and
// the strings that the input decoders would coerce to a number or a boolean.
func schemaOverlayValueFits(typeDef *TypeDef, value any) bool {
	switch typeDef.Kind {
	case TypeDefKindString, TypeDefKindEnum, TypeDefKindScalar:
		return true
	case TypeDefKindInteger, TypeDefKindFloat, TypeDefKindBoolean:
		_, isString := value.(string)
		return !isString
	case TypeDefKindList:
		list, ok := value.([]any)
		return ok && !slices.ContainsFunc(list, func(elem any) bool {
			return !schemaOverlayValueFits(typeDef.AsList.Value.Self().ElementTypeDef.Self(), elem)
		})
	}
	return false
}

// schemaOverlayDefault returns the object default that the schema overlay
// gives arg, for a call that omits it.
func (fn *ModuleFunction) schemaOverlayDefault(arg *FunctionArg) (*UserDefault, bool) {
	if fn.objDef == nil || fn.metadata.Name == "" {
		return nil, false
	}
	for _, entry := range fn.mod.Self().SchemaOverlay {
		if entry.Object == fn.objDef.OriginalName && entry.Function == fn.metadata.OriginalName && entry.Argument == arg.OriginalName {
			return fn.newUserDefault(arg, configValueToString(entry.DefaultValue)), true
		}
	}
	return nil, false
}
