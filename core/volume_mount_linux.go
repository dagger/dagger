//go:build linux

package core

import (
	"errors"

	ctrdmount "github.com/containerd/containerd/v2/core/mount"
	"golang.org/x/sys/unix"
)

func unmountWithDetachFallback(dir string) func() error {
	return func() error {
		if err := ctrdmount.Unmount(dir, 0); err != nil {
			if detachErr := ctrdmount.Unmount(dir, unix.MNT_DETACH); detachErr != nil {
				return errors.Join(err, detachErr)
			}
		}
		return nil
	}
}
