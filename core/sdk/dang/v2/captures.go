package dangv2

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
)

// Code in a type's body, outside its methods, belongs to the object it was
// evaluated for: a field's default, a default block, and the types declared
// there with all their methods. It reads the fields as that object was made
// with, whatever is written to them later. The engine stores an object as its
// fields' values now, and rebuilding it evaluates the body over those. So the
// SDK has to know which fields such code reads.

// freeNames are the names node reads from the scope around it, at any depth.
// Where Dang's scoping can't be told from the node alone, a name counts as
// free, so that nothing node reads is left out.
func freeNames(node dang.Node) []string {
	free := map[string]bool{}
	addFreeNames(free, node, nil)
	return slices.Sorted(maps.Keys(free))
}

func addFreeNames(free map[string]bool, node dang.Node, bound map[string]bool) {
	with := func(names ...string) map[string]bool {
		inner := maps.Clone(bound)
		if inner == nil {
			inner = map[string]bool{}
		}
		for _, name := range names {
			inner[name] = true
		}
		return inner
	}
	// function adds what a function reads: a default sees the parameters
	// before it.
	function := func(args []*dang.FieldDecl, block *dang.FieldDecl, body dang.Node, bound map[string]bool) {
		inner := maps.Clone(bound)
		for _, param := range append(slices.Clip(args), block) {
			if param == nil {
				continue
			}
			if param.Value != nil {
				addFreeNames(free, param.Value, inner)
			}
			inner[param.Name.Name] = true
		}
		addFreeNames(free, body, inner)
	}
	clauses := func(clauses []*dang.CaseClause) {
		for _, clause := range clauses {
			if clause.Value != nil {
				addFreeNames(free, clause.Value, bound)
			}
			inner := bound
			if clause.Binding != "" {
				inner = with(clause.Binding)
			}
			addFreeNames(free, clause.Expr, inner)
		}
	}

	node.Walk(func(node dang.Node) bool {
		switch n := node.(type) {
		case *dang.Symbol:
			if !bound[n.Name] {
				free[n.Name] = true
			}
		case *dang.FragmentSpread:
			if !bound[n.Name.Name] {
				free[n.Name.Name] = true
			}
		case *dang.FunDecl:
			function(n.Args, n.BlockParam, n.FunctionBase.Body, with())
			return false
		case *dang.BlockArg:
			function(n.Args, nil, n.BodyNode, with())
			return false
		case *dang.Block:
			// Forms run in order: one reads the names declared before it.
			inner := with()
			for _, form := range n.Forms {
				addFreeNames(free, form, inner)
				for _, name := range form.DeclaredSymbols() {
					inner[name] = true
				}
			}
			return false
		case *dang.ObjectDecl:
			// The members see each other in any order.
			members := with(declaredNames(n.Value.Forms)...)
			for _, form := range n.Value.Forms {
				switch form := form.(type) {
				case *dang.NewConstructorDecl:
					function(form.Args, form.BlockParam, form.BodyBlock, members)
				case *dang.SelfBlockDecl:
					// Statics see each other, and no object's fields.
					if form.BodyBlock == nil {
						continue
					}
					statics := with(declaredNames(form.BodyBlock.Forms)...)
					for _, static := range form.BodyBlock.Forms {
						addFreeNames(free, static, statics)
					}
				default:
					addFreeNames(free, form, members)
				}
			}
			return false
		case *dang.Case:
			addFreeNames(free, n.Expr, bound)
			clauses(n.Clauses)
			return false
		case *dang.HandleExpr:
			addFreeNames(free, n.Operand, bound)
			clauses(n.Clauses)
			return false
		case *dang.RescueExpr:
			addFreeNames(free, n.Operand, bound)
			if n.Fallback != nil {
				addFreeNames(free, n.Fallback, bound)
			}
			clauses(n.Clauses)
			return false
		}
		return true
	})
}

func declaredNames(forms []dang.Node) []string {
	var names []string
	for _, form := range forms {
		names = append(names, form.DeclaredSymbols()...)
	}
	return names
}

// declaresName reports whether one of forms declares name.
func declaresName(forms []dang.Node, name string) bool {
	return slices.Contains(declaredNames(forms), name)
}

// uncoerced looks through the Coerce that inference wraps a value in.
func uncoerced(node dang.Node) dang.Node {
	for {
		coerce, ok := node.(*dang.Coerce)
		if !ok {
			return node
		}
		node = coerce.Expr
	}
}

func isMethod(decl *dang.FieldDecl) bool {
	_, ok := uncoerced(decl.Value).(*dang.FunDecl)
	return ok
}

// objectWrites tells what was written to an object since it was made. A write
// leaves the object as it was made at the root, below what was written.
type objectWrites struct {
	root   *dang.Object
	writes []*dang.Object // latest first
}

func writesTo(obj *dang.Object) objectWrites {
	w := objectWrites{root: obj}
	for w.root.Parent != nil && w.root.Parent.Mod == w.root.Mod {
		w.writes = append(w.writes, w.root)
		w.root = w.root.Parent
	}
	return w
}

// written is the value last written to field name, if any was.
func (w objectWrites) written(name string) (dang.Value, bool) {
	for _, write := range w.writes {
		if val, ok := write.LookupLocal(name); ok {
			return val, true
		}
	}
	return nil, false
}

// changed reports whether field name isn't what the object was made with.
func (w objectWrites) changed(name string) bool {
	now, ok := w.written(name)
	if !ok {
		return false
	}
	made, ok := w.root.LookupLocal(name)
	return !ok || !sameValue(made, now)
}

// sameValue reports whether a and b are certain to answer alike: the same
// data, or the same object.
func sameValue(a, b dang.Value) bool {
	switch a := a.(type) {
	case dang.NullValue, dang.StringValue, dang.IntValue, dang.FloatValue, dang.BoolValue, dang.EnumValue, dang.ScalarValue:
		return a == b
	case dang.ListValue:
		b, ok := b.(dang.ListValue)
		return ok && slices.EqualFunc(a.Elements, b.Elements, sameValue)
	case dang.MapValue:
		b, ok := b.(dang.MapValue)
		return ok && slices.Equal(a.Keys, b.Keys) && maps.EqualFunc(a.Entries, b.Entries, sameValue)
	case dang.GraphQLValue:
		b, ok := b.(dang.GraphQLValue)
		return ok && a.QueryChain == b.QueryChain
	case *dang.Object:
		b, ok := b.(*dang.Object)
		return ok && a == b
	}
	return false
}

// checkTypesUnchanged reports an error if a type declared in the body of an
// object's type reads a field that has changed since the object was made: its
// objects read what the field was, those there are and those yet to be made,
// where a rebuilt object's would read what it is now.
func checkTypesUnchanged(types []dang.Node, writes objectWrites) error {
	if len(writes.writes) == 0 {
		return nil
	}
	for _, decl := range types {
		for _, name := range freeNames(decl) {
			if writes.changed(name) {
				return fmt.Errorf("%s, declared in its body, reads %q, which has changed since the object was made, so the engine cannot store it", decl.DeclaredSymbols()[0], name)
			}
		}
	}
	return nil
}

// checkOwner reports an error if obj, whose type is declared in the body of
// another's, was made by an object other than the one it is now in, and would
// answer differently rebuilt there: its methods read a field that differs
// between the two.
func checkOwner(ctx context.Context, obj *dang.Object, constructor *dang.ConstructorFunction, in *enclosingObject) error {
	typ, ok := obj.Mod.(*dang.Type)
	if !ok || in == nil {
		return nil
	}
	made := constructorOf(obj, typ)
	if made == nil || made == constructor {
		return nil
	}

	// scope is an object around obj, and its counterpart around the
	// constructor that made obj.
	type scope struct {
		in    *enclosingObject
		owner *dang.Object
	}
	type declaration struct {
		scope int
		name  string
	}
	var scopes []scope
	for made != nil && in != nil {
		self, _ := made.Closure.Self()
		owner, ok := self.(*dang.Object)
		if !ok {
			break
		}
		scopes = append(scopes, scope{in, owner})
		ownerType, ok := owner.Mod.(*dang.Type)
		if !ok {
			break
		}
		made, _ = boundConstructor(made.Closure, ownerType)
		in = in.outer
	}

	// What obj's type reads, the types it uses read for it.
	pending := []declaration{{0, typ.Origin().Named}}
	seen := map[declaration]bool{}
	for len(pending) > 0 {
		next := pending[0]
		pending = pending[1:]
		if seen[next] || next.scope >= len(scopes) {
			continue
		}
		seen[next] = true
		for _, decl := range scopes[next.scope].in.types {
			if !slices.Contains(decl.DeclaredSymbols(), next.name) {
				continue
			}
			for _, name := range freeNames(decl) {
				for i := next.scope; i < len(scopes); i++ {
					s := scopes[i]
					if declaresName(s.in.types, name) {
						pending = append(pending, declaration{i, name})
						break
					}
					if _, isField := s.in.obj.Mod.LocalSchemeOf(name); !isField {
						continue
					}
					here, _, err := s.in.obj.Lookup(ctx, name)
					if err != nil {
						return err
					}
					there, _, err := s.owner.Lookup(ctx, name)
					if err != nil {
						return err
					}
					if !sameValue(here, there) {
						return fmt.Errorf("it belongs to another %s, whose %q its methods read, so the engine cannot store it here", s.in.obj.Mod, name)
					}
					break
				}
			}
		}
	}
	return nil
}

// constructorOf finds the constructor that made obj, of type typ, in the
// scope of one of its methods. An object with none reads nothing.
func constructorOf(obj *dang.Object, typ *dang.Type) *dang.ConstructorFunction {
	for _, kv := range obj.Bindings(dang.PrivateVisibility) {
		if fn, ok := kv.Value.(dang.FunctionValue); ok && fn.Closure != nil {
			if constructor, ok := boundConstructor(fn.Closure, typ); ok {
				return constructor
			}
		}
	}
	return nil
}

// dangTypeBody is the body of one of a module's own types.
type dangTypeBody struct {
	forms []dang.Node
	// in is the type whose body declares it, or nil at the top level.
	in *dang.Type
	// readsFields is whether a type declared in the body reads a field of it.
	readsFields bool
}

// collectDangTypeBodies finds the bodies of the module's object types, at the
// top level of env and in each other's bodies.
func collectDangTypeBodies(ctx context.Context, env dang.ValueScope, local dangLocalTypes) map[*dang.Type]dangTypeBody {
	bodies := map[*dang.Type]dangTypeBody{}
	var add func(typ, in *dang.Type, forms []dang.Node)
	add = func(typ, in *dang.Type, forms []dang.Node) {
		types, members := splitTypeDeclarations(forms)
		body := dangTypeBody{forms: forms, in: in}
		for _, decl := range types {
			body.readsFields = body.readsFields || slices.ContainsFunc(freeNames(decl), func(name string) bool {
				return declaresName(members, name)
			})
			if nested, ok := decl.(*dang.ObjectDecl); ok && nested.Inferred != nil {
				add(nested.Inferred, typ, nested.Value.Forms)
			}
		}
		bodies[typ] = body
	}
	for typ := range local.modules {
		if typ.Kind != dang.ObjectKind {
			continue
		}
		if constructor, err := dangConstructor(ctx, env, typ); err == nil && constructor != nil {
			add(typ, nil, constructor.ObjectBodyForms)
		}
	}
	return bodies
}

// holdsFunction reports whether a field of type t, not a method, holds a
// function.
func holdsFunction(t hm.Type) bool {
	switch t.(type) {
	case *hm.FunctionType, hm.NullableFunctionType:
		return true
	}
	return false
}
