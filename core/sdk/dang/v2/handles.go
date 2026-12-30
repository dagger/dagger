package dangv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sync"
	"weak"

	"github.com/Khan/genqlient/graphql"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/zeebo/xxh3"

	"github.com/dagger/dagger/core"
)

// A Dang module's own objects arrive in a function call as their engine IDs
// rather than as their fields. The SDK builds an object in Dang from the
// engine's fields, shares it among the calls using it that share a module
// evaluation, and sends it back as its ID while nothing has changed it.

// builtObjects shares the objects built in one evaluation among the calls using
// them. An object is found again for as long as anything references it, a
// running call or an object that holds it, and is freed with the last of those:
// nothing is kept that isn't in use. Calls that want an object not yet built
// share one build.
type builtObjects struct {
	mu      sync.Mutex
	objects map[string]weak.Pointer[dang.Object]
	builds  map[string]*objectBuild
}

type objectBuild struct {
	// done is closed once obj, err and ownerCanceled are set.
	done chan struct{}
	obj  *dang.Object
	err  error
	// ownerCanceled says the build failed once the call running it was
	// canceled.
	ownerCanceled bool
}

func newBuiltObjects() *builtObjects {
	return &builtObjects{objects: map[string]weak.Pointer[dang.Object]{}, builds: map[string]*objectBuild{}}
}

// get returns the object for key, building it if none is in use.
func (b *builtObjects) get(ctx context.Context, key string, build func() (*dang.Object, error)) (*dang.Object, error) {
	for {
		b.mu.Lock()
		if obj := b.objects[key].Value(); obj != nil {
			b.mu.Unlock()
			return obj, nil
		}
		running, joined := b.builds[key]
		if !joined {
			running = &objectBuild{done: make(chan struct{})}
			b.builds[key] = running
			b.mu.Unlock()
			return b.run(ctx, key, running, build)
		}
		b.mu.Unlock()
		select {
		case <-running.done:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		// A build that failed once its own call was canceled says nothing about
		// this one, which builds again.
		if running.ownerCanceled && ctx.Err() == nil {
			continue
		}
		return running.obj, running.err
	}
}

func (b *builtObjects) run(ctx context.Context, key string, running *objectBuild, build func() (*dang.Object, error)) (*dang.Object, error) {
	returned := false
	defer func() {
		if !returned {
			// The panic goes on to its caller; those waiting get an error.
			running.obj, running.err = nil, errors.New("building the object panicked")
		}
		b.mu.Lock()
		delete(b.builds, key)
		if running.err == nil {
			ptr := weak.Make(running.obj)
			b.objects[key] = ptr
			goruntime.AddCleanup(running.obj, func(ptr weak.Pointer[dang.Object]) { b.forget(key, ptr) }, ptr)
		}
		b.mu.Unlock()
		close(running.done)
	}()
	running.obj, running.err = build()
	running.ownerCanceled = running.err != nil && ctx.Err() != nil
	returned = true
	return running.obj, running.err
}

// forget drops the entry for a freed object, unless another has taken its place.
func (b *builtObjects) forget(key string, ptr weak.Pointer[dang.Object]) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objects[key] == ptr {
		delete(b.objects, key)
	}
}

// A handle is an object the engine can name: one built from an ID, whether the
// engine handed it to the function as its receiver or an argument, returned it
// from a call, or had it stored in a field of another object. An object built
// inline, in a handle's fields or by the module, is a plain value.
//
// dangHandles maps each handle to its ID, for as long as it is in use.
var dangHandles sync.Map // weak.Pointer[dang.Object] -> string

func rememberDangHandle(obj *dang.Object, id string) {
	key := weak.Make(obj)
	if _, known := dangHandles.LoadOrStore(key, id); !known {
		goruntime.AddCleanup(obj, func(key weak.Pointer[dang.Object]) { dangHandles.Delete(key) }, key)
	}
}

// dangHandleID returns the ID of the engine object obj still is: obj, or the
// object obj is an unchanged copy of, was built from it.
func dangHandleID(obj *dang.Object) (string, bool) {
	for o := obj; o != nil && o.Mod == obj.Mod; o = o.Parent {
		if id, ok := dangHandles.Load(weak.Make(o)); ok {
			return id.(string), true
		}
		// A copy holds only what was written to it: a method's receiver is an
		// empty one, a changed object is not.
		if len(o.Values) > 0 {
			break
		}
	}
	return "", false
}

// convertHandle returns the value of the module's type modType that id names:
// the object itself, or, for an object that is not the module's own, which a
// field of another module's object can hold, the engine object, with none of
// its private fields read.
func (c dangConverter) convertHandle(ctx context.Context, id string, modType *dang.Type) (dang.Value, error) {
	val, err := c.convertOwnHandle(ctx, id, modType)
	if errors.Is(err, core.ErrNotOwnObject) {
		return c.convertObjectID(ctx, id, modType)
	}
	return val, err
}

// convertOwnHandle returns the module's own object of type modType that id
// names.
func (c dangConverter) convertOwnHandle(ctx context.Context, id string, modType *dang.Type) (dang.Value, error) {
	build := func() (*dang.Object, error) {
		// Building reads the object; its class body calls in place, as ever.
		ctx := dang.ContextWithMethodDispatch(ctx, nil)
		fields, err := c.readObject(ctx, modType.Named, id)
		if err != nil {
			return nil, err
		}
		received, err := receivedEngineFields(fields)
		if err != nil {
			return nil, err
		}
		conv := c
		conv.objects = map[receivedObjectKey]dang.Value{}
		val, err := conv.convertObject(ctx, received, modType)
		if err != nil {
			return nil, err
		}
		obj, ok := val.(*dang.Object)
		if !ok {
			return nil, fmt.Errorf("expected an object for %s, got %T", modType.Named, val)
		}
		rememberDangHandle(obj, id)
		return obj, nil
	}

	// An ID is built as the type it is declared, which the build checks.
	typed := modType.Named + "\x00" + id
	if c.built == nil {
		if val, ok := c.handles.Load(typed); ok {
			return val.(dang.Value), nil
		}
		obj, err := build()
		if err != nil {
			return nil, err
		}
		kept, _ := c.handles.LoadOrStore(typed, obj)
		return kept.(dang.Value), nil
	}
	obj, err := c.built.get(ctx, typed, build)
	if err != nil {
		return nil, err
	}
	return obj, nil
}

// receivedEngineFields gives the engine's field values the form a call's JSON
// decodes to, with equal objects as one. It copies them: the engine keeps its
// own.
func receivedEngineFields(fields map[string]any) (*receivedObject, error) {
	val, err := jsonForm(fields)
	if err != nil {
		return nil, err
	}
	in := receivedInterner{objects: map[xxh3.Uint128][]*receivedObject{}}
	interned, _ := in.intern(val)
	obj, ok := interned.(*receivedObject)
	if !ok {
		return nil, fmt.Errorf("expected an object, got %T", interned)
	}
	return obj, nil
}

func jsonForm(val any) (any, error) {
	switch v := val.(type) {
	case nil, bool, string, json.Number:
		return v, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, field := range v {
			converted, err := jsonForm(field)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", name, err)
			}
			out[name] = converted
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			converted, err := jsonForm(item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			out[i] = converted
		}
		return out, nil
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err != nil {
			return nil, err
		}
		return jsonForm(decoded)
	}
}

// encodeDangResult is what a function's result val marshals to as JSON: as val
// marshals itself, except that an object still equal to an engine object is
// that object's ID, that an engine value's ID is asked for with the call's
// context, and that a function which would be lost is refused. env is the
// module's scope.
func encodeDangResult(ctx context.Context, env dang.ValueScope, val dang.Value) (any, error) {
	return dangResultEncoder{env: env}.encode(ctx, val)
}

// dangResultEncoder is one run of encodeDangResult.
type dangResultEncoder struct {
	env dang.ValueScope
	// within are the objects around the value being encoded, outermost first.
	// A type's statics can hold themselves (`self { let all = [self] }`), and
	// every way back to a value goes through an object. Following one would
	// never end, which kills the engine.
	within []*dang.Object
}

func (e dangResultEncoder) encode(ctx context.Context, val dang.Value) (any, error) {
	switch v := val.(type) {
	case *dang.Object:
		if id, ok := dangHandleID(v); ok {
			return id, nil
		}
		if slices.Contains(e.within, v) {
			return nil, fmt.Errorf("%s contains itself, which the engine cannot store", v.Mod)
		}
		constructor, err := e.constructor(ctx, v)
		if err != nil {
			return nil, err
		}
		var types []dang.Node
		if constructor != nil {
			types, _ = splitTypeDeclarations(constructor.ObjectBodyForms)
		}
		inner := e
		inner.within = append(slices.Clip(e.within), v)
		fields := map[string]any{}
		for _, kv := range v.Bindings(dang.PrivateVisibility) {
			// Evaluating the class body declares the types in it again, and
			// binds the object's methods. Neither is data.
			if slices.ContainsFunc(types, func(decl dang.Node) bool {
				return slices.Contains(decl.DeclaredSymbols(), kv.Key)
			}) {
				continue
			}
			if fn, isFn := kv.Value.(dang.Callable); isFn {
				if err := checkRebuilt(v, constructor, kv.Key, fn); err != nil {
					return nil, fmt.Errorf("field %q: %w", kv.Key, err)
				}
				continue
			}
			encoded, err := inner.encode(ctx, kv.Value)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", kv.Key, err)
			}
			fields[kv.Key] = encoded
		}
		return fields, nil
	case dang.ListValue:
		items := make([]any, len(v.Elements))
		for i, item := range v.Elements {
			encoded, err := e.encode(ctx, item)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			items[i] = encoded
		}
		return items, nil
	case dang.MapValue:
		entries := orderedResult{keys: v.Keys, values: make(map[string]any, len(v.Keys))}
		for _, key := range v.Keys {
			encoded, err := e.encode(ctx, v.Entries[key])
			if err != nil {
				return nil, fmt.Errorf("entry %q: %w", key, err)
			}
			entries.values[key] = encoded
		}
		return entries, nil
	case dang.GraphQLValue:
		return v.ID(ctx)
	case dang.Callable:
		// Dang refuses to marshal one too, but its error doesn't name it.
		return nil, functionNotStored(v)
	default:
		return v, nil
	}
}

func functionNotStored(fn dang.Callable) error {
	return fmt.Errorf("%s is a function, which the engine cannot store", fn)
}

// constructor finds the constructor of obj's type, or nil: that of a type
// declared in another's body is bound on the object obj is in.
func (e dangResultEncoder) constructor(ctx context.Context, obj *dang.Object) (*dang.ConstructorFunction, error) {
	typ, ok := obj.Mod.(*dang.Type)
	if !ok || typ.Named == "" {
		return nil, nil
	}
	for _, outer := range slices.Backward(e.within) {
		if constructor, ok := boundConstructor(outer, typ); ok {
			return constructor, nil
		}
	}
	return dangConstructor(ctx, e.env, typ)
}

// checkRebuilt reports an error unless fn, which obj's field or method name
// holds, is what rebuilding obj from its stored fields makes again: a method,
// or a field's default. Any other function would be lost without a word.
func checkRebuilt(obj *dang.Object, constructor *dang.ConstructorFunction, name string, fn dang.Callable) error {
	var decl *dang.FieldDecl
	if constructor != nil {
		for _, form := range constructor.ObjectBodyForms {
			if field, ok := form.(*dang.FieldDecl); ok && field.Name.Name == name {
				decl = field
			}
		}
	}
	if decl == nil {
		// Not a field, as far as can be told: a record has no methods, and a
		// block field is known without its declaration.
		typ, ok := obj.Mod.(*dang.Type)
		if !ok || typ.Named == "" || typ.IsBlockField(name) {
			return functionNotStored(fn)
		}
		switch fn.(type) {
		case dang.FunctionValue, *dang.ConstructorFunction:
			return nil
		}
		return functionNotStored(fn)
	}

	value := decl.Value
	for {
		coerce, ok := value.(*dang.Coerce)
		if !ok {
			break
		}
		value = coerce.Expr
	}
	if _, isMethod := value.(*dang.FunDecl); isMethod {
		return nil
	}

	// Writing a field leaves the object as it was made at the root, with what
	// was written since above it.
	root := obj
	var writes []*dang.Object
	for root.Parent != nil && root.Parent.Mod == root.Mod {
		writes = append(writes, root)
		root = root.Parent
	}
	written := func(name string) bool {
		return slices.ContainsFunc(writes, func(o *dang.Object) bool {
			_, ok := o.LookupLocal(name)
			return ok
		})
	}
	if value == nil || written(name) {
		return functionNotStored(fn)
	}
	if !decl.BlockField {
		// The default, unless a caller of the constructor can give another.
		if constructor.NewBody == nil && slices.Contains(constructor.Parameters, decl) {
			return functionNotStored(fn)
		}
		return nil
	}
	if constructor.NewBody == nil {
		block, _ := value.(*dang.BlockArg)
		given, ok := fn.(dang.FunctionValue)
		if !ok || block == nil || given.FnType != block.Inferred {
			return functionNotStored(fn)
		}
		// Another object's default block reads that object's fields.
		if self, _ := given.Closure.Self(); self != dang.Value(root) {
			return functionNotStored(fn)
		}
	}
	// A default block keeps reading the fields the object was made with, where
	// a rebuilt one would read them as they are now.
	for _, read := range value.ReferencedSymbols() {
		if written(read) {
			return fmt.Errorf("its default block reads %q, which has changed since the object was made, so the engine cannot store it", read)
		}
	}
	return nil
}

// orderedResult is a JSON object whose keys keep their order, as a Dang map's
// do.
type orderedResult struct {
	keys   []string
	values map[string]any
}

func (o orderedResult) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		val, err := json.Marshal(o.values[k])
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

type dangCallClientKey struct{}

// dangCallClient is the engine connection of the call running, taken from its
// context. A module's evaluation queries with it, so that the calls sharing the
// evaluation each query on their own connection.
type dangCallClient struct{}

func withDangCallClient(ctx context.Context, client graphql.Client) context.Context {
	return context.WithValue(ctx, dangCallClientKey{}, client)
}

func (dangCallClient) MakeRequest(ctx context.Context, req *graphql.Request, resp *graphql.Response) error {
	client, ok := ctx.Value(dangCallClientKey{}).(graphql.Client)
	if !ok {
		return errors.New("no engine connection in the context of this Dang query")
	}
	return client.MakeRequest(ctx, req, resp)
}

// dangDeclarationsOnly reports whether the module source in dir only declares,
// so that evaluating it once or again for each call comes to the same: no
// top-level value or statement, and no statement in a type body, which runs
// each time an object is built. A type body's field values are computed once for
// an object and kept with it. (Dang does not prepare a source with scalars or
// self blocks, which is evaluated for each call.)
func dangDeclarationsOnly(ctx context.Context, dir string) bool {
	files, complete := readDangSourceFiles(dir)
	if !complete || len(files) == 0 {
		return false
	}
	for _, file := range files {
		block, err := parseDangSource(ctx, filepath.Join(dir, file.name))
		if err != nil {
			return false
		}
		for _, form := range block.Forms {
			switch decl := form.(type) {
			case *dang.ObjectDecl:
				if !dangTypeBodyDeclaresOnly(decl.Value) {
					return false
				}
			case *dang.InterfaceDecl, *dang.EnumDecl, *dang.UnionDecl, *dang.DirectiveDecl, *dang.ImportDecl:
			case *dang.FieldDecl:
				if _, isFunction := decl.Value.(*dang.FunDecl); !isFunction {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func dangTypeBodyDeclaresOnly(body *dang.Block) bool {
	if body == nil {
		return true
	}
	for _, form := range body.Forms {
		switch form.(type) {
		case *dang.FieldDecl, *dang.NewConstructorDecl:
		default:
			return false
		}
	}
	return true
}
