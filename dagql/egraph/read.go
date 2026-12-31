package egraph

import (
	"cmp"
	"iter"
	"slices"

	"github.com/opencontainers/go-digest"
)

// What only reads the graph, for any number of readers at once. An iterator is
// for as long as nobody writes.

// Lookup are the entries a digest finds: those posted under it, in order, and
// then the rest of its class, in none. posted says which of the two an entry
// is. What expired is among them.
func (g *Graph) Lookup(d digest.Digest, now int64) iter.Seq2[EntryID, bool] {
	return func(yield func(EntryID, bool) bool) {
		if d == "" {
			return
		}
		n := parse(d)
		r := g.lookup(&n, 0)
		if r == 0 {
			return
		}
		row := g.names.at(r)
		touch(&row.used, clock(now))
		for i := row.posts; i != 0; i = g.posts.at(i).next {
			if !yield(EntryID(g.posts.at(i).who&postID), true) {
				return
			}
		}
		for e := g.names.at(g.root(r)).members; e != 0; e = g.entries.at(e).next {
			if g.posted(e, r) == 0 && !yield(g.entries.at(e).id, false) {
				return
			}
		}
	}
}

// Term returns the classes that calls like this one gave, over inputs equal to
// these: several, only where they can differ. They come in the order of the
// numbers of the terms that gave them, so the class given first comes first,
// unless its term has the number of one that is gone. missing is the first input
// whose digest is in no class, or -1.
func (g *Graph) Term(self digest.Digest, inputs []digest.Digest, now int64) (out []Class, missing int) {
	at := clock(now)
	rows := make([]uint32, len(inputs))
	roots := make([]uint32, len(inputs))
	for i, d := range inputs {
		n := parse(d)
		if rows[i] = g.lookup(&n, 0); rows[i] == 0 || g.loose(rows[i]) {
			return nil, i
		}
		roots[i] = g.root(rows[i])
	}
	n := parse(self)
	it := g.byKey.find(keyHashOf(&n, roots))
next:
	for t := it.next(); t != 0; t = it.next() {
		if !g.hasKey(t, &n, roots) {
			continue
		}
		term := g.terms.at(t)
		touch(&term.used, at)
		c := g.classOf(term.out)
		for _, had := range out {
			if had == c {
				continue next
			}
		}
		out = append(out, c)
	}
	if len(out) > 1 {
		first := make(map[Class]uint32, len(out))
		it := g.byKey.find(keyHashOf(&n, roots))
		for t := it.next(); t != 0; t = it.next() {
			if !g.hasKey(t, &n, roots) {
				continue
			}
			if c := g.classOf(g.terms.at(t).out); first[c] == 0 || t < first[c] {
				first[c] = t
			}
		}
		slices.SortFunc(out, func(a, b Class) int { return cmp.Compare(first[a], first[b]) })
	}
	if len(out) > 0 {
		for _, r := range rows {
			touch(&g.names.at(r).used, at)
		}
	}
	return out, -1
}

// TermsOfCall are the terms of calls like this one, over inputs equal to these,
// each with the class that it gave. It sets no time of last use.
func (g *Graph) TermsOfCall(self digest.Digest, inputs []digest.Digest) iter.Seq2[TermID, Class] {
	return func(yield func(TermID, Class) bool) {
		roots := make([]uint32, len(inputs))
		for i, d := range inputs {
			n := parse(d)
			r := g.lookup(&n, 0)
			if r == 0 || g.loose(r) {
				return
			}
			roots[i] = g.root(r)
		}
		n := parse(self)
		it := g.byKey.find(keyHashOf(&n, roots))
		for t := it.next(); t != 0; t = it.next() {
			if g.hasKey(t, &n, roots) && !yield(TermID(t), g.classOf(g.terms.at(t).out)) {
				return
			}
		}
	}
}

// Knows reports whether the graph has the entry, and Teach would change nothing
// but times of last use.
func (g *Graph) Knows(id EntryID, c *Call, now int64) bool {
	e := g.entry(id)
	if e == 0 {
		return false
	}
	at, entry := clock(now), g.entries.at(e)
	root := uint32(0)
	if entry.name != 0 {
		root = g.root(entry.name)
	}
	row := func(d digest.Digest) uint32 {
		n := parse(d)
		r := g.lookup(&n, 0)
		if r != 0 {
			touch(&g.names.at(r).used, at)
		}
		return r
	}
	in := func(d digest.Digest) bool {
		if d == "" {
			return true
		}
		r := row(d)
		return r != 0 && root != 0 && g.root(r) == root
	}
	if !in(c.Value) || !c.Differs && !in(c.Key) || c.Own && c.Value != "" && row(c.Value) != entry.name {
		return false
	}
	for _, equal := range c.Equal {
		if !in(equal.Digest) {
			return false
		}
		if equal.Digest == "" || equal.Label == "" {
			continue
		}
		label, ok := g.labelIDs[equal.Label]
		if !ok || !g.labeled(root, row(equal.Digest), label) {
			return false
		}
	}
	if c.Key != "" {
		r := row(c.Key)
		if r == 0 {
			return false
		}
		i := g.posted(e, r)
		if i == 0 || c.Own && g.posts.at(i).who&postOwn == 0 {
			return false
		}
	}
	for _, d := range c.Finds {
		if d == "" {
			continue
		}
		if r := row(d); r == 0 || g.posted(e, r) == 0 {
			return false
		}
	}
	return c.Self == "" || root == 0 || g.knowsTerm(e, root, c, at)
}

func (g *Graph) knowsTerm(e, root uint32, c *Call, now uint32) bool {
	if len(c.Inputs) > termInputs {
		return true
	}
	roots := make([]uint32, len(c.Inputs))
	for i, input := range c.Inputs {
		if input.Digest == "" {
			continue
		}
		n := parse(input.Digest)
		r := g.lookup(&n, 0)
		if r == 0 {
			return false
		}
		touch(&g.names.at(r).used, now)
		roots[i] = g.root(r)
	}
	self := parse(c.Self)
	it := g.byKey.find(keyHashOf(&self, roots))
	for t := it.next(); t != 0; t = it.next() {
		row := g.terms.at(t)
		if (row.meta&termDiffer != 0) != c.Differs || !g.hasKey(t, &self, roots) || g.root(row.out) != root {
			continue
		}
		for i, input := range c.Inputs {
			if input.Result && g.slots.at(row.slots+uint32(i)).of&slotResult == 0 {
				return false
			}
		}
		touch(&row.used, now)
		return !c.Own || !c.Differs || g.entries.at(e).made == t
	}
	return false
}

// loose reports whether a digest is in no class: it only finds entries.
func (g *Graph) loose(r uint32) bool {
	row := g.names.at(r)
	return row.ring == r && row.members == 0 && row.slots == 0 && row.terms == 0
}

// classOf is the class of a digest's row.
func (g *Graph) classOf(r uint32) Class {
	if r == 0 {
		return 0
	}
	return Class(g.names.at(g.root(r)).watch)
}

// classRoot is the root of a class, or 0.
func (g *Graph) classRoot(c Class) uint32 {
	if !g.classes.has(uint32(c)) {
		return 0
	}
	return *g.classes.at(uint32(c))
}

// Find returns the class of a digest, or 0 for one that is in none.
func (g *Graph) Find(d digest.Digest) Class {
	n := parse(d)
	r := g.lookup(&n, 0)
	if r == 0 || g.loose(r) {
		return 0
	}
	return g.classOf(r)
}

// ClassOf returns the class of an entry, or 0.
func (g *Graph) ClassOf(id EntryID) Class {
	if e := g.entry(id); e != 0 {
		return g.classOf(g.entries.at(e).name)
	}
	return 0
}

// Has reports whether a class is one: its number names it.
func (g *Graph) Has(c Class) bool { return g.classRoot(c) != 0 }

// Entries are a class's entries, in no order.
func (g *Graph) Entries(c Class) iter.Seq[EntryID] {
	return func(yield func(EntryID) bool) {
		root := g.classRoot(c)
		if root == 0 {
			return
		}
		for e := g.names.at(root).members; e != 0; e = g.entries.at(e).next {
			if !yield(g.entries.at(e).id) {
				return
			}
		}
	}
}

// Digests are a class's digests, in no order.
func (g *Graph) Digests(c Class) iter.Seq[digest.Digest] {
	return func(yield func(digest.Digest) bool) {
		g.eachDigest(c, func(r uint32) bool { return yield(g.digest(r)) })
	}
}

func (g *Graph) eachDigest(c Class, yield func(uint32) bool) {
	if root := g.classRoot(c); root != 0 && !g.loose(root) {
		g.eachOf(root, yield)
	}
}

// eachOf yields the digests of the class of a root.
func (g *Graph) eachOf(root uint32, yield func(uint32) bool) {
	for r := root; yield(r); {
		if r = g.names.at(r).ring; r == root {
			return
		}
	}
}

func (g *Graph) digest(r uint32) digest.Digest {
	row := g.names.at(r)
	n := g.arena.interned(row.kind(), row.word)
	return n.digest()
}

// Labeled are the digests of a class that have a label, once for each label.
func (g *Graph) Labeled(c Class) iter.Seq[Labeled] {
	return func(yield func(Labeled) bool) {
		root := g.classRoot(c)
		if root == 0 {
			return
		}
		last := g.names.at(root).labels
		for i := last; i != 0; {
			i = g.labels.at(i).next
			row := g.labels.at(i)
			if !yield(Labeled{Digest: g.digest(uint32(row.name)), Label: g.labelNames[row.label]}) || i == last {
				return
			}
		}
	}
}

// Terms are the terms that gave a class, in no order.
func (g *Graph) Terms(c Class) iter.Seq[TermID] {
	return func(yield func(TermID) bool) {
		g.eachDigest(c, func(r uint32) bool {
			for t := g.names.at(r).terms; t != 0; t = g.terms.at(t).next {
				if !yield(TermID(t)) {
					return false
				}
			}
			return true
		})
	}
}

// InputOf are the terms that take a class as an input, once for each input.
func (g *Graph) InputOf(c Class) iter.Seq[TermID] {
	return func(yield func(TermID) bool) {
		root := g.classRoot(c)
		if root == 0 {
			return
		}
		for s := g.names.at(root).slots; s != 0; s = g.slots.at(s).next {
			if of := g.slots.at(s).of; of&slotPin == 0 && !yield(TermID(of&slotUser)) {
				return
			}
		}
	}
}

// Posting is a digest that finds an entry.
type Posting struct {
	Digest digest.Digest
	// Loose is set where the digest isn't in the entry's class, so that it says
	// nothing of the entry's value.
	Loose bool
	// First is set where it comes before the digest's other postings, so that
	// the digest finds the entry before any other.
	First bool
	// Own is set for the call that made the entry's value, and Current where
	// the entry is the current one of the call.
	Own, Current bool
}

// Postings are the digests an entry is posted under, in no order.
func (g *Graph) Postings(id EntryID) iter.Seq[Posting] {
	return func(yield func(Posting) bool) {
		e := g.entry(id)
		if e == 0 {
			return
		}
		root := uint32(0)
		if name := g.entries.at(e).name; name != 0 {
			root = g.root(name)
		}
		for i := g.entries.at(e).posts; i != 0; i = g.posts.at(i).sibling {
			row := g.posts.at(i)
			if !yield(Posting{
				Digest:  g.digest(row.name),
				Loose:   g.root(row.name) != root,
				First:   g.names.at(row.name).posts == i,
				Own:     row.who&postOwn != 0,
				Current: row.who&postCurrent != 0,
			}) {
				return
			}
		}
	}
}

// Current returns the current entry of the call with the key d, or 0.
func (g *Graph) Current(d digest.Digest) EntryID {
	n := parse(d)
	r := g.lookup(&n, 0)
	if r == 0 {
		return 0
	}
	for i := g.names.at(r).posts; i != 0; i = g.posts.at(i).next {
		if who := g.posts.at(i).who; who&postCurrent != 0 {
			return EntryID(who & postID)
		}
	}
	return 0
}

// TermInfo is a term.
type TermInfo struct {
	Self    digest.Digest
	Inputs  []TermInput
	Output  Class
	Differs bool
}

// TermInput is an input of a term. One that had no digest has the class 0.
type TermInput struct {
	Class  Class
	Result bool
}

// ReadTerm returns the term of a number, or false where it names none.
func (g *Graph) ReadTerm(id TermID) (TermInfo, bool) {
	t := uint32(id)
	if !g.hasTerm(t) {
		return TermInfo{}, false
	}
	row := g.terms.at(t)
	self := g.arena.interned(row.kind(), row.self)
	info := TermInfo{
		Self:    self.digest(),
		Inputs:  make([]TermInput, row.inputs()),
		Output:  g.classOf(row.out),
		Differs: row.meta&termDiffer != 0,
	}
	for i := range info.Inputs {
		slot := g.slots.at(row.slots + uint32(i))
		info.Inputs[i] = TermInput{Class: g.classOf(slot.name), Result: slot.of&slotResult != 0}
	}
	return info, true
}

func (g *Graph) hasTerm(t uint32) bool {
	return g.terms.has(t) && g.terms.at(t).meta&termUsed != 0
}

// AllTerms are the numbers of all terms, in order. The graph can be written to
// between two of them: a term that comes or goes meanwhile is among them or
// isn't.
func (g *Graph) AllTerms() iter.Seq[TermID] {
	return func(yield func(TermID) bool) {
		for t := g.terms.next(0); t != 0; t = g.terms.next(t) {
			if g.terms.at(t).meta&termUsed != 0 && !yield(TermID(t)) {
				return
			}
		}
	}
}

// AllClasses is AllTerms for classes.
func (g *Graph) AllClasses() iter.Seq[Class] {
	return func(yield func(Class) bool) {
		for c := g.classes.next(0); c != 0; c = g.classes.next(c) {
			if *g.classes.at(c) != 0 && !yield(Class(c)) {
				return
			}
		}
	}
}

// Stats is how much the graph has, and the memory each kind of row takes.
type Stats struct {
	Digests, Classes, Terms, Pins, Inputs, Entries, Postings, Labels int

	DigestBytes, TermBytes, EntryBytes, PostingBytes, LabelBytes, ArenaBytes int64
}

// Stats counts what the graph has.
func (g *Graph) Stats() Stats {
	return Stats{
		Digests:  g.names.used(),
		Classes:  g.classes.used(),
		Terms:    g.terms.used(),
		Pins:     g.pins.used(),
		Inputs:   g.slots.used(),
		Entries:  g.entries.used(),
		Postings: g.posts.used(),
		Labels:   g.labels.used(),

		DigestBytes:  g.names.bytes() + g.byName.bytes() + g.classes.bytes(),
		TermBytes:    g.terms.bytes() + g.slots.bytes() + g.pins.bytes() + g.byKey.bytes(),
		EntryBytes:   g.entries.bytes() + g.byID.bytes(),
		PostingBytes: g.posts.bytes(),
		LabelBytes:   g.labels.bytes(),
		ArenaBytes:   g.arena.bytes(),
	}
}
