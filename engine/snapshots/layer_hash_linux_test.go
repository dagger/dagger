package snapshots_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// The export of a layer as a listing leaves the layer's hash: one for the
// changes the layer made, whenever it made them, and another for any other
// changes, to a file the listing holds or to one in a content blob.
func TestLayerHashLeavesOutModificationTimes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	large := bkcache.ListingInlineMax + 1

	type tree struct {
		small, large string
		mode         os.FileMode
		at           time.Time
	}
	hashOf := func(tr tree) digest.Digest {
		ref, _ := store.BuildWith(t, nil, func(root string) {
			dir := filepath.Join(root, "a")
			require.NoError(t, os.Mkdir(dir, 0o755))
			for name, value := range map[string]string{"small": tr.small, "large": tr.large} {
				path := filepath.Join(dir, name)
				require.NoError(t, os.WriteFile(path, []byte(value), 0o600))
				require.NoError(t, os.Chmod(path, tr.mode))
				require.NoError(t, os.Chtimes(path, tr.at, tr.at))
			}
			require.NoError(t, os.Chtimes(dir, tr.at, tr.at))
		})
		_, known, err := store.Manager.LayerHash(ctx, ref.SnapshotID())
		require.NoError(t, err)
		require.False(t, known, "no listing of the layer is built yet")

		exportChains(t, []bkcache.ImmutableRef{ref}, listingsConfig(compression.New(compression.Zstd)))
		sum, known, err := store.Manager.LayerHash(ctx, ref.SnapshotID())
		require.NoError(t, err)
		require.True(t, known)
		return sum
	}

	base := tree{small: "one", large: listingBody("one", large), mode: 0o644, at: testutil.FileTime}
	want := hashOf(base)

	later := base
	later.at = base.at.Add(time.Hour)
	require.Equal(t, want, hashOf(later), "the same changes, made later")

	for name, change := range map[string]func(*tree){
		"a file the listing holds":   func(tr *tree) { tr.small = "two" },
		"a file with a content blob": func(tr *tree) { tr.large = listingBody("two", large) },
		"the mode of the two files":  func(tr *tree) { tr.mode = 0o755 },
	} {
		changed := base
		change(&changed)
		require.NotEqual(t, want, hashOf(changed), name)
	}
}

// A snapshot with no changes and no parent is a layer of no entries, whose
// hash is known though no blob is built for it.
func TestLayerHashOfAnEmptyRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	a, _ := store.BuildWith(t, nil, nil)
	b, _ := store.BuildWith(t, nil, nil)

	first, known, err := store.Manager.LayerHash(ctx, a.SnapshotID())
	require.NoError(t, err)
	require.True(t, known)
	second, known, err := store.Manager.LayerHash(ctx, b.SnapshotID())
	require.NoError(t, err)
	require.True(t, known)
	require.Equal(t, first, second)
}

// A walking differ takes a file with its base file's size and modification
// time for unchanged without reading it, so a layer it made over another has no
// hash.
func TestNoLayerHashFromAWalkingDiffer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	parent, _ := store.Build(t, nil, "file", "base")
	child, _ := store.Build(t, parent, "file", "once")
	exportChains(t, []bkcache.ImmutableRef{child}, listingsConfig(compression.New(compression.Zstd)))

	_, known, err := store.Manager.LayerHash(ctx, child.SnapshotID())
	require.NoError(t, err)
	require.False(t, known)
	_, known, err = store.Manager.LayerHash(ctx, parent.SnapshotID())
	require.NoError(t, err)
	require.True(t, known, "a layer with nothing below it")
}
