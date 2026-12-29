package egraph

import (
	"flag"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// verify checks that the rows agree with each other, however they came to be.
//
//nolint:gocyclo // one check after the other
func (g *Graph) verify() error {
	var words, inputs, posts, labels int
	size := func(k kind, word uint64) {
		switch k {
		case kindSHA:
			words += 4
		case kindText:
			words += 1 + int(textWords(*g.arena.at(uint32(word))))
		}
	}
	list := func(what string, at func(uint32) *links, head uint32, each func(uint32) error) error {
		last := uint32(0)
		for i := head; i != 0; i = at(i).next {
			if last != 0 && at(i).prev != last {
				return fmt.Errorf("%s: row %d follows %d, and says %d", what, i, last, at(i).prev)
			}
			if err := each(i); err != nil {
				return fmt.Errorf("%s: row %d: %w", what, i, err)
			}
			last = i
		}
		if head != 0 && at(head).prev != last {
			return fmt.Errorf("%s: the last row is %d, and the first says %d", what, last, at(head).prev)
		}
		return nil
	}

	names, classes, termsListed, entriesListed, slotsListed := 0, 0, 0, 0, 0
	for r := uint32(1); r < g.names.n; r++ {
		row := g.names.at(r)
		if row.flags&nameUsed == 0 {
			continue
		}
		names++
		size(row.kind(), row.word)
		n := g.arena.interned(row.kind(), row.word)
		if got := g.lookup(&n, row.scope); got != r {
			return fmt.Errorf("digest %s is row %d, and is found as %d", n.digest(), r, got)
		}
		root := g.root(r)
		onRing := false
		for d := g.names.at(root).ring; ; d = g.names.at(d).ring {
			if g.root(d) != root {
				return fmt.Errorf("digest %d is in the circle of class %d, and in class %d", d, root, g.root(d))
			}
			onRing = onRing || d == r
			if d == root {
				break
			}
		}
		if !onRing {
			return fmt.Errorf("digest %d is in class %d, and not in its circle", r, root)
		}
		if err := list("postings", g.postLinks, row.posts, func(i uint32) error {
			posts++
			e := g.entry(EntryID(g.posts.at(i).who & postID))
			if g.posts.at(i).name != r || e == 0 || g.posted(e, r) != i {
				return fmt.Errorf("it isn't of digest %d", r)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := list("output terms", g.termLinks, row.terms, func(t uint32) error {
			termsListed++
			if g.terms.at(t).out != r || g.terms.at(t).meta&termUsed == 0 {
				return fmt.Errorf("it isn't of digest %d", r)
			}
			return nil
		}); err != nil {
			return err
		}
		if root != r {
			if row.slots != 0 || row.labels != 0 || row.watch != 0 {
				return fmt.Errorf("digest %d isn't a root, and has what a class has", r)
			}
			continue
		}
		used := g.inUse(r)
		if used {
			classes++
		}
		switch {
		case used && (row.watch == 0 || *g.classes.at(uint32(row.watch)) != r):
			return fmt.Errorf("class %d has the wrong number %d", r, row.watch)
		case !used && (row.watch != 0 || row.ring != r || row.posts == 0 || row.labels != 0):
			return fmt.Errorf("nothing uses class %d, and it is there", r)
		}
		if err := list("entries", g.entryLinks, row.members, func(e uint32) error {
			entriesListed++
			if g.root(g.entries.at(e).name) != r {
				return fmt.Errorf("it isn't in class %d", r)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := list("inputs", g.slotLinks, row.slots, func(s uint32) error {
			slotsListed++
			if g.slots.at(s).name != r {
				return fmt.Errorf("it doesn't take class %d", r)
			}
			return nil
		}); err != nil {
			return err
		}
		for i := row.labels; i != 0; {
			labels++
			of := uint32(g.labels.at(i).name)
			if g.root(of) != r || g.names.at(of).flags&nameLabeled == 0 {
				return fmt.Errorf("label %d of class %d is of digest %d, which isn't in it or doesn't say so", i, r, of)
			}
			if i = g.labels.at(i).next; i == row.labels {
				break
			}
		}
	}

	terms, taken := 0, 0
	slots := func(first, n, of uint32) error {
		inputs += int(n)
		for s := first; s < first+n; s++ {
			if g.slots.at(s).of&^slotResult != of {
				return fmt.Errorf("input %d of %d says it is of %d", s, of, g.slots.at(s).of)
			}
			if g.slots.at(s).name != 0 {
				taken++
			}
		}
		return nil
	}
	for t := g.terms.next(0); t != 0; t = g.terms.next(t) {
		row := g.terms.at(t)
		if row.meta&termUsed == 0 {
			continue
		}
		terms++
		size(row.kind(), row.self)
		if row.meta&termMoved != 0 {
			return fmt.Errorf("term %d has no key", t)
		}
		if err := slots(row.slots, row.inputs(), t); err != nil {
			return err
		}
		found := 0
		it := g.byKey.find(g.keyHash(t))
		for u := it.next(); u != 0; u = it.next() {
			switch {
			case u == t:
				found++
			case g.sameKey(t, u) && (row.meta|g.terms.at(u).meta)&termDiffer == 0:
				return fmt.Errorf("terms %d and %d have one key", t, u)
			}
		}
		if found != 1 {
			return fmt.Errorf("term %d is found %d times by its key", t, found)
		}
	}
	pins := 0
	for i := uint32(1); i < g.pins.n; i++ {
		if row := g.pins.at(i); row.meta&pinUsed != 0 {
			pins++
			if err := slots(row.slots, row.meta&pinSlots, i|slotPin); err != nil {
				return err
			}
		}
	}
	entries, posted, classed := 0, 0, 0
	for e := uint32(1); e < g.entries.n; e++ {
		row := g.entries.at(e)
		if row.id == 0 {
			continue
		}
		entries++
		if row.name != 0 {
			classed++
		}
		if g.entry(row.id) != e {
			return fmt.Errorf("entry %d isn't found by its number %d", e, row.id)
		}
		for i := row.posts; i != 0; i = g.posts.at(i).sibling {
			posted++
			if EntryID(g.posts.at(i).who&postID) != row.id {
				return fmt.Errorf("posting %d of entry %d says it is of %d", i, row.id, g.posts.at(i).who&postID)
			}
		}
		if row.made != 0 {
			term := g.terms.at(row.made)
			if term.meta&(termUsed|termMade) != termUsed|termMade || g.root(term.out) != g.root(row.name) {
				return fmt.Errorf("entry %d was made by term %d, which isn't of its class", row.id, row.made)
			}
		}
	}
	for _, c := range []struct {
		what string
		got  int
		want int
	}{
		{"digests", g.names.used(), names},
		{"digests in the index", g.byName.n, names},
		{"class numbers", g.classes.used(), classes},
		{"terms", g.terms.used(), terms},
		{"terms by output", termsListed, terms},
		{"terms by key", g.byKey.n, terms},
		{"inputs", g.slots.used(), inputs},
		{"inputs by class", slotsListed, taken},
		{"pins", g.pins.used(), pins},
		{"entries", g.entries.used(), entries},
		{"entries by number", g.byID.n, entries},
		{"entries by class", entriesListed, classed},
		{"postings", g.posts.used(), posts},
		{"postings by entry", posted, posts},
		{"labels", g.labels.used(), labels},
		{"words", g.arena.used(), words},
	} {
		if c.got != c.want {
			return fmt.Errorf("%s: %d, and there are %d", c.what, c.got, c.want)
		}
	}
	if len(g.joins)+len(g.moved)+len(g.unused) != 0 {
		return fmt.Errorf("work was left: %d joins, %d terms, %d classes", len(g.joins), len(g.moved), len(g.unused))
	}
	return nil
}

var seeds = flag.Int("seeds", 0, "run each random test with this many seeds, if that is more than its own")

// eachSeed runs a random test with n seeds, or with as many as the flag says.
// size is below 12, for whatever the test has more of with some seeds.
func eachSeed(t *testing.T, n int, test func(t *testing.T, seed uint64, size int)) {
	for seed := range uint64(max(n, *seeds)) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			test(t, seed, int(seed*5%12))
		})
	}
}

// Readers set times of last use at once, and none goes back.
func TestTouchNeverGoesBack(t *testing.T) {
	t.Parallel()
	var used uint32
	var done sync.WaitGroup
	for from := range uint32(4) {
		done.Go(func() {
			for now := from; now < 20_000; now += 1 + from {
				touch(&used, now)
				if atomic.LoadUint32(&used) < now {
					t.Error("it went back")
					return
				}
			}
		})
	}
	done.Wait()
	require.EqualValues(t, 19_999, used)
}

// The sizes that the memory of a whole graph is worked out from.
func TestRowsAreAsSmallAsTheySay(t *testing.T) {
	t.Parallel()
	require.EqualValues(t, 48, unsafe.Sizeof(nameRow{}))
	require.EqualValues(t, 32, unsafe.Sizeof(termRow{}))
	require.EqualValues(t, 16, unsafe.Sizeof(slotRow{}))
	require.EqualValues(t, 8, unsafe.Sizeof(pinRow{}))
	require.EqualValues(t, 40, unsafe.Sizeof(entryRow{}))
	require.EqualValues(t, 24, unsafe.Sizeof(postingRow{}))
	require.EqualValues(t, 16, unsafe.Sizeof(labelRow{}))
}

func TestEveryRowHasAPlace(t *testing.T) {
	t.Parallel()
	next, at := uint32(0), uint32(0)
	for i := range uint32(3*pageSize + 5) {
		page, place := pageOf(i)
		if place == 0 && i > 0 {
			next, at = next+1, 0
		}
		require.Equal(t, [2]uint32{next, at}, [2]uint32{page, place}, "row %d", i)
		first, end := rowsOf(page)
		require.True(t, first+place == i && i < end, "row %d is in the page of rows %d to %d", i, first, end)
		at++
	}

	// What was handed out stays where it is, and what is freed is used again.
	var c column[uint32]
	var rows []*uint32
	for i := range uint32(3 * pageSize) {
		require.Equal(t, i+1, c.add())
		rows = append(rows, c.at(i+1))
		*rows[i] = i
	}
	for i, row := range rows {
		require.Same(t, row, c.at(uint32(i+1)))
		require.EqualValues(t, i, *row)
	}
	require.EqualValues(t, 4*pageSize*4+cap(c.pages)*24, c.bytes(), "row 0 takes a place too, so the last row begins a page")
	c.drop(20)
	require.EqualValues(t, 20, c.add())
}

// Many caches have one entry for a moment, and none after it.
func TestASmallGraphTakesLittle(t *testing.T) {
	t.Parallel()
	g := New()
	s := small{t, g}
	s.call(1, "one", "file", "input")
	require.NoError(t, g.verify())
	is := g.Stats()
	require.Less(t, is.DigestBytes+is.TermBytes+is.EntryBytes+is.PostingBytes+is.LabelBytes+is.ArenaBytes, int64(8<<10))
}

func TestDigestsComeBackAsTheyWere(t *testing.T) {
	t.Parallel()
	g := New()
	for i, d := range testDigests(24) {
		id := EntryID(i + 1)
		g.PutEntry(Entry{ID: id, Value: Never})
		g.Teach(id, &Call{Key: d}, 1)
		require.Equal(t, []string{string(d)}, collectDigests(g, g.ClassOf(id)))
	}
	require.NoError(t, g.verify())
}

func TestListsKeepTheirOrder(t *testing.T) {
	t.Parallel()
	rows := make([]links, 20)
	at := func(i uint32) *links { return &rows[i] }
	read := func(head uint32) (out []uint32) {
		for i := head; i != 0; i = at(i).next {
			out = append(out, i)
		}
		if head != 0 {
			require.Equal(t, out[len(out)-1], at(head).prev)
		}
		return out
	}
	var a, b uint32
	for i := uint32(1); i <= 4; i++ {
		listAdd(at, &a, i)
		listAdd(at, &b, i+10)
	}
	listAddBefore(at, &a, 5, 1)
	listAddBefore(at, &a, 6, 3)
	listAddBefore(at, &a, 7, 0)
	require.Equal(t, []uint32{5, 1, 2, 6, 3, 4, 7}, read(a))
	listJoin(at, &a, b)
	require.Equal(t, []uint32{5, 1, 2, 6, 3, 4, 7, 11, 12, 13, 14}, read(a))
	for _, i := range []uint32{5, 14, 6} {
		listRemove(at, &a, i)
	}
	require.Equal(t, []uint32{1, 2, 3, 4, 7, 11, 12, 13}, read(a))
	for _, i := range read(a) {
		listRemove(at, &a, i)
	}
	require.Zero(t, a)
	listJoin(at, &a, 0)
	require.Zero(t, a)
	b = 0
	listAdd(at, &b, 3)
	listJoin(at, &a, b)
	require.Equal(t, b, a)
}

func TestIndexFindsWhatIsInIt(t *testing.T) {
	t.Parallel()
	var x index
	in := map[uint32]uint64{}
	// Few hashes, so that many rows have one, and gaps close over each other.
	hash := func(row uint32) uint64 { return mix(uint64(row % 97)) }
	for i := range uint32(4000) {
		row := 1 + (i*2654435761)%1500
		if _, ok := in[row]; ok {
			require.True(t, x.remove(hash(row), row))
			delete(in, row)
		} else {
			x.add(hash(row), row)
			in[row] = hash(row)
		}
		require.False(t, x.remove(hash(row), row+5000))
	}
	require.Equal(t, len(in), x.n)
	for h := range uint32(97) {
		var got, want []uint32
		it := x.find(hash(h))
		for row := it.next(); row != 0; row = it.next() {
			got = append(got, row)
		}
		for row, had := range in {
			if had == hash(h) {
				want = append(want, row)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		require.Equal(t, want, got)
	}
}
