package recipediff_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/recipediff"
)

// cache is a Source made of hand-built results.
type cache struct {
	results map[uint64]recipediff.Result
	// class holds the equivalence class of each result, when it has one.
	class map[uint64]int
	next  uint64
	// lookups counts how many times each result was read.
	lookups map[uint64]int
}

func newCache() *cache {
	return &cache{
		results: map[uint64]recipediff.Result{},
		class:   map[uint64]int{},
		lookups: map[uint64]int{},
	}
}

func (c *cache) Result(id uint64) (recipediff.Result, bool) {
	c.lookups[id]++
	r, ok := c.results[id]
	return r, ok
}

func (c *cache) EquivalentResults(a, b uint64) bool {
	ca, oka := c.class[a]
	cb, okb := c.class[b]
	return oka && okb && ca == cb
}

func (c *cache) EquivalentCalls(a, b *dagql.ResultCall) bool { return a == b }

// add stores a result made by frame.
func (c *cache) add(frame *dagql.ResultCall, opts ...func(*recipediff.Result)) uint64 {
	c.next++
	r := recipediff.Result{Call: frame}
	for _, opt := range opts {
		opt(&r)
	}
	c.results[c.next] = r
	return c.next
}

func content(r *recipediff.Result) { r.Content = true }
func module(r *recipediff.Result)  { r.Module = true }
func lazy(r *recipediff.Result)    { r.Lazy = true }

func typ(name string) *dagql.ResultCallType {
	return &dagql.ResultCallType{NamedType: name, NonNull: true}
}

func ref(id uint64) *dagql.ResultCallRef { return &dagql.ResultCallRef{ResultID: id} }

func str(name, value string) *dagql.ResultCallArg {
	return &dagql.ResultCallArg{Name: name, Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: value}}
}

func obj(name string, id uint64) *dagql.ResultCallArg {
	return &dagql.ResultCallArg{Name: name, Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref(id)}}
}

func field(returns, name string, receiver *dagql.ResultCallRef, args ...*dagql.ResultCallArg) *dagql.ResultCall {
	return &dagql.ResultCall{
		Kind:     dagql.ResultCallKindField,
		Type:     typ(returns),
		Field:    name,
		Receiver: receiver,
		Args:     args,
	}
}

func compare(t *testing.T, c *cache, a, b uint64) *recipediff.Diff {
	t.Helper()
	diff, err := recipediff.NewWalker(c).Compare(a, b)
	require.NoError(t, err)
	return diff
}

func calls(d recipediff.Difference) []string {
	out := make([]string, len(d.Path))
	for i, s := range d.Path {
		out[i] = s.Call
		if s.Via != "" {
			out[i] += " <" + s.Via + ">"
		}
	}
	return out
}

func TestSameResultIsSame(t *testing.T) {
	c := newCache()
	id := c.add(field("Directory", "directory", nil, str("path", "a")))
	diff := compare(t, c, id, id)
	require.True(t, diff.Same)
	require.Empty(t, diff.Differences)
}

func TestEquivalentResultsAreNotWalked(t *testing.T) {
	c := newCache()
	a := c.add(field("Directory", "directory", nil, str("path", "a")))
	b := c.add(field("Directory", "directory", nil, str("path", "b")))
	c.class[a], c.class[b] = 1, 1
	diff := compare(t, c, a, b)
	require.True(t, diff.Same)
	require.Empty(t, diff.Differences)
}

func TestValueDifference(t *testing.T) {
	c := newCache()
	a := c.add(field("Directory", "directory", nil, str("path", "src/a")))
	b := c.add(field("Directory", "directory", nil, str("path", "src/b")))
	diff := compare(t, c, a, b)
	require.False(t, diff.Same)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "path", d.Arg)
	require.Equal(t, "string", d.KindA)
	require.Equal(t, "string", d.KindB)
	require.False(t, d.Field, "an argument of a call is not a field")
	require.Equal(t, []string{"Query.directory"}, calls(d))

	// The values are never reported.
	raw, err := json.Marshal(diff)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "src/a")
	require.NotContains(t, string(raw), "src/b")
}

// Every difference of a call is a cause of its own, whether it is in an input
// the call refers to or in the call itself.
func TestOwnDifferencesAreKeptWithThoseBelow(t *testing.T) {
	c := newCache()
	filterA := c.add(field("Directory", "filter", nil, str("include", "a")), content)
	filterB := c.add(field("Directory", "filter", nil, str("include", "b")), content)
	flag := func(v bool) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{Name: "strict", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindBool, BoolValue: v}}
	}
	frameA := field("Check", "run", nil, obj("source", filterA), flag(false))
	frameB := field("Check", "run", nil, obj("source", filterB), flag(true))
	// The call's own type, view and list index differ too.
	frameB.Type = typ("CheckResult")
	frameB.View = "other"
	frameB.Nth = 2
	diff := compare(t, c, c.add(frameA), c.add(frameB))

	var kinds []string
	for _, d := range diff.Differences {
		switch d.Kind {
		case recipediff.Objects:
			kinds = append(kinds, "objects "+d.Path[len(d.Path)-1].Via)
		case recipediff.Value:
			kinds = append(kinds, "value "+d.Arg)
		case recipediff.Call:
			kinds = append(kinds, "call "+d.CallA+" -> "+d.CallB)
		}
	}
	require.ElementsMatch(t, []string{
		`objects argument "source"`,
		"value strict",
		"call Query.run: Check! -> Query.run: CheckResult!",
		"call Query.run[0] -> Query.run[2]",
		`call Query.run (view "") -> Query.run (view "other")`,
	}, kinds)
}

// A module a call was made in is a difference when one side's was loaded and
// the other's was not, or when they are other modules.
func TestModulesOfACallAreCompared(t *testing.T) {
	c := newCache()
	loaded := c.add(field("Module", "asModule", nil, str("source", "app")))
	withModule := func(m *dagql.ResultCallModule) uint64 {
		frame := field("App", "verify", nil)
		frame.Module = m
		return c.add(frame)
	}

	t.Run("loaded on one side only", func(t *testing.T) {
		diff := compare(t, c,
			withModule(&dagql.ResultCallModule{Name: "app", ResultRef: ref(loaded)}),
			withModule(&dagql.ResultCallModule{Name: "app"}))
		require.Len(t, diff.Differences, 1)
		d := diff.Differences[0]
		require.Equal(t, recipediff.Call, d.Kind)
		require.Equal(t, "module app", d.CallA)
		require.Equal(t, "module app (not loaded)", d.CallB)
		require.Empty(t, d.Note)
	})
	t.Run("not loaded, with other names", func(t *testing.T) {
		diff := compare(t, c,
			withModule(&dagql.ResultCallModule{Name: "app"}),
			withModule(&dagql.ResultCallModule{Name: "docs"}))
		require.Len(t, diff.Differences, 1)
		d := diff.Differences[0]
		require.Equal(t, recipediff.Call, d.Kind)
		require.Equal(t, "module app (not loaded)", d.CallA)
		require.Equal(t, "module docs (not loaded)", d.CallB)
		require.Empty(t, d.Note)
	})
	t.Run("one side has a module", func(t *testing.T) {
		diff := compare(t, c, withModule(&dagql.ResultCallModule{Name: "app"}), withModule(nil))
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "module app (not loaded)", diff.Differences[0].CallA)
		require.Empty(t, diff.Differences[0].CallB)
	})
}

func TestArgumentOnOneSideOnly(t *testing.T) {
	c := newCache()
	a := c.add(field("Container", "from", nil, str("address", "alpine")))
	b := c.add(field("Container", "from", nil, str("address", "alpine"), str("platform", "linux/arm64")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "platform", d.Arg)
	require.Equal(t, "absent", d.KindA)
	require.Equal(t, "string", d.KindB)
}

func TestDifferentFieldsOfOneTypeAreTwoObjects(t *testing.T) {
	c := newCache()
	dir := c.add(field("Directory", "directory", nil))
	a := c.add(field("Directory", "withNewFile", ref(dir), str("path", "x")))
	b := c.add(field("Directory", "withNewDirectory", ref(dir), str("path", "x")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Directory!", d.Type)
	require.NotEmpty(t, d.A, "the pair can be read, as any pair of objects")
	require.NotEmpty(t, d.B)
	require.NotEqual(t, d.A, d.B)
	require.False(t, d.Lazy)
	require.Equal(t, "Directory.withNewFile", d.CallA)
	require.Equal(t, "Directory.withNewDirectory", d.CallB)
}

func TestDifferentFieldsOfOneTypeThatAreLazyHaveNoHandles(t *testing.T) {
	c := newCache()
	dir := c.add(field("Directory", "directory", nil))
	a := c.add(field("Directory", "withNewFile", ref(dir), str("path", "x")), lazy)
	b := c.add(field("Directory", "withNewDirectory", ref(dir), str("path", "x")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.True(t, d.Lazy)
	require.Empty(t, d.A, "reading it would run what makes it")
	require.Empty(t, d.B)
	require.Equal(t, "Directory.withNewFile", d.CallA)
}

func TestDifferentFieldsOfDifferentTypesAreDifferentCalls(t *testing.T) {
	c := newCache()
	dir := c.add(field("Directory", "directory", nil))
	a := c.add(field("File", "file", ref(dir), str("path", "x")))
	b := c.add(field("Directory", "directory", ref(dir), str("path", "x")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Call, d.Kind)
	require.Equal(t, "Directory.file", d.CallA)
	require.Equal(t, "Directory.directory", d.CallB)
	require.Empty(t, d.A)
	require.Empty(t, d.B)

	// A list of results has nothing a client can load either.
	listOf := func(name, fieldName string) *dagql.ResultCall {
		call := field(name, fieldName, nil)
		call.Type = &dagql.ResultCallType{NonNull: true, Elem: typ(name)}
		return call
	}
	la := c.add(listOf("Directory", "entries"))
	lb := c.add(listOf("Directory", "children"))
	diff = compare(t, c, la, lb)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, recipediff.Call, diff.Differences[0].Kind)
}

func TestStopsAtDirectoriesIdentifiedByContent(t *testing.T) {
	c := newCache()
	// The inputs differ below a filtered read, but the walk stops at the read.
	gitA := c.add(field("GitRef", "head", nil))
	gitB := c.add(field("GitRef", "head", nil, str("x", "y")))
	treeA := c.add(field("Directory", "tree", ref(gitA)), content)
	treeB := c.add(field("Directory", "tree", ref(gitB)), content)
	srcA := c.add(field("Directory", "filter", ref(treeA), str("include", "**/*.go")), content)
	srcB := c.add(field("Directory", "filter", ref(treeB), str("include", "**/*.go")), content)
	goA := c.add(field("Go", "go", nil, obj("source", srcA)), module)
	goB := c.add(field("Go", "go", nil, obj("source", srcB)), module)
	testA := c.add(field("Check", "test", ref(goA)))
	testB := c.add(field("Check", "test", ref(goB)))

	diff := compare(t, c, testA, testB)
	require.False(t, diff.Same)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, "Directory!", d.Type)
	require.NotEmpty(t, d.A)
	require.NotEmpty(t, d.B)
	require.NotEqual(t, d.A, d.B)
	require.False(t, d.Lazy)
	require.Equal(t, []string{"Go.test", "Query.go <receiver>", `Directory.filter <argument "source">`}, calls(d))
	// The walk did not go below the stop.
	for _, id := range []uint64{gitA, gitB} {
		require.Zero(t, c.lookups[id], "result %d was read", id)
	}
}

func TestModuleObjectsAreWalkedThroughDespiteContent(t *testing.T) {
	c := newCache()
	srcA := c.add(field("Directory", "filter", nil, str("include", "a")), content)
	srcB := c.add(field("Directory", "filter", nil, str("include", "b")), content)
	// The module objects carry a content digest too, which does not stop the
	// walk: it goes through them to the directories their constructors took.
	goA := c.add(field("Go", "go", nil, obj("source", srcA)), content, module)
	goB := c.add(field("Go", "go", nil, obj("source", srcB)), content, module)
	testA := c.add(field("Check", "test", ref(goA)))
	testB := c.add(field("Check", "test", ref(goB)))

	diff := compare(t, c, testA, testB)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.Equal(t, []string{"Go.test", "Query.go <receiver>", `Query.filter <argument "source">`}, calls(d))
}

func TestLazyDirectoryIsWalkedInto(t *testing.T) {
	c := newCache()
	// The directories carry content digests but are not materialized: reading
	// them would run the calls that make them, so the walk goes through them.
	execA := c.add(field("Container", "withExec", nil, str("args", "make a")))
	execB := c.add(field("Container", "withExec", nil, str("args", "make b")))
	dirA := c.add(field("Directory", "directory", ref(execA), str("path", "out")), content, lazy)
	dirB := c.add(field("Directory", "directory", ref(execB), str("path", "out")), content, lazy)
	root := func(dir uint64) uint64 { return c.add(field("Check", "build", nil, obj("out", dir))) }

	diff := compare(t, c, root(dirA), root(dirB))
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "args", d.Arg)
	require.Equal(t, []string{"Query.build", `Container.directory <argument "out">`, "Query.withExec <receiver>"}, calls(d))
}

func TestOnePairOfLazyResultsIsReportedWhenNothingBelowDiffers(t *testing.T) {
	c := newCache()
	a := c.add(field("Directory", "directory", nil, str("path", "out")), content, lazy)
	b := c.add(field("Directory", "directory", nil, str("path", "out")), content, lazy)
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Objects, d.Kind)
	require.True(t, d.Lazy)
	require.NotEmpty(t, d.Note)
	require.Empty(t, d.A, "a pair that cannot be read has no handles to read it by")
	require.Empty(t, d.B)
}

func TestTwoDifferentInputsAreBothReported(t *testing.T) {
	c := newCache()
	// Two different directories that stop at calls of the same kind.
	filterA1 := c.add(field("Directory", "filter", nil, str("include", "a")), content)
	filterB1 := c.add(field("Directory", "filter", nil, str("include", "b")), content)
	filterA2 := c.add(field("Directory", "filter", nil, str("include", "c")), content)
	filterB2 := c.add(field("Directory", "filter", nil, str("include", "d")), content)
	a := c.add(field("Check", "run", nil, obj("src", filterA1), obj("docs", filterA2)))
	b := c.add(field("Check", "run", nil, obj("src", filterB1), obj("docs", filterB2)))

	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 2)
	require.Equal(t, `argument "src"`, diff.Differences[0].Path[1].Via)
	require.Equal(t, `argument "docs"`, diff.Differences[1].Path[1].Via)
	require.NotEqual(t, diff.Differences[0].A, diff.Differences[1].A)
}

func TestOnePairReachedTwiceIsReportedOnce(t *testing.T) {
	c := newCache()
	filterA := c.add(field("Directory", "filter", nil, str("include", "a")), content)
	filterB := c.add(field("Directory", "filter", nil, str("include", "b")), content)
	a := c.add(field("Check", "run", nil, obj("src", filterA), obj("again", filterA)))
	b := c.add(field("Check", "run", nil, obj("src", filterB), obj("again", filterB)))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, `argument "src"`, diff.Differences[0].Path[1].Via)
}

// A check's recipe names a module twice, by the module of its receiver and by
// its own. When the cache holds the two results interchangeable, on both sides
// of the pair, the module that differs is one difference, not two.
func TestInterchangeablePairsAreReportedOnce(t *testing.T) {
	loadModule := func(c *cache, source string) uint64 {
		return c.add(field("Module", "asModule", nil, str("source", source)), content)
	}
	check := func(c *cache, ofReceiver, own uint64) uint64 {
		receiver := field("App", "app", nil)
		receiver.Module = &dagql.ResultCallModule{Name: "app", ResultRef: ref(ofReceiver)}
		verify := field("App", "verify", ref(c.add(receiver)))
		verify.Module = &dagql.ResultCallModule{Name: "app", ResultRef: ref(own)}
		return c.add(verify)
	}
	// differences compares the check of the first side, which names two results
	// of its module, with the check of the second, which names two or one.
	differences := func(t *testing.T, interchangeableA, interchangeableB, oneB bool) []recipediff.Difference {
		c := newCache()
		a1, a2 := loadModule(c, "app"), loadModule(c, "app again")
		b1 := loadModule(c, "changed")
		b2 := b1
		if !oneB {
			b2 = loadModule(c, "changed again")
		}
		if interchangeableA {
			c.class[a1], c.class[a2] = 1, 1
		}
		if interchangeableB && !oneB {
			c.class[b1], c.class[b2] = 2, 2
		}
		return compare(t, c, check(c, a1, a2), check(c, b1, b2)).Differences
	}

	t.Run("the other side names one result", func(t *testing.T) {
		diffs := differences(t, true, false, true)
		require.Len(t, diffs, 1)
		require.Equal(t, "Module!", diffs[0].Type)
	})
	t.Run("interchangeable on both sides", func(t *testing.T) {
		diffs := differences(t, true, true, false)
		require.Len(t, diffs, 1)
		require.Equal(t, "Module!", diffs[0].Type)
	})
	t.Run("interchangeable on one side only", func(t *testing.T) {
		require.Len(t, differences(t, true, false, false), 2)
		require.Len(t, differences(t, false, true, false), 2)
	})
	t.Run("not interchangeable", func(t *testing.T) {
		require.Len(t, differences(t, false, false, false), 2)
		require.Len(t, differences(t, false, false, true), 2)
	})
}

// A call that has no result of its own has none for the cache to hold
// interchangeable with another, so each pair of such calls that differs is
// reported.
func TestPairsOfCallsWithNoResultAreEachReported(t *testing.T) {
	c := newCache()
	inline := func(arg, call string) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{
			Name: arg,
			Value: &dagql.ResultCallLiteral{
				Kind:      dagql.ResultCallLiteralKindResultRef,
				ResultRef: &dagql.ResultCallRef{Call: field("Directory", call, nil)},
			},
		}
	}
	// The calls of each pair are of one type and have different fields, so the
	// pair is two objects of that type.
	a := c.add(field("Check", "run", nil, inline("src", "src"), inline("docs", "docs"), inline("tests", "tests")))
	b := c.add(field("Check", "run", nil, inline("src", "source"), inline("docs", "documents"), inline("tests", "specs")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 3)
}

// memberships is a cache in which a result can be interchangeable with others
// through more than one class, as a restored cache can have it: two results
// are interchangeable when they share a class, and that is not transitive.
type memberships struct {
	*cache
	of map[uint64][]int
	// asked counts the questions about whether two results are interchangeable.
	asked int
}

func (m *memberships) EquivalentResults(a, b uint64) bool {
	m.asked++
	for _, class := range m.of[a] {
		if slices.Contains(m.of[b], class) {
			return true
		}
	}
	return false
}

// A difference is left out only for one that the cache holds interchangeable
// with it, as it is, and that is in the answer. The shared result is
// interchangeable with each of the other two, and those two are not with each
// other, so a check that gives the pairs (left, changed) and (right, changed)
// has two differences, wherever the walk finds them and whether or not the
// walker compared the shared result before. Nested, the second pair is found
// beside (shared, changed), which is interchangeable with both.
func TestOneResultInterchangeableWithTwoOthersHidesNeither(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for _, comparedBefore := range []bool{false, true} {
			t.Run(fmt.Sprintf("nested: %v, shared result compared before: %v", nested, comparedBefore), func(t *testing.T) {
				c := newCache()
				dir := func(include string) uint64 {
					return c.add(field("Directory", "filter", nil, str("include", include)), content)
				}
				shared, left, right, changed, unrelated := dir("shared"), dir("left"), dir("right"), dir("changed"), dir("unrelated")
				w := recipediff.NewWalker(&memberships{cache: c, of: map[uint64][]int{
					shared: {1, 2}, left: {1}, right: {2}, changed: {3}, unrelated: {4},
				}})
				if comparedBefore {
					_, err := w.Compare(shared, unrelated)
					require.NoError(t, err)
				}
				var before, after uint64
				if nested {
					inputs := func(first, second uint64) uint64 {
						return c.add(field("Inputs", "inputs", nil, obj("first", first), obj("second", second)))
					}
					before = c.add(field("Check", "run", nil, obj("src", left), obj("more", inputs(shared, right))))
					after = c.add(field("Check", "run", nil, obj("src", changed), obj("more", inputs(changed, changed))))
				} else {
					before = c.add(field("Check", "run", nil, obj("src", left), obj("docs", right)))
					after = c.add(field("Check", "run", nil, obj("src", changed), obj("docs", changed)))
				}
				diff, err := w.Compare(before, after)
				require.NoError(t, err)
				require.Len(t, diff.Differences, 2)
			})
		}
	}
}

// A walker serves a batch of pairs, and each asks the cache what it would ask
// alone: what is learned of one pair does not make the next dearer.
func TestQuestionsToTheCacheDoNotGrowWithTheBatch(t *testing.T) {
	c := newCache()
	m := &memberships{cache: c, of: map[uint64][]int{}}
	w := recipediff.NewWalker(m)
	var first int
	for i := range 50 {
		left := c.add(field("Directory", "filter", nil, str("include", fmt.Sprintf("left %d", i))), content)
		right := c.add(field("Directory", "filter", nil, str("include", fmt.Sprintf("right %d", i))), content)
		before := c.add(field("Check", "run", nil, obj("src", left)))
		after := c.add(field("Check", "run", nil, obj("src", right)))
		asked := m.asked
		diff, err := w.Compare(before, after)
		require.NoError(t, err)
		require.Len(t, diff.Differences, 1)
		if i == 0 {
			first = m.asked - asked
			require.Positive(t, first)
		}
		require.Equal(t, first, m.asked-asked, "pair %d", i)
	}
}

func TestListIndexAndObjectFieldAreNamed(t *testing.T) {
	c := newCache()
	list := func(items ...string) *dagql.ResultCallArg {
		lit := &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList}
		for _, item := range items {
			lit.ListItems = append(lit.ListItems, &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: item})
		}
		return &dagql.ResultCallArg{Name: "args", Value: lit}
	}
	a := c.add(field("Container", "withExec", nil, list("go", "test")))
	b := c.add(field("Container", "withExec", nil, list("go", "vet")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "args[1]", diff.Differences[0].Arg)

	c2 := newCache()
	a = c2.add(field("Container", "withExec", nil, list("go")))
	b = c2.add(field("Container", "withExec", nil, list("go", "test")))
	diff = compare(t, c2, a, b)
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "args", diff.Differences[0].Arg)
	require.Equal(t, "list", diff.Differences[0].KindA)
}

func TestInlineCallsAreWalked(t *testing.T) {
	c := newCache()
	inline := func(value string) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{Name: "source", Value: &dagql.ResultCallLiteral{
			Kind:      dagql.ResultCallLiteralKindResultRef,
			ResultRef: &dagql.ResultCallRef{Call: field("Directory", "directory", nil, str("path", value))},
		}}
	}
	a := c.add(field("Check", "run", nil, inline("a")))
	b := c.add(field("Check", "run", nil, inline("b")))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "path", d.Arg)
	require.Equal(t, "Query.directory", d.Path[len(d.Path)-1].Call)
}

func TestNoMoreThanMaxDifferences(t *testing.T) {
	c := newCache()
	var argsA, argsB []*dagql.ResultCallArg
	for i := range recipediff.MaxDifferences + 5 {
		name := fmt.Sprintf("arg%02d", i)
		argsA = append(argsA, str(name, "a"))
		argsB = append(argsB, str(name, "b"))
	}
	a := c.add(field("Check", "run", nil, argsA...))
	b := c.add(field("Check", "run", nil, argsB...))
	diff := compare(t, c, a, b)
	require.Len(t, diff.Differences, recipediff.MaxDifferences)
	require.True(t, diff.Truncated)
}

func TestAPairIsComparedOnceInABatch(t *testing.T) {
	c := newCache()
	leafA := c.add(field("Container", "from", nil, str("address", "a")))
	leafB := c.add(field("Container", "from", nil, str("address", "b")))
	filterA := c.add(field("Directory", "filter", nil, obj("base", leafA)))
	filterB := c.add(field("Directory", "filter", nil, obj("base", leafB)))
	w := recipediff.NewWalker(c)
	for range 3 {
		a := c.add(field("Check", "run", nil, obj("src", filterA)))
		b := c.add(field("Check", "run", nil, obj("src", filterB)))
		diff, err := w.Compare(a, b)
		require.NoError(t, err)
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "address", diff.Differences[0].Arg)
	}
	// The first comparison walked below the filters; the others reused it.
	require.Equal(t, 1, c.lookups[leafA])
	require.Equal(t, 1, c.lookups[leafB])
}

func TestMissingResultIsAnError(t *testing.T) {
	c := newCache()
	a := c.add(field("Directory", "directory", nil))
	_, err := recipediff.NewWalker(c).Compare(a, 99)
	require.Error(t, err)
}

func TestImplicitInputsAreMarked(t *testing.T) {
	c := newCache()
	mk := func(argument, implicit string) uint64 {
		call := field("Docs", "docs", nil, str("greeting", argument))
		call.ImplicitInputs = []*dagql.ResultCallArg{str("declaredClients", implicit)}
		return c.add(call)
	}
	// An input the engine gives the call is marked, so that a reader of the
	// difference does not take it for something the call's author wrote.
	diff := compare(t, c, mk("hello", "a"), mk("hello", "b"))
	require.Len(t, diff.Differences, 1)
	d := diff.Differences[0]
	require.Equal(t, recipediff.Value, d.Kind)
	require.Equal(t, "declaredClients", d.Arg)
	require.True(t, d.Implicit)

	// An argument of the call is not.
	diff = compare(t, c, mk("hello", "a"), mk("goodbye", "a"))
	require.Len(t, diff.Differences, 1)
	d = diff.Differences[0]
	require.Equal(t, "greeting", d.Arg)
	require.False(t, d.Implicit)

	// Nor is what is found below an implicit input.
	inner := func(path string) uint64 { return c.add(field("Directory", "directory", nil, str("path", path))) }
	withInner := func(id uint64) uint64 {
		call := field("Docs", "docs", nil)
		call.ImplicitInputs = []*dagql.ResultCallArg{obj("source", id)}
		return c.add(call)
	}
	diff = compare(t, c, withInner(inner("a")), withInner(inner("b")))
	require.Len(t, diff.Differences, 1)
	require.Equal(t, "path", diff.Differences[0].Arg)
	require.False(t, diff.Differences[0].Implicit)
}

// An implicit input that records leave out is in the cache's key for a call,
// so two calls that differ in it make two results, but it is no difference of
// recipes: a pair that differs in nothing else is the same.
func TestInputsLeftOutOfRecordsAreNoDifference(t *testing.T) {
	const leftOut = "testLeftOutInput"
	dagql.LeaveOutOfRecords(leftOut)

	c := newCache()
	call := func(receiver *dagql.ResultCallRef, kind string, args ...*dagql.ResultCallArg) *dagql.ResultCall {
		frame := field("Docs", "docs", receiver, args...)
		if kind != "" {
			frame.ImplicitInputs = []*dagql.ResultCallArg{str(leftOut, kind)}
		}
		return frame
	}
	root := func(kind, path string) uint64 {
		return c.add(call(nil, kind, str("path", path)))
	}

	t.Run("the calls differ in nothing else", func(t *testing.T) {
		diff := compare(t, c, root("host", "a"), root("git", "a"))
		require.True(t, diff.Same)
		require.Empty(t, diff.Differences)
	})

	t.Run("one call has none", func(t *testing.T) {
		diff := compare(t, c, root("host", "a"), root("", "a"))
		require.True(t, diff.Same)
		require.Empty(t, diff.Differences)
	})

	t.Run("the receivers differ in nothing else", func(t *testing.T) {
		a, b := root("host", "a"), root("git", "a")
		diff := compare(t, c,
			c.add(call(ref(a), "", str("greeting", "hi"))),
			c.add(call(ref(b), "", str("greeting", "hi"))))
		require.True(t, diff.Same)
		require.Empty(t, diff.Differences)
	})

	t.Run("an argument differs too", func(t *testing.T) {
		diff := compare(t, c, root("host", "a"), root("git", "b"))
		require.False(t, diff.Same)
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "path", diff.Differences[0].Arg)
		require.False(t, diff.Differences[0].Implicit)
	})

	t.Run("an argument of a receiver differs too", func(t *testing.T) {
		a, b := root("host", "a"), root("git", "b")
		diff := compare(t, c,
			c.add(call(ref(a), "host", str("greeting", "hi"))),
			c.add(call(ref(b), "git", str("greeting", "hi"))))
		require.False(t, diff.Same)
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "path", diff.Differences[0].Arg)
		require.Equal(t, []string{"Docs.docs", "Query.docs <receiver>"}, calls(diff.Differences[0]))
	})

	t.Run("the calls have the same value of it", func(t *testing.T) {
		// What the recipes show is nothing: that is no reason to call them the same.
		diff := compare(t, c, root("host", "a"), root("host", "a"))
		require.False(t, diff.Same)
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "the recipes differ in nothing a call records", diff.Differences[0].Note)
	})

	t.Run("an input that records keep is a difference", func(t *testing.T) {
		mk := func(implicit string) uint64 {
			frame := call(nil, "host", str("path", "a"))
			frame.ImplicitInputs = append(frame.ImplicitInputs, str("declaredClients", implicit))
			return c.add(frame)
		}
		diff := compare(t, c, mk("x"), mk("y"))
		require.False(t, diff.Same)
		require.Len(t, diff.Differences, 1)
		require.Equal(t, "declaredClients", diff.Differences[0].Arg)
		require.True(t, diff.Differences[0].Implicit)
	})
}
