package egraph

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// testDigests are n digests of every kind the graph stores apart.
func testDigests(n int) []digest.Digest {
	out := make([]digest.Digest, n)
	for i := range out {
		switch i % 6 {
		case 4:
			out[i] = digest.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte{byte(i)})))
		case 5:
			out[i] = digest.Digest("argon2:" + string(slices.Repeat([]byte{byte('a' + i%26)}, i)))
		default:
			out[i] = digest.Digest(fmt.Sprintf("xxh3:%016x", mix(uint64(i)+1)))
		}
	}
	return out
}

func collectDigests(g *Graph, c Class) (out []string) {
	for d := range g.Digests(c) {
		out = append(out, string(d))
	}
	slices.Sort(out)
	return out
}

// model is the graph by its rules, as plainly as they can be written.
type model struct {
	// class has the class of each digest that is in one.
	class   map[digest.Digest]int
	classes int
	terms   []*modelTerm
	entries map[EntryID]*modelEntry
	posts   map[digest.Digest][]EntryID
	labels  map[Labeled]bool
	pins    map[PinID][]digest.Digest
}

type modelTerm struct {
	self    digest.Digest
	in      []Input
	out     digest.Digest
	differs bool
}

type modelEntry struct {
	value, held Till
	name        digest.Digest
	made        *modelTerm
}

func newModel() *model {
	return &model{
		class:   map[digest.Digest]int{},
		entries: map[EntryID]*modelEntry{},
		posts:   map[digest.Digest][]EntryID{},
		labels:  map[Labeled]bool{},
		pins:    map[PinID][]digest.Digest{},
	}
}

func (m *model) ensure(d digest.Digest) {
	if _, ok := m.class[d]; !ok {
		m.classes++
		m.class[d] = m.classes
	}
}

func (m *model) join(a, b digest.Digest) {
	from, to := m.class[a], m.class[b]
	if from == to {
		return
	}
	for d, c := range m.class {
		if c == from {
			m.class[d] = to
		}
	}
}

func (m *model) key(self digest.Digest, in []Input) string {
	key := string(self)
	for _, input := range in {
		key += fmt.Sprint(" ", m.class[input.Digest])
	}
	return key
}

// close joins the outputs of terms with one key, and keeps one of them, until
// there are none left.
func (m *model) close() {
	for again := true; again; {
		again = false
		byKey := map[string]*modelTerm{}
		m.terms = slices.DeleteFunc(m.terms, func(t *modelTerm) bool {
			if t.differs {
				return false
			}
			key := m.key(t.self, t.in)
			first := byKey[key]
			if first == nil {
				byKey[key] = t
				return false
			}
			for j := range t.in {
				first.in[j].Result = first.in[j].Result || t.in[j].Result
			}
			if m.class[first.out] != m.class[t.out] {
				m.join(first.out, t.out)
				again = true
			}
			return true
		})
	}
}

func (m *model) post(d digest.Digest, id EntryID) {
	if !slices.Contains(m.posts[d], id) {
		m.posts[d] = append(m.posts[d], id)
	}
}

func (m *model) teach(id EntryID, c *Call) {
	e := m.entries[id]
	if e == nil {
		return
	}
	named := []digest.Digest{c.Value}
	if !c.Differs {
		named = append(named, c.Key)
	}
	for _, equal := range c.Equal {
		named = append(named, equal.Digest)
	}
	for _, d := range named {
		if d == "" {
			continue
		}
		m.ensure(d)
		if e.name == "" {
			e.name = d
		}
		m.join(d, e.name)
	}
	m.close()
	if c.Own && c.Value != "" {
		e.name = c.Value
	}
	for _, equal := range c.Equal {
		if equal.Digest != "" && equal.Label != "" {
			m.labels[equal] = true
		}
	}
	for _, d := range append([]digest.Digest{c.Key}, c.Finds...) {
		if d != "" {
			m.post(d, id)
		}
	}
	if c.Self == "" || e.name == "" {
		m.forget()
		return
	}
	for _, input := range c.Inputs {
		if input.Digest != "" {
			m.ensure(input.Digest)
		}
	}
	key := m.key(c.Self, c.Inputs)
	i := slices.IndexFunc(m.terms, func(t *modelTerm) bool {
		return t.differs == c.Differs && m.key(t.self, t.in) == key && (!c.Differs || m.class[t.out] == m.class[e.name])
	})
	var t *modelTerm
	if i >= 0 {
		t = m.terms[i]
		for j := range t.in {
			t.in[j].Result = t.in[j].Result || c.Inputs[j].Result
		}
		m.join(t.out, e.name)
	} else {
		t = &modelTerm{self: c.Self, in: slices.Clone(c.Inputs), out: e.name, differs: c.Differs}
		m.terms = append(m.terms, t)
	}
	if c.Own && c.Differs {
		e.made = t
	}
	m.close()
	m.forget()
}

// leave takes an entry out of its class.
func (m *model) leave(e *modelEntry, now int64) {
	if e.name == "" {
		return
	}
	class := m.class[e.name]
	e.name, e.made = "", nil
	for _, other := range m.entries {
		if other.name != "" && m.class[other.name] == class && (now < int64(other.value) || now < int64(other.held)) {
			return
		}
	}
	m.dropTerms(class)
}

func (m *model) dropTerms(class int) {
	m.terms = slices.DeleteFunc(m.terms, func(t *modelTerm) bool {
		if m.class[t.out] != class {
			return false
		}
		for _, e := range m.entries {
			if e.made == t {
				e.made = nil
			}
		}
		return true
	})
}

func (m *model) remove(id EntryID, now int64) {
	e := m.entries[id]
	if e == nil {
		return
	}
	m.unpost(id)
	m.leave(e, now)
	delete(m.entries, id)
	m.forget()
}

func (m *model) unpost(id EntryID) {
	for d, ids := range m.posts {
		if ids = slices.DeleteFunc(ids, func(other EntryID) bool { return other == id }); len(ids) == 0 {
			delete(m.posts, d)
		} else {
			m.posts[d] = ids
		}
	}
}

// forget has the classes that nothing uses go, with their digests' labels.
func (m *model) forget() {
	used := map[int]bool{}
	use := func(d digest.Digest) {
		if d != "" {
			used[m.class[d]] = true
		}
	}
	for _, t := range m.terms {
		use(t.out)
		for _, input := range t.in {
			use(input.Digest)
		}
	}
	for _, e := range m.entries {
		use(e.name)
	}
	for _, digests := range m.pins {
		for _, d := range digests {
			use(d)
		}
	}
	maps.DeleteFunc(m.class, func(_ digest.Digest, c int) bool { return !used[c] })
	maps.DeleteFunc(m.labels, func(l Labeled, _ bool) bool { _, ok := m.class[l.Digest]; return !ok })
}

// requireSame checks that the graph is as the model is, for whoever asks it.
//
//nolint:gocyclo // one check after another, of all that can be asked
func (m *model) requireSame(t *testing.T, g *Graph, digests []digest.Digest, now int64) {
	t.Helper()
	require.NoError(t, g.verify())
	classes := map[Class]int{}
	known := 0
	for _, d := range digests {
		class, ok := m.class[d]
		c := g.Find(d)
		require.Equal(t, ok, c != 0, "digest %s is in a class", d)
		if ok || len(m.posts[d]) > 0 {
			known++
		}
		var posted, rest []EntryID
		for id, exact := range g.Lookup(d, now) {
			if exact {
				require.Empty(t, rest, "the entries posted under a digest come first")
				posted = append(posted, id)
			} else {
				rest = append(rest, id)
			}
		}
		require.Equal(t, m.posts[d], posted, "the entries posted under %s", d)
		if !ok {
			require.Empty(t, rest)
			continue
		}
		if had, seen := classes[c]; seen {
			require.Equal(t, had, class, "the class of %s", d)
		}
		classes[c] = class
		var want []EntryID
		live := false
		for id, e := range m.entries {
			if e.name != "" && m.class[e.name] == class {
				live = live || now < int64(e.value) || now < int64(e.held)
				if !slices.Contains(posted, id) {
					want = append(want, id)
				}
			}
		}
		slices.Sort(want)
		slices.Sort(rest)
		require.Equal(t, want, rest, "the rest of the class of %s", d)
		require.Equal(t, live, g.live(g.classRoot(c), clock(now)))
	}
	stats := g.Stats()
	require.Equal(t, known, stats.Digests)
	require.Len(t, m.terms, stats.Terms)
	numbers := map[int]Class{}
	for c, class := range classes {
		_, twice := numbers[class]
		require.False(t, twice, "a class has two numbers")
		numbers[class] = c
	}
	for _, term := range m.terms {
		inputs := make([]digest.Digest, len(term.in))
		empty := false
		for i, input := range term.in {
			inputs[i] = input.Digest
			empty = empty || input.Digest == ""
		}
		if empty {
			continue // no lookup has an input with no digest
		}
		want := map[Class]bool{}
		for _, other := range m.terms {
			if m.key(other.self, other.in) == m.key(term.self, term.in) {
				want[numbers[m.class[other.out]]] = true
			}
		}
		out, missing := g.Term(term.self, inputs, now)
		require.Equal(t, -1, missing)
		require.ElementsMatch(t, slices.Collect(maps.Keys(want)), out, "what %s gives", term.self)
		if len(out) > 1 {
			// They go by the lowest numbered of the terms that gave each, which a
			// restart keeps.
			of := make([]TermID, len(out))
			for i, c := range out {
				of[i] = lowestTerm(g, c, func(info *TermInfo) bool {
					return info.Self == term.self && slices.EqualFunc(info.Inputs, inputs, func(in TermInput, d digest.Digest) bool { return in.Class == g.Find(d) })
				})
			}
			require.IsIncreasing(t, of, "the order of what %s gives", term.self)
		}
	}
	// Which inputs were results is a term's, for all calls that share it.
	results := func(terms map[string][]bool, info *TermInfo) {
		key := fmt.Sprint(info.Self, info.Differs, info.Output)
		for _, input := range info.Inputs {
			key += fmt.Sprint(" ", input.Class)
		}
		had, ok := terms[key]
		if !ok {
			had = make([]bool, len(info.Inputs))
			terms[key] = had
		}
		for i, input := range info.Inputs {
			had[i] = had[i] || input.Result
		}
	}
	wantResults, gotResults := map[string][]bool{}, map[string][]bool{}
	for _, term := range m.terms {
		info := TermInfo{Self: term.self, Differs: term.differs, Output: numbers[m.class[term.out]]}
		for _, input := range term.in {
			info.Inputs = append(info.Inputs, TermInput{Class: numbers[m.class[input.Digest]], Result: input.Result})
		}
		results(wantResults, &info)
	}
	labels := map[Labeled]bool{}
	for c := range classes {
		for id := range g.Terms(c) {
			info, ok := g.ReadTerm(id)
			require.True(t, ok)
			results(gotResults, &info)
		}
		for l := range g.Labeled(c) {
			require.False(t, labels[l], "a label is listed once")
			labels[l] = true
			require.Equal(t, c, g.Find(l.Digest))
		}
	}
	require.Equal(t, wantResults, gotResults)
	require.Equal(t, m.labels, labels)
	for id, e := range m.entries {
		if e.name == "" {
			require.Zero(t, g.ClassOf(id))
		} else {
			require.Equal(t, numbers[m.class[e.name]], g.ClassOf(id))
		}
		require.Equal(t, e.name, g.Value(id), "the value of entry %d", id)
		require.Equal(t, e.made != nil, g.Made(id) != 0, "entry %d knows the term of its call", id)
		if e.made == nil {
			continue
		}
		var made []EntryID
		for other, o := range m.entries {
			if o.made != nil && m.key(o.made.self, o.made.in) == m.key(e.made.self, e.made.in) {
				made = append(made, other)
			}
		}
		require.ElementsMatch(t, made, slices.Collect(g.CallEntries(g.Made(id))), "the entries of the call of entry %d", id)
	}
	for id, pinned := range m.pins {
		var want []Class
		for _, d := range pinned {
			want = append(want, numbers[m.class[d]])
		}
		require.Equal(t, want, g.Pinned(id, nil))
	}
}

// ops does the same random things to a graph and to the model.
type ops struct {
	*testing.T
	rng     *rand.Rand
	g       *Graph
	m       *model
	digests []digest.Digest
	selfs   []digest.Digest
	now     int64
	next    EntryID
}

func newOps(t *testing.T, seed uint64, digests int) *ops {
	all := testDigests(digests + 6)
	o := &ops{T: t, rng: rand.New(rand.NewPCG(seed, 1)), g: New(), m: newModel(), digests: all[:digests], selfs: all[digests:], now: 1000}
	return o
}

func (o *ops) digest() digest.Digest { return o.digests[o.rng.IntN(len(o.digests))] }

func (o *ops) till() Till {
	switch o.rng.IntN(4) {
	case 0:
		return None
	case 1:
		return Never
	case 2:
		return Past
	}
	return Till(o.now + int64(o.rng.IntN(40)) - 10)
}

func (o *ops) anyEntry() EntryID {
	if len(o.m.entries) == 0 {
		return 0
	}
	ids := slices.Sorted(maps.Keys(o.m.entries))
	return ids[o.rng.IntN(len(ids))]
}

func (o *ops) call() *Call {
	c := &Call{Key: o.digest(), Differs: o.rng.IntN(4) == 0, Own: o.rng.IntN(2) == 0}
	if c.Differs && o.rng.IntN(8) != 0 {
		c.Value = o.digest()
	}
	if o.rng.IntN(3) == 0 {
		c.Equal = append(c.Equal, Labeled{Digest: o.digest(), Label: []string{"", "content", "manifest"}[o.rng.IntN(3)]})
	}
	if o.rng.IntN(5) == 0 {
		c.Finds = append(c.Finds, o.digest())
	}
	if o.rng.IntN(4) != 0 {
		c.Self = o.selfs[o.rng.IntN(len(o.selfs))]
		for range o.rng.IntN(4) {
			in := Input{Digest: o.digest(), Result: o.rng.IntN(2) == 0}
			if o.rng.IntN(12) == 0 {
				in.Digest = ""
			}
			c.Inputs = append(c.Inputs, in)
		}
	}
	return c
}

// act is one thing to do to a graph.
type act struct {
	what    int
	id      EntryID
	entry   Entry
	call    *Call
	digests []digest.Digest
}

const (
	actPut = iota
	actTeach
	actRemove
	actLeave
	actLast
	actJoin
	actPin
	actUnpin
)

// acts are the next random things to do.
func (o *ops) acts() []act {
	o.now += int64(o.rng.IntN(3))
	n := o.rng.IntN(20)
	if n < 14 && n >= 9 || n >= 14 && n < 17 {
		id := o.anyEntry()
		switch {
		case id == 0:
			return nil
		case n < 14:
			return []act{{what: actRemove, id: id}}
		case n == 14:
			return []act{{what: actLeave, id: id}}
		case n == 15:
			return []act{{what: actPut, id: id, entry: Entry{ID: id, Value: o.till(), Held: o.till()}}}
		}
		return []act{{what: actLast, id: id}}
	}
	switch {
	case n < 9:
		id := o.anyEntry()
		if id == 0 || len(o.m.entries) < 25 && o.rng.IntN(3) != 0 {
			o.next++
			id = o.next
			return []act{{what: actPut, id: id, entry: Entry{ID: id, Value: o.till(), Held: o.till()}}, {what: actTeach, id: id, call: o.call()}}
		}
		return []act{{what: actTeach, id: id, call: o.call()}}
	case n == 17:
		return []act{{what: actJoin, digests: []digest.Digest{o.digest(), o.digest()}}}
	case n == 18:
		return []act{{what: actPin, digests: []digest.Digest{o.digest(), o.digest()}[:1+o.rng.IntN(2)]}}
	}
	return []act{{what: actUnpin}}
}

// do does an act to the graph and to the model.
func (o *ops) do(a act) {
	switch a.what {
	case actPut:
		o.g.PutEntry(a.entry)
		if had := o.m.entries[a.id]; had != nil {
			had.value, had.held = a.entry.Value, a.entry.Held
			return
		}
		o.m.entries[a.id] = &modelEntry{value: a.entry.Value, held: a.entry.Held}
	case actTeach:
		knew := o.g.Knows(a.id, a.call, o.now)
		changed := o.g.Teach(a.id, a.call, o.now)
		if knew {
			require.False(o, changed, "what the graph knew changes nothing")
		}
		require.True(o, o.g.Knows(a.id, a.call, o.now), "the graph knows what it was taught")
		require.False(o, o.g.Teach(a.id, a.call, o.now), "to teach a call again changes nothing")
		o.m.teach(a.id, a.call)
	case actRemove:
		o.g.RemoveEntry(a.id, o.now)
		o.m.remove(a.id, o.now)
	case actLeave:
		o.g.LeaveClass(a.id, o.now)
		o.m.unpost(a.id)
		o.m.leave(o.m.entries[a.id], o.now)
		o.m.forget()
	case actLast:
		o.g.MoveLast(a.id)
		for d, ids := range o.m.posts {
			if i := slices.Index(ids, a.id); i >= 0 {
				o.m.posts[d] = append(slices.Delete(ids, i, i+1), a.id)
			}
		}
	case actJoin:
		x, y := a.digests[0], a.digests[1]
		o.g.Join(x, y, o.now)
		o.m.ensure(x)
		o.m.ensure(y)
		o.m.join(x, y)
		o.m.close()
		o.m.forget()
	case actPin:
		for _, d := range a.digests {
			o.m.ensure(d)
		}
		o.m.pins[o.g.Pin(a.digests, o.now)] = a.digests
	case actUnpin:
		if len(o.m.pins) > 0 {
			id := slices.Min(slices.Collect(maps.Keys(o.m.pins)))
			o.g.Unpin(id)
			delete(o.m.pins, id)
			o.m.forget()
		}
	}
}

func (o *ops) step() {
	for _, a := range o.acts() {
		o.do(a)
	}
}

// The graph does what its rules say, whatever comes in whatever order, and
// holds nothing once everything has left it.
func TestGraphFollowsItsRules(t *testing.T) {
	t.Parallel()
	eachSeed(t, 5, func(t *testing.T, seed uint64, size int) {
		o := newOps(t, seed, 12+size*4)
		for i := range 600 {
			o.step()
			if i%3 == 0 { // the check takes far longer than the step
				o.m.requireSame(t, o.g, o.digests, o.now)
			}
		}
		o.m.requireSame(t, o.g, o.digests, o.now)
		for id := range o.m.pins {
			o.g.Unpin(id)
		}
		for id := range o.m.entries {
			o.g.RemoveEntry(id, o.now)
		}
		require.True(t, o.g.Empty())
		require.NoError(t, o.g.verify())
		require.Zero(t, o.g.Stats().Digests)
	})
}

// lowestTerm is the lowest number of the terms that gave c and that are.
func lowestTerm(g *Graph, c Class, are func(*TermInfo) bool) (lowest TermID) {
	for id := range g.Terms(c) {
		if info, _ := g.ReadTerm(id); (lowest == 0 || id < lowest) && are(&info) {
			lowest = id
		}
	}
	return lowest
}
