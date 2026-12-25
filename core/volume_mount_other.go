//go:build !linux

package core

import (
	"fmt"
	"runtime"
)

func unmountWithDetachFallback(string) func() error {
	return func() error {
		return fmt.Errorf("unmount with detach fallback: not supported on %s", runtime.GOOS)
	}
}
