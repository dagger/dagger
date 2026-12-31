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
		encoded, err := encodeDangResult(ctx, env, val)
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
		env, _, val := construct(t, "type Nest {\n  type Inner {\n    x: Int!\n  }\n  let makers = [&Inner]\n}\n")
		_, err := encodeDangResult(ctx, env, val)
		require.EqualError(t, err, `field "makers": item 0: constructor:Inner is a function, which the engine cannot store`)
	})
}

// Encoding an object and rebuilding it leaves what it answers as it was, or
// encoding fails: nothing the object holds is lost without a word.
func TestResultRoundTrip(t *testing.T) {
	ctx := context.Background()
	const wrapper = `
type Wrapper {
  text: String!
  prefix: String! = "p"
  &render(t: String!): String! = { t => prefix + t }
  got: String! { render(text) }
  withRender(&fn(t: String!): String!): Wrapper! { render = &fn; self }
  withText(text: String!): Wrapper! { self.text = text; self }
  withPrefix(prefix: String!): Wrapper! { self.prefix = prefix; self }
}
`
	// Inner's methods read the n that Nest was made with.
	const nest = `
type Nest {
  n: Int!
  label: String! = ""
  type Inner {
    x: Int!
    scaled: Int! { x * n }
  }
  let held = Inner(3)
  got: Int! { held.scaled }
  withN(n: Int!): Nest! { self.n = n; self }
  withLabel(label: String!): Nest! { self.label = label; self }
  adopt(other: Nest!): Nest! { held = other.held; self }
}
`
	// shadowing is a Nest with an unrelated n, which body's Inner doesn't read.
	shadowing := func(inner string) string {
		return "type Nest {" + inner + `
  n: Int!
  let held = Inner(3)
  got: Int! { held.scaled }
  withN(n: Int!): Nest! { self.n = n; self }
  adopt(other: Nest!): Nest! { held = other.held; self }
}
`
	}
	const pick = `
let shout(s: String!): String! { s + "!" }
let ask(s: String!): String! { s + "?" }
type Pick {
  loud: Boolean! = false
  label: String! = ""
  let hook = if (loud) { &shout } else { &ask }
  got: String! { hook("x") }
  withLoud(loud: Boolean!): Pick! { self.loud = loud; self }
  withLabel(label: String!): Pick! { self.label = label; self }
}
`
	const report = `
type Src { text: String! }
let src = Src("x")
type Report {
  title: String!
  src: Src!
  type Section {
    title: String!
    text: String! { title + src.text }
  }
  let sections = [Section(title)]
  got: String! { sections.map { s => s.text }.join(",") }
  merge(other: Report!): Report! { sections += other.sections; self }
}
`
	const loudChanged = `field "hook": its default reads "loud", which has changed since the object was made, so the engine cannot store it`
	const nChanged = `Inner, declared in its body, reads "n", which has changed since the object was made, so the engine cannot store it`
	for _, tc := range []struct {
		name, source string
		// subject is the object, whose got is compared.
		subject string
		err     string
	}{
		{"default block", wrapper, `Wrapper("x")`, ""},
		{"default block, another field changed", wrapper, `Wrapper("x").withText("y")`, ""},
		{"default block, a field it reads given", wrapper, `Wrapper("x", "q")`, ""},
		{"default block, a field it reads changed", wrapper, `Wrapper("x").withPrefix("q")`,
			`field "render": its default reads "prefix", which has changed since the object was made, so the engine cannot store it`},
		{"block given", wrapper, `Wrapper("x") { t => "<" + t + ">" }`,
			`field "render": function([t]) is a function, which the engine cannot store`},
		{"block written", wrapper, `Wrapper("x").withRender { t => "<" + t + ">" }`,
			`field "render": function([t]) is a function, which the engine cannot store`},
		{"block of an object held", wrapper + "type Outer {\n  held: Wrapper!\n  got: String! { held.got }\n}\n", `Outer(Wrapper("x") { t => t })`,
			`field "held": field "render": function([t]) is a function, which the engine cannot store`},
		{"required block", "type W {\n  &render(t: String!): String!\n  got: String! { render(\"x\") }\n}\n", `W { t => t }`,
			`field "render": function([t]) is a function, which the engine cannot store`},
		{"function default", "let shout(s: String!): String! { s + \"!\" }\ntype W {\n  let hook = &shout\n  got: String! { hook(\"x\") }\n}\n", `W`, ""},
		{"function default that reads a field", pick, `Pick`, ""},
		{"function default that reads a field given", pick, `Pick(true)`, ""},
		{"function default that reads a field changed", pick, `Pick.withLoud(true)`, loudChanged},
		{"function default that reads a field set to what it was", pick, `Pick.withLoud(false)`, ""},
		{"function default, another field changed", pick, `Pick.withLabel("y")`, ""},
		{"function given to new", `let shout(s: String!): String! { s + "!" }
type W {
  &hook(s: String!): String! = { s => s }
  got: String! { hook("x") }
  new(&fn(s: String!): String!) { hook = &fn; self }
}
`, `W { s => shout(s) }`,
			`field "hook": function([s]) is a function, which the engine cannot store`},
		{"function written", "let shout(s: String!): String! { s + \"!\" }\nlet ask(s: String!): String! { s + \"?\" }\ntype W {\n  let hook = &shout\n  got: String! { hook(\"x\") }\n  asking: W! { hook = &ask; self }\n}\n", `W.asking`,
			`field "hook": function([s]) is a function, which the engine cannot store`},
		{"method written", "let shout(s: String!): String! { s + \"!\" }\ntype P {\n  name: String!\n  join(s: String!): String! { name + s }\n}\ntype W {\n  let hook = &shout\n  got: String! { hook(\"x\") }\n  joining(p: P!): W! { hook = &p.join; self }\n}\n", `W.joining(P("p"))`,
			`is a function, which the engine cannot store`},
		{"record of functions", "let shout(s: String!): String! { s + \"!\" }\ntype W {\n  let hooks = {{shout: &shout}}\n  got: String! { hooks.shout(\"x\") }\n}\n", `W`,
			`field "hooks": field "shout": function([s]) is a function, which the engine cannot store`},

		{"methods of a type declared in another", `
type Nest {
  type Inner {
    x: Int!
    double: Int! { x * 2 }
  }
  let held = Inner(3)
  let more = [Inner(4)]
  let keyed = ["k": Inner(5)]
  let record = {{inner: Inner(6)}}
  got: [Int]! { [held.double, more[0].double, keyed["k"].double, record.inner.double] }
}
`, `Nest`, ""},
		{"beside a type of the same name", `
type Inner {
  x: Int!
  double: Int! { x * 100 }
}
type Nest {
  type Inner {
    x: Int!
    double: Int! { x * 2 }
  }
  let held = Inner(3)
  got: Int! { held.double }
}
`, `Nest`, ""},
		{"nested types using each other", `
type Nest {
  type Inner {
    x: Int!
    pair: Pair! { Pair(self, Inner(x + 1)) }
  }
  type Pair {
    a: Inner!
    b: Inner!
    sum: Int! { a.x + b.x }
  }
  let held = Inner(3).pair
  got: Int! { held.sum + 10 * held.b.pair.sum }
}
`, `Nest`, ""},
		{"nested type reading its object", `
type Nest {
  n: Int!
  type Inner {
    x: Int!
    scaled: Int! { x * n }
  }
  let held = Inner(3)
  got: Int! { held.scaled }
}
type Both {
  a: Nest!
  b: Nest!
  got: Int! { a.got + 1000 * b.got }
}
`, `Both(Nest(2), Nest(5))`, ""},
		{"nested type, a field it reads changed", nest, `Nest(2).withN(5)`, nChanged},
		{"nested type, a field it reads set to what it was", nest, `Nest(2).withN(2)`, ""},
		{"nested type, another field changed", nest, `Nest(2).withLabel("y")`, ""},
		{"nested object made after the change", `
type Nest {
  n: Int!
  type Inner {
    x: Int!
    scaled: Int! { x * n }
  }
  got: Int! { Inner(3).scaled }
  withN(n: Int!): Nest! { self.n = n; self }
}
`, `Nest(2).withN(5)`, nChanged},
		{"nested object of another object", nest, `Nest(5).adopt(Nest(2))`,
			`field "held": it belongs to another Nest, whose "n" its methods read, so the engine cannot store it here`},
		{"nested object of an equal object", nest, `Nest(2).adopt(Nest(2))`, ""},
		{"nested object reading nothing, of another object", shadowing(`type Inner {
 x: Int!
 scaled: Int! { x * 2 }
}`), `Nest(5).adopt(Nest(2))`, ""},
		{"nested type with a field of the same name", shadowing(`type Inner {
 x: Int!
 n: Int! = 2
 scaled: Int! { x * n }
}`), `Nest(2).withN(5)`, ""},
		{"nested type with an argument of the same name", shadowing(`type Inner {
 x: Int!
 by(n: Int!): Int! { x * n }
 scaled: Int! { by(2) }
}`), `Nest(2).withN(5)`, ""},
		{"nested type with a local of the same name", shadowing(`type Inner {
 x: Int!
 scaled: Int! {
 let n = 2
 [x].map { x => x * n }.length + x * n
 }
}`), `Nest(2).withN(5)`, ""},
		{"nested type with a block argument of the same name", shadowing(`type Inner {
 x: Int!
 scaled: Int! { [x].map { n => n * 2 }.length }
}`), `Nest(2).withN(5)`, ""},
		{"nested type, an argument's default reads the field", shadowing(`type Inner {
 x: Int!
 by(k: Int! = n): Int! { x * k }
 scaled: Int! { by }
}`), `Nest(2).withN(5)`, nChanged},
		{"nested type, the field read before a local of its name", shadowing(`type Inner {
 x: Int!
 scaled: Int! {
 let m = n
 let n = 1
 x * m * n
 }
}`), `Nest(2).withN(5)`, nChanged},
		{"nested object of another object, reading it through another type", `
type Nest {
  n: Int!
  type Inner {
    x: Int!
    scaled: Int! { Scale(x).scaled }
  }
  type Scale {
    x: Int!
    scaled: Int! { x * n }
  }
  let held = Inner(3)
  got: Int! { held.scaled }
  adopt(other: Nest!): Nest! { held = other.held; self }
}
`, `Nest(5).adopt(Nest(2))`, `field "held": it belongs to another Nest, whose "n" its methods read, so the engine cannot store it here`},
		{"nested two deep, a field the innermost reads changed", `
type Nest {
  n: Int!
  type Mid {
    x: Int!
    type Leaf {
      y: Int!
      scaled: Int! { y * n }
    }
    let leaf = Leaf(3)
    got: Int! { leaf.scaled }
  }
  let mid = Mid(1)
  got: Int! { mid.got }
  withN(n: Int!): Nest! { self.n = n; self }
}
`, `Nest(2).withN(5)`, `Mid, declared in its body, reads "n", which has changed since the object was made, so the engine cannot store it`},
		{"nested two deep", `
type Nest {
  type Mid {
    n: Int!
    type Leaf {
      x: Int!
      scaled: Int! { x * n }
    }
    let leaf = Leaf(3)
    got: Int! { leaf.scaled }
  }
  let mids = [Mid(2), Mid(5)]
  got: [Int]! { [mids[0].got, mids[1].got] }
}
`, `Nest`, ""},
		{"nested enum and scalar", `
type Nest {
  enum Mode { ON OFF }
  scalar Reg {
    self {
      let size: Int! = 4
    }
  }
  let mode = Mode.OFF
  got: [String!]! { [toString(mode), toString(Mode.values), toString(Reg.size)] }
}
`, `Nest`, ""},
		{"nested generic type", `
type Nest {
  type Box[a] {
    value: a
    twice: [a]! { [value, value] }
  }
  let held = Box(3)
  got: Int! { held.twice.length * 10 + held.value }
}
`, `Nest`, ""},
		{"nested generic type using a larger instance of itself", `
type Nest {
  type Tree[a] {
    value: a
    more: Tree[[a]] = null
    depth: Int! { if (more == null) { 1 } else { 1 + more.depth } }
  }
  let held = Tree(3, Tree([4], Tree([[5]])))
  got: Int! { held.depth * 10 + held.value }
}
`, `Nest`, ""},
		{"nested object of another object, both holding the same object", report, `Report("a", src).merge(Report("b", src))`, ""},
		{"nested object of another object, each holding an equal one", report, `Report("a", Src("x")).merge(Report("b", Src("x")))`,
			`it belongs to another Report, whose "src" its methods read, so the engine cannot store it here`},
		{"nested object of another object, each holding a different one", report, `Report("a", Src("x")).merge(Report("b", Src("y")))`,
			`it belongs to another Report, whose "src" its methods read, so the engine cannot store it here`},
		{"nested type with statics", `
type Nest {
  let base = 7
  type Inner {
    self {
      let start: Int! = 1
    }
    x: Int!
    total: Int! { x + base + Inner.start }
  }
  let held = Inner(3)
  got: Int! { held.total }
}
`, `Nest`, ""},

		{"methods of an extension", `
extend type W {
  got: String! { shown(prefix) }
  let shown(p: String!): String! { p + text }
}
type W {
  text: String!
  let prefix: String! = "p"
}
`, `W("x")`, ""},
		{"methods of an extension of some instances", `
type Box[a] { value: a }
extend type Box[a] { twice: [a]! { [value, value] } }
extend type Box[a: Ordered!] { most(other: a): a { if (value > other) { value } else { other } } }
type W {
  let held: Box[Int!]! = Box(3)
  got: Int! { held.most(2) * 10 + held.twice.length }
}
`, `W`, ""},
		{"nested type, a field it reads changed by an extension", nest + "extend type Nest { changed(n: Int!): Nest! { self.n = n; self } }\n",
			`Nest(2).changed(5)`, nChanged},
		{"nested type, a field it reads set to what it was by an extension", nest + "extend type Nest { changed(n: Int!): Nest! { self.n = n; self } }\n",
			`Nest(2).changed(2)`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte(tc.source+"\nlet subject = "+tc.subject+"\n"), 0o600))
			env, err := dang.RunDir(ctx, dir, false)
			require.NoError(t, err)
			subject, found, err := env.Lookup(ctx, "subject")
			require.NoError(t, err)
			require.True(t, found)
			got := func(val dang.Value) dang.Value {
				out, err := (&dang.Select{
					Receiver: &dang.ValueNode{Val: val},
					Field:    &dang.Symbol{Name: "got", AutoCall: true},
					AutoCall: true,
				}).Eval(ctx, env)
				require.NoError(t, err)
				return out
			}
			want := got(subject)

			encoded, err := encodeDangResult(ctx, env, subject)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			data, err := json.Marshal(encoded)
			require.NoError(t, err)
			received, err := decodeReceivedJSON(data)
			require.NoError(t, err)
			conv := dangConverter{env: env, objects: map[receivedObjectKey]dang.Value{}}
			rebuilt, err := conv.convert(ctx, received, subject.Type())
			require.NoError(t, err)
			require.Equal(t, want, got(rebuilt))

			// Rebuilt, it can be stored again.
			again, err := encodeDangResult(ctx, env, rebuilt)
			require.NoError(t, err)
			require.Equal(t, encoded, again)
		})
	}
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
			encoded, err := encodeDangResult(ctx, env, val)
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
