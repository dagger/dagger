package recipediff

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dagger/dagger/dagql"
)

// Stored is what an object of a module's own type holds: its fields. The
// content digest of such an object is made of them and of the module its type
// is of, which the call that made the object scopes (see compareModules), so two
// objects that differ are told apart by comparing them. A value is never
// reported, only where it differs.
type Stored struct {
	// Fields are the object's fields, by the names its module's source gives
	// them.
	Fields []StoredField
}

// StoredField is one field of an object.
type StoredField struct {
	Name  string
	Value StoredValue
}

// StoredKind says what a stored value is.
type StoredKind string

const (
	// StoredNull is a value that is not there.
	StoredNull StoredKind = "null"
	// StoredScalar is a plain value: Scalar holds it.
	StoredScalar StoredKind = "scalar"
	// StoredResult is a result of the cache: Result is its ID.
	StoredResult StoredKind = "result"
	// StoredList is a list: Items are its elements.
	StoredList StoredKind = "list"
	// StoredMap is a map or an object stored inline: Entries are its values by
	// key. The keys can be data, so they are matched and never reported. An
	// object of a module's own type that a field keeps by its handle, and that
	// the content digest takes by its fields, is a map too: Type is its type.
	StoredMap StoredKind = "map"
)

// StoredValue is a value of a field.
type StoredValue struct {
	Kind   StoredKind
	Scalar *dagql.ResultCallLiteral
	// Result is the result the value names: that of a StoredResult, and of a
	// StoredMap read from the object a field keeps by its handle.
	Result  uint64
	Items   []StoredValue
	Entries map[string]StoredValue
	// Type is the name of the type of a StoredMap that is an object of a module's
	// own type, which the content digest takes by its type and its fields, and
	// not by the call that made it: one that a field keeps by its handle, or
	// stores inline as the type of its declaration. It is empty for any other
	// map.
	Type string
}

// compareStored compares two objects of one module type by what they hold. It
// returns nil when it finds nothing to say: the objects are not both module
// objects identified by content of one type, what one holds is not known, or
// what they hold is the same. The caller then walks their calls.
func (w *Walker) compareStored(a, b node) *outcome {
	if a.id == 0 || b.id == 0 || !a.res.Module || !b.res.Module || !a.res.Content || !b.res.Content ||
		a.res.Stored == nil || b.res.Stored == nil || typeString(a.frame.Type) != typeString(b.frame.Type) {
		return nil
	}
	sa, sb := a.res.Stored(), b.res.Stored()
	if sa == nil || sb == nil {
		return nil
	}
	name, err := w.name(a.frame)
	if err != nil {
		return nil
	}
	n := &frameDiff{w: w, a: a, b: b, name: name, field: true}
	if err := n.compareStoredObjects(a.frame, b.frame, sa, sb); err != nil {
		// What is held cannot be read as it should be: the calls say what they can.
		return nil
	}
	if len(n.found.list) == 0 {
		return nil
	}
	return &outcome{diffs: n.found}
}

func (n *frameDiff) compareStoredObjects(fa, fb *dagql.ResultCall, sa, sb *Stored) error {
	if err := n.compareModules(fa, fb); err != nil {
		return err
	}
	byName := make(map[string]StoredValue, len(sb.Fields))
	for _, f := range sb.Fields {
		byName[f.Name] = f.Value
	}
	seen := make(map[string]bool, len(sa.Fields))
	for _, f := range sa.Fields {
		seen[f.Name] = true
		vb, ok := byName[f.Name]
		if !ok {
			n.differsValue(f.Name, f.Value.kind(), "absent")
			continue
		}
		if err := n.compareStoredValues(f.Value, vb, f.Name); err != nil {
			return err
		}
	}
	for _, f := range sb.Fields {
		if !seen[f.Name] {
			n.differsValue(f.Name, "absent", f.Value.kind())
		}
	}
	return nil
}

// compareStoredValues compares two values of the field called name. Whatever
// is inside the value, a difference is reported against the field: that is the
// only name that is the module's own.
func (n *frameDiff) compareStoredValues(a, b StoredValue, name string) error {
	a, b = sameForm(a, b)
	if a.Kind != b.Kind {
		n.differsValue(name, a.kind(), b.kind())
		return nil
	}
	switch a.Kind {
	case StoredNull:
		return nil
	case StoredScalar:
		if !equalScalars(a.Scalar, b.Scalar) {
			n.differsValue(name, a.kind(), b.kind())
		}
	case StoredResult:
		return n.compareRef("field "+strconv.Quote(name), &dagql.ResultCallRef{ResultID: a.Result}, &dagql.ResultCallRef{ResultID: b.Result})
	case StoredList:
		return n.compareStoredLists(a.Items, b.Items, name)
	case StoredMap:
		if a.Type != b.Type {
			n.differsValue(name, a.kind(), b.kind())
			return nil
		}
		keys := make([]string, 0, len(a.Entries)+len(b.Entries))
		for k := range a.Entries {
			keys = append(keys, k)
		}
		for k := range b.Entries {
			if _, ok := a.Entries[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			va, inA := a.Entries[k]
			vb, inB := b.Entries[k]
			switch {
			case inA && inB:
				if err := n.compareStoredValues(va, vb, name); err != nil {
					return err
				}
			case inA:
				n.differsValue(name, va.kind(), "absent")
			default:
				n.differsValue(name, "absent", vb.kind())
			}
		}
	}
	return nil
}

// sameForm gives two values that name results one form. An object that a field
// keeps by its handle is read by its fields only where it is its holder's
// module's own, as that module was loaded, and two holders can be of two loads
// of one module that share the object. Such a pair is compared as the two
// results it is.
func sameForm(a, b StoredValue) (StoredValue, StoredValue) {
	if a.Kind != b.Kind && a.Result != 0 && b.Result != 0 {
		a = StoredValue{Kind: StoredResult, Result: a.Result}
		b = StoredValue{Kind: StoredResult, Result: b.Result}
	}
	return a, b
}

// compareStoredLists compares two lists. An element that both lists have, where
// they have it, is left out, one for one, and the others are paired in order,
// so that an element that is gone does not shift every pair after it. Elements
// both lists have in another order are a difference of the list.
func (n *frameDiff) compareStoredLists(as, bs []StoredValue, name string) error {
	matched := make([]int, len(as))
	taken := make([]bool, len(bs))
	// What is identical is matched at once.
	queues := make(map[string][]int, len(bs))
	for j, b := range bs {
		k := b.exactKey()
		queues[k] = append(queues[k], j)
	}
	for i, a := range as {
		matched[i] = -1
		k := a.exactKey()
		if q := queues[k]; len(q) > 0 {
			matched[i], queues[k] = q[0], q[1:]
			taken[matched[i]] = true
		}
	}
	// What the cache holds interchangeable is matched among the rest.
	for i, a := range as {
		if matched[i] >= 0 {
			continue
		}
		for j, b := range bs {
			if taken[j] {
				continue
			}
			same, err := n.sameStored(a, b)
			if err != nil {
				return err
			}
			if same {
				matched[i], taken[j] = j, true
				break
			}
		}
	}
	var restA, restB []StoredValue
	last := -1
	moved := false
	for i, a := range as {
		if matched[i] < 0 {
			restA = append(restA, a)
			continue
		}
		moved = moved || matched[i] < last
		last = max(last, matched[i])
	}
	for j, b := range bs {
		if !taken[j] {
			restB = append(restB, b)
		}
	}
	for i := range min(len(restA), len(restB)) {
		if err := n.compareStoredValues(restA[i], restB[i], name); err != nil {
			return err
		}
	}
	for _, extra := range restA[min(len(restA), len(restB)):] {
		n.differsValue(name, extra.kind(), "absent")
	}
	for _, extra := range restB[min(len(restA), len(restB)):] {
		n.differsValue(name, "absent", extra.kind())
	}
	if moved {
		n.differsValue(name, string(StoredList), string(StoredList))
	}
	return nil
}

// sameStored reports whether two values are the same: results are the same by
// identity or by what the cache holds interchangeable. Nothing is walked into.
func (n *frameDiff) sameStored(a, b StoredValue) (bool, error) {
	a, b = sameForm(a, b)
	if a.Kind != b.Kind {
		return false, nil
	}
	switch a.Kind {
	case StoredNull:
		return true, nil
	case StoredScalar:
		return equalScalars(a.Scalar, b.Scalar), nil
	case StoredResult:
		if a.Result == b.Result {
			return true, nil
		}
		ra, err := n.w.resolve(&dagql.ResultCallRef{ResultID: a.Result})
		if err != nil {
			return false, err
		}
		rb, err := n.w.resolve(&dagql.ResultCallRef{ResultID: b.Result})
		if err != nil {
			return false, err
		}
		return ra.nodeKey == rb.nodeKey || n.w.equivalent(ra, rb), nil
	case StoredList:
		if len(a.Items) != len(b.Items) {
			return false, nil
		}
		for i := range a.Items {
			same, err := n.sameStored(a.Items[i], b.Items[i])
			if err != nil || !same {
				return false, err
			}
		}
		return true, nil
	case StoredMap:
		if a.Type != b.Type || len(a.Entries) != len(b.Entries) {
			return false, nil
		}
		for k, va := range a.Entries {
			vb, ok := b.Entries[k]
			if !ok {
				return false, nil
			}
			same, err := n.sameStored(va, vb)
			if err != nil || !same {
				return false, err
			}
		}
		return true, nil
	}
	return false, nil
}

// kind names what a value is, without the value, as a difference reports it.
func (v StoredValue) kind() string {
	switch v.Kind {
	case StoredNull:
		return "null"
	case StoredScalar:
		return literalKind(v.Scalar)
	case StoredResult:
		return "object"
	case StoredList:
		return "list"
	case StoredMap:
		if v.Type != "" {
			return "object"
		}
		return "map"
	}
	return string(v.Kind)
}

// exactKey is a string that two values share when they are identical. It is
// only compared, never reported.
func (v StoredValue) exactKey() string {
	var sb strings.Builder
	v.writeKey(&sb)
	return sb.String()
}

func (v StoredValue) writeKey(sb *strings.Builder) {
	switch v.Kind {
	case StoredScalar:
		l := v.Scalar
		if l == nil {
			sb.WriteString("s:nil;")
			return
		}
		fmt.Fprintf(sb, "s:%s:", l.Kind)
		switch l.Kind {
		case dagql.ResultCallLiteralKindBool:
			fmt.Fprint(sb, l.BoolValue)
		case dagql.ResultCallLiteralKindInt:
			fmt.Fprint(sb, l.IntValue)
		case dagql.ResultCallLiteralKindFloat:
			fmt.Fprint(sb, strconv.FormatFloat(l.FloatValue, 'g', -1, 64))
		case dagql.ResultCallLiteralKindString:
			fmt.Fprintf(sb, "%d:%s", len(l.StringValue), l.StringValue)
		case dagql.ResultCallLiteralKindEnum:
			fmt.Fprintf(sb, "%d:%s", len(l.EnumValue), l.EnumValue)
		case dagql.ResultCallLiteralKindBytes:
			fmt.Fprintf(sb, "%d:%x", len(l.BytesValue), l.BytesValue)
		case dagql.ResultCallLiteralKindDigestedString:
			sb.WriteString(l.DigestedStringDigest.String())
		}
		sb.WriteString(";")
	case StoredResult:
		fmt.Fprintf(sb, "r:%d;", v.Result)
	case StoredList:
		sb.WriteString("[")
		for _, item := range v.Items {
			item.writeKey(sb)
		}
		sb.WriteString("];")
	case StoredMap:
		keys := make([]string, 0, len(v.Entries))
		for k := range v.Entries {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(sb, "%d:%s{", len(v.Type), v.Type)
		for _, k := range keys {
			fmt.Fprintf(sb, "%d:%s=", len(k), k)
			v.Entries[k].writeKey(sb)
		}
		sb.WriteString("};")
	default:
		sb.WriteString("n;")
	}
}
