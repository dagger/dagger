package dangv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
	"github.com/vito/dang/v2/pkg/introspection"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql/call"
)

// An object that arrives as an ID is built once for the calls sharing an
// evaluation, and by each call that has an evaluation of its own.
func TestHandleBuiltOnce(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte("type Box {\n  pub name: String!\n}\n"), 0o600))
	env, err := dang.RunDir(ctx, dir, false)
	require.NoError(t, err)
	box, found, err := env.Lookup(ctx, "Box")
	require.NoError(t, err)
	require.True(t, found)
	constructor := box.(*dang.ConstructorFunction)

	reads := 0
	receive := func(built *builtObjects) *dang.Object {
		conv := dangConverter{
			env:     constructor.Closure,
			objects: map[receivedObjectKey]dang.Value{},
			local:   collectDangLocalTypes(env),
			built:   built,
			handles: &sync.Map{},
			readObject: func(_ context.Context, typeName, id string) (map[string]any, error) {
				reads++
				return map[string]any{"name": typeName + " " + id}, nil
			},
		}
		val, err := conv.convert(ctx, "box-id", hm.NonNullType{Type: constructor.ObjectType})
		require.NoError(t, err)
		return val.(*dang.Object)
	}

	built := newBuiltObjects()
	first := receive(built)
	require.Same(t, first, receive(built))
	require.Equal(t, 1, reads)
	id, ok := dangHandleID(first)
	require.True(t, ok)
	require.Equal(t, "box-id", id)

	require.NotSame(t, receive(nil), receive(nil))
	require.Equal(t, 3, reads)
}

// An ID built as one type is not handed out as another, in a call with an
// evaluation of its own as in a shared one.
func TestHandleKeptByType(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte("type Box {}\n\ntype Lid {}\n"), 0o600))
	env, err := dang.RunDir(ctx, dir, false)
	require.NoError(t, err)
	typeOf := func(name string) *dang.Type {
		found, ok, err := env.Lookup(ctx, name)
		require.NoError(t, err)
		require.True(t, ok)
		return found.(*dang.ConstructorFunction).ObjectType
	}
	for name, built := range map[string]*builtObjects{"shared": newBuiltObjects(), "per call": nil} {
		t.Run(name, func(t *testing.T) {
			conv := dangConverter{
				env:     env,
				objects: map[receivedObjectKey]dang.Value{},
				local:   collectDangLocalTypes(env),
				built:   built,
				handles: &sync.Map{},
				readObject: func(_ context.Context, typeName, id string) (map[string]any, error) {
					if typeName != "Box" {
						return nil, errors.New("not a " + typeName)
					}
					return map[string]any{}, nil
				},
			}
			_, err := conv.convertHandle(ctx, "box-id", typeOf("Box"))
			require.NoError(t, err)
			_, err = conv.convertHandle(ctx, "box-id", typeOf("Lid"))
			require.ErrorContains(t, err, "not a Lid")
		})
	}
}

// A field of another module's object can hold the ID of an object that is not
// this module's own, though its type has the name of one that is. It is the
// engine object, none of its fields read, and goes back as the same ID.
func TestHandleNotOwnIsEngineObject(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte("type Box {}\n\ntype Keeper {\n  pub held: Box!\n}\n"), 0o600))
	env, err := dang.RunDir(ctx, dir, false)
	require.NoError(t, err)
	keeper, found, err := env.Lookup(ctx, "Keeper")
	require.NoError(t, err)
	require.True(t, found)
	constructor := keeper.(*dang.ConstructorFunction)
	// failingClient rejects every request, so the held object is neither read
	// nor loaded.
	scope := constructor.Closure
	scope.Bind("node", dang.GraphQLFunction{
		Name:   "node",
		Field:  &introspection.Field{Name: "node"},
		Client: failingClient{},
		Schema: contractTestSchema(),
	}, dang.PublicVisibility)
	held, err := call.NewEngineResultID(7, call.NewType(&ast.Type{NamedType: "Box", NonNull: true})).Encode()
	require.NoError(t, err)

	for name, built := range map[string]*builtObjects{"shared": newBuiltObjects(), "per call": nil} {
		t.Run(name, func(t *testing.T) {
			conv := dangConverter{
				env:     scope,
				objects: map[receivedObjectKey]dang.Value{},
				local:   collectDangLocalTypes(env),
				built:   built,
				handles: &sync.Map{},
				readObject: func(_ context.Context, typeName, _ string) (map[string]any, error) {
					if typeName == "Box" {
						return nil, fmt.Errorf("Box is %w %q", core.ErrNotOwnObject, "mine")
					}
					return map[string]any{"held": held}, nil
				},
			}
			val, err := conv.convert(ctx, "keeper-id", hm.NonNullType{Type: constructor.ObjectType})
			require.NoError(t, err)
			got, found, err := val.(*dang.Object).Lookup(ctx, "held")
			require.NoError(t, err)
			require.True(t, found)
			require.IsType(t, dang.GraphQLValue{}, got)
			id, err := got.(dang.GraphQLValue).ID(ctx)
			require.NoError(t, err)
			require.Equal(t, held, id)
		})
	}
}

// An object of a type that declares a type in its body holds that type's
// constructor, whose closure holds the object. It is not data: encoding it as
// such once recursed until the engine died of a stack overflow.
func TestEncodeResultLeavesOutConstructors(t *testing.T) {
	ctx := context.Background()
	construct := func(t *testing.T, source string) (dang.ValueScope, *dang.ConstructorFunction, dang.Value) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte(source), 0o600))
		env, err := dang.RunDir(ctx, dir, false)
		require.NoError(t, err)
		nest, found, err := env.Lookup(ctx, "Nest")
		require.NoError(t, err)
		require.True(t, found)
		constructor := nest.(*dang.ConstructorFunction)
		val, err := constructor.Call(ctx, env, map[string]dang.Value{})
		require.NoError(t, err)
		return env, constructor, val
	}

	t.Run("nested type", func(t *testing.T) {
		env, constructor, val := construct(t, "type Nest {\n  type Inner {\n    x: Int!\n  }\n  let held = Inner(3)\n  got: Int! { held.x + Inner(4).x }\n}\n")
		encoded, err := encodeDangResult(ctx, val)
		require.NoError(t, err)
		data, err := json.Marshal(encoded)
		require.NoError(t, err)
		require.JSONEq(t, `{"held": {"x": 3}}`, string(data))

		// Received again, it still has the type.
		received, err := decodeReceivedJSON(data)
		require.NoError(t, err)
		conv := dangConverter{env: constructor.Closure, objects: map[receivedObjectKey]dang.Value{}}
		rebuilt, err := conv.convert(ctx, received, hm.NonNullType{Type: constructor.ObjectType})
		require.NoError(t, err)
		got, err := (&dang.Select{
			Receiver: &dang.ValueNode{Val: rebuilt},
			Field:    &dang.Symbol{Name: "got", AutoCall: true},
			AutoCall: true,
		}).Eval(ctx, env)
		require.NoError(t, err)
		require.Equal(t, dang.IntValue{Val: 7}, got)
	})

	t.Run("list of constructors", func(t *testing.T) {
		_, _, val := construct(t, "type Nest {\n  type Inner {\n    x: Int!\n  }\n  let makers = [&Inner]\n}\n")
		_, err := encodeDangResult(ctx, val)
		require.EqualError(t, err, `field "makers": item 0: constructor:Inner is a function, which the engine cannot store`)
	})
}

// A type's statics can hold themselves. A result that does is refused, as
// following it would recurse until the engine died of a stack overflow. An
// object held several times side by side is no cycle.
func TestEncodeResultRefusesCycles(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(32 << 20))

	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		static string
		want   string
		err    string
	}{
		{"list", `[self]`, "", `item 0: field "held": item 0: Reg contains itself, which the engine cannot store`},
		{"map", `["me": self]`, "", `item 0: field "held": entry "me": Reg contains itself, which the engine cannot store`},
		{"record", `{{me: self}}`, "", `item 0: field "held": field "me": Reg contains itself, which the engine cannot store`},
		{"no cycle", `1`, `[{"held": 1}, {"held": 1}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// A scalar's name is its statics as a value.
			source := "scalar Reg {\n  self {\n    let held = " + tc.static + "\n  }\n}\nlet all = [Reg, Reg]\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte(source), 0o600))
			env, err := dang.RunDir(ctx, dir, false)
			require.NoError(t, err)
			val, found, err := env.Lookup(ctx, "all")
			require.NoError(t, err)
			require.True(t, found)
			encoded, err := encodeDangResult(ctx, val)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			data, err := json.Marshal(encoded)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(data))
		})
	}
}

// A built object is shared for as long as anything references it, a call or an
// object holding it, and built again once nothing does.
func TestBuiltObjectsWhileInUse(t *testing.T) {
	boxType := dang.NewType("Box", dang.ObjectKind)
	built := newBuiltObjects()
	builds := map[string]int{}
	get := func(name string, holds ...*dang.Object) *dang.Object {
		obj, err := built.get(context.Background(), name, func() (*dang.Object, error) {
			builds[name]++
			obj := dang.NewObject(boxType)
			for i, held := range holds {
				obj.Bind(fmt.Sprintf("held%d", i), held, dang.PrivateVisibility)
			}
			return obj, nil
		})
		require.NoError(t, err)
		return obj
	}

	holder := get("holder", get("child"))
	goruntime.GC()
	require.Same(t, holder, get("holder"))
	get("child")
	require.Equal(t, map[string]int{"holder": 1, "child": 1}, builds, "a holder keeps what it holds")
	goruntime.KeepAlive(holder)

	goruntime.GC()
	get("holder")
	get("child")
	require.Equal(t, map[string]int{"holder": 2, "child": 2}, builds)
}

// Calls that want an object while it is built share the build.
func TestBuiltObjectsJoinedBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		built := newBuiltObjects()
		release := make(chan struct{})
		builds := 0
		results := make(chan *dang.Object)
		want := func() {
			obj, err := built.get(context.Background(), "box", func() (*dang.Object, error) {
				builds++
				<-release
				return dang.NewObject(dang.NewType("Box", dang.ObjectKind)), nil
			})
			assert.NoError(t, err)
			results <- obj
		}
		go want()
		go want()
		// One is building and the other has joined it.
		synctest.Wait()
		close(release)

		first, second := <-results, <-results
		require.Same(t, first, second)
		require.Equal(t, 1, builds)
	})
}
