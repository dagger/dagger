// Package recipediff says where the recipes that made two cached results part:
// the inputs on which they differ, each with the path of calls that leads to it.
//
// A recipe is the DAG of calls that made a result. The walk reads the calls of
// results the cache already holds, and what the cache knows about how they
// relate. It never evaluates a result, and it reports no value an input was
// given, only its name and kind. It loads none either, but for what the
// Source loads to describe an object of a module's type (Result.Described).
package recipediff

import (
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// MaxDifferences is the number of distinct differences kept for one pair.
const MaxDifferences = 20

// Result is what the walk needs to know about one cached result.
type Result struct {
	// Call is the call that made the result.
	Call *dagql.ResultCall
	// Content reports that the cache identifies the result by content.
	Content bool
	// Module reports that the result is an object of a module's own type.
	Module bool
	// Lazy reports that reading the result's content would run the calls that
	// make it.
	Lazy bool
	// Described describes what the content digest of an object of a module's
	// own type is made of, as a call whose arguments are the object's fields
	// (core.DescribeModuleObject): the walk compares such objects by it. It is
	// nil for any other result, and returns nil where the object cannot be
	// described. It evaluates nothing.
	Described func() *dagql.ResultCall
}

// Source is the cache as the walk reads it.
type Source interface {
	// Result returns the result with the given ID, or false when the cache no
	// longer has it.
	Result(id uint64) (Result, bool)
	// EquivalentResults reports whether the cache holds two results to be
	// interchangeable.
	EquivalentResults(a, b uint64) bool
	// EquivalentCalls does so for the results of two calls that have no result
	// of their own.
	EquivalentCalls(a, b *dagql.ResultCall) bool
}

// Kind says what two recipes differ in.
type Kind string

const (
	// Objects: two results differ, and the walk stops at them. They are the
	// outermost pair identified by content, a pair the recipes do not explain
	// any further, or a pair of one type that different fields made.
	Objects Kind = "objects"
	// Value: an input given as a value, not a result, differs, or is given on
	// one side only.
	Value Kind = "value"
	// Call: the calls themselves differ, or only one side has one, and the
	// results are not of one type.
	Call Kind = "call"
)

// Step is one call on the way from a compared result to a difference.
type Step struct {
	// Call is the call as Type.field.
	Call string `json:"call"`
	// Via is how the walk came to the call from the one before it: the
	// receiver, an argument or implicit input by name, or the module.
	Via string `json:"via,omitempty"`
	// Module is the name of the module that implements the call, if one does.
	Module string `json:"module,omitempty"`
}

// Difference is one place where two recipes part.
type Difference struct {
	Kind Kind `json:"kind"`
	// Path is the calls from the compared result to the difference: the first
	// is the call that made the result and the last holds the difference.
	Path []Step `json:"path"`

	// For Objects: the type of the two results, and a handle to each that a
	// client can load, A from the first side and B from the second.
	Type string `json:"type,omitempty"`
	A    string `json:"a,omitempty"`
	B    string `json:"b,omitempty"`
	// Lazy reports that one of the two still has deferred work, so that
	// reading it could run what makes it. There are no handles then.
	Lazy bool `json:"lazy,omitempty"`
	// Paths are what differs between two objects a client can't read, filled
	// in by whoever asked for the walk.
	Paths []string `json:"paths,omitempty"`
	// Unread reports that the objects are observed directories of two checks,
	// and that no recorded run of the first could be used for the first
	// directory, so that which of the paths that differ the check reads is not
	// known and Paths is empty. It is filled in by whoever asked for the walk.
	Unread bool `json:"unread,omitempty"`

	// For Value: the argument, with a list index or field name where the value
	// is inside one, and the kind of value each side gave it ("absent" when a
	// side did not give it). The values themselves are never reported.
	Arg   string `json:"arg,omitempty"`
	KindA string `json:"kindA,omitempty"`
	KindB string `json:"kindB,omitempty"`
	// Implicit reports that the input is one the engine gives the call, and
	// the call's author did not write.
	Implicit bool `json:"implicit,omitempty"`
	// Field reports that the input is a field of an object of a module's own
	// type, and not an argument of a call.
	Field bool `json:"field,omitempty"`

	// For Call: the call each side makes, empty where a side has none. For
	// Objects made by different fields: the field each side called.
	CallA string `json:"callA,omitempty"`
	CallB string `json:"callB,omitempty"`

	// Note says why the walk stopped where the recipes show nothing different.
	Note string `json:"note,omitempty"`
}

// Diff is the comparison of two results.
type Diff struct {
	// Same reports that the two are one result, that the cache holds them to
	// be interchangeable, or that their recipes differ only in implicit inputs
	// that records leave out (dagql.LeaveOutOfRecords).
	Same        bool         `json:"same"`
	Differences []Difference `json:"differences,omitempty"`
	// Truncated reports that there were more than MaxDifferences.
	Truncated bool `json:"truncated,omitempty"`
}

// Walker compares pairs of results. Pairs it has compared are not compared
// again, so one Walker serves a whole batch of comparisons.
type Walker struct {
	src  Source
	memo map[[2]nodeKey]*outcome
}

// NewWalker returns a Walker that reads src.
func NewWalker(src Source) *Walker {
	return &Walker{src: src, memo: map[[2]nodeKey]*outcome{}}
}

// Compare walks the recipes of the two results from their roots together.
//
// Two results are the same when they are one result or the cache holds them
// interchangeable; they are then not walked into. Otherwise, a pair of results
// that both are identified by content stops the walk: it is a difference. The
// exceptions are results of module types, which are walked through by what
// they hold (or by their calls when that says nothing), and results that are
// lazy, whose content may not be read. All other pairs are walked: the
// receivers, arguments, implicit inputs and modules of their calls are
// compared, and where one of those differs, the difference is looked for
// inside it. What differs in the call itself, such as a plain value, its type,
// its view or its list index, is reported as well: each is a cause of its own.
//
// Two differences between objects are one when the cache holds the results of
// the first interchangeable with those of the second, on both sides, as two
// loads of one module are: the first is reported. Such a difference still takes
// one of the MaxDifferences places of its call while the walk looks for others.
func (w *Walker) Compare(a, b uint64) (*Diff, error) {
	na, err := w.resolve(&dagql.ResultCallRef{ResultID: a})
	if err != nil {
		return nil, err
	}
	nb, err := w.resolve(&dagql.ResultCallRef{ResultID: b})
	if err != nil {
		return nil, err
	}
	out, err := w.compare(na, nb)
	if err != nil {
		return nil, err
	}
	diff := &Diff{Same: out.same, Truncated: out.diffs.truncated}
	if out.same {
		return diff, nil
	}
	rootName, err := w.name(na.frame)
	if err != nil {
		return nil, err
	}
	root := Step{Call: rootName, Module: moduleName(na.frame)}
	for _, f := range withoutInterchangeable(out.diffs.list) {
		d := f.d
		d.Path = []Step{root}
		for s := f.path; s != nil; s = s.next {
			d.Path = append(d.Path, s.Step)
		}
		diff.Differences = append(diff.Differences, d)
	}
	return diff, nil
}

// nodeKey is what makes a call the same call: its result when it has one,
// otherwise the frame itself, which the frames that refer to it share.
type nodeKey struct {
	id   uint64
	call *dagql.ResultCall
}

func (k nodeKey) String() string {
	if k.id != 0 {
		return "r" + strconv.FormatUint(k.id, 10)
	}
	return fmt.Sprintf("p%p", k.call)
}

// node is one call of a recipe.
type node struct {
	nodeKey
	frame *dagql.ResultCall
	// res is what the cache knows about the result. It is empty for a call
	// that has none.
	res Result
}

func (w *Walker) resolve(ref *dagql.ResultCallRef) (node, error) {
	switch {
	case ref == nil:
		return node{}, fmt.Errorf("a call refers to nothing")
	case ref.Call != nil:
		return node{nodeKey: nodeKey{call: ref.Call}, frame: ref.Call}, nil
	case ref.ResultID == 0:
		return node{}, fmt.Errorf("a call refers to nothing")
	}
	res, ok := w.src.Result(ref.ResultID)
	if !ok || res.Call == nil {
		return node{}, fmt.Errorf("result %d is no longer in the cache", ref.ResultID)
	}
	return node{nodeKey: nodeKey{id: ref.ResultID}, frame: res.Call, res: res}, nil
}

// step is one edge of a path and the call it reaches. Paths are linked lists so
// that a result found once can be placed under every call that reaches it
// without copying.
type step struct {
	Step
	next *step
}

type found struct {
	d    Difference
	key  string
	path *step
	// objects is the pair a difference of kind Objects is about, and nil for
	// any other.
	objects *objectPair
}

// objectPair is the two calls that a difference between objects is about.
type objectPair struct {
	w    *Walker
	a, b nodeKey
}

// interchangeable reports whether each side of the pair is the same result as
// the same side of the other, or one the cache holds interchangeable with it.
func (p *objectPair) interchangeable(q *objectPair) bool {
	return p.w.sameResult(p.a, q.a) && p.w.sameResult(p.b, q.b)
}

// differences are the distinct differences found at or below one call. Two
// are the same when they are about the same inputs: the same pair of results,
// or the same argument of the same pair of calls.
type differences struct {
	list      []found
	seen      map[string]bool
	truncated bool
}

func (ds *differences) add(f found) {
	if ds.seen[f.key] {
		return
	}
	if len(ds.list) == MaxDifferences {
		ds.truncated = true
		return
	}
	if ds.seen == nil {
		ds.seen = map[string]bool{}
	}
	ds.seen[f.key] = true
	ds.list = append(ds.list, f)
}

// withoutInterchangeable returns the differences of the list but those between
// objects that the cache holds interchangeable, on both sides, with the objects
// of an earlier difference that is kept. A difference left out so has one in
// the answer that the cache holds interchangeable with it as it is, and not
// through a third result: the cache can hold two results interchangeable with a
// third and not with each other. It is done once, for the whole answer, because
// a difference left out at a call below could be the one that another is left
// out for.
func withoutInterchangeable(list []found) []found {
	kept := make([]found, 0, len(list))
	for _, f := range list {
		if f.objects != nil && slices.ContainsFunc(kept, func(k found) bool {
			return k.objects != nil && f.objects.interchangeable(k.objects)
		}) {
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

// addUnder adds the differences of a call reached through the step to.
func (ds *differences) addUnder(to step, sub differences) {
	for _, f := range sub.list {
		s := to
		s.next = f.path
		f.path = &s
		ds.add(f)
	}
	ds.truncated = ds.truncated || sub.truncated
}

type outcome struct {
	same bool
	// equivalent is set where the two are the same only because the cache
	// holds them interchangeable.
	equivalent bool
	// leftOut is set where the two are the same only because their recipes
	// differ in nothing but implicit inputs that records leave out, in a call
	// or in one it refers to.
	leftOut bool
	diffs   differences
}

// compare compares two calls, the roots included.
func (w *Walker) compare(a, b node) (*outcome, error) {
	if a.nodeKey == b.nodeKey {
		return &outcome{same: true}, nil
	}
	pair := [2]nodeKey{a.nodeKey, b.nodeKey}
	if out, ok := w.memo[pair]; ok {
		return out, nil
	}
	out := &outcome{}
	switch {
	case w.equivalent(a, b):
		out.same, out.equivalent = true, true
	case a.id != 0 && b.id != 0 && stops(a.res, b.res):
		out.diffs.add(w.objects(a, b, ""))
	default:
		// An object of a module's own type is identified by what it holds, so
		// that is where two of them differ. Its call is walked only when what
		// it holds says nothing: its inputs are the same, or are not read here.
		if described := w.compareDescribed(a, b); described != nil {
			out = described
			break
		}
		var err error
		out, err = w.compareCalls(a, b)
		if err != nil {
			return nil, err
		}
	}
	w.memo[pair] = out
	return out, nil
}

func (w *Walker) equivalent(a, b node) bool {
	if a.id != 0 && b.id != 0 {
		return w.src.EquivalentResults(a.id, b.id)
	}
	return w.src.EquivalentCalls(a.frame, b.frame)
}

// stops reports whether a pair of results that differ is where the walk ends.
func stops(a, b Result) bool {
	return a.Content && b.Content && !a.Module && !b.Module && !a.Lazy && !b.Lazy
}

func (w *Walker) objects(a, b node, note string) found {
	d := Difference{
		Kind: Objects,
		Type: typeString(a.frame.Type),
		Lazy: a.res.Lazy || b.res.Lazy,
		Note: note,
	}
	if !d.Lazy {
		// Nobody can read by mistake what reading would run.
		d.A, d.B = handle(a), handle(b)
	}
	if tb := typeString(b.frame.Type); tb != d.Type {
		d.Type += " / " + tb
	}
	return found{
		d:       d,
		key:     "objects " + a.String() + " " + b.String(),
		objects: &objectPair{w: w, a: a.nodeKey, b: b.nodeKey},
	}
}

// sameResult reports whether two calls are one result, or the cache holds their
// results interchangeable. Two calls with no result of their own are the same
// only where they are one call.
func (w *Walker) sameResult(a, b nodeKey) bool {
	switch {
	case a == b:
		return true
	case a.id == 0 || b.id == 0:
		return false
	}
	return w.src.EquivalentResults(a.id, b.id)
}

// handle is the ID a client can load the result with.
func handle(n node) string {
	if n.id == 0 || n.frame.Type == nil {
		return ""
	}
	enc, err := call.NewEngineResultID(n.id, call.NewType(astType(n.frame.Type))).Encode()
	if err != nil {
		return ""
	}
	return enc
}

// frameDiff collects what comparing one pair of calls finds.
type frameDiff struct {
	w    *Walker
	a, b node
	name string
	// found are the differences of the call itself and of the calls it refers
	// to, together: each is a cause of its own.
	found differences
	// equivalentInputs records that a call referred to is held equivalent
	// without being the same.
	equivalentInputs bool
	// leftOut records that the calls, or a call referred to, differ in
	// implicit inputs that records leave out.
	leftOut bool
	// implicit is set while the implicit inputs of the call are compared.
	implicit bool
	// field is set when what an object holds is compared, and not its call.
	field bool
}

func (n *frameDiff) ownFound(detail string, d Difference) {
	d.Path = nil
	n.found.add(found{d: d, key: detail + " " + n.a.String() + " " + n.b.String()})
}

func (n *frameDiff) differsValue(arg, kindA, kindB string) {
	n.ownFound("value "+arg, Difference{Kind: Value, Arg: arg, KindA: kindA, KindB: kindB, Implicit: n.implicit, Field: n.field})
}

func (n *frameDiff) differsCall(callA, callB string) {
	n.ownFound("call "+callA+" "+callB, Difference{Kind: Call, CallA: callA, CallB: callB})
}

func (w *Walker) compareCalls(a, b node) (*outcome, error) {
	nameA, err := w.name(a.frame)
	if err != nil {
		return nil, err
	}
	nameB, err := w.name(b.frame)
	if err != nil {
		return nil, err
	}
	n := &frameDiff{w: w, a: a, b: b, name: nameA}
	if nameA != nameB {
		// Different fields have nothing to compare input by input. Two results
		// of one type are still two objects of that type, which a client can
		// read and name as it does any pair; the calls are kept beside them.
		if ta := typeString(a.frame.Type); ta != "" && ta == typeString(b.frame.Type) && a.frame.Type.Elem == nil {
			f := n.w.objects(a, b, "")
			f.d.CallA, f.d.CallB = nameA, nameB
			n.found.add(f)
		} else {
			n.differsCall(nameA, nameB)
		}
		return &outcome{diffs: n.found}, nil
	}
	fa, fb := a.frame, b.frame

	switch {
	case fa.Receiver != nil && fb.Receiver != nil:
		if err := n.compareRef("receiver", fa.Receiver, fb.Receiver); err != nil {
			return nil, err
		}
	case fa.Receiver != nil || fb.Receiver != nil:
		n.differsCall(withReceiver(nameA, fa), withReceiver(nameB, fb))
	}
	if err := n.compareArgs(fa.Args, fb.Args, "", `argument `); err != nil {
		return nil, err
	}
	n.implicit = true
	err = n.compareImplicitInputs(fa.ImplicitInputs, fb.ImplicitInputs)
	n.implicit = false
	if err != nil {
		return nil, err
	}
	if err := n.compareModules(fa, fb); err != nil {
		return nil, err
	}

	if ta, tb := typeString(fa.Type), typeString(fb.Type); ta != tb {
		n.differsCall(nameA+": "+ta, nameB+": "+tb)
	}
	if fa.Nth != fb.Nth {
		n.differsCall(fmt.Sprintf("%s[%d]", nameA, fa.Nth), fmt.Sprintf("%s[%d]", nameB, fb.Nth))
	}
	if fa.View != fb.View {
		n.differsCall(fmt.Sprintf("%s (view %q)", nameA, fa.View), fmt.Sprintf("%s (view %q)", nameB, fb.View))
	}

	out := &outcome{}
	switch {
	case len(n.found.list) > 0:
		out.diffs = n.found
	case n.leftOut:
		// Nothing a run reads differs: what the calls differ in is in the
		// cache's key for their results, and in no record of a run.
		out.same, out.leftOut, out.equivalent = true, true, n.equivalentInputs
	case n.equivalentInputs:
		out.diffs.add(n.unexplained("the inputs are held equivalent, but the recipes differ"))
	default:
		out.diffs.add(n.unexplained("the recipes differ in nothing a call records"))
	}
	return out, nil
}

// compareModules compares the modules that two calls were made in. They are
// the modules as the cache scopes them to the calls, which is what the results
// of the calls are identified by.
func (n *frameDiff) compareModules(fa, fb *dagql.ResultCall) error {
	switch {
	case fa.Module != nil && fb.Module != nil:
		ra, rb := fa.Module.ResultRef, fb.Module.ResultRef
		switch {
		case ra != nil && rb != nil:
			return n.compareRef("module", ra, rb)
		case ra != nil || rb != nil:
			// One side's module was loaded, and the other's was not.
			n.differsCall(moduleCall(fa.Module), moduleCall(fb.Module))
		case fa.Module.Name != fb.Module.Name:
			n.differsCall(moduleCall(fa.Module), moduleCall(fb.Module))
		}
	case fa.Module != nil:
		n.differsCall(moduleCall(fa.Module), "")
	case fb.Module != nil:
		n.differsCall("", moduleCall(fb.Module))
	}
	return nil
}

// moduleCall names the module a call was made in, as a call is named.
func moduleCall(m *dagql.ResultCallModule) string {
	if m.ResultRef == nil {
		return "module " + m.Name + " (not loaded)"
	}
	return "module " + m.Name
}

// unexplained is the difference of two calls whose inputs are all the same.
func (n *frameDiff) unexplained(note string) found {
	if n.a.id != 0 && n.b.id != 0 {
		return n.w.objects(n.a, n.b, note)
	}
	f := found{d: Difference{Kind: Call, CallA: n.name, CallB: n.name, Note: note}}
	f.key = "call " + n.a.String() + " " + n.b.String()
	return f
}

// compareRef compares two calls referred to by the call n is about.
func (n *frameDiff) compareRef(via string, ra, rb *dagql.ResultCallRef) error {
	a, err := n.w.resolve(ra)
	if err != nil {
		return err
	}
	b, err := n.w.resolve(rb)
	if err != nil {
		return err
	}
	out, err := n.w.compare(a, b)
	if err != nil {
		return err
	}
	switch {
	case out.same:
		n.equivalentInputs = n.equivalentInputs || out.equivalent
		n.leftOut = n.leftOut || out.leftOut
	default:
		name, err := n.w.name(a.frame)
		if err != nil {
			return err
		}
		n.found.addUnder(step{Step: Step{Call: name, Via: via, Module: moduleName(a.frame)}}, out.diffs)
	}
	return nil
}

// compareImplicitInputs compares the implicit inputs of the two calls, but for
// those that records leave out (dagql.LeaveOutOfRecords). Those are not
// differences: where the calls give one a different value, or give it on one
// side only, that is noted for the outcome of the pair (see outcome.leftOut).
func (n *frameDiff) compareImplicitInputs(as, bs []*dagql.ResultCallArg) error {
	var kept, left [2][]*dagql.ResultCallArg
	for i, inputs := range [2][]*dagql.ResultCallArg{as, bs} {
		for _, input := range inputs {
			if dagql.LeftOutOfRecords(input.Name) {
				left[i] = append(left[i], input)
			} else {
				kept[i] = append(kept[i], input)
			}
		}
	}
	n.leftOut = n.leftOut || !equalInputs(left[0], left[1])
	return n.compareArgs(kept[0], kept[1], "", `implicit input `)
}

// equalInputs reports whether two sets of inputs give the same names the same
// scalar values.
func equalInputs(as, bs []*dagql.ResultCallArg) bool {
	if len(as) != len(bs) {
		return false
	}
	byName := make(map[string]*dagql.ResultCallArg, len(bs))
	for _, b := range bs {
		byName[b.Name] = b
	}
	for _, a := range as {
		b, ok := byName[a.Name]
		if !ok || !equalScalars(a.Value, b.Value) {
			return false
		}
	}
	return true
}

func (n *frameDiff) compareArgs(as, bs []*dagql.ResultCallArg, prefix, edge string) error {
	byName := make(map[string]*dagql.ResultCallArg, len(bs))
	for _, b := range bs {
		byName[b.Name] = b
	}
	seen := make(map[string]bool, len(as))
	for _, a := range as {
		seen[a.Name] = true
		b, ok := byName[a.Name]
		if !ok {
			n.differsValue(prefix+a.Name, literalKind(a.Value), "absent")
			continue
		}
		if err := n.compareLiterals(a.Value, b.Value, prefix+a.Name, edge); err != nil {
			return err
		}
	}
	for _, b := range bs {
		if !seen[b.Name] {
			n.differsValue(prefix+b.Name, "absent", literalKind(b.Value))
		}
	}
	return nil
}

// compareLiterals compares two values given to the call n is about. name is
// the argument's name, with where in it the value is; edge says what the
// argument is.
func (n *frameDiff) compareLiterals(a, b *dagql.ResultCallLiteral, name, edge string) error {
	if n.field {
		return n.compareFieldValues(a, b, name)
	}
	if a != nil && b != nil && a.Kind == b.Kind {
		switch a.Kind {
		case dagql.ResultCallLiteralKindResultRef:
			return n.compareRef(edge+strconv.Quote(name), a.ResultRef, b.ResultRef)
		case dagql.ResultCallLiteralKindList:
			if len(a.ListItems) != len(b.ListItems) {
				n.differsValue(name, literalKind(a), literalKind(b))
			}
			for i := range min(len(a.ListItems), len(b.ListItems)) {
				if err := n.compareLiterals(a.ListItems[i], b.ListItems[i], fmt.Sprintf("%s[%d]", name, i), edge); err != nil {
					return err
				}
			}
			return nil
		case dagql.ResultCallLiteralKindObject:
			return n.compareArgs(a.ObjectFields, b.ObjectFields, name+".", edge)
		}
	}
	if !equalScalars(a, b) {
		n.differsValue(name, literalKind(a), literalKind(b))
	}
	return nil
}

// equalScalars compares two values the way the recipe digest does.
func equalScalars(a, b *dagql.ResultCallLiteral) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case dagql.ResultCallLiteralKindNull:
		return true
	case dagql.ResultCallLiteralKindBool:
		return a.BoolValue == b.BoolValue
	case dagql.ResultCallLiteralKindInt:
		return a.IntValue == b.IntValue
	case dagql.ResultCallLiteralKindFloat:
		return math.Float64bits(a.FloatValue) == math.Float64bits(b.FloatValue)
	case dagql.ResultCallLiteralKindString:
		return a.StringValue == b.StringValue
	case dagql.ResultCallLiteralKindBytes:
		return slices.Equal(a.BytesValue, b.BytesValue)
	case dagql.ResultCallLiteralKindEnum:
		return a.EnumValue == b.EnumValue
	case dagql.ResultCallLiteralKindDigestedString:
		// Only the digest is identity; the value is payload.
		return a.DigestedStringDigest == b.DigestedStringDigest
	case dagql.ResultCallLiteralKindResultRef, dagql.ResultCallLiteralKindList, dagql.ResultCallLiteralKindObject:
		return false
	default:
		return false
	}
}

// literalKind names the kind of a value, without the value.
func literalKind(lit *dagql.ResultCallLiteral) string {
	switch {
	case lit == nil:
		return "absent"
	case lit.Kind == dagql.ResultCallLiteralKindDigestedString:
		// A string that the recipe records by a digest of its own.
		return "string"
	case lit.Kind == dagql.ResultCallLiteralKindResultRef:
		return "object"
	default:
		return string(lit.Kind)
	}
}

// name is the name a reader recognizes a call by: Type.field.
func (w *Walker) name(frame *dagql.ResultCall) (string, error) {
	recv := "Query"
	if frame.Receiver != nil {
		r, err := w.resolve(frame.Receiver)
		if err != nil {
			return "", fmt.Errorf("receiver of %s: %w", fieldName(frame), err)
		}
		recv = namedType(r.frame.Type)
	}
	return recv + "." + fieldName(frame), nil
}

func withReceiver(name string, frame *dagql.ResultCall) string {
	if frame.Receiver == nil {
		return name + " (no receiver)"
	}
	return name + " (with a receiver)"
}

func fieldName(frame *dagql.ResultCall) string {
	if frame.Kind == dagql.ResultCallKindSynthetic {
		return frame.SyntheticOp
	}
	return frame.Field
}

func moduleName(frame *dagql.ResultCall) string {
	if frame.Module == nil {
		return ""
	}
	return frame.Module.Name
}

func namedType(t *dagql.ResultCallType) string {
	for t != nil && t.NamedType == "" {
		t = t.Elem
	}
	if t == nil {
		return ""
	}
	return t.NamedType
}

func astType(t *dagql.ResultCallType) *ast.Type {
	if t == nil {
		return nil
	}
	return &ast.Type{NamedType: t.NamedType, NonNull: t.NonNull, Elem: astType(t.Elem)}
}

func typeString(t *dagql.ResultCallType) string {
	if t == nil {
		return ""
	}
	var s string
	if t.Elem != nil {
		s = "[" + typeString(t.Elem) + "]"
	} else {
		s = t.NamedType
	}
	if t.NonNull {
		s += "!"
	}
	return s
}
