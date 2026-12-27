package dagql

import (
	"cmp"
	"iter"
)

// idSetIndex maps each key to a set of members, as the read index's tables do:
// the terms under a key of answers, the terms of a result, the terms of a plan.
// Nearly every key has one member, so a key's only member is
// held in the map's own slot, and a set (idSet) is made only for a key with
// two or more: one member costs its key a slot and nothing else, where a set
// of its own costs two allocations beside the slot. A key whose set falls
// back to one member moves back into a slot. A key is in one of the two maps
// at most. The zero value is empty and ready for use. Like the e-graph, it is
// guarded by egraphMu.
//
// Each of the two maps counts the keys deleted from it since it was made
// (mapSlack): a Go map keeps the tables it grew to, so after a prune the cache
// rebuilds one that has lost enough of its keys (rebuildGraphMaps).
type idSetIndex[K comparable, V cmp.Ordered] struct {
	one  map[K]V
	many map[K]*idSet[V]

	oneSlack, manySlack mapSlack
}

// Insert adds v to k's members, and reports whether k didn't have it.
func (x *idSetIndex[K, V]) Insert(k K, v V) bool {
	if only, ok := x.one[k]; ok {
		if only == v {
			return false
		}
		deleteCounted(x.one, k, &x.oneSlack)
		if x.many == nil {
			x.many = make(map[K]*idSet[V])
		}
		x.many[k] = idSetOf(only, v)
		return true
	}
	if set := x.many[k]; set != nil {
		return set.Insert(v)
	}
	if x.one == nil {
		x.one = make(map[K]V)
	}
	x.one[k] = v
	return true
}

// Remove removes v from k's members, and reports whether k had it.
func (x *idSetIndex[K, V]) Remove(k K, v V) bool {
	if only, ok := x.one[k]; ok {
		if only != v {
			return false
		}
		deleteCounted(x.one, k, &x.oneSlack)
		return true
	}
	set := x.many[k]
	if !set.Remove(v) {
		return false
	}
	if set.Size() > 1 {
		return true
	}
	deleteCounted(x.many, k, &x.manySlack)
	for last := range set.All() {
		if x.one == nil {
			x.one = make(map[K]V)
		}
		x.one[k] = last
	}
	return true
}

// Size is how many members k has.
func (x *idSetIndex[K, V]) Size(k K) int {
	if _, ok := x.one[k]; ok {
		return 1
	}
	return x.many[k].Size()
}

// All yields each of k's members once, in no order a caller may rely on.
// The caller changes no key's members while it iterates.
func (x *idSetIndex[K, V]) All(k K) iter.Seq[V] {
	return func(yield func(V) bool) {
		if only, ok := x.one[k]; ok {
			yield(only)
			return
		}
		for v := range x.many[k].All() {
			if !yield(v) {
				return
			}
		}
	}
}

// Items yields each of k's members once, in ascending order. The caller
// changes no key's members while it iterates.
func (x *idSetIndex[K, V]) Items(k K) iter.Seq[V] {
	return func(yield func(V) bool) {
		if only, ok := x.one[k]; ok {
			yield(only)
			return
		}
		for v := range x.many[k].Items() {
			if !yield(v) {
				return
			}
		}
	}
}
