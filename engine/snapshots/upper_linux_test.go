package snapshots_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	// userxattr is whether the ref's overlay mount keeps the user.overlay.
	// xattrs for itself.
	userxattr bool
}

// newUpperFixture makes a mutable ref on a parent holding one file. The
// mutable is a child of the parent, so an overlay store gives it an upper
// directory of its own, which the test writes to directly: nothing is mounted.
// prepareParent changes the root of the parent's directory before it is
// committed.
func newUpperFixture(t *testing.T, store *testutil.Store, withParent bool, prepareParent ...func(t *testing.T, root string)) *upperFixture {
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
		root, _ := mountDirs(t, store, base)
		require.NoError(t, os.WriteFile(filepath.Join(root, "base.txt"), []byte("base"), 0o644))
		for _, prepare := range prepareParent {
			prepare(t, root)
		}
		parent, err = base.Commit(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, parent.Release(context.Background())) })
	}
	child, err := store.Manager.New(ctx, parent)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, child.Release(context.Background())) })
	upper, options := mountDirs(t, store, child)
	return &upperFixture{ctx: ctx, child: child, upper: upper, userxattr: slices.Contains(options, "userxattr")}
}

// mountDirs returns the directory a mutable ref's mount writes to, which is the
// upper directory of an overlay mount or the source of a bind mount, and the
// mount's options.
func mountDirs(t *testing.T, store *testutil.Store, ref bkcache.MutableRef) (string, []string) {
	t.Helper()
	mountable, err := store.Snapshots.Mounts(context.Background(), ref.SnapshotID())
	require.NoError(t, err)
	mounts, release, err := mountable.Mount()
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	require.Len(t, mounts, 1)
	if mounts[0].Type == "bind" {
		return mounts[0].Source, mounts[0].Options
	}
	for _, opt := range mounts[0].Options {
		if dir, ok := strings.CutPrefix(opt, "upperdir="); ok {
			return dir, mounts[0].Options
		}
	}
	t.Fatalf("no upper directory in %+v", mounts[0])
	return "", nil
}

// settle waits out the granularity of the kernel's file timestamps, as the
// start of a container does between the stamp and the process's first write.
func settle() { time.Sleep(30 * time.Millisecond) }

func setxattr(t *testing.T, path, name, value string) {
	t.Helper()
	if err := unix.Setxattr(path, name, []byte(value), 0); err != nil {
		t.Skipf("the test can't set %s: %v", name, err)
	}
}

// A mutable ref nothing was written to is untouched, and so stays until
// something is: a file or a directory in it, a root's mode or owner, its
// times or its xattrs, and an entry made and removed again, which leaves
// nothing in the directory but still changed it. The xattrs that overlayfs
// keeps for itself are no write.
func TestUpperStatusOfAnOverlayRef(t *testing.T) {
	t.Parallel()
	store := testutil.NewOverlayStore(t)
	for _, tc := range []struct {
		name string
		// parent changes the root of the ref's parent.
		parent func(t *testing.T, root string)
		// write is what the process does to the ref's upper directory.
		write func(t *testing.T, f *upperFixture)
		want  bkcache.UpperStatus
	}{
		{name: "nothing is written", want: bkcache.UpperUntouched},
		{name: "a file is created", write: func(t *testing.T, f *upperFixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.upper, "new.txt"), nil, 0o644))
		}, want: bkcache.UpperWritten},
		{name: "a file of the parent is copied up", write: func(t *testing.T, f *upperFixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.upper, "base.txt"), []byte("base"), 0o600))
		}, want: bkcache.UpperWritten},
		{name: "a directory is created", write: func(t *testing.T, f *upperFixture) {
			require.NoError(t, os.Mkdir(filepath.Join(f.upper, "dir"), 0o755))
		}, want: bkcache.UpperWritten},
		{name: "an entry is created and removed", write: func(t *testing.T, f *upperFixture) {
			path := filepath.Join(f.upper, "gone.txt")
			require.NoError(t, os.WriteFile(path, nil, 0o644))
			require.NoError(t, os.Remove(path))
		}, want: bkcache.UpperWritten},
		{name: "the root's mode changes", write: func(t *testing.T, f *upperFixture) {
			info, err := os.Stat(f.upper)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(f.upper, info.Mode().Perm()^0o001))
		}, want: bkcache.UpperWritten},
		{name: "the root is given the mode it has", write: func(t *testing.T, f *upperFixture) {
			// Changes the root's ctime, and nothing the process could see.
			info, err := os.Stat(f.upper)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(f.upper, info.Mode().Perm()))
		}, want: bkcache.UpperUntouched},
		{name: "the root's owner changes", write: func(t *testing.T, f *upperFixture) {
			if err := os.Lchown(f.upper, 12345, 12345); err != nil {
				t.Skipf("the test can't change owners: %v", err)
			}
		}, want: bkcache.UpperWritten},
		{name: "the root's times change", write: func(t *testing.T, f *upperFixture) {
			when := time.Unix(1_000_000_000, 0)
			require.NoError(t, os.Chtimes(f.upper, when, when))
		}, want: bkcache.UpperWritten},
		{name: "the root gets an xattr", write: func(t *testing.T, f *upperFixture) {
			setxattr(t, f.upper, "user.upper-status", "y")
		}, want: bkcache.UpperWritten},
		{name: "the root gets an xattr that is data on this mount", write: func(t *testing.T, f *upperFixture) {
			// On a mount without userxattr, overlayfs keeps the trusted.overlay.
			// names for itself, and the user.overlay. ones are data.
			if f.userxattr {
				t.Skip("this mount keeps the user.overlay. xattrs for itself")
			}
			setxattr(t, f.upper, "user.overlay.uuid", "y")
		}, want: bkcache.UpperWritten},
		{name: "the kernel sets its uuid xattr, as a mount does", write: func(t *testing.T, f *upperFixture) {
			setxattr(t, f.upper, "trusted.overlay.uuid", "0123456789abcdef")
		}, want: bkcache.UpperUntouched},
		{name: "a whiteout is made", write: func(t *testing.T, f *upperFixture) {
			if err := unix.Mknod(filepath.Join(f.upper, "base.txt"), unix.S_IFCHR, 0); err != nil {
				t.Skipf("the store can't make whiteouts: %v", err)
			}
		}, want: bkcache.UpperWritten},
		{name: "a directory is made opaque", write: func(t *testing.T, f *upperFixture) {
			dir := filepath.Join(f.upper, "dir")
			require.NoError(t, os.Mkdir(dir, 0o755))
			setxattr(t, dir, "trusted.overlay.opaque", "y")
		}, want: bkcache.UpperWritten},

		// The prepared upper's root is not always the parent's: containerd
		// gives it the mode 0755 and the parent's owner, and no xattr.
		{name: "the parent's root has another mode", parent: func(t *testing.T, root string) {
			require.NoError(t, os.Chmod(root, 0o700))
		}, want: bkcache.UpperRootDiffers},
		{name: "the parent's root has another mode, and the process gives the root that mode", parent: func(t *testing.T, root string) {
			require.NoError(t, os.Chmod(root, 0o700))
		}, write: func(t *testing.T, f *upperFixture) {
			require.NoError(t, os.Chmod(f.upper, 0o700))
		}, want: bkcache.UpperUntouched},
		{name: "the parent's root has another mode, and the process gives the root a third", parent: func(t *testing.T, root string) {
			require.NoError(t, os.Chmod(root, 0o700))
		}, write: func(t *testing.T, f *upperFixture) {
			require.NoError(t, os.Chmod(f.upper, 0o711))
		}, want: bkcache.UpperWritten},
		{name: "the parent's root has an xattr", parent: func(t *testing.T, root string) {
			setxattr(t, root, "user.parent", "y")
		}, want: bkcache.UpperRootDiffers},
		{name: "the parent's root has an xattr, and the process sets the same", parent: func(t *testing.T, root string) {
			setxattr(t, root, "user.parent", "y")
		}, write: func(t *testing.T, f *upperFixture) {
			setxattr(t, f.upper, "user.parent", "y")
		}, want: bkcache.UpperUntouched},
		{name: "the parent's root has an xattr that overlayfs keeps for itself", parent: func(t *testing.T, root string) {
			setxattr(t, root, "trusted.overlay.impure", "y")
		}, want: bkcache.UpperUntouched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var prepare []func(*testing.T, string)
			if tc.parent != nil {
				prepare = append(prepare, tc.parent)
			}
			f := newUpperFixture(t, store, true, prepare...)
			require.NoError(t, f.child.StampUpper(f.ctx))
			settle()
			if tc.write != nil {
				tc.write(t, f)
			}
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

// A ref on the scratch snapshot is mounted by the exec as a bind of its upper
// directory, though the snapshotter describes an overlay, so it is not told
// about: its root's xattrs are all the process's.
func TestUpperStatusIsUnknownForARefOnScratch(t *testing.T) {
	t.Parallel()
	store := testutil.NewOverlayStore(t)
	ctx := context.Background()
	owner, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	ctx = leases.WithLease(ctx, owner.ID)
	t.Cleanup(func() { require.NoError(t, store.Manager.RemoveLease(context.Background(), owner.ID)) })
	scratch, err := store.Manager.Scratch(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, scratch.Release(context.Background())) })
	child, err := store.Manager.New(ctx, scratch)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, child.Release(context.Background())) })

	// The snapshotter does describe an overlay with an upper directory.
	upper, options := mountDirs(t, store, child)
	require.NotEmpty(t, upper)
	require.True(t, slices.ContainsFunc(options, func(opt string) bool { return strings.HasPrefix(opt, "upperdir=") }))

	require.NoError(t, child.StampUpper(ctx))
	setxattr(t, upper, "user.overlay.uuid", "y")
	status, err := child.UpperStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, bkcache.UpperUnknown, status)
}
