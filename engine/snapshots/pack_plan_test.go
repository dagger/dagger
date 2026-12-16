package snapshots

import (
	"fmt"
	"testing"

	"github.com/dagger/dagger/engine/remotecache/pack"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// planPackSpans reads a pack whole when the blobs wanted are at least half its
// bytes, and otherwise by one span for each run of wanted blobs that lie
// closer than packSpanGap, the bytes between two of them in a span read and
// dropped.
func TestPlanPackSpans(t *testing.T) {
	t.Parallel()
	const header = 100
	member := func(i int, size int64) pack.Member {
		return pack.Member{Digest: digest.FromString(fmt.Sprintf("member %d", i)), Size: size}
	}
	want := func(members []pack.Member, indexes ...int) map[digest.Digest]struct{} {
		wanted := map[digest.Digest]struct{}{}
		for _, i := range indexes {
			wanted[members[i].Digest] = struct{}{}
		}
		return wanted
	}
	size := func(members []pack.Member) int64 {
		n := int64(header)
		for _, m := range members {
			n += m.Size
		}
		return n
	}
	big := int64(packSpanGap)
	members := []pack.Member{member(0, 10), member(1, 10), member(2, big), member(3, 10), member(4, 10), member(5, 3*big)}

	t.Run("blobs that lie together are one span", func(t *testing.T) {
		spans, whole := planPackSpans(members, header, size(members), want(members, 0, 1))
		require.False(t, whole)
		require.Len(t, spans, 1)
		require.EqualValues(t, header, spans[0].off)
		require.EqualValues(t, header+20, spans[0].end)
		require.Len(t, spans[0].members, 2)
		require.EqualValues(t, header+10, spans[0].members[1].off)
	})
	t.Run("blobs a gap apart are a span each", func(t *testing.T) {
		edge := []pack.Member{member(0, 10), member(1, big), member(2, 10), member(3, 8*big)}
		spans, whole := planPackSpans(edge, header, size(edge), want(edge, 0, 2))
		require.False(t, whole)
		require.Len(t, spans, 2, "exactly packSpanGap apart")
		require.EqualValues(t, header+10+big, spans[1].off)
	})
	t.Run("blobs closer than a gap are read with the bytes between them", func(t *testing.T) {
		near := []pack.Member{member(0, 10), member(1, big-1), member(2, 10), member(3, 8*big)}
		spans, whole := planPackSpans(near, header, size(near), want(near, 0, 2))
		require.False(t, whole)
		require.Len(t, spans, 1)
		require.EqualValues(t, header, spans[0].off)
		require.EqualValues(t, header+10+big-1+10, spans[0].end, "from the first blob's start to the last one's end")
	})
	t.Run("blobs that are half the pack are read whole", func(t *testing.T) {
		half := []pack.Member{member(0, 450), member(1, 450)}
		_, whole := planPackSpans(half, header, size(half), want(half, 0))
		require.False(t, whole, "450 of 1000 bytes")
		half = append(half, member(2, 100))
		_, whole = planPackSpans(half, header, size(half), want(half, 0, 2))
		require.True(t, whole, "550 of 1100 bytes")
	})
	t.Run("blobs the pack does not list are no span", func(t *testing.T) {
		spans, whole := planPackSpans(members, header, size(members), map[digest.Digest]struct{}{digest.FromString("another"): {}})
		require.False(t, whole)
		require.Empty(t, spans)
	})
}
