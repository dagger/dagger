package filesync

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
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

// makeCheckout creates a directory holding src/notes.md, with the given modes.
func makeCheckout(t *testing.T, fileMode, dirMode os.FileMode) string {
	t.Helper()
	root := writeTree(t, map[string]string{"src/notes.md": "hello"})
	require.NoError(t, os.Chmod(filepath.Join(root, "src", "notes.md"), fileMode))
	require.NoError(t, os.Chmod(filepath.Join(root, "src"), dirMode))
	return root
}

// The group write bit comes from the umask a checkout was made under: git
// writes 0664 and 0775 under umask 002, and 0644 and 0755 under 022. Two such
// checkouts mirror the same modes and sync to the same digest, on a cold mirror
// and on a warm one. World-writable entries keep their mode.
func TestSyncDigestIgnoresUmaskGroupWrite(t *testing.T) {
	t.Parallel()

	type synced struct {
		cold, warm        digest.Digest
		fileMode, dirMode os.FileMode
	}
	syncCheckout := func(fileMode, dirMode os.FileMode) (got synced) {
		t.Helper()

		root := makeCheckout(t, fileMode, dirMode)
		store := testutil.NewStore(t)
		conn := serveFilesync(t, client.FilesyncSource{})
		local, err := newLocalFS(NewMirrorSharedState(t.TempDir()), "", nil, nil, nil, "")
		require.NoError(t, err)
		ctx, releaseOp, err := bkcache.WithLazyLease(context.Background(), store.Leases, bkcache.MakeTemporary)
		require.NoError(t, err)
		defer releaseOp(context.Background())

		syncOnce := func() digest.Digest {
			ref, dgst, err := local.Sync(ctx, newRemoteFS(conn, root, nil, nil, nil, false), store.Manager, false)
			require.NoError(t, err)
			defer ref.Release(context.Background())
			file, err := os.Lstat(filepath.Join(testutil.Root(t, ref), "src", "notes.md"))
			require.NoError(t, err)
			dir, err := os.Lstat(filepath.Join(testutil.Root(t, ref), "src"))
			require.NoError(t, err)
			got.fileMode, got.dirMode = file.Mode().Perm(), dir.Mode().Perm()
			return dgst
		}
		got.cold = syncOnce()
		got.warm = syncOnce()
		return got
	}

	umask022 := syncCheckout(0o644, 0o755)
	require.Equal(t, os.FileMode(0o644), umask022.fileMode)
	require.Equal(t, os.FileMode(0o755), umask022.dirMode)
	require.Equal(t, umask022.cold, umask022.warm)
	require.Equal(t, umask022, syncCheckout(0o664, 0o775))

	worldWritable := syncCheckout(0o666, 0o777)
	require.Equal(t, os.FileMode(0o666), worldWritable.fileMode)
	require.Equal(t, os.FileMode(0o777), worldWritable.dirMode)
	require.NotEqual(t, umask022.cold, worldWritable.cold)
}

// heldFS blocks its first file read until release is closed.
type heldFS struct {
	ReadFS
	reading, release chan struct{}
	once             sync.Once
}

func (fs *heldFS) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	fs.once.Do(func() { close(fs.reading) })
	<-fs.release
	return fs.ReadFS.ReadFile(ctx, path)
}

// A sync of a directory and the parent sync of a directory inside it can
// overlap, and both write that directory to the mirror. They have to agree on
// its mode, or the second fails as if the client had changed it meanwhile.
func TestOverlappingSyncsAgreeOnGroupWritableDir(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	root := makeCheckout(t, 0o664, 0o775)
	store := testutil.NewStore(t)
	conn := serveFilesync(t, client.FilesyncSource{})
	mirror := NewMirrorSharedState(t.TempDir())
	syncer := NewFileSyncer(FileSyncerOpt{CacheAccessor: store.Manager})
	ctx, releaseOp, err := bkcache.WithLazyLease(ctx, store.Leases, bkcache.MakeTemporary)
	require.NoError(t, err)
	defer releaseOp(context.Background())

	require.NoError(t, syncer.syncParentDirs(ctx, mirror, conn, root, ""))
	local, err := newLocalFS(mirror, root, nil, nil, nil, "")
	require.NoError(t, err)
	held := &heldFS{
		ReadFS:  newRemoteFS(conn, root, nil, nil, nil, false),
		reading: make(chan struct{}),
		release: make(chan struct{}),
	}
	outer := make(chan error, 1)
	go func() {
		ref, _, err := local.Sync(ctx, held, store.Manager, false)
		if err == nil {
			err = ref.Release(context.Background())
		}
		outer <- err
	}()

	select {
	case <-held.reading:
	case err := <-outer:
		require.FailNow(t, "the outer sync ended before reading a file", "%v", err)
	}
	inner := syncer.syncParentDirs(ctx, mirror, conn, filepath.Join(root, "src"), "")
	close(held.release)
	require.NoError(t, inner)
	require.NoError(t, <-outer)
}
