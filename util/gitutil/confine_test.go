package gitutil

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A confined CLI never runs outside a view: without a Confiner to build the
// view, or with one that can't, its commands fail instead of running as the
// engine's own.
func TestConfinedCLIFailsClosed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	view := View{ReadWrite: []string{dir}}

	for name, confiner := range map[string]*Confiner{
		"no confiner":              nil,
		"no clean mount namespace": NewConfiner(ctx, nil, t.TempDir(), t.TempDir()),
	} {
		t.Run(name, func(t *testing.T) {
			git := NewGitCLI(WithDir(dir), WithConfinement(confiner, view))
			_, err := git.Run(ctx, "init", "-q")
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(dir, ".git"), "git ran outside a view")
		})
	}
}
