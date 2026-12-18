package macexec

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedMacWorkspaceWriteScope(t *testing.T) {
	id := rand.Text()
	lease := "/private/tmp/dagger-mac-" + id
	require.NoError(t, os.Mkdir(lease, 0700))
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(lease)) })
	key := make([]byte, 16)
	_, err := rand.Read(key)
	require.NoError(t, err)
	root := fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", key)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(filepath.Dir(root))) })

	// Use a writable directory owned by the test process. Only the VM
	// profile prevents the command from writing to it.
	other := t.TempDir()
	src := t.TempDir()
	require.NoError(t, os.Symlink(other, filepath.Join(src, "outside")))
	input, err := PrepareWorkspace(t.Context(), src)
	require.NoError(t, err)
	defer input.Close()
	for _, name := range []string{"workspace.pl", "input.tar", "input.paths"} {
		data, err := os.ReadFile(filepath.Join(input.dir, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(lease, name), data, 0600))
	}
	args, err := sharedWorkspaceCommand(root, id, []string{
		"/usr/bin/perl", "workspace.pl", "--container-root", root, ".", "", "shared",
		"/bin/sh", "-ec", `
			echo kept > artifact
			echo scratch > "$TMPDIR/scratch"
			if touch outside/leak; then exit 21; fi
			if touch ../sibling; then exit 22; fi
			echo done > /dev/null
		`,
	}, false)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
	cmd.Dir = lease
	cmd.Env = append(cmd.Environ(), "TMPDIR="+lease)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NoFileExists(t, filepath.Join(other, "leak"))
	require.NoDirExists(t, filepath.Dir(root))
	require.FileExists(t, filepath.Join(lease, "scratch"))
	dst := t.TempDir()
	tree := readTestWorkspaceTree(t, lease)
	require.NoError(t, tree.Extract(t.Context(), ".", dst))
	data, err := os.ReadFile(filepath.Join(dst, "artifact"))
	require.NoError(t, err)
	require.Equal(t, "kept\n", string(data))
}
