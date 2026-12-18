package dagql

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

// joinTestCache is a blob-backed cache's change marks over classes made by
// hand, joined as mergeEqClassesNoRepairLocked joins them: entries in one
// class or two, each storing a part, uploading one, marking one absent, or
// holding none.
type joinTestCache struct {
	*Cache
	next sharedResultID
}

func newJoinTestCache() *joinTestCache {
	return &joinTestCache{Cache: &Cache{
		resultsByID:           map[sharedResultID]*sharedResult{},
		resultOutputEqClasses: idSetIndex[sharedResultID, eqClassID]{},
		outputEqClassResults:  idSetIndex[eqClassID, sharedResultID]{},
		egraphParents:         []eqClassID{0},
		egraphRanks:           []uint8{0},
		egraphUses:            []uint32{0},
		changes:               &changeMarks{},
		uploads:               map[sharedResultID]map[string]int{},
	}}
}

// class adds an empty class and returns its id.
func (c *joinTestCache) class() eqClassID {
	class := eqClassID(len(c.egraphParents))
	c.egraphParents = append(c.egraphParents, class)
	c.egraphRanks = append(c.egraphRanks, 0)
	c.egraphUses = append(c.egraphUses, 0)
	return class
}

// entry adds an entry to classes, holding what holds says: "stores",
// "uploads", "absent" or nothing.
func (c *joinTestCache) entry(holds string, classes ...eqClassID) sharedResultID {
	c.next++
	id := c.next
	res := &sharedResult{id: id}
	switch holds {
	case "stores":
		res.storedParts = storedPartList{{key: "part"}}
	case "uploads":
		c.uploads[id] = map[string]int{"part": 1}
	case "absent":
		res.partFacts = &partFacts{declared: []declaredPart{{key: "part", state: "absent"}}}
	}
	c.resultsByID[id] = res
	for _, class := range classes {
		c.outputEqClassResults.Insert(class, id)
		c.resultOutputEqClasses.Insert(id, class)
		c.useEqClassLocked(class)
	}
	return id
}

// join joins the classes rooted at ra and rb, ra surviving, as
// mergeEqClassesNoRepairLocked does: the join's marks, the union and its
// uses, rb's entries moved to ra, and rb noted as ended, for the
// collector to free (freeEndedEqClassesLocked). It returns the entries the
// join named.
func (c *joinTestCache) join(ra, rb eqClassID) []sharedResultID {
	dst, src := c.outputEqClassResults.Members(ra), c.outputEqClassResults.Members(rb)
	before := len(c.changes.entries)
	c.markJoinLocked(src, dst, ra)
	named := append([]sharedResultID(nil), c.changes.entries[before:]...)
	c.egraphParents[rb] = ra
	c.joinEqClassUsesLocked(ra, rb)
	for id := range src.All() {
		if c.resultOutputEqClasses.Rename(id, rb, ra) {
			c.unuseEqClassLocked(ra)
		}
	}
	c.outputEqClassResults.Move(rb, ra)
	c.endedEqClasses = append(c.endedEqClasses, rb)
	return named
}

// leave takes the entry out of its classes and the cache, as a collection
// does (markLeavingLocked).
func (c *joinTestCache) leave(id sharedResultID) {
	c.markLeavingLocked(id)
	for class := range c.resultOutputEqClasses.All(id) {
		c.outputEqClassResults.Remove(c.eqClassRootLocked(class), id)
		c.unuseEqClassLocked(class)
	}
	c.resultOutputEqClasses.Delete(id)
	delete(c.resultsByID, id)
	delete(c.uploads, id)
}

// A join stamps the entries of the class it joined, and no other class's: a
// lender of the smaller side that is also in a third class gives that
// class's other entries nothing new to borrow, so they stay current. The
// larger side's entries, which can borrow the lender's part now, are
// stamped.
func TestClassJoinStampsOnlyTheClassItJoined(t *testing.T) {
	t.Parallel()
	c := newJoinTestCache()
	small, large, third := c.class(), c.class(), c.class()
	lender := c.entry("stores", small, third)
	bystander := c.entry("", third)
	var borrowers []sharedResultID
	for range 5 {
		borrowers = append(borrowers, c.entry("", large))
	}
	start := c.writes
	c.join(small, large)
	var change RemoteChange
	c.takeChangesLocked(&change)
	for _, id := range borrowers {
		require.Greater(t, c.resultsByID[id].changedAt, start, "entry %d can borrow the lender's part now", id)
	}
	require.Greater(t, c.resultsByID[lender].changedAt, start, "the lender joined a class")
	require.LessOrEqual(t, c.resultsByID[bystander].changedAt, start, "the third class gained nothing to borrow")
}

// A join that brings a stored part stamps the class it joined, also when a
// later join of the same write joins that class away and a collection frees
// its number before the marks are applied: the class's entries, under
// another root by then, still gained a part to borrow. Here J1 joins a
// lender's class and a class of borrowers, the lender's surviving; J2 joins
// that class into a third, whose side stores nothing; the collection frees
// the lender's class; the borrowers are stamped all the same.
func TestClassJoinStampsTheClassItJoinedThroughALaterJoinAndACollection(t *testing.T) {
	t.Parallel()
	c := newJoinTestCache()
	lenders, borrowers, third := c.class(), c.class(), c.class()
	c.entry("stores", lenders)
	var borrowing []sharedResultID
	for range 5 {
		borrowing = append(borrowing, c.entry("", borrowers))
	}
	c.entry("", third)
	start := c.writes
	c.join(lenders, borrowers)
	c.join(third, lenders)
	c.freeEndedEqClassesLocked()
	require.NoError(t, c.verifyEqClassSlotsLocked())
	var change RemoteChange
	c.takeChangesLocked(&change)
	for _, id := range borrowing {
		require.Greater(t, c.resultsByID[id].changedAt, start, "entry %d can borrow the lender's part now", id)
	}
}

// A join of two classes neither of which holds a part changes no entry's
// part answers and nothing an entry's bundle borrows: two lone entries' classes
// joined, as rows that teach two results one content join them, leave
// neither entry named for readers nor stamped. A reader that read either
// again would find it as it was.
func TestClassJoinOfClassesThatHoldNothingMarksNothing(t *testing.T) {
	t.Parallel()
	c := newJoinTestCache()
	a, b := c.class(), c.class()
	x, y := c.entry("", a), c.entry("", b)
	start := c.writes
	require.Empty(t, c.join(a, b), "the join names neither entry")
	var change RemoteChange
	c.takeChangesLocked(&change)
	require.Empty(t, change.Entries, "the write names neither entry")
	require.LessOrEqual(t, c.resultsByID[x].changedAt, start, "x gained nothing to borrow")
	require.LessOrEqual(t, c.resultsByID[y].changedAt, start, "y gained nothing to borrow")
}

// strongest is the highest state in which an entry of side holds the part
// the test entries hold, as a rank: 3 stored, 2 marked absent, 1 uploading, 0
// none (PartAvailabilityState.rank).
func (c *joinTestCache) strongest(side idMembers[sharedResultID]) int {
	best := 0
	for id := range side.All() {
		res := c.resultsByID[id]
		rank := 0
		switch {
		case len(res.storedParts) > 0:
			rank = PartStored.rank()
		case res.marksAbsentLocked(func(k string) bool { return k == "part" }):
			rank = PartAbsent.rank()
		case c.uploads[id]["part"] > 0:
			rank = PartUploading.rank()
		}
		if rank > best {
			best = rank
		}
	}
	return best
}

// lends reports whether an entry of side stores a part.
func (c *joinTestCache) lends(side idMembers[sharedResultID]) bool {
	for id := range side.All() {
		if len(c.resultsByID[id].storedParts) > 0 {
			return true
		}
	}
	return false
}

// checkedJoin joins the classes rooted at ra and rb, requires the join to
// name every entry the exact rule names, which is every entry of a side where
// the other side holds the part in a higher state than any entry of it does,
// and adds those to wantNamed and the entries the rule stamps to wantStamped. It returns how many entries the
// rule named and how many the join named.
func (c *joinTestCache) checkedJoin(t *testing.T, seed uint64, ra, rb eqClassID, wantNamed, wantStamped map[sharedResultID]bool) (exact, named int) {
	t.Helper()
	dst, src := c.outputEqClassResults.Members(ra), c.outputEqClassResults.Members(rb)
	joinNames := map[sharedResultID]bool{}
	for _, side := range []struct{ names, other idMembers[sharedResultID] }{{dst, src}, {src, dst}} {
		raised, otherLends := c.strongest(side.other) > c.strongest(side.names), c.lends(side.other)
		for id := range side.names.All() {
			if raised {
				joinNames[id] = true
				wantNamed[id] = true
			}
			if otherLends {
				wantStamped[id] = true
			}
		}
	}
	got := c.join(ra, rb)
	gotNamed := map[sharedResultID]bool{}
	for _, id := range got {
		gotNamed[id] = true
	}
	for id := range joinNames {
		require.True(t, gotNamed[id], "seed %d: entry %d's answer was raised by a join, and the join doesn't name it", seed, id)
	}
	return len(joinNames), len(got)
}

// A join of two classes marks, for readers and for the stamps of the bundles
// that borrow from the class, at least what each side gains from the other
// (markJoinLocked): by the exact rule, a side's entries are named when the
// other side holds a part in a higher state than any of them does, by storing
// one, marking one absent or uploading one, and stamped when the other side
// stores one. Over random classes of entries, some in two classes, and random
// writes, joins, parts stored and dropped, entries leaving, collections
// freeing the classes that ended and holds ending, every entry the exact rule
// names at a join is named by that join and in the change the write hands
// back, and every entry it stamps has a stamp past the hold's start as soon
// as the hold ends, unless it has left since.
func TestClassJoinMarksWhatEachSideGains(t *testing.T) {
	t.Parallel()
	var exact, named int
	for seed := range uint64(300) {
		e, n := checkClassJoinMarks(t, seed)
		exact += e
		named += n
	}
	t.Logf("joins named %d entries where the exact rule names %d", named, exact)
}

// checkClassJoinMarks runs one seed's writes, and returns how many entries
// the exact rule named at its joins, and how many the joins named.
func checkClassJoinMarks(t *testing.T, seed uint64) (exact, named int) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed))
	c := newJoinTestCache()
	holdings := []string{"stores", "uploads", "absent", "", "", ""}
	var classes []eqClassID
	for range 2 + rng.IntN(7) {
		class := c.class()
		classes = append(classes, class)
		size := 1 + rng.IntN(4)
		if rng.IntN(3) == 0 {
			size = 1 + rng.IntN(80)
		}
		for range size {
			c.entry(holdings[rng.IntN(len(holdings))], class)
		}
	}
	// Some entries are in two classes.
	for range rng.IntN(4) {
		a, b := classes[rng.IntN(len(classes))], classes[rng.IntN(len(classes))]
		if a != b {
			c.entry(holdings[rng.IntN(len(holdings))], a, b)
		}
	}
	live := func() []eqClassID {
		var out []eqClassID
		for _, class := range classes {
			if c.egraphParents[class] == class && c.outputEqClassResults.Size(class) > 0 {
				out = append(out, class)
			}
		}
		return out
	}
	entries := func() []sharedResultID {
		var out []sharedResultID
		for id := sharedResultID(1); id <= c.next; id++ {
			if c.resultsByID[id] != nil {
				out = append(out, id)
			}
		}
		return out
	}
	for range 3 + rng.IntN(4) {
		start := c.writes
		wantStamped := map[sharedResultID]bool{}
		// wantNamed are the entries the write's joins must name, in the
		// change it hands back as in each join's own names.
		wantNamed := map[sharedResultID]bool{}
		// checkStamps requires, as a hold of the write ends, every entry a
		// join of the write must stamp to be stamped.
		checkStamps := func() {
			for id := range wantStamped {
				if res := c.resultsByID[id]; res != nil {
					require.Greater(t, res.changedAt, start, "seed %d: entry %d gained a part to borrow in a join, and isn't stamped", seed, id)
				}
			}
		}
		for range 1 + rng.IntN(6) {
			switch op := rng.IntN(20); {
			case op < 11:
				roots := live()
				if len(roots) < 2 {
					continue
				}
				i := rng.IntN(len(roots))
				j := (i + 1 + rng.IntN(len(roots)-1)) % len(roots)
				e, n := c.checkedJoin(t, seed, roots[i], roots[j], wantNamed, wantStamped)
				exact += e
				named += n
			case op < 14:
				ids := entries()
				id := ids[rng.IntN(len(ids))]
				res := c.resultsByID[id]
				if len(res.storedParts) == 0 {
					res.storedParts = storedPartList{{key: "part"}}
					c.markEntryClassLocked(id, StampPartStored)
				} else {
					c.markEntryClassLocked(id, StampPartDropped)
					res.storedParts = nil
				}
			case op < 17:
				ids := entries()
				if len(ids) < 2 {
					continue
				}
				c.leave(ids[rng.IntN(len(ids))])
			case op < 19:
				// A collection frees the classes that ended, as it does
				// before the write hands its marks back.
				c.freeEndedEqClassesLocked()
				require.NoError(t, c.verifyEqClassSlotsLocked(), "seed %d", seed)
			default:
				// A hold of the write ends: its stamps apply, its marks stay.
				// Joins after it must stamp again, past it.
				c.stampPendingLocked()
				checkStamps()
				start, wantStamped = c.writes, map[sharedResultID]bool{}
			}
		}
		var change RemoteChange
		c.takeChangesLocked(&change)
		checkStamps()
		handed := map[uint64]bool{}
		for _, id := range change.Entries {
			handed[id] = true
		}
		for id := range wantNamed {
			if c.resultsByID[id] != nil {
				require.True(t, handed[uint64(id)], "seed %d: entry %d's answer was raised by a join, and the change handed back doesn't name it", seed, id)
			}
		}
	}
	return exact, named
}
