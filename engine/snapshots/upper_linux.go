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

// upperRoot is what a mutable ref's upper directory shows of its own root: the
// root's mode, owner and modification time, and its xattrs.
type upperRoot struct {
	mode     uint32
	uid, gid uint32
	mtime    unix.Timespec
	xattrs   map[string]string
}

// upperStamp is the upper directory a mutable ref had when it was stamped,
// and its root.
type upperStamp struct {
	dir  string
	root upperRoot
}

// kernelXattrs are the xattrs overlayfs sets on the root of an upper directory
// itself when it mounts it: the filesystem's UUID. They are not writes of the
// process, and they change the root's ctime, so a ctime is no sign of one.
var kernelXattrs = map[string]bool{
	"trusted.overlay.uuid": true,
	"user.overlay.uuid":    true,
}

// StampUpper records the state of the ref's upper directory, so that
// UpperStatus can tell afterwards whether anything was written to the ref.
// It does nothing when the ref has no upper directory to look at: UpperStatus
// then reports UpperUnknown.
func (sr *mutableRef) StampUpper(ctx context.Context) error {
	dir, err := sr.upperDir(ctx)
	if err != nil || dir == "" {
		return err
	}
	root, err := readUpperRoot(dir)
	if err != nil {
		return err
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.released {
		return errors.Wrapf(errInvalid, "invalid mutable ref %p", sr)
	}
	sr.upperStamp = &upperStamp{dir: dir, root: root}
	return nil
}

// UpperStatus reports whether anything was written to the ref since
// StampUpper. The ref is untouched when its upper directory has no entry (a
// created file or directory, a copy-up of either, a whiteout and an opaque
// directory are all entries) and its root has the mode, owner, modification
// time and xattrs it had at the stamp, apart from the xattrs the kernel sets
// when it mounts the directory (kernelXattrs).
//
// The root's modification time is part of what the next exec sees of the
// mount, and an entry made and removed again moves it without leaving an entry.
// An entry the process made and removed within one tick of the kernel's
// timestamps doesn't move it, and then the mount holds what its input holds, so
// keeping the input is right. Deleting an entry the input has leaves a
// whiteout, which is an entry.
//
// The root's ctime is no part of this: the kernel changes it when it mounts the
// directory.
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
	dir, err := sr.upperDir(ctx)
	if err != nil {
		return UpperUnknown, err
	}
	if dir != stamp.dir {
		return UpperUnknown, nil
	}
	root, err := readUpperRoot(dir)
	if err != nil {
		return UpperUnknown, err
	}
	if root.mode != stamp.root.mode || root.uid != stamp.root.uid || root.gid != stamp.root.gid ||
		root.mtime != stamp.root.mtime || !maps.Equal(root.xattrs, stamp.root.xattrs) {
		return UpperWritten, nil
	}
	empty, err := isEmptyDir(dir)
	if err != nil {
		return UpperUnknown, err
	}
	if !empty {
		return UpperWritten, nil
	}
	return UpperUntouched, nil
}

// upperDir returns the upper directory of the ref's snapshot, or "" when the
// snapshot's mount isn't a single overlay mount: on another snapshotter, the
// directory is the snapshot's whole filesystem, and nothing says what was
// written to it.
func (sr *mutableRef) upperDir(ctx context.Context) (string, error) {
	mountable, err := sr.cm.Snapshotter.Mounts(ctx, sr.SnapshotID())
	if err != nil {
		return "", err
	}
	mounts, cleanup, err := mountable.Mount()
	if err != nil {
		return "", err
	}
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	if len(mounts) != 1 || mounts[0].Type != "overlay" {
		return "", nil
	}
	for _, opt := range mounts[0].Options {
		if dir, ok := strings.CutPrefix(opt, "upperdir="); ok {
			return dir, nil
		}
	}
	return "", nil
}

func readUpperRoot(dir string) (upperRoot, error) {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return upperRoot{}, &os.PathError{Op: "lstat", Path: dir, Err: err}
	}
	xattrs, err := readXattrs(dir)
	if err != nil {
		return upperRoot{}, err
	}
	return upperRoot{mode: st.Mode, uid: st.Uid, gid: st.Gid, mtime: st.Mtim, xattrs: xattrs}, nil
}

// readXattrs returns the xattrs of path with their values, without those the
// kernel sets itself.
func readXattrs(path string) (map[string]string, error) {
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
		if len(name) == 0 || kernelXattrs[string(name)] {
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
