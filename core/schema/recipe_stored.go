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

// moduleObjects reads the module object that a handle names by its fields, the
// way the content digest of holder takes it, and returns it as a map of its
// fields that carries the name of its type. It says false for a handle that
// names anything else, and for an object the cache does not hold as it was
// made: the walk follows the call that made such a handle's result. ownOnly
// says that only an object of holder's module's own is read.
type moduleObjects func(holder *core.ModuleObject, id *call.ID, ownOnly bool) (recipediff.StoredValue, bool)

// storedOf reads what a module object holds, the way its content digest takes
// it (ModuleObjectType.CollectContent): its fields (the declared ones and the
// private ones) and, for an object of a collection, the keys of
// the collection's base. It reads the value as the cache holds it, and loads,
// decodes and converts nothing. It returns nil for an object with a field in a
// shape it does not read, so that the walk goes by the calls instead.
//
// The content digest takes a module object that a field keeps by its fields, and
// not by the call that made it:
//   - in a field the module declares as an object, whatever the module of the
//     object is (ModuleObjectType.ConvertFromSDKResult loads it);
//   - in a private field, and only if the module of the object is the one that
//     keeps it (CollectedContent.collectID).
//
// Any other handle is that of a result, which the walk follows through the call
// that made it. That includes the objects of the core API, which the content
// digest takes by their content. Both rules hold at every depth of the objects
// stored inline, whose types say which of their keys are private. objects reads
// a module object, and is nil where none is read so.
//
// An object stored inline in a field the module declares as an object has the
// type of the declaration, as the object that a handle names has, so that the
// two are the same where their fields are.
//
// The content digest takes a module object by its module as well, and the walk
// does not carry the module of an object it reads by its fields. It is not
// needed where an object of another module can be kept in a field:
//   - A field the module declares cannot be of a type of a dependency (the
//     engine refuses such a module), so another module's object is kept in a
//     field declared as an interface of the holder's module, or in a private
//     field, which is read by its call.
//   - Behind an interface, the module of the object is one the holder depends
//     on, and the holder's module, which includes its dependencies and which
//     the walk compares first, names the dependency's change. Carrying the
//     object's module as well only adds a second, vaguer reason (see
//     TestObjectsOfOtherModulesKeptInFields).
//
// One case is not covered: an object of a module that is not one of the
// holder's dependencies, such as one handed to the holder as an argument. A
// change of that module's implementation goes unnamed only when another input
// of the holder changes too: the walk then reports where the holder's fields
// differ, and does not go by the calls. When the fields are the same, it falls
// back to the calls, which name the change.
func storedOf(obj *core.ModuleObject, objects moduleObjects) *recipediff.Stored {
	if obj == nil || obj.TypeDef == nil {
		return nil
	}
	r := &storedReader{holder: obj, objects: objects}
	stored := &recipediff.Stored{}
	for _, name := range slices.Sorted(maps.Keys(obj.Fields)) {
		var declared *core.TypeDef
		if field, ok := obj.TypeDef.FieldByOriginalName(name); ok {
			declared = field.TypeDef.Self()
		}
		value, ok := r.value(obj.Fields[name], declared, mayHoldIDs(declared, declared != nil), declared == nil)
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
			keys, ok := r.value(base.Fields[members.Keys.OriginalName], nil, false, false)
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

// storedReader converts the values that a module object holds in its fields.
type storedReader struct {
	// holder is the object read. The module's own objects are those of its
	// module.
	holder *core.ModuleObject
	// objects reads the module objects that fields keep by their handles. It is
	// nil where none is.
	objects moduleObjects
	// types are the types of the module's own objects, by name, as they were
	// found.
	types map[string]*core.ObjectTypeDef
}

// value converts a value that holds a part of a field. def is the type the
// module declares for it, if it declares one. mayHoldID says that a string in it
// can be the handle of a result. private says that the value is in a private
// field, or in the private field of an object stored inline, which no type
// declares. It returns false for a shape it does not read.
func (r *storedReader) value(v any, def *core.TypeDef, mayHoldID, private bool) (recipediff.StoredValue, bool) {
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
		return r.handle(id, def, private)
	case *call.ID:
		return r.handle(x, def, private)
	case call.ID:
		return r.handle(&x, def, private)
	case dagql.IDable:
		id, err := x.ID()
		if err != nil {
			return recipediff.StoredValue{}, false
		}
		return r.handle(id, def, private)
	case string:
		if mayHoldID {
			var id call.ID
			if err := id.Decode(x); err == nil && id.IsHandle() {
				return r.handle(&id, def, private)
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
		return number(x)
	case []any:
		return r.list(x, def, mayHoldID, private)
	case map[string]any:
		return r.inline(x, r.object(def), mayHoldID, private)
	}
	return recipediff.StoredValue{}, false
}

// number converts a number that was restored from its JSON: it keeps being a
// number, as it is when it was never stored.
func number(x json.Number) (recipediff.StoredValue, bool) {
	scalar := func(lit *dagql.ResultCallLiteral) (recipediff.StoredValue, bool) {
		return recipediff.StoredValue{Kind: recipediff.StoredScalar, Scalar: lit}, true
	}
	if i, err := x.Int64(); err == nil {
		return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: i})
	}
	f, err := x.Float64()
	if err != nil {
		return recipediff.StoredValue{}, false
	}
	return scalar(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindFloat, FloatValue: f})
}

// list converts the elements of a list, whose elements are of the type that def,
// the type of the list, declares.
func (r *storedReader) list(items []any, def *core.TypeDef, mayHoldID, private bool) (recipediff.StoredValue, bool) {
	var element *core.TypeDef
	if def != nil && def.Kind == core.TypeDefKindList && def.AsList.Valid && def.AsList.Value.Self() != nil {
		element = def.AsList.Value.Self().ElementTypeDef.Self()
	}
	list := recipediff.StoredValue{Kind: recipediff.StoredList, Items: make([]recipediff.StoredValue, 0, len(items))}
	for _, item := range items {
		value, ok := r.value(item, element, mayHoldID, private)
		if !ok {
			return recipediff.StoredValue{}, false
		}
		list.Items = append(list.Items, value)
	}
	return list, true
}

// inline converts a map: an object stored inline, or data. An object is of the
// type object, which says which of its keys are fields the module declares, and
// so which are private. A map that no type of the module says anything about,
// for which object is nil, is read by what it holds.
func (r *storedReader) inline(m map[string]any, object *core.ObjectTypeDef, mayHoldID, private bool) (recipediff.StoredValue, bool) {
	if _, ok := m[collectionBaseKey]; ok {
		return recipediff.StoredValue{}, false
	}
	entries := recipediff.StoredValue{Kind: recipediff.StoredMap, Entries: make(map[string]recipediff.StoredValue, len(m))}
	if object != nil {
		// The same object that a handle names is read with its type, so that the
		// two are the same where their fields are.
		entries.Type = object.Name
	}
	for key, item := range m {
		var value recipediff.StoredValue
		var ok bool
		if field, declared := fieldOf(object, key); object == nil {
			value, ok = r.value(item, nil, mayHoldID, private)
		} else if declared {
			value, ok = r.value(item, field, mayHoldIDs(field, true), false)
		} else {
			value, ok = r.value(item, nil, true, true)
		}
		if !ok {
			return recipediff.StoredValue{}, false
		}
		entries.Entries[key] = value
	}
	return entries, true
}

// handle is a value that is the handle of a result, or the fields of the module
// object that it names where the content digest takes it by its fields. def is
// the type the module declares for the value, if any.
func (r *storedReader) handle(id *call.ID, def *core.TypeDef, private bool) (recipediff.StoredValue, bool) {
	declaredObject := def != nil && (def.Kind == core.TypeDefKindObject || def.Kind == core.TypeDefKindInterface)
	if r.objects != nil && id.IsHandle() && (private || declaredObject) {
		if object, ok := r.objects(r.holder, id, private); ok {
			return object, true
		}
	}
	return storedHandle(id)
}

// object returns the type of the module's own object that def names, or nil for
// a type that is not one of them. It reads the module's types as they are
// loaded.
func (r *storedReader) object(def *core.TypeDef) *core.ObjectTypeDef {
	if def == nil || def.Kind != core.TypeDefKindObject || !def.AsObject.Valid || def.AsObject.Value.Self() == nil {
		return nil
	}
	name := def.AsObject.Value.Self().Name
	if object, ok := r.types[name]; ok {
		return object
	}
	var object *core.ObjectTypeDef
	if mod := r.holder.Module.Self(); mod != nil {
		for _, candidate := range mod.ObjectDefs {
			if own := candidate.Self().AsObject; own.Valid && own.Value.Self() != nil && own.Value.Self().Name == name {
				object = own.Value.Self()
				break
			}
		}
	}
	if r.types == nil {
		r.types = map[string]*core.ObjectTypeDef{}
	}
	r.types[name] = object
	return object
}

// fieldOf returns the type of the field of an object that has the original
// name, if the object declares one.
func fieldOf(object *core.ObjectTypeDef, name string) (*core.TypeDef, bool) {
	if object == nil {
		return nil, false
	}
	field, ok := object.FieldByOriginalName(name)
	if !ok {
		return nil, false
	}
	return field.TypeDef.Self(), true
}

// storedHandle is a value that is the handle of a result. An ID that is a
// recipe, not a handle, names no result of the cache.
func storedHandle(id *call.ID) (recipediff.StoredValue, bool) {
	if id == nil || !id.IsHandle() {
		return recipediff.StoredValue{}, false
	}
	return recipediff.StoredValue{Kind: recipediff.StoredResult, Result: id.EngineResultID()}, true
}
