package client

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFilesyncCacheID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dagger")
	id, err := internalGetStableID(dir)
	require.NoError(t, err)
	require.NotEmpty(t, id)
	require.NoFileExists(t, filepath.Join(dir, "stable_client_id"))

	again, err := internalGetStableID(dir)
	require.NoError(t, err)
	require.Equal(t, id, again)

	other, err := internalGetStableID(t.TempDir())
	require.NoError(t, err)
	require.NotEqual(t, id, other)
}

func TestFilesyncCacheIDUpgrade(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "stable_client_id")
	require.NoError(t, os.WriteFile(old, []byte("existing"), 0o600))

	id, err := internalGetStableID(dir)
	require.NoError(t, err)
	require.Equal(t, "existing", id)
	require.NoFileExists(t, old)
	data, err := os.ReadFile(filepath.Join(dir, "filesync_cache_id"))
	require.NoError(t, err)
	require.Equal(t, id, string(data))

	// An older CLI can recreate the old file after the upgrade.
	require.NoError(t, os.WriteFile(old, []byte("older-cli"), 0o600))
	again, err := internalGetStableID(dir)
	require.NoError(t, err)
	require.Equal(t, id, again)
}

func TestFilesyncCacheIDConcurrentUpgrade(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stable_client_id"), []byte("existing"), 0o600))

	for range 16 {
		t.Run("client", func(t *testing.T) {
			t.Parallel()
			id, err := internalGetStableID(dir)
			require.NoError(t, err)
			require.Equal(t, "existing", id)
		})
	}
}

func TestFilesyncCacheIDDelayedUpgrade(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, legacyStableIDFileName)
	require.NoError(t, os.WriteFile(old, []byte("original"), 0o600))

	// Two new CLIs miss the new file. The first completes the migration.
	first, err := initFilesyncCacheID(dir)
	require.NoError(t, err)
	require.Equal(t, "original", first)

	// An old CLI recreates the old file before the second CLI resumes.
	require.NoError(t, os.WriteFile(old, []byte("replacement"), 0o600))
	second, err := initFilesyncCacheID(dir)
	require.NoError(t, err)
	require.Equal(t, first, second)
	stored, err := os.ReadFile(filepath.Join(dir, StableIDFileName))
	require.NoError(t, err)
	require.Equal(t, first, string(stored))
}

func TestFilesyncCacheIDLockFailure(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, StableIDFileName+".lock"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, legacyStableIDFileName), []byte("old"), 0600))
	id, err := initFilesyncCacheID(dir)
	require.NoError(t, err)
	require.Equal(t, "old", id)
	require.NoError(t, os.WriteFile(filepath.Join(dir, StableIDFileName), []byte("new"), 0600))
	id, err = initFilesyncCacheID(dir)
	require.NoError(t, err)
	require.Equal(t, "new", id)
}
