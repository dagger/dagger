package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// moduleObjectIDSDK is implemented by SDKs that run a module's functions in the
// engine and read the module's own objects there: a call's receiver and
// arguments carry those objects' IDs, not their fields. The SDK reads an
// object's fields with ModuleObjectSDKFields.
type moduleObjectIDSDK interface {
	ReceivesModuleObjectIDs() bool
}

func (mod *Module) receivesObjectIDs() bool {
	if !mod.Source.Valid {
		return false
	}
	sdk, ok := mod.Source.Value.Self().SDKImpl.(moduleObjectIDSDK)
	return ok && sdk.ReceivesModuleObjectIDs()
}

// sdkInputWithObjectIDs converts value as modType's ConvertToSDKInput does,
// except that an object of mod's own, alone, in a list or optional, becomes its
// ID.
func sdkInputWithObjectIDs(ctx context.Context, mod dagql.ObjectResult[*Module], modType ModType, value dagql.Typed) (any, error) {
	item := func(inner ModType) func(context.Context, dagql.Typed) (any, error) {
		return func(ctx context.Context, value dagql.Typed) (any, error) {
			return sdkInputWithObjectIDs(ctx, mod, inner, value)
		}
	}
	switch t := modType.(type) {
	case *NullableType:
		return t.convertToSDKInput(ctx, value, item(t.Inner))
	case *ListType:
		return t.convertToSDKInput(ctx, value, item(t.Underlying))
	case *ModuleObjectType:
		id, named, err := ownModuleObjectID(ctx, mod, t.typeDef, value)
		if err != nil {
			return nil, err
		}
		if named {
			return id, nil
		}
	}
	return modType.ConvertToSDKInput(ctx, value)
}

// ownModuleObjectID returns the encoded ID of value, an object about to be
// passed to a function of mod as an object of type def, scoped to the current
// selection as ConvertToSDKInput scopes the fields it passes. It reports false
// for a value that is not mod's own object of that type, or that has no result
// to name; such a value is passed as its fields, as to any SDK. An ID is only
// for an object mod may read, with its private fields.
func ownModuleObjectID(ctx context.Context, mod dagql.ObjectResult[*Module], def *ObjectTypeDef, value dagql.Typed) (string, bool, error) {
	var obj dagql.ObjectResult[*ModuleObject]
	scoped := false
	switch x := value.(type) {
	case dagql.ObjectResult[*ModuleObject]:
		obj, scoped = x, true
	case dagql.AnyResult:
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return "", false, err
		}
		selectable, err := srv.ToSelectable(ctx, x)
		if err != nil {
			return "", false, fmt.Errorf("module object SDK input: %w", err)
		}
		res, ok := selectable.(dagql.ObjectResult[*ModuleObject])
		if !ok {
			return "", false, nil
		}
		obj, scoped = res, true
	case dagql.IDable:
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return "", false, err
		}
		id, err := x.ID()
		if err != nil {
			return "", false, fmt.Errorf("load object ID: %w", err)
		}
		if id == nil || id.EngineResultID() == 0 {
			return "", false, nil
		}
		val, err := srv.Load(ctx, id)
		if err != nil {
			return "", false, fmt.Errorf("load ID: %w", err)
		}
		res, ok := val.(dagql.ObjectResult[*ModuleObject])
		if !ok {
			return "", false, nil
		}
		obj = res
	default:
		return "", false, nil
	}

	own, err := isModuleObjectOf(ctx, obj.Self(), mod)
	if err != nil || !own || obj.Self().TypeDef.OriginalName != def.OriginalName {
		return "", false, err
	}

	if scoped {
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return "", false, err
		}
		// An object stored inline has no result of its own until attached.
		if _, err := obj.ID(); err != nil {
			cache, err := dagql.EngineCache(ctx)
			if err != nil {
				return "", false, err
			}
			metadata, err := engine.ClientMetadataFromContext(ctx)
			if err != nil {
				return "", false, err
			}
			attached, err := cache.AttachResult(ctx, metadata.SessionID, srv, obj)
			if err != nil {
				return "", false, err
			}
			obj = attached.(dagql.ObjectResult[*ModuleObject])
		}
		if scope := dagql.CurrentResultScope(ctx); scope != nil {
			applied, err := scope.Apply(ctx, srv, obj)
			if err != nil {
				return "", false, err
			}
			obj = applied.(dagql.ObjectResult[*ModuleObject])
		}
	}

	id, err := obj.ID()
	if err != nil {
		return "", false, err
	}
	if id == nil || id.EngineResultID() == 0 {
		return "", false, nil
	}
	encoded, err := id.Encode()
	if err != nil {
		return "", false, err
	}
	return encoded, true, nil
}

// isModuleObjectOf reports whether obj is an object of mod's own.
func isModuleObjectOf(ctx context.Context, obj *ModuleObject, mod dagql.ObjectResult[*Module]) (bool, error) {
	if obj == nil || obj.TypeDef == nil || obj.Module.Self() == nil || mod.Self() == nil {
		return false, nil
	}
	if sameAttachedResult(obj.Module, mod) {
		return true, nil
	}
	return sameInstalledModule(ctx, obj.Module.Self(), mod.Self())
}

// IsModuleObjectOfAsLoaded reports whether obj is an object of mod's own as far
// as the way the two modules were loaded says: they are one module result, or
// they have one name and one module source result. It reads no source, so it
// can say false for an object that isModuleObjectOf says is mod's own, which
// takes a module that was loaded two ways to be one by what its source holds. It
// never says true for one that isModuleObjectOf does not.
func IsModuleObjectOfAsLoaded(obj *ModuleObject, mod dagql.ObjectResult[*Module]) bool {
	if obj == nil || obj.TypeDef == nil || obj.Module.Self() == nil || mod.Self() == nil {
		return false
	}
	if sameAttachedResult(obj.Module, mod) {
		return true
	}
	same, _ := sameInstalledModuleAsLoaded(obj.Module.Self(), mod.Self())
	return same
}

// sameInstalledModule reports whether left and right are one module: the same
// name and the same source. A module loaded two ways, such as installed in a
// workspace and loaded from its directory there, is two module results that
// differ only in how they were loaded. One source installed under two names is
// two modules, each with its own settings.
func sameInstalledModule(ctx context.Context, left, right *Module) (bool, error) {
	if same, named := sameInstalledModuleAsLoaded(left, right); same || !named {
		return same, nil
	}
	leftDigest, err := left.Source.Value.Self().SourceImplementationDigest(ctx)
	if err != nil {
		return false, err
	}
	rightDigest, err := right.Source.Value.Self().SourceImplementationDigest(ctx)
	if err != nil {
		return false, err
	}
	return leftDigest == rightDigest, nil
}

// sameInstalledModuleAsLoaded compares two modules by how they were loaded. It
// reports whether they are one module because their sources are one result, and
// whether they have one name and a source each, so that the sources, if they are
// not one result, are left to compare by what they hold.
func sameInstalledModuleAsLoaded(left, right *Module) (same, named bool) {
	if left.NameField != right.NameField || left.OriginalName != right.OriginalName ||
		!left.Source.Valid || !right.Source.Valid {
		return false, false
	}
	return sameAttachedResult(left.Source.Value, right.Source.Value), true
}

// ErrNotOwnObject says an ID names an object that is not the module's own.
var ErrNotOwnObject = errors.New("not an object of module")

// ModuleObjectSDKFields returns the fields of the object encodedID names, as a
// function of mod would receive them: filtered by the object's selection, with
// the objects stored in it inline or as IDs. It refuses an object that is not
// mod's own, whose private fields mod must not read, with ErrNotOwnObject, and
// one not of the type mod's source names typeName.
func ModuleObjectSDKFields(ctx context.Context, mod dagql.ObjectResult[*Module], typeName, encodedID string) (map[string]any, error) {
	var id call.ID
	if err := id.Decode(encodedID); err != nil {
		return nil, fmt.Errorf("decode module object ID: %w", err)
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	loaded, err := srv.Load(dagql.WithResultScope(ctx, nil), &id)
	if err != nil {
		return nil, fmt.Errorf("load module object: %w", err)
	}
	res, ok := loaded.(dagql.ObjectResult[*ModuleObject])
	if !ok {
		return nil, fmt.Errorf("%s is not a module object", loaded.Type().Name())
	}
	obj := res.Self()
	own, err := isModuleObjectOf(ctx, obj, mod)
	if err != nil {
		return nil, err
	}
	if !own {
		return nil, fmt.Errorf("%s is %w %q", loaded.Type().Name(), ErrNotOwnObject, mod.Self().Name())
	}
	if obj.TypeDef.OriginalName != typeName {
		return nil, fmt.Errorf("%s is not a %s of module %q", obj.TypeDef.Name, typeName, mod.Self().Name())
	}
	parentCall, err := res.ResultCall()
	if err != nil {
		return nil, fmt.Errorf("module object call frame: %w", err)
	}
	ctx = obj.Module.Self().contextWithSDKView(ctx)
	// The objects inside a selected object are selected with it.
	ctx = dagql.WithResultScope(ctx, obj.ResultScope())
	return (&ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}).objectToSDKInput(ctx, parentCall, obj)
}
