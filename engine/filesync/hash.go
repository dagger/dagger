package filesync

import (
	"hash"
	"os"

	"github.com/opencontainers/go-digest"

	bkcontenthash "github.com/dagger/dagger/engine/contenthash"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"
)

// newHashFromStat starts the hash of a synced entry with its metadata, and a
// file's bytes go in after it. It is the hash the engine gives the entries of
// the directories it makes (contenthash.NewFileHash), so a synced tree and the
// same tree made in the engine have one digest.
func newHashFromStat(stat *fstypes.Stat) (hash.Hash, error) {
	entry := *stat
	// the mirror takes none of the client's xattrs
	entry.Xattrs = nil
	// skip a symlink's permission bits: Linux has none to set, so the mirror's link is 0777 whatever the client sent
	if os.FileMode(entry.Mode)&os.ModeSymlink != 0 {
		entry.Mode |= uint32(os.ModePerm)
	}
	return bkcontenthash.NewFromStat(&entry)
}

// statDigest is the digest of an entry whose metadata is all there is to it.
func statDigest(stat *fstypes.Stat) (digest.Digest, error) {
	h, err := newHashFromStat(stat)
	if err != nil {
		return "", err
	}
	return digest.NewDigest(digest.SHA256, h), nil
}
