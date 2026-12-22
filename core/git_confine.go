package core

import (
	"bytes"
	"context"
	"errors"
	"os/exec"

	"github.com/dagger/dagger/util/gitutil"
)

// testGitConfiner runs the Git commands of unit tests, which have no engine to
// make a view. It is nil outside tests, so a command without an engine fails.
var testGitConfiner gitutil.Confiner

// gitConfiner is the Confiner of the engine that ctx belongs to: it runs Git
// commands in a view of the paths they declare, and nothing else of the
// engine's filesystem. Without an engine there is none, and the commands that
// need it fail instead of running outside a view.
func gitConfiner(ctx context.Context) gitutil.Confiner {
	if query, err := CurrentQuery(ctx); err == nil {
		if confiner := query.GitConfiner(); confiner != nil {
			return confiner
		}
	}
	return testGitConfiner
}

type gitViewKey struct{}

// withGitView is ctx with the paths of v, which the git commands made with it
// see besides the directory each runs in: the other directories of the
// operation, and the repositories it reads. It adds to the view that ctx
// already has.
func withGitView(ctx context.Context, v gitutil.View) context.Context {
	if outer, ok := ctx.Value(gitViewKey{}).(gitutil.View); ok {
		v = outer.WithReadOnly(v.ReadOnly...).WithReadWrite(v.ReadWrite...)
	}
	return context.WithValue(ctx, gitViewKey{}, v)
}

// gitCommand is a git command that runs in a view: the directory it runs in,
// which it can write, and the paths that its context has been given (see
// withGitView). It is used as an exec.Cmd is, except that it is not an
// os/exec command, so a pipe is made by hand.
//
// It embeds the exec.Cmd to set it up, and has its own version of every method
// of exec.Cmd that runs it (Run, Start, Wait, Output, CombinedOutput), so none
// of them runs the view's git outside a view.
type gitCommand struct {
	*exec.Cmd
	ctx  context.Context
	view gitutil.View
	done chan error
}

// newGitCommand is a git command for args that runs in dir.
func newGitCommand(ctx context.Context, dir string, args ...string) *gitCommand {
	view := gitutil.View{}
	if outer, ok := ctx.Value(gitViewKey{}).(gitutil.View); ok {
		view = outer
	}
	return &gitCommand{
		Cmd:  gitutil.ViewCommand(dir, args...),
		ctx:  ctx,
		view: view.WithReadWrite(dir),
	}
}

func (c *gitCommand) run() error {
	confiner := gitConfiner(c.ctx)
	if confiner == nil {
		return errors.New("git confinement is not available")
	}
	return confiner.Run(c.ctx, c.view, c.Cmd)
}

// Run runs the command and waits for it.
func (c *gitCommand) Run() error {
	return c.run()
}

// Start runs the command without waiting for it: Wait does.
func (c *gitCommand) Start() error {
	if c.done != nil {
		return errors.New("git command already started")
	}
	c.done = make(chan error, 1)
	go func() { c.done <- c.run() }()
	return nil
}

// Wait waits for a command that Start started.
func (c *gitCommand) Wait() error {
	if c.done == nil {
		return errors.New("git command not started")
	}
	return <-c.done
}

// Output runs the command and returns its standard output. A failure carries
// the standard error, unless the command has a place for it.
func (c *gitCommand) Output() ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("git command: Stdout already set")
	}
	var stdout bytes.Buffer
	c.Stdout = &stdout
	var stderr bytes.Buffer
	if c.Stderr == nil {
		c.Stderr = &stderr
	}
	err := c.run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && c.Stderr == &stderr {
		exit.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

// CombinedOutput runs the command and returns its standard output and standard
// error together.
func (c *gitCommand) CombinedOutput() ([]byte, error) {
	if c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("git command: Stdout or Stderr already set")
	}
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.run()
	return out.Bytes(), err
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

// gitReadable is ctx for the git commands that read the repository of source,
// a fetch from its URL say: they see the paths that source sees, or the
// directory of its repository when it is the engine's own, a mirror of a
// remote.
func gitReadable(ctx context.Context, source *gitutil.GitCLI) (context.Context, error) {
	paths := source.ViewPaths()
	if len(paths) == 0 {
		gitDir, err := source.GitDir(ctx)
		if err != nil {
			return ctx, err
		}
		paths = []string{gitDir}
	}
	return withGitView(ctx, gitutil.View{ReadOnly: paths}), nil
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
