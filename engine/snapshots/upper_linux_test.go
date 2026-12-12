package snapshots_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// upperFixture is a mutable ref over one parent, with the directory its
// writes land in.
type upperFixture struct {
	ctx   context.Context
	child bkcache.MutableRef
	upper string
}

// newUpperFixture makes a mutable ref on a parent holding one file. The
// mutable is a child of the parent, so an overlay store gives it an upper
// directory of its own, which the test writes to directly: nothing is mounted.
func newUpperFixture(t *testing.T, store *testutil.Store, withParent bool) *upperFixture {
	t.Helper()
	ctx := context.Background()
	owner, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	ctx = leases.WithLease(ctx, owner.ID)
	t.Cleanup(func() { require.NoError(t, store.Manager.RemoveLease(context.Background(), owner.ID)) })

	var parent bkcache.ImmutableRef
	if withParent {
		base, err := store.Manager.New(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(writeDir(t, store, base), "base.txt"), []byte("base"), 0o644))
		parent, err = base.Commit(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, parent.Release(context.Background())) })
	}
	child, err := store.Manager.New(ctx, parent)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, child.Release(context.Background())) })
	return &upperFixture{ctx: ctx, child: child, upper: writeDir(t, store, child)}
}

// writeDir returns the directory a mutable ref's mount writes to: the upper
// directory of an overlay mount, or the source of a bind mount.
func writeDir(t *testing.T, store *testutil.Store, ref bkcache.MutableRef) string {
	t.Helper()
	mountable, err := store.Snapshots.Mounts(context.Background(), ref.SnapshotID())
	require.NoError(t, err)
	mounts, release, err := mountable.Mount()
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	require.Len(t, mounts, 1)
	if mounts[0].Type == "bind" {
		return mounts[0].Source
	}
	for _, opt := range mounts[0].Options {
		if dir, ok := strings.CutPrefix(opt, "upperdir="); ok {
			return dir
		}
	}
	t.Fatalf("no upper directory in %+v", mounts[0])
	return ""
}

// settle waits out the granularity of the kernel's file timestamps, as the
// start of a container does between the stamp and the process's first write.
func settle() { time.Sleep(30 * time.Millisecond) }

// A mutable ref nothing was written to is untouched, and so stays until
// something is: a file or a directory in it, a root's mode or owner, its
// times or its xattrs, and an entry made and removed again, which leaves
// nothing in the directory but still changed it. The xattr that the kernel
// sets on the root when it mounts the directory is no write.
func TestUpperStatusOfAnOverlayRef(t *testing.T) {
	t.Parallel()
	store := testutil.NewOverlayStore(t)
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, upper string)
		want  bkcache.UpperStatus
	}{
		{"nothing is written", func(*testing.T, string) {}, bkcache.UpperUntouched},
		{"a file is created", func(t *testing.T, upper string) {
			require.NoError(t, os.WriteFile(filepath.Join(upper, "new.txt"), nil, 0o644))
		}, bkcache.UpperWritten},
		{"a file of the parent is copied up", func(t *testing.T, upper string) {
			require.NoError(t, os.WriteFile(filepath.Join(upper, "base.txt"), []byte("base"), 0o600))
		}, bkcache.UpperWritten},
		{"a directory is created", func(t *testing.T, upper string) {
			require.NoError(t, os.Mkdir(filepath.Join(upper, "dir"), 0o755))
		}, bkcache.UpperWritten},
		{"an entry is created and removed", func(t *testing.T, upper string) {
			path := filepath.Join(upper, "gone.txt")
			require.NoError(t, os.WriteFile(path, nil, 0o644))
			require.NoError(t, os.Remove(path))
		}, bkcache.UpperWritten},
		{"the root's mode changes", func(t *testing.T, upper string) {
			info, err := os.Stat(upper)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(upper, info.Mode().Perm()^0o001))
		}, bkcache.UpperWritten},
		{"the root's times change", func(t *testing.T, upper string) {
			when := time.Unix(1_000_000_000, 0)
			require.NoError(t, os.Chtimes(upper, when, when))
		}, bkcache.UpperWritten},
		{"the root is given the mode it has", func(t *testing.T, upper string) {
			// Changes the root's ctime, and nothing the process could see.
			info, err := os.Stat(upper)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(upper, info.Mode().Perm()))
		}, bkcache.UpperUntouched},
		{"the root's owner changes", func(t *testing.T, upper string) {
			if err := os.Lchown(upper, 12345, 12345); err != nil {
				t.Skipf("the test can't change owners: %v", err)
			}
		}, bkcache.UpperWritten},
		{"the kernel sets its uuid xattr, as a mount does", func(t *testing.T, upper string) {
			if err := unix.Setxattr(upper, "trusted.overlay.uuid", []byte("0123456789abcdef"), 0); err != nil {
				t.Skipf("the test can't set trusted xattrs: %v", err)
			}
		}, bkcache.UpperUntouched},
		{"the root gets an xattr", func(t *testing.T, upper string) {
			if err := unix.Setxattr(upper, "user.upper-status", []byte("y"), 0); err != nil {
				t.Skipf("the store's filesystem refuses user xattrs: %v", err)
			}
		}, bkcache.UpperWritten},
		{"a whiteout is made", func(t *testing.T, upper string) {
			if err := unix.Mknod(filepath.Join(upper, "base.txt"), unix.S_IFCHR, 0); err != nil {
				t.Skipf("the store can't make whiteouts: %v", err)
			}
		}, bkcache.UpperWritten},
		{"a directory is made opaque", func(t *testing.T, upper string) {
			dir := filepath.Join(upper, "dir")
			require.NoError(t, os.Mkdir(dir, 0o755))
			if err := unix.Setxattr(dir, "trusted.overlay.opaque", []byte("y"), 0); err != nil {
				t.Skipf("the store can't make directories opaque: %v", err)
			}
		}, bkcache.UpperWritten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newUpperFixture(t, store, true)
			require.NoError(t, f.child.StampUpper(f.ctx))
			settle()
			tc.write(t, f.upper)
			status, err := f.child.UpperStatus(f.ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, status)
		})
	}
}

// What can't be told is unknown, and the caller commits the ref: a ref that
// was never stamped, one on a snapshotter with no directory of its own writes
// (a native snapshot is a full copy of its parent), and one with no parent,
// which an overlay snapshotter prepares as a plain directory.
func TestUpperStatusIsUnknownWhenItCannotBeTold(t *testing.T) {
	t.Parallel()
	t.Run("not stamped", func(t *testing.T) {
		t.Parallel()
		f := newUpperFixture(t, testutil.NewOverlayStore(t), true)
		status, err := f.child.UpperStatus(f.ctx)
		require.NoError(t, err)
		require.Equal(t, bkcache.UpperUnknown, status)
	})
	t.Run("native snapshotter", func(t *testing.T) {
		t.Parallel()
		f := newUpperFixture(t, testutil.NewStore(t), true)
		require.NoError(t, f.child.StampUpper(f.ctx))
		status, err := f.child.UpperStatus(f.ctx)
		require.NoError(t, err)
		require.Equal(t, bkcache.UpperUnknown, status)
	})
	t.Run("no parent", func(t *testing.T) {
		t.Parallel()
		f := newUpperFixture(t, testutil.NewOverlayStore(t), false)
		require.NoError(t, f.child.StampUpper(f.ctx))
		status, err := f.child.UpperStatus(f.ctx)
		require.NoError(t, err)
		require.Equal(t, bkcache.UpperUnknown, status)
	})
}

// A ref that was released has no status.
func TestUpperStatusOfAReleasedRefFails(t *testing.T) {
	t.Parallel()
	store := testutil.NewOverlayStore(t)
	f := newUpperFixture(t, store, true)
	require.NoError(t, f.child.StampUpper(f.ctx))
	require.NoError(t, f.child.Release(f.ctx))
	_, err := f.child.UpperStatus(f.ctx)
	require.Error(t, err)
	require.Error(t, f.child.StampUpper(f.ctx))
}
