//go:build !linux

package core

import (
	"fmt"
	"runtime"
)

func bindMount(string, string) error {
	return fmt.Errorf("bind mount: not supported on %s", runtime.GOOS)
}

// detachMount does nothing: bindMount never makes a mount on this platform.
func detachMount(string) {}
