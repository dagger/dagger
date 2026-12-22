package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

// boundedFixture makes a directory with files in it and links in it, and a
// file beside it that the links lead to or away from. Every path is one that
// the test made.
func boundedFixture(t *testing.T) (dir, beside string) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "dir")
	beside = filepath.Join(base, "beside")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pack"), 0755))
	require.NoError(t, os.Mkdir(beside, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(beside, "file"), []byte("beside"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("inside"), 0600))
	require.NoError(t, os.Symlink("file", filepath.Join(dir, "link-in")))
	require.NoError(t, os.Symlink(filepath.Join(beside, "file"), filepath.Join(dir, "link-abs")))
	require.NoError(t, os.Symlink("../beside/file", filepath.Join(dir, "link-rel")))
	require.NoError(t, os.Symlink("../beside", filepath.Join(dir, "link-dir")))
	return dir, beside
}

func TestReadFileIn(t *testing.T) {
	dir, _ := boundedFixture(t)

	data, err := readFileIn(dir, "file")
	require.NoError(t, err)
	require.Equal(t, "inside", string(data))
	data, err = readFileIn(dir, "link-in")
	require.NoError(t, err)
	require.Equal(t, "inside", string(data), "a link that stays in the directory is followed")

	for _, rel := range []string{"link-abs", "link-rel", "link-dir/file"} {
		data, err := readFileIn(dir, rel)
		require.Error(t, err, rel)
		require.Empty(t, data, rel)
	}

	_, err = readFileIn(dir, "missing")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLstatIn(t *testing.T) {
	dir, _ := boundedFixture(t)

	info, err := lstatIn(dir, "link-abs")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "the link itself is described, not followed")

	_, err = lstatIn(dir, "link-dir/file")
	require.Error(t, err, "a link on the way that leaves the directory is not followed")
	require.NotErrorIs(t, err, os.ErrNotExist)

	_, err = lstatIn(dir, "missing")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestHasFileWithSuffixIn(t *testing.T) {
	dir, _ := boundedFixture(t)

	has, err := hasFileWithSuffixIn(dir, "pack", ".promisor")
	require.NoError(t, err)
	require.False(t, has)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pack", "a.promisor"), nil, 0600))
	has, err = hasFileWithSuffixIn(dir, "pack", ".promisor")
	require.NoError(t, err)
	require.True(t, has)

	has, err = hasFileWithSuffixIn(dir, "missing", ".promisor")
	require.NoError(t, err)
	require.False(t, has, "a directory that does not exist holds none")

	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(dir), "beside", "b.promisor"), nil, 0600))
	_, err = hasFileWithSuffixIn(dir, "link-dir", ".promisor")
	require.Error(t, err, "a directory that is a link out of the directory is not listed")
}

// The paths that a git prints are read in the directories of its view, and
// those of a git that is not confined are read as they are.
func TestGitReadFile(t *testing.T) {
	dir, beside := boundedFixture(t)
	confined := confinedTestCLI(gitutil.View{ReadOnly: []string{dir}})

	data, err := gitReadFile(confined, filepath.Join(dir, "file"))
	require.NoError(t, err)
	require.Equal(t, "inside", string(data))

	_, err = gitReadFile(confined, filepath.Join(dir, "link-abs"))
	require.Error(t, err, "a link out of the view is not followed")
	_, err = gitReadFile(confined, filepath.Join(beside, "file"))
	require.Error(t, err, "a path out of the view is not read")
	_, err = gitLstat(confined, filepath.Join(dir, "link-dir", "file"))
	require.Error(t, err)

	file, err := gitOpen(confined, filepath.Join(dir, "file"))
	require.NoError(t, err)
	require.NoError(t, file.Close())
	_, err = gitOpen(confined, filepath.Join(dir, "link-rel"))
	require.Error(t, err)

	own := gitutil.NewEngineGitCLI()
	data, err = gitReadFile(own, filepath.Join(beside, "file"))
	require.NoError(t, err)
	require.Equal(t, "beside", string(data), "the engine's own repositories are not in a view")
}

// A path that several directories of a view hold is read in the outermost one,
// where a link that stays in it is followed, whatever the order of the view.
func TestGitReadFileInNestedViewPaths(t *testing.T) {
	dir, _ := boundedFixture(t)
	pack := filepath.Join(dir, "pack")
	require.NoError(t, os.Symlink("../file", filepath.Join(pack, "link-up")))

	for _, view := range []gitutil.View{
		{ReadOnly: []string{pack, dir}},
		{ReadOnly: []string{dir, pack}},
		{ReadOnly: []string{pack}, ReadWrite: []string{dir}},
	} {
		confined := confinedTestCLI(view)
		data, err := gitReadFile(confined, filepath.Join(pack, "link-up"))
		require.NoError(t, err, "view %v", view)
		require.Equal(t, "inside", string(data))
	}
}

// A repository's own files are not read through a link that leaves it.
func TestNativeCommitGitDirIgnoresLinksOut(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	_, err := runWorkspaceCommitGit(ctx, root, nil, "init", "--bare")
	require.NoError(t, err)
	beside := t.TempDir()
	target := filepath.Join(beside, "target")
	require.NoError(t, os.WriteFile(target, []byte("not a shallow file\n"), 0600))
	require.NoError(t, os.Symlink(target, filepath.Join(root, "shallow")))

	_, err = nativeCommitGitDir(ctx, root)
	require.Error(t, err)
	require.NotErrorIs(t, err, errNativeCommitUnsupported, "the link was followed to a file that has a shallow boundary's place")
}
