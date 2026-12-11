package core

import (
	"context"
	"os"
	"path/filepath"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// A filtered read of a host directory on an edited workspace sees the
// directory as it is on the host, as the same read without edits does: a
// directory whose files the filter selects none of is there, and empty. SDKs
// read a module directory this way before they generate into it, so `dagger
// module init --path` failed on an existing directory without Go files.
func (WorkspaceSuite) TestEditedWorkspaceFilteredReadOfExistingDirectory(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	for dir, files := range map[string]map[string]string{
		"internal/ci/runner": {"README.md": "runner"},
		"internal/ci/empty":  {},
		"internal/ci/code":   {"main.go": "package main\n"},
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(workdir, dir), 0o755))
		for name, contents := range files {
			require.NoError(t, os.WriteFile(filepath.Join(workdir, dir, name), []byte(contents), 0o644))
		}
	}

	// Each read has a query file of its own: the subtests run in parallel.
	read := func(t *testctx.T, name, selection string) (string, error) {
		query := `{ currentWorkspace { withNewFile(path: "edited.txt", contents: "edit") { ` + selection + ` } } }`
		out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", writeQueryDoc(t, workdir, name+".graphql", query))
		return string(out), err
	}

	t.Run("directory with no selected files", func(ctx context.Context, t *testctx.T) {
		out, err := read(t, "no-selected", `directory(path: "internal/ci/runner", include: ["*.go"]) { glob(pattern: "*.go") }`)
		require.NoError(t, err, out)
		require.JSONEq(t, `{"currentWorkspace":{"withNewFile":{"directory":{"glob":[]}}}}`, out)
	})

	t.Run("empty directory", func(ctx context.Context, t *testctx.T) {
		out, err := read(t, "empty", `directory(path: "internal/ci/empty", include: ["*.go"]) { entries }`)
		require.NoError(t, err, out)
		require.JSONEq(t, `{"currentWorkspace":{"withNewFile":{"directory":{"entries":[]}}}}`, out)
	})

	t.Run("from the directory as workdir", func(ctx context.Context, t *testctx.T) {
		out, err := read(t, "workdir", `withWorkdir(path: "internal/ci/runner") { directory(path: ".", include: ["*.go"]) { glob(pattern: "*.go") } }`)
		require.NoError(t, err, out)
		require.JSONEq(t, `{"currentWorkspace":{"withNewFile":{"withWorkdir":{"directory":{"glob":[]}}}}}`, out)
	})

	t.Run("directory with selected files", func(ctx context.Context, t *testctx.T) {
		out, err := read(t, "selected", `directory(path: "internal/ci/code", include: ["*.go"]) { glob(pattern: "*.go") }`)
		require.NoError(t, err, out)
		require.JSONEq(t, `{"currentWorkspace":{"withNewFile":{"directory":{"glob":["main.go"]}}}}`, out)
	})

	t.Run("directory missing from the host", func(ctx context.Context, t *testctx.T) {
		out, err := read(t, "missing", `directory(path: "internal/ci/missing", include: ["*.go"]) { glob(pattern: "*.go") }`)
		require.Error(t, err, out)
	})

	t.Run("directory the edits remove", func(ctx context.Context, t *testctx.T) {
		query := `{ currentWorkspace { withoutDirectory(path: "internal/ci/runner") { directory(path: "internal/ci/runner", include: ["*.go"]) { glob(pattern: "*.go") } } } }`
		out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", writeQueryDoc(t, workdir, "removed.graphql", query))
		require.Error(t, err, string(out))
	})
}
