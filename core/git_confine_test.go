package core

import (
	"testing"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func confinedTestCLI(view gitutil.View, opts ...gitutil.Option) *gitutil.GitCLI {
	return gitutil.NewGitCLI(append([]gitutil.Option{gitutil.WithConfinement(nil, view)}, opts...)...)
}

// A command that reads the repositories of several gits sees the paths of all
// of them, and is confined unless none of them is.
func TestGitViewPaths(t *testing.T) {
	a := confinedTestCLI(gitutil.View{ReadOnly: []string{"/a"}})
	b := confinedTestCLI(gitutil.View{ReadOnly: []string{"/b"}, ReadWrite: []string{"/b/out"}})
	own := gitutil.NewGitCLI(gitutil.WithGitDir("/own/.git"))

	require.Empty(t, gitViewPaths())
	require.Equal(t, []string{"/a"}, gitViewPaths(a))
	require.Equal(t, []string{"/a", "/b", "/b/out"}, gitViewPaths(a, b))
	require.Equal(t, []string{"/a", "/own/.git"}, gitViewPaths(a, own),
		"a source of the engine's own is read in the view of a client's")
	require.Empty(t, gitViewPaths(own), "no source is confined")
}

// The git that reads a source sees what the source sees, besides its own
// directories, which it writes.
func TestGitReadingFrom(t *testing.T) {
	ctx := t.Context()
	source := confinedTestCLI(gitutil.View{ReadOnly: []string{"/client/repo"}})
	dest := gitutil.NewGitCLI(gitutil.WithDir("/tmp/dest"), gitutil.WithGitDir("/tmp/dest/.git"))

	reading := gitReadingFrom(ctx, dest, source)
	view, confined := reading.View()
	require.True(t, confined)
	require.Equal(t, []string{"/client/repo"}, view.ReadOnly)
	require.Equal(t, []string{"/tmp/dest", "/tmp/dest/.git"}, view.ReadWrite)
	_, destConfined := dest.View()
	require.False(t, destConfined, "reading changed the git it was made from")

	require.Same(t, dest, gitReadingFrom(ctx, dest, gitutil.NewGitCLI()), "the engine's own sources need no view")
}
