package dagql

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

type bucketTestMember struct {
	name     string
	identity string
	used     int64
}

func newBucketTestMember(name, identity string, used int64) *bucketTestMember {
	return &bucketTestMember{name: name, identity: identity, used: used}
}

func testBucket(bound int) boundedBucket[*bucketTestMember] {
	return boundedBucket[*bucketTestMember]{
		bound:    bound,
		identity: func(m *bucketTestMember) digest.Digest { return digest.FromString(m.identity) },
		lastUsed: func(m *bucketTestMember) int64 { return m.used },
	}
}

func bucketNames(members []*bucketTestMember) []string {
	names := make([]string, len(members))
	for i, m := range members {
		names[i] = m.name
	}
	return names
}

// A key keeps eight members of distinct identities, and a ninth used after the
// one used longest ago takes that one's place.
func TestBoundedBucketKeepsEightMostRecentlyUsed(t *testing.T) {
	t.Parallel()
	b := testBucket(8)
	var members []*bucketTestMember
	for i := range 8 {
		members = b.hold(members, newBucketTestMember(fmt.Sprintf("m%d", i), fmt.Sprintf("id%d", i), int64(100-i)))
	}
	require.Len(t, members, 8)

	// m7, used at 93, is the one used longest ago.
	members = b.hold(members, newBucketTestMember("m8", "id8", 200))
	require.Len(t, members, 8)
	require.Contains(t, bucketNames(members), "m8")
	require.NotContains(t, bucketNames(members), "m7")
	require.Contains(t, bucketNames(members), "m0")
}

// The member dropped over the bound is the one used longest ago.
func TestBoundedBucketDropsTheOldestOverTheBound(t *testing.T) {
	t.Parallel()
	b := testBucket(3)
	var members []*bucketTestMember
	members = b.hold(members, newBucketTestMember("a", "ida", 30))
	members = b.hold(members, newBucketTestMember("b", "idb", 10))
	members = b.hold(members, newBucketTestMember("c", "idc", 20))
	members = b.hold(members, newBucketTestMember("d", "idd", 40))
	require.ElementsMatch(t, []string{"a", "c", "d"}, bucketNames(members))
}

// A member older than every one a full key holds is not kept: it is added
// and then dropped as the oldest.
func TestBoundedBucketDoesNotKeepAMemberOlderThanAllOthers(t *testing.T) {
	t.Parallel()
	b := testBucket(2)
	var members []*bucketTestMember
	members = b.hold(members, newBucketTestMember("a", "ida", 30))
	members = b.hold(members, newBucketTestMember("b", "idb", 20))
	members = b.hold(members, newBucketTestMember("old", "idold", 10))
	require.Equal(t, []string{"a", "b"}, bucketNames(members))
}

// Of several members used at the same time, the one that arrived first is
// the one dropped.
func TestBoundedBucketDropsTheFirstOfMembersUsedAtTheSameTime(t *testing.T) {
	t.Parallel()
	b := testBucket(2)
	var members []*bucketTestMember
	members = b.hold(members, newBucketTestMember("first", "id1", 10))
	members = b.hold(members, newBucketTestMember("second", "id2", 10))
	members = b.hold(members, newBucketTestMember("third", "id3", 10))
	require.Equal(t, []string{"second", "third"}, bucketNames(members))
}

// Two members of one identity are one candidate: the one used at least as
// recently takes the other's place, and one used earlier is not kept.
func TestBoundedBucketReplacesAMemberOfTheSameIdentityOnlyByOneUsedAtLeastAsRecently(t *testing.T) {
	t.Parallel()
	b := testBucket(8)
	old := newBucketTestMember("old", "same", 10)
	members := b.hold(nil, old)
	members = b.hold(members, newBucketTestMember("other", "different", 5))

	newer := newBucketTestMember("newer", "same", 20)
	members = b.hold(members, newer)
	require.Equal(t, []string{"other", "newer"}, bucketNames(members), "the newer member replaces the old one, and goes last")

	equal := newBucketTestMember("equal", "same", 20)
	members = b.hold(members, equal)
	require.Equal(t, []string{"other", "equal"}, bucketNames(members), "a member used at the same time replaces it too")

	earlier := newBucketTestMember("earlier", "same", 19)
	members = b.hold(members, earlier)
	require.Equal(t, []string{"other", "equal"}, bucketNames(members), "a member used earlier is not kept")
}

// A replaced member does not count against the bound.
func TestBoundedBucketReplacementLeavesRoomUnderTheBound(t *testing.T) {
	t.Parallel()
	b := testBucket(2)
	var members []*bucketTestMember
	members = b.hold(members, newBucketTestMember("a", "ida", 10))
	members = b.hold(members, newBucketTestMember("b", "idb", 20))
	members = b.hold(members, newBucketTestMember("b2", "idb", 30))
	require.ElementsMatch(t, []string{"a", "b2"}, bucketNames(members))
}

// A removed member goes and the others keep their order. Removing one the
// key does not hold changes nothing.
func TestBoundedBucketRemove(t *testing.T) {
	t.Parallel()
	b := testBucket(8)
	a := newBucketTestMember("a", "ida", 1)
	bm := newBucketTestMember("b", "idb", 2)
	c := newBucketTestMember("c", "idc", 3)
	members := []*bucketTestMember{a, bm, c}

	members = b.remove(members, bm)
	require.Equal(t, []string{"a", "c"}, bucketNames(members))
	members = b.remove(members, newBucketTestMember("b", "idb", 2))
	require.Equal(t, []string{"a", "c"}, bucketNames(members), "a different member of the same name and identity is not b")
	members = b.remove(members, a)
	members = b.remove(members, c)
	require.Empty(t, members)
}

// A listing is the eligible members, the one used last first, ties broken
// by the caller's order, in a slice the key does not share.
func TestBoundedBucketList(t *testing.T) {
	t.Parallel()
	b := testBucket(8)
	members := []*bucketTestMember{
		newBucketTestMember("a", "ida", 10),
		newBucketTestMember("b", "idb", 30),
		newBucketTestMember("c", "idc", 20),
		newBucketTestMember("expired", "ide", 40),
		newBucketTestMember("d", "idd", 30),
	}
	eligible := func(m *bucketTestMember) bool { return m.name != "expired" }
	byName := func(x, y *bucketTestMember) int { return cmp.Compare(y.name, x.name) }

	require.Equal(t, []string{"d", "b", "c", "a"}, bucketNames(b.list(members, eligible, byName)))
	require.Equal(t, []string{"b", "d", "c", "a"}, bucketNames(b.list(members, eligible, nil)), "no tie: the key's order")
	require.Equal(t, []string{"expired", "d", "b", "c", "a"}, bucketNames(b.list(members, nil, byName)), "no filter: every member")

	listed := b.list(members, nil, nil)
	slices.Reverse(listed)
	require.Equal(t, []string{"a", "b", "c", "expired", "d"}, bucketNames(members), "reordering a listing leaves the key as it was")
	require.Empty(t, b.list(nil, nil, nil))
}

// A member's last use is read once for a listing, however the sort compares
// it: a use noted while the listing runs, by a reader that holds only a lock
// for reading, cannot change a comparison part way through.
func TestBoundedBucketListReadsEachLastUseOnce(t *testing.T) {
	t.Parallel()
	reads := map[string]int{}
	b := testBucket(8)
	b.lastUsed = func(m *bucketTestMember) int64 {
		reads[m.name]++
		return m.used
	}
	var members []*bucketTestMember
	for i := range 8 {
		members = append(members, newBucketTestMember(fmt.Sprintf("m%d", i), fmt.Sprintf("id%d", i), int64(i%3)))
	}
	listed := b.list(members, func(m *bucketTestMember) bool { return m.name != "m5" }, func(x, y *bucketTestMember) int { return cmp.Compare(x.name, y.name) })
	require.Equal(t, []string{"m2", "m1", "m4", "m7", "m0", "m3", "m6"}, bucketNames(listed))
	for _, m := range members {
		want := 1
		if m.name == "m5" {
			want = 0
		}
		require.Equal(t, want, reads[m.name], m.name)
	}
}
