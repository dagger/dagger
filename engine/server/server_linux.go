//go:build linux

package server

import "golang.org/x/sys/unix"

// unshareMountNS moves the calling thread into a new mount namespace.
func unshareMountNS() error {
	return unix.Unshare(unix.CLONE_NEWNS)
}
