package dagql

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// detachInputs returns the inputs of a call that missed with their own copies of
// the strings they hold. The parser returns a string argument without escapes as
// a slice of the request's text, so a value built from the input (a path, a
// target, a name, a nullable string kept by pointer, an input a field keeps as it
// is) would keep the whole text alive for as long as the cache keeps the value.
//
// The call's miss callback hands the result to the field's Func, which every kind
// of field goes through (a typed field decodes the inputs into its arguments, a
// field made by hand reads the map), and only a miss runs it, so a hit never pays
// for the copy. The caller's map and the values in it are the call's inputs, which
// other callers of the same call read, so they are never written: a changed input
// goes into a new map, and a call whose inputs hold no string gets its own map
// back.
func detachInputs(inputs map[string]Input) map[string]Input {
	var detached map[string]Input
	for name, in := range inputs {
		copied, changed := detachInput(in)
		if !changed {
			continue
		}
		if detached == nil {
			detached = maps.Clone(inputs)
		}
		detached[name] = copied
	}
	if detached == nil {
		return inputs
	}
	return detached
}

// stringDetacher is an input that copies its own strings, by what it is: the
// wrappers of this package hold other inputs, or two representations of one
// value, and a walk of their fields by reflection would miss one or copy what
// the call did not make.
type stringDetacher interface {
	detachStrings() (Input, bool)
}

// detachInput returns a copy of in whose strings are their own, and whether it
// holds any. Any other input is copied by reflection over its exported fields.
func detachInput(in Input) (Input, bool) {
	switch x := in.(type) {
	case nil, Int, Float, Boolean:
		return in, false
	case String:
		if x == "" {
			return in, false
		}
		return String(strings.Clone(string(x))), true
	case stringDetacher:
		return x.detachStrings()
	}
	v := reflect.ValueOf(in)
	if !mayHoldStrings(v.Type()) {
		return in, false
	}
	copied := reflect.New(v.Type()).Elem()
	copied.Set(v)
	detachStringsIn(copied, 0)
	out, ok := copied.Interface().(Input)
	return out, ok
}

// detachList copies the elements of a list that hold a string. The list goes
// into a new array only if one does, since the array of the call's is shared.
func detachList[E any](list []E, detach func(E) (E, bool)) ([]E, bool) {
	var out []E
	for i, el := range list {
		copied, changed := detach(el)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(list)
		}
		out[i] = copied
	}
	if out == nil {
		return list, false
	}
	return out, true
}

func (o Optional[I]) detachStrings() (Input, bool) {
	if !o.Valid {
		return o, false
	}
	copied, changed := detachInput(o.Value)
	if !changed {
		return o, false
	}
	value, ok := copied.(I)
	if !ok {
		return o, false
	}
	return Optional[I]{Value: value, Valid: true}, true
}

func (o DynamicOptional) detachStrings() (Input, bool) {
	if !o.Valid {
		return o, false
	}
	copied, changed := detachInput(o.Value)
	if !changed {
		return o, false
	}
	return DynamicOptional{Elem: o.Elem, Value: copied, Valid: true}, true
}

func (a ArrayInput[I]) detachStrings() (Input, bool) {
	out, changed := detachList(a, func(el I) (I, bool) {
		copied, changed := detachInput(el)
		if !changed {
			return el, false
		}
		value, ok := copied.(I)
		return value, ok
	})
	return ArrayInput[I](out), changed
}

// A list of lists, as a module's list types make, copies through each level to
// the strings at the leaves.
func (d DynamicArrayInput) detachStrings() (Input, bool) {
	values, changed := detachList(d.Values, detachInput)
	if !changed {
		return d, false
	}
	return DynamicArrayInput{Elem: d.Elem, Values: values}, true
}

// An input object that was decoded holds its value and the inputs the value was
// made from, and its literal reads the inputs. The inputs are copied and the
// value is made again from the copies, as decoding made it, so each string is
// copied once and an object inside the value, which is a decoded object too, has
// its own inputs copied. An object made by hand has no inputs, and its value is
// all there is to copy.
func (input InputObject[T]) detachStrings() (Input, bool) {
	value := input.Value
	if input.fields == nil {
		if !mayHoldStrings(reflect.TypeFor[T]()) {
			return input, false
		}
		detachStringsIn(reflect.ValueOf(&value).Elem(), 0)
		return InputObject[T]{Value: value}, true
	}
	fields, changed := detachList(input.fields, func(field inputObjectField) (inputObjectField, bool) {
		copied, changed := detachInput(field.value)
		if !changed {
			return field, false
		}
		return inputObjectField{name: field.name, value: copied}, true
	})
	if !changed {
		return input, false
	}
	var rebuilt T
	if err := assignInputObjectFields(&rebuilt, fields); err != nil {
		// The copies do not fit the value as decoding made it: copy the value on
		// its own, and keep the copied inputs beside it.
		detachStringsIn(reflect.ValueOf(&value).Elem(), 0)
		return InputObject[T]{Value: value, fields: fields}, true
	}
	return InputObject[T]{Value: rebuilt, fields: fields}, true
}

func (e *EnumValueName) detachStrings() (Input, bool) {
	if e == nil {
		return e, false
	}
	return &EnumValueName{Enum: strings.Clone(e.Enum), Name: strings.Clone(e.Name)}, true
}

const detachDepthLimit = 8

// detachStringsIn replaces the strings in v, which it may set, with copies: the
// exported fields of a struct, the elements of a list (which goes into a new
// array, since the old one is shared), a string a pointer points at (the pointer
// moves to a new string), and the inputs inside an interface. A pointer to
// anything else, such as the definition a module's enum shares, a map and a field
// that the package cannot set are left as they are.
func detachStringsIn(v reflect.Value, depth int) {
	if depth > detachDepthLimit || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.String:
		if s := v.String(); s != "" {
			v.SetString(strings.Clone(s))
		}
	case reflect.Pointer:
		if v.IsNil() || v.Type().Elem().Kind() != reflect.String {
			return
		}
		copied := reflect.New(v.Type().Elem())
		copied.Elem().SetString(strings.Clone(v.Elem().String()))
		v.Set(copied)
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		in, ok := v.Interface().(Input)
		if !ok {
			return
		}
		if copied, changed := detachInput(in); changed {
			v.Set(reflect.ValueOf(copied))
		}
	case reflect.Struct:
		// An input inside a value copies itself by what it holds: a decoded object
		// has inputs of its own that its fields do not show.
		if detacher, ok := v.Interface().(stringDetacher); ok {
			if copied, changed := detacher.detachStrings(); changed && reflect.TypeOf(copied) == v.Type() {
				v.Set(reflect.ValueOf(copied))
			}
			return
		}
		for i := range v.NumField() {
			detachStringsIn(v.Field(i), depth+1)
		}
	case reflect.Slice:
		if v.IsNil() || !typeMayHoldStrings(v.Type().Elem(), 0) {
			return
		}
		copied := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(copied, v)
		for i := range copied.Len() {
			detachStringsIn(copied.Index(i), depth+1)
		}
		v.Set(copied)
	case reflect.Array:
		for i := range v.Len() {
			detachStringsIn(v.Index(i), depth+1)
		}
	}
}

var mayHoldStringsByType sync.Map // reflect.Type -> bool

// mayHoldStrings reports whether a value of t can hold a string that a copy would
// detach, so that an integer, a flag or a list of bytes costs nothing. The answer
// for a type is worked out once.
func mayHoldStrings(t reflect.Type) bool {
	if known, ok := mayHoldStringsByType.Load(t); ok {
		return known.(bool)
	}
	holds := typeMayHoldStrings(t, 0)
	mayHoldStringsByType.Store(t, holds)
	return holds
}

func typeMayHoldStrings(t reflect.Type, depth int) bool {
	if depth > detachDepthLimit {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Interface:
		return true
	case reflect.Pointer:
		return t.Elem().Kind() == reflect.String
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() && typeMayHoldStrings(t.Field(i).Type, depth+1) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		return typeMayHoldStrings(t.Elem(), depth+1)
	}
	return false
}
