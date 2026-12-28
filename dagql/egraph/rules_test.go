package egraph

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// small is a graph written by hand, with short names for its digests.
type small struct {
	*testing.T
	*Graph
}

func newSmall(t *testing.T) small { return small{t, New()} }

func d(s string) digest.Digest { return digest.FromString(s) }

func in(names ...string) (inputs []Input) {
	for _, n := range names {
		inputs = append(inputs, Input{Digest: d(n)})
	}
	return inputs
}

// call teaches a call that follows from its inputs and that made an entry.
func (s small) call(id EntryID, key, self string, inputs ...string) {
	s.PutEntry(Entry{ID: id, Value: Never})
	s.Teach(id, &Call{Key: d(key), Own: true, Self: d(self), Inputs: in(inputs...)}, 1)
}

// run teaches a call that can differ, with the value of one run of it.
func (s small) run(id EntryID, key, value, self string, inputs ...string) {
	s.PutEntry(Entry{ID: id, Value: Never})
	s.Teach(id, &Call{Key: d(key), Own: true, Value: d(value), Differs: true, Self: d(self), Inputs: in(inputs...)}, 1)
}

// found are the entries a digest finds, those posted under it first.
func (s small) found(name string) (ids []EntryID) {
	for id := range s.Lookup(d(name), 1) {
		ids = append(ids, id)
	}
	return ids
}

// gives are the entries of what a call gave.
func (s small) gives(self string, inputs ...string) (ids []EntryID) {
	digests := make([]digest.Digest, len(inputs))
	for i, n := range inputs {
		digests[i] = d(n)
	}
	classes, _ := s.Term(d(self), digests, 1)
	for _, c := range classes {
		ids = slices.AppendSeq(ids, s.Entries(c))
	}
	slices.Sort(ids)
	return ids
}

func (s small) equal(a, b string) bool { return s.Find(d(a)) != 0 && s.Find(d(a)) == s.Find(d(b)) }

// Two calls over inputs that are found equal gave one value, and so on upwards.
func TestEqualInputsGiveEqualOutputs(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "y", "file", "b")
	s.call(3, "xx", "dir", "x")
	s.call(4, "yy", "dir", "y")
	require.False(t, s.equal("xx", "yy"))
	s.Join(d("a"), d("b"), 1)
	require.True(t, s.equal("x", "y"))
	require.True(t, s.equal("xx", "yy"))
	require.Equal(t, []EntryID{3, 4}, s.gives("dir", "y"))
	require.Equal(t, 2, s.Stats().Terms, "one term is kept of those with one key")
	require.NoError(t, s.verify())
}

// A class whose entries have merely expired keeps its terms. They go when an
// entry leaves it and none that stays can be used (dagql:
// TestCacheOutputEqClassInverseExpiredOnlyDoesNotSurvive).
func TestTermsGoWhenAnEntryLeavesNoneToUse(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "y", "file", "b")
	s.Join(d("x"), d("y"), 1)
	s.PutEntry(Entry{ID: 1, Value: 10})
	s.PutEntry(Entry{ID: 2, Value: 10})
	require.Equal(t, []EntryID{1, 2}, s.gives("file", "a"), "to expire takes nothing along")

	s.PutEntry(Entry{ID: 2, Value: 30})
	s.RemoveEntry(1, 20)
	require.Equal(t, []EntryID{2}, s.gives("file", "a"), "entry 2 can still be used")

	s.call(3, "z", "file", "c")
	s.Join(d("z"), d("y"), 1)
	s.RemoveEntry(3, 40)
	require.Empty(t, s.gives("file", "a"))
	require.Zero(t, s.Stats().Terms)
	require.True(t, s.equal("x", "y"), "the class is as it was, for entry 2 is in it")
	require.NoError(t, s.verify())
}

// A copy that another cache holds keeps a class's terms as an entry's own value
// does.
func TestAHeldCopyKeepsTerms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		held Till
		kept bool
	}{
		{"unexpired", TillUnix(4000), true},
		{"no expiry", TillUnix(0), true},
		{"expired", TillUnix(100), false},
		{"none", None, false},
	} {
		s := newSmall(t)
		s.call(1, "x", "file", "a")
		s.call(2, "x", "file", "a")
		s.PutEntry(Entry{ID: 2, Held: tc.held})
		s.RemoveEntry(1, 1000)
		require.Equal(t, tc.kept, len(s.gives("file", "a")) > 0, tc.name)
		require.Equal(t, tc.kept, s.live(s.classRoot(s.Find(d("x"))), 1000), tc.name)
	}
}

// An expired entry that something still holds outlives the terms of its class,
// and what finds it (dagql: TestCacheExpiredHeldEntrySurvivesReset).
func TestAnExpiredEntryOutlivesItsTerms(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.PutEntry(Entry{ID: 1, Value: 10})
	s.call(2, "x", "file", "a")
	s.RemoveEntry(2, 20)
	require.Zero(t, s.Stats().Terms)
	require.Equal(t, []EntryID{1}, s.found("x"))
	require.False(t, s.Empty())
	s.RemoveEntry(1, 20)
	require.True(t, s.Empty())
	require.Equal(t, 0, s.Stats().Digests)
}

// The runs of a call that can differ stay apart under its key and under its
// term, and what stands on one doesn't stand on another. A run that is told
// equal to another by its content is that value.
func TestRunsOfACallStayApart(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.run(1, "k", "run 1", "exec", "a")
	s.run(2, "k", "run 2", "exec", "a")
	s.call(3, "over 1", "file", "run 1")
	require.False(t, s.equal("run 1", "run 2"))
	require.Zero(t, s.Find(d("k")), "the key of a call that can differ is in no class")
	require.Equal(t, []EntryID{1, 2}, s.found("k"))
	require.Equal(t, []EntryID{1, 2}, s.gives("exec", "a"))
	require.Empty(t, s.gives("file", "run 2"))
	// Who teaches a run asks for the others of its call.
	require.Empty(t, s.TakeCollided())
	for id := EntryID(1); id <= 2; id++ {
		require.ElementsMatch(t, []EntryID{1, 2}, slices.Collect(s.CallEntries(s.Made(id))))
	}

	// A call that follows from its inputs can have the same term.
	s.call(4, "m", "exec", "a")
	require.False(t, s.equal("m", "run 1"))
	require.Equal(t, []EntryID{1, 2, 4}, s.gives("exec", "a"))

	s.Teach(1, &Call{Equal: []Labeled{{d("content"), "content"}}}, 1)
	s.Teach(2, &Call{Equal: []Labeled{{d("content"), "content"}}}, 1)
	require.True(t, s.equal("run 1", "run 2"))
	require.Equal(t, []EntryID{3}, s.gives("file", "run 2"))
	require.NoError(t, s.verify())

	// To say a run again makes no term more.
	terms := s.Stats().Terms
	s.Teach(2, &Call{Key: d("k"), Value: d("run 2"), Differs: true, Self: d("exec"), Inputs: in("a")}, 1)
	require.Equal(t, terms, s.Stats().Terms)
}

// The first value that a call gave stays the first of those it gave, also once its
// inputs are found equal and its terms have another key.
func TestACallGivesItsFirstValueFirst(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	var runs []EntryID
	for i := range EntryID(20) {
		id := 20 - i
		runs = append(runs, id)
		s.run(id, "k", fmt.Sprint("run ", id), "exec", []string{"a", "b"}[i%2])
	}
	s.Join(d("a"), d("b"), 1)
	classes, _ := s.Term(d("exec"), []digest.Digest{d("a")}, 1)
	var first []EntryID
	for _, c := range classes {
		first = slices.AppendSeq(first, s.Entries(c))
	}
	require.Equal(t, runs, first)
}

// The first answer posted under a key stays the first. An entry whose value is
// replaced is a new answer.
func TestAKeyKeepsItsFirstAnswer(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.run(7, "k", "run 7", "exec")
	s.run(3, "k", "run 3", "exec")
	s.run(5, "k", "run 5", "exec")
	require.Equal(t, []EntryID{7, 3, 5}, s.found("k"))
	s.run(3, "k", "run 3", "exec")
	require.Equal(t, []EntryID{7, 3, 5}, s.found("k"))

	s.SetCurrent(d("k"), 7, 1)
	s.LeaveClass(7, 1)
	require.Equal(t, []EntryID{3, 5, 7}, s.found("k"))
	require.Equal(t, EntryID(7), s.Current(d("k")), "it stays the current entry of the call")
	require.Zero(t, s.ClassOf(7))
	require.Zero(t, s.Find(d("run 7")))
	s.MoveLast(3)
	require.Equal(t, []EntryID{5, 7, 3}, s.found("k"))
	s.SetCurrent(d("k"), 5, 1)
	require.Equal(t, EntryID(5), s.Current(d("k")))
	s.ClearCurrent(5)
	require.Zero(t, s.Current(d("k")))
	require.NoError(t, s.verify())
}

// Of what a store gives, the entry that the digest found first comes first, and
// the others go by number, in whatever order they come, before what is posted
// since.
func TestRestoredAnswersGoByNumber(t *testing.T) {
	t.Parallel()
	for _, order := range [][]EntryID{{1, 2, 3, 4}, {4, 3, 2, 1}, {3, 1, 4, 2}} {
		s := newSmall(t)
		s.run(9, "k", "run 9", "exec")
		s.run(8, "k", "run 8", "exec")
		l := s.Load()
		for _, id := range order {
			s.PutEntry(Entry{ID: id, Value: Never})
			require.NoError(t, l.Post(id, Posting{Digest: d("k"), First: id == 3}, 1))
		}
		require.NoError(t, l.End())
		require.Equal(t, []EntryID{3, 1, 2, 4, 9, 8}, s.found("k"))
		s.MoveLast(2)
		require.Equal(t, []EntryID{3, 1, 4, 9, 8, 2}, s.found("k"))
		s.MoveLast(3)
		require.Equal(t, []EntryID{1, 4, 9, 8, 2, 3}, s.found("k"))
		require.NoError(t, s.verify())
	}
}

// A digest that only finds an entry joins nothing, and is gone with the last
// entry it finds.
func TestADigestCanFindAndSayNothing(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "y", "file", "b")
	for id := EntryID(1); id <= 2; id++ {
		s.Teach(id, &Call{Finds: []digest.Digest{d("platform")}}, 1)
	}
	require.Equal(t, []EntryID{1, 2}, s.found("platform"))
	require.False(t, s.equal("x", "y"))
	require.Zero(t, s.Find(d("platform")))
	for p := range s.Postings(1) {
		require.Equal(t, p.Digest == d("platform"), p.Loose)
	}

	// It can be a value's name too.
	s.call(3, "platform", "content", "c")
	require.Equal(t, []EntryID{1, 2, 3}, s.found("platform"))
	require.NotZero(t, s.Find(d("platform")))
	s.RemoveEntry(3, 1)
	require.Zero(t, s.Find(d("platform")))
	s.RemoveEntry(1, 1)
	s.RemoveEntry(2, 1)
	require.Empty(t, s.found("platform"))
	require.Equal(t, 0, s.Stats().Digests)
}

// A lookup says whether an entry was posted under the digest, or is only equal
// to one that was.
func TestALookupTellsAPostingFromAnEqual(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "y", "file", "b")
	s.Join(d("x"), d("y"), 1)
	exact := map[EntryID]bool{}
	for id, posted := range s.Lookup(d("y"), 1) {
		exact[id] = posted
	}
	require.Equal(t, map[EntryID]bool{2: true, 1: false}, exact)
}

// An entry of a step that hasn't run takes the run of an entry that has, once
// their inputs are found equal. The host decides, after the join has settled.
func TestAHostCanHaveACallTakeAnothersRun(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.run(1, "k a", "unrun 1", "exec", "a")
	s.run(2, "k b", "run 2", "exec", "b")
	s.run(3, "k c", "run 3", "exec", "c")
	s.call(4, "over 1", "file", "unrun 1")
	s.call(5, "over 2", "file", "run 2")
	require.Empty(t, s.TakeCollided())

	s.Join(d("a"), d("b"), 1)
	collided := s.TakeCollided()
	require.Len(t, collided, 1)
	require.ElementsMatch(t, []EntryID{1, 2}, slices.Collect(s.CallEntries(collided[0])))
	require.False(t, s.equal("unrun 1", "run 2"), "the graph itself joins no runs")

	require.Equal(t, d("unrun 1"), s.Value(1))
	s.Teach(1, &Call{Own: true, Value: d("run 2")}, 1)
	require.Equal(t, d("run 2"), s.Value(1))
	require.True(t, s.equal("unrun 1", "run 2"))
	require.True(t, s.equal("over 1", "over 2"))
	require.Empty(t, s.TakeCollided())
	require.NotZero(t, s.Made(1))
	require.NoError(t, s.verify())

	s.RemoveEntry(1, 1)
	s.RemoveEntry(2, 1)
	require.Equal(t, []EntryID{3}, s.gives("exec", "c"))
	require.NoError(t, s.verify())
}

// A pin has classes stay, and follows them as they are joined.
func TestAPinKeepsItsClasses(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	s.call(2, "y", "file", "b")
	pin := s.Pin([]digest.Digest{d("x"), d("other"), d("x")}, 1)
	require.Empty(t, s.TakeMovedPins())
	s.RemoveEntry(1, 1)
	require.NotZero(t, s.Find(d("x")))
	require.Equal(t, []Class{s.Find(d("x")), s.Find(d("other")), s.Find(d("x"))}, s.Pinned(pin, nil))

	// The class with more inputs keeps its number. Three terms take y, and the
	// pin has x twice.
	s.call(3, "over y", "dir", "y")
	s.call(4, "again over y", "link", "y")
	s.call(5, "and again", "rename", "y")
	s.Join(d("x"), d("y"), 1)
	require.Equal(t, []PinID{pin}, s.TakeMovedPins())
	require.Empty(t, s.TakeMovedPins())
	require.Equal(t, s.Find(d("y")), s.Pinned(pin, nil)[0])

	s.Unpin(pin)
	require.Zero(t, s.Find(d("other")))
	require.NotZero(t, s.Find(d("x")), "entry 2 is in its class")
	require.NoError(t, s.verify())
}

// An entry can be known by a call's key alone, before it has a value.
func TestAnEntryNeedsNoClass(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	s.PutEntry(Entry{ID: 1, Held: Never})
	require.True(t, s.Teach(1, &Call{Key: d("k"), Differs: true, Self: d("exec"), Inputs: in("a")}, 1))
	require.Equal(t, []EntryID{1}, s.found("k"))
	require.Zero(t, s.ClassOf(1))
	require.Zero(t, s.Stats().Terms)
	require.Zero(t, s.Find(d("a")))
	require.NoError(t, s.verify())
	s.run(1, "k", "run", "exec", "a")
	require.Equal(t, []EntryID{1}, s.gives("exec", "a"))
	s.RemoveEntry(1, 1)
	require.True(t, s.Empty())
	require.Equal(t, 0, s.Stats().Digests)
}

// The graph knows nothing of an entry that it doesn't have, or has no more, so a
// host that asks before it teaches puts the entry first.
func TestNothingIsKnownOfAnEntryThatIsNotThere(t *testing.T) {
	t.Parallel()
	s := newSmall(t)
	c := &Call{Key: d("k"), Self: d("self")}
	require.False(t, s.Knows(1, c, 1))
	require.False(t, s.Teach(1, c, 1))
	require.True(t, s.Empty())
	s.PutEntry(Entry{ID: 1, Value: Never})
	require.False(t, s.Knows(1, c, 1))
	require.True(t, s.Teach(1, c, 1))
	require.True(t, s.Knows(1, c, 1))
	s.RemoveEntry(1, 1)
	require.False(t, s.Knows(1, c, 1))
}

func TestTimesTheCacheHas(t *testing.T) {
	t.Parallel()
	for unix, want := range map[int64]Till{0: Never, -5: Past, 1: Past, 2: 2, 1793430000: 1793430000, 1 << 40: Never - 1, 1<<63 - 1: Never - 1} {
		require.Equal(t, want, TillUnix(unix), "%d", unix)
	}
	s := newSmall(t)
	s.call(1, "x", "file", "a")
	for _, tc := range []struct {
		value, held Till
		live        bool
	}{
		{None, None, false}, {Past, Past, false}, {Never, None, true}, {None, Never, true}, {1000, None, false}, {1001, None, true},
	} {
		s.PutEntry(Entry{ID: 1, Value: tc.value, Held: tc.held})
		require.Equal(t, tc.live, s.live(s.classRoot(s.ClassOf(1)), 1000))
	}
}

// Any number of readers can read at once.
func TestReadersReadTogether(t *testing.T) {
	t.Parallel()
	o := newOps(t, 7, 40)
	for range 500 {
		o.step()
	}
	calls := make([]*Call, 200)
	for i := range calls {
		calls[i] = o.call()
	}
	var readers sync.WaitGroup
	for r := range 8 {
		readers.Go(func() {
			for i, c := range calls {
				now := o.now + int64(i+r)
				for _, digest := range o.digests {
					for range o.g.Lookup(digest, now) {
						o.g.Find(digest)
					}
				}
				inputs := make([]digest.Digest, len(c.Inputs))
				for i, input := range c.Inputs {
					inputs[i] = input.Digest
				}
				o.g.Term(c.Self, inputs, now)
				o.g.Knows(EntryID(1+i%int(o.next)), c, now)
			}
		})
	}
	readers.Wait()
	require.NoError(t, o.g.verify())
}

// A join costs what the class that fewer terms take has, however many take the
// other: the terms of that one keep their keys.
func TestAJoinRekeysTheFewerTerms(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{{"many", "few"}, {"few", "many"}} {
		s := newSmall(t)
		for i := range 200 {
			s.call(EntryID(1+i), fmt.Sprint("out ", i), fmt.Sprint("self ", i), "many")
		}
		s.call(201, "another out", "another self", "few")
		few := slices.Collect(s.InputOf(s.Find(d("few"))))
		require.Len(t, few, 1)
		s.BeginSave()
		require.True(t, s.Join(d(pair[0]), d(pair[1]), 1))
		require.Equal(t, few, slices.Compact(s.TakeChanges().Terms))
		s.EndSave(false)
		require.Len(t, slices.Collect(s.InputOf(s.Find(d("many")))), 201)
	}
}
