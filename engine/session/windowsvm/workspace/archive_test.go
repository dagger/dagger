package workspace

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkspaceRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "build"), 0755))
	data := bytes.Repeat([]byte{0, 1, 2, 255}, (1<<20)+10)
	require.NoError(t, os.WriteFile(filepath.Join(src, "build", "app.exe"), data, 0600))
	var buf bytes.Buffer
	require.NoError(t, Pack(t.Context(), src, &buf))
	require.NoError(t, Extract(t.Context(), dst, &buf))
	got, err := os.ReadFile(filepath.Join(dst, "build", "app.exe"))
	require.NoError(t, err)
	require.Equal(t, data, got)
}
func TestWorkspacePaths(t *testing.T) {
	p, err := Path("src", `..\build\app.exe`)
	require.NoError(t, err)
	require.Equal(t, "build/app.exe", p)
	for _, bad := range []string{"../escape", "/absolute", `C:\Windows`, `\\server\share`, "file:stream", "bad. ", "bad\x00"} {
		_, err := Path(".", bad)
		require.Error(t, err, bad)
	}
	for _, h := range []tar.Header{{Name: "../escape"}, {Name: "C:/x"}, {Name: "symlink", Typeflag: tar.TypeSymlink, Linkname: "../outside"}, {Name: "link", Typeflag: tar.TypeLink, Linkname: "../outside"}} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		require.NoError(t, tw.WriteHeader(&h))
		require.NoError(t, tw.Close())
		require.Error(t, Extract(t.Context(), t.TempDir(), &buf))
	}
}
func TestCaseCollision(t *testing.T) {
	seen := names{}
	require.NoError(t, seen.add("Src/Build.cs"))
	require.Error(t, seen.add("src/Second.cs"))
	require.Error(t, seen.add("Src/build.cs"))
}
