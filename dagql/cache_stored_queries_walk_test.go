package dagql

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// referenceHeldPart is heldPartLocked's answer for the part key of the entry
// id at now, found by its definition and the long way: the entries whose
// holdings answer for id, itself and the other entries of its classes, in
// number order, and for each state the ones that hold the part in it.
//
//   - stored: id's own copy while id has not expired, and an unexpired
//     class mate's;
//   - absent: id's own record's mark whether or not id has expired, and an
//     unexpired class mate's.
//
// The answer is the first state with a holder, stored before absent. Its
// donor is the first holder, id before its mates. It stands until its last
// holder expires, or never: for a holder that never expires, and for id's
// own mark.
func referenceHeldPart(c *joinTestCache, id sharedResultID, key string, now int64) (PartAvailability, bool) {
	var mates []sharedResultID
	for class := range c.resultOutputEqClasses.All(id) {
		for mate := range c.outputEqClassResults.All(c.eqClassRootLocked(class)) {
			if mate != id && !slices.Contains(mates, mate) {
				mates = append(mates, mate)
			}
		}
	}
	slices.Sort(mates)
	for _, state := range []PartAvailabilityState{PartStored, PartAbsent} {
		var donor sharedResultID
		var end int64
		never := false
		for _, held := range append([]sharedResultID{id}, mates...) {
			res := c.resultsByID[held]
			holds := res.storedParts.has(key)
			if state == PartAbsent {
				holds = res.marksAbsentLocked(func(k string) bool { return k == key })
			}
			expired := res.expiresAtUnix != 0 && now >= res.expiresAtUnix
			switch {
			case !holds:
				continue
			case held == id && state == PartAbsent:
				never = true
			case expired:
				continue
			case res.expiresAtUnix == 0:
				never = true
			default:
				end = max(end, res.expiresAtUnix)
			}
			if donor == 0 {
				donor = held
			}
		}
		if donor == 0 {
			continue
		}
		if never {
			end = 0
		}
		return PartAvailability{State: state, Donor: uint64(donor), ValidUntilUnix: end}, true
	}
	return PartAvailability{}, false
}

// An entry's answer for a part from its class's holders alone (heldPartLocked)
// is read in one walk of the class, and is, by the definition, the state a
// holder gives it, the first holder as its donor, and until when the state
// stands by time alone: the latest expiry among the holders of the state,
// never if one never expires or the answer is the entry's own mark. Over
// random classes of entries, some in two, each storing the part, marking it
// absent, both or neither, with expiries before and after the moment asked, it
// is as the definition says for every entry.
func TestHeldPartAnswersFromItsClassInOneWalk(t *testing.T) {
	t.Parallel()
	expiries := []int64{0, 0, 90, 100, 110, 150, 200}
	answers := map[PartAvailabilityState]int{}
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 9))
		c := newJoinTestCache()
		var classes []eqClassID
		for range 1 + rng.IntN(4) {
			classes = append(classes, c.class())
		}
		var ids []sharedResultID
		for range 2 + rng.IntN(12) {
			in := []eqClassID{classes[rng.IntN(len(classes))]}
			if other := classes[rng.IntN(len(classes))]; other != in[0] && rng.IntN(4) == 0 {
				in = append(in, other)
			}
			id := c.entry("", in...)
			res := c.resultsByID[id]
			if rng.IntN(3) == 0 {
				res.storedParts = storedPartList{{key: "part"}}
			}
			if rng.IntN(3) == 0 {
				res.partFacts = &partFacts{declared: []declaredPart{{key: "part", state: "absent"}}}
			}
			res.expiresAtUnix = expiries[rng.IntN(len(expiries))]
			ids = append(ids, id)
		}
		// Some classes join, as writes do: the answers read the joined class.
		for range rng.IntN(3) {
			a, b := classes[rng.IntN(len(classes))], classes[rng.IntN(len(classes))]
			if a != b && c.egraphParents[a] == a && c.egraphParents[b] == b && c.outputEqClassResults.Size(a) > 0 && c.outputEqClassResults.Size(b) > 0 {
				c.join(a, b)
			}
		}
		for _, now := range []int64{50, 100, 120, 300} {
			for _, id := range ids {
				got, held := c.heldPartLocked(c.resultsByID[id], "part", now)
				want, wantHeld := referenceHeldPart(c, id, "part", now)
				require.Equal(t, wantHeld, held, "seed %d at %d: whether entry %d's class holds the part", seed, now, id)
				require.Equal(t, want, got, "seed %d at %d: entry %d's answer", seed, now, id)
				answers[got.State]++
			}
		}
	}
	require.NotZero(t, answers[PartStored], "the classes made stored answers")
	require.NotZero(t, answers[PartAbsent], "absent answers")
	require.NotZero(t, answers[PartUnavailable], "and unavailable ones")
}
