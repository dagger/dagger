package egraph

import (
	"fmt"

	"github.com/opencontainers/go-digest"
)

// A store keeps classes and terms by number. While a save reads them, no number
// that is freed meanwhile is used again, and the graph notes what changes, for the
// save to read again.

type noteKind uint8

const (
	noteEntry noteKind = iota
	noteTerm
	noteClass
)

// Changes are what changed, or came or went, since a save began or last asked.
// Something can be in it more than once.
type Changes struct {
	// Entries are those whose class, postings or Made changed.
	Entries []EntryID
	Terms   []TermID
	Classes []Class
}

func (g *Graph) note(k noteKind, id uint64) {
	if !g.noting {
		return
	}
	switch k {
	case noteEntry:
		g.changes.Entries = append(g.changes.Entries, EntryID(id))
	case noteTerm:
		g.changes.Terms = append(g.changes.Terms, TermID(id))
	case noteClass:
		g.changes.Classes = append(g.changes.Classes, Class(id))
	}
}

// noteJoined notes what names the class of the root r, which is about to be
// joined into that of the root to, and the entries of that one which are posted
// under a digest of r: it says something of their value from then on
// (Posting.Loose). The terms that take the class as an input are noted as they
// get their new keys.
func (g *Graph) noteJoined(to, r uint32) {
	for e := g.names.at(r).members; e != 0; e = g.entries.at(e).next {
		g.note(noteEntry, uint64(g.entries.at(e).id))
	}
	for d := r; ; {
		for t := g.names.at(d).terms; t != 0; t = g.terms.at(t).next {
			g.note(noteTerm, uint64(t))
		}
		for i := g.names.at(d).posts; i != 0; i = g.posts.at(i).next {
			id := EntryID(g.posts.at(i).who & postID)
			if name := g.entries.at(g.entry(id)).name; name != 0 && g.find(name) == to {
				g.note(noteEntry, uint64(id))
			}
		}
		if d = g.names.at(d).ring; d == r {
			return
		}
	}
}

// BeginSave has the numbers that are freed from now on stay free, and changes be
// noted. What only reads the graph can go on beside it, and beside EndSave and
// TakeChanges.
func (g *Graph) BeginSave() {
	g.noting = true
	g.terms.beginHold()
	g.classes.beginHold()
}

// EndSave ends what BeginSave began. With noting set, changes are noted all the
// same, for the next save.
func (g *Graph) EndSave(noting bool) {
	g.noting, g.terms.hold, g.classes.hold = noting, false, false
	g.changes = Changes{}
}

// NoteChanges has changes be noted from now on, before a save.
func (g *Graph) NoteChanges() { g.noting = true }

// TakeChanges returns what changed since the last call.
func (g *Graph) TakeChanges() Changes {
	changes := g.changes
	g.changes = Changes{}
	return changes
}

// A Loader puts what a store holds into an empty graph, under the numbers it has
// there. Nobody reads or writes the graph meanwhile.
//
// That is its classes, then its entries, with Enter and Post, then its terms,
// then Made. What has classes stay is pinned with
// Graph.PinClasses, before End: a class that nothing uses goes then.
type Loader struct{ g *Graph }

// The highest numbers that the graph gives, and so that a store can have.
const (
	maxTerm  = slotUser - 1 // newSlots
	maxClass = 1<<31 - 1    // column.grow
)

// Load begins to load into the graph.
func (g *Graph) Load() *Loader { return &Loader{g: g} }

// place makes row i one of the column's, whatever is free. The free rows are
// found again when the load ends.
func (c *column[T]) place(i uint32) {
	if n := max(c.n, 1); i >= n && i-n < pageSize {
		c.grow(i + 1 - n)
		return
	}
	page, _ := pageOf(i)
	if n := uint32(len(c.pages)); n <= page {
		c.pages = append(c.pages, make([][]T, page+1-n)...)
	}
	for _, page := range []uint32{0, page} { // nothing asks whether row 0 is there
		if c.pages[page] == nil {
			c.pages[page] = newPage[T](page)
		}
	}
	c.n = max(c.n, i+1)
}

// refree finds the free rows again, the lowest to be used first, and the gaps.
func (c *column[T]) refree(used func(*T) bool) {
	c.free, c.held, c.before, c.gaps, c.gap = c.free[:0], nil, 0, 0, 0
	for i := max(c.n, 1) - 1; i > 0; i-- {
		if page, _ := pageOf(i); c.pages[page] == nil {
			first, end := rowsOf(page)
			c.gaps += end - first
			i = first // before which the next one ends
			continue
		}
		if row := c.at(i); !used(row) {
			var zero T
			*row = zero
			c.free = append(c.free, i)
		}
	}
}

// Class puts digests in the class of a number, and makes the class if there is
// none. A digest is listed once for each of its labels.
func (l *Loader) Class(c Class, digests []Labeled, now int64) error {
	g := l.g
	if c == 0 || c > maxClass {
		return fmt.Errorf("a class can't have the number %d", c)
	}
	g.classes.place(uint32(c))
	for _, d := range digests {
		r := g.ensure(d.Digest, clock(now))
		root := g.classRoot(c)
		switch row := g.names.at(r); {
		case root != 0 && g.root(r) == root:
		case !g.loose(r) || row.watch != 0:
			return fmt.Errorf("digest %s of class %d is in class %d", d.Digest, c, g.classOf(r))
		case root == 0:
			root, row.watch = r, uint64(c)
			*g.classes.at(uint32(c)) = r
		default:
			class := g.names.at(root)
			row.ring, class.ring = class.ring, r
			row.flags |= nameMoved
			row.members = root
		}
		if d.Label != "" {
			g.label(root, r, d.Label)
		}
	}
	root := g.classRoot(c)
	if root == 0 {
		return fmt.Errorf("class %d has no digest", c)
	}
	g.unused = append(g.unused, root)
	g.note(noteClass, uint64(c))
	return nil
}

// inClass returns a digest of the class of a root: d if it is one.
func (l *Loader) inClass(root uint32, d digest.Digest) uint32 {
	n := parse(d)
	if r := l.g.lookup(&n, 0); r != 0 && l.g.root(r) == root {
		return r
	}
	return root
}

// Enter puts an entry, which is in no class, in one. value is what Graph.Value
// had for it.
func (l *Loader) Enter(id EntryID, c Class, value digest.Digest) error {
	g := l.g
	e, root := g.entry(id), g.classRoot(c)
	switch {
	case e == 0:
		return fmt.Errorf("entry %d isn't there", id)
	case root == 0:
		return fmt.Errorf("entry %d is in class %d, which isn't there", id, c)
	case g.entries.at(e).name != 0:
		return fmt.Errorf("entry %d is in class %d, and in class %d too", id, c, g.ClassOf(id))
	}
	g.enter(e, l.inClass(root, value))
	return nil
}

// Post has a digest find an entry, as a posting that a store has says. The first
// of a digest's stays the first. A store has no order for the others, so they go
// by number, before any that is posted later.
func (l *Loader) Post(id EntryID, p Posting, now int64) error {
	g := l.g
	e := g.entry(id)
	if e == 0 || p.Digest == "" {
		return fmt.Errorf("entry %d, posted under %q, isn't there", id, p.Digest)
	}
	row := g.posts.at(g.postRestored(e, g.ensure(p.Digest, clock(now)), p.First))
	if p.Own {
		row.who |= postOwn
	}
	if p.Current {
		row.who |= postCurrent
	}
	return nil
}

// Term puts a term under a number.
func (l *Loader) Term(id TermID, info *TermInfo, now int64) error {
	g, t := l.g, uint32(id)
	out := g.classRoot(info.Output)
	if t == 0 || t > maxTerm {
		return fmt.Errorf("a term can't have the number %d", id)
	}
	if out == 0 {
		return fmt.Errorf("term %d gave class %d, which isn't there", id, info.Output)
	}
	in := g.inputs[:0]
	for _, input := range info.Inputs {
		root := g.classRoot(input.Class)
		if input.Class != 0 && root == 0 {
			return fmt.Errorf("term %d takes class %d, which isn't there", id, input.Class)
		}
		in = append(in, root)
	}
	g.inputs = in
	if len(in) > termInputs {
		return fmt.Errorf("term %d has %d inputs", id, len(in))
	}
	g.terms.place(t)
	row, self := g.terms.at(t), parse(info.Self)
	if row.meta&termUsed != 0 {
		return fmt.Errorf("term %d is there already", id)
	}
	row.self, row.out = g.arena.intern(&self), out
	row.meta = uint32(len(in)) | termUsed | uint32(self.kind)<<termKind
	if info.Differs {
		row.meta |= termDiffer
	}
	touch(&row.used, clock(now))
	row.slots = g.newSlots(t, in)
	for i, input := range info.Inputs {
		if input.Result {
			g.slots.at(row.slots + uint32(i)).of |= slotResult
		}
	}
	listAdd(g.termLinks, &g.names.at(out).terms, t)
	g.byKey.add(g.keyHash(t), t)
	g.writes++
	g.note(noteTerm, uint64(t))
	return nil
}

// Made says which term is of the call that made an entry's value.
func (l *Loader) Made(id EntryID, t TermID) error {
	g := l.g
	e := g.entry(id)
	if e == 0 || !g.hasTerm(uint32(t)) {
		return fmt.Errorf("entry %d, made by term %d, isn't there, or the term isn't", id, t)
	}
	g.entries.at(e).made = uint32(t)
	g.terms.at(uint32(t)).meta |= termMade
	return nil
}

// Unpin takes a pin away. Its classes stay until End.
func (l *Loader) Unpin(id PinID) { l.g.unpin(id) }

// End ends the load: what it left with no use goes, and the numbers that no
// class or term has are free.
func (l *Loader) End() error {
	g := l.g
	g.forgetUnused()
	g.terms.refree(func(row *termRow) bool { return row.meta&termUsed != 0 })
	g.classes.refree(func(root *uint32) bool { return *root != 0 })
	return nil
}
