package dagql

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// namingCache is a blob-backed cache's class marks over classes made by hand
// (joinTestCache), with a clock the test moves and the writes that name for a
// part: each is the shape of a write of the cache, a snapshot of what the entry
// holds before it changes, the change, its class mark, and the comparison
// after (holderChangedLocked), and none hands its marks back until the test
// does, as a write does at its end.
type namingCache struct {
	*joinTestCache
	now int64
}

func newNamingCache() *namingCache {
	c := &namingCache{joinTestCache: newJoinTestCache(), now: 1000}
	c.blobBacked = true
	c.clock = func() time.Time { return time.Unix(c.now, 0) }
	return c
}

// namingKey is the key of the part named name.
func namingKey(name string) string {
	key, err := partAddressKey(PersistedPartAddress{Part: PartKey(name)})
	if err != nil {
		panic(err)
	}
	return key
}

func namingAddress(name string) PersistedPartAddress {
	return PersistedPartAddress{Part: PartKey(name)}
}

// store stores the part name on the entry, as setStoredPartLocked does.
func (c *namingCache) store(id sharedResultID, name string) {
	res := c.resultsByID[id]
	before := c.holderBeforeLocked(res)
	res.storedParts = res.storedParts.with(namingKey(name), storedPart{})
	c.markEntryClassLocked(id, StampPartStored)
	c.holderChangedLocked(res, before)
}

// drop takes the entry's stored part name, as dropStoredParts does.
func (c *namingCache) drop(id sharedResultID, name string) {
	res := c.resultsByID[id]
	before := c.holderBeforeLocked(res)
	var kept storedPartList
	for _, part := range res.storedParts {
		if part.key != namingKey(name) {
			kept = append(kept, part)
		}
	}
	res.storedParts = kept
	c.markEntryClassLocked(id, StampPartDropped)
	c.holderChangedLocked(res, before)
}

// mark makes the entry's record mark the part name absent, as installing a
// record does; unmark takes it back, as failing the record does.
func (c *namingCache) mark(id sharedResultID, name string) {
	res := c.resultsByID[id]
	before := c.holderBeforeLocked(res)
	facts := &partFacts{}
	if res.partFacts != nil {
		facts.declared = slices.Clone(res.partFacts.declared)
	}
	facts.declared = append(facts.declared, declaredPart{key: namingKey(name), state: "absent"})
	res.partFacts = facts
	c.markEntryClassLocked(id, StampMergeInstall)
	c.holderChangedLocked(res, before)
}

func (c *namingCache) unmark(id sharedResultID, name string) {
	res := c.resultsByID[id]
	before := c.holderBeforeLocked(res)
	if res.partFacts != nil {
		var kept []declaredPart
		for _, part := range res.partFacts.declared {
			if part.key != namingKey(name) {
				kept = append(kept, part)
			}
		}
		res.partFacts = &partFacts{declared: kept}
	}
	c.markEntryClassLocked(id, StampMergeFailed)
	c.holderChangedLocked(res, before)
}

// expire gives the entry the expiry at (0: never), as a write of its expiry
// does.
func (c *namingCache) expire(id sharedResultID, at int64) {
	c.setExpiryLocked(c.resultsByID[id], at)
	c.markEntryClassLocked(id, StampMergeExpiry)
}

// empty takes everything an entry holds, as a prune of its value does.
func (c *namingCache) empty(id sharedResultID) {
	res := c.resultsByID[id]
	before := c.holderBeforeLocked(res)
	c.markEntryClassLocked(id, StampPruned)
	res.storedParts = nil
	res.partFacts = nil
	res.expiresAtUnix = 0
	c.holderChangedLocked(res, before)
}

// insert puts the entry in the class, as addResultOutputEqClassLocked does for
// an entry that is already in the cache.
func (c *namingCache) insert(id sharedResultID, class eqClassID) {
	c.addResultOutputEqClassLocked(id, class)
}

// startUpload starts an upload of the part name for the entry, through the
// cache's own start, and returns the entries its change names.
func (c *namingCache) startUpload(id sharedResultID, name string) map[sharedResultID]bool {
	out, change := c.StartPartUploads([]PartStartQuery{{PartQuery: PartQuery{Number: uint64(id), Address: namingAddress(name)}}}, c.now)
	if !out[0].Started {
		return nil
	}
	return namedSet(change)
}

// endUpload ends the entry's upload of the part name and returns the entries
// the end names.
func (c *namingCache) endUpload(id sharedResultID, name string) map[sharedResultID]bool {
	change, err := c.EndPartUploads([]PartUpload{{Number: uint64(id), Address: namingAddress(name)}})
	if err != nil {
		panic(err)
	}
	return namedSet(change)
}

// handBack hands back the marks of the writes since the last, as the end of a
// write does, and returns the entries they name.
func (c *namingCache) handBack() map[sharedResultID]bool {
	var change RemoteChange
	c.takeChangesLocked(&change)
	return namedSet(change)
}

func namedSet(change RemoteChange) map[sharedResultID]bool {
	named := map[sharedResultID]bool{}
	for _, number := range change.Entries {
		named[sharedResultID(number)] = true
	}
	return named
}

func namedIDs(ids ...sharedResultID) map[sharedResultID]bool {
	set := map[sharedResultID]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// namingHolders is a class of three entries: h1 stores the part a until 1100,
// h2 stores it until 1200, and m holds nothing; the cache's clock is 1000.
func namingHolders(t *testing.T) (c *namingCache, k eqClassID, h1, h2, m sharedResultID) {
	t.Helper()
	c = newNamingCache()
	k = c.class()
	h1, h2, m = c.entry("", k), c.entry("", k), c.entry("", k)
	c.store(h1, "a")
	c.expire(h1, 1100)
	c.store(h2, "a")
	c.expire(h2, 1200)
	c.handBack()
	return c, k, h1, h2, m
}

// A write that takes a holder of a part from a class names its class mates
// only if no member that remains holds the part as well and as long. Here h1
// and h2 store the part, h1 until 1100 and h2 until 1200: the entries a
// reader kept the answer of, stored until 1200, stand when h1 goes, and not
// when h2 does.
func TestNamingARemovalNamesTheClassOnlyWhereNoRemainingHolderLastsAsLong(t *testing.T) {
	t.Parallel()
	t.Run("the earlier holder goes: the later one stands in for it", func(t *testing.T) {
		t.Parallel()
		c, _, h1, _, _ := namingHolders(t)
		c.drop(h1, "a")
		require.Equal(t, namedIDs(h1), c.handBack(), "its own answer alone")
	})
	t.Run("the later holder goes: the earlier one ends sooner", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.drop(h2, "a")
		require.Equal(t, namedIDs(h1, h2, m), c.handBack())
	})
	t.Run("both go in one write: neither stands in for the other", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.drop(h1, "a")
		c.drop(h2, "a")
		require.Equal(t, namedIDs(h1, h2, m), c.handBack())
	})
	t.Run("a hold of another write between the two drops of a prune", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.drop(h1, "a")
		require.Equal(t, namedIDs(h1), c.handBack(), "another write hands back h1's drop while h2 still holds")
		c.drop(h2, "a")
		require.Equal(t, namedIDs(h1, h2, m), c.handBack(), "h2's drop, handed back with no holder left, names the class")
	})
	t.Run("a part dropped and stored again before the hand-back", func(t *testing.T) {
		t.Parallel()
		c, _, h1, _, _ := namingHolders(t)
		c.drop(h1, "a")
		c.store(h1, "a")
		require.Equal(t, namedIDs(h1), c.handBack())
	})
	t.Run("an expiry made shorter than another holder's", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.expire(h2, 1050)
		require.Equal(t, namedIDs(h1, h2, m), c.handBack(), "the class's last holder now ends at 1100, not 1200")
	})
	t.Run("an expiry made shorter than the other holder's end", func(t *testing.T) {
		t.Parallel()
		c, _, h1, _, _ := namingHolders(t)
		c.expire(h1, 1050)
		require.Equal(t, namedIDs(h1), c.handBack(), "h2 still holds until 1200")
	})
	t.Run("an expiry made longer", func(t *testing.T) {
		t.Parallel()
		c, _, _, h2, _ := namingHolders(t)
		c.expire(h2, 0)
		require.Equal(t, namedIDs(h2), c.handBack(), "a reader that kept 1200 asks at 1200 and finds none")
	})
	t.Run("a stored part gone where a mate marks it absent", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		h, a, m := c.entry("", k), c.entry("", k), c.entry("", k)
		c.store(h, "a")
		c.mark(a, "a")
		c.handBack()
		c.drop(h, "a")
		require.Equal(t, namedIDs(h, a, m), c.handBack(), "stored answers turn to absent")
	})
	t.Run("an absent mark gone where a mate stores the part", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		h, a := c.entry("", k), c.entry("", k)
		c.store(h, "a")
		c.mark(a, "a")
		c.handBack()
		c.unmark(a, "a")
		require.Equal(t, namedIDs(a), c.handBack(), "stored stands over absent")
	})
	t.Run("an entry that leaves", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.leave(h1)
		require.Equal(t, namedIDs(h1), c.handBack(), "h2 holds the part as long")
		c.leave(h2)
		require.Equal(t, namedIDs(h2, m), c.handBack(), "nobody does")
	})
	t.Run("a value emptied", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.empty(h2)
		require.Equal(t, namedIDs(h1, h2, m), c.handBack())
	})
}

// A write that gives an entry a part names its class mates only if no other
// member held the part in that state or higher: the reader's kept answer for
// them stands otherwise, and a longer end is found when it asks again.
func TestNamingAnAdditionNamesTheClassOnlyWhereNoMemberHoldsItAsWell(t *testing.T) {
	t.Parallel()
	t.Run("a holder joins holders of the same state", func(t *testing.T) {
		t.Parallel()
		c, _, _, _, m := namingHolders(t)
		c.store(m, "a")
		require.Equal(t, namedIDs(m), c.handBack())
	})
	t.Run("an absent mark joins a stored copy", func(t *testing.T) {
		t.Parallel()
		c, _, _, _, m := namingHolders(t)
		c.mark(m, "a")
		require.Equal(t, namedIDs(m), c.handBack())
	})
	t.Run("a stored copy joins an absent mark", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		a, m := c.entry("", k), c.entry("", k)
		c.mark(a, "a")
		c.handBack()
		c.store(m, "a")
		require.Equal(t, namedIDs(a, m), c.handBack(), "absent answers turn to stored")
	})
	t.Run("the first holder of a part", func(t *testing.T) {
		t.Parallel()
		c, _, h1, h2, m := namingHolders(t)
		c.store(m, "b")
		require.Equal(t, namedIDs(h1, h2, m), c.handBack(), "every member's answer for b turns from unavailable")
	})
	t.Run("two holders of a part nobody held, in one write", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y, z := c.entry("", k), c.entry("", k), c.entry("", k)
		c.store(x, "a")
		c.store(y, "a")
		require.Equal(t, namedIDs(x, y, z), c.handBack(), "the first names the class, and the second is settled by it")
	})
	t.Run("an expired holder that comes back", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		h, m := c.entry("", k), c.entry("", k)
		c.store(h, "a")
		c.expire(h, 900)
		c.handBack()
		c.expire(h, 0)
		require.Equal(t, namedIDs(h, m), c.handBack(), "m answered unavailable while h had expired")
	})
	t.Run("an entry that holds the part enters the class", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		a, b := c.entry("", k), c.entry("", k)
		x := c.entry("", c.class())
		c.store(x, "a")
		c.handBack()
		c.insert(x, k)
		require.Equal(t, namedIDs(x, a, b), c.handBack())
	})
	t.Run("an entry that holds the part enters a class that holds it", func(t *testing.T) {
		t.Parallel()
		c, k, _, _, _ := namingHolders(t)
		x := c.entry("", c.class())
		c.store(x, "a")
		c.handBack()
		c.insert(x, k)
		require.Equal(t, namedIDs(x), c.handBack())
	})
}

// absentMates is a class of three entries whose records mark the part a
// absent, each expired by the cache's clock: each answers absent for itself,
// from its own mark, whether it has expired or not (heldPartLocked), and none
// holds the part for its class mates (memberHoldsLocked), which count a member
// only while it has not expired.
func absentMates(t *testing.T) (c *namingCache, k eqClassID, mates []sharedResultID) {
	t.Helper()
	c = newNamingCache()
	k = c.class()
	for range 3 {
		id := c.entry("", k)
		c.mark(id, "a")
		c.expire(id, 900)
		mates = append(mates, id)
	}
	c.handBack()
	return c, k, mates
}

// A class a write names for an addition names only the members whose own
// answer for the part, what they answer from their own copy and their own
// record's mark alone, is below the state it added: a holder added to the
// class can't take the answer of a member that holds the part itself below
// that. Here the members mark the part absent in their records and have
// expired, so none counts for another, and the class is named while the
// write adds a holder, though each answers absent whoever is added.
func TestNamingAnAdditionNamesOnlyTheMembersWhoseOwnAnswerIsBelowIt(t *testing.T) {
	t.Parallel()
	t.Run("an absent mark joins members that mark the part absent themselves", func(t *testing.T) {
		t.Parallel()
		c, k, _ := absentMates(t)
		x := c.entry("", k)
		c.mark(x, "a")
		require.Equal(t, namedIDs(x), c.handBack(), "every member answers absent from its own record")
	})
	t.Run("a stored copy joins members that mark the part absent themselves", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		x := c.entry("", k)
		c.store(x, "a")
		require.Equal(t, namedIDs(append(mates, x)...), c.handBack(), "their answers turn from absent to stored")
	})
	t.Run("an absent mark joins members whose own copy has expired", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		var mates []sharedResultID
		for range 3 {
			id := c.entry("", k)
			c.store(id, "a")
			c.expire(id, 900)
			mates = append(mates, id)
		}
		c.handBack()
		x := c.entry("", k)
		c.mark(x, "a")
		require.Equal(t, namedIDs(append(mates, x)...), c.handBack(), "an expired copy answers nothing, for its entry too")
	})
	t.Run("an absent mark joins a member that holds nothing", func(t *testing.T) {
		t.Parallel()
		c, k, _ := absentMates(t)
		bare := c.entry("", k)
		c.handBack()
		x := c.entry("", k)
		c.mark(x, "a")
		require.Equal(t, namedIDs(x, bare), c.handBack(), "the one that holds nothing answers unavailable until now")
	})
	t.Run("two parts added, the members at the state for one of them", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		x := c.entry("", k)
		c.mark(x, "a")
		c.mark(x, "b")
		require.Equal(t, namedIDs(append(mates, x)...), c.handBack(), "none of them answers b")
	})
	t.Run("a removal in the same write names the class whole", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		h := c.entry("", k)
		c.store(h, "b")
		c.expire(h, 1100)
		c.handBack()
		x := c.entry("", k)
		c.mark(x, "a")
		c.drop(h, "b")
		require.Equal(t, namedIDs(append(mates, x, h)...), c.handBack(), "the members' answer for b turns to unavailable")
	})
}

// A class named for an addition while it was small, which then joins a class of
// hundreds in the same write, names the members of the larger whose own
// answers the addition can change, and not the others: the name goes with the
// class to the root it joined (rootLedgerClassesLocked), and the larger class's
// members hold the part already. A merge does just this: it gives an entry its
// record, then its identity, which joins the entry's class to the class of
// the content it has.
func TestNamingAnAdditionToASmallClassThatJoinsAClassOfHundredsNamesOnlyTheNewEntry(t *testing.T) {
	t.Parallel()
	for _, collected := range []bool{false, true} {
		t.Run(map[bool]string{false: "joined at the hand-back", true: "joined by the collection"}[collected], func(t *testing.T) {
			t.Parallel()
			c := newNamingCache()
			large, small := c.class(), c.class()
			var mates []sharedResultID
			for range 300 {
				id := c.entry("", large)
				c.mark(id, "a")
				mates = append(mates, id)
			}
			s := c.entry("", small)
			c.handBack()
			c.mark(s, "a")
			c.join(large, small)
			if collected {
				c.freeEndedEqClassesLocked()
			}
			named := c.handBack()
			require.True(t, named[s])
			for _, id := range mates {
				require.False(t, named[id], "entry %d marks the part absent itself, and holds it for the class", id)
			}
		})
	}
}

// Two classes that join: the larger one's entries are named only for a part
// the smaller one holds in a state they don't.
func TestNamingAJoinNamesTheLargerSideOnlyWhereItGainsAState(t *testing.T) {
	t.Parallel()
	join := func(t *testing.T, big, small string) (map[sharedResultID]bool, []sharedResultID) {
		t.Helper()
		c := newNamingCache()
		k1, k2 := c.class(), c.class()
		var larger []sharedResultID
		for range 3 {
			id := c.entry("", k1)
			larger = append(larger, id)
			switch big {
			case "stores":
				c.store(id, "a")
			case "absent":
				c.mark(id, "a")
			}
		}
		r := c.entry("", k2)
		switch small {
		case "stores":
			c.store(r, "a")
		case "absent":
			c.mark(r, "a")
		}
		c.handBack()
		c.join(k1, k2)
		return c.handBack(), larger
	}
	t.Run("the smaller side holds what the larger holds", func(t *testing.T) {
		t.Parallel()
		named, larger := join(t, "stores", "stores")
		for _, id := range larger {
			require.False(t, named[id], "entry %d", id)
		}
	})
	t.Run("the smaller side holds a lower state", func(t *testing.T) {
		t.Parallel()
		named, larger := join(t, "stores", "absent")
		for _, id := range larger {
			require.False(t, named[id], "entry %d", id)
		}
	})
	t.Run("the smaller side holds a higher state", func(t *testing.T) {
		t.Parallel()
		named, larger := join(t, "absent", "stores")
		for _, id := range larger {
			require.True(t, named[id], "entry %d", id)
		}
	})
	t.Run("the smaller side holds a part the larger doesn't", func(t *testing.T) {
		t.Parallel()
		named, larger := join(t, "", "stores")
		for _, id := range larger {
			require.True(t, named[id], "entry %d", id)
		}
	})
	t.Run("the smaller side holds nothing", func(t *testing.T) {
		t.Parallel()
		named, larger := join(t, "stores", "")
		for _, id := range larger {
			require.False(t, named[id], "entry %d", id)
		}
	})
}

// A join of a new entry into a class whose members mark the part absent in their
// own records, and have expired, names the new side and not those members: the
// rule that finds a holder counts a member only while it has not expired, so it
// finds none and the join raises the part for the larger side, yet each member
// answers absent from its own mark whoever joins its class. A part the new entry
// stores does raise their answers, and names them.
func TestNamingAJoinNamesOnlyTheLargerMembersWhoseOwnAnswerIsBelowWhatItRaises(t *testing.T) {
	t.Parallel()
	t.Run("a new entry that marks the part absent joins members that mark it absent themselves", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		small := c.class()
		x := c.entry("", small)
		c.mark(x, "a")
		c.handBack()
		c.join(k, small)
		named := c.handBack()
		for _, id := range mates {
			require.False(t, named[id], "entry %d answers absent from its own mark, whoever joins its class", id)
		}
	})
	t.Run("a new entry that stores the part joins members that mark it absent themselves", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		small := c.class()
		x := c.entry("", small)
		c.store(x, "a")
		c.handBack()
		c.join(k, small)
		require.Equal(t, namedIDs(append(mates, x)...), c.handBack(), "their answers turn from absent to stored")
	})
	t.Run("a new entry that marks the part absent joins members that hold nothing", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		bare := []sharedResultID{c.entry("", k), c.entry("", k)}
		small := c.class()
		x := c.entry("", small)
		c.mark(x, "a")
		c.handBack()
		c.join(k, small)
		named := c.handBack()
		for _, id := range bare {
			require.True(t, named[id], "entry %d answers unavailable until the join", id)
		}
	})
}

// An upload counts for its class as a holder that has no end, below a stored
// copy or an absent mark: its start changes an answer only where no member
// holds the part either way, and its end only where no member does and no
// other upload of it is in progress.
func TestNamingAnUploadNamesTheClassOnlyWhereItChangesTheAnswer(t *testing.T) {
	t.Parallel()
	t.Run("a start in a class that holds nothing", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		require.Equal(t, namedIDs(x, y), c.startUpload(x, "a"))
	})
	t.Run("a start in a class where a mate stores the part", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.store(y, "a")
		c.handBack()
		require.Empty(t, c.startUpload(x, "a"))
	})
	t.Run("a start in a class where a mate marks the part absent", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.mark(y, "a")
		c.handBack()
		require.Empty(t, c.startUpload(x, "a"))
	})
	t.Run("a start by the entry whose own mark has expired", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.mark(x, "a")
		c.expire(x, 900)
		c.handBack()
		require.Equal(t, namedIDs(x, y), c.startUpload(x, "a"), "x answers absent for itself, its mate unavailable")
	})
	t.Run("a start in a class whose members mark the part absent themselves and have expired", func(t *testing.T) {
		t.Parallel()
		c, k, mates := absentMates(t)
		x := c.entry("", k)
		c.handBack()
		require.Equal(t, namedIDs(x), c.startUpload(x, "a"), "each member answers absent from its own mark, and x answers unavailable")
		for _, id := range mates {
			av, err := c.availablePartLocked(uint64(id), namingKey("a"), c.now)
			require.NoError(t, err)
			require.Equal(t, PartAbsent, av.State, "entry %d answers absent still", id)
		}
	})
	t.Run("a start in a class with a member that holds nothing", func(t *testing.T) {
		t.Parallel()
		c, k, _ := absentMates(t)
		x, bare := c.entry("", k), c.entry("", k)
		c.handBack()
		require.Equal(t, namedIDs(x, bare), c.startUpload(x, "a"), "the member that holds nothing answers unavailable until the start")
	})
	t.Run("a start judged at the cache's clock, not the caller's earlier moment", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y, z := c.entry("", k), c.entry("", k), c.entry("", k)
		c.mark(y, "a")
		c.expire(y, 1010)
		c.handBack()
		// The caller took 1009 when y's mark still answered; the start is made
		// at 1010, when the class holds nothing and z answers unavailable.
		c.now = 1010
		out, change := c.StartPartUploads([]PartStartQuery{{PartQuery: PartQuery{Number: uint64(x), Address: namingAddress("a")}}}, 1009)
		require.True(t, out[0].Started, "the answer at 1009 is absent, which allows the start")
		require.Equal(t, namedIDs(x, z), namedSet(change), "the start changes z's answer at 1010, and not y's, which its own mark keeps absent")
		av, err := c.availablePartLocked(uint64(z), namingKey("a"), 1010)
		require.NoError(t, err)
		require.Equal(t, PartUploading, av.State)
	})
	t.Run("an end in a class that holds nothing", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.startUpload(x, "a")
		require.Equal(t, namedIDs(x, y), c.endUpload(x, "a"))
	})
	t.Run("an end where the part is stored by then", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.startUpload(x, "a")
		c.store(x, "a")
		c.handBack()
		require.Empty(t, c.endUpload(x, "a"))
		_ = y
	})
	t.Run("an end where a mate's upload is in progress", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x, y := c.entry("", k), c.entry("", k)
		c.startUpload(x, "a")
		// The class counts one upload at a time through its start; a mate's
		// claim made when this one was not yet counted is the count itself.
		c.uploads[y] = map[string]int{namingKey("a"): 1}
		require.Empty(t, c.endUpload(x, "a"))
	})
	t.Run("an end with no start", func(t *testing.T) {
		t.Parallel()
		c := newNamingCache()
		k := c.class()
		x := c.entry("", k)
		require.Empty(t, c.endUpload(x, "a"))
	})
}

// namingReader keeps, as a reader of the cache does, an answer for each part
// of each entry as of the moment it last asked: the answer when the entry was
// named, or when the moment its answer stands until came. It checks, after
// every hand-back of marks and every move of the clock, that no answer it
// keeps is wrong: its state is the cache's, and its end is no later than the
// cache's.
type namingReader struct {
	t     *testing.T
	c     *namingCache
	parts []string
	kept  map[sharedResultID]map[string]PartAvailability
}

func newNamingReader(t *testing.T, c *namingCache, parts []string) *namingReader {
	r := &namingReader{t: t, c: c, parts: parts, kept: map[sharedResultID]map[string]PartAvailability{}}
	for id := range c.resultsByID {
		r.ask(id)
	}
	return r
}

func (r *namingReader) answer(id sharedResultID, name string) PartAvailability {
	av, err := r.c.availablePartLocked(uint64(id), namingKey(name), r.c.now)
	require.NoError(r.t, err)
	return av
}

func (r *namingReader) ask(id sharedResultID) {
	if r.c.resultsByID[id] == nil {
		delete(r.kept, id)
		return
	}
	answers := map[string]PartAvailability{}
	for _, name := range r.parts {
		answers[name] = r.answer(id, name)
	}
	r.kept[id] = answers
}

// named asks again the entries a change names, and every entry whose moment
// has come.
func (r *namingReader) named(named map[sharedResultID]bool) {
	for id := range named {
		r.ask(id)
	}
	r.timed()
}

func (r *namingReader) timed() {
	for id, answers := range r.kept {
		for _, av := range answers {
			if av.ValidUntilUnix != 0 && av.ValidUntilUnix <= r.c.now {
				r.ask(id)
				break
			}
		}
	}
}

// check requires that no kept answer is wrong.
func (r *namingReader) check(seed uint64, step int, what string) {
	r.t.Helper()
	for id := range r.c.resultsByID {
		kept, ok := r.kept[id]
		if !ok {
			r.ask(id)
			continue
		}
		for _, name := range r.parts {
			now := r.answer(id, name)
			require.Falsef(r.t, partKeptStale(kept[name], now), "seed %d step %d (%s): entry %d part %s: the reader keeps %+v, the cache answers %+v", seed, step, what, id, name, kept[name], now)
		}
	}
}

// randomEntries gives c two to four classes and four to eleven entries, each
// class at least one, as a class the collector never noted as ended has no
// use. An entry stores a part, marks one absent in its record, or neither,
// and expires at one of expiries.
func (c *namingCache) randomEntries(rng *rand.Rand, parts []string, expiries []int64) ([]eqClassID, []sharedResultID) {
	var classes []eqClassID
	for range 2 + rng.IntN(3) {
		classes = append(classes, c.class())
	}
	var ids []sharedResultID
	for n := range 4 + rng.IntN(8) {
		class := classes[n%len(classes)]
		if n >= len(classes) {
			class = classes[rng.IntN(len(classes))]
		}
		id := c.entry("", class)
		ids = append(ids, id)
		res := c.resultsByID[id]
		switch rng.IntN(4) {
		case 0:
			res.storedParts = res.storedParts.with(namingKey(parts[rng.IntN(len(parts))]), storedPart{})
		case 1:
			res.partFacts = &partFacts{declared: []declaredPart{{key: namingKey(parts[rng.IntN(len(parts))]), state: "absent"}}}
		}
		res.expiresAtUnix = expiries[rng.IntN(len(expiries))]
	}
	return classes, ids
}

// Over random sequences of writes, hand-backs between them, joins, entries
// that enter and leave classes, uploads that start and end and a clock that
// moves, no answer a reader keeps is wrong: every write that raises or lowers
// the state of a part for an entry, or brings sooner the moment it ends, names
// the entry by the next hand-back. The reader asks only the entries a change
// names, and those whose moment has come.
func TestNamingRandomSequencesLeaveNoStaleAnswer(t *testing.T) {
	t.Parallel()
	parts := []string{"a", "b"}
	expiries := []int64{0, 0, 1010, 1050, 1100, 1200, 1500}
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 17))
		c := newNamingCache()
		classes, ids := c.randomEntries(rng, parts, expiries)
		live := func() []sharedResultID {
			var out []sharedResultID
			for _, id := range ids {
				if c.resultsByID[id] != nil {
					out = append(out, id)
				}
			}
			return out
		}
		roots := func() []eqClassID {
			var out []eqClassID
			for _, class := range classes {
				if c.egraphParents[class] == class && c.outputEqClassResults.Size(class) > 0 {
					out = append(out, class)
				}
			}
			return out
		}
		c.handBack()
		reader := newNamingReader(t, c, parts)
		reader.check(seed, 0, "setup")
		for step := 1; step <= 60; step++ {
			entries := live()
			if len(entries) == 0 {
				break
			}
			id := entries[rng.IntN(len(entries))]
			part := parts[rng.IntN(len(parts))]
			res := c.resultsByID[id]
			var what string
			var named map[sharedResultID]bool
			switch op := rng.IntN(24); {
			case op < 3:
				what = "store"
				c.store(id, part)
			case op < 6:
				what = "drop"
				c.drop(id, part)
			case op < 8:
				what = "mark"
				if !res.marksAbsentLocked(func(k string) bool { return k == namingKey(part) }) {
					c.mark(id, part)
				}
			case op < 10:
				what = "unmark"
				c.unmark(id, part)
			case op < 13:
				what = "expire"
				c.expire(id, expiries[rng.IntN(len(expiries))])
			case op < 14:
				what = "empty"
				c.empty(id)
			case op < 16:
				what = "join"
				rs := roots()
				if len(rs) < 2 {
					continue
				}
				i := rng.IntN(len(rs))
				j := (i + 1 + rng.IntN(len(rs)-1)) % len(rs)
				c.join(rs[i], rs[j])
			case op < 17:
				what = "insert"
				rs := roots()
				if len(rs) == 0 {
					continue
				}
				c.insert(id, rs[rng.IntN(len(rs))])
			case op < 18:
				what = "leave"
				if len(entries) < 2 {
					continue
				}
				c.leave(id)
			case op < 20:
				what = "start"
				named = c.startUpload(id, part)
			case op < 21:
				what = "end"
				named = c.endUpload(id, part)
			case op < 22:
				// A collection frees the classes that ended, as it does inside
				// a write: the ledger's classes move to the roots they joined.
				what = "collect"
				c.freeEndedEqClassesLocked()
				require.NoError(t, c.verifyEqClassSlotsLocked(), "seed %d step %d", seed, step)
			default:
				what = "time"
				c.now += int64(1 + rng.IntN(120))
				reader.timed()
			}
			if named != nil {
				// A start's and an end's change is its own, delivered when it is
				// made, ahead of the marks of the writes before it.
				reader.named(named)
			}
			// A write hands its marks back at its end; a hold of another write
			// can come between two holds of one.
			if rng.IntN(3) == 0 {
				reader.named(c.handBack())
				reader.check(seed, step, what)
			}
		}
		reader.named(c.handBack())
		reader.check(seed, 99, "end")
	}
}
