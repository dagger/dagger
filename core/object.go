package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"weak"

	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// indicates an ast field is a "trivial resolver"
// ref: https://graphql.org/learn/execution/#trivial-resolvers
const trivialFieldDirectiveName = "trivialResolveField"

type ModuleObjectType struct {
	typeDef *ObjectTypeDef
	mod     dagql.ObjectResult[*Module]
}

var _ ModType = &ModuleObjectType{}

func (t *ModuleObjectType) SourceMod() Mod {
	if t.mod.Self() == nil {
		return nil
	}
	return NewUserMod(t.mod)
}

func (t *ModuleObjectType) ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error) {
	if value == nil {
		// TODO remove if this is OK. Why is this not handled by a wrapping Nullable instead?
		slog.Warn("ModuleObjectType.ConvertFromSDKResult: got nil value")
		return nil, nil
	}

	switch value := value.(type) {
	case dagql.AnyResult:
		if value.Type() == nil || value.Type().Name() != t.typeDef.Name {
			return nil, fmt.Errorf("unexpected result value type %T for object %q", value, t.typeDef.Name)
		}
		return value, nil
	case string:
		// A self-call that returns one of the module's own object types
		// serializes the result as the object's GraphQL ID (a string), since
		// the object lives in the module's runtime schema. Decode the ID and
		// load the concrete object, mirroring how InterfaceType handles IDs.
		var id call.ID
		if err := id.Decode(value); err != nil {
			return nil, fmt.Errorf("decode object ID for %q: %w", t.typeDef.Name, err)
		}
		dag, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, fmt.Errorf("current dagql server: %w", err)
		}
		loaded, err := LoadReturnedID(ctx, dag, &id)
		if err != nil {
			return nil, fmt.Errorf("load object ID for %q: %w", t.typeDef.Name, err)
		}
		if loaded.Type() == nil || loaded.Type().Name() != t.typeDef.Name {
			return nil, fmt.Errorf("loaded object type %q does not match expected type %q", loaded.Type().Name(), t.typeDef.Name)
		}
		return loaded, nil
	case map[string]any:
		obj, err := t.inlineObject(ctx, maps.Clone(value))
		if err != nil {
			return nil, err
		}
		res, err := dagql.NewResultForCurrentCall(ctx, obj)
		if err != nil {
			return nil, err
		}
		// Best-effort upgrade to a selectable ObjectResult so the cache
		// preserves the concrete ObjectType across module boundaries; without
		// this it would normalize to Result[Typed] and lose toSelectable info.
		// Falling through if the current server can't see the type is fine —
		// the cache's lazy reconstruction handles cross-module lookup later.
		if dag, err := CurrentDagqlServer(ctx); err == nil {
			if selectable, err := dag.ToSelectable(ctx, res); err == nil {
				return selectable, nil
			}
		}
		return res, nil
	default:
		return nil, fmt.Errorf("unexpected result value type %T for object %q", value, t.typeDef.Name)
	}
}

func (t *ModuleObjectType) ConvertToSDKInput(ctx context.Context, value dagql.Typed) (any, error) {
	if value == nil {
		return nil, nil
	}
	// NOTE: user mod objects are currently only passed as inputs to the module
	// they originate from; modules can't have inputs/outputs from other modules
	// (other than core). These objects are also passed as their direct json
	// serialization rather than as an ID (so that SDKs can decode them without
	// needing to make calls to their own API).
	switch x := value.(type) {
	case dagql.ObjectResult[*ModuleObject]:
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		// Inline stored objects are reconstructed from SDK data. Attach
		// their source before SDK conversion needs its ID and collection base.
		if _, err := x.ID(); err != nil {
			cache, err := dagql.EngineCache(ctx)
			if err != nil {
				return nil, err
			}
			metadata, err := engine.ClientMetadataFromContext(ctx)
			if err != nil {
				return nil, err
			}
			attached, err := cache.AttachResult(ctx, metadata.SessionID, srv, x)
			if err != nil {
				return nil, err
			}
			x = attached.(dagql.ObjectResult[*ModuleObject])
		}
		if scope := dagql.CurrentResultScope(ctx); scope != nil {
			srv, err := CurrentDagqlServer(ctx)
			if err != nil {
				return nil, err
			}
			scoped, err := scope.Apply(ctx, srv, x)
			if err != nil {
				return nil, err
			}
			x = scoped.(dagql.ObjectResult[*ModuleObject])
		}
		return t.objectToSDKInput(ctx, x, x.Self())
	case dagql.AnyResult:
		// Nullable wrapping can erase the ObjectResult wrapper while keeping
		// its shared result and call frame. Restore the selectable view before
		// attaching or scoping it; an inline result does not have an ID yet.
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		selectable, err := srv.ToSelectable(ctx, x)
		if err != nil {
			return nil, fmt.Errorf("module object SDK input: %w", err)
		}
		obj, ok := selectable.(dagql.ObjectResult[*ModuleObject])
		if !ok {
			return nil, fmt.Errorf("unexpected module object result type %T", selectable)
		}
		return t.ConvertToSDKInput(ctx, obj)
	case *ModuleObject:
		return t.objectToSDKInput(ctx, nil, x)
	case dagql.IDable:
		dag, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, fmt.Errorf("current dagql server: %w", err)
		}
		id, err := x.ID()
		if err != nil {
			return nil, fmt.Errorf("load object ID: %w", err)
		}
		if id == nil || id.EngineResultID() == 0 {
			return nil, fmt.Errorf("load object ID: expected attached result ID")
		}
		val, err := dag.Load(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load ID: %w", err)
		}
		switch x := val.(type) {
		case dagql.ObjectResult[*ModuleObject]:
			return t.objectToSDKInput(ctx, x, x.Self())
		default:
			return nil, fmt.Errorf("unexpected value type %T", x)
		}
	default:
		return nil, fmt.Errorf("%T.ConvertToSDKInput cannot handle %T", t, x)
	}
}

// objectToSDKInput converts obj to the fields an SDK takes. parent is the
// attached result holding obj, or nil when obj is not one: the field calls of
// its stored objects then derive from the current call.
func (t *ModuleObjectType) objectToSDKInput(ctx context.Context, parent dagql.AnyResult, obj *ModuleObject) (map[string]any, error) {
	parentCall := dagql.CurrentCall(ctx)
	var source *dagql.ResultCallRef
	if parent != nil {
		var err error
		parentCall, err = parent.ResultCall()
		if err != nil {
			return nil, fmt.Errorf("module object SDK input call frame: %w", err)
		}
	}
	if obj.ArtifactView != nil {
		var err error
		parentCall, source, err = artifactViewSourceCall(ctx, parentCall)
		if err != nil {
			return nil, err
		}
	}
	fields, err := obj.collectionSDKFields(ctx)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return map[string]any{}, nil
	}
	converted := make(map[string]any, len(fields))
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		value := fields[name]
		fieldTypeDef, ok := t.typeDef.FieldByOriginalName(name)
		if !ok {
			fieldCtx := ctx
			if name == collectionBaseField {
				fieldCtx = dagql.WithResultScope(ctx, nil)
			}
			updated, err := unknownModuleObjectValueToSDKInput(fieldCtx, value)
			if err != nil {
				return nil, fmt.Errorf("convert private field %q: %w", name, err)
			}
			converted[name] = updated
			continue
		}
		modType, ok, err := NewUserMod(t.mod).ModTypeFor(ctx, fieldTypeDef.TypeDef.Self(), true)
		if err != nil {
			return nil, fmt.Errorf("failed to get mod type for field %q: %w", name, err)
		}
		if !ok {
			return nil, fmt.Errorf("could not find mod type for field %q", name)
		}
		var fieldCall *dagql.ResultCall
		fieldType := fieldTypeDef.TypeDef.Self().ToType()
		if parent != nil && source == nil {
			fieldCall, err = dagql.ChildFieldCallForResult(parent, fieldTypeDef.Name, fieldType)
			if err != nil {
				return nil, fmt.Errorf("convert field %q: resolve parent call: %w", name, err)
			}
		} else {
			// A view's inline fields belong to its source, not the wrapper.
			fieldCall = dagql.ChildFieldCallForRef(parentCall, source, fieldTypeDef.Name, fieldType)
		}
		var updated any
		if list, ok := value.([]any); ok && parent != nil && holdsModuleObjectList(modType) {
			// The field's list is a result of the owner, as it is for a client
			// that selects the field. Its items are read through that result,
			// so each item at each depth is named by its list and its position.
			// A view reads the list of its source, as its field call names it,
			// and each item is scoped as it is converted.
			if t.typeDef.Collection != nil && t.typeDef.Collection.Enabled {
				// A collection's fields are not in the schema.
				fieldCall.Field = collectionStoredFieldPrefix + fieldCall.Field
			}
			updated, err = listFieldToSDKInput(ctx, fieldCall, modType, list)
		} else {
			fieldCtx := ctx
			if fieldCall != nil {
				fieldCtx = dagql.ContextWithCall(ctx, fieldCall)
			}
			updated, err = moduleObjectValueToSDKInput(fieldCtx, modType, value)
		}
		if err != nil {
			return nil, fmt.Errorf("convert field %q: %w", name, err)
		}
		converted[name] = updated
	}
	return converted, nil
}

// withoutNullable returns the type of the value of an optional type, at any
// depth of optionals.
func withoutNullable(modType ModType) ModType {
	for {
		nullable, ok := modType.(*NullableType)
		if !ok {
			return modType
		}
		modType = nullable.Inner
	}
}

// holdsModuleObjectList reports whether modType is a list, optional or not,
// whose items are, at any depth, objects of a module.
func holdsModuleObjectList(modType ModType) bool {
	list, ok := withoutNullable(modType).(*ListType)
	return ok && holdsModuleObjects(list.Underlying)
}

// holdsModuleObjects reports whether modType is an object of a module, or a
// list or optional of them at any depth.
func holdsModuleObjects(modType ModType) bool {
	switch modType := modType.(type) {
	case *NullableType:
		return holdsModuleObjects(modType.Inner)
	case *ListType:
		return holdsModuleObjects(modType.Underlying)
	case *ModuleObjectType:
		return true
	default:
		return false
	}
}

// listFieldToSDKInput converts a list field of an attached object. fieldCall
// is the call that selects the field on the object's result. The field's list
// is the result of that call, as it is for a client that selects the field, and
// the items are read through that result. raw is the field's stored value,
// which says which items are inline objects and lists, to be read as results,
// and which are handles or plain values, converted as they are stored.
//
// The list is made by the call itself, not by selecting the field, because a
// collection's fields are not selectable and its lists still need rows.
func listFieldToSDKInput(ctx context.Context, fieldCall *dagql.ResultCall, modType ModType, raw []any) (any, error) {
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	// Reading an item as a result makes its row in the server's cache.
	ctx = dagql.ContextWithServer(ctx, srv)
	list, err := cache.GetOrInitCall(ctx, metadata.SessionID, srv, &dagql.CallRequest{ResultCall: fieldCall}, func(ctx context.Context) (dagql.AnyResult, error) {
		list, err := modType.ConvertFromSDKResult(dagql.ContextWithCall(ctx, fieldCall), raw)
		if err != nil || list == nil {
			return list, err
		}
		// The cache holds the list itself when the field is an optional that
		// is present, as it does for a client that selects the field, so the
		// list's attach hook runs for the row. The call still names the
		// optional type.
		if inner, present := list.DerefValue(); present {
			return inner, nil
		}
		return nil, nil
	})
	if err != nil {
		return nil, fmt.Errorf("read list field: %w", err)
	}
	return moduleObjectListResultToSDKInput(ctx, modType, list, raw)
}

// moduleObjectListResultToSDKInput converts a list result whose stored form is
// raw. Each inline item is read with NthValue, so it has the row named by the
// list's row and its position, and a nested list is read the same way.
func moduleObjectListResultToSDKInput(ctx context.Context, modType ModType, list dagql.AnyResult, raw []any) (any, error) {
	// A present optional list is read through its wrapper to the value.
	if inner, ok := list.DerefValue(); ok && inner != nil {
		list = inner
	}
	listType, ok := withoutNullable(modType).(*ListType)
	if !ok {
		return nil, fmt.Errorf("expected a list type, got %T", modType)
	}
	items := make([]any, 0, len(raw))
	for i, stored := range raw {
		var (
			converted any
			err       error
		)
		switch stored.(type) {
		case map[string]any, []any:
			var item dagql.AnyResult
			item, err = list.NthValue(ctx, i+1)
			if err == nil {
				converted, err = moduleObjectItemResultToSDKInput(ctx, listType.Underlying, item, stored)
			}
		default:
			converted, err = moduleObjectValueToSDKInput(ctx, listType.Underlying, stored)
		}
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items = append(items, converted)
	}
	return items, nil
}

// moduleObjectItemResultToSDKInput converts item, the result of an inline
// object or list in a list, whose stored form is raw.
func moduleObjectItemResultToSDKInput(ctx context.Context, modType ModType, item dagql.AnyResult, raw any) (any, error) {
	// A present optional item is read through its wrapper to the value.
	if inner, ok := item.DerefValue(); ok && inner != nil {
		item = inner
	}
	switch modType := withoutNullable(modType).(type) {
	case *ListType:
		stored, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("expected a stored list, got %T", raw)
		}
		return moduleObjectListResultToSDKInput(ctx, modType, item, stored)
	case *ModuleObjectType:
		return modType.ConvertToSDKInput(ctx, item)
	default:
		return nil, fmt.Errorf("unexpected inline item of type %T", modType)
	}
}

func moduleObjectValueToSDKInput(ctx context.Context, modType ModType, value any) (any, error) {
	switch modType.Kind() {
	case TypeDefKindObject, TypeDefKindInterface:
		switch value := value.(type) {
		case nil:
			return nil, nil
		case dagql.AnyResult:
			if scope := dagql.CurrentResultScope(ctx); scope != nil {
				if object, ok := value.(dagql.AnyObjectResult); ok {
					srv, err := CurrentDagqlServer(ctx)
					if err != nil {
						return nil, err
					}
					value, err = scope.Apply(ctx, srv, object)
					if err != nil {
						return nil, err
					}
				}
			}
			id, err := value.ID()
			if err != nil {
				return nil, err
			}
			if id != nil {
				if id.EngineResultID() == 0 {
					return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
				}
				return id.Encode()
			}
			return modType.ConvertToSDKInput(ctx, value.Unwrap())
		case dagql.IDable:
			id, err := value.ID()
			if err != nil {
				return nil, err
			}
			if id == nil {
				return nil, nil
			}
			if id.EngineResultID() == 0 {
				return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
			}
			return id.Encode()
		case *call.ID:
			if value == nil {
				return nil, nil
			}
			if value.EngineResultID() == 0 {
				return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
			}
			return value.Encode()
		case call.ID:
			if value.EngineResultID() == 0 {
				return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
			}
			return value.Encode()
		default:
			typed, err := modType.ConvertFromSDKResult(ctx, value)
			if err != nil {
				return nil, err
			}
			return modType.ConvertToSDKInput(ctx, typed)
		}
	}
	switch modType := modType.(type) {
	case *PrimitiveType:
		return value, nil
	case *ListType:
		return moduleObjectListToSDKInput(ctx, modType, value)
	case *NullableType:
		if value == nil {
			return nil, nil
		}
		return moduleObjectValueToSDKInput(ctx, modType.Inner, value)
	default:
		typed, err := modType.ConvertFromSDKResult(ctx, value)
		if err != nil {
			return nil, err
		}
		if typed == nil {
			return nil, nil
		}
		return modType.ConvertToSDKInput(ctx, typed.Unwrap())
	}
}

func moduleObjectListToSDKInput(ctx context.Context, modType *ListType, value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch value := value.(type) {
	case []any:
		items := make([]any, 0, len(value))
		for i, item := range value {
			itemCtx := ctx
			if current := dagql.CurrentCall(ctx); current != nil {
				itemCall := cloneResultCall(current)
				itemCall.Nth = int64(i + 1)
				if itemCall.Type != nil {
					itemCall.Type = itemCall.Type.Elem
				}
				itemCtx = dagql.ContextWithCall(ctx, itemCall)
			}
			updated, err := moduleObjectValueToSDKInput(itemCtx, modType.Underlying, item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, updated)
		}
		return items, nil
	default:
		return value, nil
	}
}

func unknownModuleObjectValueToSDKInput(ctx context.Context, value any) (any, error) {
	switch value := value.(type) {
	case nil:
		return nil, nil
	case dagql.AnyResult:
		if object, ok := value.(dagql.AnyObjectResult); ok && dagql.CurrentResultScope(ctx) != nil {
			srv, err := CurrentDagqlServer(ctx)
			if err != nil {
				return nil, err
			}
			value, err = dagql.CurrentResultScope(ctx).Apply(ctx, srv, object)
			if err != nil {
				return nil, err
			}
		}
		id, err := value.ID()
		if err != nil {
			return nil, err
		}
		if id != nil {
			if id.EngineResultID() == 0 {
				return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
			}
			return id.Encode()
		}
		return unknownModuleObjectValueToSDKInput(ctx, value.Unwrap())
	case dagql.IDable:
		id, err := value.ID()
		if err != nil {
			return nil, err
		}
		if id == nil {
			return nil, nil
		}
		if id.EngineResultID() == 0 {
			return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
		}
		return id.Encode()
	case *call.ID:
		if value == nil {
			return nil, nil
		}
		if value.EngineResultID() == 0 {
			return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
		}
		return value.Encode()
	case call.ID:
		if value.EngineResultID() == 0 {
			return nil, fmt.Errorf("module object SDK input requires engine-result IDs")
		}
		return value.Encode()
	case []any:
		items := make([]any, 0, len(value))
		for i, item := range value {
			updated, err := unknownModuleObjectValueToSDKInput(ctx, item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, updated)
		}
		return items, nil
	case map[string]any:
		if dagql.CurrentResultScope(ctx) != nil && value[collectionBaseField] != nil {
			return privateCollectionSDKInput(ctx, value)
		}
		fields := make(map[string]any, len(value))
		for _, name := range slices.Sorted(maps.Keys(value)) {
			updated, err := unknownModuleObjectValueToSDKInput(ctx, value[name])
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = updated
		}
		return fields, nil
	default:
		return value, nil
	}
}

// Private fields lack schema type hints. The opaque base identifies transported
// inline collections without guessing from their author-defined field names.
func privateCollectionSDKInput(ctx context.Context, fields map[string]any) (any, error) {
	var base dagql.AnyResult
	switch value := fields[collectionBaseField].(type) {
	case dagql.AnyResult:
		base = value
	case string:
		var id call.ID
		if err := id.Decode(value); err != nil {
			return nil, err
		}
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		base, err = LoadReturnedID(dagql.WithResultScope(ctx, nil), srv, &id)
		if err != nil {
			return nil, fmt.Errorf("private collection base ID: %w", err)
		}
	default:
		return nil, fmt.Errorf("invalid private collection base %T", value)
	}
	obj, ok := dagql.UnwrapAs[*ModuleObject](base)
	if !ok || obj.TypeDef.Collection == nil || !obj.TypeDef.Collection.Enabled {
		return nil, fmt.Errorf("private collection base is not a collection")
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	// StateValue carries references as graph edges, rather than embedding
	// session-local handles in JSON. The base remains the unfiltered receiver.
	state := maps.Clone(fields)
	delete(state, collectionBaseField)
	input, err := stateValueInput(state)
	if err != nil {
		return nil, err
	}
	baseObject, err := srv.ToSelectable(dagql.WithResultScope(ctx, nil), base)
	if err != nil {
		return nil, err
	}
	var value dagql.ObjectResult[*ModuleObject]
	if err := srv.Select(dagql.WithResultScope(ctx, nil), baseObject, &value, dagql.Selector{
		Field: privateCollectionStateFieldName,
		Args:  []dagql.NamedInput{{Name: "state", Value: input}},
	}); err != nil {
		return nil, err
	}
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	return typ.ConvertToSDKInput(ctx, value)
}

// inlineObject is the object that an SDK returned as its fields.
func (t *ModuleObjectType) inlineObject(ctx context.Context, fields map[string]any) (*ModuleObject, error) {
	obj := &ModuleObject{
		Module:  t.mod,
		TypeDef: t.typeDef,
		Fields:  fields,
	}
	if err := obj.restoreCollectionBase(ctx); err != nil {
		return nil, err
	}
	return obj, nil
}

func (t *ModuleObjectType) CollectContent(ctx context.Context, value dagql.AnyResult, content *CollectedContent) error {
	if value == nil {
		return content.CollectJSONable(nil)
	}

	obj, ok := dagql.UnwrapAs[*ModuleObject](value)
	if !ok {
		return fmt.Errorf("expected *ModuleObject, got %T", value)
	}
	// An object is hashed by its own digest, which is kept for the next place
	// that holds it: with each of a chain of objects held twice by the one
	// before, a walk of every place doubles at every step. A collection that
	// describes what it hashes says each place, and one that leaves observed
	// directories out counts each it meets, so both walk every one of them.
	key := collectedObject{mod: t.mod.Self(), typeName: t.typeDef.Name}
	if id, err := value.ID(); err == nil && content.describer == nil && content.leaveOut == nil {
		key.result = id.EngineResultID()
		if content.collectAgain(key) {
			return nil
		}
	}
	collected, err := t.collectObject(ctx, obj, content)
	if err != nil {
		return err
	}
	if key.result != 0 {
		content.objects[key] = collected
	}
	return nil
}

// collectObject hashes obj into content by a digest of its own, and returns what
// it was collected as.
func (t *ModuleObjectType) collectObject(ctx context.Context, obj *ModuleObject, content *CollectedContent) (objectContent, error) {
	modules := 0
	if content.held != nil {
		modules = len(content.held.modules)
	}
	part := content.part()
	if err := t.collectFields(ctx, obj, part); err != nil {
		return objectContent{}, err
	}
	collected := objectContent{digest: part.Digest()}
	if content.held != nil {
		collected.takesPlace = len(content.held.modules) > modules
	}
	content.hasher.WithString(collected.digest.String())
	return collected, nil
}

// collectFields collects what obj is made of.
func (t *ModuleObjectType) collectFields(ctx context.Context, obj *ModuleObject, content *CollectedContent) error {
	if err := content.CollectObjectType(ctx, t.mod, t.typeDef.Name); err != nil {
		return err
	}
	objFields := obj.Fields
	if obj.TypeDef.Collection != nil && obj.TypeDef.Collection.Enabled {
		base := obj
		if obj.CollectionBase != nil {
			base = obj.CollectionBase.Unwrap().(*ModuleObject)
		}
		keys, err := base.collectionKeys(ctx)
		if err != nil {
			return err
		}
		texts := make([]string, 0, len(keys))
		for _, key := range keys {
			texts = append(texts, key.text)
		}
		// The description names the base's keys only where the base is
		// another object: an object's own keys are one of its fields.
		name, describe := "", content.describer != nil && base != obj
		if describe {
			members, err := obj.TypeDef.CollectionMembers()
			if err != nil {
				return err
			}
			name = "collection"
			if members != nil && members.Keys != nil {
				name += " " + members.Keys.OriginalName
			}
		}
		// Compare base contents, not session-local handles. Never recurse through
		// the original collection's reference to itself.
		if err := content.collectKeyed(collectionBaseField, name, describe, func() error { return content.CollectJSONable(texts) }); err != nil {
			return err
		}
	}
	if view := obj.ArtifactView; view != nil {
		// The view is part of what the object is: the same fields under
		// another view select other artifacts.
		if err := content.CollectKeyed(artifactViewContentKey, func() error { return view.collectContent(content) }); err != nil {
			return fmt.Errorf("failed to collect content for the artifact view: %w", err)
		}
	}

	// Iterate fields in sorted order to produce a deterministic hash.
	for _, k := range slices.Sorted(maps.Keys(objFields)) {
		v := objFields[k]
		fieldTypeDef, ok := t.typeDef.FieldByOriginalName(k)
		if !ok {
			// this is a private field; do best-effort collection, because we don't
			// have type hints for these, but the user may still store IDs in them,
			// of the module's own objects among them: those are collected by
			// their fields, as a public field of their type is.
			if err := content.CollectKeyed(k, func() error {
				return content.collectUnknown(ctx, v, t.mod)
			}); err != nil {
				return err
			}
			continue
		}

		modType, ok, err := NewUserMod(t.mod).ModTypeFor(ctx, fieldTypeDef.TypeDef.Self(), true)
		if err != nil {
			return fmt.Errorf("failed to get mod type for field %q: %w", k, err)
		}
		if !ok {
			return fmt.Errorf("could not find mod type for field %q", k)
		}

		if err := content.CollectKeyed(k, func() error {
			return content.collectSDKResult(ctx, modType, v)
		}); err != nil {
			return fmt.Errorf("failed to collect content for field %q: %w", k, err)
		}
	}

	return nil
}

// isModuleObjectType reports whether modType is a module's object type,
// optional or not.
func isModuleObjectType(modType ModType) bool {
	for nullable, ok := modType.(*NullableType); ok; nullable, ok = modType.(*NullableType) {
		modType = nullable.Inner
	}
	_, ok := modType.(*ModuleObjectType)
	return ok
}

// withModuleObjectContent names value, a module object of modType, by what it
// holds alone, so that two calls that make the same object are one to everything
// that uses it (dagql.ResultCall.IdentifiedByContentAlone).
func withModuleObjectContent(ctx context.Context, modType ModType, value dagql.AnyResult) (dagql.AnyResult, error) {
	keyed, err := value.WithContentAloneAny(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		content := NewCollectedContent(digests)
		if err := modType.CollectContent(ctx, value, content); err != nil {
			return "", fmt.Errorf("collect content: %w", err)
		}
		return content.Digest(), nil
	})
	if err != nil {
		return nil, fmt.Errorf("set content digest: %w", err)
	}
	return keyed, nil
}

// keyMemberByContent keys a member of a content-identified value, such as a
// collection's item or a field of a keyed object, on what the member holds, so
// that an edit of what another member holds doesn't change it. Any other value
// is returned as it is. A member whose content can't be collected keeps the
// identity of the calls that made it, which only costs reruns.
func keyMemberByContent(ctx context.Context, modType ModType, value dagql.AnyResult) (dagql.AnyResult, error) {
	if value == nil || !isModuleObjectType(modType) {
		return value, nil
	}
	// A null has no content, and one digest for every null would make them
	// all one value.
	if _, present := value.DerefValue(); !present {
		return value, nil
	}
	keyed, err := withModuleObjectContent(ctx, modType, value)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("could not key a module object by its content", "type", value.Type().Name(), "err", err)
		return value, nil
	}
	return keyed, nil
}

// isContentKeyed reports whether result is named by what it holds alone. A view
// of an object (ArtifactView) holds what the object does, so it is when the
// object is.
func isContentKeyed(ctx context.Context, result dagql.AnyResult) (bool, error) {
	frame, err := result.ResultCall()
	if err != nil {
		return false, err
	}
	for frame != nil && frame.Field == artifactViewField {
		frame, err = frame.ReceiverCall(ctx)
		if err != nil {
			return false, err
		}
	}
	return frame.IdentifiedByContentAlone(), nil
}

func (t *ModuleObjectType) Kind() TypeDefKind {
	return TypeDefKindObject
}

func (t *ModuleObjectType) TypeDef(ctx context.Context) (dagql.ObjectResult[*TypeDef], error) {
	var sourceMap dagql.Optional[dagql.ID[*SourceMap]]
	var err error
	if t.typeDef.SourceMap.Valid {
		sourceMap, err = OptionalResultIDInput(t.typeDef.SourceMap.Value)
		if err != nil {
			return dagql.ObjectResult[*TypeDef]{}, err
		}
	}
	return SelectReferenceTypeDef(ctx, "withObject", "name", t.typeDef.Name,
		dagql.NamedInput{Name: "description", Value: dagql.String(t.typeDef.Description)},
		dagql.NamedInput{Name: "sourceMap", Value: sourceMap},
		dagql.NamedInput{Name: "deprecated", Value: OptString(t.typeDef.Deprecated)},
		dagql.NamedInput{Name: "sourceModuleName", Value: OptSourceModuleName(t.typeDef.SourceModuleName)},
	)
}

type Callable interface {
	Call(context.Context, *CallOpts) (dagql.AnyResult, error)
	ReturnType() (ModType, error)
	ArgType(argName string) (ModType, error)
	DynamicInputsForCall(context.Context, dagql.AnyResult, map[string]dagql.Input, call.View, *dagql.CallRequest) error
}

func (t *ModuleObjectType) GetCallable(ctx context.Context, name string) (Callable, error) {
	mod := NewUserMod(t.mod)

	if field, ok := t.typeDef.FieldByName(name); ok {
		fieldType, ok, err := mod.ModTypeFor(ctx, field.TypeDef.Self(), true)
		if err != nil {
			return nil, fmt.Errorf("get field return type: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("could not find type for field type: %s", field.TypeDef.Self().ToType())
		}
		return &CallableField{
			Module: t.mod.Self(),
			Field:  field,
			Return: fieldType,
		}, nil
	}

	if fun, ok := t.typeDef.FunctionByName(name); ok {
		if t.mod.Self() == nil {
			return nil, fmt.Errorf("module object type %q is missing module result wrapper", t.typeDef.Name)
		}
		return NewModFunction(
			ctx,
			t.mod,
			t.typeDef,
			fun,
		)
	}
	return nil, fmt.Errorf("no field or function %q found on object %q", name, t.typeDef.Name)
}

type ModuleObject struct {
	Module dagql.ObjectResult[*Module]

	TypeDef *ObjectTypeDef
	Fields  map[string]any

	ArtifactView *ArtifactView
	// Set once when the value is attached. Ordinary copies retain this reference.
	CollectionBase dagql.AnyResult
}

var _ dagql.HasDependencyResults = (*ModuleObject)(nil)
var _ dagql.HasResultReference = (*ModuleObject)(nil)

const (
	persistedModuleObjectValueKindNull      = "null"
	persistedModuleObjectValueKindResultRef = "result_id"
	persistedModuleObjectValueKindCallID    = "call_id"
	persistedModuleObjectValueKindScalar    = "scalar_json"
	persistedModuleObjectValueKindArray     = "array"
	persistedModuleObjectValueKindObject    = "object"
)

type persistedModuleObjectValue struct {
	Kind       string                                `json:"kind"`
	ResultID   uint64                                `json:"resultID,omitempty"`
	CallID     string                                `json:"callID,omitempty"`
	ScalarJSON json.RawMessage                       `json:"scalarJSON,omitempty"`
	Items      []persistedModuleObjectValue          `json:"items,omitempty"`
	Fields     map[string]persistedModuleObjectValue `json:"fields,omitempty"`
}

type persistedModuleObjectPayload struct {
	Fields         map[string]persistedModuleObjectValue `json:"fields,omitempty"`
	CollectionBase uint64                                `json:"collectionBase,omitempty"`
	ArtifactView   *persistedArtifactView                `json:"artifactView,omitempty"`
}

func (obj *ModuleObject) AttachDependencyResults(
	ctx context.Context,
	self dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if obj == nil {
		return nil, nil
	}
	owned, err := obj.attachCollectionBase(self, attach)
	if err != nil {
		return nil, err
	}

	if obj.Module.Self() != nil {
		// The object's class resolves its fields against this module, and its
		// provider scopes it for every call. The object must own it: the
		// module was loaded by some session, and the object outlives that
		// session in the cache. This holds for empty objects too, and it is
		// acyclic because a module owns only its source, typedefs, runtime,
		// and dependency modules.
		attached, err := attach(obj.Module)
		if err != nil {
			return nil, fmt.Errorf("attach module object module: %w", err)
		}
		module, ok := attached.(dagql.ObjectResult[*Module])
		if !ok {
			return nil, fmt.Errorf("attach module object module: unexpected result %T", attached)
		}
		obj.Module = module
		owned = append(owned, module)
	}
	if len(obj.Fields) == 0 {
		return owned, nil
	}

	// An object kept in a field of a content-keyed object is keyed by what it
	// holds, as reading the field keys it (objField).
	keyed := false
	if self != nil && obj.Module.Self() != nil && obj.TypeDef != nil {
		keyed, err = isContentKeyed(ctx, self)
		if err != nil {
			return nil, fmt.Errorf("module object attach owned results: %w", err)
		}
	}
	fieldsOwned, err := obj.attachFields(ctx, attach, keyed)
	if err != nil {
		return nil, err
	}
	return append(owned, fieldsOwned...), nil
}

var _ dagql.HasHeldResults = (*ModuleObject)(nil)

// HeldResults reports the results AttachDependencyResults attached and the
// object's owner owns, without attaching anything: its collection base when
// that is another result, its module, and the results its fields hold at any
// depth of lists and inline objects. The fields are already in their attached
// form, as attaching left them. A row that borrows the object from the list
// that holds it depends on all of them.
func (obj *ModuleObject) HeldResults() []dagql.AnyResult {
	if obj == nil {
		return nil
	}
	var held []dagql.AnyResult
	if obj.CollectionBase != nil && obj.CollectionBase.Unwrap() != obj {
		held = append(held, obj.CollectionBase)
	}
	if obj.Module.Self() != nil {
		held = append(held, obj.Module)
	}
	return append(held, inlineModuleObjectResults(obj.Fields)...)
}

// attachFields attaches the results that obj's fields hold, replacing each in
// place with its attached form, and returns the attached results. Inline
// objects among the fields are not published: only the results inside them are
// attached, and the object keeps its fields as a map. When keyed, obj is keyed
// by what it holds, and so are the objects its fields keep (see keyMemberByContent).
func (obj *ModuleObject) attachFields(
	ctx context.Context,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	keyed bool,
) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if obj.Module.Self() == nil || obj.TypeDef == nil {
		for _, name := range slices.Sorted(maps.Keys(obj.Fields)) {
			updated, deps, err := attachModuleObjectValue(ctx, attach, obj.Fields[name])
			if err != nil {
				return nil, fmt.Errorf("attach module object field %q: %w", name, err)
			}
			obj.Fields[name] = updated
			owned = append(owned, deps...)
		}
		return owned, nil
	}

	modInst := NewUserMod(obj.Module)
	for _, name := range slices.Sorted(maps.Keys(obj.Fields)) {
		fieldTypeDef, ok := obj.TypeDef.FieldByOriginalName(name)
		if !ok {
			updated, deps, err := attachModuleObjectValue(ctx, attach, obj.Fields[name])
			if err != nil {
				return nil, fmt.Errorf("attach module object field %q: %w", name, err)
			}
			obj.Fields[name] = updated
			owned = append(owned, deps...)
			continue
		}

		modType, ok, err := modInst.ModTypeFor(ctx, fieldTypeDef.TypeDef.Self(), true)
		if err != nil {
			return nil, fmt.Errorf("attach module object field %q: resolve mod type: %w", name, err)
		}
		if !ok {
			return nil, fmt.Errorf("attach module object field %q: missing mod type", name)
		}

		// An object kept in a field is attached here as what reading the field
		// returns, so it is keyed here as the field keys it (objField). An inline
		// object is not attached as a result: what it holds is, keyed the same way.
		fieldAttach := attach
		if _, inline := obj.Fields[name].(map[string]any); keyed && !inline && isModuleObjectType(modType) {
			fieldAttach = func(value dagql.AnyResult) (dagql.AnyResult, error) {
				value, err := keyMemberByContent(ctx, modType, value)
				if err != nil {
					return nil, err
				}
				return attach(value)
			}
		}

		updated, deps, err := attachTypedModuleObjectValue(ctx, modType, obj.Fields[name], fieldAttach, keyed && isModuleObjectType(modType))
		if err != nil {
			return nil, fmt.Errorf("attach module object field %q: %w", name, err)
		}
		obj.Fields[name] = updated
		owned = append(owned, deps...)
	}
	return owned, nil
}

// attachTypedModuleObjectValue attaches the results val holds, as a value of
// modType. When keyed, val is the value of a field of a content-keyed object
// and keeps its inline object keyed too.
func attachTypedModuleObjectValue(
	ctx context.Context,
	modType ModType,
	val any,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	keyed bool,
) (any, []dagql.AnyResult, error) {
	switch x := modType.(type) {
	case *NullableType:
		if val == nil {
			return nil, nil, nil
		}
		return attachTypedModuleObjectValue(ctx, x.Inner, val, attach, keyed)
	case *ListType:
		if val == nil {
			return nil, nil, nil
		}
		items, ok := val.([]any)
		if !ok {
			return nil, nil, fmt.Errorf("expected []any, got %T", val)
		}
		updatedItems := make([]any, 0, len(items))
		owned := make([]dagql.AnyResult, 0)
		for i, item := range items {
			updated, deps, err := attachTypedModuleObjectValue(ctx, x.Underlying, item, attach, false)
			if err != nil {
				return nil, nil, fmt.Errorf("item %d: %w", i, err)
			}
			updatedItems = append(updatedItems, updated)
			owned = append(owned, deps...)
		}
		return updatedItems, owned, nil
	}

	switch modType.Kind() {
	case TypeDefKindObject, TypeDefKindInterface:
		// An inline object is part of its owner's state, not a result of its
		// own: attach what its fields hold and keep it as a map.
		if inline, ok := val.(map[string]any); ok {
			if objType, ok := modType.(*ModuleObjectType); ok {
				return attachInlineModuleObject(ctx, objType, inline, attach, keyed)
			}
		}
		typed, err := modType.ConvertFromSDKResult(ctx, val)
		if err != nil {
			return nil, nil, err
		}
		if typed == nil {
			return nil, nil, nil
		}
		attached, err := attach(typed)
		if err != nil {
			return nil, nil, err
		}
		// Handles retain the attached result so persistence can relocate them.
		switch val.(type) {
		case dagql.AnyResult, dagql.IDable, string:
			return attached, []dagql.AnyResult{attached}, nil
		default:
			return val, []dagql.AnyResult{attached}, nil
		}
	default:
		return val, nil, nil
	}
}

// attachInlineModuleObject attaches the results held by the fields of an
// inline object, which an SDK returns as a map, and returns the map with them
// replaced by their attached forms. The object is not published: it has no
// result of its own, so nothing about it can depend on the recipe of the
// object that holds it, which may have expired by now. Conversion owns a copy
// of the SDK map, so the original still contains pre-attachment IDs which
// cannot be restored in another engine.
func attachInlineModuleObject(
	ctx context.Context,
	t *ModuleObjectType,
	val map[string]any,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	keyed bool,
) (any, []dagql.AnyResult, error) {
	obj := &ModuleObject{
		Module:  t.mod,
		TypeDef: t.typeDef,
		Fields:  maps.Clone(val),
	}
	if err := obj.restoreCollectionBase(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := obj.attachFields(ctx, attach, keyed); err != nil {
		return nil, nil, err
	}
	fields := maps.Clone(obj.Fields)
	// Decoding moves the collection base out of Fields. Keep its attached
	// reference in the inline representation so decoding it again preserves the
	// original keys and collection identity. A base that is the object itself
	// is set again on decoding.
	if obj.CollectionBase != nil {
		base, err := attach(obj.CollectionBase)
		if err != nil {
			return nil, nil, err
		}
		fields[collectionBaseField] = base
	}
	// The owner's state is these fields, not the object. The owner owns the
	// results the fields refer to.
	return fields, inlineModuleObjectResults(fields), nil
}

// inlineModuleObjectResults returns the attached results an inline object's
// fields hold, at any depth of nested inline objects and lists: each becomes
// a reference in the persisted state of the object that inlines it.
func inlineModuleObjectResults(val any) []dagql.AnyResult {
	switch x := val.(type) {
	case dagql.AnyResult:
		return []dagql.AnyResult{x}
	case []any:
		var results []dagql.AnyResult
		for _, item := range x {
			results = append(results, inlineModuleObjectResults(item)...)
		}
		return results
	case map[string]any:
		var results []dagql.AnyResult
		for _, name := range slices.Sorted(maps.Keys(x)) {
			results = append(results, inlineModuleObjectResults(x[name])...)
		}
		return results
	default:
		return nil
	}
}

func attachModuleObjectValue(
	ctx context.Context,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	val any,
) (any, []dagql.AnyResult, error) {
	switch x := val.(type) {
	case nil:
		return nil, nil, nil
	case dagql.AnyResult:
		attached, err := attach(x)
		if err != nil {
			return nil, nil, err
		}
		return attached, []dagql.AnyResult{attached}, nil
	case string:
		var id call.ID
		if err := id.Decode(x); err == nil {
			return attachModuleObjectHandleValue(ctx, attach, val, &id)
		} else {
			// Not an encoded ID: an ordinary scalar string.
			return val, nil, nil
		}
	case dagql.IDable:
		id, err := x.ID()
		if err != nil {
			return nil, nil, err
		}
		return attachModuleObjectHandleValue(ctx, attach, val, id)
	case *call.ID:
		return attachModuleObjectHandleValue(ctx, attach, val, x)
	case call.ID:
		return attachModuleObjectHandleValue(ctx, attach, val, &x)
	case []any:
		items := make([]any, 0, len(x))
		owned := make([]dagql.AnyResult, 0)
		for i, item := range x {
			updated, deps, err := attachModuleObjectValue(ctx, attach, item)
			if err != nil {
				return nil, nil, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, updated)
			owned = append(owned, deps...)
		}
		return items, owned, nil
	case map[string]any:
		fields := make(map[string]any, len(x))
		owned := make([]dagql.AnyResult, 0)
		for _, name := range slices.Sorted(maps.Keys(x)) {
			updated, deps, err := attachModuleObjectValue(ctx, attach, x[name])
			if err != nil {
				return nil, nil, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = updated
			owned = append(owned, deps...)
		}
		return fields, owned, nil
	default:
		return val, nil, nil
	}
}

// attachModuleObjectHandleValue attaches a module object field value that
// stores a handle-form ID (as an encoded string, a *call.ID, or an IDable)
// by loading its result so attachment can record a real dependency edge and
// later serialization can mint a live handle. Private (undeclared) fields
// are the main source of these values: SDKs serialize stored objects as ID
// strings, and without a dependency edge the referenced result can be
// released while the owning object's cached state is still reusable,
// leaving later sessions to load a dangling handle that fails with
// "missing shared result". Non-ID strings are ordinary scalars, and
// recipe-form IDs are self-contained and loadable, so both are left
// as-is.
func attachModuleObjectHandleValue(
	ctx context.Context,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	orig any,
	id *call.ID,
) (any, []dagql.AnyResult, error) {
	if id == nil || !id.IsHandle() {
		return orig, nil, nil
	}
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		if srv := dagql.AttachmentResolverServer(ctx); srv != nil {
			dag = srv
		} else {
			// The value names a live engine result; silently keeping the raw
			// handle would recreate the dangling-reference bug, so fail loudly.
			return nil, nil, fmt.Errorf("attach stored handle %q: no dagql server: %w", id.Display(), err)
		}
	}
	res, err := dag.LoadType(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("load stored handle %q: %w", id.Display(), err)
	}
	attached, err := attach(res)
	if err != nil {
		return nil, nil, err
	}
	return attached, []dagql.AnyResult{attached}, nil
}

func persistedModuleObjectValueHasCallID(val persistedModuleObjectValue) bool {
	switch val.Kind {
	case persistedModuleObjectValueKindCallID:
		return true
	case persistedModuleObjectValueKindArray:
		for _, item := range val.Items {
			if persistedModuleObjectValueHasCallID(item) {
				return true
			}
		}
	case persistedModuleObjectValueKindObject:
		for _, name := range slices.Sorted(maps.Keys(val.Fields)) {
			if persistedModuleObjectValueHasCallID(val.Fields[name]) {
				return true
			}
		}
	}
	return false
}

func (obj *ModuleObject) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	if obj == nil {
		return encodePersistedObjectPayload(persistedModuleObjectPayload{})
	}
	payload := persistedModuleObjectPayload{
		Fields: make(map[string]persistedModuleObjectValue, len(obj.Fields)),
	}
	payload.ArtifactView = obj.ArtifactView.encode()
	// A base that points to self is restored before the cache publishes it. Encoding
	// it as a child reference would require recursively decoding the same value.
	if obj.CollectionBase != nil && obj.CollectionBase.Unwrap() != obj {
		var err error
		payload.CollectionBase, err = encodePersistedObjectRef(enc, obj.CollectionBase, "collection base")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	fieldNames := slices.Collect(maps.Keys(obj.Fields))
	slices.Sort(fieldNames)
	for _, name := range fieldNames {
		encoded, err := encodePersistedModuleObjectValue(enc, obj.Fields[name])
		if err != nil {
			return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted module object field %q: %w", name, err)
		}
		if _, ok := obj.TypeDef.FieldByOriginalName(name); ok && persistedModuleObjectValueHasCallID(encoded) {
			return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted module object field %q: unexpected raw call ID in semantic field", name)
		}
		payload.Fields[name] = encoded
	}
	return encodePersistedObjectPayload(payload)
}

func (obj *ModuleObject) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, jsonBytes json.RawMessage) (dagql.Typed, error) {
	if obj == nil || obj.Module.Self() == nil || obj.TypeDef == nil {
		return nil, fmt.Errorf("decode persisted module object: missing module/type definition")
	}
	var payload persistedModuleObjectPayload
	if len(jsonBytes) > 0 {
		if err := json.Unmarshal(jsonBytes, &payload); err != nil {
			return nil, fmt.Errorf("decode persisted module object fields: %w", err)
		}
	}
	fields := make(map[string]any, len(payload.Fields))
	for name, encoded := range payload.Fields {
		if _, ok := obj.TypeDef.FieldByOriginalName(name); ok && persistedModuleObjectValueHasCallID(encoded) {
			return nil, fmt.Errorf("decode persisted module object field %q: unexpected raw call ID in semantic field", name)
		}
		decoded, err := decodePersistedModuleObjectValue(ctx, dec, encoded)
		if err != nil {
			return nil, fmt.Errorf("decode persisted module object field %q: %w", name, err)
		}
		fields[name] = decoded
	}
	decoded := &ModuleObject{
		Module:  obj.Module,
		TypeDef: obj.TypeDef,
		Fields:  fields,
	}
	var err error
	decoded.ArtifactView, err = payload.ArtifactView.decode()
	if err != nil {
		return nil, err
	}
	if payload.CollectionBase != 0 {
		var err error
		decoded.CollectionBase, err = loadPersistedResultByResultID(ctx, dec, payload.CollectionBase, "collection base")
		if err != nil {
			return nil, err
		}
	}
	return decoded, nil
}

// DecodedDependencyResults reports the module a decoded object captured from
// its decoding class. The persisted payload carries only the fields; the
// module comes from whichever schema decoded the row, and that schema's
// module is owned only by the decoding session. The decoded row must own it
// so its class stays usable after that session ends.
func (obj *ModuleObject) DecodedDependencyResults() []dagql.AnyResult {
	if obj == nil || obj.Module.Self() == nil {
		return nil
	}
	return []dagql.AnyResult{obj.Module}
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func encodePersistedModuleObjectValue(enc *dagql.PersistEncodeContext, val any) (persistedModuleObjectValue, error) {
	if val == nil {
		return persistedModuleObjectValue{Kind: persistedModuleObjectValueKindNull}, nil
	}

	switch x := val.(type) {
	case dagql.AnyResult:
		resultID, err := encodePersistedObjectRef(enc, x, "module object value")
		if err != nil {
			return persistedModuleObjectValue{}, err
		}
		return persistedModuleObjectValue{
			Kind:     persistedModuleObjectValueKindResultRef,
			ResultID: resultID,
		}, nil
	case dagql.IDable:
		id, err := x.ID()
		if err != nil {
			return persistedModuleObjectValue{}, err
		}
		if id == nil {
			return persistedModuleObjectValue{Kind: persistedModuleObjectValueKindNull}, nil
		}
		encodedID, err := encodePersistedCallID(enc, id)
		if err != nil {
			return persistedModuleObjectValue{}, err
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindCallID,
			CallID: encodedID,
		}, nil
	case *call.ID:
		if x == nil {
			return persistedModuleObjectValue{Kind: persistedModuleObjectValueKindNull}, nil
		}
		encodedID, err := encodePersistedCallID(enc, x)
		if err != nil {
			return persistedModuleObjectValue{}, err
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindCallID,
			CallID: encodedID,
		}, nil
	case call.ID:
		encodedID, err := encodePersistedCallID(enc, &x)
		if err != nil {
			return persistedModuleObjectValue{}, err
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindCallID,
			CallID: encodedID,
		}, nil
	case json.RawMessage:
		return persistedModuleObjectScalarValue(x)
	case []byte:
		return persistedModuleObjectScalarValue(x)
	case map[string]any:
		fields := make(map[string]persistedModuleObjectValue, len(x))
		fieldNames := slices.Collect(maps.Keys(x))
		slices.Sort(fieldNames)
		for _, name := range fieldNames {
			encoded, err := encodePersistedModuleObjectValue(enc, x[name])
			if err != nil {
				return persistedModuleObjectValue{}, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = encoded
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindObject,
			Fields: fields,
		}, nil
	case []any:
		items := make([]persistedModuleObjectValue, 0, len(x))
		for i, item := range x {
			encoded, err := encodePersistedModuleObjectValue(enc, item)
			if err != nil {
				return persistedModuleObjectValue{}, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, encoded)
		}
		return persistedModuleObjectValue{
			Kind:  persistedModuleObjectValueKindArray,
			Items: items,
		}, nil
	}

	rv := reflect.ValueOf(val)
	if !rv.IsValid() {
		return persistedModuleObjectValue{Kind: persistedModuleObjectValueKindNull}, nil
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return persistedModuleObjectValue{Kind: persistedModuleObjectValueKindNull}, nil
		}
		return encodePersistedModuleObjectValue(enc, rv.Elem().Interface())
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return persistedModuleObjectScalarValue(val)
		}
		items := make([]persistedModuleObjectValue, 0, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			encoded, err := encodePersistedModuleObjectValue(enc, rv.Index(i).Interface())
			if err != nil {
				return persistedModuleObjectValue{}, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, encoded)
		}
		return persistedModuleObjectValue{
			Kind:  persistedModuleObjectValueKindArray,
			Items: items,
		}, nil
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return persistedModuleObjectValue{}, fmt.Errorf("unsupported map key type %s", rv.Type().Key())
		}
		fields := make(map[string]persistedModuleObjectValue, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			name := iter.Key().String()
			encoded, err := encodePersistedModuleObjectValue(enc, iter.Value().Interface())
			if err != nil {
				return persistedModuleObjectValue{}, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = encoded
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindObject,
			Fields: fields,
		}, nil
	case reflect.Struct:
		fields := make(map[string]persistedModuleObjectValue)
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			field := rt.Field(i)
			name, ok := persistedModuleObjectFieldName(field)
			if !ok {
				continue
			}
			encoded, err := encodePersistedModuleObjectValue(enc, rv.Field(i).Interface())
			if err != nil {
				return persistedModuleObjectValue{}, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = encoded
		}
		return persistedModuleObjectValue{
			Kind:   persistedModuleObjectValueKindObject,
			Fields: fields,
		}, nil
	default:
		return persistedModuleObjectScalarValue(val)
	}
}

func persistedModuleObjectScalarValue(val any) (persistedModuleObjectValue, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return persistedModuleObjectValue{}, err
	}
	return persistedModuleObjectValue{
		Kind:       persistedModuleObjectValueKindScalar,
		ScalarJSON: raw,
	}, nil
}

func decodePersistedModuleObjectValue(ctx context.Context, dec *dagql.PersistDecodeContext, val persistedModuleObjectValue) (any, error) {
	switch val.Kind {
	case "", persistedModuleObjectValueKindNull:
		return nil, nil
	case persistedModuleObjectValueKindResultRef:
		return loadPersistedResultByResultID(ctx, dec, val.ResultID, "module object value")
	case persistedModuleObjectValueKindCallID:
		return decodePersistedCallID(dec, val.CallID)
	case persistedModuleObjectValueKindScalar:
		if len(val.ScalarJSON) == 0 {
			return nil, nil
		}
		// Untyped numbers stay exact: the SDK conversion path already decodes
		// returned JSON with UseNumber, so a restored field must not round
		// through float64.
		decoded, err := dagql.DecodeLosslessJSON(val.ScalarJSON)
		if err != nil {
			return nil, err
		}
		return decoded, nil
	case persistedModuleObjectValueKindArray:
		items := make([]any, 0, len(val.Items))
		for i, item := range val.Items {
			decoded, err := decodePersistedModuleObjectValue(ctx, dec, item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			items = append(items, decoded)
		}
		return items, nil
	case persistedModuleObjectValueKindObject:
		fields := make(map[string]any, len(val.Fields))
		fieldNames := slices.Collect(maps.Keys(val.Fields))
		slices.Sort(fieldNames)
		for _, name := range fieldNames {
			decoded, err := decodePersistedModuleObjectValue(ctx, dec, val.Fields[name])
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", name, err)
			}
			fields[name] = decoded
		}
		return fields, nil
	default:
		return nil, fmt.Errorf("unsupported kind %q", val.Kind)
	}
}

func persistedModuleObjectFieldName(field reflect.StructField) (string, bool) {
	if field.PkgPath != "" {
		return "", false
	}
	if tag, ok := field.Tag.Lookup("json"); ok {
		name := strings.Split(tag, ",")[0]
		switch name {
		case "-":
			return "", false
		case "":
			return field.Name, true
		default:
			return name, true
		}
	}
	return field.Name, true
}

func (obj *ModuleObject) Type() *ast.Type {
	name := obj.TypeDef.Name
	return &ast.Type{
		NamedType: name,
		NonNull:   true,
	}
}

func (obj *ModuleObject) TypeDescription() string {
	return formatGqlDescription(obj.TypeDef.Description)
}

func (obj *ModuleObject) TypeDefinition(view call.View) *ast.Definition {
	def := &ast.Definition{
		Kind: ast.Object,
		Name: obj.Type().Name(),
	}
	if obj.TypeDef.SourceMap.Valid {
		def.Directives = append(def.Directives, obj.TypeDef.SourceMap.Value.Self().TypeDirective())
	}
	if obj.TypeDef.Collection != nil && obj.TypeDef.Collection.Enabled {
		def.Directives = append(def.Directives, &ast.Directive{Name: "collection"})
	}
	return def
}

func (obj *ModuleObject) Install(ctx context.Context, dag *dagql.Server, opts ...InstallOpts) error {
	if obj.Module.Self() == nil {
		return fmt.Errorf("installing object %q too early", obj.TypeDef.Name)
	}

	var opt InstallOpts
	if len(opts) > 0 {
		opt = opts[0]
	}

	classOpts := dagql.ClassOpts[*ModuleObject]{
		Typed: obj,
	}

	installDirectives := []*ast.Directive{}
	if obj.TypeDef.SourceMap.Valid {
		classOpts.SourceMap = obj.TypeDef.SourceMap.Value.Self().TypeDirective()
		installDirectives = append(installDirectives, obj.TypeDef.SourceMap.Value.Self().TypeDirective())
	}

	class := dagql.NewClass(dag, classOpts)
	if obj.isMainObject() && !opt.SkipConstructor && !opt.Main {
		if err := obj.installConstructor(ctx, dag); err != nil {
			return fmt.Errorf("failed to install constructor: %w", err)
		}
	}
	var fields []dagql.Field[*ModuleObject]
	var err error
	if obj.TypeDef.Collection != nil && obj.TypeDef.Collection.Enabled {
		fields, err = obj.collectionFields(ctx, dag)
	} else {
		fields, err = obj.fields()
		if err != nil {
			return err
		}
		var funs []dagql.Field[*ModuleObject]
		funs, err = obj.functions(ctx, dag)
		fields = append(fields, funs...)
	}
	if err != nil {
		return err
	}

	// Engine-only state transfer is deliberately absent from TypeDef.Functions:
	// it must not become an author method, tool, or workspace main proxy.
	rebind, err := obj.stateRebindField(dag)
	if err != nil {
		return fmt.Errorf("install state rebind: %w", err)
	}
	fields = append(fields, rebind)
	setter, err := obj.stateSetterField(dag)
	if err != nil {
		return fmt.Errorf("install state setter: %w", err)
	}
	fields = append(fields, setter)
	viewField, err := obj.artifactViewField()
	if err != nil {
		return err
	}
	fields = append(fields, viewField)
	if obj.TypeDef.Collection != nil && obj.TypeDef.Collection.Enabled {
		stateField, err := obj.privateCollectionStateField(dag)
		if err != nil {
			return err
		}
		fields = append(fields, stateField)
	}

	if field, ok := obj.socketServerField(); ok {
		for _, existing := range fields {
			if existing.Spec.Name == "asSocket" {
				return fmt.Errorf("%s.asSocket conflicts with the socket server field", obj.TypeDef.Name)
			}
		}
		class.Install(field)
	}
	class.Install(fields...)
	dag.InstallObject(class, installDirectives...)

	if obj.isMainObject() && opt.Main {
		if err := obj.installMainMethods(ctx, dag, fields); err != nil {
			return fmt.Errorf("failed to install workspace main methods: %w", err)
		}
	}

	return nil
}

func (obj *ModuleObject) isMainObject() bool {
	if src := obj.Module.Self().GetSource(); src != nil && src.Entrypoint != nil {
		return obj.TypeDef.Constructor.Valid
	}
	// The main object is the one the module's name designates, by the
	// module's rules (see Module.MainObject): an SDK may spell it otherwise
	// around digits and acronyms (K8STools for module k8s-tools).
	main, ok := obj.Module.Self().MainObject()
	return ok && main.OriginalName == obj.TypeDef.OriginalName
}

func (obj *ModuleObject) installConstructor(ctx context.Context, dag *dagql.Server) error {
	objDef := obj.TypeDef
	mod := obj.Module.Self()
	moduleID, moduleProvider, err := NewUserMod(obj.Module).FieldModule()
	if err != nil {
		return fmt.Errorf("failed to resolve module identity for object %q constructor: %w", objDef.Name, err)
	}

	// if no constructor defined, install a basic one that initializes an empty object
	if !objDef.Constructor.Valid {
		// Prefer the object's description; fall back to the module's
		// description so that dependency constructors on Query always
		// carry the module's doc string when the struct itself has none.
		desc := formatGqlDescription(objDef.Description)
		if desc == "" {
			desc = formatGqlDescription(mod.Description)
		}
		spec := dagql.FieldSpec{
			Name:             mod.ConstructorName(),
			Description:      desc,
			Type:             obj,
			Module:           moduleID,
			ModuleProvider:   moduleProvider,
			DeprecatedReason: objDef.Deprecated,
			IsPersistable:    true,
			// It builds the empty object of the module's type and runs nothing.
			FollowsFromInputs: true,
		}

		if objDef.SourceMap.Valid {
			spec.Directives = append(spec.Directives, objDef.SourceMap.Value.Self().TypeDirective())
		}
		if mod.GetSource().CarriesRevision() {
			// The object is the module's at the commit it is served from, so
			// a function that calls the constructor holds a handle to its
			// commit, which a plan makes again at another one.
			spec.ReadMetadata = dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}
		}

		dag.Root().ObjectType().Extend(
			spec,
			func(ctx context.Context, self dagql.AnyResult, _ map[string]dagql.Input) (dagql.AnyResult, error) {
				return dagql.NewResultForCurrentCall(ctx, &ModuleObject{
					Module:  obj.Module,
					TypeDef: objDef,
					Fields:  map[string]any{},
				})
			},
		)
		return nil
	}

	// use explicit user-defined constructor if provided
	fnTypeDef := objDef.Constructor.Value.Self()
	if fnTypeDef.ReturnType.Self().Kind != TypeDefKindObject {
		return fmt.Errorf("constructor function for object %s must return that object", objDef.OriginalName)
	}
	if fnTypeDef.ReturnType.Self().AsObject.Value.Self().OriginalName != objDef.OriginalName {
		return fmt.Errorf("constructor function for object %s must return that object", objDef.OriginalName)
	}
	if obj.Module.Self() == nil {
		return fmt.Errorf("install constructor for object %q without module result wrapper", objDef.Name)
	}

	fn, err := NewModFunction(ctx, obj.Module, objDef, fnTypeDef)
	if err != nil {
		return fmt.Errorf("failed to create function: %w", err)
	}
	if err := fn.mergeUserDefaultsTypeDefs(ctx); err != nil {
		return fmt.Errorf("failed to merge user defaults: %w", err)
	}
	spec, err := fn.metadata.FieldSpec(ctx, NewUserMod(obj.Module))
	if err != nil {
		return fmt.Errorf("failed to get field spec for constructor: %w", err)
	}
	spec.Name = mod.ConstructorName()
	if spec.Description == "" {
		spec.Description = formatGqlDescription(objDef.Description)
	}
	if spec.Description == "" {
		spec.Description = formatGqlDescription(mod.Description)
	}
	spec.Module = moduleID
	spec.ModuleProvider = moduleProvider
	spec.GetDynamicInput = fn.DynamicInputsForCall
	spec.ImplicitInputs = append(spec.ImplicitInputs, fn.cacheImplicitInputs()...)
	// A function that calls the constructor makes a call of a module function,
	// which a plan makes again from the cache alone, answered by the
	// constructor's own record.
	spec.ReadMetadata.PlanHook = newModuleReadHook(fn)
	if mod.GetSource().CarriesRevision() {
		// Its result is the module's object at the commit it is served from, a
		// handle to that commit that the call does not take as an input, as the
		// default constructor's is.
		spec.ReadMetadata.AmbientHandle = true
		spec.ReadMetadata.PassthroughHandle = true
	}

	dag.Root().ObjectType().Extend(
		spec,
		func(ctx context.Context, self dagql.AnyResult, args map[string]dagql.Input) (dagql.AnyResult, error) {
			var callInput []CallInput
			for k, v := range args {
				callInput = append(callInput, CallInput{
					Name:  k,
					Value: v,
				})
			}
			// Constructors build the source graph. Selection applies the view to the result.
			return fn.Call(dagql.WithResultScope(ctx, nil), &CallOpts{
				Inputs:       callInput,
				ParentTyped:  nil,
				ParentFields: nil,
				Server:       dag,
			})
		},
	)

	return nil
}

func (obj *ModuleObject) installMainMethods(ctx context.Context, dag *dagql.Server, fields []dagql.Field[*ModuleObject]) error {
	moduleID, moduleProvider, err := NewUserMod(obj.Module).FieldModule()
	if err != nil {
		return fmt.Errorf("failed to resolve module identity for workspace main object %q: %w", obj.TypeDef.Name, err)
	}
	constructorName := obj.Module.Self().ConstructorName()

	// Build constructor arg specs from the module's type definition
	// rather than looking them up from the server — the constructor
	// is not installed on the outer server when Main is set.
	var constructorArgs []dagql.InputSpec
	// A proxy runs the constructor before the method, so it is reevaluated
	// when the constructor is.
	var constructorReevaluated bool
	if obj.TypeDef.Constructor.Valid {
		fn, err := NewModFunction(ctx, obj.Module, obj.TypeDef, obj.TypeDef.Constructor.Value.Self())
		if err != nil {
			return fmt.Errorf("failed to create constructor function: %w", err)
		}
		if err := fn.mergeUserDefaultsTypeDefs(ctx); err != nil {
			return fmt.Errorf("failed to merge constructor user defaults: %w", err)
		}
		spec, err := fn.metadata.FieldSpec(ctx, NewUserMod(obj.Module))
		if err != nil {
			return fmt.Errorf("failed to get constructor field spec: %w", err)
		}
		constructorArgs = spec.Args.Inputs(dag.View)
		constructorReevaluated = spec.Reevaluated()
	}

	// Install `with` field on Query that stores constructor args for
	// workspace main proxy resolvers to forward to the constructor.
	// Only installed when the constructor has arguments.
	if len(constructorArgs) > 0 {
		// Use the original constructor's description if available,
		// since `with` IS the user-facing constructor.
		withDesc := obj.TypeDef.Constructor.Value.Self().Description
		if withDesc == "" {
			withDesc = fmt.Sprintf("Configure the %s constructor arguments.", obj.Module.Self().Name())
		}
		withSpec := dagql.FieldSpec{
			Name:           "with",
			Description:    withDesc,
			Type:           &Query{},
			Module:         moduleID,
			ModuleProvider: moduleProvider,
			Args:           dagql.NewInputSpecs(constructorArgs...),
			DoNotCache:     "Pure routing; the inner module constructor has its own caching policy.",
			NoTelemetry:    true,
		}
		dag.Root().ObjectType().Extend(
			withSpec,
			func(ctx context.Context, self dagql.AnyResult, args map[string]dagql.Input) (dagql.AnyResult, error) {
				query, ok := dagql.UnwrapAs[*Query](self)
				if !ok {
					return nil, fmt.Errorf("expected *Query, got %T", self)
				}
				// store only the args the caller actually provided — found in
				// the call frame, built from the query AST — so the
				// constructor still applies its own defaults, including .env
				// user defaults, to the rest.
				var explicit map[string]bool
				if frame := dagql.CurrentCall(ctx); frame != nil {
					explicit = make(map[string]bool, len(frame.Args))
					for _, arg := range frame.Args {
						explicit[arg.Name] = true
					}
				}
				cp := query.Clone()
				cp.ConstructorArgs = make(map[string]dagql.Input, len(args))
				for k, v := range args {
					if explicit != nil && !explicit[k] {
						continue
					}
					cp.ConstructorArgs[k] = v
				}
				return dagql.NewObjectResultForCurrentCall(ctx, dag, cp)
			},
		)
	}

	// Forward the installed public fields, including collection operations.
	for _, field := range fields {
		if strings.HasPrefix(field.Spec.Name, "__") {
			continue
		}
		proxySpec := *field.Spec
		// The proxy drops the method's implicit inputs, which may carry the
		// per-call input that marks it reevaluated; keep the marker.
		proxySpec.Reevaluate = field.Spec.Reevaluated() || constructorReevaluated
		proxySpec.ReevaluateWhen = field.Spec.ReevaluateArgs()
		proxySpec.GetDynamicInput = nil
		proxySpec.ImplicitInputs = nil
		proxySpec.Trivial = false
		proxySpec.Directives = slices.DeleteFunc(slices.Clone(proxySpec.Directives), func(d *ast.Directive) bool {
			return d.Name == trivialFieldDirectiveName
		})
		// Proxy specs only carry the method's own args — constructor args
		// are stored on the Query via the `with` field.
		proxySpec.Module = moduleID
		proxySpec.ModuleProvider = moduleProvider
		proxySpec.DoNotCache = "Workspace main proxy is pure routing; the inner constructor and method calls cache on their own."
		proxySpec.ReadMetadata.PlanHook = nil
		proxySpec.NoTelemetry = true

		methodName := proxySpec.Name
		methodArgs := proxySpec.Args.Inputs(dag.View)
		proxy := func(ctx context.Context, self dagql.AnyResult, args map[string]dagql.Input) (dagql.AnyResult, error) {
			// Prevent dag.Select from marking the inner constructor
			// and method calls as internal — they are the real
			// user-facing calls and should appear in telemetry.
			ctx = dagql.WithNonInternalTelemetry(ctx)
			// Desugar through the canonical server where the real
			// constructor lives (not shadowed by proxy fields).
			canonical := dag.Canonical()
			// Read constructor args from the Query (set by `with`).
			query, _ := dagql.UnwrapAs[*Query](self)
			var ctorNamedArgs []dagql.NamedInput
			if query != nil && query.ConstructorArgs != nil {
				ctorNamedArgs = orderedNamedInputs(constructorArgs, query.ConstructorArgs)
			}
			ctorNamedArgs = WithBoundWorkspaceArgs(ctx, canonical, constructorArgs, ctorNamedArgs)
			var result dagql.AnyResult
			if err := canonical.Select(ctx, canonical.Root(), &result,
				dagql.Selector{
					Field: constructorName,
					Args:  ctorNamedArgs,
				},
				dagql.Selector{
					Field: methodName,
					View:  CallerView(ctx),
					Args:  orderedNamedInputs(methodArgs, args),
				},
			); err != nil {
				return nil, err
			}
			return result, nil
		}
		dag.Root().ObjectType().Extend(proxySpec, proxy)
	}

	return nil
}

func orderedNamedInputs(specs []dagql.InputSpec, args map[string]dagql.Input) []dagql.NamedInput {
	if len(args) == 0 {
		return nil
	}

	inputs := make([]dagql.NamedInput, 0, len(specs))
	for _, spec := range specs {
		arg, ok := args[spec.Name]
		if !ok {
			continue
		}
		inputs = append(inputs, dagql.NamedInput{
			Name:  spec.Name,
			Value: arg,
		})
	}
	return inputs
}

func (obj *ModuleObject) fields() (fields []dagql.Field[*ModuleObject], err error) {
	for _, field := range obj.TypeDef.Fields {
		objField, err := objField(obj.Module, field.Self())
		if err != nil {
			return nil, err
		}
		fields = append(fields, objField)
	}
	return fields, nil
}

func (obj *ModuleObject) functions(ctx context.Context, dag *dagql.Server) ([]dagql.Field[*ModuleObject], error) {
	var fields []dagql.Field[*ModuleObject]
	installed := newInstalledServer(dag)
	for _, fn := range obj.TypeDef.Functions {
		fun := fn.Self()
		authored := fun
		if fun.AuthoredReturnType.Self() != nil {
			authored = fun.Clone()
			authored.ReturnType = fun.AuthoredReturnType
		}
		field, err := objFun(ctx, obj.Module, obj.TypeDef, authored, dag)
		if err != nil {
			return nil, err
		}
		if fun.AuthoredReturnType.Self() == nil {
			fields = append(fields, field)
			continue
		}
		legacySpec := *field.Spec
		legacySpec.ViewFilter = BeforeVersion(fun.ProjectionVersion())
		legacy := field
		legacy.Spec = &legacySpec
		fields = append(fields, legacy)

		if fun.IsGenerator {
			spec := *field.Spec
			spec.Type = &Generator{}
			spec.ViewFilter = AfterVersion(fun.ProjectionVersion())
			spec.IsPersistable = false
			// The generator is the receiver, the function and the arguments.
			spec.FollowsFromInputs = true
			spec.ReadMetadata.PlanHook = nil
			fields = append(fields, dagql.Field[*ModuleObject]{
				Spec: &spec,
				Func: func(ctx context.Context, receiver dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
					// The generator holds no workspace: equal calls share it, so
					// it would hold the first planner's. A caller's label of it
					// holds that caller's (see Generator.__withWorkspace).
					return dagql.NewObjectResultForCurrentCall(ctx, installed.orCurrent(ctx), &Generator{
						Receiver: receiver, Function: fun.Name, Inputs: callInputs(args),
					})
				},
			})
			continue
		}

		// The check's body runs through this hidden field, keyed and cached
		// like the function's own field, so a check whose inputs haven't
		// changed is reused across sessions and engines as its @cache policy
		// allows. It also runs the container an older module's check may
		// return, so a result is kept only when the whole check passed.
		runSpec := *field.Spec
		runSpec.Name = checkRunFieldName(fun.Name)
		// Its span is the check function's call, which the check's own span
		// reports: frontends show the function's work in its place. Without
		// this, a failed check shows a Type.__check_<function> row, since
		// failed spans show even when they're internal.
		runSpec.PassthroughTelemetry = true
		// For the same reason, the function's error origin, its output and
		// its SDK's spans belong on the check's span, not on this one, which
		// no frontend renders.
		runSpec.CallerAttributedTelemetry = true
		// An argument marked @batch is only for sharing work with the other
		// checks of its collection's items, so it isn't part of the run's
		// identity: the check runs with it when it runs.
		var batch []string
		for _, arg := range fun.Args {
			if arg.Self().Batch {
				batch = append(batch, arg.Self().Name)
			}
		}
		runSpec.Args = runSpec.Args.WithVolatile(batch...)
		authoredFunc := field.Func
		// A check that returns nothing says all it says by passing, so a pass
		// can stand for a later run whose observed directories hold what this
		// one read of them.
		passes := fun.AuthoredReturnType.Self().Kind == TypeDefKindVoid
		mod := obj.Module
		fields = append(fields, dagql.Field[*ModuleObject]{
			Spec: &runSpec,
			Func: func(ctx context.Context, receiver dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
				var observed *checkObservation
				if passes {
					var err error
					observed, err = observeCheck(ctx, mod)
					if err != nil {
						slog.WarnContext(ctx, "check's observed inputs are compared in full", "error", err)
					}
				}
				if observed.reuse(ctx) {
					returnType, ok, err := NewUserMod(mod).ModTypeFor(ctx, authored.ReturnType.Self(), true)
					if err != nil {
						return nil, err
					}
					if !ok {
						return nil, fmt.Errorf("check %q: return type not found", fun.Name)
					}
					return returnType.ConvertFromSDKResult(ctx, nil)
				}
				runCtx, err := observed.collect(ctx)
				if err != nil {
					return nil, err
				}
				defer observed.release()
				result, err := authoredFunc(runCtx, receiver, args, view)
				if err != nil {
					return nil, err
				}
				observed.record(ctx)
				obj, ok := result.(dagql.AnyObjectResult)
				if !ok {
					return result, nil
				}
				srv := installed.orCurrent(ctx)
				if sync, ok := obj.ObjectType().FieldSpec("sync", srv.View); ok && !sync.Args.HasRequired(srv.View) {
					if err := srv.Select(ctx, obj, &result, dagql.Selector{Field: "sync"}); err != nil {
						return nil, err
					}
				}
				return result, nil
			},
		})

		projectionSpec := *field.Spec
		projectionSpec.Type = fun.ReturnType.Self().ToTyped()
		projectionSpec.ViewFilter = AfterVersion("v1.0.0-0")
		// The projection keeps the function's cache inputs: a check that
		// must run fresh gets a new Check object, and every read of one
		// object shares its run.
		projectionSpec.TTL = 0
		// The check is the receiver, the function and the arguments. Running
		// it is a call of its own.
		projectionSpec.FollowsFromInputs = true
		projectionSpec.ReadMetadata.PlanHook = nil
		fields = append(fields, dagql.Field[*ModuleObject]{
			Spec: &projectionSpec,
			Func: func(ctx context.Context, receiver dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
				// A check is planned again in a later session unless its
				// workspace is identified by its content and its function is
				// cached across sessions. The check holds no workspace: equal
				// calls share it, so it would hold the first planner's. A
				// caller's label of it holds that caller's (see
				// Check.__withAddress).
				workspace, _ := WorkspaceFromContext(ctx)
				if workspace.Self() == nil || !workspace.Self().HasContentIdentity() || dagql.CurrentCall(ctx).SessionBound() {
					dagql.DeclinePersistence(ctx)
				}
				inputs := callInputs(args)
				// Check is a core type, so any server with the core schema can
				// wrap it.
				return dagql.NewObjectResultForCurrentCall(ctx, installed.orCurrent(ctx), &Check{
					Assertion: dagql.NonNull(dagql.String(fun.Description)),
					Receiver:  receiver, Function: fun.Name, Inputs: inputs, CacheTTL: field.Spec.TTL,
				})
			},
		})
	}
	return fields, nil
}

func callInputs(args map[string]dagql.Input) []CallInput {
	inputs := make([]CallInput, 0, len(args))
	for name, value := range args {
		inputs = append(inputs, CallInput{Name: name, Value: value})
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Name < inputs[j].Name })
	return inputs
}

func objField(mod dagql.ObjectResult[*Module], field *FieldTypeDef) (dagql.Field[*ModuleObject], error) {
	moduleID, moduleProvider, err := NewUserMod(mod).FieldModule()
	if err != nil {
		return dagql.Field[*ModuleObject]{}, fmt.Errorf("failed to resolve module identity for field %q: %w", field.Name, err)
	}
	spec := &dagql.FieldSpec{
		Name:             field.Name,
		Description:      field.Description,
		Type:             field.TypeDef.Self().ToTyped(),
		Module:           moduleID,
		ModuleProvider:   moduleProvider,
		DeprecatedReason: field.Deprecated,
		Trivial:          true,
		// It reads the field out of the receiver's value.
		FollowsFromInputs: true,
	}
	spec.Directives = append(spec.Directives, &ast.Directive{
		Name: trivialFieldDirectiveName,
	})
	if field.SourceMap.Valid {
		spec.Directives = append(spec.Directives, field.SourceMap.Value.Self().TypeDirective())
	}
	return dagql.Field[*ModuleObject]{
		Spec: spec,
		Func: func(ctx context.Context, obj dagql.ObjectResult[*ModuleObject], _ map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
			modType, ok, err := NewUserMod(mod).ModTypeFor(ctx, field.TypeDef.Self(), true)
			if err != nil {
				return nil, fmt.Errorf("failed to get mod type for field %q: %w", field.Name, err)
			}
			if !ok {
				return nil, fmt.Errorf("could not find mod type for field %q", field.Name)
			}
			fieldVal, found := obj.Self().Fields[field.OriginalName]
			if !found {
				// the field *might* not have been set yet on the object (even
				// though the typedef has it) - so just pick a suitable zero value
				fieldVal = nil
			}
			value, err := modType.ConvertFromSDKResult(ctx, fieldVal)
			if err != nil || !isModuleObjectType(modType) {
				return value, err
			}
			keyed, err := isContentKeyed(ctx, obj)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.Name, err)
			}
			if !keyed {
				return value, nil
			}
			return keyMemberByContent(ctx, modType, value)
		},
	}, nil
}

// installedServer is the server a module object type's resolvers were
// installed into. It is held weakly: the type's class rides along with cached
// object results (another module object's field value, a check's receiver, an
// interface value, ...), and a strong reference would keep the whole server
// alive long after the client that built it is gone.
type installedServer struct {
	srv weak.Pointer[dagql.Server]
}

func newInstalledServer(srv *dagql.Server) installedServer {
	return installedServer{srv: weak.Make(srv)}
}

// orCurrent returns the installed server while it is alive, or else the server
// running the current call. Use it where any server with the core schema will
// do.
func (s installedServer) orCurrent(ctx context.Context) *dagql.Server {
	if srv := s.srv.Value(); srv != nil {
		return srv
	}
	return dagql.CurrentDagqlServer(ctx)
}

// forObject returns the installed server while it is alive, or else a server
// with the module that produced obj installed, built from obj's call graph
// through the client's schema memo.
func (s installedServer) forObject(ctx context.Context, obj dagql.AnyResult) (*dagql.Server, error) {
	if srv := s.srv.Value(); srv != nil {
		return srv, nil
	}
	resultCall, err := obj.ResultCall()
	if err != nil {
		return nil, fmt.Errorf("module server for %s: %w", obj.Type().Name(), err)
	}
	srv, err := serverForResultCall(ctx, resultCall)
	if err != nil {
		return nil, fmt.Errorf("module server for %s: %w", obj.Type().Name(), err)
	}
	return srv, nil
}

// objFun creates a dagql.Field for a function defined on a module object type.
// This is used during the GraphQL schema installation process to convert
// user-defined functions in module object types into callable GraphQL fields.
//
// Flow:
// 1. Called from ModuleObject.functions() during ModuleObject.Install()
// 2. Creates a ModFunction wrapper around the user's function definition
// 3. Generates a GraphQL field spec from the function signature
// 4. Returns a dagql.Field that can handle GraphQL calls by:
//   - Converting GraphQL arguments to CallInput format
//   - Calling the underlying ModFunction with the parent object context
//   - Returning the function result as a dagql.AnyResult
//
// The resulting field enables users to call their custom functions as GraphQL
// fields on their object types, with proper argument handling and caching.
func objFun(ctx context.Context, mod dagql.ObjectResult[*Module], objDef *ObjectTypeDef, fun *Function, dag *dagql.Server) (dagql.Field[*ModuleObject], error) {
	var f dagql.Field[*ModuleObject]
	if mod.Self() == nil {
		return f, fmt.Errorf("install function %q without module result wrapper", fun.Name)
	}
	modFun, err := NewModFunction(
		ctx,
		mod,
		objDef,
		fun,
	)
	if err != nil {
		return f, fmt.Errorf("failed to create function %q: %w", fun.Name, err)
	}
	// Apply local user defaults to the function's arguments, so that they show
	// up in installed typedefs (for introspection)
	if err := modFun.mergeUserDefaultsTypeDefs(ctx); err != nil {
		return f, fmt.Errorf("failed to merge user defaults for %q: %w", fun.Name, err)
	}
	spec, err := modFun.metadata.FieldSpec(ctx, NewUserMod(mod))
	if err != nil {
		return f, fmt.Errorf("failed to get field spec: %w", err)
	}
	moduleID, moduleProvider, err := NewUserMod(mod).FieldModule()
	if err != nil {
		return f, fmt.Errorf("failed to resolve module identity for function %q: %w", fun.Name, err)
	}
	spec.Module = moduleID
	spec.ModuleProvider = moduleProvider
	spec.GetDynamicInput = modFun.DynamicInputsForCall
	spec.ImplicitInputs = append(spec.ImplicitInputs, modFun.cacheImplicitInputs()...)
	// A call of the function records what it reads of the commit it runs at.
	// The fields that plan or route a call of it, which copy this spec, do not
	// run the function and must not.
	spec.ReadMetadata.PlanHook = newModuleReadHook(modFun)
	passObjectThrough(&spec, modFun)
	installed := newInstalledServer(dag)

	return dagql.Field[*ModuleObject]{
		Spec: &spec,
		Func: func(ctx context.Context, obj dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
			opts := &CallOpts{
				ParentTyped:    obj,
				ParentFields:   obj.Self().Fields,
				SkipSelfSchema: false,
				// Only applies ignore patterns to Directory args, which any
				// server with the core schema can do.
				Server: installed.orCurrent(ctx),
			}
			opts.Inputs = callInputs(args)

			return modFun.Call(ctx, opts)
		},
	}, nil
}

type CallableField struct {
	Module *Module
	Field  *FieldTypeDef
	Return ModType
}

var _ Callable = &CallableField{}

func (f *CallableField) Call(ctx context.Context, opts *CallOpts) (dagql.AnyResult, error) {
	val, ok := opts.ParentFields[f.Field.OriginalName]
	if !ok {
		return nil, fmt.Errorf("field %q not found on object %q", f.Field.Name, opts.ParentFields)
	}
	typed, err := f.Return.ConvertFromSDKResult(ctx, val)
	if err != nil {
		return nil, fmt.Errorf("failed to convert field %q: %w", f.Field.Name, err)
	}
	return typed, nil
}

func (f *CallableField) ReturnType() (ModType, error) {
	return f.Return, nil
}

func (f *CallableField) ArgType(argName string) (ModType, error) {
	return nil, fmt.Errorf("field cannot have argument %q", argName)
}

func (f *CallableField) DynamicInputsForCall(
	ctx context.Context,
	parent dagql.AnyResult,
	args map[string]dagql.Input,
	view call.View,
	req *dagql.CallRequest,
) error {
	return nil
}
