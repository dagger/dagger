package dagql

import (
	"cmp"
	"slices"

	"github.com/opencontainers/go-digest"
)

// A boundedBucket is the rule by which the cache keeps the candidates a
// lookup finds under one key: one member for each distinct identity, the one
// used last, and no more than a bound of them. A key whose members vary
// would otherwise gain one each time, and a lookup tries each.
//
// The bucket holds no members itself. The cache keeps each key's members in
// a slice of its own, in a map of its own, with its own accounting, and
// passes that slice to the bucket's methods, which return the slice as it is
// afterwards. Two kinds of candidates can then share the rule without
// sharing a structure.
//
// A bucket's methods read the members' last use and identity through the
// functions it was made with, so they run under whatever lock protects the
// members' own state; the caller holds the lock that protects the slice. A
// member's last use may change while a reader holds only a lock for reading
// (a use noted atomically), so list reads each member's once.
type boundedBucket[M comparable] struct {
	// bound is the most members a key keeps.
	bound int
	// identity is the same for two members that a lookup can't tell apart.
	// Only one of them is kept.
	identity func(M) digest.Digest
	// lastUsed is when a member was last used, as a Unix time in
	// nanoseconds.
	lastUsed func(M) int64
}

// hold returns members with m held. A member of m's identity that was used
// after m stands for it, and members is returned as it was. Otherwise m
// replaces the member of its identity, if there is one. A key left with more
// than its bound drops its member used longest ago, which is m itself when m
// is that member, and the first of them when several were used at the same
// time.
func (b boundedBucket[M]) hold(members []M, m M) []M {
	id := b.identity(m)
	if same := slices.IndexFunc(members, func(other M) bool { return b.identity(other) == id }); same >= 0 {
		if b.lastUsed(members[same]) > b.lastUsed(m) {
			return members
		}
		members = slices.Delete(members, same, same+1)
	}
	members = append(members, m)
	for len(members) > b.bound {
		oldest := 0
		for i, other := range members {
			if b.lastUsed(other) < b.lastUsed(members[oldest]) {
				oldest = i
			}
		}
		members = slices.Delete(members, oldest, oldest+1)
	}
	return members
}

// remove returns members without m. The others keep their order.
func (b boundedBucket[M]) remove(members []M, m M) []M {
	return slices.DeleteFunc(members, func(other M) bool { return other == m })
}

// list returns the members that are eligible, the one used last first. Of
// members used at the same time, tie decides the order, as a comparison
// does: a negative result puts its first argument first. A nil tie keeps
// their order in members. A nil eligible lists every member. The result is
// a slice of its own.
//
// Each member's last use is read once, before the sort, so that a use noted
// while it runs cannot change a comparison part way through.
func (b boundedBucket[M]) list(members []M, eligible func(M) bool, tie func(a, b M) int) []M {
	type listed struct {
		member M
		used   int64
	}
	items := make([]listed, 0, len(members))
	for _, m := range members {
		if eligible == nil || eligible(m) {
			items = append(items, listed{member: m, used: b.lastUsed(m)})
		}
	}
	slices.SortStableFunc(items, func(x, y listed) int {
		if c := cmp.Compare(y.used, x.used); c != 0 {
			return c
		}
		if tie == nil {
			return 0
		}
		return tie(x.member, y.member)
	})
	out := make([]M, len(items))
	for i, item := range items {
		out[i] = item.member
	}
	return out
}
