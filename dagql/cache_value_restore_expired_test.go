package dagql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A set file is one bundle cut into parts that merge one after another, a
// later part holding records of the parts before it, so merging its parts
// must leave the cache as merging the bundle whole would. The cache skips
// the root of a bundle that has expired, with whatever only it needs; and a
// record whose root expired between the file's build and its restore is one a
// later part still names as a held row, since the build found it unexpired.
//
// Here P is a root of the first part and R, which depends on P, a root of the
// second, which holds P. P's value expires after the build, as a value with a
// TTL does, and before the restore. The parts merge into a fresh cache, as an
// engine's restore does, and leave it as the bundle of R, merged whole,
// leaves another: with R unexpired, R and its dependency P; with R expired
// too, which only an expired root needs P of, neither.
func TestRestoreValuesMergesPartsAsTheBundleTheyWereCutFrom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// rootExpires has R expire as P does.
		rootExpires bool
	}{
		{name: "a live root of a later part needs the record", rootExpires: false},
		{name: "an expired root of a later part needs the record", rootExpires: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, r, p := storeTestPair(t, "root")
			// The service built the file before P expired, and holds P in its
			// second part.
			expired := time.Now().Add(-time.Hour).Unix()
			store.entry(p).expiresAtUnix = expired
			if tc.rootExpires {
				store.entry(r).expiresAtUnix = expired
			}
			first, second := store.bundle(p), store.bundleFor([]uint64{p}, r)
			whole := store.bundle(r)

			entriesOf := func(c *Cache) int {
				c.egraphMu.RLock()
				defer c.egraphMu.RUnlock()
				return len(c.resultsByID)
			}

			// What the bundle, merged whole, leaves.
			wctx, w, _ := transferTestCache(t)
			wbefore := entriesOf(w)
			_, err := w.MergeValues(wctx, cloudCacheID, whole)
			require.NoError(t, err)
			want := entriesOf(w) - wbefore

			ectx, engine, _ := transferTestCache(t)
			before := entriesOf(engine)
			var replies []MergeReply
			for i, part := range []ValueBundle{first, second} {
				reply, err := engine.RestoreValues(ectx, part, nil, "file")
				require.NoError(t, err)
				require.Empty(t, reply.Stale, "part %d: the held rows are stale: %v", i, reply.StaleWhy)
				require.True(t, reply.Committed, "part %d commits", i)
				replies = append(replies, reply)
			}
			for _, reply := range replies {
				require.NoError(t, reply.Release(context.Background()))
			}
			require.Equal(t, want, entriesOf(engine)-before, "the parts leave what the bundle they were cut from leaves")
		})
	}
}
