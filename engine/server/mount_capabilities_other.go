//go:build !linux

package server

import (
	"fmt"
	"runtime"
)

func probeRecursiveReadOnlyMounts() (bool, error) {
	return false, fmt.Errorf("recursive read-only mounts: not supported on %s", runtime.GOOS)
}
