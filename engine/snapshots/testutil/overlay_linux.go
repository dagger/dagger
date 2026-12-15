package testutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	ctdsnapshots "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// NewOverlayStore builds a store on containerd's overlay snapshotter and its
// own applier, as the engine runs: chain imports onto it apply their layers
// apart and rebase them. The applier writes an overlay snapshot's directory
// in place and mounts nothing, so imports of layers with no whiteouts need
// no privileges.
//
// Whiteouts are device nodes, which an overlay filesystem such as a test
// container's own /tmp refuses to hold; with the privilege to mount, the
// store is then kept on a tmpfs, as an engine keeps its state on a
// filesystem of its own. CanMakeWhiteouts and CanMakeOpaque say whether the
// store can hold whiteouts and opaque directories. Only importing onto it is
// supported: Build, Root and diffs expect a native store's directories.
// OverlayTree reads what it imported.
func NewOverlayStore(t testing.TB) *Store {
	t.Helper()
	root := t.TempDir()
	if makeWhiteout(root) != nil && unix.Mount("tmpfs", root, "tmpfs", 0, "") == nil {
		t.Cleanup(func() { require.NoError(t, unix.Unmount(root, 0)) })
	}
	return newStore(t, root, "overlayfs", func(root string) (ctdsnapshots.Snapshotter, error) {
		return overlay.NewSnapshotter(root)
	})
}

const opaqueXattr = "trusted.overlay.opaque"

func makeWhiteout(dir string) error {
	path := filepath.Join(dir, "whiteout-probe")
	if err := unix.Mknod(path, unix.S_IFCHR, 0); err != nil {
		return err
	}
	return os.Remove(path)
}

// CanMakeWhiteouts reports why the store can't hold the device nodes overlay
// whiteouts are, or nil when it can, and CanMakeOpaque why it can't mark a
// directory opaque, which takes CAP_SYS_ADMIN.
func (s *Store) CanMakeWhiteouts() error {
	return makeWhiteout(s.root)
}

func (s *Store) CanMakeOpaque() error {
	dir, err := os.MkdirTemp(s.root, "opaque-probe")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return unix.Setxattr(dir, opaqueXattr, []byte("y"), 0)
}

// OverlayTree returns the tree a committed snapshot of an overlay store
// shows, merged from its layers' directories as overlayfs merges them,
// without mounting: each path, with its kind and permissions, a file's
// content and a symlink's target. A whiteout hides the path below it, and
// an opaque directory everything below it.
func OverlayTree(t testing.TB, ref bkcache.ImmutableRef) map[string]string {
	t.Helper()
	return overlayTree(t, ref, func(kind string, _ string, info os.FileInfo, detail string) string {
		if kind == "dir" {
			return fmt.Sprintf("dir %o", info.Mode().Perm())
		}
		if kind == "symlink" {
			return "symlink " + detail
		}
		return fmt.Sprintf("%s %o %s", kind, info.Mode().Perm(), detail)
	})
}

// OverlayDetailTree is OverlayTree with each entry's owner, its mode bits
// (setuid, setgid and sticky included), and its user.* extended attributes
// and POSIX ACLs as well: what a pull and a restore of one chain must show
// alike.
func OverlayDetailTree(t testing.TB, ref bkcache.ImmutableRef) map[string]string {
	t.Helper()
	return overlayTree(t, ref, func(kind string, path string, info os.FileInfo, detail string) string {
		st := info.Sys().(*syscall.Stat_t)
		entry := fmt.Sprintf("%s uid=%d gid=%d mode=%04o%s", kind, st.Uid, st.Gid, st.Mode&07777, detailXattrs(t, path))
		if detail != "" {
			entry += " " + detail
		}
		return entry
	})
}

// overlayTree is OverlayTree's merge of the snapshot's layers, with describe
// giving each entry's text: its kind, its path in its layer, its info and, for
// a file its content and for a symlink its target.
func overlayTree(t testing.TB, ref bkcache.ImmutableRef, describe func(kind, path string, info os.FileInfo, detail string) string) map[string]string {
	t.Helper()
	mounted, err := ref.Mount(context.Background(), true)
	require.NoError(t, err)
	mounts, release, err := mounted.Mount()
	require.NoError(t, err)
	if release != nil {
		defer func() { require.NoError(t, release()) }()
	}
	tree := map[string]string{}
	for _, layer := range overlayLayers(t, mounts) {
		require.NoError(t, filepath.Walk(layer, func(path string, info os.FileInfo, err error) error {
			if err != nil || path == layer {
				return err
			}
			rel, err := filepath.Rel(layer, path)
			if err != nil {
				return err
			}
			hide := func() {
				for p := range tree {
					if strings.HasPrefix(p, rel+"/") {
						delete(tree, p)
					}
				}
			}
			mode := info.Mode()
			switch {
			case mode&os.ModeCharDevice != 0 && info.Sys().(*syscall.Stat_t).Rdev == 0:
				delete(tree, rel)
				hide()
			case mode.IsDir():
				if opaque, err := isOpaque(path); err != nil {
					return err
				} else if opaque {
					hide()
				}
				tree[rel] = describe("dir", path, info, "")
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				hide()
				tree[rel] = describe("symlink", path, info, target)
			case mode.IsRegular():
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				hide()
				tree[rel] = describe("file", path, info, string(data))
			default:
				return fmt.Errorf("unexpected %s in layer %s", mode.Type(), layer)
			}
			return nil
		}))
	}
	return tree
}

// CanSetXattr reports why the store can't hold the extended attribute name
// with value on a directory, or nil when it can.
func (s *Store) CanSetXattr(name string, value []byte) error {
	dir, err := os.MkdirTemp(s.root, "xattr-probe")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return unix.Setxattr(dir, name, value, 0)
}

// OverlayModTime returns the mtime of path in the topmost layer of ref's view
// that has it.
func OverlayModTime(t testing.TB, ref bkcache.ImmutableRef, path string) time.Time {
	t.Helper()
	mounted, err := ref.Mount(context.Background(), true)
	require.NoError(t, err)
	mounts, release, err := mounted.Mount()
	require.NoError(t, err)
	if release != nil {
		defer func() { require.NoError(t, release()) }()
	}
	layers := overlayLayers(t, mounts)
	for i := len(layers) - 1; i >= 0; i-- {
		fi, err := os.Lstat(filepath.Join(layers[i], path))
		if err == nil {
			return fi.ModTime()
		}
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	t.Fatalf("no layer of the view has %s", path)
	return time.Time{}
}

// detailXattrs lists path's user.* extended attributes and its POSIX ACLs as
// " name=value" each, sorted by name: a user's value as it is, and an ACL's
// in hex.
func detailXattrs(t testing.TB, path string) string {
	t.Helper()
	size, err := unix.Llistxattr(path, nil)
	if errors.Is(err, unix.ENOTSUP) {
		return ""
	}
	require.NoError(t, err)
	if size == 0 {
		return ""
	}
	buf := make([]byte, size)
	size, err = unix.Llistxattr(path, buf)
	require.NoError(t, err)
	var names []string
	for _, name := range strings.Split(string(buf[:size]), "\x00") {
		if strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "system.posix_acl_") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var out strings.Builder
	for _, name := range names {
		value := make([]byte, 256)
		n, err := unix.Lgetxattr(path, name, value)
		require.NoError(t, err)
		if strings.HasPrefix(name, "user.") {
			fmt.Fprintf(&out, " %s=%s", name, value[:n])
		} else {
			fmt.Fprintf(&out, " %s=%x", name, value[:n])
		}
	}
	return out.String()
}

// overlayLayers returns the directories of an overlay snapshot's view,
// lowest first: one bind mount's source, or an overlay mount's lowers.
func overlayLayers(t testing.TB, mounts []mount.Mount) []string {
	t.Helper()
	require.Len(t, mounts, 1)
	switch mounts[0].Type {
	case "bind":
		return []string{mounts[0].Source}
	case "overlay":
		for _, o := range mounts[0].Options {
			if lowers, ok := strings.CutPrefix(o, "lowerdir="); ok {
				layers := strings.Split(lowers, ":")
				slices.Reverse(layers)
				return layers
			}
		}
	}
	t.Fatalf("unexpected overlay view mounts %+v", mounts)
	return nil
}

func isOpaque(path string) (bool, error) {
	buf := make([]byte, 1)
	n, err := unix.Getxattr(path, opaqueXattr, buf)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EPERM) {
		return false, nil
	}
	return err == nil && string(buf[:n]) == "y", err
}
