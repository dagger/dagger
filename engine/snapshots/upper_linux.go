//go:build linux
// +build linux

package snapshots

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	"strings"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// rootState is what a directory shows of its own root: its mode, owner and
// modification time, and its xattrs.
type rootState struct {
	mode     uint32
	uid, gid uint32
	mtime    unix.Timespec
	xattrs   map[string]string
}

// sameAttrs reports whether a and b have the same mode, owner and xattrs.
func (a rootState) sameAttrs(b rootState) bool {
	return a.mode == b.mode && a.uid == b.uid && a.gid == b.gid && maps.Equal(a.xattrs, b.xattrs)
}

// upperMount is the directories of an overlay mount of a mutable ref's
// snapshot that UpperStatus looks at.
type upperMount struct {
	// upper is the directory the mount's writes land in.
	upper string
	// input is the top directory the mount reads below the upper: the
	// directory of the snapshot the ref was prepared on.
	input string
	// private is the prefix of the xattr names overlayfs keeps for itself on
	// this mount: names in it are neither listed nor settable through the
	// mount, so they are never a write of the process. With the userxattr
	// option, overlayfs keeps the user.overlay. names, and then the
	// trusted.overlay. ones are plain data. A process's own name that starts
	// with "overlay." after the namespace is stored with another "overlay."
	// in front of it, which is plain data too (see readXattrs).
	private string
}

// upperStamp is the state of a mutable ref's upper directory when it was
// stamped.
type upperStamp struct {
	mount upperMount
	root  rootState
}

// StampUpper records the state of the ref's upper directory, so that
// UpperStatus can tell afterwards whether anything was written to the ref.
// It does nothing when the ref has no upper directory to look at: UpperStatus
// then reports UpperUnknown.
func (sr *mutableRef) StampUpper(ctx context.Context) error {
	mnt, err := sr.upperMount(ctx)
	if err != nil || mnt.upper == "" {
		return err
	}
	root, err := readRoot(mnt.upper, mnt.private)
	if err != nil {
		return err
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.released {
		return errors.Wrapf(errInvalid, "invalid mutable ref %p", sr)
	}
	sr.upperStamp = &upperStamp{mount: mnt, root: root}
	return nil
}

// UpperStatus reports whether anything was written to the ref since
// StampUpper.
//
// The ref is written when its upper directory has an entry (a created file or
// directory, a copy-up of either, a whiteout and an opaque directory are all
// entries), or when its root's modification time moved: the next exec sees
// that time, and an entry made and removed again moves it without leaving an
// entry. An entry the process made and removed within one tick of the kernel's
// timestamps doesn't move it, and then the mount holds what its input holds,
// so keeping the input is right. Deleting an entry the input has leaves a
// whiteout, which is an entry.
//
// Otherwise the upper holds nothing, and the mount shows its root's own
// attributes, which are the upper root's, not the input's. The ref is
// untouched when the upper root's mode, owner and xattrs are the input root's.
// They aren't always: containerd gives a prepared upper root the mode 0755
// whatever its parent's is. When they differ, and are what they were at the
// stamp, the process changed nothing, but the mount shows attributes its input
// doesn't have, so the output can't be the input (UpperRootDiffers). When they
// differ and aren't what they were at the stamp, the process changed them
// (UpperWritten).
//
// The root's ctime is no part of this: the kernel changes it when it mounts the
// directory, by setting the xattr trusted.overlay.uuid on the root, which is
// private to overlayfs and so left out of the xattrs.
func (sr *mutableRef) UpperStatus(ctx context.Context) (UpperStatus, error) {
	sr.mu.Lock()
	stamp := sr.upperStamp
	released := sr.released
	sr.mu.Unlock()
	if released {
		return UpperUnknown, errors.Wrapf(errInvalid, "invalid mutable ref %p", sr)
	}
	if stamp == nil {
		return UpperUnknown, nil
	}
	mnt, err := sr.upperMount(ctx)
	if err != nil {
		return UpperUnknown, err
	}
	if mnt != stamp.mount {
		return UpperUnknown, nil
	}
	empty, err := isEmptyDir(mnt.upper)
	if err != nil {
		return UpperUnknown, err
	}
	root, err := readRoot(mnt.upper, mnt.private)
	if err != nil {
		return UpperUnknown, err
	}
	if !empty || root.mtime != stamp.root.mtime {
		return UpperWritten, nil
	}
	input, err := readRoot(mnt.input, mnt.private)
	if err != nil {
		return UpperUnknown, err
	}
	switch {
	case root.sameAttrs(input):
		return UpperUntouched, nil
	case root.sameAttrs(stamp.root):
		return UpperRootDiffers, nil
	default:
		return UpperWritten, nil
	}
}

// upperMount returns the directories of the overlay mount of the ref's
// snapshot, or the zero upperMount when the snapshot's mount isn't a single
// overlay mount with a directory of its own writes and an input to read
// below it. On another snapshotter, such as the native one, the directory
// is the snapshot's whole filesystem, and nothing says what was written to it.
func (sr *mutableRef) upperMount(ctx context.Context) (upperMount, error) {
	if sr.onScratch {
		// The exec mounts such a ref as a bind of its upper directory, not as
		// the overlay the snapshotter describes (see upperInPlace). There is
		// no overlay to keep a namespace of xattrs for itself, so every xattr
		// of the root is the process's, and its input has no root of its own.
		return upperMount{}, nil
	}
	mountable, err := sr.cm.Snapshotter.Mounts(ctx, sr.SnapshotID())
	if err != nil {
		return upperMount{}, err
	}
	mounts, cleanup, err := mountable.Mount()
	if err != nil {
		return upperMount{}, err
	}
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	if len(mounts) != 1 || mounts[0].Type != "overlay" {
		return upperMount{}, nil
	}
	mnt := upperMount{private: "trusted.overlay."}
	for _, opt := range mounts[0].Options {
		switch {
		case opt == "userxattr":
			mnt.private = "user.overlay."
		case strings.HasPrefix(opt, "upperdir="):
			mnt.upper = strings.TrimPrefix(opt, "upperdir=")
		case strings.HasPrefix(opt, "lowerdir="):
			// The first of the lower directories is the topmost.
			mnt.input, _, _ = strings.Cut(strings.TrimPrefix(opt, "lowerdir="), ":")
		}
	}
	if mnt.upper == "" || mnt.input == "" {
		return upperMount{}, nil
	}
	return mnt, nil
}

func readRoot(dir, private string) (rootState, error) {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return rootState{}, &os.PathError{Op: "lstat", Path: dir, Err: err}
	}
	xattrs, err := readXattrs(dir, private)
	if err != nil {
		return rootState{}, err
	}
	return rootState{mode: st.Mode, uid: st.Uid, gid: st.Gid, mtime: st.Mtim, xattrs: xattrs}, nil
}

// readXattrs returns the xattrs of path with their values, without those in
// the private namespace of overlayfs. Overlayfs escapes a name that a process
// sets in that namespace by putting "overlay." in front of its remainder, so a
// name that starts with the prefix and "overlay." is the process's.
func readXattrs(path, private string) (map[string]string, error) {
	var names []byte
	for size := 256; ; size *= 2 {
		names = make([]byte, size)
		n, err := unix.Llistxattr(path, names)
		if err == unix.ERANGE {
			continue
		}
		if err != nil {
			if err == unix.ENOTSUP {
				return nil, nil
			}
			return nil, &os.PathError{Op: "llistxattr", Path: path, Err: err}
		}
		names = names[:n]
		break
	}
	xattrs := map[string]string{}
	for _, name := range bytes.Split(names, []byte{0}) {
		if len(name) == 0 || isPrivateXattr(string(name), private) {
			continue
		}
		var value []byte
		for size := 256; ; size *= 2 {
			value = make([]byte, size)
			n, err := unix.Lgetxattr(path, string(name), value)
			if err == unix.ERANGE {
				continue
			}
			if err != nil {
				return nil, &os.PathError{Op: "lgetxattr", Path: path, Err: err}
			}
			value = value[:n]
			break
		}
		xattrs[string(name)] = string(value)
	}
	return xattrs, nil
}

// isPrivateXattr reports whether name is one overlayfs keeps for itself, when
// private is the prefix of such names.
func isPrivateXattr(name, private string) bool {
	return strings.HasPrefix(name, private) && !strings.HasPrefix(name, private+"overlay.")
}

func isEmptyDir(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != nil {
		if err == io.EOF {
			return true, nil
		}
		return false, err
	}
	return false, nil
}
