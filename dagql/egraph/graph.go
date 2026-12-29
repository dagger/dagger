package egraph

import (
	"iter"
	"math"

	"github.com/opencontainers/go-digest"
)

// Graph is the e-graph of one cache, in one piece. Whoever has it guards it:
// one writer alone, or any number of readers. The methods that only read say
// so; they set times of last use, atomically.
type Graph struct {
	partition
	// classes has the root of the class of each number. A class has a number
	// of its own, since the digest that is its root changes with a join.
	classes column[uint32]
	// joins are pairs of digests to join, and moved the terms whose key names
	// a class that isn't a root any more.
	joins [][2]uint32
	moved []uint32
	// unused are digests whose class may have lost its last use.
	unused   []uint32
	inputs   []uint32 // for the term being taught
	collided []TermID
	movePins []PinID
	noting   bool
	changes  Changes
}

// New returns an empty graph, as the zero Graph is. It holds nothing until the
// first write.
func New() *Graph { return new(Graph) }

// EntryID is an entry's number. It is never used for another entry, and is
// below 2^53.
type EntryID uint64

// Class is a class's number. It names the class until the class is joined into
// another or nothing uses it. 0 is none.
type Class uint32

// TermID is a term's number. It names the term until the term goes. 0 is none.
type TermID uint32

// PinID is a pin's number.
type PinID uint32

// Till is a time until which something can be used, in Unix seconds.
type Till uint32

const (
	// None is for what an entry doesn't have.
	None Till = 0
	// Past is for what is held but has expired.
	Past Till = 1
	// Never is for what doesn't expire.
	Never Till = math.MaxUint32
)

// TillUnix is the Till of a time as the cache has it, in which 0 never expires.
// What expires after 2106 does so then.
func TillUnix(unix int64) Till {
	switch {
	case unix == 0:
		return Never
	case unix < int64(Past):
		return Past
	case unix >= int64(Never):
		return Never - 1
	}
	return Till(unix)
}

// Unix is the time that TillUnix has t for: 0 for what never expires. What an
// entry doesn't have has no time.
func (t Till) Unix() int64 {
	if t == Never {
		return 0
	}
	return int64(t)
}

// Entry is what the graph is told of an entry.
type Entry struct {
	ID EntryID
	// Value is until when the entry's own value can be used, and Held until
	// when a copy that another cache holds can.
	Value, Held Till
}

// LiveAt reports whether the entry can be used at now.
func (e Entry) LiveAt(now int64) bool {
	return clock(now) < uint32(e.Value) || clock(now) < uint32(e.Held)
}

// Labeled is a digest with a label, or with none.
type Labeled struct {
	Digest digest.Digest
	Label  string
}

// Input is an input of a term. One with no digest names no class.
type Input struct {
	Digest digest.Digest
	// Result is set for an input that was a result, rather than a digest alone.
	// A term's input is one once any call with the term says so.
	Result bool
}

// Call is what a call says of the entry that answered it.
type Call struct {
	// Key is the digest calls like it are looked up by. The entry is posted
	// there, after the entries that are. If the call follows from its inputs,
	// Key is a name of the entry's value too, and joins its class.
	Key digest.Digest
	// Own says that this is the call that made the entry's value.
	Own bool
	// Value is a digest of the entry's value. With Own it is the one that
	// Graph.Value returns.
	Value digest.Digest
	// Equal are other digests of the same value.
	Equal []Labeled
	// Finds are digests that find the entry and say nothing of its value.
	Finds []digest.Digest
	// Self and Inputs are the call's term. With no Self it has none.
	Self   digest.Digest
	Inputs []Input
	// Differs says that the call, or the step that made the entry, can give
	// another value each time it runs.
	Differs bool
}

// PutEntry adds an entry, in no class, or sets until when it can be used. The
// latter can be done while the entries of a class are read.
func (g *Graph) PutEntry(e Entry) {
	if e.ID == 0 || e.ID > postID {
		panic("egraph: an entry's number is between 1 and 2^53-1")
	}
	i := g.entry(e.ID)
	if i == 0 {
		i = g.entries.add()
		g.entries.at(i).id = e.ID
		g.byID.add(mix(uint64(e.ID)), i)
		g.writes++
	}
	row := g.entries.at(i)
	if row.value != uint32(e.Value) || row.held != uint32(e.Held) {
		row.value, row.held = uint32(e.Value), uint32(e.Held)
		g.writes++
	}
}

// Teach adds what a call says of an entry, and reports whether that changed
// anything. An entry that is in no class goes into the one of the first digest
// that names its value; with none it stays in no class, and the call's term
// isn't kept.
func (g *Graph) Teach(id EntryID, c *Call, now int64) bool {
	e := g.entry(id)
	if e == 0 {
		return false
	}
	before, at := g.writes, clock(now)
	entry := g.entries.at(e)
	first := entry.name
	name := func(d digest.Digest) {
		if d == "" {
			return
		}
		r := g.ensure(d, at)
		if first == 0 {
			first = r
			return
		}
		g.joins = append(g.joins, [2]uint32{first, r})
	}
	name(c.Value)
	if !c.Differs {
		name(c.Key)
	}
	for _, equal := range c.Equal {
		name(equal.Digest)
	}
	g.settle()
	if entry.name == 0 && first != 0 {
		// It enters one class, whatever classes the digests had.
		g.enter(e, first)
	}
	if c.Own && c.Value != "" {
		if r := g.ensure(c.Value, at); entry.name != r {
			entry.name = r
			g.writes++
		}
	}
	for _, equal := range c.Equal {
		if equal.Digest != "" && equal.Label != "" {
			root, had := g.find(entry.name), g.writes
			g.label(root, g.ensure(equal.Digest, at), equal.Label)
			if g.writes != had {
				g.note(noteClass, g.names.at(root).watch)
			}
		}
	}
	if c.Key != "" {
		i := g.post(e, g.ensure(c.Key, at))
		if row := g.posts.at(i); c.Own && row.who&postOwn == 0 {
			row.who |= postOwn
			g.writes++
		}
	}
	for _, d := range c.Finds {
		if d != "" {
			g.post(e, g.ensure(d, at))
		}
	}
	if c.Self != "" && entry.name != 0 {
		g.teachTerm(e, c, at)
	}
	g.settle()
	g.forgetUnused()
	if g.writes != before {
		g.note(noteEntry, uint64(id))
	}
	return g.writes != before
}

// ensure returns a digest's row, and makes one, in a class of its own, for a
// digest that has none. The class has no number until something uses it.
func (g *Graph) ensure(d digest.Digest, now uint32) uint32 {
	n := parse(d)
	if r := g.lookup(&n, 0); r != 0 {
		touch(&g.names.at(r).used, now)
		return r
	}
	return g.newName(&n, 0, now)
}

// number gives the class of the root r a number, if it has none.
func (g *Graph) number(r uint32) {
	if g.names.at(r).watch != 0 {
		return
	}
	number := g.classes.add()
	*g.classes.at(number) = r
	g.names.at(r).watch = uint64(number)
	g.note(noteClass, uint64(number))
}

// unnumber takes the number of the class of the root r away.
func (g *Graph) unnumber(r uint32) {
	number := uint32(g.names.at(r).watch)
	if number == 0 {
		return
	}
	g.names.at(r).watch = 0
	g.classes.drop(number)
	g.note(noteClass, uint64(number))
}

// enter puts an entry that is in no class in the class of a digest.
func (g *Graph) enter(e, r uint32) {
	root := g.find(r)
	g.number(root)
	g.entries.at(e).name = r
	listAdd(g.entryLinks, &g.names.at(root).members, e)
	g.writes++
}

// teachTerm keeps a call's term, for an entry that has a class.
func (g *Graph) teachTerm(e uint32, c *Call, now uint32) {
	if len(c.Inputs) > termInputs {
		return
	}
	in := g.inputs[:0]
	for _, input := range c.Inputs {
		if input.Digest == "" {
			in = append(in, 0)
			continue
		}
		in = append(in, g.find(g.ensure(input.Digest, now)))
	}
	g.inputs = in
	self := parse(c.Self)
	out := g.entries.at(e).name
	h := keyHashOf(&self, in)
	t := uint32(0)
	it := g.byKey.find(h)
	for u := it.next(); u != 0; u = it.next() {
		row := g.terms.at(u)
		if (row.meta&termDiffer != 0) != c.Differs || !g.hasKey(u, &self, in) {
			continue
		}
		// A term that can differ is one run's, shared only within the class
		// of what that run gave.
		if !c.Differs || g.find(row.out) == g.find(out) {
			t = u
			break
		}
	}
	if t != 0 {
		touch(&g.terms.at(t).used, now)
		if !c.Differs {
			g.joins = append(g.joins, [2]uint32{out, g.terms.at(t).out})
		}
	} else {
		t = g.newTerm(&self, in, now)
		row := g.terms.at(t)
		row.out = out
		if c.Differs {
			row.meta |= termDiffer
		}
		listAdd(g.termLinks, &g.names.at(out).terms, t)
		g.byKey.add(h, t)
	}
	first := g.terms.at(t).slots
	for i, input := range c.Inputs {
		if input.Result {
			g.wasResult(t, first+uint32(i))
		}
	}
	if c.Own && c.Differs && g.entries.at(e).made != t {
		g.entries.at(e).made = t
		g.terms.at(t).meta |= termMade
		g.writes++
	}
}

// wasResult says that the input in slot s of the term t was a result.
func (g *Graph) wasResult(t, s uint32) {
	if slot := g.slots.at(s); slot.of&slotResult == 0 {
		slot.of |= slotResult
		g.writes++
		g.note(noteTerm, uint64(t))
	}
}

// keyHashOf is keyHash of a term with a self digest over the roots in.
func keyHashOf(self *name, in []uint32) uint64 {
	h := self.hash()
	for _, root := range in {
		h = keyStep(h, root)
	}
	return h
}

// newTerm makes a term of a self digest over the roots in, with no output and
// under no key.
func (g *Graph) newTerm(self *name, in []uint32, now uint32) uint32 {
	t := g.terms.add()
	row := g.terms.at(t)
	row.self, row.used = g.arena.intern(self), now
	row.meta = uint32(len(in)) | termUsed | uint32(self.kind)<<termKind
	row.slots = g.newSlots(t, in)
	g.writes++
	g.note(noteTerm, uint64(t))
	return t
}

// newSlots has of, a term or a pin, take the classes of the roots in, and
// returns the first of its slots.
func (g *Graph) newSlots(of uint32, in []uint32) uint32 {
	if of&slotUser == slotUser {
		panic("egraph: there are fewer than 2^30 terms")
	}
	first := g.slots.add(uint32(len(in)))
	for i, root := range in {
		s := first + uint32(i)
		slot := g.slots.at(s)
		slot.name, slot.of = root, of
		if root != 0 {
			g.number(root)
			listAdd(g.slotLinks, &g.names.at(root).slots, s)
		}
	}
	return first
}

// dropSlots frees the slots of a term or a pin.
func (g *Graph) dropSlots(first, n uint32) {
	for s := first; s < first+n; s++ {
		if r := g.slots.at(s).name; r != 0 {
			listRemove(g.slotLinks, &g.names.at(r).slots, s)
			g.unused = append(g.unused, r)
		}
	}
	g.slots.drop(first, n)
}

// Join says that two digests are equal.
func (g *Graph) Join(a, b digest.Digest, now int64) bool {
	if a == "" || b == "" {
		return false
	}
	before, at := g.writes, clock(now)
	ra, rb := g.ensure(a, at), g.ensure(b, at)
	g.joins = append(g.joins, [2]uint32{ra, rb})
	g.settle()
	// Two digests that nothing uses are forgotten, and their equality too.
	g.unused = append(g.unused, ra, rb)
	g.forgetUnused()
	return g.writes != before
}

// settle joins what waits to be joined, and gives the terms that takes along
// their new keys, until nothing waits. Two terms that come to have one key have
// one output, unless one of them can differ. Each join takes a root away for
// good, so it ends.
func (g *Graph) settle() {
	for {
		if n := len(g.joins); n > 0 {
			pair := g.joins[n-1]
			g.joins = g.joins[:n-1]
			g.join(pair[0], pair[1])
			continue
		}
		n := len(g.moved)
		if n == 0 {
			return
		}
		t := g.moved[n-1]
		g.moved = g.moved[:n-1]
		g.rekey(t)
	}
}

// join makes one class of the classes of two digests. The one that fewer terms
// take as an input moves, for each of those needs a new key.
func (g *Graph) join(a, b uint32) {
	a, b = g.find(a), g.find(b)
	if a == b {
		return
	}
	if g.smaller(a, b) {
		a, b = b, a
	}
	to, from := g.names.at(a), g.names.at(b)
	if g.noting {
		g.noteJoined(a, b)
	}
	for s := from.slots; s != 0; s = g.slots.at(s).next {
		slot := g.slots.at(s)
		of := slot.of & slotUser
		if slot.of&slotPin != 0 {
			if pin := g.pins.at(of); pin.meta&pinMoved == 0 {
				pin.meta |= pinMoved
				g.movePins = append(g.movePins, PinID(of))
			}
		} else if term := g.terms.at(of); term.meta&termMoved == 0 {
			// The key is taken back while the slots still say where it is.
			g.byKey.remove(g.keyHash(of), of)
			term.meta |= termMoved
			g.moved = append(g.moved, of)
		}
		slot.name = a
	}
	listJoin(g.slotLinks, &to.slots, from.slots)
	listJoin(g.entryLinks, &to.members, from.members)
	switch {
	case from.labels == 0:
	case to.labels == 0:
		to.labels = from.labels
	default:
		// Two circles are one once their last rows swap what follows them.
		x, y := g.labels.at(to.labels), g.labels.at(from.labels)
		x.next, y.next = y.next, x.next
		to.labels = from.labels
	}
	to.ring, from.ring = from.ring, to.ring
	if to.watch != 0 {
		g.unnumber(b)
	} else if from.watch != 0 {
		*g.classes.at(uint32(from.watch)) = a
		to.watch, from.watch = from.watch, 0
	}
	if to.watch != 0 {
		g.note(noteClass, to.watch)
	}
	from.slots, from.labels, from.members = 0, 0, a
	from.flags |= nameMoved
	g.writes++
}

// smaller reports whether fewer terms take the class of the root a as an input
// than that of b. It walks both side by side, so it costs what the smaller one
// has. Of two alike, the one with fewer digests is the smaller, which keeps the
// way from a digest to its root short.
func (g *Graph) smaller(a, b uint32) bool {
	s, t := g.names.at(a).slots, g.names.at(b).slots
	for s != 0 && t != 0 {
		s, t = g.slots.at(s).next, g.slots.at(t).next
	}
	if s != 0 || t != 0 {
		return s == 0
	}
	x, y := g.names.at(a).ring, g.names.at(b).ring
	for x != a && y != b {
		x, y = g.names.at(x).ring, g.names.at(y).ring
	}
	return x == a && y != b
}

// rekey gives a term the key of its inputs' new roots. If it follows from its
// inputs and another such term has the key, one of the two goes, and their
// outputs are equal.
func (g *Graph) rekey(t uint32) {
	row := g.terms.at(t)
	row.meta &^= termMoved
	g.note(noteTerm, uint64(t))
	h := g.keyHash(t)
	same, other, differ := uint32(0), uint32(0), row.meta&termDiffer != 0
	it := g.byKey.find(h)
	for u := it.next(); u != 0; u = it.next() {
		if !g.sameKey(t, u) {
			continue
		}
		other = u
		if g.terms.at(u).meta&termDiffer != 0 {
			differ = true
		} else if row.meta&termDiffer == 0 {
			same = u
		}
	}
	if other != 0 && differ {
		g.collided = append(g.collided, TermID(other))
	}
	if same == 0 {
		g.byKey.add(h, t)
		return
	}
	kept := g.terms.at(same)
	touch(&kept.used, row.used)
	for i := range row.inputs() {
		if g.slots.at(row.slots+i).of&slotResult != 0 {
			g.wasResult(same, kept.slots+i)
		}
	}
	g.joins = append(g.joins, [2]uint32{row.out, kept.out})
	g.dropTerm(t)
}

// dropTerm frees a term that is under no key. The classes of its inputs may be
// unused then.
func (g *Graph) dropTerm(t uint32) {
	row := g.terms.at(t)
	if row.meta&termMade != 0 {
		for e := g.names.at(g.find(row.out)).members; e != 0; e = g.entries.at(e).next {
			if entry := g.entries.at(e); entry.made == t {
				entry.made = 0
				g.note(noteEntry, uint64(entry.id))
			}
		}
	}
	listRemove(g.termLinks, &g.names.at(row.out).terms, t)
	g.dropSlots(row.slots, row.inputs())
	g.arena.forget(row.kind(), row.self)
	g.terms.drop(t)
	g.writes++
	g.note(noteTerm, uint64(t))
}

// RemoveEntry takes an entry away. If that leaves its class with no entry that
// can be used at now, the terms with the class as their output go, and the
// classes that nothing uses then.
func (g *Graph) RemoveEntry(id EntryID, now int64) bool {
	e := g.entry(id)
	if e == 0 {
		return false
	}
	for i := g.entries.at(e).posts; i != 0; i = g.entries.at(e).posts {
		g.takeBack(e, i)
	}
	g.leave(e, clock(now))
	g.byID.remove(mix(uint64(id)), e)
	g.entries.drop(e)
	g.writes++
	g.forgetUnused()
	g.note(noteEntry, uint64(id))
	return true
}

// LeaveClass takes an entry out of its class, as RemoveEntry does, for an entry
// that is to have another value. It has no value and no postings then, but for
// one that says it is the current entry of a call: that goes last.
func (g *Graph) LeaveClass(id EntryID, now int64) {
	e := g.entry(id)
	if e == 0 {
		return
	}
	for i := g.entries.at(e).posts; i != 0; {
		next := g.posts.at(i).sibling
		if g.posts.at(i).who&postCurrent == 0 {
			g.takeBack(e, i)
		}
		i = next
	}
	g.leave(e, clock(now))
	g.moveLast(e)
	g.forgetUnused()
	g.note(noteEntry, uint64(id))
}

// takeBack takes an entry's posting away. Its digest can have no other use.
func (g *Graph) takeBack(e, i uint32) {
	g.notFirst(i)
	g.unused = append(g.unused, g.posts.at(i).name)
	g.unpost(e, i)
}

// notFirst notes the entry that a digest finds first from now on, where the
// posting i, which is about to go or to come last, is the digest's first.
func (g *Graph) notFirst(i uint32) {
	if row := g.posts.at(i); row.next != 0 && g.names.at(row.name).posts == i {
		g.note(noteEntry, g.posts.at(row.next).who&postID)
	}
}

func (g *Graph) leave(e, now uint32) {
	entry := g.entries.at(e)
	if entry.name == 0 {
		return
	}
	root := g.find(entry.name)
	listRemove(g.entryLinks, &g.names.at(root).members, e)
	entry.name, entry.made = 0, 0
	g.writes++
	g.unused = append(g.unused, root)
	if g.live(root, now) {
		return
	}
	for r := root; ; {
		for t := g.names.at(r).terms; t != 0; t = g.names.at(r).terms {
			g.byKey.remove(g.keyHash(t), t)
			g.dropTerm(t)
		}
		if r = g.names.at(r).ring; r == root {
			break
		}
	}
}

// forgetUnused frees the classes that have lost their last use. A digest that
// still finds an entry is in a class of its own then.
func (g *Graph) forgetUnused() {
	for n := len(g.unused); n > 0; n = len(g.unused) {
		r := g.unused[n-1]
		g.unused = g.unused[:n-1]
		if g.names.at(r).flags&nameUsed == 0 {
			continue // it went with its class
		}
		if root := g.find(r); !g.inUse(root) {
			g.forgetClass(root)
		}
	}
}

// inUse reports whether an entry, a term or a pin uses the class of a root.
func (g *Graph) inUse(root uint32) bool {
	if row := g.names.at(root); row.members != 0 || row.slots != 0 {
		return true
	}
	for r := root; ; {
		if g.names.at(r).terms != 0 {
			return true
		}
		if r = g.names.at(r).ring; r == root {
			return false
		}
	}
}

func (g *Graph) forgetClass(root uint32) {
	g.dropLabels(root)
	g.unnumber(root)
	for r, next := root, uint32(0); ; r = next {
		row := g.names.at(r)
		next = row.ring
		if row.posts == 0 {
			g.dropName(r)
		} else {
			row.flags &^= nameMoved | nameLabeled
			row.members, row.ring = 0, r
		}
		if next == root {
			return
		}
	}
}

// MoveLast has an entry whose value was replaced come after the others under
// each digest that finds it.
func (g *Graph) MoveLast(id EntryID) {
	if e := g.entry(id); e != 0 {
		g.moveLast(e)
		g.note(noteEntry, uint64(id))
	}
}

func (g *Graph) moveLast(e uint32) {
	for i := g.entries.at(e).posts; i != 0; i = g.posts.at(i).sibling {
		row := g.posts.at(i)
		head := &g.names.at(row.name).posts
		if g.posts.at(*head).prev == i && row.who&postRestored == 0 {
			continue
		}
		g.notFirst(i)
		listRemove(g.postLinks, head, i)
		row.who &^= postRestored | postFirst
		listAdd(g.postLinks, head, i)
		g.writes++
	}
}

// SetCurrent has an entry be the current one of the call with the key d. The
// one that was isn't any more. It is posted there if it isn't yet.
func (g *Graph) SetCurrent(d digest.Digest, id EntryID, now int64) {
	e := g.entry(id)
	if e == 0 || d == "" {
		return
	}
	r := g.ensure(d, clock(now))
	i := g.post(e, r)
	for j := g.names.at(r).posts; j != 0; j = g.posts.at(j).next {
		if row := g.posts.at(j); j != i && row.who&postCurrent != 0 {
			row.who &^= postCurrent
			g.writes++
			g.note(noteEntry, row.who&postID)
		}
	}
	if row := g.posts.at(i); row.who&postCurrent == 0 {
		row.who |= postCurrent
		g.writes++
	}
	g.note(noteEntry, uint64(id))
}

// ClearCurrent has an entry be the current one of no call.
func (g *Graph) ClearCurrent(id EntryID) {
	e := g.entry(id)
	if e == 0 {
		return
	}
	for i := g.entries.at(e).posts; i != 0; i = g.posts.at(i).sibling {
		if row := g.posts.at(i); row.who&postCurrent != 0 {
			row.who &^= postCurrent
			g.writes++
		}
	}
	g.note(noteEntry, uint64(id))
}

// Pin has the classes of digests stay, and returns what tells which they are
// (Pinned) as they are joined into others.
func (g *Graph) Pin(digests []digest.Digest, now int64) PinID {
	in := g.inputs[:0]
	for _, d := range digests {
		if d == "" {
			in = append(in, 0)
			continue
		}
		in = append(in, g.find(g.ensure(d, clock(now))))
	}
	g.inputs = in
	return g.pin(in)
}

// PinClasses is Pin for classes.
func (g *Graph) PinClasses(classes []Class) PinID {
	in := g.inputs[:0]
	for _, c := range classes {
		in = append(in, g.classRoot(c))
	}
	g.inputs = in
	return g.pin(in)
}

func (g *Graph) pin(in []uint32) PinID {
	if len(in) > pinSlots {
		panic("egraph: a pin has fewer than 2^24 classes")
	}
	i := g.pins.add()
	row := g.pins.at(i)
	row.slots, row.meta = g.newSlots(i|slotPin, in), uint32(len(in))|pinUsed
	g.writes++
	return PinID(i)
}

// Unpin takes a pin away.
func (g *Graph) Unpin(id PinID) {
	g.unpin(id)
	g.forgetUnused()
}

func (g *Graph) unpin(id PinID) {
	row := g.pins.at(uint32(id))
	if row.meta&pinUsed == 0 {
		panic("egraph: no such pin")
	}
	g.dropSlots(row.slots, row.meta&pinSlots)
	g.pins.drop(uint32(id))
	g.writes++
}

// Pinned adds the classes of a pin to into, in the order they were given. It
// only reads.
func (g *Graph) Pinned(id PinID, into []Class) []Class {
	row := g.pins.at(uint32(id))
	for i := range row.meta & pinSlots {
		into = append(into, g.classOf(g.slots.at(row.slots+i).name))
	}
	return into
}

// TakeMovedPins returns the pins one of whose classes was joined into another
// since the last call. One that is gone since can be among them.
func (g *Graph) TakeMovedPins() []PinID {
	pins := g.movePins
	g.movePins = nil
	for _, id := range pins {
		g.pins.at(uint32(id)).meta &^= pinMoved
	}
	return pins
}

// TakeCollided returns a term of each key that came to have several since the
// last call because classes were joined, where one of them can differ. The host
// may have an entry of such a call take the value of another (CallEntries, Join),
// and then asks again. A term is a term of its key until the next write but Join.
//
// A run that is taught under a key that has others already isn't among them: who
// teaches it knows the entry, and finds the others with CallEntries(Made(id)).
func (g *Graph) TakeCollided() []TermID {
	terms := g.collided
	g.collided = nil
	return terms
}

// CallEntries are the entries whose value a call with the key of the term t
// made, where the call can differ. It only reads.
func (g *Graph) CallEntries(t TermID) iter.Seq[EntryID] {
	return func(yield func(EntryID) bool) {
		if !g.hasTerm(uint32(t)) {
			return
		}
		it := g.byKey.find(g.keyHash(uint32(t)))
		for u := it.next(); u != 0; u = it.next() {
			row := g.terms.at(u)
			if row.meta&termMade == 0 || !g.sameKey(uint32(t), u) {
				continue
			}
			for e := g.names.at(g.root(row.out)).members; e != 0; e = g.entries.at(e).next {
				if entry := g.entries.at(e); entry.made == u && !yield(entry.id) {
					return
				}
			}
		}
	}
}

// Value is the digest of an entry's value: the one its own call gave, or else
// the first that named it. An entry that is only equal to another has a value
// of its own. It only reads.
func (g *Graph) Value(id EntryID) digest.Digest {
	if e := g.entry(id); e != 0 && g.entries.at(e).name != 0 {
		return g.digest(g.entries.at(e).name)
	}
	return ""
}

// Made is the term of the call that made an entry's value, or 0. It only reads.
func (g *Graph) Made(id EntryID) TermID {
	if e := g.entry(id); e != 0 {
		return TermID(g.entries.at(e).made)
	}
	return 0
}

// Empty reports whether nothing is in the graph, so that a new one is as good.
func (g *Graph) Empty() bool {
	return g.entries.used() == 0 && g.terms.used() == 0 && g.pins.used() == 0
}

// clock is a time as the rows have it.
func clock(unix int64) uint32 { return uint32(min(max(unix, int64(Past)), int64(Never)-1)) }
