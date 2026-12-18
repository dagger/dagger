package client

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/adrg/xdg"
	"github.com/dagger/dagger/engine/slog"
	"github.com/gofrs/flock"
)

// StableIDFileName is the name of the filesync cache ID file.
const StableIDFileName = "filesync_cache_id"

const legacyStableIDFileName = "stable_client_id"

// GetHostStableID selects the engine's filesync cache for this filesystem.
// Independent filesystems must use different IDs. The engine can reuse cached
// contents when a file's path, size, and modification time match.
func GetHostStableID(lg *slog.Logger) string {
	id, err := internalGetStableID(filepath.Join(xdg.StateHome, "dagger"))
	if err != nil {
		lg.Warn("failed to load filesync cache ID, using a temporary ID", "error", err)
		return rand.Text()
	}
	return id
}

func internalGetStableID(parentDirPath string) (string, error) {
	if parentDirPath == "" {
		return "", errors.New("parentDirPath is not set")
	}

	stableIDPath := filepath.Join(parentDirPath, StableIDFileName)
	if stableID, err := os.ReadFile(stableIDPath); err == nil {
		return string(stableID), nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to read filesync cache ID: %w", err)
	}

	return initFilesyncCacheID(parentDirPath)
}

// Serialize migration and creation. An older CLI may recreate stable_client_id
// as soon as the first migration moves it.
func initFilesyncCacheID(parentDirPath string) (string, error) {
	if err := os.MkdirAll(parentDirPath, 0o700); err != nil {
		return "", fmt.Errorf("failed to create parent directory: %w", err)
	}

	stableIDPath := filepath.Join(parentDirPath, StableIDFileName)
	legacyPath := filepath.Join(parentDirPath, legacyStableIDFileName)
	lock := flock.New(stableIDPath + ".lock")
	if err := lock.Lock(); err != nil {
		// A read-only state directory can still supply the original ID.
		if id, readErr := os.ReadFile(legacyPath); readErr == nil {
			return string(id), nil
		}
		return "", fmt.Errorf("failed to lock filesync cache ID: %w", err)
	}
	defer lock.Unlock()

	// Another CLI may have finished the upgrade while we waited.
	if id, err := os.ReadFile(stableIDPath); err == nil {
		return string(id), nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to read filesync cache ID: %w", err)
	}
	if id, err := os.ReadFile(legacyPath); err == nil {
		_ = os.Rename(legacyPath, stableIDPath)
		return string(id), nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to read legacy filesync cache ID: %w", err)
	}

	tmpFile, err := os.CreateTemp(parentDirPath, StableIDFileName)
	if err != nil {
		return "", fmt.Errorf("failed to create filesync cache ID temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	stableID := rand.Text()
	if _, err := tmpFile.WriteString(stableID); err != nil {
		return "", fmt.Errorf("failed to write filesync cache ID: %w", err)
	}

	if err := os.Rename(tmpFile.Name(), stableIDPath); err != nil {
		return "", fmt.Errorf("failed to save filesync cache ID: %w", err)
	}

	return stableID, nil
}
