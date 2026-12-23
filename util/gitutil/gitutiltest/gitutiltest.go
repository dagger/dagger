// Package gitutiltest has what the unit tests of packages that run Git need,
// where no engine makes the views that the commands run in.
package gitutiltest

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/dagger/dagger/util/gitutil"
)

// HostConfiner runs the commands on the host's git, in the directories they
// name and with no view at all. Only unit tests use it: an engine runs the
// commands in a view (see gitutil.Launcher).
type HostConfiner struct{}

var _ gitutil.Confiner = HostConfiner{}

// Run starts cmd with the host's git in place of the view's, and waits for it.
func (HostConfiner) Run(ctx context.Context, _ gitutil.View, cmd *exec.Cmd) error {
	if cmd.Path == gitutil.ViewGitPath {
		git, err := exec.LookPath("git")
		if err != nil {
			return err
		}
		cmd.Path = git
	}
	for i, kv := range cmd.Env {
		if strings.HasPrefix(kv, "PATH=") {
			cmd.Env[i] = "PATH=" + os.Getenv("PATH")
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
		case <-done:
		}
	}()
	return cmd.Wait()
}
