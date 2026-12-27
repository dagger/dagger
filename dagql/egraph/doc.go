// Package egraph is the cache's e-graph in columns: which digests are equal,
// which calls (terms) have which output, and which entries are found under
// which digest. It stores no result. An entry is a number here, with what the
// rules need to know of it: until when it can be used, and by which digests
// calls find it.
//
// # Rules
//
// Two digests are equal once something said so (Call.Equal, Graph.Join), or
// once two terms with equal inputs gave them as outputs (congruence). Digests
// that are equal are one class. A term whose call can give another value each
// time it runs (Call.Differs) joins nothing: several such terms can share a
// key, each with an output of its own.
//
// An entry is in the class of the digest that names its value, and calls find
// it by the digests it is posted under. A digest it is posted under needn't be
// in its class: it then finds the entry and says nothing of its value.
//
// When an entry leaves a class in which no entry can be used any more, the
// terms with that class as output go. An entry that merely expires takes
// nothing along. A class, with all its digests, stays while an entry, a term or
// a pin uses it.
//
// # Memory
//
// The rows hold no pointers: they name each other by number, in pages the
// garbage collector doesn't scan. A row that is freed is used again.
package egraph
