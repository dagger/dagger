//go:build !linux

package server

import (
	"fmt"
	"runtime"
)

func unshareMountNS() error {
	return fmt.Errorf("unshare mount namespace: not supported on %s", runtime.GOOS)
}
