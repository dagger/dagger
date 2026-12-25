//go:build !linux

package core

import (
	"context"
	"fmt"
	"runtime"
)

func mountIntoContainer(context.Context, string, string, string) error {
	return fmt.Errorf("mount into container: not supported on %s", runtime.GOOS)
}
