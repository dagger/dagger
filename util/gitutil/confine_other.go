//go:build !linux

package gitutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

// Confiner runs Git commands in a View. It only does so on Linux.
type Confiner struct{}

// NewConfiner is a Confiner, whose commands fail on this platform.
func NewConfiner(ctx context.Context, cleanMntNS *os.File, toolDir, rootDir string) *Confiner {
	return &Confiner{}
}

func (c *Confiner) run(ctx context.Context, v View, cmd *exec.Cmd) error {
	return errors.New("git confinement is only available on linux")
}
