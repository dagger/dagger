package core

import (
	"context"

	"github.com/dagger/dagger/util/gitutil"
)

// gitConfiner is the Confiner of the engine that ctx belongs to: it runs Git
// commands in a view of the paths they declare, and nothing else of the
// engine's filesystem. Without an engine there is none, and the commands that
// need it fail instead of running outside a view.
func gitConfiner(ctx context.Context) gitutil.Confiner {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil
	}
	return query.GitConfiner()
}

// gitViewPaths are the paths that a command sees to read the repositories of
// gits: the view of each that is confined, and the directories of each that is
// not, the engine's own, a mirror of a remote. There are none when no git is
// confined, and the command is not confined either.
func gitViewPaths(gits ...*gitutil.GitCLI) []string {
	var paths []string
	confined := false
	for _, git := range gits {
		if view, ok := git.View(); ok {
			confined = true
			paths = append(paths, view.ReadOnlyPaths()...)
		} else {
			paths = append(paths, git.Paths()...)
		}
	}
	if !confined {
		return nil
	}
	return paths
}

// gitReadingFrom is git for a command that reads the repository of source, a
// fetch from its URL say: the command sees git's own directories, which it
// writes, and the paths source sees. A source whose commands are not confined
// is the engine's own, a mirror of a remote, and git stays as it is.
func gitReadingFrom(ctx context.Context, git, source *gitutil.GitCLI) *gitutil.GitCLI {
	paths := source.ViewPaths()
	if len(paths) == 0 {
		return git
	}
	return git.New(gitutil.WithConfinement(gitConfiner(ctx), gitutil.View{
		ReadOnly:  paths,
		ReadWrite: git.Paths(),
	}))
}

// newConfinedGitCLI is a Git client whose commands see the paths of view and
// nothing else of the engine's filesystem. Use it for a repository, or a
// directory, that a client provided: the repository's own files name what Git
// reads and runs there.
func newConfinedGitCLI(ctx context.Context, view gitutil.View, opts ...gitutil.Option) *gitutil.GitCLI {
	return gitutil.NewGitCLI(append([]gitutil.Option{gitutil.WithConfinement(gitConfiner(ctx), view)}, opts...)...)
}
