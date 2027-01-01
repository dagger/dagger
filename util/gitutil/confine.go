package gitutil

import (
	"cmp"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// ViewGitPath is where a View has the git binary.
	ViewGitPath = "/usr/bin/git"
	// viewPATH is the PATH of a command in a View. Git adds its own exec path.
	viewPATH = "/usr/bin"
)

// viewConfigArgs are the config of every Git command in a View. The View is
// what keeps a program named by a repository's configuration from running:
// the View has no shell for it, and hook files can't be executed. These keep
// Git from trying, so a command doesn't print a refusal for each attempt.
var viewConfigArgs = []string{
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
}

// ViewCommand is a git command for a Confiner to run in a view, in dir: its
// program is the git of the view, its PATH the view's, and its configuration
// keeps git from trying what the view can't do. The caller adds the rest of
// its environment.
func ViewCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(ViewGitPath, append(slices.Clone(viewConfigArgs), args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + viewPATH}
	return cmd
}

// View is the filesystem that a confined Git command sees. It is only the
// paths below, each at the same absolute path as in the engine, plus a private
// /tmp, /dev/null and the tools Git runs: nothing else of the engine's
// filesystem exists in it.
//
// A path is a directory or a file in the engine's filesystem. Mounts below a
// path are not part of the view.
type View struct {
	// ReadOnly paths can be read but not written.
	ReadOnly []string
	// ReadWrite paths can be read and written.
	ReadWrite []string
	// Umask is the umask of the command, if it isn't the engine's.
	Umask int
}

// WithReadWrite is v with paths it can read and write too.
func (v View) WithReadWrite(paths ...string) View {
	v.ReadOnly = slices.Clone(v.ReadOnly)
	v.ReadWrite = append(slices.Clone(v.ReadWrite), paths...)
	return v
}

// WithReadOnly is v with paths it can read too.
func (v View) WithReadOnly(paths ...string) View {
	v.ReadOnly = append(slices.Clone(v.ReadOnly), paths...)
	v.ReadWrite = slices.Clone(v.ReadWrite)
	return v
}

// ReadOnlyPaths are all the paths of v.
func (v View) ReadOnlyPaths() []string {
	return append(slices.Clone(v.ReadOnly), v.ReadWrite...)
}

// Confiner runs a command in a view of the paths of v: they are the only part
// of the engine's filesystem that the command sees. The command's program is a
// path of the view (ViewGitPath), and its working directory is in it.
type Confiner interface {
	Run(ctx context.Context, v View, cmd *exec.Cmd) error
}

// WithConfinement runs the git commands in a view of the paths of v, which c
// builds for each command. The paths are the only part of the engine's
// filesystem that a command sees. Without a Confiner, the commands fail: they
// never run outside a view.
func WithConfinement(c Confiner, v View) Option {
	return func(b *GitCLI) {
		b.confined = true
		b.confiner = c
		b.view = v
	}
}

// WithViewReadWrite adds paths that the commands of a confined CLI can read and
// write to its view. A CLI that is not confined has no view to add to.
func WithViewReadWrite(paths ...string) Option {
	return func(b *GitCLI) {
		b.view = b.view.WithReadWrite(paths...)
	}
}

// WithViewReadOnly adds paths that the commands of a confined CLI can read to
// its view. A CLI that is not confined has no view to add to.
func WithViewReadOnly(paths ...string) Option {
	return func(b *GitCLI) {
		b.view = b.view.WithReadOnly(paths...)
	}
}

// WithoutConfinement runs the commands outside any view, as the engine's own.
// Only a repository that the engine made, with a configuration of its own,
// is one to run so; never a client's.
func WithoutConfinement() Option {
	return func(b *GitCLI) {
		b.confined = false
		b.confiner = nil
		b.view = View{}
	}
}

// View is the view that the commands of cli run in, if they run in one.
func (cli *GitCLI) View() (View, bool) {
	return cli.view, cli.confined
}

// ViewPaths are the paths of the view of cli, none if its commands are not
// confined.
func (cli *GitCLI) ViewPaths() []string {
	if !cli.confined {
		return nil
	}
	return cli.view.ReadOnlyPaths()
}

// Paths are the directories that cli was made for: its working directory, work
// tree and git directory, as far as it has them.
func (cli *GitCLI) Paths() []string {
	var paths []string
	for _, p := range []string{cli.dir, cli.workTree, cli.gitDir} {
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// viewPath is a path of a View, as a clean absolute path.
type viewPath struct {
	path     string
	writable bool
}

// paths is each path of the view once, parents before the paths below them.
// A path that is both read-only and read-write is read-write.
func (v View) paths() ([]viewPath, error) {
	writable := map[string]bool{}
	add := func(paths []string, rw bool) error {
		for _, p := range paths {
			if !filepath.IsAbs(p) {
				return fmt.Errorf("git view path %q is not absolute", p)
			}
			p = filepath.Clean(p)
			if p == "/" {
				return fmt.Errorf("git view path %q is the engine's root", p)
			}
			writable[p] = writable[p] || rw
		}
		return nil
	}
	if err := add(v.ReadOnly, false); err != nil {
		return nil, err
	}
	if err := add(v.ReadWrite, true); err != nil {
		return nil, err
	}
	paths := make([]viewPath, 0, len(writable))
	for p, rw := range writable {
		paths = append(paths, viewPath{path: p, writable: rw})
	}
	slices.SortFunc(paths, func(a, b viewPath) int {
		if c := cmp.Compare(strings.Count(a.path, "/"), strings.Count(b.path, "/")); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})
	return paths, nil
}
