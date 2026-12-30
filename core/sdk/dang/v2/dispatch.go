package dangv2

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
	"github.com/zeebo/xxh3"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql/call"
)

// A module's code calls a public function of a handle through the engine, as
// any other caller does: cached by the function's @cache policy, traced, and
// answered as the API answers. Calls through `self` or by bare name (which Dang
// never asks about), calls of private functions, calls on or with a value the
// engine can't name, and calls that take a block or emit effects, which only
// Dang can hand to the caller, run in place.

type dangDispatcher struct {
	conv dangConverter
	// bodies finds the bodies of the module's types, once a call needs them.
	bodies func() map[*dang.Type]dangTypeBody
}

// newDangDispatch dispatches the calls of the functions of conv's module.
func newDangDispatch(ctx context.Context, conv dangConverter) dang.MethodDispatch {
	return (&dangDispatcher{conv: conv, bodies: sync.OnceValue(func() map[*dang.Type]dangTypeBody {
		return collectDangTypeBodies(ctx, conv.env, conv.local)
	})}).dispatch
}

func (d *dangDispatcher) dispatch(receiver *dang.Object, name string, method dang.FunctionValue) (dang.Callable, bool) {
	typ, ok := receiver.Mod.(*dang.Type)
	if !ok || !d.conv.local.contains(typ) || method.BlockParamName != "" || len(method.FnType.Emits()) > 0 {
		return nil, false
	}
	def, ok := d.conv.defs[typ.Named]
	if !ok {
		return nil, false
	}
	field, ok := d.engineField(def, name)
	if !ok {
		return nil, false
	}
	id, ok := dangHandleID(receiver)
	if !ok || !d.survivesEngine(method.FnType.Ret(false)) {
		return nil, false
	}
	return &dangEngineCall{
		dispatcher: d,
		id:         id,
		typ:        typ,
		field:      field,
		local:      dang.BoundMethod{Method: method, Receiver: receiver},
	}, true
}

// survivesEngine reports whether what a function returning a t returns comes
// back from the engine as it was, as can be told from the type. A function
// whose result may not runs in place. The engine has only an object's fields,
// so these may not:
//
//   - an object the module built in a slot of an interface or union type: the
//     fields say nothing of its type
//   - one with a field that holds a function, which can't be stored
//   - one whose type declares a type that reads its fields: it can't be stored
//     once such a field has changed
//   - one of a type declared in another's body, outside an object of the other
//
// A generic type can use a larger instance of itself (`more: Tree[[a]]`), which
// has a larger one still, without end. So its fields are looked at as they are
// declared, never as an instance has them, and what its parameters are given is
// looked at apart, wherever a field holds the parameter. That ends: every type
// looked at is part of t or of a field's declared type, and each is looked at
// once for each type it is found within.
func (d *dangDispatcher) survivesEngine(t hm.Type) bool {
	return (&survival{
		bodies:    d.bodies,
		seen:      map[survivor]bool{},
		instances: map[*dang.Type]bool{},
		declared:  map[*dang.Type]bool{},
		given:     map[hm.TypeVariable][]hm.Type{},
		heldIn:    map[hm.TypeVariable][]*dang.Type{},
	}).check(t, nil)
}

// survival is one run of survivesEngine.
type survival struct {
	bodies func() map[*dang.Type]dangTypeBody
	// seen are the object types looked at, instances the generic ones whose
	// arguments were, and declared the types whose declared fields were.
	seen                map[survivor]bool
	instances, declared map[*dang.Type]bool
	// given are the arguments seen for a generic type's parameter, and heldIn
	// the types with a field that holds the parameter. Each argument is
	// checked in each of the types, whichever is found first.
	given  map[hm.TypeVariable][]hm.Type
	heldIn map[hm.TypeVariable][]*dang.Type
}

// survivor is an object type, and the type it was found within.
type survivor struct {
	typ, around *dang.Type
}

// check reports whether a value of type t survives. around is the type whose
// field, or whose field's elements, are of type t.
func (s *survival) check(t hm.Type, around *dang.Type) bool {
	// A list or map is a *dang.Type too, so what it holds is asked for first.
	if elem, ok := dang.ListElem(t); ok {
		return s.check(elem, around)
	}
	if elem, ok := dang.MapElem(t); ok {
		return s.check(elem, around)
	}
	if holdsFunction(t) {
		return false
	}
	switch t := t.(type) {
	case hm.NonNullType:
		return s.check(t.Type, around)
	case hm.NullableTypeVariable:
		return s.checkVariable(t.TypeVariable, around)
	case hm.TypeVariable:
		return s.checkVariable(t, around)
	case *dang.Type:
		switch t.Kind {
		case dang.InterfaceKind, dang.UnionKind:
			return false
		case dang.ObjectKind:
			return s.checkObject(t, around)
		}
	}
	return true
}

func (s *survival) checkObject(typ, around *dang.Type) bool {
	if s.seen[survivor{typ, around}] {
		return true
	}
	s.seen[survivor{typ, around}] = true
	if typ.Named == "" {
		// A record.
		for _, scheme := range typ.Bindings(dang.PrivateVisibility) {
			if field, _ := scheme.Type(); !s.check(field, around) {
				return false
			}
		}
		return true
	}

	bodies := s.bodies()
	origin := typ.Origin()
	body, own := bodies[origin]
	if !own {
		return true
	}
	if body.readsFields {
		return false
	}
	if body.in != nil {
		for around != nil && around != body.in {
			around = bodies[around].in
		}
		if around == nil {
			return false
		}
	}
	if !s.checkArguments(typ) {
		return false
	}
	if s.declared[origin] {
		return true
	}
	s.declared[origin] = true
	for _, form := range body.forms {
		decl, ok := form.(*dang.FieldDecl)
		if !ok || isMethod(decl) {
			continue
		}
		scheme, found := origin.SchemeOf(decl.Name.Name)
		if !found {
			continue
		}
		if field, _ := scheme.Type(); decl.BlockField || !s.check(field, origin) {
			return false
		}
	}
	return true
}

// checkArguments checks what the instance typ of a generic type gives its
// parameters, in the types known to hold them.
func (s *survival) checkArguments(typ *dang.Type) bool {
	if s.instances[typ] {
		return true
	}
	s.instances[typ] = true
	params := typ.TypeParams()
	for i, arg := range typ.TypeArgs() {
		s.given[params[i]] = append(s.given[params[i]], arg)
		for _, around := range s.heldIn[params[i]] {
			if !s.check(arg, around) {
				return false
			}
		}
	}
	return true
}

// checkVariable checks what is known to be given for the type variable tv,
// which a field of around holds.
func (s *survival) checkVariable(tv hm.TypeVariable, around *dang.Type) bool {
	// One left to inference may have been settled since.
	if settled := hm.ResolveWeak(tv); settled != hm.Type(tv) {
		return s.check(settled, around)
	}
	if slices.Contains(s.heldIn[tv], around) {
		return true
	}
	s.heldIn[tv] = append(s.heldIn[tv], around)
	for _, arg := range s.given[tv] {
		if !s.check(arg, around) {
			return false
		}
	}
	return true
}

// dangEngineField is what the module's API selects to run a function.
type dangEngineField struct {
	// path is the field of the function's object that takes its arguments, and
	// any field to select on that to run it (core.Module.FunctionBodyFields).
	path []string
	// args are the first field's argument names, by the function's.
	args map[string]string
	// workspaces are the function's Workspace arguments, by its names.
	workspaces []string
	returns    *core.TypeDef
}

// engineField finds what runs the public function of def named name in the
// module's source.
func (d *dangDispatcher) engineField(def *core.ObjectTypeDef, name string) (dangEngineField, bool) {
	// A collection's @get is its get field, which refuses a key outside the
	// collection's current selection.
	if members, err := def.CollectionMembers(); err == nil && members != nil && members.Get.OriginalName == name {
		if len(members.Get.Args) != 1 {
			return dangEngineField{}, false
		}
		return dangEngineField{
			path:    []string{"get"},
			args:    map[string]string{members.Get.Args[0].Self().OriginalName: "key"},
			returns: members.Get.ReturnType.Self(),
		}, true
	}
	for _, res := range def.Functions {
		fn := res.Self()
		if fn.OriginalName != name {
			continue
		}
		field := dangEngineField{
			path:    d.conv.module.result.Self().FunctionBodyFields(fn),
			args:    make(map[string]string, len(fn.Args)),
			returns: fn.ReturnType.Self(),
		}
		if authored := fn.AuthoredReturnType.Self(); authored != nil {
			field.returns = authored
		}
		for _, arg := range fn.Args {
			field.args[arg.Self().OriginalName] = arg.Self().Name
			if arg.Self().IsWorkspace() {
				field.workspaces = append(field.workspaces, arg.Self().OriginalName)
			}
		}
		return field, true
	}
	return dangEngineField{}, false
}

// dangEngineCall is a function of an object, called through the engine.
type dangEngineCall struct {
	dispatcher *dangDispatcher
	id         string // the receiver's
	typ        *dang.Type
	field      dangEngineField
	// local runs the function in place.
	local dang.BoundMethod
}

func (c *dangEngineCall) Type() hm.Type            { return c.local.Type() }
func (c *dangEngineCall) String() string           { return c.local.String() }
func (c *dangEngineCall) ParameterNames() []string { return c.local.ParameterNames() }
func (c *dangEngineCall) IsAutoCallable() bool     { return c.local.IsAutoCallable() }

// Call runs the function where it is written, not later: an object it returns
// comes back as an engine object, anything else as its value.
func (c *dangEngineCall) Call(ctx context.Context, scope dang.ValueScope, args map[string]dang.Value) (dang.Value, error) {
	// Where the call runs is settled before any argument is asked for its ID,
	// which can run a query that fails: a call in place may never use it.
	for name, val := range args {
		if _, known := c.field.args[name]; !known || !c.dispatcher.nameable(val) {
			return c.local.Call(ctx, scope, args)
		}
	}
	// The engine fills a Workspace argument a call leaves out from the
	// caller's workspace, which it refuses to do for a module's own call: such
	// a call runs in place, where the argument is null.
	for _, name := range c.field.workspaces {
		if _, given := args[name]; !given {
			return c.local.Call(ctx, scope, args)
		}
	}
	inputs := make(map[string]any, len(args))
	for _, name := range slices.Sorted(maps.Keys(args)) {
		input, err := c.dispatcher.input(ctx, args[name])
		if err != nil {
			return nil, fmt.Errorf("argument %s: %w", name, err)
		}
		inputs[c.field.args[name]] = input
	}

	receiver, err := c.dispatcher.conv.convertObjectID(ctx, c.id, c.typ)
	if err != nil {
		return nil, err
	}
	node, ok := receiver.(dang.GraphQLValue)
	if !ok {
		return nil, fmt.Errorf("call %s: unexpected receiver %T", c.field.path[0], receiver)
	}
	query := node.QueryChain.Select(c.field.path[0])
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		query = query.Arg(name, inputs[name])
	}
	for _, field := range c.field.path[1:] {
		query = query.Select(field)
	}
	if leafKind(c.field.returns) == core.TypeDefKindObject {
		query = query.Select("id")
	}
	var raw any
	if err := query.Bind(&raw).Client(node.Client).Execute(ctx); err != nil {
		return nil, fmt.Errorf("executing GraphQL query for %s.%s: %w", node.TypeName, strings.Join(c.field.path, "."), err)
	}
	return c.dispatcher.result(ctx, c.field.returns, c.local.Method.FnType.Ret(false), raw)
}

// leafKind is the kind of what a type holds below its lists, with an interface
// counted as an object.
func leafKind(def *core.TypeDef) core.TypeDefKind {
	for def.Kind == core.TypeDefKindList && def.AsList.Valid {
		def = def.AsList.Value.Self().ElementTypeDef.Self()
	}
	if def.Kind == core.TypeDefKindInterface {
		return core.TypeDefKindObject
	}
	return def.Kind
}

// dangEnumInput is an enum value as a query argument, written as a name rather
// than a string.
type dangEnumInput string

func (dangEnumInput) IsEnum()         {}
func (e dangEnumInput) Name() string  { return string(e) }
func (e dangEnumInput) Value() string { return string(e) }

// nameable reports whether the engine can be given val, without asking it
// anything.
func (d *dangDispatcher) nameable(val dang.Value) bool {
	switch v := val.(type) {
	case dang.NullValue, dang.StringValue, dang.IntValue, dang.FloatValue,
		dang.BoolValue, dang.EnumValue, dang.ScalarValue:
		return true
	case dang.ListValue:
		for _, elem := range v.Elements {
			if !d.nameable(elem) {
				return false
			}
		}
		return true
	case dang.GraphQLValue:
		// Dang refuses an unread engine list, which has no ID, where a
		// function wants a list.
		return true
	case *dang.Object:
		if typ, ok := v.Mod.(*dang.Type); !ok || !d.conv.local.contains(typ) {
			return false
		}
		_, ok := dangHandleID(v)
		return ok
	default:
		return false
	}
}

// input is val, which is nameable, as a query argument.
func (d *dangDispatcher) input(ctx context.Context, val dang.Value) (any, error) {
	switch v := val.(type) {
	case dang.NullValue:
		return nil, nil
	case dang.StringValue:
		return v.Val, nil
	case dang.IntValue:
		return v.Val, nil
	case dang.FloatValue:
		return v.Val, nil
	case dang.BoolValue:
		return v.Val, nil
	case dang.EnumValue:
		return dangEnumInput(v.Val), nil
	case dang.ScalarValue:
		if v.Encoded {
			// A scalar that isn't a string goes back as the JSON it came as.
			dec := json.NewDecoder(strings.NewReader(v.Val))
			dec.UseNumber()
			var raw any
			if err := dec.Decode(&raw); err != nil {
				return nil, fmt.Errorf("decode %s: %w", v.ScalarType, err)
			}
			return raw, nil
		}
		return v.Val, nil
	case dang.ListValue:
		items := make([]any, len(v.Elements))
		for i, elem := range v.Elements {
			item, err := d.input(ctx, elem)
			if err != nil {
				return nil, err
			}
			items[i] = item
		}
		return items, nil
	case dang.GraphQLValue:
		return v.ID(ctx)
	case *dang.Object:
		id, ok := dangHandleID(v)
		if !ok {
			return nil, fmt.Errorf("%s has no ID", v.Mod)
		}
		return id, nil
	default:
		return nil, fmt.Errorf("unexpected argument %T", val)
	}
}

// result is what a function of type def returned, as a value of its declared
// type t.
func (d *dangDispatcher) result(ctx context.Context, def *core.TypeDef, t hm.Type, raw any) (dang.Value, error) {
	if raw == nil || def.Kind == core.TypeDefKindVoid {
		return dang.NullValue{}, nil
	}
	if nonNull, ok := t.(hm.NonNullType); ok {
		t = nonNull.Type
	}
	switch def.Kind {
	case core.TypeDefKindList:
		items, ok := raw.([]any)
		elemType, isList := dang.ListElem(t)
		if !ok || !isList || !def.AsList.Valid {
			return nil, fmt.Errorf("expected a list of %s, got %T", t, raw)
		}
		list := dang.ListValue{ElemType: elemType, Elements: make([]dang.Value, len(items))}
		elem := def.AsList.Value.Self().ElementTypeDef.Self()
		for i, item := range items {
			val, err := d.result(ctx, elem, elemType, item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			list.Elements[i] = val
		}
		return list, nil
	case core.TypeDefKindObject, core.TypeDefKindInterface:
		// A single object's ID is selected itself; a list's are in objects.
		if fields, ok := raw.(map[string]any); ok {
			raw = fields["id"]
		}
		id, ok := raw.(string)
		typ, isType := t.(*dang.Type)
		if !ok || !isType {
			return nil, fmt.Errorf("expected the ID of a %s, got %T", t, raw)
		}
		return d.object(ctx, id, typ)
	case core.TypeDefKindFloat:
		if number, ok := raw.(json.Number); ok {
			f, err := number.Float64()
			if err != nil {
				return nil, err
			}
			return dang.FloatValue{Val: f}, nil
		}
	}
	in := receivedInterner{objects: map[xxh3.Uint128][]*receivedObject{}}
	interned, _ := in.intern(raw)
	conv := d.conv
	conv.objects = map[receivedObjectKey]dang.Value{}
	return conv.convert(ctx, interned, t)
}

// object is the object of declared type typ that id names.
func (d *dangDispatcher) object(ctx context.Context, encodedID string, typ *dang.Type) (dang.Value, error) {
	conv := d.conv
	conv.objects = map[receivedObjectKey]dang.Value{}
	if typ.Kind == dang.InterfaceKind || typ.Kind == dang.UnionKind {
		// An object of one of the module's own types is that object, as when
		// the function runs in place.
		var id call.ID
		if err := id.Decode(encodedID); err != nil {
			return nil, err
		}
		receiver, err := conv.convertObjectID(ctx, encodedID, typ)
		if err != nil {
			return nil, err
		}
		if gql, ok := receiver.(dang.GraphQLValue); ok {
			if concrete := conv.localTypeNamed(gql, id.Type().NamedType()); concrete != nil {
				return conv.convertHandle(ctx, encodedID, concrete)
			}
		}
		return receiver, nil
	}
	if conv.local.contains(typ) {
		return conv.convertHandle(ctx, encodedID, typ)
	}
	return conv.convertObjectID(ctx, encodedID, typ)
}

// localTypeNamed is the module's own object type that the schema of gql names
// schemaName, if any.
func (c dangConverter) localTypeNamed(gql dang.GraphQLValue, schemaName string) *dang.Type {
	for typ := range c.local.modules {
		if typ.Kind == dang.ObjectKind && c.schemaTypeName(gql.Schema, typ) == schemaName {
			return typ
		}
	}
	return nil
}
