//go:build linux

package core

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/util/layercopy"
	"github.com/stretchr/testify/require"
)

// gitSparseListsTree is a commit's tree written to disk, as a full checkout
// holds it, with the lists a sparse tree makes of it.
type gitSparseListsTree struct {
	root  string
	lists *GitSparseLists
}

func newGitSparseListsTree(t *testing.T, files, executables []string, symlinks map[string]string) *gitSparseListsTree {
	t.Helper()
	root := t.TempDir()
	var entries []gitSparseTestEntry
	write := func(p string, mode os.FileMode, gitMode string) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, p), []byte(p), mode))
		entries = append(entries, gitSparseTestEntry{gitMode, "o" + p, p})
	}
	for _, p := range files {
		write(p, 0o644, gitModeFile)
	}
	for _, p := range executables {
		write(p, 0o755, gitModeExecutable)
	}
	for link, target := range symlinks {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(link)), 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(root, link)))
		entries = append(entries, gitSparseTestEntry{gitModeSymlink, "o" + link, link})
	}
	return &gitSparseListsTree{root: root, lists: &GitSparseLists{m: gitSparseTestManifest(entries...)}}
}

// referenceGlob is the walk of Directory.Glob over a directory on disk, which
// the evaluation from lists must give the result of.
func referenceGlob(t *testing.T, root string, matcher *globMatcher) []string {
	t.Helper()
	paths := []string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		reported, matched, skipDir, err := matcher.visit(rel, d.IsDir())
		if err != nil {
			return err
		}
		if matched {
			paths = append(paths, reported)
		}
		if skipDir {
			return filepath.SkipDir
		}
		return nil
	}))
	return paths
}

// TestGitSparseListsGlobWalksAsTheDirectoryDoes compares the glob of a tree's
// lists with the walk of the directory that holds it, for each rule of the
// walk: the order of names, a symlink that is not entered, hidden entries, the
// directories a pattern skips, and the slash a directory gets in a view that
// has one. A path the walk leaves out or puts in another place would go
// missing from, or be added to, what a function reads.
func TestGitSparseListsGlobWalksAsTheDirectoryDoes(t *testing.T) {
	t.Parallel()
	tree := newGitSparseListsTree(t,
		[]string{
			"a/x", "a/y/z", "a.txt", "a-b", "a b.txt", ".hidden", ".dir/f", "B/c", "dir.d/file",
			"é.txt", "go.mod", "sub/go.mod", "sub/deep/main.go", "sub/deep/main_test.go", "docs/[brackets].txt",
			"vendor/x/go.mod", "odd/marker.json/inner.txt",
		},
		[]string{"bin/run.sh", "a/run.sh"},
		map[string]string{"link": "a", "flink": "a.txt", "a/up": "../a.txt", "gone": "nowhere"},
	)
	for _, pattern := range []string{
		"*", "**", "**/*", "a", "a/", "a/*", "a*", "a/**", "**/x", "**/z", "**/*.txt", "**/*.go", "*.txt", "?",
		".*", ".hidden", ".dir", ".dir/*", "[ab]*", "[!a]*", "*/*", "*/*/*", "a/y/z", "a/y", "a/y/",
		"link", "link/", "link/x", "link/*", "flink", "gone", "a/up", "dir.d/**", "dir.d", "docs/[[]brackets].txt",
		"**/go.mod", "**/deep", "sub/**/*.go", "!a", "!**/*.go", "odd/**", "**/marker.json", "**/marker.json/",
		"é.txt", "bin/*", "**/run.sh", "", ".", "nothing", "**/nothing",
	} {
		for _, useSlash := range []bool{true, false} {
			matcher, err := newGlobMatcherWithSlash(pattern, useSlash)
			if err != nil {
				// a pattern that can't be matched is the walk's error to report
				continue
			}
			got, ok := walkGitSparseGlob(context.Background(), tree.lists.m.tree, matcher)
			require.True(t, ok, "pattern %q", pattern)
			require.Equal(t, referenceGlob(t, tree.root, matcher), got, "pattern %q, slash %t", pattern, useSlash)
		}
	}
}

// TestGitSparseListsGlobCopyIsTheGlobOfTheCopy compares the glob of the files a
// copy with a filter selects, from a tree's lists, with the glob of a real copy
// of the directory: what the descendant search of a workspace's roots reads.
func TestGitSparseListsGlobCopyIsTheGlobOfTheCopy(t *testing.T) {
	t.Parallel()
	tree := newGitSparseListsTree(t,
		[]string{
			"go.mod", "package.json", "a/package.json", "a/b/package.json", "a/b/go.mod", "a/b/c/deep.txt",
			"vendor/package.json", "vendor/x/go.mod", "node_modules/m/package.json", "docs/a b/package.json",
			".dagger/modules/one/dagger.json", ".dagger/modules/one/main.go", "odd/package.json/inner.txt",
		},
		[]string{"a/run.sh"},
		map[string]string{"a/link": "b", "a/package.link": "package.json", "l/package.json": "../package.json"},
	)
	matchers := []string{"**/package.json", "**/go.mod", "**/dagger.json", "**/*", "**/nothing", "*"}
	for _, tc := range []struct {
		dir    string
		filter CopyFilter
	}{
		{"", CopyFilter{Include: []string{"**/package.json", "**/go.mod"}}},
		{"", CopyFilter{Include: []string{"**/package.json", "**/go.mod"}, Exclude: []string{"**/vendor", "**/node_modules"}}},
		{"", CopyFilter{Include: []string{"**/package.json"}, Exclude: []string{"vendor/**"}}},
		{".", CopyFilter{Include: []string{"**/dagger.json"}}},
		{"a", CopyFilter{Include: []string{"**/package.json", "**/go.mod"}}},
		{"/a/b", CopyFilter{Include: []string{"**/go.mod", "**/package.json"}}},
		{"docs", CopyFilter{Include: []string{"**/package.json"}}},
		{".dagger/modules", CopyFilter{Include: []string{"**/dagger.json"}}},
		{"", CopyFilter{Include: []string{"**/package.json"}, Exclude: []string{"a/**"}}},
		{"", CopyFilter{Include: []string{"nothing/**"}}},
		{"odd", CopyFilter{Include: []string{"**/package.json"}}},
		{"l", CopyFilter{Include: []string{"**/package.json"}}},
		// a directory the filter selects, whose files it leaves out, is in the
		// copy as an empty one
		{"", CopyFilter{Include: []string{"**/package.json"}, Exclude: []string{"**/inner.txt"}}},
		{"", CopyFilter{Include: []string{"docs"}, Exclude: []string{"docs/**"}}},
		{"a", CopyFilter{Include: []string{"b"}, Exclude: []string{"b/**"}}},
	} {
		dst := filepath.Join(t.TempDir(), "dst")
		require.NoError(t, os.Mkdir(dst, 0o755))
		copier, err := layercopy.NewCopier(layercopy.Mount{Root: dst})
		require.NoError(t, err)
		require.NoError(t, copier.Copy(context.Background(), layercopy.Mount{Root: tree.root}, path.Clean("/"+tc.dir), "/out", layercopy.CopyOptions{
			Filter:          layercopy.Filter{Include: tc.filter.Include, Exclude: tc.filter.Exclude},
			CopyDirContents: true,
			ReplaceExisting: true,
		}))
		require.NoError(t, copier.Close())
		out := filepath.Join(dst, "out")
		if _, err := os.Lstat(out); err != nil {
			require.NoError(t, os.Mkdir(out, 0o755))
		}
		for _, pattern := range matchers {
			for _, useSlash := range []bool{true, false} {
				matcher, err := newGlobMatcherWithSlash(pattern, useSlash)
				require.NoError(t, err)
				got, ok := tree.lists.globCopyWith(context.Background(), tc.dir, tc.filter, matcher)
				require.True(t, ok, "dir %q, filter %+v", tc.dir, tc.filter)
				require.Equal(t, referenceGlob(t, out, matcher), got, "dir %q, filter %+v, pattern %q, slash %t", tc.dir, tc.filter, pattern, useSlash)
			}
		}
	}
}

// TestGitSparseListsGlobCopyIsNotDecided checks what the lists leave to the full
// tree: a directory they don't have, a file in its place and a filter that
// reads ignore files.
func TestGitSparseListsGlobCopyIsNotDecided(t *testing.T) {
	t.Parallel()
	tree := newGitSparseListsTree(t, []string{"a/package.json", "go.mod"}, nil, map[string]string{"link": "a"})
	for _, tc := range []struct {
		name   string
		dir    string
		filter CopyFilter
	}{
		{"a directory the tree lacks", "no/such", CopyFilter{Include: []string{"**/package.json"}}},
		{"a file", "go.mod", CopyFilter{Include: []string{"**/package.json"}}},
		{"a symlink", "link", CopyFilter{Include: []string{"**/package.json"}}},
		{"a gitignore filter", "a", CopyFilter{Include: []string{"**/package.json"}, Gitignore: true}},
	} {
		_, ok := tree.lists.GlobCopy(context.Background(), tc.dir, tc.filter, "**/package.json")
		require.False(t, ok, tc.name)
	}
	// a pattern that can't be matched is the glob of the full tree's error
	_, ok := tree.lists.GlobCopy(context.Background(), "", CopyFilter{Include: []string{"**/package.json"}}, "[")
	require.False(t, ok, "a pattern of a copy that can't be matched")
	_, ok = tree.lists.Glob(context.Background(), "[")
	require.False(t, ok, "a pattern that can't be matched")
}

// TestGitSparseListsPathExists checks the existence a tree's lists decide, and
// the paths they leave to the full tree.
func TestGitSparseListsPathExists(t *testing.T) {
	t.Parallel()
	tree := newGitSparseListsTree(t,
		[]string{"go.mod", "sub/go.mod", "sub/deep/x.txt"},
		[]string{"bin/run.sh"},
		map[string]string{"link": "sub", "sub/flink": "go.mod"},
	)
	for _, tc := range []struct {
		path    string
		exists  bool
		decided bool
	}{
		{"go.mod", true, true},
		{"/go.mod", true, true},
		{"bin/run.sh", true, true},
		{"sub", true, true},
		{"sub/deep", true, true},
		{".", true, true},
		{"", true, true},
		{"missing", false, true},
		{"sub/missing", false, true},
		{"sub/deep/missing", false, true},
		// a path under a directory the tree lacks has nothing there
		{"missing/x", false, true},
		{"missing/a/b/c", false, true},
		{"sub/missing/x", false, true},
		{"sub/deep/missing/x/y", false, true},
		// a symlink's target isn't in the lists
		{"link", false, false},
		{"sub/flink", false, false},
		// a path under a file or a symlink isn't in a directory of the tree, and
		// a symlink can lead anywhere, whether or not the path below it is listed
		{"go.mod/x", false, false},
		{"link/go.mod", false, false},
		{"link/no/such", false, false},
		{"sub/flink/x/y", false, false},
		{"sub/deep/x.txt/y", false, false},
	} {
		exists, decided := tree.lists.PathExists(tc.path)
		require.Equal(t, tc.decided, decided, "decided %q", tc.path)
		if decided {
			require.Equal(t, tc.exists, exists, "exists %q", tc.path)
		}
	}
	// what the lists decide is what the tree on disk says, where it follows no symlink
	for _, p := range []string{"go.mod", "sub", "sub/deep", "missing", "sub/missing", "bin/run.sh", "missing/x", "sub/missing/x/y"} {
		exists, decided := tree.lists.PathExists(p)
		require.True(t, decided, p)
		_, err := os.Stat(filepath.Join(tree.root, p))
		require.Equal(t, err == nil, exists, p)
	}
}

// TestGitSparseListsPathExistsOfASearchUpwardFromAnAbsentDirectory checks a search
// for a file in each directory above one the commit doesn't have, as a module
// source's search for its configuration does: the lists answer every step of it,
// so that no full checkout is made to look for what is not there.
func TestGitSparseListsPathExistsOfASearchUpwardFromAnAbsentDirectory(t *testing.T) {
	t.Parallel()
	tree := newGitSparseListsTree(t, []string{"go.mod", "sub/go.mod"}, nil, map[string]string{"link": "sub"})
	for _, start := range []string{"missing/dir/deep", "sub/missing/dir"} {
		var found string
		for dir := start; ; dir = path.Dir(dir) {
			candidate := path.Join(dir, "go.mod")
			if dir == "." {
				candidate = "go.mod"
			}
			exists, decided := tree.lists.PathExists(candidate)
			require.True(t, decided, "%q, from %q", candidate, start)
			_, err := os.Stat(filepath.Join(tree.root, candidate))
			require.Equal(t, err == nil, exists, "%q, from %q", candidate, start)
			if exists {
				found = candidate
				break
			}
			if dir == "." {
				break
			}
		}
		require.NotEmpty(t, found, "from %q", start)
	}
}
