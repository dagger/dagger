package dagql

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"weak"

	"github.com/iancoleman/strcase"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/wcprof"
)

// Class is a class of Object types.
//
// The class is defined by a set of fields, which are installed into the class
// dynamically at runtime.
type Class[T Typed] struct {
	inner   T
	idable  bool
	fields  map[string][]*Field[T]
	fieldsL *sync.RWMutex

	// Shared across value copies, like fields; cloned when the class is forked.
	fieldOrder *[]string
	view       ViewFilter

	// interfaces records the interfaces this class implements.
	// Uses a map (reference type) so it's shared across value copies of Class.
	interfaces map[string]*Interface

	// server is the server whose schema cache must be invalidated when the
	// class changes. It is weak because classes outlive their server: they are
	// carried by object results, which may stay cached long after a per-client
	// fork is gone, and a strong reference would keep the whole server alive.
	server weak.Pointer[Server]

	// The inner type sourceMap directive so additional type
	// registered by the engine can store also store its origin.
	sourceMap *ast.Directive
}

var _ ObjectType = Class[Typed]{}

// InterfaceImplementor is implemented by object types that can declare
// interface conformance. Class[T] satisfies this interface.
type InterfaceImplementor interface {
	ImplementInterface(iface *Interface)
	// ImplementInterfaceUnchecked declares interface conformance without
	// performing dagql's structural Satisfies check. This is used when a
	// higher-level layer (e.g. core's IsSubtypeOf) has already validated
	// conformance with richer semantics (covariance, contravariance, etc.).
	ImplementInterfaceUnchecked(iface *Interface)
}

var _ InterfaceImplementor = Class[Typed]{}

// ImplementInterface is the same as Implements but satisfies the
// InterfaceImplementor interface for use via the ObjectType interface.
func (class Class[T]) ImplementInterface(iface *Interface) {
	class.Implements(iface)
}

// ImplementInterfaceUnchecked declares interface conformance without performing
// the dagql structural Satisfies check. Use this when a higher-level type system
// (e.g. core's IsSubtypeOf) has already validated conformance.
func (class Class[T]) ImplementInterfaceUnchecked(iface *Interface) {
	class.fieldsL.Lock()
	class.interfaces[iface.TypeName()] = iface
	class.fieldsL.Unlock()
	iface.addImplementor(class.TypeName())
	class.invalidateSchemaCache()
}

type ClassOpts[T Typed] struct {
	// NoIDs disables the default "id" field and disables the IDType method.
	NoIDs bool

	// Typed contains the Typed value whose Type() determines the class's type.
	//
	// In the simple case, we can just use a zero-value, but it is also allowed
	// to use a dynamic Typed value.
	Typed T

	// The inner type sourceMap directive so additional type
	// registered by the engine can store also store its origin.
	SourceMap *ast.Directive

	// View limits the object type and its generated ID/load fields to a schema view.
	View ViewFilter
}

// NewClass returns a new empty class for a given type.
func NewClass[T Typed](srv *Server, opts_ ...ClassOpts[T]) Class[T] {
	var opts ClassOpts[T]

	for _, o := range opts_ {
		if o.NoIDs {
			opts.NoIDs = true
		}

		if any(o.Typed) != nil {
			opts.Typed = o.Typed
		}

		if o.SourceMap != nil {
			opts.SourceMap = o.SourceMap
		}

		if o.View != nil {
			opts.View = o.View
		}
	}

	class := Class[T]{
		inner:      opts.Typed,
		fields:     map[string][]*Field[T]{},
		fieldsL:    new(sync.RWMutex),
		fieldOrder: new([]string),
		interfaces: map[string]*Interface{},
		sourceMap:  opts.SourceMap,
		view:       opts.View,
		server:     srv.self,
	}
	if !opts.NoIDs {
		class.Install(Field[T]{
			Spec: &FieldSpec{
				Name:        "id",
				Description: fmt.Sprintf("A unique identifier for this %s.", class.TypeName()),
				Type:        AnyID{},
				Args: NewInputSpecs(InputSpec{
					Name:        "recipe",
					Description: "Return the canonical recipe-form ID instead of the default runtime handle ID.",
					Type:        Boolean(false),
					Default:     Boolean(false),
					Internal:    true,
				}),
				DoNotCache: "IDs describe the current attached result; cache hits could return stale runtime handles for an equivalent object.",
				// the handle's ID is the result it names, and a recipe is not
				ReadMetadata: ReadMetadata{HandleIdentity: true},
			},
			Func: func(ctx context.Context, self ObjectResult[T], args map[string]Input, _ call.View) (AnyResult, error) {
				recipe, _ := args["recipe"].(Boolean)
				recipeExplicit := false
				if call := CurrentCall(ctx); call != nil {
					for _, arg := range call.Args {
						if arg != nil && arg.Name == "recipe" {
							recipeExplicit = true
							break
						}
					}
				}
				if !recipeExplicit {
					if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil {
						recipe = Boolean(clientMetadata.UseRecipeIDsByDefault)
					}
				}

				var (
					selfID *call.ID
					err    error
				)
				if bool(recipe) {
					selfID, err = self.RecipeID(ctx)
				} else {
					selfID, err = self.ID()
				}
				if err != nil {
					return nil, err
				}
				return NewResultForCurrentCall(ctx, NewAnyID(selfID))
			},
		})
		class.idable = true
	}
	return class
}

func (class Class[T]) ForkObjectType(srv *Server) (ObjectType, error) {
	class.fieldsL.RLock()
	defer class.fieldsL.RUnlock()

	forked := class
	forked.fields = maps.Clone(forked.fields)
	order := slices.Clone(*class.fieldOrder)
	forked.fieldOrder = &order
	forked.interfaces = maps.Clone(class.interfaces)
	forked.fieldsL = new(sync.RWMutex)
	forked.server = srv.self
	return forked, nil
}

// invalidateSchemaCache invalidates the class's server's schema cache. If the
// server has been collected, nothing can read its schema cache anymore, so
// there is nothing to invalidate.
func (class Class[T]) invalidateSchemaCache() {
	if srv := class.server.Value(); srv != nil {
		srv.invalidateSchemaCache()
	}
}

// weakServer returns the server the class belongs to, without keeping it alive.
func (class Class[T]) weakServer() weak.Pointer[Server] {
	return class.server
}

func (class Class[T]) Typed() Typed {
	return class.inner
}

func (class Class[T]) IDType() (IDType, bool) {
	if class.idable {
		return ID[T]{inner: class.inner, sourceMap: class.sourceMap}, true
	} else {
		return nil, false
	}
}

func (class Class[T]) View(view ViewFilter) Class[T] {
	class.view = view
	return class
}

func (class Class[T]) ViewFilter() ViewFilter {
	return class.view
}

func (class Class[T]) Field(name string, view call.View) (Field[T], bool) {
	class.fieldsL.RLock()
	defer class.fieldsL.RUnlock()
	return class.fieldLocked(name, view)
}

func (class Class[T]) FieldSpec(name string, view call.View) (FieldSpec, bool) {
	field, ok := class.Field(name, view)
	if !ok {
		return FieldSpec{}, false
	}
	return *field.Spec, true
}

func (class Class[T]) FieldSpecs(view call.View) []FieldSpec {
	class.fieldsL.Lock()
	defer class.fieldsL.Unlock()
	var specs []FieldSpec
	for _, name := range *class.fieldOrder {
		if field, ok := class.fieldLocked(name, view); ok {
			specs = append(specs, *field.Spec)
		}
	}
	return specs
}

func (class Class[T]) fieldLocked(name string, view call.View) (Field[T], bool) {
	fields, ok := class.fields[name]
	if !ok {
		return Field[T]{}, false
	}
	for i := len(fields) - 1; i >= 0; i-- {
		// iterate backwards to allow last-defined field to have precedence
		field := fields[i]

		if field.Spec.ViewFilter == nil {
			return *field, true
		}
		if field.Spec.ViewFilter.Contains(view) {
			return *field, true
		}
	}
	return Field[T]{}, false
}

func (class Class[T]) Install(fields ...Field[T]) {
	class.fieldsL.Lock()
	defer class.fieldsL.Unlock()
	for _, field := range fields {
		if field.Spec.extend {
			fields := class.fields[field.Spec.Name]
			if len(fields) == 0 {
				panic(fmt.Sprintf("field %q cannot be extended, as it has not been defined", field.Spec.Name))
			}
			oldSpec := *field.Spec
			newSpec := *fields[len(fields)-1].Spec

			field.Spec = &newSpec
			// a little hacky, but preserve a couple values
			field.Spec.Type = oldSpec.Type
			field.Spec.ViewFilter = oldSpec.ViewFilter
			// The declaration is of the resolver, and an extension brings
			// its own.
			field.Spec.FollowsFromInputs = oldSpec.FollowsFromInputs
			field.Spec.FollowsWithdrawn = oldSpec.FollowsWithdrawn
		}
		field.Spec.noteMarkedArgs()

		for _, other := range class.fields[field.Spec.Name] {
			if field.Spec.ViewFilter == nil && other.Spec.ViewFilter != nil {
				panic(fmt.Sprintf("field %q cannot be added to the global view, it already has a view", field.Spec.Name))
			}
			if field.Spec.ViewFilter != nil && other.Spec.ViewFilter == nil {
				panic(fmt.Sprintf("field %q cannot be added with a view, it's already in the global view", field.Spec.Name))
			}
		}

		if _, exists := class.fields[field.Spec.Name]; !exists {
			*class.fieldOrder = append(*class.fieldOrder, field.Spec.Name)
		}
		class.fields[field.Spec.Name] = append(slices.Clip(class.fields[field.Spec.Name]), &field)
	}
	class.invalidateSchemaCache()
}

var _ ObjectType = Class[Typed]{}

func (class Class[T]) TypeName() string {
	return class.inner.Type().Name()
}

// Implements declares that this class implements the given interface.
//
// It verifies that the class structurally satisfies the interface (has all
// required fields with compatible types). If not, it panics — this is a
// programming error, like a bad field type.
//
// The check uses the empty view ("") which sees all global fields.
func (class Class[T]) Implements(iface *Interface) {
	if !iface.Satisfies(class, "") {
		panic(fmt.Sprintf("type %s does not satisfy interface %s", class.TypeName(), iface.TypeName()))
	}
	class.fieldsL.Lock()
	class.interfaces[iface.TypeName()] = iface
	class.fieldsL.Unlock()
	iface.addImplementor(class.TypeName())
	class.invalidateSchemaCache()
}

// Interfaces returns the interfaces this class implements.
func (class Class[T]) Interfaces() []*Interface {
	class.fieldsL.Lock()
	defer class.fieldsL.Unlock()
	result := make([]*Interface, 0, len(class.interfaces))
	for _, iface := range class.interfaces {
		result = append(result, iface)
	}
	return result
}

func (class Class[T]) Extend(spec FieldSpec, fun FieldFunc) {
	spec.noteMarkedArgs()
	class.fieldsL.Lock()
	f := &Field[T]{
		Spec: &spec,
		Func: func(ctx context.Context, self ObjectResult[T], args map[string]Input, view call.View) (AnyResult, error) {
			return fun(ctx, self, args)
		},
	}
	if _, exists := class.fields[spec.Name]; !exists {
		*class.fieldOrder = append(*class.fieldOrder, spec.Name)
	}
	class.fields[spec.Name] = append(slices.Clip(class.fields[spec.Name]), f)
	class.fieldsL.Unlock()

	// Invalidate cache after releasing the lock to avoid Class[...].fieldsL and
	// *Server.schemaLock deadlock if the schema is concurrently introspected and
	// updated (via Extend)
	class.invalidateSchemaCache()
}

// TypeDefinition returns the schema definition of the class.
//
// The definition is derived from the type name, description, and fields. The
// type may implement Definitive or Descriptive to provide more information.
//
// Each currently defined field is installed on the returned definition.
func (class Class[T]) TypeDefinition(view call.View) *ast.Definition {
	class.fieldsL.RLock()
	defer class.fieldsL.RUnlock()
	var val any = class.inner
	var def *ast.Definition
	if isType, ok := val.(Definitive); ok {
		def = isType.TypeDefinition(view)
	} else {
		def = &ast.Definition{
			Kind: ast.Object,
			Name: class.inner.Type().Name(),
		}
	}
	if isType, ok := val.(Descriptive); ok {
		def.Description = isType.TypeDescription()
	}
	for _, name := range *class.fieldOrder {
		if field, ok := class.fieldLocked(name, view); ok {
			def.Fields = append(def.Fields, field.FieldDefinition(view))
		}
	}
	// Populate interface names on the definition.
	for name, iface := range class.interfaces {
		if !typeVisibleInView(iface, view) {
			continue
		}
		// Structural conformance may have been inferred in a newer view.
		// Do not advertise an interface whose required fields are hidden here.
		if slices.ContainsFunc(iface.FieldSpecs(view), func(spec FieldSpec) bool {
			return def.Fields.ForName(spec.Name) == nil
		}) {
			continue
		}
		def.Interfaces = append(def.Interfaces, name)
	}
	sort.Strings(def.Interfaces)
	return def
}

// ParseField parses a field selection into a Selector and return type.
func (class Class[T]) ParseField(ctx context.Context, view call.View, astField *ast.Field, vars map[string]any) (Selector, *ast.Type, error) {
	field, ok := class.Field(astField.Name, view)
	if !ok {
		return Selector{}, nil, fmt.Errorf("%s has no such field: %q", class.TypeName(), astField.Name)
	}
	args := make([]NamedInput, len(astField.Arguments))
	for i, arg := range astField.Arguments {
		argSpec, ok := field.Spec.Args.Input(arg.Name, view)
		if !ok {
			return Selector{}, nil, fmt.Errorf("%s.%s has no such argument: %q", class.TypeName(), field.Spec.Name, arg.Name)
		}

		if argSpec.Internal {
			return Selector{}, nil, fmt.Errorf("cannot use internal argument %q in selector for %s.%s", arg.Name, class.TypeName(), field.Spec.Name)
		}

		val, err := arg.Value.Value(vars)
		if err != nil {
			return Selector{}, nil, err
		}
		input, err := argSpec.Type.Decoder().DecodeInput(val)
		if err != nil {
			return Selector{}, nil, fmt.Errorf("init arg %q value as %T (%s) using %T: %w", arg.Name, argSpec.Type, argSpec.Type.Type(), argSpec.Type.Decoder(), err)
		}
		args[i] = NamedInput{
			Name:  arg.Name,
			Value: input,
		}
	}
	if field.Spec.ViewFilter == nil {
		// fields in the global view shouldn't attach the current view to the
		// selector (since they're global from all perspectives)
		view = ""
	}
	return Selector{
		Field: astField.Name,
		Args:  args,
		View:  view,
	}, field.Spec.Type.Type(), nil
}

// New returns a new instance of the class.
func (class Class[T]) New(val AnyResult) (AnyObjectResult, error) {
	if objResult, ok := val.(ObjectResult[T]); ok {
		// T alone does not identify the schema: two revisions of a module
		// share the same Go value type. Honor the explicitly requested class on
		// this wrapper even when the value is already wrapped as an object; the
		// shared result keeps the class it was first observed with.
		objResult.class = class
		return objResult, nil
	}
	if inst, ok := val.(Result[T]); ok {
		inst.shared.setObjClass(class)
		return ObjectResult[T]{
			Result: inst,
			class:  class,
		}, nil
	}
	if inst, ok := val.(Result[Typed]); ok {
		if _, ok := UnwrapAs[T](inst.Self()); !ok {
			if derefCapable, ok := any(inst).(interface{ withDerefViewAny() AnyResult }); ok {
				if shared := inst.cacheSharedResult(); shared != nil && shared.self != nil {
					if inner, valid := derefTyped(shared.self); valid {
						if _, ok := UnwrapAs[T](inner); ok {
							derefVal := derefCapable.withDerefViewAny()
							if derefInst, ok := derefVal.(Result[Typed]); ok {
								derefInst.shared.setObjClass(class)
								return ObjectResult[T]{
									Result: Result[T](derefInst),
									class:  class,
								}, nil
							}
						}
					}
				}
			}
			return nil, fmt.Errorf("cannot instantiate %T with %T", class, val)
		}
		inst.shared.setObjClass(class)
		return ObjectResult[T]{
			Result: Result[T](inst),
			class:  class,
		}, nil
	}

	if _, ok := UnwrapAs[T](val); !ok {
		return nil, fmt.Errorf("cannot instantiate %T with %T", class, val)
	}
	shared := val.cacheSharedResult()
	if shared == nil {
		return nil, fmt.Errorf("cannot instantiate %T with %T: missing shared result", class, val)
	}
	shared.setObjClass(class)

	return ObjectResult[T]{
		Result: Result[T]{
			shared:   shared,
			hitCache: val.HitCache(),
		},
		class: class,
	}, nil
}

func NoopDone(res AnyResult, cached bool, rerr *error) {}

// FieldModuleProvider supplies the module provenance for one call to a field.
// It runs while the call is prepared, with the calling context and the server
// the selection was made through, and returns a result-backed module reference
// that is valid in the calling session.
//
// Contract: a schema can outlive the session that installed it, so the provider
// must not capture that session or any result only that session owns. It may
// rely only on results the field's holder keeps alive (for module classes, the
// operational module that every cached module object and tool binding owns
// explicitly) and on results it acquires in the calling session.
type FieldModuleProvider func(ctx context.Context, srv *Server) (*ResultCallModule, error)

func (spec *FieldSpec) resolveModule(ctx context.Context, srv *Server) (*ResultCallModule, error) {
	if spec.ModuleProvider == nil {
		return spec.Module.clone(), nil
	}
	module, err := spec.ModuleProvider(ctx, srv)
	if err != nil {
		return nil, err
	}
	if module == nil || module.ResultRef == nil {
		return nil, fmt.Errorf("module provider returned no result reference")
	}
	return module, nil
}

// Select calls the field on the instance specified by the selector
func (r ObjectResult[T]) Select(ctx context.Context, s *Server, sel Selector) (AnyResult, error) {
	ctx = resultScopeFromReceiver(ctx, r)
	scoped, err := scopeObject(ctx, s, r)
	if err != nil {
		return nil, err
	}
	r = scoped.(ObjectResult[T])
	r, preselectResult, err := r.preselect(ctx, s, sel)
	if err != nil {
		return nil, err
	}
	result, err := r.call(ctx, s, preselectResult.request, preselectResult.inputArgs)
	if err != nil {
		return nil, err
	}
	if object, ok := result.(AnyObjectResult); ok {
		return scopeObject(ctx, s, object)
	}
	if _, scoped := UnwrapAs[HasResultScope](result); scoped && CurrentResultScope(ctx) != nil {
		object, err := s.toSelectable(ctx, result)
		if err != nil {
			return nil, err
		}
		return scopeObject(ctx, s, object)
	}
	return result, nil
}

type preselectResult struct {
	inputArgs map[string]Input
	request   *CallRequest
}

// sortCallArgsToSchema sorts the arguments to match the schema definition order.
func (r ObjectResult[T]) sortCallArgsToSchema(fieldSpec *FieldSpec, view call.View, args []*ResultCallArg) {
	inputs := fieldSpec.Args.inputs(view)
	sort.Slice(args, func(i, j int) bool {
		iIdx := slices.IndexFunc(inputs, func(input InputSpec) bool {
			return input.Name == args[i].Name
		})
		jIdx := slices.IndexFunc(inputs, func(input InputSpec) bool {
			return input.Name == args[j].Name
		})
		return iIdx < jIdx
	})
}

// argWriteContext is the context to write argSpec's argument into a call in.
func argWriteContext(ctx context.Context, srv *Server, argSpec InputSpec) context.Context {
	ctx = srvToContext(ctx, srv)
	if argSpec.LazyRef {
		ctx = withLazyRefArg(ctx)
	}
	return ctx
}

// scopeDynamicInputs scopes the arguments the dynamic input hook set or
// replaced, and defaults. The selector inputs still in scoped were scoped
// already: scoping loads every object argument again.
func scopeDynamicInputs(ctx context.Context, srv *Server, scope ResultScope, spec *FieldSpec, view call.View, inputArgs map[string]Input, req *CallRequest, scoped map[string]*ResultCallArg) error {
	for _, argSpec := range spec.Args.inputs(view) {
		input, ok := inputArgs[argSpec.Name]
		if !ok {
			continue
		}
		if arg := scoped[argSpec.Name]; arg != nil && slices.Contains(req.Args, arg) {
			continue
		}
		updated, changed, err := scopeSelectorInput(ctx, srv, scope, argSpec, input)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		frameArg, err := resultCallArgFromInput(argWriteContext(ctx, srv, argSpec), argSpec.Name, updated, argSpec.Sensitive)
		if err != nil {
			return err
		}
		req.SetArg(frameArg)
		inputArgs[argSpec.Name], err = boundInput(ctx, argSpec, updated, frameArg)
		if err != nil {
			return err
		}
	}
	return nil
}

func prepareSelectorInputs(ctx context.Context, srv *Server, spec *FieldSpec, view call.View, selectorArgs []NamedInput) (map[string]Input, []*ResultCallArg, error) {
	inputArgs := make(map[string]Input, len(selectorArgs))
	frameArgs := make([]*ResultCallArg, 0, len(selectorArgs))
	for _, argSpec := range spec.Args.inputs(view) {
		// just be n^2 since the overhead of a map is likely more expensive
		// for the expected low value of n
		var namedInput NamedInput
		for _, selArg := range selectorArgs {
			if selArg.Name == argSpec.Name {
				namedInput = selArg
				break
			}
		}

		switch {
		case namedInput.Value != nil && argSpec.Volatile:
			// Volatile arguments go to the resolver but not into the call.
			inputArgs[argSpec.Name] = namedInput.Value

		case namedInput.Value != nil:
			if scope := CurrentResultScope(ctx); scope != nil {
				updated, _, err := scopeSelectorInput(ctx, srv, scope, argSpec, namedInput.Value)
				if err != nil {
					return nil, nil, err
				}
				namedInput.Value = updated
			}
			frameArg, err := resultCallArgFromInput(argWriteContext(ctx, srv, argSpec), argSpec.Name, namedInput.Value, argSpec.Sensitive)
			if err != nil {
				return nil, nil, err
			}
			frameArgs = append(frameArgs, frameArg)
			inputArgs[argSpec.Name], err = boundInput(ctx, argSpec, namedInput.Value, frameArg)
			if err != nil {
				return nil, nil, err
			}

		case argSpec.Default != nil:
			inputArgs[argSpec.Name] = argSpec.Default

		case argSpec.Type.Type().NonNull:
			// error out if the arg is missing but required
			return nil, nil, fmt.Errorf("missing required argument: %q", argSpec.Name)
		}
	}

	return inputArgs, frameArgs, nil
}

// noteMarkedArgs works out declaringArgs and codeArgs, from the inputs of any
// view.
func (spec *FieldSpec) noteMarkedArgs() {
	spec.declaringArgs, spec.codeArgs = nil, nil
	for _, input := range spec.Args.raw {
		if input.DeclaresFollowsFromInputs {
			spec.declaringArgs = append(spec.declaringArgs, input.Name)
		}
		if input.Code {
			spec.codeArgs = append(spec.codeArgs, input.Name)
		}
	}
}

// markCodeArgs marks those of a call's arguments that refer to a module whose
// code the call runs.
func (spec *FieldSpec) markCodeArgs(args []*ResultCallArg) {
	if len(spec.codeArgs) == 0 {
		return
	}
	for _, arg := range args {
		arg.Code = arg.Value != nil && arg.Value.Kind == ResultCallLiteralKindResultRef &&
			slices.Contains(spec.codeArgs, arg.Name)
	}
}

// followsFromInputs reports whether a call of the field with the arguments args
// is declared to follow from its inputs: by the field, or by an argument.
func (spec *FieldSpec) followsFromInputs(args []*ResultCallArg) bool {
	if spec.FollowsFromInputs {
		return true
	}
	return len(spec.declaringArgs) > 0 && slices.ContainsFunc(args, func(arg *ResultCallArg) bool {
		return arg.Value != nil && arg.Value.Kind == ResultCallLiteralKindBool && arg.Value.BoolValue &&
			slices.Contains(spec.declaringArgs, arg.Name)
	})
}

// putVolatileInputs copies the volatile arguments' values from prepared into
// inputs, which were rebuilt from a call that doesn't hold them.
func putVolatileInputs(spec *FieldSpec, view call.View, prepared, inputs map[string]Input) {
	for _, argSpec := range spec.Args.inputs(view) {
		if input, ok := prepared[argSpec.Name]; ok && argSpec.Volatile {
			inputs[argSpec.Name] = input
		}
	}
}

// putLazyRefInputs keeps a lazy-ref argument the field's hook left in place as
// the caller gave it. Its frame can refer to the result a recipe ID names
// (heldRefFromIDInput), and the resolver still gets the recipe.
func putLazyRefInputs(spec *FieldSpec, view call.View, prepared, inputs map[string]Input, authored, args []*ResultCallArg) {
	for _, argSpec := range spec.Args.inputs(view) {
		input, ok := prepared[argSpec.Name]
		if ok && argSpec.LazyRef && slices.ContainsFunc(args, func(arg *ResultCallArg) bool {
			return arg.Name == argSpec.Name && slices.Contains(authored, arg)
		}) {
			inputs[argSpec.Name] = input
		}
	}
}

func (r ObjectResult[T]) preselect(ctx context.Context, srv *Server, sel Selector) (_ ObjectResult[T], _ *preselectResult, rerr error) {
	// What the field's hooks read of the commit the caller runs at counts as
	// the call's own read, when a function is recording its calls. A call that
	// fails to be planned never reaches the cache, so the function hears of
	// the failure here.
	callerCtx, worldBefore := ctx, readStateFrom(ctx).world.count()
	ctx, marks := planningReadMarks(ctx)
	defer func() {
		if rerr != nil {
			planFailed(callerCtx, r.class.TypeName()+"."+sel.Field, worldBefore)
		}
	}()
	if sel.Nth != 0 {
		// An item of a list is a result of its own only through
		// Result.NthValue, which names the item by its list's row. A call
		// built here would name the list's receiver instead, so items of
		// different lists would share one call.
		return r, nil, fmt.Errorf("Select: %s.%s: selecting item %d of a list is not supported, use Server.Select", r.class.TypeName(), sel.Field, sel.Nth)
	}
	view := sel.View
	field, ok := r.class.Field(sel.Field, view)
	if !ok {
		return r, nil, fmt.Errorf("Select: %s has no such field: %q", r.class.TypeName(), sel.Field)
	}
	if field.Spec.ViewFilter == nil {
		// fields in the global view shouldn't attach the current view to the
		// selector (since they're global from all perspectives)
		view = ""
	}
	inputArgs, frameArgs, err := prepareSelectorInputs(ctx, srv, field.Spec, view, sel.Args)
	if err != nil {
		return r, nil, err
	}

	astType := field.Spec.Type.Type()
	r.sortCallArgsToSchema(field.Spec, view, frameArgs)

	implicitInputs, err := field.Spec.resolveImplicitInputCallArgs(ctx, inputArgs)
	if err != nil {
		typ := r.Type()
		if typ == nil {
			return r, nil, fmt.Errorf("failed to resolve identity inputs for <nil>.%s: %w", sel.Field, err)
		}
		return r, nil, fmt.Errorf("failed to resolve identity inputs for %s.%s: %w", typ.Name(), sel.Field, err)
	}

	receiverRef, err := resultCallRefFromResult(ctx, r)
	if err != nil {
		typ := r.Type()
		if typ == nil {
			return r, nil, fmt.Errorf("failed to resolve receiver for <nil>.%s: %w", sel.Field, err)
		}
		return r, nil, fmt.Errorf("failed to resolve receiver for %s.%s: %w", typ.Name(), sel.Field, err)
	}
	module, err := field.Spec.resolveModule(ctx, srv)
	if err != nil {
		return r, nil, fmt.Errorf("failed to resolve module for %s.%s: %w", r.class.TypeName(), sel.Field, err)
	}
	req := &CallRequest{
		ResultCall: &ResultCall{
			Kind:              ResultCallKindField,
			Type:              NewResultCallType(astType),
			Field:             sel.Field,
			FollowsFromInputs: field.Spec.followsFromInputs(frameArgs),
			View:              view,
			Receiver:          receiverRef,
			Module:            module,
			Args:              frameArgs,
			ImplicitInputs:    implicitInputs,
		},
		// The arguments as the caller gave them, before the field's hook adds
		// or replaces any: the hook edits Args in place, so this is a copy.
		AuthoredArgs:              slices.Clone(frameArgs),
		ReadMetadata:              field.Spec.ReadMetadata,
		ReadVerifyNoExec:          sel.ReadVerifyNoExec,
		readMarks:                 marks,
		TTL:                       field.Spec.TTL,
		DoNotCache:                field.Spec.DoNotCache != "",
		IsPersistable:             field.Spec.IsPersistable,
		DeduplicateTelemetry:      field.Spec.DeduplicateTelemetry,
		PassthroughTelemetry:      field.Spec.PassthroughTelemetry,
		CallerAttributedTelemetry: field.Spec.CallerAttributedTelemetry,
		// The immediate receiver's type name is free here (r is the receiver);
		// core.AroundFunc reads it to make the static profile-skip decision without
		// an egraphMu receiver-resolution lookup per call.
		ReceiverTypeName: r.class.inner.Type().Name(),
	}
	if clientMD, err := engine.ClientMetadataFromContext(ctx); err != nil {
		slog.Warn("failed to get client metadata from context for call", "err", err)
	} else {
		req.ConcurrencyKey = clientMD.SessionID
		// A call keyed to its session may join a run of another session, and
		// other sessions' calls may join its run. A hook narrows or extends
		// the key, or clears the field, for a call that must stay with the
		// session (the cache joins across sessions only while the key is the
		// session ID).
		req.CrossSessionJoin = true
	}
	// The hook can replace arguments in place, so record the scoped
	// selector arguments before it runs.
	var scoped map[string]*ResultCallArg
	if CurrentResultScope(ctx) != nil {
		scoped = make(map[string]*ResultCallArg, len(frameArgs))
		for _, arg := range frameArgs {
			scoped[arg.Name] = arg
		}
	}
	if field.Spec.GetDynamicInput != nil {
		if err := field.Spec.GetDynamicInput(ctx, r, inputArgs, view, req); err != nil {
			typ := r.Type()
			if typ == nil {
				return r, nil, fmt.Errorf("failed to compute cache key for <nil>.%s: %w", sel.Field, err)
			}
			return r, nil, fmt.Errorf("failed to compute cache key for %s.%s: %w", typ.Name(), sel.Field, err)
		}
		r.sortCallArgsToSchema(field.Spec, view, req.Args)
		volatileInputs := inputArgs
		inputArgs, err = field.Spec.Args.InputsFromResultCallArgs(ctx, req.Args, view)
		if err != nil {
			return r, nil, err
		}
		putVolatileInputs(field.Spec, view, volatileInputs, inputArgs)
		putLazyRefInputs(field.Spec, view, volatileInputs, inputArgs, req.AuthoredArgs, req.Args)
	}

	if scope := CurrentResultScope(ctx); scope != nil {
		if err := scopeDynamicInputs(ctx, srv, scope, field.Spec, view, inputArgs, req, scoped); err != nil {
			return r, nil, err
		}
		r.sortCallArgsToSchema(field.Spec, view, req.Args)
	}

	if field.Spec.GetDynamicInput != nil || CurrentResultScope(ctx) != nil {
		implicitInputs, err = field.Spec.resolveImplicitInputCallArgs(ctx, inputArgs)
		if err != nil {
			typ := r.Type()
			if typ == nil {
				return r, nil, fmt.Errorf("failed to resolve identity inputs for <nil>.%s: %w", sel.Field, err)
			}
			return r, nil, fmt.Errorf("failed to resolve identity inputs for %s.%s: %w", typ.Name(), sel.Field, err)
		}
		// Only the field's own implicit inputs follow the rewritten args; the
		// ones the hook set itself are kept as they are.
		for _, input := range req.ImplicitInputs {
			if input != nil && !slices.ContainsFunc(field.Spec.ImplicitInputs, func(declared ImplicitInput) bool {
				return declared.Name == input.Name
			}) {
				implicitInputs = append(implicitInputs, input)
			}
		}
		sort.Slice(implicitInputs, func(i, j int) bool {
			return implicitInputs[i].Name < implicitInputs[j].Name
		})
		req.ImplicitInputs = implicitInputs
	}

	// The hook and the scoping can have set any of them.
	field.Spec.markCodeArgs(req.Args)

	if sel.ReadVerifyManifest && req.manifest() != "" {
		req.ReadVerifyNoExec = true
	}
	field.Spec.setWorldReads(ctx, req)

	return r, &preselectResult{
		inputArgs: inputArgs,
		request:   req,
	}, nil
}

func (r ObjectResult[T]) call(
	ctx context.Context,
	s *Server,
	req *CallRequest,
	inputArgs map[string]Input,
) (res AnyResult, err error) {
	// NOTE: named returns are load-bearing: the telemetry done callback
	// (core.AroundFunc -> telemetry.EndWithCause) stamps the error with the
	// span's origin marker by writing through the error pointer (unless the
	// field is CallerAttributedTelemetry, whose span never stamps), and only a
	// named return makes that mutation visible to the caller. With the marker
	// propagated, ancestor spans link to the origin instead of repeating the
	// same message, and frontends collapse the duplicates.
	ctx = ContextWithCall(ctx, req.ResultCall)
	fieldName := req.Field
	view := req.View
	field, ok := r.class.Field(fieldName, view)
	if !ok {
		return nil, fmt.Errorf("call: %s has no such field: %q", r.class.inner.Type().Name(), fieldName)
	}
	if field.Spec.Trivial {
		ctx = ContextWithTrivialField(ctx)
	}
	// A call of a field that shows no span reaches telemetry when it caches,
	// to report its cache decision, which the remote cache can't learn from
	// any other source: it knows only the calls telemetry reports.
	if s.telemetry != nil && (!field.Spec.NoTelemetry || !req.DoNotCache) {
		req.NoTelemetry = field.Spec.NoTelemetry
		prevSpan := trace.SpanContextFromContext(ctx)
		if wcprof.Enabled(ctx) {
			// the call's native op ends after the telemetry below completes
			// the call, on this goroutine: deferred first, it runs last
			var opEnd *callOpEnd
			ctx, opEnd = withCallOpEnd(ctx, req.ResultCall)
			defer opEnd.end()
		}
		telemetryCtx, done := s.telemetry(ctx, req)
		if span := trace.SpanFromContext(telemetryCtx); span.SpanContext().IsValid() && span.SpanContext().SpanID() != prevSpan.SpanID() {
			telemetryCtx = withOwnCallSpan(telemetryCtx, req.ResultCall, span)
		}
		defer func() {
			var cached bool
			if res != nil {
				cached = res.HitCache()
			}
			done(res, cached, &err)
		}()
		ctx = telemetryCtx
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("call %s.%s: current client metadata: %w", r.class.inner.Type().Name(), fieldName, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("call %s.%s: empty session ID", r.class.inner.Type().Name(), fieldName)
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("call %s.%s: current dagql cache: %w", r.class.inner.Type().Name(), fieldName, err)
	}

	res, err = cache.GetOrInitCall(ctx, clientMetadata.SessionID, s, req, func(ctx context.Context) (AnyResult, error) {
		// Only a miss gets here, and the field's value keeps copies of the
		// inputs' strings and never slices of the request's text.
		val, err := field.Func(ctx, r, detachInputs(inputArgs), view)
		if err != nil {
			return nil, err
		}
		if val == nil {
			return nil, nil
		}

		val, ok = val.DerefValue()
		if !ok {
			return nil, nil
		}
		return val, nil
	})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}

	return res, nil
}

type ViewFilter interface {
	Contains(call.View) bool
}

// GlobalView is the default global view. Everyone can see it, and it behaves
// identically everywhere.
var GlobalView ViewFilter = nil

// AllView is similar to the global view, however, instead of being an empty
// view, it's still counted as a view.
//
// This means that each call for a field is associated with the server view,
// which results in slightly different caching behavior. Additionally, it can
// be overridden in different views.
type AllView struct{}

func (AllView) Contains(view call.View) bool {
	return true
}

// ExactView contains exactly one view.
type ExactView string

func (exact ExactView) Contains(view call.View) bool {
	return string(exact) == string(view)
}

type (
	FuncHandler[T Typed, A any, R any]     func(ctx context.Context, self T, args A) (R, error)
	NodeFuncHandler[T Typed, A any, R any] func(ctx context.Context, self ObjectResult[T], args A) (R, error)
)

// Func is a helper for defining a field resolver and schema.
//
// The function must accept a context.Context, the receiver, and a struct of
// arguments. All fields of the arguments struct must be Typed so that the
// schema may be derived, and Scalar to ensure a default value may be provided.
//
// Arguments use struct tags to further configure the schema:
//
//   - `name:"bar"` sets the name of the argument. By default this is the
//     toLowerCamel'd field name.
//   - `default:"foo"` sets the default value of the argument. The Scalar type
//     determines how this value is parsed.
//   - `doc:"..."` sets the description of the argument.
//
// The function must return a Typed value, and an error.
//
// To configure a description for the field in the schema, call .Doc on the
// result.
func Func[T Typed, A any, R any](name string, fn FuncHandler[T, A, R]) Field[T] {
	return FuncWithDynamicInputs(name, fn, nil)
}

// FuncWithDynamicInputs is like Func but lets a resolver customize request/cache
// behavior for each call (for example argument rewrites, TTL, do-not-cache, or
// concurrency key).
func FuncWithDynamicInputs[T Typed, A any, R any](
	name string,
	fn FuncHandler[T, A, R],
	cacheFn DynamicInputFunc[T, A],
) Field[T] {
	return NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[T], args A) (R, error) {
		return fn(ctx, self.Self(), args)
	}, cacheFn)
}

// NodeFunc is the same as Func, except it passes the ObjectResult instead of the
// receiver so that you can access its ID.
func NodeFunc[T Typed, A any, R any](name string, fn NodeFuncHandler[T, A, R]) Field[T] {
	return NodeFuncWithDynamicInputs(name, fn, nil)
}

// NodeFuncWithDynamicInputs is like NodeFunc but lets a resolver customize
// request/cache behavior for each call (for example argument rewrites, TTL,
// do-not-cache, or concurrency key).
func NodeFuncWithDynamicInputs[T Typed, A any, R any](
	name string,
	fn NodeFuncHandler[T, A, R],
	cacheFn DynamicInputFunc[T, A],
) Field[T] {
	var zeroArgs A
	inputs, argsErr := InputSpecsForType(zeroArgs, true)
	if argsErr != nil {
		var zeroSelf T
		slog.Error("failed to parse args", "type", zeroSelf.Type(), "field", name, "error", argsErr)
	}

	spec := &FieldSpec{
		Name: name,
		Args: inputs,
	}

	var zeroRet R
	var returnTypeError error
	if res, ok := any(zeroRet).(AnyResult); ok {
		spec.Type = res.Unwrap()
	} else {
		spec.Type, returnTypeError = builtinOrTyped(zeroRet)
	}

	field := Field[T]{
		Spec: spec,
		Func: func(ctx context.Context, self ObjectResult[T], argVals map[string]Input, view call.View) (AnyResult, error) {
			// these errors are deferred until runtime, since it's better (at least
			// more testable) than panicking
			if argsErr != nil {
				return nil, argsErr
			}
			if returnTypeError != nil {
				return nil, returnTypeError
			}

			var args A
			if err := spec.Args.Decode(argVals, &args, view); err != nil {
				return nil, err
			}
			ret, err := fn(ctx, self, args)
			if err != nil {
				return nil, err
			}

			if res, ok := any(ret).(AnyResult); ok {
				return res, nil
			}
			res, err := builtinOrTyped(ret)
			if err != nil {
				return nil, fmt.Errorf("expected %T to be a Typed value, got %T: %w", ret, ret, err)
			}

			return NewResultForCurrentCall(ctx, res)
		},
	}

	if cacheFn != nil {
		field.Spec.GetDynamicInput = func(ctx context.Context, self AnyResult, argVals map[string]Input, view call.View, req *CallRequest) error {
			if argsErr != nil {
				// this error is deferred until runtime, since it's better (at least
				// more testable) than panicking
				return argsErr
			}
			var args A
			if err := spec.Args.Decode(argVals, &args, view); err != nil {
				return err
			}
			inst, ok := self.(ObjectResult[T])
			if !ok {
				return fmt.Errorf("expected instance of %T, got %T", field, self)
			}
			return cacheFn(ctx, inst, args, req)
		}
	}

	return field
}

// FieldSpec is a specification for a field.
type FieldSpec struct {
	// Name is the name of the field.
	Name string
	// Description is the description of the field.
	Description string
	// Args is the list of arguments that the field accepts.
	Args InputSpecs
	// Type is the type of the field's result.
	Type Typed
	// Sensitive indicates that the value returned by this field is sensitive and
	// should not be displayed in telemetry.
	Sensitive bool
	// DeprecatedReason deprecates the field and provides a reason.
	DeprecatedReason *string
	// ExperimentalReason marks the field as experimental and provides a reason.
	ExperimentalReason string
	// Module is frame-native provenance for the module that provides the field's
	// implementation. When ModuleProvider is set it only describes the module
	// (name, ref, pin) statically and carries no result reference.
	Module *ResultCallModule
	// ModuleProvider, if set, supplies the module's result reference each time
	// a call to the field is prepared, in the calling session. See
	// FieldModuleProvider for the contract.
	ModuleProvider FieldModuleProvider
	// Directives is the list of GraphQL directives attached to this field.
	Directives []*ast.Directive

	// ViewFilter is filter that specifies under which views this field is
	// accessible. If not view is present, the default is the "global" view.
	ViewFilter ViewFilter

	// If set, the result of this field will never be cached and not have concurrent equal
	// calls deduped. The string value is a reason why the field should not be cached.
	DoNotCache string

	// Reevaluate marks a field whose every evaluation may give a new result
	// or repeat a side effect, so a client must evaluate it again for each
	// use rather than reuse an ID it fetched before. The schema exposes it as
	// the @reevaluate directive. Fields with the per-call cache input are
	// reevaluated without setting it; see Reevaluated.
	Reevaluate bool

	// ReevaluateWhen names Boolean arguments that, when one is true, make a
	// call reevaluated (see Reevaluate). Implicit inputs add theirs; see
	// ReevaluateArgs.
	ReevaluateWhen []string

	// If set, the result of this field will be cached for the given TTL (in seconds).
	TTL int64

	// If set, the result of this field is eligible for persistent cache storage.
	IsPersistable bool

	// If set, this GetDynamicInput will be called before cache evaluation to
	// make any dynamic adjustments to the call request or its policy.
	GetDynamicInput GenericDynamicInputFunc
	// OwnWork, if set, reports whether a call made under the context reads back what
	// the run that makes it did itself (Field.ReadsOwnWork).
	OwnWork func(context.Context) bool

	// ImplicitInputs are engine-computed inputs that are attached to the call
	// identity but are not explicit GraphQL field args.
	ImplicitInputs []ImplicitInput

	// NotReplayable identifies fields that require the originating client or
	// explicit authorization. ClassifyRecipe reports this metadata and
	// LoadTypeReplayable enforces it; ordinary loading and caching are unchanged.
	NotReplayable string

	// NoTelemetry shows no span for a call of this field: the workspace main
	// proxies, which delegate to real fields that emit their own telemetry,
	// and a check's cached run, which the check's own span stands for.
	// A call that caches is still reported (CallRequest.NoTelemetry), on a
	// span no view shows and that parents no other, because the remote cache
	// learns calls only from what telemetry reports. A call that doesn't
	// cache is not.
	NoTelemetry bool

	// DeduplicateTelemetry keeps session span deduplication for uncached
	// fields that only read immutable values.
	DeduplicateTelemetry bool

	// FollowsFromInputs marks a field whose result is a function of its
	// inputs' values and its arguments alone. The bar a field must meet to
	// declare it: two runs of it over the same inputs give the same result,
	// every byte of what an engine stores and sends of it, file times and the
	// platform label left out. A Directory or File carries a Platform that,
	// where no input gives it, is the platform of the engine that made the
	// result, and only Directory.terminal picks anything by it: its image. A
	// field whose bytes, or whose choice of image or command, depend on the
	// engine's platform still takes core.EngineDefaultPlatformImplicitInput.
	// For a directory the bytes are its whole snapshot, not only the path the
	// directory names, which is all core's content digest covers. Nothing it
	// writes may come from the order of a map's walk or of goroutines finishing,
	// from a clock or a random id, or from the engine's own state. Another
	// cache's run of such a call is then the same result as this cache's own
	// wherever their inputs are, and the next run gives the content a stored
	// run has: the remote cache sends a stored value over it without its
	// content. A call that runs a process or a module's code
	// doesn't follow from its inputs. It may read from outside the engine only
	// content addressed by a hash its key holds, such as a commit, blob ids or
	// an image digest, or select a call that does and return that call's own
	// result, as Container.from by tag does. A field found not to meet the bar
	// is undeclared, not worked around. The call frame carries it
	// (ResultCall.FollowsFromInputs).
	//
	// A field whose result is a handle to state held apart from it (a cache
	// volume, a Git mirror, an HTTP state) declares it too. For such a field it
	// says that two runs over the same inputs name the same handle, not that
	// what the handle holds is equal: no record carries that state, and a call
	// that reads it doesn't follow from its inputs itself.
	//
	// An item of a list follows from its list, whatever the list's call
	// declares: it is read out of the list's value.
	FollowsFromInputs bool

	// FollowsWithdrawn is set where the field's dynamic input hook withdraws
	// FollowsFromInputs from some calls. No hook runs over a call written from
	// an ID, so this is asked of it instead: it reports whether, by the ID's
	// arguments alone, the call may be one of those.
	FollowsWithdrawn func(*call.ID) bool

	// declaringArgs names the arguments that can declare that a call follows
	// from its inputs (InputSpec.DeclaresFollowsFromInputs). It is worked out
	// when the field is installed, so a call of any other field reads none of
	// its arguments for it.
	declaringArgs []string

	// codeArgs names the arguments that are a module whose code a call runs
	// (InputSpec.Code). It is worked out as declaringArgs is.
	codeArgs []string

	// Trivial marks fields that only unwrap data from their receiver rather
	// than performing meaningful work. Their telemetry spans are internal, and
	// they skip install-span capture so they don't claim ownership of values
	// they merely return.
	Trivial bool

	// PassthroughTelemetry keeps this field's telemetry span available for call
	// metadata while asking the UI to show its children in its place.
	PassthroughTelemetry bool

	// CallerAttributedTelemetry gives this field's span to its caller's
	// user-facing span for attribution: error origins, the traceparent of
	// containers it runs, and so their logs and SDK spans (see
	// MarkProfilingSpan). For a field whose span no frontend renders but whose
	// work is what the caller's span reports, such as a check's body. The span
	// keeps its call attributes.
	CallerAttributedTelemetry bool

	// ReadMetadata is what the field declares about the reads of the module
	// function that calls it. Every request for a call of the field carries it.
	ReadMetadata ReadMetadata

	// viewDocs replace the description in some views; see Field.ViewDoc.
	viewDocs []viewDoc

	// extend is used during installation to copy the spec of a previous field
	// with the same name
	extend bool
}

type viewDoc struct {
	view        ViewFilter
	description string
}

func (spec FieldSpec) FieldDefinition(view call.View) *ast.FieldDefinition {
	def := &ast.FieldDefinition{
		Name:        spec.Name,
		Description: spec.Description,
		Arguments:   spec.Args.ArgumentDefinitions(view),
		Type:        spec.Type.Type(),
	}
	for _, doc := range spec.viewDocs {
		if doc.view.Contains(view) {
			def.Description = doc.description
		}
	}
	if len(spec.Directives) > 0 {
		def.Directives = slices.Clone(spec.Directives)
	}
	// When the return type is ID, add @expectedType to convey type info.
	if spec.Type.Type().Name() == "ID" {
		if idTyped, ok := spec.Type.(interface{ ExpectedTypeName() string }); ok {
			if expectedName := idTyped.ExpectedTypeName(); expectedName != "" {
				def.Directives = append(def.Directives, ExpectedTypeDirective(expectedName))
			}
		}
	}
	if spec.DeprecatedReason != nil {
		def.Directives = append(def.Directives, deprecated(spec.DeprecatedReason))
	}
	if spec.ExperimentalReason != "" {
		def.Directives = append(def.Directives, experimental(spec.ExperimentalReason))
	}
	if spec.Reevaluated() {
		def.Directives = append(def.Directives, reevaluate(nil))
	} else if args := spec.ReevaluateArgs(); len(args) > 0 {
		def.Directives = append(def.Directives, reevaluate(args))
	}
	return def
}

// Reevaluated reports whether every evaluation of the field may give a new
// result or repeat a side effect: it is marked Reevaluate, or it has the
// per-call cache input.
func (spec FieldSpec) Reevaluated() bool {
	return spec.Reevaluate || slices.ContainsFunc(spec.ImplicitInputs, func(input ImplicitInput) bool {
		return input.Name == PerCallInput.Name
	})
}

// ReevaluateArgs returns the Boolean arguments that, when one is true, make a
// call of a field that is not always Reevaluated give a new result: its own
// ReevaluateWhen and its implicit inputs' PerCallWhen. Sorted, without
// duplicates.
func (spec FieldSpec) ReevaluateArgs() []string {
	if spec.Reevaluated() {
		return nil
	}
	args := slices.Clone(spec.ReevaluateWhen)
	for _, input := range spec.ImplicitInputs {
		args = append(args, input.PerCallWhen...)
	}
	slices.Sort(args)
	return slices.Compact(args)
}

func (spec *FieldSpec) resolveImplicitInputCallArgs(ctx context.Context, inputArgs map[string]Input) ([]*ResultCallArg, error) {
	if spec == nil || len(spec.ImplicitInputs) == 0 {
		return nil, nil
	}

	inputIdxByName := make(map[string]int, len(spec.ImplicitInputs))
	implicitArgs := make([]*ResultCallArg, 0, len(spec.ImplicitInputs))
	for _, implicitInput := range spec.ImplicitInputs {
		inputVal, err := implicitInput.Resolver(ctx, inputArgs)
		if err != nil {
			return nil, fmt.Errorf("resolve implicit input %q: %w", implicitInput.Name, err)
		}
		if inputVal == nil {
			return nil, fmt.Errorf("implicit input %q resolved to nil", implicitInput.Name)
		}

		newInput, err := resultCallArgFromInput(ctx, implicitInput.Name, inputVal, false)
		if err != nil {
			return nil, fmt.Errorf("resolve implicit input %q: %w", implicitInput.Name, err)
		}
		if idx, ok := inputIdxByName[implicitInput.Name]; ok {
			implicitArgs[idx] = newInput
			continue
		}
		inputIdxByName[implicitInput.Name] = len(implicitArgs)
		implicitArgs = append(implicitArgs, newInput)
	}
	sort.Slice(implicitArgs, func(i, j int) bool {
		return implicitArgs[i].Name < implicitArgs[j].Name
	})
	return implicitArgs, nil
}

// InputSpec specifies a field argument, or an input field.
type InputSpec struct {
	// Name is the name of the argument.
	Name string
	// Description is the description of the argument.
	Description string
	// Type is the type of the argument.
	Type Input
	// Default is the default value of the argument.
	Default Input
	// DeprecatedReason deprecates the input and provides a reason.
	DeprecatedReason *string
	// ExperimentalReason marks the field as experimental and provides a reason.
	ExperimentalReason string
	// Sensitive indicates that the value of this arg is sensitive and should be
	// omitted from telemetry.
	Sensitive bool
	// Directives is the list of GraphQL directives attached to this input.
	Directives []*ast.Directive

	// ViewFilter is filter that specifies under which views this field is
	// accessible. If not view is present, the default is the "global" view.
	ViewFilter ViewFilter

	// Internal indicates that this input can only be set by internal server
	// calls, never by external clients. It may appear in IDs sent to/from
	// clients, but can't be set in new graphql queries.
	// This argument will not be exposed in the introspection schema.
	Internal bool

	// LazyRef marks an ID-typed argument whose value is not needed to
	// reconstruct the receiver's state when an ID is loaded from its recipe.
	// The recipe loader carries such an argument through as a lazy reference
	// instead of eagerly evaluating it (and everything it depends on). The
	// field's resolver is responsible for loading the referenced object
	// lazily, only if and when it actually needs the value.
	//
	// This exists so that persisted state referencing an object whose
	// construction has side effects (or has since become impossible to
	// reproduce) can still be restored: e.g. LLM.withTools records the bound
	// object only to expose its type's methods as tools, so restoring the
	// conversation must not re-run the call that produced that object.
	LazyRef bool

	// Volatile marks an argument whose value goes to the resolver but never
	// into the call: not its cache identity, its ID, or its telemetry. Calls
	// that differ only in it are the same call, and share whichever result
	// was made first. Use it only for an argument that cannot change the
	// result, such as a performance hint. It needs a default: rebuilding a
	// call fills its arguments from the call before the volatile values are
	// put back.
	Volatile bool

	// DeclaresFollowsFromInputs marks a Boolean argument by which a caller
	// declares that its call follows from its inputs: a true value does what
	// FieldSpec.FollowsFromInputs does for every call of a field. The engine
	// takes the caller's word, on a field it couldn't declare that of itself,
	// such as one that runs the caller's command.
	DeclaresFollowsFromInputs bool

	// Code marks an argument that is a module whose code the call runs, as a
	// command does that is the process of a module. The module is then no value
	// that the call reads: the call's key takes it by its implementation digest,
	// as the key of a call to one of the module's functions does. So two loads of
	// one module, which can hold two builds of it, make one call. Whatever the
	// call reads of a build has to be an input of its own.
	Code bool
}

func (spec *InputSpec) merge(other *InputSpec) {
	if other.Name != "" {
		spec.Name = other.Name
	}
	if other.Description != "" {
		spec.Description = other.Description
	}
	if other.Type != nil {
		spec.Type = other.Type
	}
	if other.Default != nil {
		spec.Default = other.Default
	}
	if other.DeprecatedReason != nil {
		spec.DeprecatedReason = other.DeprecatedReason
	}
	if other.Sensitive {
		spec.Sensitive = other.Sensitive
	}
	if len(other.Directives) > 0 {
		spec.Directives = slices.Clone(spec.Directives)
		spec.Directives = append(spec.Directives, other.Directives...)
	}
	if other.ViewFilter != nil {
		spec.ViewFilter = other.ViewFilter
	}
	if other.Internal {
		spec.Internal = other.Internal
	}
	if other.LazyRef {
		spec.LazyRef = other.LazyRef
	}
	if other.Volatile {
		spec.Volatile = other.Volatile
	}
	if other.DeclaresFollowsFromInputs {
		spec.DeclaresFollowsFromInputs = other.DeclaresFollowsFromInputs
	}
	if other.Code {
		spec.Code = other.Code
	}
}

type Argument struct {
	Spec InputSpec
}

func Arg(name string) Argument {
	return Argument{
		Spec: InputSpec{
			Name: name,
		},
	}
}

func (arg Argument) Doc(paras ...string) Argument {
	arg.Spec.Description = FormatDescription(paras...)
	return arg
}

func (arg Argument) Sensitive() Argument {
	arg.Spec.Sensitive = true
	return arg
}

func (arg Argument) Internal() Argument {
	arg.Spec.Internal = true
	return arg
}

// LazyRef marks an ID-typed argument as carried by reference (not evaluated)
// when the receiver's ID is reconstructed from its recipe. See
// InputSpec.LazyRef.
func (arg Argument) LazyRef() Argument {
	arg.Spec.LazyRef = true
	return arg
}

// Volatile marks an argument whose value never enters the call. See
// InputSpec.Volatile.
func (arg Argument) Volatile() Argument {
	arg.Spec.Volatile = true
	return arg
}

// DeclaresFollowsFromInputs marks a Boolean argument whose true value declares
// that the call follows from its inputs. See
// InputSpec.DeclaresFollowsFromInputs.
func (arg Argument) DeclaresFollowsFromInputs() Argument {
	arg.Spec.DeclaresFollowsFromInputs = true
	return arg
}

// Code marks an argument that is a module whose code the call runs. See
// InputSpec.Code.
func (arg Argument) Code() Argument {
	arg.Spec.Code = true
	return arg
}

func (arg Argument) Default(input Input) Argument {
	arg.Spec.Default = input
	return arg
}

func (arg Argument) View(view ViewFilter) Argument {
	arg.Spec.ViewFilter = view
	return arg
}

// Directive attaches a GraphQL directive to the argument, e.g.
// ExpectedTypeDirective("Node") to convey that an ID-typed argument accepts any
// object (via the universal Node interface).
func (arg Argument) Directive(dir *ast.Directive) Argument {
	arg.Spec.Directives = append(slices.Clone(arg.Spec.Directives), dir)
	return arg
}

func (arg Argument) Deprecated(paras ...string) Argument {
	if len(paras) == 0 && arg.Spec.Description != "" {
		reason := arg.Spec.Description
		arg.Spec.DeprecatedReason = &reason
		arg.Spec.Description = deprecationDescription(arg.Spec.Description)
		return arg
	}
	reason := FormatDescription(paras...)
	arg.Spec.DeprecatedReason = &reason
	return arg
}

func (arg Argument) Experimental(paras ...string) Argument {
	if len(paras) == 0 && arg.Spec.Description != "" {
		arg.Spec.ExperimentalReason = arg.Spec.Description
		arg.Spec.Description = experimentalDescription(arg.Spec.Description)
		return arg
	}
	arg.Spec.ExperimentalReason = FormatDescription(paras...)
	return arg
}

type InputSpecs struct {
	// raw is the list of input specs.
	// It should not be accessed directly (hence private), but should instead
	// be accessed through a specific dagql view.
	raw []InputSpec

	// views holds the inputs each view sees, worked out on first use: every
	// call of a field reads its arguments' specs several times. raw doesn't
	// change once views is set; Add, the one way to extend raw, starts a new
	// one.
	views *inputSpecViews
}

type inputSpecViews struct {
	byView sync.Map // call.View -> []InputSpec
}

func NewInputSpecs(specs ...InputSpec) InputSpecs {
	return InputSpecs{
		raw:   specs,
		views: &inputSpecViews{},
	}
}

func (specs *InputSpecs) Add(target ...InputSpec) {
	specs.raw = append(specs.raw, target...)
	specs.views = &inputSpecViews{}
}

func (specs InputSpecs) HasRequired(view call.View) bool {
	for _, input := range specs.inputs(view) {
		if input.Default == nil && input.Type.Type().NonNull {
			return true
		}
	}
	return false
}

func (specs InputSpecs) Input(name string, view call.View) (InputSpec, bool) {
	for i := len(specs.raw) - 1; i >= 0; i-- {
		// iterate backwards to allow last-defined spec to have precedence
		spec := specs.raw[i]

		if spec.Name != name {
			continue
		}
		if spec.ViewFilter == nil || spec.ViewFilter.Contains(view) {
			return spec, true
		}
	}
	return InputSpec{}, false
}

// Inputs returns the inputs visible in view, in order, the last-defined spec
// of a name taking precedence. The caller owns the returned slice.
func (specs InputSpecs) Inputs(view call.View) []InputSpec {
	return slices.Clone(specs.inputs(view))
}

// inputs is Inputs without the copy: callers only read the result, which is
// shared by every call of the field in view.
func (specs InputSpecs) inputs(view call.View) []InputSpec {
	if specs.views == nil {
		return specs.visibleInputs(view)
	}
	if args, ok := specs.views.byView.Load(view); ok {
		return args.([]InputSpec)
	}
	args, _ := specs.views.byView.LoadOrStore(view, specs.visibleInputs(view))
	return args.([]InputSpec)
}

func (specs InputSpecs) visibleInputs(view call.View) (args []InputSpec) {
	// This function is currently in the hot path, so we optimize duplicate checks by only using
	// a map when the number of args is above a certain threshold, using slice iteration otherwise.
	// The previous implementation that only used a map was a genuine bottleneck since most of the
	// time the number of args is small.

	const useMapThreshold = 15 // based on some benchmarks on an m4 laptop, fairly approximate though

	var seen map[string]struct{}
	if len(specs.raw) > useMapThreshold {
		seen = make(map[string]struct{}, len(specs.raw))
	}

	args = make([]InputSpec, 0, len(specs.raw))
	for i := len(specs.raw) - 1; i >= 0; i-- {
		// iterate backwards to allow last-defined spec to have precedence
		spec := specs.raw[i]

		var alreadySeen bool
		if seen != nil {
			_, alreadySeen = seen[spec.Name]
		} else {
			// check for duplicates w/ O(n^2) iteration since n is small
			for _, a := range args {
				if a.Name == spec.Name {
					alreadySeen = true
					break
				}
			}
		}
		if alreadySeen {
			continue
		}

		if spec.ViewFilter != nil && !spec.ViewFilter.Contains(view) {
			continue
		}

		args = append(args, spec)
		if seen != nil {
			seen[spec.Name] = struct{}{}
		}
	}
	slices.Reverse(args)
	return args
}

func (specs InputSpecs) InputsFromResultCallArgs(ctx context.Context, args []*ResultCallArg, view call.View) (map[string]Input, error) {
	inputs := make(map[string]Input, len(args))
	for _, argSpec := range specs.inputs(view) {
		var requestArg *ResultCallArg
		for _, arg := range args {
			if arg != nil && arg.Name == argSpec.Name {
				requestArg = arg
				break
			}
		}
		switch {
		case requestArg != nil:
			idFromRef := handleIDFromResultCallRef
			if argSpec.LazyRef {
				idFromRef = lazyIDFromResultCallRef
			}
			inputVal, err := inputValueFromResultCallLiteralWithIDs(ctx, requestArg.Value, idFromRef)
			if err != nil {
				return nil, fmt.Errorf("request arg %q: %w", argSpec.Name, err)
			}
			input, err := argSpec.Type.Decoder().DecodeInput(inputVal)
			if err != nil {
				return nil, fmt.Errorf("request arg %q value as %T (%s) using %T: %w", argSpec.Name, argSpec.Type, argSpec.Type.Type(), argSpec.Type.Decoder(), err)
			}
			inputs[argSpec.Name] = input
		case argSpec.Default != nil:
			inputs[argSpec.Name] = argSpec.Default
		case argSpec.Type.Type().NonNull:
			return nil, fmt.Errorf("missing required argument: %q", argSpec.Name)
		}
	}
	return inputs, nil
}

func (specs InputSpecs) ArgumentDefinitions(view call.View) []*ast.ArgumentDefinition {
	args := specs.inputs(view)
	defs := make([]*ast.ArgumentDefinition, 0, len(args))

	for _, arg := range args {
		schemaArg := &ast.ArgumentDefinition{
			Name:        arg.Name,
			Description: arg.Description,
			Type:        arg.Type.Type(),
		}
		if arg.Default != nil {
			if viewed, ok := arg.Default.(ViewLiteraler); ok {
				schemaArg.DefaultValue = viewed.ViewLiteral(view).ToAST()
			} else {
				schemaArg.DefaultValue = arg.Default.ToLiteral().ToAST()
			}
		}
		if len(arg.Directives) > 0 {
			schemaArg.Directives = slices.Clone(arg.Directives)
		}
		// Add @expectedType for ID-typed arguments that don't already
		// have one. The reflection-based InputSpecsForType path adds
		// this to spec.Directives, but directly-constructed InputSpecs
		// (e.g. from ExtendEnvType) may not.
		if arg.Type.Type().Name() == "ID" {
			hasExpectedType := slices.ContainsFunc(schemaArg.Directives,
				func(d *ast.Directive) bool { return d.Name == "expectedType" })
			if !hasExpectedType {
				if name := findExpectedTypeName(arg.Type); name != "" {
					schemaArg.Directives = append(schemaArg.Directives, ExpectedTypeDirective(name))
				}
			}
		}
		if arg.DeprecatedReason != nil {
			schemaArg.Directives = append(schemaArg.Directives, deprecated(arg.DeprecatedReason))
		}
		if arg.ExperimentalReason != "" {
			schemaArg.Directives = append(schemaArg.Directives, experimental(arg.ExperimentalReason))
		}
		if arg.Internal {
			schemaArg.Directives = append(schemaArg.Directives, internal())
		}
		defs = append(defs, schemaArg)
	}
	return defs
}

func (specs InputSpecs) FieldDefinitions(view call.View) (defs []*ast.FieldDefinition) {
	for _, argDef := range specs.ArgumentDefinitions(view) {
		fieldDef := argDefToFieldDef(argDef)
		defs = append(defs, fieldDef)
	}
	return defs
}

func argDefToFieldDef(arg *ast.ArgumentDefinition) *ast.FieldDefinition {
	return &ast.FieldDefinition{
		Name:         arg.Name,
		Description:  arg.Description,
		Type:         arg.Type,
		DefaultValue: arg.DefaultValue,
		Directives:   arg.Directives,
	}
}

// Descriptive is an interface for types that have a description.
//
// The description is used in the schema. To provide a full definition,
// implement Definitive instead.
type Descriptive interface {
	TypeDescription() string
}

// Definitive is a type that knows how to define itself in the schema.
type Definitive interface {
	TypeDefinition(view call.View) *ast.Definition
}

// Fields defines a set of fields for an Object type.
type Fields[T Typed] []Field[T]

// Install installs the field's Object type if needed, and installs all fields
// into the type.
func (fields Fields[T]) Install(server *Server) {
	class := server.InstallObject(NewClass[T](server)).(Class[T])

	var t T
	objectFields, err := reflectFieldsForType(t, false, builtinOrTyped)
	if err != nil {
		panic(fmt.Errorf("fields for %T: %w", t, err))
	}
	for _, field := range objectFields {
		name := field.Name
		spec := &FieldSpec{
			Name:               name,
			Type:               field.Value,
			Description:        field.Field.Tag.Get("doc"),
			ExperimentalReason: field.Field.Tag.Get("experimental"),
			DoNotCache:         field.Field.Tag.Get("doNotCache"),
			// Reflected struct fields are pure getter accessors. Keep their spans
			// available as internal trace detail without presenting them as work.
			Trivial: true,
			// It reads the field out of the receiver's value.
			FollowsFromInputs: true,
		}
		if dep, ok := field.Field.Tag.Lookup("deprecated"); ok {
			reason := dep // keep "" if that’s what the module author wrote: @deprecated("") != @deprecated()
			spec.DeprecatedReason = &reason
		}
		switch field.Value.(type) {
		case String, Int, Float, Boolean:
			if spec.DoNotCache == "" {
				spec.DoNotCache = "Scalar getters only read their receiver"
			}
		}
		// As in DoNotCacheRead: a reflected field only reads its receiver.
		spec.DeduplicateTelemetry = spec.DoNotCache != ""
		spec.ReadMetadata.World = WorldNeutral

		fields = append(fields, Field[T]{
			Spec: spec,
			Func: func(ctx context.Context, self ObjectResult[T], args map[string]Input, view call.View) (AnyResult, error) {
				t, found, err := getField(ctx, self.Self(), false, name)
				if err != nil {
					return nil, err
				}
				if !found {
					return nil, fmt.Errorf("no such field: %q", name)
				}
				return t, nil
			},
		})
	}
	class.Install(fields...)

	// Flag interface inference stale now that every field is installed. At
	// InstallObject time only the id field was present, so fields like sync
	// weren't yet visible to the structural checks. (Done here, after
	// class.Install releases the field lock, to preserve installLock -> fieldsL
	// ordering.)
	server.markInterfacesDirty()
}

type GenericDynamicInputFunc func(
	context.Context,
	AnyResult,
	map[string]Input,
	call.View,
	*CallRequest,
) error

type DynamicInputFunc[T Typed, A any] func(
	context.Context,
	ObjectResult[T],
	A,
	*CallRequest,
) error

type ImplicitInputResolver func(context.Context, map[string]Input) (Input, error)

type ImplicitInput struct {
	Name     string
	Resolver ImplicitInputResolver
	// PerCallWhen names Boolean arguments that, when one is true, make the
	// input per-call (see PerCallInput), so the field is reevaluated for that
	// call.
	PerCallWhen []string
}

// Field defines a field of an Object type.
type Field[T Typed] struct {
	Spec *FieldSpec
	Func func(context.Context, ObjectResult[T], map[string]Input, call.View) (AnyResult, error)
}

func (field Field[T]) Extend() Field[T] {
	field.Spec.extend = true
	return field
}

func (field Field[T]) Sensitive() Field[T] {
	field.Spec.Sensitive = true
	return field
}

// View sets a view for this field.
func (field Field[T]) View(view ViewFilter) Field[T] {
	field.Spec.ViewFilter = view
	return field
}

// DoNotCache marks the field as not to be stored in the cache for the given reason why
func (field Field[T]) DoNotCache(reason string, paras ...string) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.DoNotCache = FormatDescription(append([]string{reason}, paras...)...)
	return field
}

// DoNotCacheRead marks a field that only reads its receiver as not to be
// stored in the cache, for the given reason why. A DoNotCache field may do
// something new on every call, so each call shows; a read does not, and still
// shows once per session.
func (field Field[T]) DoNotCacheRead(reason string) Field[T] {
	field = field.DoNotCache(reason).World(WorldNeutral)
	field.Spec.DeduplicateTelemetry = true
	return field
}

// Reevaluate marks the field as giving a new result, or repeating a side
// effect, on every evaluation. See FieldSpec.Reevaluate.
func (field Field[T]) Reevaluate() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.Reevaluate = true
	return field
}

// FollowsFromInputs marks the field's result as a function of its inputs
// and arguments alone. See FieldSpec.FollowsFromInputs.
func (field Field[T]) FollowsFromInputs() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.FollowsFromInputs = true
	return field
}

// FollowsWithdrawnWhen goes with FollowsFromInputs on a field whose dynamic
// input hook withdraws it. See FieldSpec.FollowsWithdrawn.
func (field Field[T]) FollowsWithdrawnWhen(withdrawn func(*call.ID) bool) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.FollowsWithdrawn = withdrawn
	return field
}

func (field Field[T]) IsPersistable() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.IsPersistable = true
	return field
}

func (field Field[T]) PassthroughTelemetry() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.PassthroughTelemetry = true
	return field
}

// PinCaller marks the field as dispatching module functions inside its
// resolver. See ReadMetadata.PinCaller.
func (field Field[T]) PinCaller() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.PinCaller = true
	return field
}

// Repeatable marks the field as one that a plan may call again to compare what it
// returns, or to have its result. See ReadMetadata.Repeatable.
func (field Field[T]) Repeatable() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.Repeatable = true
	return field
}

// PlannedReads marks the field as one whose hook reads all that a call of it reads of the
// world, for a plan to compare. See ReadMetadata.PlannedReads.
func (field Field[T]) PlannedReads() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.PlannedReads = true
	return field
}

// ReadsOwner marks the field as reading what the owner of its receiver has. See
// ReadMetadata.ReadsOwner.
func (field Field[T]) ReadsOwner() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.ReadsOwner = true
	return field
}

// ReadAnswer gives the field what a plan compares of its result. See
// ReadMetadata.ReadAnswer.
func (field Field[T]) ReadAnswer(answer func(val Typed) (string, bool)) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.ReadAnswer = answer
	return field
}

// PassthroughHandle marks the field as one whose result carries the commit that its
// receiver does. See ReadMetadata.PassthroughHandle.
func (field Field[T]) PassthroughHandle() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.PassthroughHandle = true
	return field
}

// AmbientHandle marks the field as returning a handle to the commit the
// function runs at, without taking it. See ReadMetadata.AmbientHandle.
func (field Field[T]) AmbientHandle() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.AmbientHandle = true
	field.Spec.ReadMetadata.PassthroughHandle = true
	return field
}

// StaticImplementationField marks the field as one of a handle whose value the
// function's implementation fixes. See ReadMetadata.StaticImplementationField.
func (field Field[T]) StaticImplementationField() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.StaticImplementationField = true
	return field
}

// CallIdentity marks the field as saying what the call's own key fixes. See
// ReadMetadata.CallIdentity.
func (field Field[T]) CallIdentity() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.CallIdentity = true
	return field
}

// ClientEffect marks the field as changing what the client of the function is
// served. The field must not be cached. See ReadMetadata.ClientEffect.
func (field Field[T]) ClientEffect() Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.ClientEffect = true
	return field
}

// World says what a call of the field tells its caller of the world outside the
// caller's key. A field that is keyed to its session, or not cached, must say. See
// ReadMetadata.World.
func (field Field[T]) World(role WorldRole) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ReadMetadata.World = role
	return field
}

// ReadsOwnWork declares that a call of the field reads back what the run that makes it
// did itself, if own reports so of the call's context, as a module function does that
// reads the container it runs in. Nothing of it is a read of the world to that run
// then, whatever the field's role (World).
func (field Field[T]) ReadsOwnWork(own func(context.Context) bool) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.OwnWork = own
	return field
}

// Doc sets the description of the field. Each argument is joined by two empty
// lines.
func (field Field[T]) Doc(paras ...string) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.Description = FormatDescription(paras...)
	return field
}

// ViewDoc replaces the description set by Doc in the views the filter
// contains, so that views already released keep theirs. Unlike installing the
// field a second time under a view filter, this doesn't make its calls depend
// on the caller's view.
func (field Field[T]) ViewDoc(view ViewFilter, paras ...string) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.viewDocs = append(field.Spec.viewDocs, viewDoc{view: view, description: FormatDescription(paras...)})
	return field
}

// NotReplayable marks a field for structural recipe classification and rejection
// by LoadTypeReplayable. It does not affect ordinary recipe evaluation or caching.
func (field Field[T]) NotReplayable(reason string) Field[T] {
	field.Spec.NotReplayable = reason
	return field
}

func (field Field[T]) Args(args ...Argument) Field[T] {
	original := make(map[string]InputSpec, len(field.Spec.Args.raw))
	for _, arg := range field.Spec.Args.raw {
		if arg.Name == "" {
			panic("argument name cannot be empty")
		}
		original[arg.Name] = arg
	}

	newArgs := make([]InputSpec, 0, len(args))
	patched := make(map[string]struct{}, len(args))
	for _, patch := range args {
		arg, ok := original[patch.Spec.Name]
		if !ok {
			panic(fmt.Sprintf("argument %q not found", patch.Spec.Name))
		}
		arg.merge(&patch.Spec)
		newArgs = append(newArgs, arg)
		patched[patch.Spec.Name] = struct{}{}
	}

	// check if there were any original args not patched, if so include them
	// at the end in a stable order
	for _, origArg := range field.Spec.Args.raw {
		if _, ok := patched[origArg.Name]; ok {
			continue
		}
		newArgs = append(newArgs, origArg)
	}

	field.Spec.Args = NewInputSpecs(newArgs...)
	return field
}

func (field Field[T]) WithInput(inputs ...ImplicitInput) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	for _, input := range inputs {
		if input.Name == "" {
			panic("implicit input name cannot be empty")
		}
		if input.Resolver == nil {
			panic(fmt.Sprintf("implicit input %q resolver cannot be nil", input.Name))
		}
		field.Spec.ImplicitInputs = append(field.Spec.ImplicitInputs, input)
	}
	return field
}

func FormatDescription(paras ...string) string {
	for i, p := range paras {
		paras[i] = strings.Join(strings.Fields(strings.TrimSpace(p)), " ")
	}
	return strings.Join(paras, "\n\n")
}

// Deprecated marks the field as deprecated, meaning it should not be used by
// new code.
func (field Field[T]) Deprecated(paras ...string) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	reason := FormatDescription(paras...)
	field.Spec.DeprecatedReason = &reason
	return field
}

// Deprecated marks the field as experimental
func (field Field[T]) Experimental(paras ...string) Field[T] {
	if field.Spec.extend {
		panic("cannot call on extended field")
	}
	field.Spec.ExperimentalReason = FormatDescription(paras...)
	return field
}

// FieldDefinition returns the schema definition of the field.
func (field Field[T]) FieldDefinition(view call.View) *ast.FieldDefinition {
	if field.Spec.Type == nil {
		panic(fmt.Errorf("field %q has no type", field.Spec.Name))
	}
	return field.Spec.FieldDefinition(view)
}

func definition(kind ast.DefinitionKind, val Type, view call.View) *ast.Definition {
	var def *ast.Definition
	if isType, ok := val.(Definitive); ok {
		def = isType.TypeDefinition(view)
	} else {
		def = &ast.Definition{
			Kind: kind,
			Name: val.TypeName(),
		}
	}
	if isType, ok := val.(Descriptive); ok {
		def.Description = isType.TypeDescription()
	}
	return def
}

type reflectField[T any] struct {
	Name  string
	Value T
	Field reflect.StructField
}

// findExpectedTypeName walks through Input wrappers to find the expected type
// name for ID-typed arguments. It handles Optional, DynamicOptional, and
// ArrayInput wrappers.
func findExpectedTypeName(input Input) string {
	// Direct check.
	if idTyped, ok := input.(interface{ ExpectedTypeName() string }); ok {
		if name := idTyped.ExpectedTypeName(); name != "" {
			return name
		}
	}
	// Unwrap via reflection for generic wrappers like Optional[ID[T]]
	// or ArrayInput[ID[T]] that we can't type-assert directly.
	v := reflect.ValueOf(input)
	switch v.Kind() {
	case reflect.Struct:
		for _, f := range v.Fields() {
			if !f.CanInterface() {
				continue
			}
			if inner, ok := f.Interface().(Input); ok {
				if name := findExpectedTypeName(inner); name != "" {
					return name
				}
			}
		}
	case reflect.Slice:
		// For ArrayInput[ID[T]], check the element type.
		elemType := v.Type().Elem()
		if elemType.Kind() == reflect.Struct || elemType.Kind() == reflect.Interface {
			zero := reflect.New(elemType).Elem()
			if zero.CanInterface() {
				if inner, ok := zero.Interface().(Input); ok {
					if name := findExpectedTypeName(inner); name != "" {
						return name
					}
				}
			}
		}
	}
	return ""
}

func InputSpecsForType(obj any, optIn bool) (InputSpecs, error) {
	fields, err := reflectFieldsForType(obj, optIn, builtinOrInput)
	if err != nil {
		return InputSpecs{}, err
	}
	specs := make([]InputSpec, len(fields))
	for i, field := range fields {
		name := field.Name
		fieldT := field.Field
		input := field.Value
		var inputDef Input
		if inputDefStr, hasDefault := fieldT.Tag.Lookup("default"); hasDefault {
			var err error
			inputDef, err = input.Decoder().DecodeInput(inputDefStr)
			if err != nil {
				return InputSpecs{}, fmt.Errorf("convert default value %q for arg %q: %w", inputDefStr, name, err)
			}
			if input.Type().NonNull {
				input = DynamicOptional{
					Elem: input,
				}
			}
		}
		spec := InputSpec{
			Name:               field.Name,
			Description:        field.Field.Tag.Get("doc"),
			Type:               input,
			Default:            inputDef,
			ExperimentalReason: field.Field.Tag.Get("experimental"),
			Sensitive:          field.Field.Tag.Get("sensitive") == "true",
			Internal:           field.Field.Tag.Get("internal") == "true",
		}
		// Add @expectedType directive for ID-typed arguments.
		// Walk through wrapper types (Optional, DynamicOptional, ArrayInput)
		// to find the underlying type and check for ExpectedTypeName.
		expectedTypeName := findExpectedTypeName(input)
		if expectedTypeName != "" {
			spec.Directives = append(spec.Directives, ExpectedTypeDirective(expectedTypeName))
		}
		if dep, ok := field.Field.Tag.Lookup("deprecated"); ok {
			reason := dep
			spec.DeprecatedReason = &reason
		}

		if spec.Description == "" && spec.DeprecatedReason != nil {
			spec.Description = deprecationDescription(*spec.DeprecatedReason)
		}
		if spec.Description == "" && spec.ExperimentalReason != "" {
			spec.Description = experimentalDescription(spec.ExperimentalReason)
		}
		specs[i] = spec
	}
	return NewInputSpecs(specs...), nil
}

func deprecationDescription(reason string) string {
	return fmt.Sprintf("DEPRECATED: %s", reason)
}

func experimentalDescription(reason string) string {
	return fmt.Sprintf("EXPERIMENTAL: %s", reason)
}

func reflectFieldsForType[T any](obj any, optIn bool, init func(any) (T, error)) ([]reflectField[T], error) {
	var fields []reflectField[T]
	objT := reflect.TypeOf(obj)
	if objT == nil {
		return nil, nil
	}
	if objT.Kind() == reflect.Pointer {
		objT = objT.Elem()
	}
	if objT.Kind() != reflect.Struct {
		return nil, fmt.Errorf("inputs must be a struct, got %T (%s)", obj, objT.Kind())
	}
	for fieldT := range objT.Fields() {
		if fieldT.Anonymous {
			fieldI := reflect.New(fieldT.Type).Elem().Interface()
			embeddedFields, err := reflectFieldsForType(fieldI, optIn, init)
			if err != nil {
				return nil, fmt.Errorf("embedded struct %q: %w", fieldT.Name, err)
			}
			fields = append(fields, embeddedFields...)
			continue
		}
		isField := optIn || fieldT.Tag.Get("field") == "true"
		if !isField {
			continue
		}
		name := fieldT.Tag.Get("name")
		if name == "" {
			name = strcase.ToLowerCamel(fieldT.Name)
		}
		if name == "" || name == "-" {
			continue
		}
		fieldI := reflect.New(fieldT.Type).Elem().Interface()
		if res, ok := fieldI.(AnyResult); ok {
			fieldI = res.Unwrap()
		}

		val, err := init(fieldI)
		if err != nil {
			return nil, fmt.Errorf("arg %q: %w", name, err)
		}
		fields = append(fields, reflectField[T]{
			Name:  name,
			Value: val,
			Field: fieldT,
		})
	}
	return fields, nil
}

func getField(
	ctx context.Context,
	obj any,
	optIn bool,
	fieldName string,
) (res AnyResult, found bool, rerr error) {
	defer func() {
		if err := recover(); err != nil {
			rerr = fmt.Errorf("get field %q: %s", fieldName, err)
		}
	}()
	objT := reflect.TypeOf(obj)
	if objT == nil {
		return nil, false, fmt.Errorf("get field %q: object is nil", fieldName)
	}
	objV := reflect.ValueOf(obj)
	if objT.Kind() == reflect.Pointer {
		// if objV.IsZero() {
		// 	return nil, false, nil
		// }
		objT = objT.Elem()
		objV = objV.Elem()
	}
	if objT.Kind() != reflect.Struct {
		return nil, false, fmt.Errorf("get field %q: object must be a struct, got %T (%s)", fieldName, obj, objT.Kind())
	}
	for i := range objT.NumField() {
		fieldT := objT.Field(i)
		if fieldT.Anonymous {
			fieldI := objV.Field(i).Interface()
			t, found, err := getField(ctx, fieldI, optIn, fieldName)
			if err != nil {
				return nil, false, fmt.Errorf("embedded struct %q: %w", fieldT.Name, err)
			}
			if found {
				return t, true, nil
			}
			continue
		}
		isField := optIn || fieldT.Tag.Get("field") == "true"
		if !isField {
			continue
		}
		name := fieldT.Tag.Get("name")
		if name == "" && isField {
			name = strcase.ToLowerCamel(fieldT.Name)
		}
		if name == "" || name == "-" {
			continue
		}
		if name == fieldName {
			val := objV.Field(i).Interface()

			if val, ok := val.(AnyResult); ok {
				return val, true, nil
			}

			t, err := builtinOrTyped(val)
			if err != nil {
				return nil, false, fmt.Errorf("get field %q: %w", name, err)
			}
			if !t.Type().NonNull && objV.Field(i).IsZero() {
				return nil, true, nil
			}

			retVal, err := NewResultForCurrentCall(ctx, t)
			if err != nil {
				return nil, false, fmt.Errorf("get field %q: %w", name, err)
			}

			return retVal, true, nil
		}
	}
	return nil, false, nil
}

func (specs InputSpecs) Decode(inputs map[string]Input, dest any, view call.View) error {
	destT := reflect.TypeOf(dest).Elem()
	destV := reflect.ValueOf(dest).Elem()
	if destT == nil {
		return nil
	}
	if destT.Kind() != reflect.Struct {
		return fmt.Errorf("inputs must be a struct, got %T (%s)", dest, destT.Kind())
	}
	for i := range destT.NumField() {
		fieldT := destT.Field(i)
		fieldV := destV.Field(i)
		if fieldT.Anonymous {
			// embedded struct
			val := reflect.New(fieldT.Type)
			if err := specs.Decode(inputs, val.Interface(), view); err != nil {
				return err
			}
			fieldV.Set(val.Elem())
			continue
		}
		name := fieldT.Tag.Get("name")
		if name == "" {
			name = strcase.ToLowerCamel(fieldT.Name)
		}
		if name == "-" {
			continue
		}
		spec, found := specs.Input(name, view)
		if !found {
			continue
		}
		val, isProvided := inputs[spec.Name]
		isNullable := !spec.Type.Type().NonNull
		if !isProvided {
			if isNullable {
				// defaults are applied before we get here, so if it's still not here,
				// it's really not set
				continue
			}
			return fmt.Errorf("missing required input: %q", spec.Name)
		}
		if err := assign(fieldV, val); err != nil {
			return fmt.Errorf("assign input %q (%T) as %+v (%T): %w",
				spec.Name,
				fieldV.Interface(),
				val,
				val,
				err,
			)
		}
	}
	return nil
}

func assign(field reflect.Value, val any) error {
	if reflect.TypeOf(val).AssignableTo(field.Type()) {
		field.Set(reflect.ValueOf(val))
		return nil
	} else if dest, ok := nullableDestination(field); ok {
		return dest.setFromValue(val)
	} else if setter, ok := val.(Setter); ok {
		err := setter.SetField(field)
		if err != nil {
			return fmt.Errorf("assign: Setter.SetField %T to %s: %w", val, field.Type(), err)
		}
		return nil
	} else {
		return fmt.Errorf("assign: cannot assign %T to %s", val, field.Type())
	}
}

func appendAssign(slice reflect.Value, val any) error {
	if slice.Kind() != reflect.Slice {
		return fmt.Errorf("appendAssign: expected slice, got %v", slice.Kind())
	}
	if reflect.TypeOf(val).AssignableTo(slice.Type().Elem()) {
		slice.Set(reflect.Append(slice, reflect.ValueOf(val)))
		return nil
	} else if setter, ok := val.(Setter); ok {
		dst := reflect.New(slice.Type().Elem()).Elem()
		if err := setter.SetField(dst); err != nil {
			return fmt.Errorf("appendAssign: Setter.SetField: %w", err)
		}
		slice.Set(reflect.Append(slice, dst))
		return nil
	} else {
		return fmt.Errorf("appendAssign: cannot assign %T to %s", val, slice.Type())
	}
}
