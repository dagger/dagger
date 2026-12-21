package snapshots_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

// ChainSnapshotIDs names, before anything is exported, the snapshots the
// export walks: root first, and the same ones that ExportChain maps to their
// prefixes, a scratch root and an empty root that adds no layer among them.
func TestChainSnapshotIDsAreTheSnapshotsAnExportWalks(t *testing.T) {
	t.Parallel()
	for _, root := range []string{"absent", "scratch", "empty"} {
		t.Run(root, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store := testutil.NewStore(t)
			var parent bkcache.ImmutableRef
			switch root {
			case "scratch":
				var err error
				parent, err = store.Manager.Scratch(ctx)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, parent.Release(ctx)) })
			case "empty":
				parent, _ = store.Build(t, nil, "", "")
			}
			a, _ := store.Build(t, parent, "a.txt", "first")
			ab, _ := store.Build(t, a, "b.txt", "second")

			want := []string{a.SnapshotID(), ab.SnapshotID()}
			if parent != nil {
				want = slices.Insert(want, 0, parent.SnapshotID())
			}
			ids, err := ab.ChainSnapshotIDs(ctx)
			require.NoError(t, err)
			require.Equal(t, want, ids, "the snapshots of the chain, root first")

			chain := exportChain(t, ab)
			require.ElementsMatch(t, ids, slices.Collect(maps.Keys(chain.Prefixes)), "the snapshots the export maps to a prefix")
		})
	}
}
