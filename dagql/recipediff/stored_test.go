package recipediff_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/recipediff"
)

// held makes a result hold what the cache says a module object holds.
func held(s *recipediff.Stored) func(*recipediff.Result) {
	return func(r *recipediff.Result) { r.Stored = func() *recipediff.Stored { return s } }
}

func ids(kind recipediff.StoredKind, id uint64) recipediff.StoredValue {
	return recipediff.StoredValue{Kind: kind, Result: id}
}

func text(s string) recipediff.StoredValue {
	return recipediff.StoredValue{Kind: recipediff.StoredScalar, Scalar: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: s}}
}

func list(items ...recipediff.StoredValue) recipediff.StoredValue {
	return recipediff.StoredValue{Kind: recipediff.StoredList, Items: items}
}

func entries(m map[string]recipediff.StoredValue) recipediff.StoredValue {
	return recipediff.StoredValue{Kind: recipediff.StoredMap, Entries: m}
}

func fields(pairs ...any) *recipediff.Stored {
	s := &recipediff.Stored{}
	for i := 0; i < len(pairs); i += 2 {
		s.Fields = append(s.Fields, recipediff.StoredField{Name: pairs[i].(string), Value: pairs[i+1].(recipediff.StoredValue)})
	}
	return s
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

func newLintPair(heldA, heldB *recipediff.Stored) *lintPair {
	c := newCache()
	l := &lintPair{c: c}
	l.wsA = c.add(field("Workspace", "asWorkspace", nil))
	l.wsB = c.add(field("Workspace", "withChanges", ref(l.wsA)))
	check := func(ws uint64, s *recipediff.Stored) uint64 {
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
	objA := c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", wsA)), content, module, held(fields("inputs", ids(recipediff.StoredResult, dirA))))
	objB := c.add(field("MarkdownLint", "markdownLint", nil, obj("ws", wsB)), content, module, held(fields("inputs", ids(recipediff.StoredResult, dirB))))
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
	same := fields("inputs", ids(recipediff.StoredResult, dir))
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
		return c.add(field("Source", "source", nil, obj("ws", ws)), content, module, held(fields("files", ids(recipediff.StoredResult, dir))))
	}
	outer := func(ws, in uint64) uint64 {
		return c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("source", ids(recipediff.StoredResult, in))))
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
	kept := func(typeName, name string) recipediff.StoredValue {
		return recipediff.StoredValue{Kind: recipediff.StoredMap, Type: typeName, Entries: map[string]recipediff.StoredValue{"name": text(name)}}
	}
	check := func(a, b recipediff.StoredValue, dirs ...uint64) *recipediff.Diff {
		mk := func(ws, dir uint64, v recipediff.StoredValue) uint64 {
			o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("inputs", ids(recipediff.StoredResult, dir), "kept", v)))
			return c.add(field("Check", "run", ref(o)))
		}
		return compare(t, c, mk(wsA, dirs[0], a), mk(wsB, dirs[1], b))
	}

	// The check differs by what it reads. The object it keeps is the same by its
	// fields, so it is no reason of its own, whatever calls made the two.
	diff := check(kept("Thing", "x"), kept("Thing", "x"), dirA, dirB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	require.Equal(t, "Directory!", diff.Differences[0].Type)

	// Another field is a difference of the field that keeps the object, and the
	// field of the object it keeps is not named.
	diff = check(kept("Thing", "x"), kept("Thing", "y"), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "kept", d.Arg)
	require.True(t, d.Field)

	// Another type is one too, though the fields are the same.
	diff = check(kept("Thing", "x"), kept("Other", "x"), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	d = diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "kept", d.Arg)
	require.Equal(t, "object", d.KindA)
	require.Equal(t, "object", d.KindB)

	// Objects kept in a list are matched by type and fields too.
	diff = check(list(kept("Thing", "x"), kept("Thing", "y")), list(kept("Thing", "y"), kept("Thing", "x")), dirA, dirA)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "list", diff.Differences[0].KindA, "the same objects in another order are a difference of the list")
	diff = check(list(kept("Thing", "x"), kept("Other", "x")), list(kept("Thing", "x"), kept("Other", "x")), dirA, dirB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind, "the same objects in the same order are no difference")
}

// Two holders can be of two loads of one module and keep one object, which only
// the side of the load that made it reads by its fields. The other has the
// object itself.
func TestKeptObjectReadByItsFieldsOnOneSideIsComparedAsTheObject(t *testing.T) {
	c := newCache()
	dirA := c.add(field("Directory", "directory", nil, str("path", "a")), content)
	dirB := c.add(field("Directory", "directory", nil, str("path", "b")), content)
	// sdk makes an object of the module's own that holds dir, and gives the two
	// forms a side can have it in.
	sdk := func(dir uint64) (read, unread recipediff.StoredValue) {
		source := ids(recipediff.StoredResult, dir)
		id := c.add(field("SDK", "sdk", nil, obj("source", dir)), content, module, held(fields("source", source)))
		read = recipediff.StoredValue{Kind: recipediff.StoredMap, Type: "SDK", Result: id, Entries: map[string]recipediff.StoredValue{"source": source}}
		return read, ids(recipediff.StoredResult, id)
	}
	// check compares the checks of two objects that read inputs and keep an SDK.
	check := func(inputsA uint64, sdkA recipediff.StoredValue, inputsB uint64, sdkB recipediff.StoredValue) *recipediff.Diff {
		mk := func(inputs uint64, kept recipediff.StoredValue) uint64 {
			o := c.add(field("Checks", "engine", nil), content, module, held(fields("inputs", ids(recipediff.StoredResult, inputs), "sdk", kept)))
			return c.add(field("Check", "test", ref(o)))
		}
		return compare(t, c, mk(inputsA, sdkA), mk(inputsB, sdkB))
	}
	readA, unreadA := sdk(dirA)
	readB, unreadB := sdk(dirB)

	// One object is no difference, whichever side reads it, and in a list too.
	for _, sides := range [][2]recipediff.StoredValue{
		{readA, unreadA},
		{unreadA, readA},
		{list(readA), list(unreadA)},
	} {
		diff := check(dirA, sides[0], dirB, sides[1])
		require.Len(t, diff.Differences, 1)
		require.Equal(t, []string{"Checks.test", "Query.engine <receiver>", `Query.directory <field "inputs">`}, calls(diff.Differences[0]))
	}

	// Two objects are compared by what they hold, which names what changed
	// inside, and not the field that keeps them.
	diff := check(dirA, readA, dirA, unreadB)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	require.Equal(t, []string{"Checks.test", "Query.engine <receiver>", `Query.sdk <field "sdk">`, `Query.directory <field "source">`}, calls(diff.Differences[0]))

	// Items of a list are matched across the forms too, so only the one that is
	// gone is reported.
	diff = check(dirA, list(readA, readB), dirA, list(unreadB))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Value, diff.Differences[0].Kind)
	require.Equal(t, "absent", diff.Differences[0].KindB)

	// An object stored inline names no result: against one it stays a
	// difference of its field.
	inline := recipediff.StoredValue{Kind: recipediff.StoredMap, Type: "SDK", Entries: readA.Entries}
	diff = check(dirA, inline, dirA, unreadA)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Value, diff.Differences[0].Kind)
	require.Equal(t, "sdk", diff.Differences[0].Arg)
}

func TestListsAreComparedByWhatIsNotInBoth(t *testing.T) {
	c := newCache()
	dir := func(p string) recipediff.StoredValue {
		return ids(recipediff.StoredResult, c.add(field("Directory", "directory", nil, str("path", p)), content))
	}
	d1, d2, d3, d2b := dir("1"), dir("2"), dir("3"), dir("2b")
	wsA := c.add(field("Workspace", "asWorkspace", nil))
	wsB := c.add(field("Workspace", "withChanges", ref(wsA)))
	check := func(a, b recipediff.StoredValue) *recipediff.Diff {
		mk := func(ws uint64, v recipediff.StoredValue) uint64 {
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
		var vs []recipediff.StoredValue
		for _, id := range items {
			vs = append(vs, ids(recipediff.StoredResult, id))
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
	mk := func(ws uint64, v recipediff.StoredValue) uint64 {
		o := c.add(field("Lint", "lint", nil, obj("ws", ws)), content, module, held(fields("targets", v)))
		return c.add(field("Check", "run", ref(o)))
	}
	// A result under a key.
	diff := compare(t, c, mk(wsA, entries(map[string]recipediff.StoredValue{"customer-42": ids(recipediff.StoredResult, dirA)})),
		mk(wsB, entries(map[string]recipediff.StoredValue{"customer-42": ids(recipediff.StoredResult, dirB)})))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Objects, diff.Differences[0].Kind)
	last := calls(diff.Differences[0])
	require.Equal(t, `Query.directory <field "targets">`, last[len(last)-1])
	raw, err := json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "customer-42")

	// A key on one side only is reported against the field.
	diff = compare(t, c, mk(wsA, entries(map[string]recipediff.StoredValue{"customer-42": text("x")})),
		mk(wsB, entries(map[string]recipediff.StoredValue{"customer-43": text("x")})))
	require.NotEmpty(t, diff.Differences)
	for _, d := range diff.Differences {
		require.Equal(t, "targets", d.Arg)
	}
	raw, err = json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "customer-4")
}

func TestModulesOfStoredObjectsAreComparedAsTheCallsScopeThem(t *testing.T) {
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
