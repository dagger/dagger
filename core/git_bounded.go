package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/util/gitutil"
)

// The engine reads some of a repository's files itself: shallow boundaries,
// grafts, the index. Git reads them inside a view, where a symlink that leads
// out of the directory leads nowhere. These helpers read inside a directory the
// same way: a symlink that leaves it is an error, not a path to follow.

// readFileIn reads the file rel of dir.
func readFileIn(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(rel)
}

// lstatIn is Lstat of the file rel of dir.
func lstatIn(dir, rel string) (fs.FileInfo, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Lstat(rel)
}

// hasFileWithSuffixIn reports whether the directory rel of dir holds a file
// whose name ends with suffix. A directory that does not exist holds none.
func hasFileWithSuffixIn(dir, rel, suffix string) (bool, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), suffix) {
			return true, nil
		}
	}
	return false, nil
}

// gitPathIn is the directory of git's view that holds path, and path relative
// to it. The path is one that git printed, so it is in the view of a confined
// git, and is read in that directory. ok is false for a git that is not
// confined: its repository is the engine's own, and its paths are read as they
// are.
func gitPathIn(git *gitutil.GitCLI, path string) (dir, rel string, ok bool, err error) {
	paths := git.ViewPaths()
	if len(paths) == 0 {
		return "", "", false, nil
	}
	path = filepath.Clean(path)
	// The outermost directory that holds the path, as git's reads are bounded
	// by all of them.
	found := false
	for _, p := range paths {
		p = filepath.Clean(p)
		if path != p && !strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/") {
			continue
		}
		if !found || len(p) < len(dir) {
			dir, found = p, true
		}
	}
	if !found {
		return "", "", true, fmt.Errorf("git path %q is outside the directories of its view", path)
	}
	rel, err = filepath.Rel(dir, path)
	return dir, rel, true, err
}

// gitReadFile reads the file at path, which git printed.
func gitReadFile(git *gitutil.GitCLI, path string) ([]byte, error) {
	dir, rel, ok, err := gitPathIn(git, path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return os.ReadFile(path)
	}
	return readFileIn(dir, rel)
}

// gitLstat is Lstat of the file at path, which git printed.
func gitLstat(git *gitutil.GitCLI, path string) (fs.FileInfo, error) {
	dir, rel, ok, err := gitPathIn(git, path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return os.Lstat(path)
	}
	return lstatIn(dir, rel)
}

// gitOpen opens the file at path, which git printed.
func gitOpen(git *gitutil.GitCLI, path string) (*os.File, error) {
	dir, rel, ok, err := gitPathIn(git, path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return os.Open(path)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(rel)
}

// gitHasPromisor reports whether the repository with git directory gitDir has
// a promisor pack: it is a partial clone.
func gitHasPromisor(git *gitutil.GitCLI, gitDir string) (bool, error) {
	pack := filepath.Join(gitDir, "objects", "pack")
	dir, rel, ok, err := gitPathIn(git, pack)
	if err != nil {
		return false, err
	}
	if !ok {
		dir, rel = pack, "."
	}
	return hasFileWithSuffixIn(dir, rel, ".promisor")
}
