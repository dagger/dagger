//go:build linux

package core

import "syscall"

// bindMount bind-mounts source at target.
func bindMount(source, target string) error {
	return syscall.Mount(source, target, "", syscall.MS_BIND, "")
}

// detachMount lazily unmounts target (MNT_DETACH). It ignores the error.
func detachMount(target string) {
	_ = syscall.Unmount(target, syscall.MNT_DETACH)
}
