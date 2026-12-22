package core

import (
	"context"
	"os/exec"
	"testing"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/gitutil/gitutiltest"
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

// recordingConfiner runs the commands on the host's git, and keeps the views
// they were given.
type recordingConfiner struct {
	gitutiltest.HostConfiner
	views []gitutil.View
}

func (r *recordingConfiner) Run(ctx context.Context, v gitutil.View, cmd *exec.Cmd) error {
	r.views = append(r.views, v)
	return r.HostConfiner.Run(ctx, v, cmd)
}

// The view that reads the objects of several sources sees the paths of their
// gits and nothing else. The objects paths are only named by its alternates
// file, as they are a source's own git that printed them: none of them is a
// path of the view.
func TestWithGitObjectViewSeesOnlyThePathsOfItsSources(t *testing.T) {
	recorder := &recordingConfiner{}
	defer func(confiner gitutil.Confiner) { testGitConfiner = confiner }(testGitConfiner)
	testGitConfiner = recorder

	readable := []string{"/a", "/b"}
	err := withGitObjectView(t.Context(), readable, []string{"/tmp", "/c/objects"}, "sha1", func(*gitutil.GitCLI) error { return nil })
	require.NoError(t, err)
	require.NotEmpty(t, recorder.views, "no command ran in the view")
	for _, view := range recorder.views {
		require.Equal(t, readable, view.ReadOnly)
		require.Len(t, view.ReadWrite, 1, "the view's own directory")
	}
}
