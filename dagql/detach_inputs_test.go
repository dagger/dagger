package dagql

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql/call"
)

func aliases(s, text string) bool {
	if s == "" || text == "" {
		return false
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(text)))
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return p >= start && p < start+uintptr(len(text))
}

// detachText is a request's text and the substrings of it that a parser returns
// as arguments: slices of the text, not copies.
type detachText struct {
	t    *testing.T
	text string
}

func newDetachText(t *testing.T) detachText {
	t.Helper()
	return detachText{t, strings.Repeat("query { a(path: \"/work/src\", name: \"n\", tag: \"t\") } ", 64)}
}

func (d detachText) at(sub string) string {
	d.t.Helper()
	i := strings.Index(d.text, sub)
	require.GreaterOrEqual(d.t, i, 0)
	got := d.text[i : i+len(sub)]
	require.True(d.t, aliases(got, d.text), "the test's argument is a slice of the text")
	return got
}

func sameMap(a, b map[string]Input) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// detachObject is an input object with a field the call may leave out, one it may
// leave to a default, and one it gives.
type detachObject struct {
	Name  string
	Note  *string
	Count int `default:"7"`
}

func (detachObject) TypeName() string { return "DetachObject" }

// detachParent holds decoded input objects of its own, as the content of an LLM's
// message does.
type detachParent struct {
	Name     string
	Children []InputObject[detachObject]
}

func (detachParent) TypeName() string { return "DetachParent" }

// objectNameLiteral is the string that an input object's literal holds for its
// name field.
func objectNameLiteral(t *testing.T, in Input) string {
	t.Helper()
	obj, ok := in.ToLiteral().(*call.LiteralObject)
	require.True(t, ok)
	for _, arg := range obj.Args() {
		if arg.Name() == "name" {
			return arg.Value().(*call.LiteralString).Value()
		}
	}
	t.Fatal("no name field in the literal")
	return ""
}

// Every kind of input that holds a string stops being a slice of the request's
// text, the call's own map and the values in it are not written, and the lists
// are copied into arrays of their own.
func TestDetachInputsCopiesWhatSlicesTheText(t *testing.T) {
	t.Parallel()
	d := newDetachText(t)

	sharedList := ArrayInput[String]{String(d.at("/work/src")), String(d.at("name"))}
	dynamicList := DynamicArrayInput{Elem: String(""), Values: []Input{String(d.at("query"))}}
	// The list a module's list type makes, three deep, and an input object as the
	// decoder makes it, with its fields as given and its default.
	nested := DynamicArrayInput{Values: []Input{DynamicArrayInput{Values: []Input{DynamicArrayInput{Values: []Input{String(d.at("tag"))}}}}}}
	object, err := InputObject[detachObject]{}.Decoder().DecodeInput(map[string]any{"name": d.at("name")})
	require.NoError(t, err)
	require.True(t, aliases(objectNameLiteral(t, object), d.text), "the decoded object's literal slices the text")
	// An object whose value holds decoded objects, which have inputs of their own.
	parent, err := InputObject[detachParent]{}.Decoder().DecodeInput(map[string]any{
		"name":     d.at("name"),
		"children": []any{map[string]any{"name": d.at("tag")}, map[string]any{"name": d.at("query")}},
	})
	require.NoError(t, err)
	originalChild := parent.(InputObject[detachParent]).Value.Children[0]
	require.True(t, aliases(objectNameLiteral(t, originalChild), d.text), "the decoded child's literal slices the text")
	inputs := map[string]Input{
		"nested":  nested,
		"object":  object,
		"parent":  parent,
		"path":    String(d.at("/work/src")),
		"maybe":   Opt(String(d.at("name"))),
		"list":    sharedList,
		"dynamic": DynamicOptional{Elem: String(""), Value: String(d.at("tag")), Valid: true},
		"dynList": dynamicList,
		"enum":    &EnumValueName{Enum: "E", Name: d.at("name")},
		"count":   Int(3),
		"flag":    Boolean(true),
		"empty":   String(""),
	}

	got := detachInputs(inputs)

	require.False(t, sameMap(got, inputs), "a changed input goes into a new map")
	require.Equal(t, String("/work/src"), got["path"])
	require.Equal(t, Opt(String("name")), got["maybe"])
	require.Equal(t, ArrayInput[String]{"/work/src", "name"}, got["list"])
	require.Equal(t, "tag", string(got["dynamic"].(DynamicOptional).Value.(String)))
	require.True(t, got["dynamic"].(DynamicOptional).Valid)
	require.Equal(t, "query", string(got["dynList"].(DynamicArrayInput).Values[0].(String)))
	require.Equal(t, &EnumValueName{Enum: "E", Name: "name"}, got["enum"])
	require.Equal(t, Int(3), got["count"])
	require.Equal(t, Boolean(true), got["flag"])
	require.Equal(t, String(""), got["empty"])

	require.False(t, aliases(string(got["path"].(String)), d.text), "a string")
	require.False(t, aliases(string(got["maybe"].(Optional[String]).Value), d.text), "an optional string")
	require.False(t, aliases(string(got["list"].(ArrayInput[String])[0]), d.text), "an element of a list")
	require.False(t, aliases(string(got["dynamic"].(DynamicOptional).Value.(String)), d.text), "the input inside an interface")
	require.False(t, aliases(string(got["dynList"].(DynamicArrayInput).Values[0].(String)), d.text), "an input in a list of interfaces")
	require.False(t, aliases(got["enum"].(*EnumValueName).Name, d.text), "a string of a struct a pointer points at")
	leaf := got["nested"].(DynamicArrayInput).Values[0].(DynamicArrayInput).Values[0].(DynamicArrayInput).Values[0].(String)
	require.Equal(t, String("tag"), leaf)
	require.False(t, aliases(string(leaf), d.text), "the leaf of a list of lists of lists")
	gotObject := got["object"].(InputObject[detachObject])
	require.Equal(t, "name", gotObject.Value.Name)
	require.Equal(t, 7, gotObject.Value.Count)
	require.Nil(t, gotObject.Value.Note)
	require.False(t, aliases(gotObject.Value.Name, d.text), "an input object's value")
	require.False(t, aliases(objectNameLiteral(t, gotObject), d.text), "an input object's literal")
	require.Equal(t, object.ToLiteral().Display(), gotObject.ToLiteral().Display(), "the fields as given and defaulted")

	// An object inside an object's value: the value and the child's own inputs
	// are both copies, and the parent's literal reads copies as well.
	gotParent := got["parent"].(InputObject[detachParent])
	require.Equal(t, "name", gotParent.Value.Name)
	require.Len(t, gotParent.Value.Children, 2)
	require.False(t, aliases(gotParent.Value.Name, d.text), "the parent's value")
	require.False(t, aliases(objectNameLiteral(t, gotParent), d.text), "the parent's literal")
	for i, child := range gotParent.Value.Children {
		require.False(t, aliases(child.Value.Name, d.text), "child %d's value", i)
		require.False(t, aliases(objectNameLiteral(t, child), d.text), "child %d's own literal", i)
	}
	require.Equal(t, "tag", gotParent.Value.Children[0].Value.Name)
	require.Equal(t, 7, gotParent.Value.Children[0].Value.Count)
	require.Equal(t, parent.ToLiteral().Display(), gotParent.ToLiteral().Display(), "the parent's fields as decoded")
	require.True(t, aliases(objectNameLiteral(t, originalChild), d.text), "the caller's child is not written")
	require.True(t, aliases(originalChild.Value.Name, d.text), "nor is the caller's child's value")

	// An object made by hand has no decoded inputs, and its value is copied.
	byHand := InputObject[detachObject]{Value: detachObject{Name: d.at("name"), Count: 1}}
	gotByHand, changed := detachInput(byHand)
	require.True(t, changed)
	require.Equal(t, "name", gotByHand.(InputObject[detachObject]).Value.Name)
	require.False(t, aliases(gotByHand.(InputObject[detachObject]).Value.Name, d.text), "an object made by hand")
	require.True(t, aliases(byHand.Value.Name, d.text), "and the caller's is not written")

	// What the call's inputs share is not written.
	require.True(t, aliases(string(inputs["path"].(String)), d.text))
	require.True(t, aliases(string(inputs["maybe"].(Optional[String]).Value), d.text))
	require.True(t, aliases(string(sharedList[0]), d.text), "the shared list still slices the text")
	require.True(t, aliases(string(dynamicList.Values[0].(String)), d.text))
	require.True(t, aliases(inputs["enum"].(*EnumValueName).Name, d.text))
	require.True(t, aliases(string(nested.Values[0].(DynamicArrayInput).Values[0].(DynamicArrayInput).Values[0].(String)), d.text))
	require.True(t, aliases(objectNameLiteral(t, inputs["object"]), d.text), "nor is the caller's object")
	require.True(t, aliases(objectNameLiteral(t, inputs["parent"].(InputObject[detachParent]).Value.Children[1]), d.text), "nor the caller's second child")
}

type detachShared struct{ Name string }

// What a pointer points at, other than a string, is shared by whoever has the
// pointer (the definition a module's enum refers to), so a copy leaves it be and
// copies the strings around it.
func TestDetachStringsInLeavesWhatAPointerSharesAlone(t *testing.T) {
	t.Parallel()
	d := newDetachText(t)

	shared := &detachShared{Name: d.at("name")}
	value := struct {
		Definition *detachShared
		Label      string
		Labels     []string
	}{Definition: shared, Label: d.at("tag"), Labels: []string{d.at("query")}}

	detachStringsIn(reflect.ValueOf(&value).Elem(), 0)

	require.Same(t, shared, value.Definition)
	require.True(t, aliases(shared.Name, d.text), "the shared definition is not written")
	require.False(t, aliases(value.Label, d.text))
	require.False(t, aliases(value.Labels[0], d.text))
}

// A call whose inputs hold no string gets its own map back, and pays nothing.
func TestDetachInputsLeavesInputsWithoutStrings(t *testing.T) {
	// Not parallel: it counts allocations.
	inputs := map[string]Input{"count": Int(3), "flag": Boolean(true), "empty": String(""), "none": nil, "bytes": Bytes("raw")}
	require.True(t, sameMap(detachInputs(inputs), inputs))
	require.Zero(t, testing.AllocsPerRun(100, func() { detachInputs(inputs) }))
	require.Nil(t, detachInputs(nil))
}

type detachHolder struct {
	Note *string `field:"true"`
	Name string  `field:"true"`
}

func (*detachHolder) Type() *ast.Type {
	return &ast.Type{NamedType: "DetachHolder", NonNull: true}
}

// detachKept keeps the inputs it was called with, as the projection of a module's
// check does (core/object.go), whose field is made by hand and so reads the map
// of inputs and not a decoded struct.
type detachKept struct {
	Text   Input
	Tags   Input
	Nested Input
}

func (*detachKept) Type() *ast.Type {
	return &ast.Type{NamedType: "DetachKept", NonNull: true}
}

func detachTestServer(t *testing.T) (context.Context, *Server) {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	t.Cleanup(func() {
		cacheTestReleaseSession(t, c, ctx)
		require.NoError(t, c.Close(ctx))
	})
	srv := newDagqlServerForTest(t, cacheTestQuery{})
	Fields[*detachHolder]{}.Install(srv)
	Fields[*detachKept]{}.Install(srv)
	Fields[cacheTestQuery]{
		Func("holder", func(_ context.Context, _ cacheTestQuery, args struct {
			Note *string
			Name string
		}) (*detachHolder, error) {
			return &detachHolder{Note: args.Note, Name: args.Name}, nil
		}),
		{
			Spec: &FieldSpec{
				Name: "kept",
				Type: &detachKept{},
				Args: NewInputSpecs(
					InputSpec{Name: "text", Type: String("")},
					InputSpec{Name: "tags", Type: ArrayInput[String]{}},
					InputSpec{Name: "nested", Type: DynamicArrayInput{Elem: DynamicArrayInput{Elem: DynamicArrayInput{Elem: String("")}}}},
				),
			},
			Func: func(ctx context.Context, _ ObjectResult[cacheTestQuery], args map[string]Input, _ call.View) (AnyResult, error) {
				return NewObjectResultForCurrentCall(ctx, srv, &detachKept{Text: args["text"], Tags: args["tags"], Nested: args["nested"]})
			},
		},
	}.Install(srv)
	return srvToContext(ctx, srv), srv
}

// A nullable string argument that a value keeps by pointer (withExposedPort's
// description, withDeprecated's reason) is a string of its own in the value the
// call returns, and the call's own string is not written.
func TestDetachInputsReachTheNullableStringAValueKeeps(t *testing.T) {
	d := newDetachText(t)
	ctx, srv := detachTestServer(t)

	note, name := d.at("/work/src"), d.at("name")
	var holder ObjectResult[*detachHolder]
	require.NoError(t, srv.Select(ctx, srv.Root(), &holder, Selector{
		Field: "holder",
		Args: []NamedInput{
			{Name: "note", Value: Opt(String(note))},
			{Name: "name", Value: String(name)},
		},
	}))

	require.Equal(t, "/work/src", *holder.Self().Note)
	require.Equal(t, "name", holder.Self().Name)
	require.False(t, aliases(*holder.Self().Note, d.text), "the nullable string the value keeps by pointer")
	require.False(t, aliases(holder.Self().Name, d.text), "the string the value keeps")
	require.True(t, aliases(note, d.text), "the call's own string is not written")
}

// A field made by hand, which keeps the inputs it reads from the map as a module's
// check does, keeps copies of their strings.
func TestDetachInputsReachTheInputsAHandMadeFieldKeeps(t *testing.T) {
	d := newDetachText(t)
	ctx, srv := detachTestServer(t)

	text := d.at("/work/src")
	tags := ArrayInput[String]{String(d.at("tag")), String(d.at("name"))}
	nested := DynamicArrayInput{Values: []Input{DynamicArrayInput{Values: []Input{DynamicArrayInput{Values: []Input{String(d.at("query"))}}}}}}
	var kept ObjectResult[*detachKept]
	require.NoError(t, srv.Select(ctx, srv.Root(), &kept, Selector{
		Field: "kept",
		Args: []NamedInput{
			{Name: "text", Value: String(text)},
			{Name: "tags", Value: tags},
			{Name: "nested", Value: nested},
		},
	}))

	require.Equal(t, String("/work/src"), kept.Self().Text)
	require.Equal(t, ArrayInput[String]{"tag", "name"}, kept.Self().Tags)
	require.False(t, aliases(string(kept.Self().Text.(String)), d.text), "a string the value keeps")
	require.False(t, aliases(string(kept.Self().Tags.(ArrayInput[String])[0]), d.text), "a list the value keeps")
	leaf := kept.Self().Nested.(DynamicArrayInput).Values[0].(DynamicArrayInput).Values[0].(DynamicArrayInput).Values[0].(String)
	require.Equal(t, String("query"), leaf)
	require.False(t, aliases(string(leaf), d.text), "the leaf of a list of lists of lists the value keeps")
	require.True(t, aliases(text, d.text), "the call's own string is not written")
	require.True(t, aliases(string(tags[0]), d.text), "nor is its list")
}

// The cost a miss pays for the inputs of a call that mounts a directory, as
// withMountedDirectory has them: a path, the directory's ID, an owner and three
// flags. The prebuilt map is the call's own, which a miss has already.
func BenchmarkDetachInputs(b *testing.B) {
	text := strings.Repeat("x", 1500) + "/work/dir" + strings.Repeat("y", 1500)
	mount := map[string]Input{
		"path":         String(text[1500 : 1500+len("/work/dir")]),
		"source":       ID[String]{},
		"owner":        String("1000:1000"),
		"inheritOwner": Boolean(false),
		"readOnly":     Boolean(false),
		"expand":       Boolean(true),
	}
	flags := map[string]Input{
		"source":       ID[String]{},
		"inheritOwner": Boolean(false),
		"readOnly":     Boolean(false),
		"expand":       Boolean(true),
	}
	var sink map[string]Input
	b.Run("a mount's inputs", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			sink = detachInputs(mount)
		}
	})
	b.Run("inputs without a string", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			sink = detachInputs(flags)
		}
	})
	_ = sink
}
