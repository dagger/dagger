package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql/call"
)

func builtinOrTyped(val any) (Typed, error) {
	switch x := val.(type) {
	case Typed:
		return x, nil
	case string:
		return String(x), nil
	case int:
		return Int(x), nil
	case int32:
		return Int(x), nil
	case int64:
		return Int(x), nil
	case float32:
		return Float(x), nil
	case float64:
		return Float(x), nil
	case bool:
		return Boolean(x), nil
	default:
		valT := reflect.TypeOf(val)
		valV := reflect.ValueOf(val)
		if valT == nil {
			return nil, fmt.Errorf("cannot convert %T to a Typed value", val)
		}
		switch valT.Kind() {
		case reflect.Slice:
			elem, err := builtinOrTyped(reflect.New(valT.Elem()).Elem().Interface())
			if err != nil {
				return nil, fmt.Errorf("slice elem: %w", err)
			}
			arr := DynamicArrayOutput{
				Elem: elem,
			}
			for i := range valV.Len() {
				elem, err := builtinOrTyped(valV.Index(i).Interface())
				if err != nil {
					return nil, fmt.Errorf("slice elem %d: %w", i, err)
				}
				arr.Values = append(arr.Values, elem)
			}
			return arr, nil
		case reflect.Pointer:
			elem, err := builtinOrTyped(reflect.New(valT.Elem()).Elem().Interface())
			if err != nil {
				return nil, fmt.Errorf("slice elem: %w", err)
			}
			nul := DynamicNullable{
				Elem: elem,
			}
			if !valV.IsNil() {
				elem, err := builtinOrTyped(valV.Elem().Interface())
				if err != nil {
					return nil, fmt.Errorf("slice elem: %w", err)
				}
				nul.Value = elem
				nul.Valid = true
			}
			return nul, nil
		default:
			return nil, fmt.Errorf("cannot convert %T to a Typed value", val)
		}
	}
}

type DynamicArrayOutput struct {
	Elem   Typed
	Values []Typed
}

var _ Typed = DynamicArrayOutput{}

func (d DynamicArrayOutput) Type() *ast.Type {
	return &ast.Type{
		Elem:    d.Elem.Type(),
		NonNull: true,
	}
}

var _ Enumerable = DynamicArrayOutput{}

func (d DynamicArrayOutput) Element() Typed {
	return d.Elem
}

func (d DynamicArrayOutput) Len() int {
	return len(d.Values)
}

func (d DynamicArrayOutput) Nth(i int) (Typed, error) {
	if i < 1 || i > len(d.Values) {
		return nil, fmt.Errorf("index %d out of bounds", i)
	}
	return d.Values[i-1], nil
}

func (d DynamicArrayOutput) NthValue(i int, call *ResultCall) (AnyResult, error) {
	t, err := d.Nth(i)
	if err != nil {
		return nil, err
	}
	if call == nil {
		return nil, fmt.Errorf("index %d from %T without call frame", i, d)
	}
	return detachedListItem(call, i, t), nil
}

func (DynamicArrayOutput) valueEnumerable() {}

func (d DynamicArrayOutput) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Values)
}

func (d DynamicArrayOutput) SetField(val reflect.Value) error {
	if val.Kind() != reflect.Slice {
		return fmt.Errorf("expected slice, got %v", val.Kind())
	}
	val.Set(reflect.MakeSlice(val.Type(), len(d.Values), len(d.Values)))
	for i, elem := range d.Values {
		if err := assign(val.Index(i), elem); err != nil {
			return err
		}
	}
	return nil
}

type DynamicResultArrayOutput struct {
	Elem   Typed
	Values []AnyResult
}

var _ Typed = DynamicResultArrayOutput{}
var _ HasDependencyResults = DynamicResultArrayOutput{}

func (d DynamicResultArrayOutput) Type() *ast.Type {
	return &ast.Type{
		Elem:    d.Elem.Type(),
		NonNull: true,
	}
}

var _ Enumerable = DynamicResultArrayOutput{}

func (d DynamicResultArrayOutput) Element() Typed {
	return d.Elem
}

func (d DynamicResultArrayOutput) Len() int {
	return len(d.Values)
}

func (d DynamicResultArrayOutput) Nth(i int) (Typed, error) {
	val, err := d.NthValue(i, nil)
	if err != nil {
		return nil, err
	}
	if val == nil {
		return nil, nil
	}
	return val.Unwrap(), nil
}

func (d DynamicResultArrayOutput) NthValue(i int, _ *ResultCall) (AnyResult, error) {
	if i < 1 || i > len(d.Values) {
		return nil, fmt.Errorf("index %d out of bounds", i)
	}
	return d.Values[i-1], nil
}

// AttachDependencyResults attaches what the list's items refer to, and gives
// no item a row of its own: an item gets its row only when something reads it
// as a result (Result.NthValue), as an item of a list of values does. Its row
// is then named by the list's row and the item's position, at every depth. An
// item attached by its own call would be named by the function's receiver and
// the position in its innermost list, so the first items of two inner lists
// would share one row.
//
// What the list does with an item depends on the item:
//   - An item that has a row already, such as a file or an absent optional that
//     was attached, is attached again and owned.
//   - An item that holds results, such as a module object with a file field,
//     has its own attach hook run here, once, on the item. The list owns the
//     results that hook returns. The rows that NthValue makes for the item
//     borrow the list's inline value, so the cache doesn't run the hook again.
//   - A plain value stays inline. A present optional item is looked through,
//     and an absent one with no row stays absent.
func (d DynamicResultArrayOutput) AttachDependencyResults(
	ctx context.Context,
	_ AnyResult,
	attach func(AnyResult) (AnyResult, error),
) ([]AnyResult, error) {
	owned := make([]AnyResult, 0, len(d.Values))
	for i, child := range d.Values {
		if child == nil {
			continue
		}
		inner, present := child.DerefValue()
		present = present && inner != nil
		if !resultHasRow(child) && (!present || !resultHasRow(inner)) {
			if present {
				deps, err := attachInlineListItem(ctx, inner, attach)
				if err != nil {
					return nil, err
				}
				owned = append(owned, deps...)
			}
			continue
		}
		attached, err := attach(child)
		if err != nil {
			return nil, err
		}
		d.Values[i] = attached
		if attached != nil {
			owned = append(owned, attached)
		}
	}
	return owned, nil
}

var _ HasHeldResults = DynamicResultArrayOutput{}

// HeldResults reports the results AttachDependencyResults attached and the
// list owns, without attaching anything. An item with a row is held as it is.
// An item that stays inline holds what the item reports, at any depth of
// inner lists. An inline item that reports none holds none.
func (d DynamicResultArrayOutput) HeldResults() []AnyResult {
	var held []AnyResult
	for _, child := range d.Values {
		if child == nil {
			continue
		}
		inner, present := child.DerefValue()
		present = present && inner != nil
		switch {
		case resultHasRow(child):
			held = append(held, child)
		case present && resultHasRow(inner):
			held = append(held, inner)
		case present:
			if item, ok := UnwrapAs[HasHeldResults](inner); ok {
				held = append(held, item.HeldResults()...)
			}
		}
	}
	return held
}

// resultHasRow reports whether a result has a cache row of its own.
func resultHasRow(res AnyResult) bool {
	shared := res.cacheSharedResult()
	return shared != nil && shared.id != 0
}

// holdsResults reports whether an item has an attach hook, which a list runs
// when it attaches an item that has no row of its own.
func holdsResults(item AnyResult) bool {
	if _, ok := UnwrapAs[HasDependencyResultsKinds](item); ok {
		return true
	}
	_, ok := UnwrapAs[HasDependencyResults](item)
	return ok
}

// attachInlineListItem runs the attach hook of an item that stays inline in its
// list, on the item itself, and returns the results the hook owns.
func attachInlineListItem(ctx context.Context, item AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	if withKinds, ok := UnwrapAs[HasDependencyResultsKinds](item); ok {
		deps, err := withKinds.AttachDependencyResultsKinds(ctx, item, attach)
		if err != nil {
			return nil, err
		}
		owned := make([]AnyResult, 0, len(deps))
		for _, dep := range deps {
			if dep.Result != nil {
				owned = append(owned, dep.Result)
			}
		}
		return owned, nil
	}
	if withDeps, ok := UnwrapAs[HasDependencyResults](item); ok {
		return withDeps.AttachDependencyResults(ctx, item, attach)
	}
	return nil, nil
}

func (d DynamicResultArrayOutput) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Values)
}

func (d DynamicResultArrayOutput) SetField(val reflect.Value) error {
	if val.Kind() != reflect.Slice {
		return fmt.Errorf("expected slice, got %v", val.Kind())
	}
	val.Set(reflect.MakeSlice(val.Type(), len(d.Values), len(d.Values)))
	for i, elem := range d.Values {
		if err := assign(val.Index(i), elem); err != nil {
			return err
		}
	}
	return nil
}

func builtinOrInput(val any) (Input, error) {
	switch x := val.(type) {
	case Input:
		return x, nil
	case string:
		return String(x), nil
	case int:
		return Int(x), nil
	case int32:
		return Int(x), nil
	case int64:
		return Int(x), nil
	case float32:
		return Float(x), nil
	case float64:
		return Float(x), nil
	case bool:
		return Boolean(x), nil
	default:
		valT := reflect.TypeOf(val)
		if val == nil {
			return nil, fmt.Errorf("cannot convert nil to an Input value")
		}
		reflectVal := reflect.ValueOf(val)
		switch valT.Kind() {
		case reflect.Slice:
			input, err := builtinOrInput(reflect.New(valT.Elem()).Elem().Interface())
			if err != nil {
				return nil, fmt.Errorf("slice elem: %w", err)
			}
			arr := DynamicArrayInput{
				Elem: input,
			}
			for i := range reflectVal.Len() {
				elem, err := builtinOrInput(reflectVal.Index(i).Interface())
				if err != nil {
					return nil, fmt.Errorf("slice elem val %d: %w", i, err)
				}
				arr.Values = append(arr.Values, elem)
			}
			return arr, nil
		case reflect.Pointer:
			input, err := builtinOrInput(reflect.New(valT.Elem()).Elem().Interface())
			if err != nil {
				return nil, fmt.Errorf("pointer elem: %w", err)
			}
			dynOpt := DynamicOptional{
				Elem: input,
			}
			if !reflectVal.IsNil() {
				dynOpt.Value, err = dynOpt.Elem.Decoder().DecodeInput(reflectVal.Elem().Interface())
				if err != nil {
					return nil, fmt.Errorf("pointer elem val: %w", err)
				}
				dynOpt.Valid = true
			}
			return dynOpt, nil
		default:
			return nil, fmt.Errorf("cannot convert %T to an Input value", val)
		}
	}
}

type DynamicArrayInput struct {
	Elem   Input
	Values []Input
}

var _ InputDecoder = DynamicArrayInput{}

func (d DynamicArrayInput) resultCallArrayValues() []Input {
	return d.Values
}

func (d DynamicArrayInput) DecodeInput(val any) (Input, error) {
	switch x := val.(type) {
	case []any:
		arr := DynamicArrayInput{
			Elem: d.Elem,
		}
		decoder := d.Elem.Decoder()
		for _, elem := range x {
			decoded, err := decoder.DecodeInput(elem)
			if err != nil {
				return nil, err
			}
			arr.Values = append(arr.Values, decoded)
		}
		return arr, nil
	case string: // default
		var vals []any
		dec := json.NewDecoder(strings.NewReader(x))
		dec.UseNumber()
		if err := dec.Decode(&vals); err != nil {
			return nil, fmt.Errorf("decode %q: %w", x, err)
		}
		return d.DecodeInput(vals)
	default:
		return nil, fmt.Errorf("expected array, got %T", val)
	}
}

var _ Input = DynamicArrayInput{}

func (d DynamicArrayInput) ToLiteral() call.Literal {
	literals := make([]call.Literal, 0, len(d.Values))
	for _, elem := range d.Values {
		literals = append(literals, elem.ToLiteral())
	}
	return call.NewLiteralList(literals...)
}

func (d DynamicArrayInput) Type() *ast.Type {
	return &ast.Type{
		Elem:    d.Elem.Type(),
		NonNull: true,
	}
}

func (d DynamicArrayInput) Decoder() InputDecoder {
	return DynamicArrayInput{
		Elem: d.Elem,
	}
}

var _ Setter = DynamicArrayInput{}

func (d DynamicArrayInput) SetField(val reflect.Value) error {
	if val.Kind() != reflect.Slice {
		return fmt.Errorf("expected slice, got %v", val.Kind())
	}
	val.Set(reflect.MakeSlice(val.Type(), len(d.Values), len(d.Values)))
	for i, elem := range d.Values {
		if err := assign(val.Index(i), elem); err != nil {
			return err
		}
	}
	return nil
}

var _ Enumerable = DynamicArrayInput{}

func (d DynamicArrayInput) Element() Typed {
	return d.Elem
}

func (d DynamicArrayInput) Len() int {
	return len(d.Values)
}

func (d DynamicArrayInput) Nth(i int) (Typed, error) {
	if i < 1 || i > len(d.Values) {
		return nil, fmt.Errorf("index %d out of bounds", i)
	}
	return d.Values[i-1], nil
}

func (d DynamicArrayInput) NthValue(i int, call *ResultCall) (AnyResult, error) {
	t, err := d.Nth(i)
	if err != nil {
		return nil, err
	}
	if call == nil {
		return nil, fmt.Errorf("index %d from %T without call frame", i, d)
	}
	return detachedListItem(call, i, t), nil
}
