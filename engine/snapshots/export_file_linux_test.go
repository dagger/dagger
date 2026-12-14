package snapshots_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const (
	exportFilePasswd = "auser:x:1234:4321::/home/auser:/bin/sh\n"
	exportFileGroup  = "agroup:x:4321:\n"
)

// writeExportFile writes name under root as testutil.Build does, so
// testutil.CheckFile can check its mode and time.
func writeExportFile(t *testing.T, root, name, value string) {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte(value), 0640))
	require.NoError(t, os.Chtimes(path, testutil.FileTime, testutil.FileTime))
}

// A file's chain is one layer holding the file, under parents with the
// source's metadata, and the account databases a named chown of it reads:
// none of the rest of the filesystem it came from.
func TestExportFileChainHoldsTheFileAlone(t *testing.T) {
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	base, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "etc/passwd", exportFilePasswd)
		writeExportFile(t, root, "etc/group", exportFileGroup)
		writeExportFile(t, root, "src/output/keep.txt", "sibling bytes")
	})
	tree, _ := producer.BuildWith(t, base, func(root string) {
		writeExportFile(t, root, "src/big.bin", strings.Repeat("x", 1<<20))
		writeExportFile(t, root, "src/go.mod", "module example\n")
		require.NoError(t, os.Chmod(filepath.Join(root, "src"), 0750))
		require.NoError(t, os.Chtimes(filepath.Join(root, "src"), testutil.FileTime, testutil.FileTime))
	})
	require.Len(t, exportChain(t, tree).Layers, 2)

	chain, err := tree.ExportFileChain(context.Background(), transferConfig, "/src/go.mod")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
	require.Len(t, chain.Layers, 1)

	imported := importChain(t, consumer, supplied(chain, chain.Provider))
	testutil.CheckFile(t, imported, "src/go.mod", "module example\n")
	testutil.CheckFile(t, imported, "etc/passwd", exportFilePasswd)
	testutil.CheckFile(t, imported, "etc/group", exportFileGroup)
	root := testutil.Root(t, imported)
	src, err := os.Stat(filepath.Join(root, "src"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0750), src.Mode().Perm())
	require.Equal(t, testutil.FileTime, src.ModTime().UTC())
	require.NoFileExists(t, filepath.Join(root, "src/big.bin"))
	require.NoDirExists(t, filepath.Join(root, "src/output"))
}

// A file reached through a symlink keeps its whole chain.
func TestExportFileChainThroughASymlinkIsWhole(t *testing.T) {
	store := testutil.NewStore(t)
	base, _ := store.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "real/go.mod", "module example\n")
		require.NoError(t, os.Symlink("real", filepath.Join(root, "src")))
	})
	tree, _ := store.Build(t, base, "other.txt", "other bytes")

	chain, err := tree.ExportFileChain(context.Background(), transferConfig, "/src/go.mod")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
	require.Len(t, chain.Layers, 2)
}

// A file that travels as its own content reports its own size. One reached
// through a symlink travels as its whole chain, and reports none.
func TestOwnFileSize(t *testing.T) {
	store := testutil.NewStore(t)
	sizer, ok := store.Manager.(interface {
		OwnFileSize(ctx context.Context, snapshotID, filePath string) (int64, bool, error)
	})
	require.True(t, ok, "the snapshot manager reports own file sizes")
	tree, _ := store.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "src/go.mod", "module example\n")
		writeExportFile(t, root, "real/big.bin", strings.Repeat("x", 1<<20))
		require.NoError(t, os.Symlink("real", filepath.Join(root, "link")))
	})
	size, own, err := sizer.OwnFileSize(context.Background(), tree.SnapshotID(), "/src/go.mod")
	require.NoError(t, err)
	require.True(t, own)
	require.EqualValues(t, len("module example\n"), size)
	_, own, err = sizer.OwnFileSize(context.Background(), tree.SnapshotID(), "/link/big.bin")
	require.NoError(t, err)
	require.False(t, own, "a file reached through a symlink travels as its chain")
}

// exportFileCopy is the snapshot that holds the copy of the file at filePath
// that an export of it recorded on ref's snapshot: "" when none is recorded.
func exportFileCopy(t *testing.T, store *testutil.Store, ref bkcache.ImmutableRef, filePath string) string {
	t.Helper()
	info, err := store.Snapshots.Stat(context.Background(), ref.SnapshotID())
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(filePath))
	return info.Labels["dagger.io/export.file."+hex.EncodeToString(sum[:])]
}

// exportFileChains exports the file at filePath from ref n times at once and
// returns the chains, released when the test ends.
func exportFileChains(t *testing.T, ref bkcache.ImmutableRef, filePath string, n int) []*bkcache.ExportChain {
	t.Helper()
	chains := make([]*bkcache.ExportChain, n)
	var group errgroup.Group
	for i := range chains {
		group.Go(func() (err error) {
			chains[i], err = ref.ExportFileChain(context.Background(), transferConfig, filePath)
			return err
		})
	}
	require.NoError(t, group.Wait())
	for _, chain := range chains {
		t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
	}
	return chains
}

// fileStats sum the files the chains' exports built and reused.
func fileStats(chains ...*bkcache.ExportChain) (built, reused int) {
	for _, chain := range chains {
		built += chain.Stats.FilesBuilt
		reused += chain.Stats.FilesReused
	}
	return built, reused
}

// A snapshot is immutable, so the chain of a file in it is the same for every
// export of it. Exports of one file at once copy it and diff its layer once,
// and each gets that layer. Another file of the snapshot is a chain of its
// own.
func TestExportFileChainOfOneFileIsBuiltOnce(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	tree, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "etc/passwd", exportFilePasswd)
		writeExportFile(t, root, "etc/group", exportFileGroup)
		writeExportFile(t, root, "bin/tool", strings.Repeat("tool bytes ", 1<<10))
		writeExportFile(t, root, "bin/other", "other bytes")
	})
	// A diff takes a moment, so that the exports overlap it.
	producer.BeforeDiff = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return nil
		}
	}

	const exports = 8
	chains := exportFileChains(t, tree, "/bin/tool", exports)
	built, reused := fileStats(chains...)
	require.Equal(t, 1, built, "one export copied the file")
	require.Equal(t, exports-1, reused, "the others exported that copy")
	require.EqualValues(t, 1, producer.Diffs.Load(), "the file's layer was diffed once")
	for _, chain := range chains {
		require.Len(t, chain.Layers, 1)
		require.Equal(t, chains[0].Layers[0].Descriptor.Digest, chain.Layers[0].Descriptor.Digest)
	}
	imported := importChain(t, consumer, supplied(chains[0], chains[0].Provider))
	data, err := os.ReadFile(filepath.Join(testutil.Root(t, imported), "bin/tool"))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("tool bytes ", 1<<10), string(data))
	testutil.CheckFile(t, imported, "etc/passwd", exportFilePasswd)

	// A later export reuses the copy, and so does an export of the same
	// path as another spelling of it.
	later := exportFileChains(t, tree, "/bin//tool", 1)
	built, reused = fileStats(later...)
	require.Equal(t, [2]int{0, 1}, [2]int{built, reused})
	require.Equal(t, chains[0].Layers[0].Descriptor.Digest, later[0].Layers[0].Descriptor.Digest)

	other := exportFileChains(t, tree, "/bin/other", 1)
	built, reused = fileStats(other...)
	require.Equal(t, [2]int{1, 0}, [2]int{built, reused}, "another file of the snapshot is copied itself")
	require.EqualValues(t, 2, producer.Diffs.Load())
	require.NotEqual(t, exportFileCopy(t, producer, tree, "/bin/tool"), exportFileCopy(t, producer, tree, "/bin/other"))
}

// The copy of a file is held by the exports that use it and by nothing else,
// so garbage collection removes it once they are done. The next export of the
// file then copies it again, and succeeds, and the exports after that reuse
// the new copy.
func TestExportFileChainCopiesAgainWhenItsCopyIsGone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	tree, _ := producer.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "bin/tool", "tool bytes")
	})
	first, err := tree.ExportFileChain(ctx, transferConfig, "/bin/tool")
	require.NoError(t, err)
	require.Equal(t, 1, first.Stats.FilesBuilt)
	oldCopy := exportFileCopy(t, producer, tree, "/bin/tool")
	require.NotEmpty(t, oldCopy)

	// While an export holds the copy, collection leaves it.
	producer.GC(t)
	_, err = producer.Snapshots.Stat(ctx, oldCopy)
	require.NoError(t, err)
	require.NoError(t, first.Release(ctx))
	producer.GC(t)
	_, err = producer.Snapshots.Stat(ctx, oldCopy)
	require.True(t, cerrdefs.IsNotFound(err), "the copy is removed once nothing holds it: %v", err)
	require.Equal(t, oldCopy, exportFileCopy(t, producer, tree, "/bin/tool"), "the record outlives the copy")

	second := exportFileChains(t, tree, "/bin/tool", 1)[0]
	require.Equal(t, [2]int{1, 0}, [2]int{second.Stats.FilesBuilt, second.Stats.FilesReused})
	require.EqualValues(t, 2, producer.Diffs.Load(), "the copy was diffed again")
	newCopy := exportFileCopy(t, producer, tree, "/bin/tool")
	require.NotEqual(t, oldCopy, newCopy, "the record names the new copy")
	testutil.CheckFile(t, importChain(t, consumer, supplied(second, second.Provider)), "bin/tool", "tool bytes")

	third := exportFileChains(t, tree, "/bin/tool", 1)[0]
	require.Equal(t, [2]int{0, 1}, [2]int{third.Stats.FilesBuilt, third.Stats.FilesReused})
	require.EqualValues(t, 2, producer.Diffs.Load())
	require.Equal(t, newCopy, exportFileCopy(t, producer, tree, "/bin/tool"))
}

// The record of a file's copy is a label of the snapshot, so a restarted
// manager exports the copy it recorded, with its blob, and diffs nothing.
func TestExportFileChainReusesItsCopyAfterARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := testutil.NewStore(t)
	tree, _ := store.BuildWith(t, nil, func(root string) {
		writeExportFile(t, root, "bin/tool", "tool bytes")
	})
	// The chain stays unreleased across the restart, as a retained one is,
	// and holds the copy.
	first := exportFileChains(t, tree, "/bin/tool", 1)[0]
	require.EqualValues(t, 1, store.Diffs.Load())

	store.Reload(t)
	reopened, err := store.Manager.GetBySnapshotID(ctx, tree.SnapshotID())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Release(ctx)) })
	second, err := reopened.ExportFileChain(ctx, transferConfig, "/bin/tool")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Release(ctx)) })
	require.Equal(t, [2]int{0, 1}, [2]int{second.Stats.FilesBuilt, second.Stats.FilesReused})
	require.EqualValues(t, 1, store.Diffs.Load(), "the restarted manager reused the copy's blob")
	require.Equal(t, first.Layers[0].Descriptor.Digest, second.Layers[0].Descriptor.Digest)
}
