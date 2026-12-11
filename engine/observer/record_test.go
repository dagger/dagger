package observer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/contenthash"
)

func testTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, contents := range map[string]string{
		"sub/go.mod":      "module m\n",
		"sub/pkg/a.go":    "package pkg\n",
		"sub/pkg/b.go":    "package pkg\n",
		"sub/unread/x.go": "package unread\n",
		"outside":         "",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0o644))
	}
	require.NoError(t, os.Symlink("go.mod", filepath.Join(root, "sub/link")))
	return filepath.Join(root, "sub")
}

func testDigest(t *testing.T, root string, paths Paths) digest.Digest {
	t.Helper()
	d, err := Digest(root, func(p string) (digest.Digest, error) {
		// As core's: metadata and contents.
		info, err := os.Lstat(filepath.Join(root, p))
		if err != nil {
			return "", err
		}
		h, err := contenthash.NewFileHash(filepath.Join(root, p), info)
		if err != nil {
			return "", err
		}
		contents, err := os.ReadFile(filepath.Join(root, p))
		h.Write(contents)
		return digest.NewDigest(digest.SHA256, h), err
	}, paths)
	require.NoError(t, err)
	return d
}

func TestClassify(t *testing.T) {
	paths, err := Classify(testTree(t), "sub", Reads{
		// "sub/made/inner" is below a name the run made; "outside" and
		// "sub" are above the directory.
		Looked: []string{"outside", "sub/pkg/a.go", "sub/nothing", "sub/made", "sub/made/inner", "sub/link", "sub/go.mod/under"},
		Listed: []string{"sub", "sub/pkg", "sub/made"},
	})
	require.NoError(t, err)
	require.Equal(t, Paths{
		Looked: []string{".", "go.mod", "link", "pkg", "pkg/a.go"},
		Listed: []string{".", "pkg"},
		Absent: []string{"go.mod/under", "made", "nothing"},
	}, paths)
}

// A record holds in another directory unless what was read of it differs.
func TestDigestChangesWithWhatWasRead(t *testing.T) {
	paths := Paths{
		Looked: []string{".", "go.mod", "link", "pkg", "pkg/a.go"},
		Listed: []string{"pkg"},
		Absent: []string{"nothing"},
	}
	write := func(root, name, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0o644))
	}
	before := testDigest(t, testTree(t), paths)
	for name, tc := range map[string]struct {
		edit    func(root string)
		changed bool
	}{
		"nothing":                   {func(string) {}, false},
		"an unread file":            {func(root string) { write(root, "unread/x.go", "changed") }, false},
		"a listed file's contents":  {func(root string) { write(root, "pkg/b.go", "changed") }, false},
		"a new file nothing sought": {func(root string) { write(root, "unread/new", "") }, false},
		"a read file":               {func(root string) { write(root, "pkg/a.go", "package other\n") }, true},
		"a read file's mode":        {func(root string) { require.NoError(t, os.Chmod(filepath.Join(root, "pkg/a.go"), 0o755)) }, true},
		"the directory's mode":      {func(root string) { require.NoError(t, os.Chmod(root, 0o700)) }, true},
		"a new name where listed":   {func(root string) { write(root, "pkg/c.go", "") }, true},
		"a name gone where listed":  {func(root string) { require.NoError(t, os.Remove(filepath.Join(root, "pkg/b.go"))) }, true},
		"a read file gone":          {func(root string) { require.NoError(t, os.Remove(filepath.Join(root, "go.mod"))) }, true},
		"a sought name made":        {func(root string) { write(root, "nothing", "") }, true},
		"a link pointed elsewhere": {func(root string) {
			require.NoError(t, os.Remove(filepath.Join(root, "link")))
			require.NoError(t, os.Symlink("pkg/a.go", filepath.Join(root, "link")))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := testTree(t)
			tc.edit(root)
			if tc.changed {
				require.NotEqual(t, before, testDigest(t, root, paths))
			} else {
				require.Equal(t, before, testDigest(t, root, paths))
			}
		})
	}
}

// Where it can't tell what a path holds, there is no digest to compare.
func TestDigestFailsRatherThanGuess(t *testing.T) {
	root := testTree(t)
	// A link out of the directory is on the way to the path now.
	require.NoError(t, os.RemoveAll(filepath.Join(root, "pkg")))
	require.NoError(t, os.Symlink("/", filepath.Join(root, "pkg")))
	for _, paths := range []Paths{
		{Looked: []string{"pkg/etc"}},
		{Listed: []string{"pkg/etc"}},
		{Absent: []string{"pkg/etc"}},
	} {
		_, err := Digest(root, nil, paths)
		require.Error(t, err)
	}
	// A file that can't be digested.
	_, err := Digest(root, func(string) (digest.Digest, error) {
		return "", os.ErrPermission
	}, Paths{Looked: []string{"go.mod"}})
	require.ErrorIs(t, err, os.ErrPermission)
}

// A record can't keep a name that is not UTF-8, so it keeps none of the run's.
func TestClassifyRefusesNamesNotUTF8(t *testing.T) {
	root := testTree(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "pkg", "\xfe"), nil, 0o644))
	for _, reads := range []Reads{
		{Looked: []string{"sub/pkg/\xfe"}},
		{Looked: []string{"sub/pkg/\xff"}},
	} {
		_, err := Classify(root, "sub", reads)
		require.ErrorContains(t, err, "not UTF-8")
	}
}
