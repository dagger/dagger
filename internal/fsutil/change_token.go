//go:build linux || darwin

package fsutil

import (
	"encoding/binary"
	"os"
	"syscall"
	"time"

	"github.com/dagger/dagger/internal/fsutil/types"
	"github.com/zeebo/xxh3"
)

// Use the stat already collected by the walk. A replacement can have the
// same ctime, and an in-place rewrite keeps its inode, so check both.
func setSourceChangeToken(stat *types.Stat, fi os.FileInfo, scanStart int64) {
	s := fi.Sys().(*syscall.Stat_t)
	ctime := changeTime(s)
	// Keep the wire hint fixed-size and avoid sending host identifiers.
	var token [24]byte
	binary.LittleEndian.PutUint64(token[:], uint64(s.Dev)) //nolint:unconvert // platform dependent
	binary.LittleEndian.PutUint64(token[8:], s.Ino)
	binary.LittleEndian.PutUint64(token[16:], uint64(ctime))
	stat.SourceChangeToken = xxh3.Hash(token[:])
	if stat.SourceChangeToken == 0 { // zero means the client has no token
		stat.SourceChangeToken = 1
	}
	// As in engine/volumecopy, a write during the same kernel clock tick
	// could retain this ctime. Use the client's clock, never the engine's.
	stat.SourceChangeRacy = ctime >= scanStart-int64(20*time.Millisecond)
}
