package macexec

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/xattr"
	"github.com/stretchr/testify/require"
)

func TestMacTerminalWorkspaceArchivePreservesMetadata(t *testing.T) {
	ctx := t.Context()
	src := t.TempDir()
	original := filepath.Join(src, "file")
	require.NoError(t, os.WriteFile(original, []byte("native"), 0600))
	require.NoError(t, os.Link(original, filepath.Join(src, "hard")))
	require.NoError(t, os.Symlink("file", filepath.Join(src, "soft")))
	stamp := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(original, stamp, stamp))
	const attributeName = "dagger.terminal.test"
	require.NoError(t, xattr.Set(original, attributeName, []byte("kept")))
	workspace, err := PrepareWorkspace(ctx, src)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, workspace.Close()) })

	var archive bytes.Buffer
	require.NoError(t, workspace.WriteArchive(&archive))
	dest := t.TempDir()
	extract := exec.CommandContext(ctx, "/usr/bin/tar", "-xpf", "-", "--no-same-owner", "--", "input.tar", "input.paths", "workspace.pl")
	extract.Dir, extract.Stdin = dest, &archive
	out, err := extract.CombinedOutput()
	require.NoError(t, err, string(out))
	stage := exec.CommandContext(ctx, "/usr/bin/perl", "workspace.pl", "--stage-only")
	stage.Dir = dest
	out, err = stage.CombinedOutput()
	require.NoError(t, err, string(out))

	root := filepath.Join(dest, "workspace")
	regular := filepath.Join(root, "file")
	info, err := os.Stat(regular)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.True(t, stamp.Equal(info.ModTime()))
	hard, err := os.Stat(filepath.Join(root, "hard"))
	require.NoError(t, err)
	require.True(t, os.SameFile(info, hard))
	target, err := os.Readlink(filepath.Join(root, "soft"))
	require.NoError(t, err)
	require.Equal(t, "file", target)
	value, err := xattr.Get(regular, attributeName)
	require.NoError(t, err)
	require.Equal(t, "kept", string(value))
}
