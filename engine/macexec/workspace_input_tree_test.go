package macexec

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/fakes"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/pkg/xattr"
	"github.com/stretchr/testify/require"
)

func TestMacInputTreeUploadsOnlyChangedPayload(t *testing.T) {
	env, cleanup := fakes.NewTestEnv(t)
	defer cleanup()
	cas := env.Client.GrpcClient
	src := t.TempDir()
	stable := bytes.Repeat([]byte("original file body\n"), 1<<12)
	first := []byte("original")
	second := []byte("changed")
	require.NoError(t, os.WriteFile(filepath.Join(src, "stable"), stable, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "stable-copy"), stable, 0600))
	write := func(body []byte) []digest.Digest {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(src, "changed"), body, 0600))
		workspace, err := PrepareWorkspaceTree(t.Context(), src)
		require.NoError(t, err)
		defer workspace.Close()
		require.NoFileExists(t, filepath.Join(workspace.dir, "input.tar"))
		require.Len(t, workspace.nativePayloads, 2)
		paths, metadata := workspace.reapiInputs()
		root, inputs, _, err := cas.ComputeMerkleTree(t.Context(), workspace.dir, "", "", &command.InputSpec{Inputs: paths}, metadata)
		require.NoError(t, err)
		missing, _, err := cas.UploadIfMissing(t.Context(), inputs...)
		require.NoError(t, err)
		got, exists := env.Server.CAS.Get(digest.NewFromBlob(body))
		require.True(t, exists)
		require.Equal(t, body, got)
		// Flatten the uploaded tree to prove the aliases were sent as file
		// nodes, without exposing any of their engine paths to the worker.
		dirs, err := cas.GetDirectoryTree(t.Context(), root.ToProto())
		require.NoError(t, err)
		tree := &repb.Tree{Root: &repb.Directory{}, Children: dirs}
		_, err = cas.ReadProto(t.Context(), root, tree.Root)
		require.NoError(t, err)
		outputs, err := cas.FlattenTree(tree, "")
		require.NoError(t, err)
		item := outputs[filepath.ToSlash(inputBlobPath(digest.NewFromBlob(body)))]
		require.NotNil(t, item)
		require.Empty(t, item.SymlinkTarget)
		return missing
	}
	require.Contains(t, write(first), digest.NewFromBlob(stable))
	missing := write(second)
	require.Contains(t, missing, digest.NewFromBlob(second))
	require.NotContains(t, missing, digest.NewFromBlob(stable))
	require.NotContains(t, missing, digest.NewFromBlob(first))
}

func TestMacInputTreeRestoresWritableWorkspace(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS tar implementation")
	}
	src := t.TempDir()
	tool := filepath.Join(src, "tool")
	when := time.Unix(978307200, 0)
	require.NoError(t, os.WriteFile(tool, []byte("original\n"), 0640))
	require.NoError(t, os.Chtimes(tool, when, when))
	require.NoError(t, xattr.Set(tool, "org.dagger.test", []byte{0, 5, 255}))
	require.NoError(t, os.Link(tool, filepath.Join(src, "tool-hardlink")))
	require.NoError(t, os.Symlink("/absolute/missing", filepath.Join(src, "absolute")))
	require.NoError(t, os.Symlink("tool", filepath.Join(src, "relative")))
	require.NoError(t, os.Mkdir(filepath.Join(src, "empty"), 0750))
	require.NoError(t, os.WriteFile(filepath.Join(src, strings.Repeat("long", 40)), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "removed"), nil, 0600))
	workspace, err := PrepareWorkspaceTree(t.Context(), src)
	require.NoError(t, err)
	defer workspace.Close()
	// Replace the local aliases with the regular files Buildbarn presents.
	for dg, name := range workspace.nativePayloads {
		alias := filepath.Join(workspace.dir, inputBlobPath(dg))
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		require.NoError(t, os.Remove(alias))
		require.NoError(t, os.WriteFile(alias, data, 0444))
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/perl", "workspace.pl", ".", "", string(actionBatch), "/bin/sh", "-ec", `
		test "$(stat -f %Lp tool)" = 640
		test "$(stat -f %m tool)" = 978307200
		test tool -ef tool-hardlink
		test "$(xattr -px org.dagger.test tool | tr -d '[:space:]')" = 0005FF
		test "$(readlink absolute)" = /absolute/missing
		test "$(readlink relative)" = tool
		test -d empty
		printf 'changed' > tool
		rm removed
	`)
	cmd.Dir = workspace.dir
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	contents, err := os.ReadFile(tool)
	require.NoError(t, err)
	require.Equal(t, "original\n", string(contents))
	tree := readTestWorkspaceTree(t, workspace.dir)
	dest := t.TempDir()
	require.NoError(t, tree.Extract(t.Context(), ".", dest))
	require.NoFileExists(t, filepath.Join(dest, "removed"))
	contents, err = os.ReadFile(filepath.Join(dest, "tool-hardlink"))
	require.NoError(t, err)
	require.Equal(t, "changed", string(contents))

	projected, err := tree.PrepareInput(t.Context())
	require.NoError(t, err)
	defer projected.Close()
	rebuilt, err := PrepareWorkspaceTree(t.Context(), dest)
	require.NoError(t, err)
	defer rebuilt.Close()
	require.Equal(t, rebuilt.Digest, projected.Digest)
}
