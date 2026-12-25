//go:build !linux

package server

import (
	"fmt"
	"runtime"
)

func detachMountsUnder(string) error {
	return fmt.Errorf("detach mounts: not supported on %s", runtime.GOOS)
}

func detachMount(string) error {
	return fmt.Errorf("detach mount: not supported on %s", runtime.GOOS)
}
