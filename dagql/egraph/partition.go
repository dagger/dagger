package egraph

import "sync/atomic"

// links are what a row has in a list it is in. A list is known by its first
// row, whose prev is the last one, and ends with a next of 0. So a row is added
// at the end, taken out, or a whole list added to another, without a walk.
type links struct{ next, prev uint32 }

func listAdd(at func(uint32) *links, head *uint32, i uint32) {
	l := at(i)
	if *head == 0 {
		*l = links{prev: i}
		*head = i
		return
	}
	first := at(*head)
	at(first.prev).next = i
	*l = links{prev: first.prev}
	first.prev = i
}

// listAddBefore adds i before j, or at the end when j is 0.
func listAddBefore(at func(uint32) *links, head *uint32, i, j uint32) {
	if j == 0 {
		listAdd(at, head, i)
		return
	}
	l, before := at(i), at(j)
	*l = links{next: j, prev: before.prev}
	if *head == j {
		*head = i
	} else {
		at(before.prev).next = i
	}
	before.prev = i
}

func listRemove(at func(uint32) *links, head *uint32, i uint32) {
	l := at(i)
	switch {
	case *head == i:
		if *head = l.next; l.next != 0 {
			at(l.next).prev = l.prev
		}
	case l.next == 0:
		at(l.prev).next = 0
		at(*head).prev = l.prev
	default:
		at(l.prev).next = l.next
		at(l.next).prev = l.prev
	}
	*l = links{}
}

// listJoin adds the list other at the end of the one head has.
func listJoin(at func(uint32) *links, head *uint32, other uint32) {
	switch {
	case other == 0:
	case *head == 0:
		*head = other
	default:
		first, second := at(*head), at(other)
		last := second.prev
		at(first.prev).next = other
		second.prev = first.prev
		first.prev = last
	}
}

// nameRow is a digest: 48 bytes. The digests of a class lead to one of them,
// the root, which has what the class has as a whole.
type nameRow struct {
	word  uint64 // kindShort: the digest; else where the arena has it
	watch uint64 // a root's: the class's number, or 0 while nothing uses it
	scope uint16
	_     uint8
	flags uint8  // nameUsed and the rest, and the kind
	used  uint32 // when something last named it, in Unix seconds; atomic
	ring  uint32 // the class's next digest, in a circle
	slots uint32 // a root's: the input slots that take the class
	terms uint32 // the terms that gave this digest as their output
	// members are the entries of a root's class. A digest that isn't a root
	// has here the one it leads to.
	members uint32
	labels  uint32 // a root's: the last of its labeled digests, a circle
	posts   uint32 // the postings under this digest, in the order made
}

const (
	nameKind    = 3      // the kind's bits
	nameUsed    = 1 << 2 // the row is a digest's
	nameMoved   = 1 << 3 // it isn't a root
	nameLabeled = 1 << 4 // its class's labels have it
)

func (n *nameRow) kind() kind { return kind(n.flags & nameKind) }

// termRow is a call by its content: a self digest over inputs, which gave an
// output. 32 bytes.
type termRow struct {
	self  uint64 // as nameRow.word
	out   uint32 // the digest it gave
	slots uint32 // the first of its input slots, which are in a row
	links        // the terms of the same output digest
	used  uint32 // when it was last stated, or found a result; atomic
	meta  uint32 // how many inputs it has, under its flags
}

const (
	termInputs = 1<<20 - 1 // meta's count of inputs. A call with more has no term
	termUsed   = 1 << 24   // the row is a term's
	termDiffer = 1 << 25   // another run of the call can give another output
	termMoved  = 1 << 26   // it waits for a key over its inputs' new roots
	termMade   = 1 << 27   // an entry's made names it
	termKind   = 30        // the self digest's kind is above these bits
)

func (t *termRow) inputs() uint32 { return t.meta & termInputs }
func (t *termRow) kind() kind     { return kind(t.meta >> termKind) }

// slotRow is an input of a term, or a class that a pin has: 16 bytes.
type slotRow struct {
	name uint32 // the root of the input's class, or 0 for an input with no digest
	of   uint32 // the term or the pin, under the flags
	links
}

const (
	slotUser   = 1<<30 - 1
	slotPin    = 1 << 30 // it is a pin's
	slotResult = 1 << 31 // the input was a result, rather than a digest alone
)

// pinRow has classes stay that no entry or term may use: 8 bytes.
type pinRow struct {
	slots uint32 // the first of its slots, which are in a row
	meta  uint32 // how many it has, under its flags
}

const (
	pinSlots = 1<<24 - 1
	pinUsed  = 1 << 24
	pinMoved = 1 << 25 // it is among the pins that TakeMovedPins returns next
)

// entryRow is an entry: 40 bytes.
type entryRow struct {
	id    EntryID
	name  uint32 // the digest of its value, or 0 while it has none
	posts uint32 // its postings, by sibling
	links        // the entries of its class
	value uint32 // until when its own value can be used (Till)
	held  uint32 // until when another cache's copy can
	made  uint32 // the term of the call that made its value
	_     uint32
}

// postingRow has a digest find an entry: 24 bytes.
type postingRow struct {
	who     uint64 // the entry's id, under the flags
	links          // the digest's postings
	name    uint32
	sibling uint32 // the entry's next
}

const (
	postID       = 1<<53 - 1 // who's id
	postFirst    = 1 << 59   // it comes from a store, which had it first of its digest's
	postCurrent  = 1 << 61   // the entry is the current one of the digest's call
	postRestored = 1 << 62   // it comes from a store, and goes by the entry's number
	postOwn      = 1 << 63   // the digest is of the call that made the entry
)

// labelRow says that a digest of a class has a label: 16 bytes.
type labelRow struct {
	name  uint64
	next  uint32
	label uint16
}

// partition has the rows. Everything but the rows' own fields is by row
// number, and none of it is kept outside.
type partition struct {
	arena   arena
	names   column[nameRow]
	byName  index
	terms   column[termRow]
	slots   runs[slotRow]
	pins    column[pinRow]
	entries column[entryRow]
	byID    index
	byKey   index // the terms, by key
	posts   column[postingRow]
	labels  column[labelRow]
	// labelNames are the labels in use, and labelIDs their numbers.
	labelNames []string
	labelIDs   map[string]uint16
	// writes counts what changed, but for the times of last use.
	writes uint64
}

func (p *partition) termLinks(i uint32) *links  { return &p.terms.at(i).links }
func (p *partition) slotLinks(i uint32) *links  { return &p.slots.at(i).links }
func (p *partition) entryLinks(i uint32) *links { return &p.entries.at(i).links }
func (p *partition) postLinks(i uint32) *links  { return &p.posts.at(i).links }

// touch raises a time of last use. Readers do it too, so it is atomic.
func touch(used *uint32, now uint32) {
	for {
		had := atomic.LoadUint32(used)
		if had >= now || atomic.CompareAndSwapUint32(used, had, now) {
			return
		}
	}
}

func scoped(h uint64, scope uint16) uint64 { return mix(h + uint64(scope)*0x9e3779b97f4a7c15) }

// lookup returns the row of a digest, or 0.
func (p *partition) lookup(n *name, scope uint16) uint32 {
	it := p.byName.find(scoped(n.hash(), scope))
	for r := it.next(); r != 0; r = it.next() {
		if row := p.names.at(r); row.scope == scope && p.arena.holds(row.kind(), row.word, n) {
			return r
		}
	}
	return 0
}

// newName makes a row for a digest that has none, in no class.
func (p *partition) newName(n *name, scope uint16, now uint32) uint32 {
	r := p.names.add()
	row := p.names.at(r)
	row.word, row.scope, row.flags, row.used, row.ring = p.arena.intern(n), scope, uint8(n.kind)|nameUsed, now, r
	p.byName.add(scoped(n.hash(), scope), r)
	p.writes++
	return r
}

// dropName frees the row of a digest that nothing names.
func (p *partition) dropName(r uint32) {
	row := p.names.at(r)
	n := p.arena.interned(row.kind(), row.word)
	p.byName.remove(scoped(n.hash(), row.scope), r)
	p.arena.forget(row.kind(), row.word)
	p.names.drop(r)
	p.writes++
}

// root is the root of a digest's class. It only reads.
func (p *partition) root(r uint32) uint32 {
	for {
		row := p.names.at(r)
		if row.flags&nameMoved == 0 {
			return r
		}
		r = row.members
	}
}

// find is root, and has the digests on the way lead there at once.
func (p *partition) find(r uint32) uint32 {
	root := p.root(r)
	for r != root {
		row := p.names.at(r)
		r, row.members = row.members, root
	}
	return root
}

func (p *partition) entry(id EntryID) uint32 {
	it := p.byID.find(mix(uint64(id)))
	for e := it.next(); e != 0; e = it.next() {
		if p.entries.at(e).id == id {
			return e
		}
	}
	return 0
}

// post has a digest find an entry, after what it finds already, and returns
// the posting. An entry that is posted there stays where it is.
func (p *partition) post(e, r uint32) uint32 {
	if i := p.posted(e, r); i != 0 {
		return i
	}
	i := p.newPosting(e, r, 0)
	listAdd(p.postLinks, &p.names.at(r).posts, i)
	return i
}

// postRestored is post for a posting that a store gives. A store says which one
// a digest had first, and has no order for the others: they go after it by the
// entries' numbers, before any made since.
func (p *partition) postRestored(e, r uint32, first bool) uint32 {
	if i := p.posted(e, r); i != 0 {
		return i
	}
	i := p.newPosting(e, r, postRestored)
	head := &p.names.at(r).posts
	before := uint32(0)
	if first {
		p.posts.at(i).who |= postFirst
		before = *head
	} else if *head != 0 {
		// A restore goes by number, so the last one is most often lower.
		last := p.posts.at(p.posts.at(*head).prev).who
		if id := uint64(p.entries.at(e).id); last&postRestored == 0 || last&postID > id {
			for before = *head; before != 0; before = p.posts.at(before).next {
				if who := p.posts.at(before).who; who&postRestored == 0 || who&postFirst == 0 && who&postID > id {
					break
				}
			}
		}
	}
	listAddBefore(p.postLinks, head, i, before)
	return i
}

func (p *partition) newPosting(e, r uint32, flags uint64) uint32 {
	i := p.posts.add()
	entry := p.entries.at(e)
	row := p.posts.at(i)
	row.who, row.name, row.sibling = uint64(entry.id)|flags, r, entry.posts
	entry.posts = i
	p.writes++
	return i
}

// posted returns the posting of an entry under a digest, or 0. It walks the
// entry's postings and the digest's side by side, so it costs what the shorter
// of the two has: one result can answer a new call in every session, and one
// digest can be of many results.
func (p *partition) posted(e, r uint32) uint32 {
	id := uint64(p.entries.at(e).id)
	i, j := p.entries.at(e).posts, p.names.at(r).posts
	for i != 0 && j != 0 {
		of, under := p.posts.at(i), p.posts.at(j)
		if of.name == r {
			return i
		}
		if under.who&postID == id {
			return j
		}
		i, j = of.sibling, under.next
	}
	return 0
}

// unpost takes back an entry's posting. The digest's row stays.
func (p *partition) unpost(e, i uint32) {
	row := p.posts.at(i)
	for at := &p.entries.at(e).posts; ; at = &p.posts.at(*at).sibling {
		if *at == i {
			*at = row.sibling
			break
		}
	}
	listRemove(p.postLinks, &p.names.at(row.name).posts, i)
	p.posts.drop(i)
	p.writes++
}

// label gives the digest r, of the class root, a label.
func (p *partition) label(root, r uint32, label string) {
	id, ok := p.labelIDs[label]
	if !ok {
		if len(p.labelNames) > 1<<16-1 {
			return // a class is as well off without a label no one else has
		}
		if p.labelIDs == nil {
			p.labelIDs = make(map[string]uint16)
		}
		id = uint16(len(p.labelNames))
		p.labelNames = append(p.labelNames, label)
		p.labelIDs[label] = id
	}
	if p.labeled(root, r, id) {
		return
	}
	i := p.labels.add()
	row := p.labels.at(i)
	row.name, row.label, row.next = uint64(r), id, i
	class := p.names.at(root)
	if last := class.labels; last != 0 {
		row.next = p.labels.at(last).next
		p.labels.at(last).next = i
	}
	class.labels = i
	p.names.at(r).flags |= nameLabeled
	p.writes++
}

// labeled reports whether a digest of the class root has a label.
func (p *partition) labeled(root, r uint32, label uint16) bool {
	if p.names.at(r).flags&nameLabeled == 0 {
		return false
	}
	last := p.names.at(root).labels
	for i := last; i != 0; {
		row := p.labels.at(i)
		if row.name == uint64(r) && row.label == label {
			return true
		}
		if i = row.next; i == last {
			break
		}
	}
	return false
}

func (p *partition) dropLabels(root uint32) {
	class := p.names.at(root)
	last := class.labels
	class.labels = 0
	for i := last; i != 0; {
		next := p.labels.at(i).next
		p.labels.drop(i)
		if i = next; i == last {
			break
		}
	}
}

// live reports whether an entry of the class root can be used at now: its own
// value, or a copy another cache holds.
func (p *partition) live(root, now uint32) bool {
	for e := p.names.at(root).members; e != 0; e = p.entries.at(e).next {
		if row := p.entries.at(e); now < row.value || now < row.held {
			return true
		}
	}
	return false
}

// selfHash is the hash of a term's self digest.
func (p *partition) selfHash(t *termRow) uint64 {
	if t.kind() == kindShort {
		return mix(t.self)
	}
	n := p.arena.interned(t.kind(), t.self)
	return n.hash()
}

// keyStep hashes one input more.
func keyStep(h uint64, root uint32) uint64 {
	return mix(h ^ uint64(root)*0x9e3779b97f4a7c15 + 0x632be59bd9b4e019)
}

// keyHash is the hash of a term's key: its self digest over its inputs' roots.
func (p *partition) keyHash(t uint32) uint64 {
	row := p.terms.at(t)
	h := p.selfHash(row)
	for i := range row.inputs() {
		h = keyStep(h, p.slots.at(row.slots+i).name)
	}
	return h
}

// sameKey reports whether two terms have one key.
func (p *partition) sameKey(t, u uint32) bool {
	a, b := p.terms.at(t), p.terms.at(u)
	if a.inputs() != b.inputs() || a.kind() != b.kind() {
		return false
	}
	if a.self != b.self {
		if a.kind() == kindShort {
			return false
		}
		n := p.arena.interned(b.kind(), b.self)
		if !p.arena.holds(a.kind(), a.self, &n) {
			return false
		}
	}
	for i := range a.inputs() {
		if p.slots.at(a.slots+i).name != p.slots.at(b.slots+i).name {
			return false
		}
	}
	return true
}

// hasKey reports whether a term's key is self over the roots in.
func (p *partition) hasKey(t uint32, self *name, in []uint32) bool {
	row := p.terms.at(t)
	if row.inputs() != uint32(len(in)) || !p.arena.holds(row.kind(), row.self, self) {
		return false
	}
	for i, root := range in {
		if p.slots.at(row.slots+uint32(i)).name != root {
			return false
		}
	}
	return true
}
