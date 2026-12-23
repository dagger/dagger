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

	for name, confiner := range map[string]Confiner{
		"no confiner":              nil,
		"no clean mount namespace": NewLauncher(ctx, nil, t.TempDir(), t.TempDir()),
	} {
		t.Run(name, func(t *testing.T) {
			git := NewEngineGitCLI(WithDir(dir), WithConfinement(confiner, view))
			_, err := git.Run(ctx, "init", "-q")
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(dir, ".git"), "git ran outside a view")
		})
	}
}

// A CLI derived from a confined one keeps its view, widened by the options of
// the derivation, and reports the paths that it reads.
func TestViewPaths(t *testing.T) {
	plain := NewEngineGitCLI(WithDir("/repo"))
	require.Empty(t, plain.ViewPaths(), "a CLI that is not confined has no view")

	confined := NewEngineGitCLI(WithDir("/repo"), WithGitDir("/repo/.git"), WithConfinement(nil, View{ReadOnly: []string{"/repo"}}))
	require.Equal(t, []string{"/repo"}, confined.ViewPaths())
	require.Equal(t, []string{"/repo", "/repo/.git"}, confined.Paths())

	derived := confined.New(WithDir("/out"), WithViewReadWrite("/out"), WithViewReadOnly("/more"))
	require.ElementsMatch(t, []string{"/repo", "/more", "/out"}, derived.ViewPaths())
	require.Equal(t, []string{"/repo"}, confined.ViewPaths(), "the derivation changed the view it derives from")

	require.Empty(t, derived.New(WithoutConfinement()).ViewPaths())
}
