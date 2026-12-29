//go:build !linux

package core

import (
	"fmt"
	"os"
	"runtime"
)

func openSelectionPath(*os.Root, string) (*os.File, error) {
	return nil, fmt.Errorf("open selection path: not supported on %s", runtime.GOOS)
}
