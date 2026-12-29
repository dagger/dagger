//go:build !linux

package engineutil

import (
	"fmt"
	"runtime"
)

// getTHPMode always fails: startWithTHP then starts the runtime with no mode
// change, as it does on a kernel without the mode.
func getTHPMode() (int, error) {
	return 0, fmt.Errorf("get transparent huge page mode: not supported on %s", runtime.GOOS)
}

func setTHPMode(int) error {
	return fmt.Errorf("set transparent huge page mode: not supported on %s", runtime.GOOS)
}
