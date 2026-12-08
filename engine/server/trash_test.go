package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/internal/buildkit/util/disk"
	"github.com/stretchr/testify/require"
)

func writeTrashFixtureTree(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "snapshots", "1", "fs"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "content", "blobs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "snapshots", "1", "fs", "data"), []byte("data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "content", "blobs", "blob"), []byte("blob"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "metadata.db"), []byte("db"), 0o644))
	require.NoError(t, os.Symlink("snapshots", filepath.Join(dir, "link")))
}

func TestMoveLocalCacheStateToTrash(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	workerDir := filepath.Join(rootDir, "worker")
	writeTrashFixtureTree(t, workerDir)

	trashDir, err := moveLocalCacheStateToTrash(workerDir)
	require.NoError(t, err)
	require.NotEmpty(t, trashDir)
	require.Equal(t, rootDir, filepath.Dir(trashDir))
	require.True(t, len(filepath.Base(trashDir)) > len(workerTrashPrefix))
	require.Contains(t, filepath.Base(trashDir), workerTrashPrefix)

	// the worker dir is gone, its content moved under the trash dir
	require.NoDirExists(t, workerDir)
	require.FileExists(t, filepath.Join(trashDir, "snapshots", "1", "fs", "data"))
	require.FileExists(t, filepath.Join(trashDir, "metadata.db"))

	// a missing worker dir is a no-op
	trashDir, err = moveLocalCacheStateToTrash(workerDir)
	require.NoError(t, err)
	require.Empty(t, trashDir)
}

func TestFindLocalCacheTrashDirs(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "worker"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, workerTrashPrefix+"1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, workerTrashPrefix+"2"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "dagql-cache.db"), []byte("db"), 0o644))

	trashDirs, err := findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		filepath.Join(rootDir, workerTrashPrefix+"1"),
		filepath.Join(rootDir, workerTrashPrefix+"2"),
	}, trashDirs)

	// a missing root dir is a no-op, not an error
	trashDirs, err = findLocalCacheTrashDirs(filepath.Join(rootDir, "does-not-exist"))
	require.NoError(t, err)
	require.Empty(t, trashDirs)
}

func TestRemoveAllPaced(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, workerTrashPrefix+"1")
	writeTrashFixtureTree(t, trashDir)

	// a tiny work slice forces the pacer through its rest path as well
	pacer := &trashPacer{workSlice: time.Nanosecond, restSlice: time.Nanosecond}
	require.NoError(t, removeAllPaced(context.Background(), trashDir, pacer))
	require.NoDirExists(t, trashDir)

	// removing an already-removed tree is a no-op
	require.NoError(t, removeAllPaced(context.Background(), trashDir, pacer))
}

func TestRemoveAllPacedManyEntries(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, workerTrashPrefix+"1")
	// more entries than one readDirnamesBatch pass covers
	require.NoError(t, os.MkdirAll(trashDir, 0o755))
	for i := range trashSweepBatch + 100 {
		require.NoError(t, os.WriteFile(filepath.Join(trashDir, "f"+strconv.Itoa(i)), nil, 0o644))
	}

	require.NoError(t, removeAllPaced(context.Background(), trashDir, &trashPacer{}))
	require.NoDirExists(t, trashDir)
}

func TestRemoveAllPacedCanceled(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, workerTrashPrefix+"1")
	writeTrashFixtureTree(t, trashDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := removeAllPaced(ctx, trashDir, &trashPacer{})
	require.ErrorIs(t, err, context.Canceled)
	// the tree survives (partially or fully) for the next startup's sweep
	require.DirExists(t, trashDir)
}

func TestSweepLocalCacheTrash(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	srv := &Server{backend: backend{rootDir: rootDir}}

	trashA := filepath.Join(rootDir, workerTrashPrefix+"a")
	trashB := filepath.Join(rootDir, workerTrashPrefix+"b")
	writeTrashFixtureTree(t, trashA)
	writeTrashFixtureTree(t, trashB)
	keep := filepath.Join(rootDir, "worker")
	writeTrashFixtureTree(t, keep)

	trashDirs, err := findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	srv.sweepLocalCacheTrash(context.Background(), trashDirs)

	require.NoDirExists(t, trashA)
	require.NoDirExists(t, trashB)
	require.DirExists(t, keep)
}

func TestStartLocalCacheTrashSweeperBlocksUnderDiskPressure(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, workerTrashPrefix+"1")
	writeTrashFixtureTree(t, trashDir)

	dstat, err := disk.GetDiskStat(rootDir)
	require.NoError(t, err)
	srv := &Server{
		backend: backend{
			rootDir: rootDir,
			workerGCPolicies: []dagqlCachePrunePolicy{
				// More than the filesystem can provide, so concurrent disk activity
				// cannot make the pressure condition false between disk stat calls.
				{MinFreeSpace: dstat.Total + 1},
			},
		},
		shutdownCtx: context.Background(),
	}

	srv.startLocalCacheTrashSweeper()

	// The call does not return until the trash is removed, ensuring startup
	// has reclaimed space before the engine begins creating files again.
	require.NoDirExists(t, trashDir)
}

// A previous engine's disk temp mounts go to the trash, which the sweeper
// removes; with none, nothing happens.
func TestMoveDiskTempMountsToTrash(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	tempMounts := filepath.Join(rootDir, core.DiskTempMountDir)
	writeTrashFixtureTree(t, filepath.Join(tempMounts, "123"))

	moveDiskTempMountsToTrash(rootDir)
	require.NoDirExists(t, tempMounts)
	trashDirs, err := findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.Len(t, trashDirs, 1)
	require.FileExists(t, filepath.Join(trashDirs[0], "123", "metadata.db"))

	srv := &Server{backend: backend{rootDir: rootDir}}
	srv.sweepLocalCacheTrash(context.Background(), trashDirs)
	require.NoDirExists(t, trashDirs[0])

	moveDiskTempMountsToTrash(rootDir)
	trashDirs, err = findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.Empty(t, trashDirs)
}

// The content-hash trees a previous engine left under the worker root go to
// the trash in the engine's root, where the sweeper finds it, rather than
// being deleted inline at startup; with none, nothing happens.
func TestMoveContentHashTreesToTrash(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trees := filepath.Join(rootDir, "worker", "contenthash")
	require.NoError(t, os.MkdirAll(filepath.Join(trees, "trees-1"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(trees, "trees-1", "SNAPSHOT"), []byte("tree"), 0o600))

	moveContentHashTreesToTrash(context.Background(), rootDir, trees, nil)
	require.NoDirExists(t, trees)
	trashDirs, err := findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.Len(t, trashDirs, 1)
	require.FileExists(t, filepath.Join(trashDirs[0], "trees-1", "SNAPSHOT"))

	srv := &Server{backend: backend{rootDir: rootDir}}
	srv.sweepLocalCacheTrash(context.Background(), trashDirs)
	require.NoDirExists(t, trashDirs[0])

	moveContentHashTreesToTrash(context.Background(), rootDir, trees, nil)
	trashDirs, err = findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.Empty(t, trashDirs)
}

// Under disk pressure, the trees are removed before startup goes on: the
// checkpoint's trees, written again, need the room.
func TestMoveContentHashTreesToTrashUnderDiskPressure(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trees := filepath.Join(rootDir, "worker", "contenthash")
	require.NoError(t, os.MkdirAll(filepath.Join(trees, "trees-1"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(trees, "trees-1", "SNAPSHOT"), []byte("tree"), 0o600))
	dstat, err := disk.GetDiskStat(rootDir)
	require.NoError(t, err)

	moveContentHashTreesToTrash(context.Background(), rootDir, trees, []dagqlCachePrunePolicy{
		// More than the filesystem can provide.
		{MinFreeSpace: dstat.Total + 1},
	})
	require.NoDirExists(t, trees)
	trashDirs, err := findLocalCacheTrashDirs(rootDir)
	require.NoError(t, err)
	require.Empty(t, trashDirs)
}
