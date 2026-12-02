package schema

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/recipediff"
)

// collectionBaseKey is the name under which an object stored inline in a field
// keeps its collection's base (core's collectionBaseField): what an inline
// object's identity makes of it is not read here.
const collectionBaseKey = "__daggerCollectionBase"

// storedOf reads what a module object holds, the way its content digest takes
// it (ModuleObjectType.CollectContent): its fields (the declared ones and the
// private ones) and, for an object of a collection, the keys of
// the collection's base. It reads the value as the cache holds it, and loads,
// decodes and converts nothing. It returns nil for an object with a field in a
// shape it does not read, so that the walk goes by the calls instead.
func storedOf(obj *core.ModuleObject) *recipediff.Stored {
	if obj == nil || obj.TypeDef == nil {
		return nil
	}
	stored := &recipediff.Stored{}
	for _, name := range slices.Sorted(maps.Keys(obj.Fields)) {
		var declared *core.TypeDef
		if field, ok := obj.TypeDef.FieldByOriginalName(name); ok {
			declared = field.TypeDef.Self()
		}
		value, ok := storedValue(obj.Fields[name], mayHoldIDs(declared, declared != nil))
		if !ok {
			return nil
		}
		stored.Fields = append(stored.Fields, recipediff.StoredField{Name: name, Value: value})
	}
	if collection := obj.TypeDef.Collection; collection != nil && collection.Enabled && obj.CollectionBase != nil {
		// An object of a collection is made of the keys of its base too. They
		// are a field of the base: nothing is evaluated to read them.
		base, ok := dagql.UnwrapAs[*core.ModuleObject](obj.CollectionBase)
		if !ok {
			return nil
		}
		if base != obj {
			members, err := obj.TypeDef.CollectionMembers()
			if err != nil || members == nil || members.Keys == nil {
				return nil
			}
			keys, ok := storedValue(base.Fields[members.Keys.OriginalName], false)
			if !ok {
				return nil
			}
			stored.Fields = append(stored.Fields, recipediff.StoredField{Name: "collection " + members.Keys.OriginalName, Value: keys})
		}
	}
	return stored
}

// mayHoldIDs reports whether a string stored in a field can be the handle of a
// result. A field the module declares says: only an object, or a list of them.
// A private field has no type, so any string can be.
func mayHoldIDs(td *core.TypeDef, declared bool) bool {
	if !declared {
		return true
	}
	switch td.Kind {
	case core.TypeDefKindObject, core.TypeDefKindInterface:
		return true
	case core.TypeDefKindList:
		if td.AsList.Valid && td.AsList.Value.Self() != nil {
			if element := td.AsList.Value.Self().ElementTypeDef.Self(); element != nil {
				return mayHoldIDs(element, true)
			}
		}
	}
	return false
}

// storedValue converts a value a module object holds in a field. It returns
// false for a shape it does not read.
func storedValue(v any, mayHoldID bool) (recipediff.StoredValue, bool) {
	scalar := func(lit *dagql.ResultCallLiteral) (recipediff.StoredValue, bool) {
		return recipediff.StoredValue{Kind: recipediff.StoredScalar, Scalar: lit}, true
	}
	switch x := v.(type) {
	case nil:
		return recipediff.StoredValue{Kind: recipediff.StoredNull}, true
	case dagql.AnyResult:
		id, err := x.ID()
		if err != nil {
			return recipediff.StoredValue{}, false
		}
		return storedHandle(id)
	case *call.ID:
		return storedHandle(x)
	case call.ID:
		return storedHandle(&x)
	case dagql.IDable:
		id, err := x.ID()
		if err != nil {
			return recipediff.StoredValue{}, false
		}
		return storedHandle(id)
	case string:
		if mayHoldID {
			var id call.ID
			if err := id.Decode(x); err == nil && id.IsHandle() {
				return storedHandle(&id)
			}
		}
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: x})
	case bool:
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindBool, BoolValue: x})
	case int:
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: int64(x)})
	case int64:
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: x})
	case float64:
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindFloat, FloatValue: x})
	case json.Number:
		// A number that was restored from its JSON keeps being a number, as it is
		// when it was never stored.
		if i, err := x.Int64(); err == nil {
			return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: i})
		}
		f, err := x.Float64()
		if err != nil {
			return recipediff.StoredValue{}, false
		}
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindFloat, FloatValue: f})
	case []any:
		list := recipediff.StoredValue{Kind: recipediff.StoredList, Items: make([]recipediff.StoredValue, 0, len(x))}
		for _, item := range x {
			value, ok := storedValue(item, mayHoldID)
			if !ok {
				return recipediff.StoredValue{}, false
			}
			list.Items = append(list.Items, value)
		}
		return list, true
	case map[string]any:
		if _, ok := x[collectionBaseKey]; ok {
			return recipediff.StoredValue{}, false
		}
		entries := recipediff.StoredValue{Kind: recipediff.StoredMap, Entries: make(map[string]recipediff.StoredValue, len(x))}
		for key, item := range x {
			value, ok := storedValue(item, mayHoldID)
			if !ok {
				return recipediff.StoredValue{}, false
			}
			entries.Entries[key] = value
		}
		return entries, true
	}
	return recipediff.StoredValue{}, false
}

// storedHandle is a value that is the handle of a result. An ID that is a
// recipe, not a handle, names no result of the cache.
func storedHandle(id *call.ID) (recipediff.StoredValue, bool) {
	if id == nil || !id.IsHandle() {
		return recipediff.StoredValue{}, false
	}
	return recipediff.StoredValue{Kind: recipediff.StoredResult, Result: id.EngineResultID()}, true
}
