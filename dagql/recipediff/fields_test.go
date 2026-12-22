package recipediff_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/recipediff"
)

// held makes a result an object of a module's type whose content digest is
// made of fields, as Result.Described describes it.
func held(fields *dagql.ResultCall) func(*recipediff.Result) {
	return func(r *recipediff.Result) { r.Described = func() *dagql.ResultCall { return fields } }
}

// res is a field that holds a result, which the digest takes as a whole.
func res(id uint64) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref(id)}
}

func text(s string) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: s}
}

func list(items ...*dagql.ResultCallLiteral) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList, ListItems: items}
}

// entries is a map: its keys can be data.
func entries(pairs ...any) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindObject, ObjectFields: args(pairs...)}
}

// kept is an object of a module's type that a field keeps, and that the digest
// takes by its fields.
func kept(typeName string, pairs ...any) *dagql.ResultCallLiteral {
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{Call: described(typeName, pairs...)}}
}

func args(pairs ...any) []*dagql.ResultCallArg {
	var out []*dagql.ResultCallArg
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, &dagql.ResultCallArg{Name: pairs[i].(string), Value: pairs[i+1].(*dagql.ResultCallLiteral)})
	}
	return out
}

func described(typeName string, pairs ...any) *dagql.ResultCall {
	return &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "content",
		Type:        &dagql.ResultCallType{NamedType: typeName},
		Args:        args(pairs...),
	}
}

// fields describes an object of the type MarkdownLint by its fields.
func fields(pairs ...any) *dagql.ResultCall {
	return described("MarkdownLint", pairs...)
}

// lintPair is a module's object, made by a constructor that is given a
// workspace, and a check on it, on each of two sides. The two workspaces are made
// by other calls than each other, as those of the two sides of a change are: they
// differ for every pair, whatever the objects read from them.
type lintPair struct {
	c              *cache
	wsA, wsB       uint64
	checkA, checkB uint64
}

func newLintPair(heldA, heldB *dagql.ResultCall) *lintPair {
	c := newCache()
	l := &lintPair{c: c}
	l.wsA = c.add(field("Workspace", "asWorkspace", nil))
	l.wsB = c.add(field("Workspace", "withChanges", ref(l.wsA)))
	check := func(ws uint64, s *dagql.ResultCall) uint64 {
		o := c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", ws)), content, module, held(s))
		return c.add(field("Check", "lint", ref(o)))
	}
	l.checkA, l.checkB = check(l.wsA, heldA), check(l.wsB, heldB)
	return l
}

func TestModuleObjectsAreComparedByWhatTheyHold(t *testing.T) {
	// What the object read from the workspace differs: that is the difference,
	// not the workspaces it was made from.
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	objA := c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", wsA)), content, module, held(fields("inputs", res(dirA))))
	objB := c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", wsB)), content, module, held(fields("inputs", res(dirB))))
	a := c.add(field("Check", "lint", ref(objA)))
	b := c.add(field("Check", "lint", ref(objB)))

	diff := compare(t, c, a, b)
	require.False(t, diff.Same)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Directory!", d.Type)
	require.NotEmpty(t, d.A)
	require.NotEmpty(t, d.B)
	require.Equal(t, []string{"MarkdownLint.lint", "Query.markdownLint <receiver>", `Query.directory <field "inputs">`}, calls(d))
	// The walk did not go to the workspaces.
	require.Zero(t, c.lookups[wsA])
	require.Zero(t, c.lookups[wsB])
}

func TestModuleObjectsThatHoldTheSameAreWalkedByTheirCalls(t *testing.T) {
	c := newCache()
	dir := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	same := fields("inputs", res(dir))
	l := newLintPair(same, same)
	diff := compare(t, l.c, l.checkA, l.checkB)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Workspace!", d.Type, "what they hold says nothing, so the workspaces they were made from are what is left")
}

func TestModuleObjectsWhoseFieldsAreNotKnownAreWalkedByTheirCalls(t *testing.T) {
	l := newLintPair(nil, fields("inputs", text("x")))
	diff := compare(t, l.c, l.checkA, l.checkB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "Workspace!", diff.Differences[0].Type)

	// Nor are those of an object that is not identified by content.
	c := newCache()
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	mk := func(ws uint64, v string) uint64 {
		return c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", ws)), module, held(fields("mode", text(v))))
	}
	diff = compare(t, c, mk(wsA, "a"), mk(wsB, "b"))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "Workspace!", diff.Differences[0].Type)
}

func TestModuleObjectScalarFieldsAreNamedAndNeverShown(t *testing.T) {
	l := newLintPair(fields("mode", text("secret-value-a")), fields("mode", text("secret-value-b")))
	diff := compare(t, l.c, l.checkA, l.checkB)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "mode", d.Arg)
	require.Equal(t, "string", d.KindA)
	require.Equal(t, "string", d.KindB)
	require.True(t, d.Field, "it is a field of the object, and not an argument of its call")
	require.Equal(t, []string{"MarkdownLint.lint", "Query.markdownLint <receiver>"}, calls(d))
	raw, err := json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret-value")

	// A field on one side only.
	l = newLintPair(fields("mode", text("x")), fields("mode", text("x"), "extra", text("y")))
	diff = compare(t, l.c, l.checkA, l.checkB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "extra", diff.Differences[0].Arg)
	require.Equal(t, "absent", diff.Differences[0].KindA)
}

func TestModuleObjectsHeldInFieldsAreComparedByWhatTheyHold(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	inner := func(ws, dir uint64) uint64 {
		return c.add(field("Source", "source", nil, obj("ws", ws)), content, module, held(fields("files", res(dir))))
	}
	outer := func(ws, in uint64) uint64 {
		return c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("source", res(in))))
	}
	a := c.add(field("Check", "run", ref(outer(wsA, inner(wsA, dirA)))))
	b := c.add(field("Check", "run", ref(outer(wsB, inner(wsB, dirB)))))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Directory!", d.Type)
	require.Equal(t, []string{"Lint.run", "Query.lint <receiver>", `Query.source <field "source">`, `Query.directory <field "files">`}, calls(d))
}

// An object of the module's own that a field keeps is compared by its type and
// its fields, as the content digest takes it, and not by the call that made it.
func TestOwnObjectsKeptInFieldsAreComparedByTheirTypeAndFields(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	thing := func(typeName, name string) *dagql.ResultCallLiteral {
		return kept(typeName, "name", text(name))
	}
	check := func(a, b *dagql.ResultCallLiteral, dirs ...uint64) *recipediff.Diff {
		mk := func(ws, dir uint64, v *dagql.ResultCallLiteral) uint64 {
			o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("inputs", res(dir), "kept", v)))
			return c.add(field("Check", "run", ref(o)))
		}
		return compare(t, c, mk(wsA, dirs[0], a), mk(wsB, dirs[1], b))
	}

	// The check differs by what it reads. The object it keeps is the same by its
	// fields, so it is no reason of its own, whatever calls made the two.
	diff := check(thing("Thing", "x"), thing("Thing", "x"), dirA, dirB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	require.Equal(t, "Directory!", diff.Differences[0].Type)

	// Another field is a difference of the field that keeps the object, and the
	// field of the object it keeps is not named.
	diff = check(thing("Thing", "x"), thing("Thing", "y"), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "kept", d.Arg)
	require.True(t, d.Field)

	// Another type is one too, though the fields are the same.
	diff = check(thing("Thing", "x"), thing("Other", "x"), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	d = diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "kept", d.Arg)
	require.Equal(t, "object", d.KindA)
	require.Equal(t, "object", d.KindB)

	// Objects kept in a list are matched by type and fields too.
	diff = check(list(thing("Thing", "x"), thing("Thing", "y")), list(thing("Thing", "y"), thing("Thing", "x")), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "list", diff.Differences[0].KindA, "the same objects in another order are a difference of the list")
	diff = check(list(thing("Thing", "x"), thing("Other", "x")), list(thing("Thing", "x"), thing("Other", "x")), dirA, dirB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind, "the same objects in the same order are no difference")
}

// The digest takes a kept object by its fields where it is its holder's
// module's own, and as a whole result otherwise. Two holders that take one
// field's object the two ways differ in that field, and the walk does not look
// inside the pair.
func TestObjectTakenByItsFieldsOnOneSideOnlyIsADifferenceOfItsField(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	sdk := c.add(field("SDK", "sdk", nil, obj("source", dirA)), content, module, held(described("SDK", "source", res(dirA))))
	check := func(inputs uint64, kept *dagql.ResultCallLiteral) uint64 {
		o := c.add(field("Checks", "engine", nil), content, module, held(fields("inputs", res(inputs), "sdk", kept)))
		return c.add(field("Check", "test", ref(o)))
	}
	byFields := kept("SDK", "source", res(dirA))

	diff := compare(t, c, check(dirA, byFields), check(dirA, res(sdk)))
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "sdk", d.Arg)
	require.Equal(t, "object", d.KindA)
	require.Equal(t, "object", d.KindB)
	require.Zero(t, c.lookups[sdk], "the walk does not go into the object that one side takes as a whole")

	// In a list too, beside a change the check reads.
	diff = compare(t, c, check(dirA, list(byFields)), check(dirB, list(res(sdk))))
	require.Len(t, diff.Differences, 2)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	require.Equal(t, `Query.directory <field "inputs">`, calls(diff.Differences[0])[2])
	require.Equal(t, recipediff.Value, diff.Differences[1].Kind)
	require.Equal(t, "sdk", diff.Differences[1].Arg)
}

// Equal elements are matched at their own places first, so that a list whose
// every element is the same as the one at its place is no difference, even
// where one element is also the same as another's.
func TestEqualElementsAtTheirPlacesAreNotMoved(t *testing.T) {
	c := newCache()
	a1 := c.add(field("Directory", "directory", nil, str("path", "a1")), content)
	a2 := c.add(field("Directory", "directory", nil, str("path", "a2")), content)
	c.class[a1], c.class[a2] = 1, 1
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	mk := func(ws uint64, v *dagql.ResultCallLiteral) uint64 {
		o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("sources", v)))
		return c.add(field("Check", "run", ref(o)))
	}
	// An exact match first would pair the first a1 with the second, and the
	// second a1 with a2 before it: a move that is not there.
	diff := compare(t, c, mk(wsA, list(res(a1), res(a1))), mk(wsB, list(res(a2), res(a1))))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "Workspace!", diff.Differences[0].Type, "the lists say nothing, so the walk goes to the calls")
}

func TestListsAreComparedByWhatIsNotInBoth(t *testing.T) {
	c := newCache()
	dir := func(p string) *dagql.ResultCallLiteral {
		return res(c.add(field("Directory", "directory", nil, str("path", p)), content))
	}
	d1, d2, d3, d2b := dir("1"), dir("2"), dir("3"), dir("2b")
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	check := func(a, b *dagql.ResultCallLiteral) *recipediff.Diff {
		mk := func(ws uint64, v *dagql.ResultCallLiteral) uint64 {
			o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("sources", v)))
			return c.add(field("Check", "run", ref(o)))
		}
		return compare(t, c, mk(wsA, a), mk(wsB, b))
	}

	// One element gone does not shift the pairs after it.
	diff := check(list(d1, d2, d3), list(d1, d3))
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "sources", d.Arg)
	require.Equal(t, "object", d.KindA)
	require.Equal(t, "absent", d.KindB)

	// One element that differs is the one reported.
	diff = check(list(d1, d2, d3), list(d1, d2b, d3))
	require.Len(t, diff.Differences, 1)
	d = diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, `Query.directory <field "sources">`, calls(d)[len(calls(d))-1])

	// An element twice is not the element once.
	diff = check(list(d1, d1, d2), list(d1, d2))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Value, diff.Differences[0].Kind)
	require.Equal(t, "absent", diff.Differences[0].KindB)

	// The same elements in another order are a difference of the list.
	diff = check(list(d1, d2), list(d2, d1))
	require.Len(t, diff.Differences, 1)
	d = diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "sources", d.Arg)
	require.Equal(t, "list", d.KindA)
	require.Equal(t, "list", d.KindB)

	// The same list says nothing, and the objects are told apart by their calls.
	diff = check(list(d1, d2), list(d1, d2))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "Workspace!", diff.Differences[0].Type)
}

func TestListElementsTheCacheHoldsInterchangeableAreTheSame(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	other := c.add(field("Directory", "directory", nil, str("path", "o")), content)
	c.class[dirA], c.class[dirB] = 1, 1
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	mk := func(ws uint64, items ...uint64) uint64 {
		var vs []*dagql.ResultCallLiteral
		for _, id := range items {
			vs = append(vs, res(id))
		}
		o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("sources", list(vs...))))
		return c.add(field("Check", "run", ref(o)))
	}
	// An element whose result is held interchangeable with another is the same
	// element, so that only the one that was added is reported.
	diff := compare(t, c, mk(wsA, dirA), mk(wsB, dirB, other))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Value, diff.Differences[0].Kind)
	require.Equal(t, "absent", diff.Differences[0].KindA)
	require.Equal(t, "object", diff.Differences[0].KindB)
}

func TestMapKeysAreMatchedAndNeverReported(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	mk := func(ws uint64, v *dagql.ResultCallLiteral) uint64 {
		o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("targets", v)))
		return c.add(field("Check", "run", ref(o)))
	}
	// A result under a key.
	diff := compare(t, c, mk(wsA, entries("customer-42", res(dirA))),
		mk(wsB, entries("customer-42", res(dirB))))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	last := calls(diff.Differences[0])
	require.Equal(t, `Query.directory <field "targets">`, last[len(last)-1])
	raw, err := json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "customer-42")

	// A key on one side only is reported against the field.
	diff = compare(t, c, mk(wsA, entries("customer-42", text("x"))),
		mk(wsB, entries("customer-43", text("x"))))
	require.NotEmpty(t, diff.Differences)
	for _, d := range diff.Differences {
		require.Equal(t, "targets", d.Arg)
	}
	raw, err = json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "customer-4")
}

func TestModulesOfDescribedObjectsAreComparedAsTheCallsScopeThem(t *testing.T) {
	c := newCache()
	modA := c.add(field("Module", "module", nil, str("name", "lint")), content)
	modB := c.add(field("Module", "module", nil, str("name", "lint2")), content)
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	// What the objects hold is the same. The modules the calls that made them are
	// scoped to are what is compared, and not the module the object was loaded
	// from, which differs whenever the workspace does.
	mk := func(ws, scoped uint64) uint64 {
		call := field("Lint", "lint", nil, obj("ws", ws))
		call.Module = &dagql.ResultCallModule{Name: "lint", ResultRef: ref(scoped)}
		o := c.add(call, content, module, held(fields("mode", text("x"))))
		return c.add(field("Check", "run", ref(o)))
	}
	diff := compare(t, c, mk(wsA, modA), mk(wsB, modB))
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Module!", d.Type)
	last := calls(d)
	require.Equal(t, "Query.module <module>", last[len(last)-1])

	// The same module scoped to both, and the same fields: the objects say
	// nothing, and the walk goes to the calls.
	diff = compare(t, c, mk(wsA, modA), mk(wsB, modA))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "Workspace!", diff.Differences[0].Type)
}
