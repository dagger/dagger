package client

import (
	"crypto/rand"
	"path/filepath"

	"github.com/adrg/xdg"
	"github.com/dagger/dagger/engine/session/hostkey"
	"github.com/dagger/dagger/engine/slog"
)

// LoadHostKey returns the host key in the caller's XDG state directory. It
// makes the key if there is none. Its ID is the client's stable ID: it
// identifies the host across sessions. The engine uses it to reuse what it
// keeps of the host's files, and host sharing uses it to identify hosts.
//
// If the key cannot be read or made, LoadHostKey returns nil. The client then
// has a random stable ID, and cannot prove it.
func LoadHostKey(lg *slog.Logger) *hostkey.Key {
	key, err := hostkey.Load(filepath.Join(xdg.StateHome, "dagger"))
	if err != nil {
		lg.Warn("failed to load host key, using a random host ID", "error", err)
		return nil
	}
	return key
}

// GetHostStableID returns the ID of the host key, or a random ID.
func GetHostStableID(lg *slog.Logger) string {
	if key := LoadHostKey(lg); key != nil {
		return key.ID()
	}
	return rand.Text()
}
