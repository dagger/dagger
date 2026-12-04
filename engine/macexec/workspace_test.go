package macexec

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMacWorkspaceDigestIncludesMetadata(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "input")
	require.NoError(t, os.WriteFile(p, []byte("contents"), 0640))
	st, err := os.Stat(p)
	require.NoError(t, err)
	digest := func() string {
		packed, err := PrepareWorkspace(t.Context(), src)
		require.NoError(t, err)
		defer packed.Close()
		return packed.Digest
	}
	original := digest()
	require.Equal(t, original, digest())
	require.NoError(t, os.Chtimes(p, st.ModTime().Add(time.Hour), st.ModTime()))
	require.Equal(t, original, digest())
	mtime := st.ModTime().Add(time.Hour)
	require.NoError(t, os.Chtimes(p, mtime, mtime))
	withTime := digest()
	require.NotEqual(t, original, withTime)
	require.NoError(t, os.Chmod(p, 0600))
	require.NotEqual(t, withTime, digest())
}

func TestMacWorkspaceDigestAcrossIndependentMounts(t *testing.T) {
	digest := func(rootTime time.Time) string {
		root := t.TempDir()
		rel := filepath.Join(root, "parent")
		require.NoError(t, os.Mkdir(rel, 0750))
		file := filepath.Join(rel, "input")
		require.NoError(t, os.WriteFile(file, []byte("same inputs"), 0640))
		require.NoError(t, os.Link(file, filepath.Join(rel, "link")))
		sameTime := time.Unix(1234, 5678)
		require.NoError(t, os.Chtimes(file, sameTime, sameTime))
		require.NoError(t, os.Chtimes(rel, sameTime, sameTime))
		require.NoError(t, os.Chtimes(root, rootTime, rootTime))
		packed, err := PrepareWorkspace(t.Context(), root)
		require.NoError(t, err)
		defer packed.Close()
		return packed.Digest
	}
	require.Equal(t, digest(time.Unix(20, 0)), digest(time.Unix(30, 0)))
}

func TestMacOutputArchiveRejectsOutOfScopeWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []tar.Header
		want    string
	}{
		{
			name: "symlink ancestor",
			entries: []tar.Header{
				{Name: "out", Typeflag: tar.TypeSymlink, Linkname: "outside"},
				{Name: "out/evil", Typeflag: tar.TypeReg},
			},
			want: "non-directory ancestor",
		},
		{
			name: "hard link target",
			entries: []tar.Header{
				{Name: "out", Typeflag: tar.TypeLink, Linkname: "../outside"},
			},
			want: "invalid hard-link target",
		},
		{
			name: "out of scope",
			entries: []tar.Header{
				{Name: "outside", Typeflag: tar.TypeReg},
			},
			want: "undeclared Mac output",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, h := range tc.entries {
				require.NoError(t, tw.WriteHeader(&h))
			}
			require.NoError(t, tw.Close())
			_, _, err := readWorkspaceOutputs(t.Context(), &buf, t.TempDir(), []string{"out"})
			require.ErrorContains(t, err, tc.want)
		})
	}
}
