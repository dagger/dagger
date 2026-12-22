package gitutil

import (
	"cmp"
	"fmt"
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
}

// WithReadWrite is v with paths it can read and write too.
func (v View) WithReadWrite(paths ...string) View {
	return View{
		ReadOnly:  slices.Clone(v.ReadOnly),
		ReadWrite: append(slices.Clone(v.ReadWrite), paths...),
	}
}

// WithConfinement runs the git commands in a view of the paths of v, which c
// builds for each command. The paths are the only part of the engine's
// filesystem that a command sees.
func WithConfinement(c *Confiner, v View) Option {
	return func(b *GitCLI) {
		b.confined = true
		b.confiner = c
		b.view = v
	}
}

// View is the view that the commands of cli run in, if they run in one.
func (cli *GitCLI) View() (View, bool) {
	return cli.view, cli.confined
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
