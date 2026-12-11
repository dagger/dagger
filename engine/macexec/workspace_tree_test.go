package macexec

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/stretchr/testify/require"
)

// Use the same metadata and payload digests that the worker would return via
// REAPI, without requiring a Mac provider to start the Darwin fixture.
func readTestWorkspaceTree(t *testing.T, root string) *WorkspaceTree {
	t.Helper()
	dir := filepath.Join(root, workspaceBlobs)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	outputs := make(map[string]*rc.TreeOutput)
	for _, file := range files {
		name := filepath.Join(dir, file.Name())
		dg, err := digest.NewFromFile(name)
		require.NoError(t, err)
		outputs[workspaceBlobs+"/"+file.Name()] = &rc.TreeOutput{Digest: dg}
		require.NoError(t, os.Rename(name, filepath.Join(dir, dg.Hash)))
	}
	headers, err := os.Open(filepath.Join(root, workspaceHeaders))
	require.NoError(t, err)
	records, _, _, err := indexWorkspaceHeaders(t.Context(), headers, outputs)
	require.NoError(t, err)
	require.NoError(t, headers.Close())
	require.NoError(t, writeWorkspaceIndex(root, "", records))
	tree, err := OpenWorkspaceTree(root)
	require.NoError(t, err)
	return tree
}

func TestMacWorkspaceVerifiesDownloadedPayload(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("expected data")
	expected := digest.NewFromBlob(payload)
	blobs := map[digest.Digest]*rc.TreeOutput{expected: {}}
	file := filepath.Join(dir, expected.Hash)

	require.NoError(t, os.WriteFile(file, payload, 0600))
	require.NoError(t, verifyWorkspacePayloads(t.Context(), dir, blobs))

	corrupt := []byte("tampered data")
	require.Len(t, corrupt, len(payload))
	require.NoError(t, os.WriteFile(file, corrupt, 0600))
	require.ErrorContains(t, verifyWorkspacePayloads(t.Context(), dir, blobs), "payload digest mismatch")

	require.NoError(t, os.WriteFile(file, payload[:len(payload)-1], 0600))
	require.ErrorContains(t, verifyWorkspacePayloads(t.Context(), dir, blobs), "payload digest mismatch")
}

func TestMacWorkspaceTreeReadsOnlySelectedPayloads(t *testing.T) {
	root := t.TempDir()
	vmRoot := "/private/tmp/dagger-mac-container-abc123/container"
	require.NoError(t, os.Mkdir(filepath.Join(root, workspaceBlobs), 0700))
	var meta bytes.Buffer
	w := tar.NewWriter(&meta)
	payload := []byte("executable content")
	dg := digest.NewFromBlob(payload)
	missing := digest.NewFromBlob([]byte("not present"))
	headers := []tar.Header{
		{Name: ".", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "./original", Typeflag: tar.TypeReg, Mode: 0751, Size: dg.Size},
		{Name: "./missing", Typeflag: tar.TypeReg, Mode: 0600, Size: missing.Size},
		{Name: "./subdir/", Typeflag: tar.TypeDir, Mode: 0750},
		{Name: "./subdir/hardlink", Typeflag: tar.TypeLink, Linkname: "./original", Mode: 0751},
		{Name: "./subdir/symlink", Typeflag: tar.TypeSymlink, Linkname: "hardlink"},
		{Name: "./subdir/relative", Typeflag: tar.TypeSymlink, Linkname: "../original"},
		{Name: "./subdir/absolute", Typeflag: tar.TypeSymlink, Linkname: "/original"},
		{Name: "./subdir/vm-absolute", Typeflag: tar.TypeSymlink, Linkname: vmRoot + "/original"},
		{Name: "./subdir/host-absolute", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		{Name: "./alias", Typeflag: tar.TypeSymlink, Linkname: "subdir"},
		{Name: "./outside", Typeflag: tar.TypeSymlink, Linkname: "../original"},
	}
	for _, header := range headers {
		var fragment bytes.Buffer
		tw := tar.NewWriter(&fragment)
		require.NoError(t, tw.WriteHeader(&header))
		meta.Write(fragment.Bytes())
	}
	require.NoError(t, w.Close())
	outputs := map[string]*rc.TreeOutput{
		workspaceBlobs + "/0": {Digest: dg},
		workspaceBlobs + "/1": {Digest: missing},
	}
	records, _, _, err := indexWorkspaceHeaders(t.Context(), &meta, outputs)
	require.NoError(t, err)
	require.NoError(t, writeWorkspaceIndex(root, vmRoot, records))
	require.NoError(t, os.WriteFile(filepath.Join(root, workspaceBlobs, dg.Hash), payload, 0600))
	tree, err := OpenWorkspaceTree(root)
	require.NoError(t, err)

	dest := t.TempDir()
	file := filepath.Join(dest, "file")
	require.NoError(t, tree.ExtractFile(t.Context(), "alias/symlink", file))
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, payload, content)
	for _, link := range []string{"relative", "absolute", "vm-absolute"} {
		dest := filepath.Join(dest, link)
		require.NoError(t, tree.ExtractFile(t.Context(), "subdir/"+link, dest))
		content, err := os.ReadFile(dest)
		require.NoError(t, err)
		require.Equal(t, payload, content)
	}
	info, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0751), info.Mode().Perm())
	require.Error(t, tree.ExtractFile(t.Context(), "outside", filepath.Join(dest, "outside")))
	require.Error(t, tree.ExtractFile(t.Context(), "subdir/host-absolute", filepath.Join(dest, "passwd")))
	require.Error(t, tree.ExtractFile(t.Context(), "missing", filepath.Join(dest, "missing")))

	subdir := t.TempDir()
	require.NoError(t, tree.Extract(t.Context(), "alias", subdir))
	content, err = os.ReadFile(filepath.Join(subdir, "hardlink"))
	require.NoError(t, err)
	require.Equal(t, payload, content)
	target, err := os.Readlink(filepath.Join(subdir, "symlink"))
	require.NoError(t, err)
	require.Equal(t, "hardlink", target)
}
