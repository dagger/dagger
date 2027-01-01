package workspace

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetectInitializedWorkspace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/app/dagger.toml": {},
		"/repo/.git":            {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.True(t, ws.HasGitRoot)
	require.Equal(t, "app", ws.Cwd)
	require.Equal(t, "app/dagger.toml", ws.ConfigFile)
	require.Equal(t, "app/dagger.lock", ws.LockFile)
}

func TestDetectInitializedWorkspaceFromNestedCwd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/dagger.toml": {},
		"/repo/.git":        {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app/sub")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.True(t, ws.HasGitRoot)
	require.Equal(t, "app/sub", ws.Cwd)
	require.Equal(t, "dagger.toml", ws.ConfigFile)
	require.Equal(t, "dagger.lock", ws.LockFile)
}

func TestDetectMissingConfigDoesNotChangeBoundary(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/app/.dagger":      {},
		"/repo/app/.dagger/lock": {},
		"/repo/.git":             {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app/sub")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.True(t, ws.HasGitRoot)
	require.Equal(t, "app/sub", ws.Cwd)
	require.Empty(t, ws.ConfigFile)
	require.Equal(t, "app/dagger.lock", ws.LockFile)
}

func TestDetectWithoutConfigOrLockSelectsNoLockFile(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/.git": {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.Equal(t, "app", ws.Cwd)
	require.Empty(t, ws.ConfigFile)
	require.Empty(t, ws.LockFile)
}

func TestDetectUsesExistingLockFile(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/dagger.lock": {},
		"/repo/.git":        {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app/sub")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.True(t, ws.HasGitRoot)
	require.Equal(t, "app/sub", ws.Cwd)
	require.Empty(t, ws.ConfigFile)
	require.Equal(t, "dagger.lock", ws.LockFile)
}

func TestDetectMapsExistingLegacyLockFileToCanonicalLockFile(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/repo/app/.dagger/lock": {},
		"/repo/.git":             {},
	}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app/sub")
	require.NoError(t, err)
	require.Equal(t, "/repo", ws.Root)
	require.True(t, ws.HasGitRoot)
	require.Equal(t, "app/sub", ws.Cwd)
	require.Empty(t, ws.ConfigFile)
	require.Equal(t, "app/dagger.lock", ws.LockFile)
}

func TestDetectReturnsNilWithoutGit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{}

	ws, err := Detect(ctx, fakePathExists(existing), "/repo/app")
	require.NoError(t, err)
	require.Nil(t, ws)
}

func TestDetectInRootDoesNotClaimGitRoot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]struct{}{
		"/workspace/dagger.toml": {},
	}

	ws, err := DetectInRoot(ctx, fakePathExists(existing), "/workspace/app", "/workspace")
	require.NoError(t, err)
	require.Equal(t, "/workspace", ws.Root)
	require.False(t, ws.HasGitRoot)
	require.Equal(t, "app", ws.Cwd)
	require.Equal(t, "dagger.toml", ws.ConfigFile)
	require.Equal(t, "dagger.lock", ws.LockFile)
}

func fakePathExists(existing map[string]struct{}) PathExistsFunc {
	return func(_ context.Context, path string) (string, bool, error) {
		cleanPath := filepath.Clean(path)
		if _, ok := existing[cleanPath]; ok {
			return filepath.Dir(cleanPath), true, nil
		}
		return "", false, nil
	}
}
