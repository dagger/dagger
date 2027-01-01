package core

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/hashutil"
)

func readTestString(s string) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: s}
}

func readTestInt(n int64) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: n}
}

func readTestList(items ...*dagql.ResultCallLiteral) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList, ListItems: items}
}

func readTestObject(name string, value *dagql.ResultCallLiteral) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{
		Kind:         dagql.ResultCallLiteralKindObject,
		ObjectFields: []*dagql.ResultCallArg{{Name: name, Value: value}},
	}
}

func readTestResult() *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{ResultID: 1}}
}

// A literal an argument of a call holds is part of the key of the record of
// the function by what it says, so two arguments that say different things
// are keyed apart, whatever their shape.
func TestAReadLiteralIsKeyedByWhatItSays(t *testing.T) {
	t.Parallel()
	key := func(lit *dagql.ResultCallLiteral) string {
		return appendReadLiteral(hashutil.NewHasher(), lit).DigestAndClose()
	}
	require.Equal(t, key(readTestList(readTestString("a"), readTestInt(1))), key(readTestList(readTestString("a"), readTestInt(1))))
	for name, pair := range map[string][2]*dagql.ResultCallLiteral{
		"the same text as another kind": {readTestString("1"), readTestInt(1)},
		"a string and an enum":          {readTestString("a"), {Kind: dagql.ResultCallLiteralKindEnum, EnumValue: "a"}},
		"two values":                    {readTestInt(1), readTestInt(2)},
		"true and false":                {{Kind: dagql.ResultCallLiteralKindBool, BoolValue: true}, {Kind: dagql.ResultCallLiteralKindBool}},
		"a list and its joined item":    {readTestList(readTestString("a"), readTestString("b")), readTestList(readTestString("ab"))},
		"a list and an item":            {readTestList(readTestString("a")), readTestString("a")},
		"two field names":               {readTestObject("x", readTestInt(1)), readTestObject("y", readTestInt(1))},
		"two field values":              {readTestObject("x", readTestInt(1)), readTestObject("x", readTestInt(2))},
		"a nested value":                {readTestList(readTestList(readTestInt(1))), readTestList(readTestList(readTestInt(2)))},
	} {
		require.NotEqual(t, key(pair[0]), key(pair[1]), name)
	}
}

// The implicit inputs of a call, which the engine adds to the call's key, are
// part of the key of the record of its function by name and by what they say,
// so a call whose implicit input differs has no record of another's, and a call
// with an input that holds a result has none at all.
func TestTheImplicitInputsOfACallKeyItsRecord(t *testing.T) {
	t.Parallel()
	input := func(name string, value *dagql.ResultCallLiteral) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{Name: name, Value: value}
	}
	key := func(inputs ...*dagql.ResultCallArg) (string, bool) {
		h, keyable := appendReadImplicitInputs(hashutil.NewHasher(), inputs)
		return h.DigestAndClose(), keyable
	}
	same, ok := key(input("a", readTestString("x")), nil, input("b", readTestInt(1)))
	require.True(t, ok)
	again, _ := key(input("a", readTestString("x")), input("b", readTestInt(1)))
	require.Equal(t, same, again, "an absent input is no input")
	for name, other := range map[string][]*dagql.ResultCallArg{
		"no input":         {},
		"another value":    {input("a", readTestString("y")), input("b", readTestInt(1))},
		"another name":     {input("c", readTestString("x")), input("b", readTestInt(1))},
		"another kind":     {input("a", readTestInt(1)), input("b", readTestInt(1))},
		"another order":    {input("b", readTestInt(1)), input("a", readTestString("x"))},
		"one input fewer":  {input("a", readTestString("x"))},
		"one input joined": {input("a", readTestString("x")), input("b", readTestInt(1)), input("c", readTestInt(1))},
	} {
		got, ok := key(other...)
		require.True(t, ok, name)
		require.NotEqual(t, same, got, name)
	}
	for name, unkeyable := range map[string]*dagql.ResultCallArg{
		"a result":                   input("a", readTestResult()),
		"a list that holds a result": input("a", readTestList(readTestString("x"), readTestResult())),
		"no value":                   input("a", nil),
	} {
		_, ok := key(unkeyable)
		require.False(t, ok, name)
	}
}

// A call given a result anywhere inside its arguments has no record keyed by
// that argument, since a record is keyed by the results a call is given as any
// call is.
func TestAResultInsideALiteralIsFound(t *testing.T) {
	t.Parallel()
	require.False(t, holdsResultRef(nil))
	require.False(t, holdsResultRef(readTestList(readTestString("a"), readTestObject("x", readTestInt(1)))))
	require.True(t, holdsResultRef(readTestResult()))
	require.True(t, holdsResultRef(readTestList(readTestString("a"), readTestResult())))
	require.True(t, holdsResultRef(readTestObject("x", readTestList(readTestResult()))))
}

// What a function returned is given to a call at another commit as it is,
// unless it is, or holds, an object bound to the commit it was made at, or a
// result that carries the commit, which the cache says by its own record.
func TestAValueThatHoldsTheCommitIsNotGivenToAnotherCommit(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	dir := func(name string) dagql.ObjectResult[*Directory] {
		return newTypeDefDetachedResult(t, f.dag, "returned-"+name, &Directory{filesDigest: digest.FromString("returned-" + name)})
	}
	str := func(s string) dagql.Result[dagql.String] {
		res, err := dagql.NewResultForCall(dagql.NewString(s), &dagql.ResultCall{
			Kind:        dagql.ResultCallKindSynthetic,
			Type:        dagql.NewResultCallType(dagql.NewString("").Type()),
			SyntheticOp: "returned-" + s,
		})
		require.NoError(t, err)
		return res
	}
	clean, tainted := dir("clean"), dir("tainted")
	taintedString := str("tainted")
	// the ID of a result, which a function returns as a string
	id, err := call.New().Append(&ast.Type{NamedType: "Workspace", NonNull: true}, "currentWorkspace").Encode()
	require.NoError(t, err)
	// the same ID as the scalar a function that declares one as its return type
	// returns
	var decoded call.ID
	require.NoError(t, decoded.Decode(id))
	idScalar := dagql.NewAnyID(&decoded)
	carriesCommit := func(res dagql.AnyResult) bool {
		switch v := res.Unwrap().(type) {
		case *Directory:
			return v == tainted.Self()
		case dagql.String:
			return v == taintedString.Unwrap()
		}
		return false
	}

	for name, tc := range map[string]struct {
		val  dagql.Typed
		want bool
	}{
		"nothing":                         {nil, false},
		"a value":                         {dagql.NewInt(1), false},
		"a list of values":                {dagql.Array[dagql.Int]{dagql.NewInt(1)}, false},
		"a string":                        {dagql.NewString("a note"), false},
		"an empty string":                 {dagql.NewString(""), false},
		"a string that is an ID":          {dagql.NewString(id), true},
		"a list of strings, one an ID":    {dagql.Array[dagql.String]{dagql.NewString("a note"), dagql.NewString(id)}, true},
		"a list of strings, none":         {dagql.Array[dagql.String]{dagql.NewString("a note"), dagql.NewString("")}, false},
		"a nullable string that is an ID": {dagql.NonNull(dagql.NewString(id)), true},
		"a nullable string":               {dagql.NonNull(dagql.NewString("a note")), false},
		"a null string":                   {dagql.Null[dagql.String](), false},
		"an ID scalar":                    {idScalar, true},
		"an ID scalar of a type":          {dagql.NewScalar("WorkspaceID", idScalar), true},
		"an ID scalar that holds no ID":   {dagql.AnyID{}, false},
		"a list of ID scalars, one holds": {dagql.Array[dagql.AnyID]{{}, idScalar}, true},
		"a list of ID scalars, none":      {dagql.Array[dagql.AnyID]{{}}, false},
		"a null":                          {dagql.Null[*ModuleObject](), false},
		"a module's object":               {&ModuleObject{}, true},
		"a nullable one":                  {dagql.NonNull(&ModuleObject{}), true},
		"a list of them":                  {dagql.Array[*ModuleObject]{{}}, true},
		"a check":                         {&Check{}, true},
		"a generator":                     {&Generator{}, true},
		"a result that carries it":        {tainted, true},
		"a result that does not":          {clean, false},
		"a list of results, one carries":  {dagql.ResultArray[dagql.String]{str("clean"), taintedString}, true},
		"a list of results, none":         {dagql.ResultArray[dagql.String]{str("clean"), str("other")}, false},
		"a changeset from it":             {&Changeset{Before: tainted, After: clean}, true},
		"a changeset to it":               {&Changeset{Before: clean, After: tainted}, true},
		"a changeset between others":      {&Changeset{Before: clean, After: dir("other")}, false},
		"a changeset of nothing":          {&Changeset{}, false},
	} {
		require.Equal(t, tc.want, holdsTheCommit(tc.val, carriesCommit), name)
	}
}

// readStateServer is a Server that notes whether any of the accessors of what
// a call runs in was asked under a read state, which makes what it is asked a
// read of the commit by the function that is collecting.
type readStateServer struct {
	inner
	asked, underReadState atomic.Int32
}

// inner is the Server a readStateServer wraps, under a name that is no method
// of it.
type inner = Server

func (s *readStateServer) ask(ctx context.Context) {
	s.asked.Add(1)
	if dagql.CurrentReadCollector(ctx) != nil {
		s.underReadState.Add(1)
	}
}

func (s *readStateServer) CurrentModule(ctx context.Context) (dagql.ObjectResult[*Module], error) {
	s.ask(ctx)
	return s.inner.CurrentModule(ctx)
}

func (s *readStateServer) CurrentFunctionCall(ctx context.Context) (*FunctionCall, error) {
	s.ask(ctx)
	return s.inner.CurrentFunctionCall(ctx)
}

func (s *readStateServer) EnclosingFunctionCall(ctx context.Context) (*FunctionCall, error) {
	s.ask(ctx)
	return s.inner.EnclosingFunctionCall(ctx)
}

func (s *readStateServer) CurrentServedDeps(ctx context.Context) (*SchemaBuilder, error) {
	s.ask(ctx)
	return s.inner.CurrentServedDeps(ctx)
}

func (s *readStateServer) CurrentWorkspace(ctx context.Context) (*Workspace, error) {
	s.ask(ctx)
	return nil, ErrNoCurrentWorkspace
}

// The engine asks which module a call runs in, and which function call made
// it, to report the call and to note its result, and which workspace declares
// clients for a module on a host, to key the call by them. None is a read of the
// commit by the function that is collecting what it reads, so it asks under no
// read state: otherwise a replay of any nested module function would fail
// every plan, since it runs under the plan's marks.
func TestTheEnginesBookkeepingOfACallIsNoReadOfTheCommit(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	srv := &readStateServer{inner: f.root.Server}
	f.root.Server = srv
	ctx := dagql.ContextWithReadCollector(f.session("bookkeeping"), &dagql.ReadCollector{})
	mod := f.module(f.session("bookkeeping-module"), "example", moduleOwnershipModuleOpts{})
	objDef := f.install(ctx, f.dag, mod)
	fn, err := NewModFunction(ctx, mod, objDef, objDef.Functions[0].Self())
	require.NoError(t, err)

	run := func(name string, bookkeeping func()) {
		before := srv.asked.Load()
		bookkeeping()
		require.Greater(t, srv.asked.Load(), before, "%s asked what the call runs in", name)
	}
	run("the telemetry of a call", func() {
		parseCallerCalleeRefs(ctx, f.root, &dagql.ResultCall{Module: &dagql.ResultCallModule{Name: "example"}})
	})
	run("the note of a call's result", func() {
		res, err := dagql.NewResultForCall(dagql.NewString("x"), &dagql.ResultCall{
			Kind:        dagql.ResultCallKindSynthetic,
			Type:        dagql.NewResultCallType(dagql.NewString("").Type()),
			SyntheticOp: "bookkeeping",
		})
		require.NoError(t, err)
		require.NoError(t, noteModuleCallResult(ContextWithQuery(ctx, f.root), res))
	})
	run("the analytics of a call", func() {
		fn.recordCall(ContextWithQuery(ctx, f.root))
	})
	run("the key of a call of a module on a host", func() {
		src := localGitClientsSource("/repo", "modules/example")
		src.Local.GitClients = &LocalGitClients{}
		local := &Module{Source: dagql.NonNull(newTypeDefDetachedResult(t, f.dag, "bookkeeping-source", src))}
		req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "example"}}
		require.NoError(t, setDeclaredClientsInputs(ContextWithQuery(ctx, f.root), local, req))
	})
	require.Zero(t, srv.underReadState.Load(), "an accessor was asked under the function's read state")
}

// A module's constructor says what it reads of the commit as its functions
// do: a function that calls the constructor of a module served from a revision
// holds a handle to the commit, and a call of an explicit constructor is a call
// of a module function.
func TestAModulesConstructorsDeclareWhatTheyReadOfTheCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		opts     moduleOwnershipModuleOpts
		expected dagql.ReadMetadata
		function bool
	}{
		{name: "default constructor of a Git module", opts: moduleOwnershipModuleOpts{git: true}, expected: dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}},
		{name: "default constructor of a module that carries no revision"},
		{name: "explicit constructor of a Git module", opts: moduleOwnershipModuleOpts{git: true, explicitConstructor: true}, expected: dagql.ReadMetadata{World: dagql.WorldInherited, AmbientHandle: true, PassthroughHandle: true}, function: true},
		{name: "explicit constructor of a module that carries no revision", opts: moduleOwnershipModuleOpts{explicitConstructor: true}, expected: dagql.ReadMetadata{World: dagql.WorldInherited}, function: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newModuleOwnershipTest(t)
			ctx := f.session("constructors")
			mod := f.module(ctx, "example", tc.opts)
			f.install(ctx, f.dag, mod)
			spec, ok := f.dag.Root().ObjectType().FieldSpec("example", f.dag.View)
			require.True(t, ok)
			meta := spec.ReadMetadata
			require.Equal(t, tc.function, meta.PlanHook != nil)
			meta.PlanHook = nil
			require.Equal(t, tc.expected, meta)
		})
	}
}

// A method of a module served from a revision that returns an object of its
// own module passes the commit through to a function that calls it. Nothing
// else does: not a method of a module that carries no revision, nor one that
// returns a primitive, nor one that returns an object of another module.
func TestAMethodThatReturnsAnObjectOfItsModuleIsPassedThrough(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("passthrough")
	git := f.module(ctx, "git", moduleOwnershipModuleOpts{git: true})
	local := f.module(ctx, "local", moduleOwnershipModuleOpts{})
	other := f.module(ctx, "other", moduleOwnershipModuleOpts{git: true})
	objectOf := func(mod dagql.ObjectResult[*Module]) ModType {
		return &ModuleObjectType{mod: mod, typeDef: mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()}
	}
	for _, tc := range []struct {
		name        string
		mod         dagql.ObjectResult[*Module]
		returned    ModType
		passthrough bool
	}{
		{name: "an object of its Git module", mod: git, returned: objectOf(git), passthrough: true},
		{name: "an object of its module that carries no revision", mod: local, returned: objectOf(local)},
		{name: "an object of another module", mod: git, returned: objectOf(other)},
		{name: "a primitive", mod: git, returned: &PrimitiveType{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := dagql.FieldSpec{}
			passObjectThrough(&spec, &ModuleFunction{mod: tc.mod, returnType: tc.returned})
			require.Equal(t, dagql.ReadMetadata{PassthroughHandle: tc.passthrough}, spec.ReadMetadata)
		})
	}
}
