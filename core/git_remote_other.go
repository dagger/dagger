//go:build !linux

package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

func unshareAndRun(context.Context, *exec.Cmd, string, string, *os.File) error {
	return fmt.Errorf("run in a clean mount namespace: not supported on %s", runtime.GOOS)
}

// setPdeathsig does nothing: only the Linux build sets a parent death signal.
func setPdeathsig(*syscall.SysProcAttr) {}
