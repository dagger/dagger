//go:build !linux

package gitutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

// Launcher runs Git commands in a View. It only does so on Linux.
type Launcher struct{}

// NewLauncher is a Launcher, whose commands fail on this platform.
func NewLauncher(ctx context.Context, cleanMntNS *os.File, toolDir, rootDir string) *Launcher {
	return &Launcher{}
}

// Run fails: there are no views on this platform.
func (c *Launcher) Run(ctx context.Context, v View, cmd *exec.Cmd) error {
	return errors.New("git confinement is only available on linux")
}
