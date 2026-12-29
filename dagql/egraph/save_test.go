package egraph

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// stored is what a store has of a graph.
type stored struct {
	classes map[Class][]Labeled
	terms   map[TermID]TermInfo
	entries map[EntryID]storedEntry
	pins    map[PinID][]Class
}

type storedEntry struct {
	value, held Till
	class       Class
	name        digest.Digest
	posts       []Posting
	made        TermID
}

func readClass(g *Graph, c Class) (digests []Labeled) {
	for d := range g.Digests(c) {
		digests = append(digests, Labeled{Digest: d})
	}
	digests = slices.AppendSeq(digests, g.Labeled(c))
	slices.SortFunc(digests, func(a, b Labeled) int {
		return cmp.Or(cmp.Compare(a.Digest, b.Digest), cmp.Compare(a.Label, b.Label))
	})
	return digests
}

func readEntry(g *Graph, m *model, id EntryID) storedEntry {
	posts := slices.Collect(g.Postings(id))
	slices.SortFunc(posts, func(a, b Posting) int { return cmp.Compare(a.Digest, b.Digest) })
	e := m.entries[id]
	return storedEntry{value: e.value, held: e.held, class: g.ClassOf(id), name: g.Value(id), posts: posts, made: g.Made(id)}
}

func read(g *Graph, m *model) *stored {
	s := &stored{classes: map[Class][]Labeled{}, terms: map[TermID]TermInfo{}, entries: map[EntryID]storedEntry{}, pins: map[PinID][]Class{}}
	for c := range g.AllClasses() {
		s.classes[c] = readClass(g, c)
	}
	for t := range g.AllTerms() {
		s.terms[t], _ = g.ReadTerm(t)
	}
	for id := range m.entries {
		s.entries[id] = readEntry(g, m, id)
	}
	for id := range m.pins {
		s.pins[id] = g.Pinned(id, nil)
	}
	return s
}

// changed are the keys whose values two maps don't share, and gone those of
// them that only the first has.
func changed[K cmp.Ordered, V any](from, to map[K]V) (written, gone []K) {
	for k := range from {
		if _, ok := to[k]; !ok {
			gone = append(gone, k)
		}
	}
	for k, v := range to {
		if had, ok := from[k]; !ok || !reflect.DeepEqual(had, v) {
			written = append(written, k)
		}
	}
	slices.Sort(written)
	slices.Sort(gone)
	return written, gone
}

// load returns a graph with what a store has, and its pin for each that the store has.
func load(t *testing.T, from *stored) (*Graph, map[PinID]PinID) {
	t.Helper()
	g := New()
	l := g.Load()
	for _, c := range slices.Sorted(maps.Keys(from.classes)) {
		require.NoError(t, l.Class(c, from.classes[c], 1))
	}
	entries, terms := slices.Sorted(maps.Keys(from.entries)), slices.Sorted(maps.Keys(from.terms))
	for _, id := range entries {
		e := from.entries[id]
		g.PutEntry(Entry{ID: id, Value: e.value, Held: e.held})
		if e.class != 0 {
			require.NoError(t, l.Enter(id, e.class, e.name))
		}
		for _, p := range e.posts {
			require.NoError(t, l.Post(id, p, 1))
		}
	}
	for _, id := range terms {
		info := from.terms[id]
		require.NoError(t, l.Term(id, &info, 1))
	}
	for _, id := range entries {
		if made := from.entries[id].made; made != 0 {
			require.NoError(t, l.Made(id, made))
		}
	}
	pins := map[PinID]PinID{}
	for id, classes := range from.pins {
		pins[id] = g.PinClasses(classes)
	}
	require.NoError(t, l.End())
	return g, pins
}

// requireStored checks that a graph has what a store has, under its numbers.
func requireStored(t *testing.T, want *stored, g *Graph, pins map[PinID]PinID, m *model) {
	t.Helper()
	require.NoError(t, g.verify())
	require.Len(t, pins, len(want.pins))
	for id, mine := range pins {
		require.Equal(t, want.pins[id], g.Pinned(mine, nil))
	}
	numbered := *m
	numbered.pins = nil
	got := read(g, &numbered)
	require.Equal(t, want.classes, got.classes)
	require.Equal(t, want.terms, got.terms)
	require.Equal(t, want.entries, got.entries)
}

// A graph that was saved and loaded does what it did, but that of the entries
// posted under a digest those after the first go by number.
func TestGraphSurvivesARestart(t *testing.T) {
	t.Parallel()
	eachSeed(t, 3, func(t *testing.T, seed uint64, _ int) {
		o := newOps(t, seed+100, 30)
		for range 6 {
			for range 80 {
				o.step()
			}
			saved := read(o.g, o.m)
			g, pins := load(t, saved)
			requireStored(t, saved, g, pins, o.m)
			o.g = g
			had := o.m.pins
			o.m.pins = map[PinID][]digest.Digest{}
			for id, mine := range pins {
				o.m.pins[mine] = had[id]
			}
			for _, ids := range o.m.posts {
				slices.Sort(ids[1:])
			}
			o.m.requireSame(t, o.g, o.digests, o.now)
		}
	})
}

// While a save reads, whatever changes is noted, and a number that it read
// names one thing.
func TestChangesDuringASaveAreNoted(t *testing.T) {
	t.Parallel()
	eachSeed(t, 3, func(t *testing.T, seed uint64, _ int) {
		o := newOps(t, seed+300, 30)
		for range 20 {
			for range 30 {
				o.step()
			}
			o.g.BeginSave()
			before := read(o.g, o.m)
			// Everything that a number named since the save began, whether it
			// is there still or not.
			after, terms, classes := before, maps.Clone(before.terms), maps.Clone(before.classes)
			for range 30 {
				o.step()
				last := after
				after = read(o.g, o.m)
				for id, term := range after.terms {
					if had, ok := terms[id]; ok {
						require.Contains(t, last.terms, id, "term %d went", id)
						require.Equal(t, had.Self, term.Self, "term %d is the one it was", id)
					}
					terms[id] = term
				}
				for c, digests := range after.classes {
					if had, ok := classes[c]; ok {
						require.Contains(t, last.classes, c, "class %d went", c)
						require.Subset(t, digests, had, "class %d is the one it was", c)
					}
					classes[c] = digests
				}
			}
			changes := o.g.TakeChanges()

			written, gone := changed(before.terms, after.terms)
			require.Subset(t, changes.Terms, slices.Concat(written, gone))
			writtenClasses, goneClasses := changed(before.classes, after.classes)
			require.Subset(t, changes.Classes, slices.Concat(writtenClasses, goneClasses))
			// Until when an entry can be used isn't the graph's to save.
			for _, s := range []*stored{before, after} {
				for id, e := range s.entries {
					e.value, e.held = 0, 0
					s.entries[id] = e
				}
			}
			entries, _ := changed(before.entries, after.entries)
			for _, id := range entries {
				if _, stayed := before.entries[id]; stayed {
					require.Contains(t, changes.Entries, id)
				}
			}
			o.g.EndSave(false)
			o.m.requireSame(t, o.g, o.digests, o.now)
		}
	})
}

// Only what is freed during a save waits for its end. What comes and goes during
// each of many saves takes the numbers that were free before it, so the graph
// has no more rows than one such save needs.
func TestSavesUseTheNumbersThatWereFree(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "kept", "file", "a")
	save := func() {
		s.BeginSave()
		for i := range 1000 {
			s.call(EntryID(2+i), fmt.Sprint("new ", i), "file", fmt.Sprint(i))
		}
		for i := range 1000 {
			require.True(t, s.RemoveEntry(EntryID(2+i), 1))
		}
		s.EndSave(false)
		require.Equal(t, 1, s.Stats().Terms)
		require.NoError(t, s.verify())
	}
	save()
	terms, classes := s.terms.n, s.classes.n
	for range 4 {
		save()
	}
	require.Equal(t, terms, s.terms.n)
	require.Equal(t, classes, s.classes.n)
}

// The numbers a store has can be far apart, since those of what went were never
// used again. The rows between them take no memory, and aren't used.
func TestNumbersFarApartTakeNoMemory(t *testing.T) {
	t.Parallel()
	g, terms := New(), map[TermID]string{7: "a", 50_000_008: "b", 50_000_009: "c", 90_000_010: "d"}
	l := g.Load()
	for id, name := range terms {
		entry := EntryID(id)
		g.PutEntry(Entry{ID: entry, Value: Never})
		class := Class(entry % 1000)
		require.NoError(t, l.Class(class, []Labeled{{Digest: d(name)}}, 1))
		require.NoError(t, l.Enter(entry, class, d(name)))
		require.NoError(t, l.Term(id, &TermInfo{Self: d("self of " + name), Output: class}, 1))
	}
	require.NoError(t, l.End())
	require.NoError(t, g.verify())
	require.Equal(t, slices.Sorted(maps.Keys(terms)), slices.Collect(g.AllTerms()))
	require.Equal(t, 4, g.Stats().Terms)
	require.Less(t, g.Stats().TermBytes, int64(2<<20), "a page that isn't there takes 24 bytes")
	_, ok := g.ReadTerm(20_000_000)
	require.False(t, ok)
	require.Zero(t, slices.Collect(g.CallEntries(20_000_000)))

	for id, name := range terms {
		require.Contains(t, slices.Collect(g.Terms(g.Find(d(name)))), id)
	}

	// New ones go into the pages that are there.
	s := small{t, g}
	bytes := g.Stats().TermBytes
	for i := range 1000 {
		s.call(EntryID(1+i), fmt.Sprint("new ", i), "file", fmt.Sprint(i))
	}
	require.Equal(t, 1004, g.Stats().Terms)
	require.Equal(t, 1004, len(slices.Collect(g.AllTerms())))
	require.Less(t, g.Stats().TermBytes-bytes, int64(1<<18))
	require.NoError(t, g.verify())
}

// A store has no number that a slot can't tell from a pin's. A graph that has the
// highest there can be goes on with those below, so a store of it can be loaded
// again.
func TestTheHighestNumbersThatAStoreCanHave(t *testing.T) {
	t.Parallel()
	restore := func(g *Graph, term TermID, class Class) error {
		l := g.Load()
		g.PutEntry(Entry{ID: 1, Value: Never})
		for _, c := range []struct {
			class Class
			name  string
		}{{7, "in"}, {class, "out"}} {
			if err := l.Class(c.class, []Labeled{{Digest: d(c.name)}}, 1); err != nil {
				return err
			}
		}
		require.NoError(t, l.Enter(1, class, d("out")))
		if err := l.Term(term, &TermInfo{Self: d("self"), Inputs: []TermInput{{Class: 7}}, Output: class}, 1); err != nil {
			return err
		}
		return l.End()
	}
	for _, term := range []TermID{0, maxTerm + 1, slotPin, slotPin | 1, math.MaxUint32} {
		require.Error(t, restore(New(), term, 8), "term %d", term)
	}
	for _, class := range []Class{0, maxClass + 1, math.MaxUint32} {
		require.Error(t, restore(New(), 9, class), "class %d", class)
	}

	s, m := small{t, New()}, newModel()
	require.NoError(t, restore(s.Graph, maxTerm, maxClass))
	m.entries[1] = &modelEntry{value: Never}
	s.BeginSave()
	const calls = 3 * pageSize // more than the pages that are there have rows for
	for i := range calls {
		id := EntryID(2 + i)
		s.call(id, fmt.Sprint("new ", i), fmt.Sprint("self ", i), fmt.Sprint(i%10))
		m.entries[id] = &modelEntry{value: Never}
	}
	require.True(t, s.Join(d("in"), d("0"), 1))
	require.Contains(t, slices.Collect(s.InputOf(s.Find(d("in")))), TermID(maxTerm))
	s.EndSave(false)
	require.Equal(t, calls+1, s.Stats().Terms)
	require.NoError(t, s.verify())

	saved := read(s.Graph, m)
	require.Contains(t, saved.terms, TermID(maxTerm))
	require.Contains(t, saved.classes, Class(maxClass))
	again, pins := load(t, saved)
	requireStored(t, saved, again, pins, m)
}

// A digest that only finds an entry can come to say something of its value, by
// a join that changes nothing of the entry's class. A store has to learn that.
func TestAPostingThatComesToNameTheValueIsNoted(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "over x", "file", "x") // so x's class stays as it is
	s.Teach(1, &Call{Finds: []digest.Digest{d("platform")}}, 1)
	loose := func() (n int) {
		for p := range s.Postings(1) {
			if p.Loose {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, loose())
	class := s.ClassOf(1)
	s.BeginSave()
	s.Join(d("platform"), d("x"), 1)
	require.Equal(t, class, s.ClassOf(1))
	require.Zero(t, loose())
	require.Equal(t, []EntryID{1}, s.TakeChanges().Entries)
	s.EndSave(false)
}
