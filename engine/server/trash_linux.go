//go:build linux

package server

import (
	"github.com/containerd/containerd/v2/core/mount"
	"golang.org/x/sys/unix"
)

// detachMountsUnder lazily unmounts dir and every mount below it
// (MNT_DETACH).
func detachMountsUnder(dir string) error {
	return mount.UnmountRecursive(dir, unix.MNT_DETACH)
}

// detachMount lazily unmounts the mount at path (MNT_DETACH).
func detachMount(path string) error {
	return unix.Unmount(path, unix.MNT_DETACH)
}
