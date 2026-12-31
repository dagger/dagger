package recipediff

import (
	"strconv"

	"github.com/dagger/dagger/dagql"
)

// compareDescribed compares two objects of one module type by what their
// content digests are made of, which Result.Described gives as calls whose
// arguments are the objects' fields. It returns nil when it finds nothing to
// say: the objects are not both module objects identified by content of one
// type, what one is made of is not known, or what they are made of is the
// same. The caller then walks their calls.
func (w *Walker) compareDescribed(a, b node) *outcome {
	if a.id == 0 || b.id == 0 || !a.res.Module || !b.res.Module || !a.res.Content || !b.res.Content ||
		a.res.Described == nil || b.res.Described == nil || typeString(a.frame.Type) != typeString(b.frame.Type) {
		return nil
	}
	da, db := a.res.Described(), b.res.Described()
	if da == nil || db == nil {
		return nil
	}
	name, err := w.name(a.frame)
	if err != nil {
		return nil
	}
	n := &frameDiff{w: w, a: a, b: b, name: name, field: true}
	// The digest takes the object by its module too, which the call that made
	// the object scopes.
	if err := n.compareModules(a.frame, b.frame); err != nil {
		return nil
	}
	if err := n.compareArgs(da.Args, db.Args, "", "field "); err != nil {
		// What the objects are made of cannot be read as it should be: the
		// calls say what they can.
		return nil
	}
	if len(n.found.list) == 0 {
		return nil
	}
	return &outcome{diffs: n.found}
}

// compareFieldValues compares two values of the field called name. Whatever is
// inside the value, a difference is reported against the field: that is the
// only name that is surely the module's own, as the keys of a map can be data.
func (n *frameDiff) compareFieldValues(a, b *dagql.ResultCallLiteral, name string) error {
	a, b = orNull(a), orNull(b)
	switch {
	case a.Kind == dagql.ResultCallLiteralKindResultRef && b.Kind == dagql.ResultCallLiteralKindResultRef:
		ra, rb := a.ResultRef, b.ResultRef
		switch {
		case ra.Call != nil && rb.Call != nil:
			return n.compareDescribedObjects(ra.Call, rb.Call, name)
		case ra.Call != nil || rb.Call != nil:
			// The digest takes one side's object by its fields and the other's
			// as a whole: they are no pair to look inside.
			n.differsValue(name, fieldKind(a), fieldKind(b))
			return nil
		}
		return n.compareRef("field "+strconv.Quote(name), ra, rb)
	case a.Kind != b.Kind:
		n.differsValue(name, fieldKind(a), fieldKind(b))
	case a.Kind == dagql.ResultCallLiteralKindList:
		return n.compareFieldLists(a.ListItems, b.ListItems, name)
	case a.Kind == dagql.ResultCallLiteralKindObject:
		return n.compareFieldEntries(a.ObjectFields, b.ObjectFields, name)
	case !equalScalars(a, b):
		n.differsValue(name, fieldKind(a), fieldKind(b))
	}
	return nil
}

// compareDescribedObjects compares two objects of a module's own type that the
// digest takes by their fields. Their modules are not compared: the holder's
// module, which the walk compares first, includes the modules it can hold an
// object of, and names their change (see TestObjectsOfOtherModulesKeptInFields).
func (n *frameDiff) compareDescribedObjects(a, b *dagql.ResultCall, name string) error {
	if typeString(a.Type) != typeString(b.Type) {
		n.differsValue(name, "object", "object")
		return nil
	}
	return n.compareFieldEntries(a.Args, b.Args, name)
}

// compareFieldEntries compares the entries of two maps, or the fields of two
// objects, by name. The names are never reported.
func (n *frameDiff) compareFieldEntries(as, bs []*dagql.ResultCallArg, name string) error {
	byName := make(map[string]*dagql.ResultCallLiteral, len(bs))
	for _, b := range bs {
		byName[b.Name] = b.Value
	}
	seen := make(map[string]bool, len(as))
	for _, a := range as {
		seen[a.Name] = true
		vb, ok := byName[a.Name]
		if !ok {
			n.differsValue(name, fieldKind(a.Value), "absent")
			continue
		}
		if err := n.compareFieldValues(a.Value, vb, name); err != nil {
			return err
		}
	}
	for _, b := range bs {
		if !seen[b.Name] {
			n.differsValue(name, "absent", fieldKind(b.Value))
		}
	}
	return nil
}

// compareFieldLists compares two lists. An element that is the same in both
// lists at one place is left out first, then one that both lists have at
// other places, one for one, and the others are paired in order, so that an
// element that is gone does not shift every pair after it. Elements both lists
// have in another order are a difference of the list.
func (n *frameDiff) compareFieldLists(as, bs []*dagql.ResultCallLiteral, name string) error {
	matched := make([]int, len(as))
	taken := make([]bool, len(bs))
	for i := range matched {
		matched[i] = -1
	}
	// What is the same where it is is matched first, so that two equal
	// elements are not paired across their places.
	for i := range min(len(as), len(bs)) {
		same, err := n.sameLiteral(as[i], bs[i])
		if err != nil {
			return err
		}
		if same {
			matched[i], taken[i] = i, true
		}
	}
	for i, a := range as {
		if matched[i] >= 0 {
			continue
		}
		for j, b := range bs {
			if taken[j] {
				continue
			}
			same, err := n.sameLiteral(a, b)
			if err != nil {
				return err
			}
			if same {
				matched[i], taken[j] = j, true
				break
			}
		}
	}
	var restA, restB []*dagql.ResultCallLiteral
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
		if err := n.compareFieldValues(restA[i], restB[i], name); err != nil {
			return err
		}
	}
	for _, extra := range restA[min(len(restA), len(restB)):] {
		n.differsValue(name, fieldKind(extra), "absent")
	}
	for _, extra := range restB[min(len(restA), len(restB)):] {
		n.differsValue(name, "absent", fieldKind(extra))
	}
	if moved {
		n.differsValue(name, "list", "list")
	}
	return nil
}

// sameLiteral reports whether two values of fields are the same: results are
// the same by identity or by what the cache holds interchangeable. Nothing is
// walked into.
func (n *frameDiff) sameLiteral(a, b *dagql.ResultCallLiteral) (bool, error) {
	a, b = orNull(a), orNull(b)
	if a.Kind != b.Kind {
		return false, nil
	}
	switch a.Kind {
	case dagql.ResultCallLiteralKindResultRef:
		ra, rb := a.ResultRef, b.ResultRef
		switch {
		case ra.Call != nil && rb.Call != nil:
			if typeString(ra.Call.Type) != typeString(rb.Call.Type) {
				return false, nil
			}
			return n.sameArgs(ra.Call.Args, rb.Call.Args)
		case ra.Call != nil || rb.Call != nil:
			return false, nil
		case ra.ResultID == rb.ResultID:
			return true, nil
		}
		na, err := n.w.resolve(ra)
		if err != nil {
			return false, err
		}
		nb, err := n.w.resolve(rb)
		if err != nil {
			return false, err
		}
		return na.nodeKey == nb.nodeKey || n.w.equivalent(na, nb), nil
	case dagql.ResultCallLiteralKindList:
		if len(a.ListItems) != len(b.ListItems) {
			return false, nil
		}
		for i := range a.ListItems {
			same, err := n.sameLiteral(a.ListItems[i], b.ListItems[i])
			if err != nil || !same {
				return false, err
			}
		}
		return true, nil
	case dagql.ResultCallLiteralKindObject:
		return n.sameArgs(a.ObjectFields, b.ObjectFields)
	}
	return equalScalars(a, b), nil
}

// sameArgs reports whether two sets of named values give the same names the
// same values.
func (n *frameDiff) sameArgs(as, bs []*dagql.ResultCallArg) (bool, error) {
	if len(as) != len(bs) {
		return false, nil
	}
	byName := make(map[string]*dagql.ResultCallLiteral, len(bs))
	for _, b := range bs {
		byName[b.Name] = b.Value
	}
	for _, a := range as {
		vb, ok := byName[a.Name]
		if !ok {
			return false, nil
		}
		same, err := n.sameLiteral(a.Value, vb)
		if err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

// orNull is lit, or a null for a value that is not there.
func orNull(lit *dagql.ResultCallLiteral) *dagql.ResultCallLiteral {
	if lit == nil {
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindNull}
	}
	return lit
}

// fieldKind names what a value of a field is, without the value, as a
// difference reports it.
func fieldKind(lit *dagql.ResultCallLiteral) string {
	switch lit = orNull(lit); lit.Kind {
	case dagql.ResultCallLiteralKindNull:
		return "null"
	case dagql.ResultCallLiteralKindObject:
		// A map, which can hold data: an object of a module's type is a
		// reference to its description.
		return "map"
	}
	return literalKind(lit)
}
