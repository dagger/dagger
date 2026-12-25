//go:build linux

package engineutil

import (
	"context"
	"errors"

	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"golang.org/x/sys/unix"
)

// unmountFromRootfs undoes a mount the executor made into a container rootfs.
// A recursive bind is first detached with MNT_DETACH, which takes its whole
// subtree in one syscall, as moby's mount.RecursiveUnmount does.
// UnmountRecursive is only the fallback: it parses the entire mount table,
// which is large when many containers are running, and every read of the
// table holds the kernel's mount lock.
func unmountFromRootfs(ops rootfsUnmountOps, dstPath string, recursive bool) error {
	if !recursive {
		return ops.unmount(dstPath, 0)
	}
	if err := ops.unmountSyscall(dstPath, unix.MNT_DETACH); err == nil {
		return nil
	}
	return ops.unmountRecursive(dstPath, 0)
}

// unmountRootfs unmounts an exec's rootfs once the exec is done, detaching it
// instead if it is still busy after containerd's EBUSY retries (#14744). The
// exec's processes only ever see a clone of this mount, so whatever holds it
// is outside the exec and won't be waited out; failing the exec over it would
// also leak the mount for the engine's lifetime. A detached mount is gone from
// the engine's namespace at once, and the kernel frees it when the holder lets
// go.
func unmountRootfs(ctx context.Context, ops rootfsUnmountOps, execID, rootfsPath string) error {
	err := ops.unmount(rootfsPath, 0)
	if !errors.Is(err, unix.EBUSY) {
		return err
	}
	if detachErr := ops.unmountSyscall(rootfsPath, unix.MNT_DETACH); detachErr != nil {
		return errors.Join(err, detachErr)
	}
	bklog.G(ctx).WithError(err).
		WithField("id", execID).
		WithField("rootfs", rootfsPath).
		Warn("rootfs still busy after unmount retries, detached it")
	return nil
}

// setMountRecursiveReadOnly makes the mount at path, and every mount below
// it, read-only.
func setMountRecursiveReadOnly(path string) error {
	return unix.MountSetattr(unix.AT_FDCWD, path, unix.AT_RECURSIVE, &unix.MountAttr{
		Attr_set: unix.MOUNT_ATTR_RDONLY,
	})
}

// openTreeClone returns a close-on-exec file descriptor for a detached clone
// of the mount at path. If recursive, the clone holds the whole mount tree.
func openTreeClone(path string, recursive bool) (int, error) {
	if recursive {
		return unix.OpenTree(unix.AT_FDCWD, path, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	}
	return unix.OpenTree(unix.AT_FDCWD, path, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
}

// moveMountTo attaches the detached mount that fd refers to at path.
func moveMountTo(fd int, path string) error {
	return unix.MoveMount(fd, "", unix.AT_FDCWD, path, unix.MOVE_MOUNT_F_EMPTY_PATH)
}

// unshareFSAttrs stops the calling thread from sharing its filesystem
// attributes (CLONE_FS) with the rest of the process.
func unshareFSAttrs() error {
	return unix.Unshare(unix.CLONE_FS)
}

// unshareMountNS moves the calling thread into a new mount namespace.
func unshareMountNS() error {
	return unix.Unshare(unix.CLONE_NEWNS)
}

// setnsMount moves the calling thread into the mount namespace that fd refers
// to.
func setnsMount(fd int) error {
	return unix.Setns(fd, unix.CLONE_NEWNS)
}
