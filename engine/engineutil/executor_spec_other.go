//go:build !linux

package engineutil

import (
	"context"
	"fmt"
	"runtime"
)

func unmountFromRootfs(rootfsUnmountOps, string, bool) error {
	return fmt.Errorf("unmount from rootfs: not supported on %s", runtime.GOOS)
}

func unmountRootfs(context.Context, rootfsUnmountOps, string, string) error {
	return fmt.Errorf("unmount rootfs: not supported on %s", runtime.GOOS)
}

func setMountRecursiveReadOnly(string) error {
	return fmt.Errorf("set mount attributes: not supported on %s", runtime.GOOS)
}

func openTreeClone(string, bool) (int, error) {
	return -1, fmt.Errorf("clone mount tree: not supported on %s", runtime.GOOS)
}

func moveMountTo(int, string) error {
	return fmt.Errorf("move mount: not supported on %s", runtime.GOOS)
}

func unshareFSAttrs() error {
	return fmt.Errorf("unshare fs attrs: not supported on %s", runtime.GOOS)
}

func unshareMountNS() error {
	return fmt.Errorf("unshare mount namespace: not supported on %s", runtime.GOOS)
}

func setnsMount(int) error {
	return fmt.Errorf("setns mount namespace: not supported on %s", runtime.GOOS)
}
