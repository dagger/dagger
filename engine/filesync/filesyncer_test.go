package filesync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/engine/client"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
)

// The parent sync recreates a target directory's parents before the target
// is synced. It must read the client's filesystem along that parent chain and
// nowhere else, whatever characters the parents' names hold: it used to pass
// the target path as a glob pattern, and a pattern character in it sent the
// client walking its whole filesystem from /, where an entry it couldn't read
// (a /proc entry, in CI) failed the upload.
func TestSyncParentDirsReadsOnlyTheParentChain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	root := t.TempDir()
	target := filepath.Join(root, "a^b", "[x]", "target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "file.txt"), []byte("content"), 0o600))
	// Directories the client can't walk: one beside the parent chain, and one
	// in the target, whose contents the parent sync must not read either.
	makeUnwalkableDir(t, filepath.Join(root, "a^b", "beside"))
	makeUnwalkableDir(t, filepath.Join(target, "inside"))

	mirror := t.TempDir()
	syncer := &FileSyncer{}
	conn := serveFilesync(t, client.FilesyncSource{})
	require.NoError(t, syncer.syncParentDirs(ctx, NewMirrorSharedState(mirror), conn, target, ""))

	for dir := target; dir != "/"; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(mirror, dir))
		require.NoError(t, err)
		require.True(t, info.IsDir(), dir)
	}
	entries, err := os.ReadDir(filepath.Join(mirror, target))
	require.NoError(t, err)
	require.Empty(t, entries, "the parent sync copied the target's contents")
}

// makeUnwalkableDir creates dir with a chain of subdirectories beneath it
// whose path is longer than PATH_MAX, so that walking it fails with
// ENAMETOOLONG: not a permission error, which a walk would skip.
func makeUnwalkableDir(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Mkdir(dir, 0o755))
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_RDONLY, 0)
	require.NoError(t, err)
	name := strings.Repeat("d", 255)
	for depth := len(dir); depth <= unix.PathMax; depth += len(name) + 1 {
		require.NoError(t, unix.Mkdirat(fd, name, 0o755))
		next, err := unix.Openat(fd, name, unix.O_DIRECTORY|unix.O_RDONLY, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next
	}
	require.NoError(t, unix.Close(fd))
}

// A parent that an earlier upload left in the mirror as a symlink, and that
// the client now has as a directory, is replaced by a directory holding the
// rest of the chain. The chain beneath the old symlink isn't read through it,
// even when what it points to matches the client's.
func TestSyncParentDirsReplacesMirrorSymlinkInChain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	root := t.TempDir()
	target := filepath.Join(root, "link", "target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	info, err := os.Stat(target)
	require.NoError(t, err)

	mirror := t.TempDir()
	mirrorRoot := filepath.Join(mirror, root)
	behindLink := filepath.Join(mirrorRoot, "real", "target")
	require.NoError(t, os.MkdirAll(behindLink, 0o755))
	require.NoError(t, os.Chmod(behindLink, info.Mode().Perm()))
	require.NoError(t, os.Chtimes(behindLink, info.ModTime(), info.ModTime()))
	require.NoError(t, os.Symlink("real", filepath.Join(mirrorRoot, "link")))

	syncer := &FileSyncer{}
	conn := serveFilesync(t, client.FilesyncSource{})
	require.NoError(t, syncer.syncParentDirs(ctx, NewMirrorSharedState(mirror), conn, target, ""))

	for _, dir := range []string{filepath.Join(mirrorRoot, "link"), filepath.Join(mirrorRoot, "link", "target")} {
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		require.True(t, info.IsDir(), dir)
	}
}

// A directory read at a path relative to the synced root, as a gitignore read
// of a workspace subdirectory does, must not change the parent sync. The
// relative path used to reach the parent sync, whose paths are relative to the
// mirror's root, and a parent whose path began with the relative path's text
// (a workspace under /mnt reading its "m" directory) crashed the engine.
func TestSnapshotRelativePathPrefixingAParent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	root := t.TempDir()
	firstParent, _, _ := strings.Cut(strings.TrimPrefix(root, "/"), "/")
	relPath := firstParent[:1]
	require.NoError(t, os.Mkdir(filepath.Join(root, relPath), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, relPath, "file.txt"), []byte("content"), 0o600))

	store := testutil.NewStore(t)
	syncer := NewFileSyncer(FileSyncerOpt{CacheAccessor: store.Manager})
	mirror := NewMirrorSharedState(t.TempDir())
	conn := serveFilesync(t, client.FilesyncSource{})

	// Twice: the second sync finds the parents unchanged in the mirror, as
	// the crash that was seen did.
	for range 2 {
		ctx, releaseOp, err := bkcache.WithLazyLease(ctx, store.Leases, bkcache.MakeTemporary)
		require.NoError(t, err)
		ref, _, err := syncer.Snapshot(ctx, mirror, conn, root, SnapshotOpts{
			IncludePatterns: []string{"!*", relPath},
			RelativePath:    relPath,
		})
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(testutil.Root(t, ref), "file.txt"))
		require.NoError(t, err)
		require.Equal(t, "content", string(got))
		require.NoError(t, ref.Release(context.Background()))
		require.NoError(t, releaseOp(context.Background()))
	}
}

// A warm mirror must not hide a same-size edit when a tool restores mtime.
// Exercise the client walk, wire format, mirror and immutable snapshot together.
func TestSnapshotPreservedModTime(t *testing.T) {
	root := writeTree(t, map[string]string{"selected.txt": "selected-v2"})
	path := filepath.Join(root, "selected.txt")
	mtime := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(path, mtime, mtime))

	store := testutil.NewStore(t)
	syncer := NewFileSyncer(FileSyncerOpt{CacheAccessor: store.Manager})
	conn := serveFilesync(t, client.FilesyncSource{})
	mirror := t.TempDir()
	snapshot := func(want string) string {
		t.Helper()
		ctx, release, err := bkcache.WithLazyLease(t.Context(), store.Leases, bkcache.MakeTemporary)
		require.NoError(t, err)
		// Reopen the mirror to rule out reliance on in-memory state.
		ref, dgst, err := syncer.Snapshot(ctx, NewMirrorSharedState(mirror), conn, root, SnapshotOpts{})
		require.NoError(t, err)
		defer func() {
			require.NoError(t, ref.Release(context.Background()))
			require.NoError(t, release(context.Background()))
		}()
		assertSyncedFile(t, ref, "selected.txt", want)
		return dgst.String()
	}

	before := snapshot("selected-v2")
	require.NoError(t, os.WriteFile(path, []byte("selected-v3"), 0o644))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	after := snapshot("selected-v3")
	require.NotEqual(t, before, after)
	require.Equal(t, after, snapshot("selected-v3"))

	// Replacing the file without changing its bytes must leave its digest alone.
	replacement := filepath.Join(root, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("selected-v3"), 0o644))
	require.NoError(t, os.Chtimes(replacement, mtime, mtime))
	require.NoError(t, os.Rename(replacement, path))
	require.Equal(t, after, snapshot("selected-v3"))
}
