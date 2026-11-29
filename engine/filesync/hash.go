package filesync

import (
	"encoding/binary"
	"hash"
	"os"
	"sync"

	fstypes "github.com/dagger/dagger/internal/fsutil/types"
	"github.com/zeebo/xxh3"
)

var statHashBufPool = &sync.Pool{
	New: func() any {
		buffer := make([]byte, 0, 64)
		return &buffer
	},
}

func newHashFromStat(stat *fstypes.Stat) hash.Hash {
	h := &statHash{Hash: xxh3.New(), stat: stat}
	h.Reset()
	return h
}

type statHash struct {
	hash.Hash
	stat *fstypes.Stat
}

func (h *statHash) Reset() {
	h.Hash.Reset()

	// this is similar to upstream's NewFromStat func but avoids overhead of creating tar headers
	// https://github.com/dagger/dagger/internal/buildkit/blob/44504feda1ce39bb8578537a6e6a93f90bdf4220/cache/contenthash/filehash.go#L42-L42

	// skip name of file since contenthash includes that on its own
	// skip mtime since all relevant metadata + file contents that impact modtime are included in the hash
	// skip size since it will inherently be included when writing file contents to the hash

	buf := *(statHashBufPool.Get().(*[]byte))
	buf = buf[:0]

	// skip a symlink's permission bits: Linux has none to set, so the mirror's link is 0777 whatever the client sent
	mode := h.stat.Mode
	// Git checkouts commonly differ only in group and other write bits because of
	// the umask used to create them. Those bits do not describe the workspace
	// content and should not split cache entries for otherwise identical trees.
	mode &^= 0o022
	if os.FileMode(mode)&os.ModeSymlink != 0 {
		mode |= uint32(os.ModePerm)
	}

	buf = binary.LittleEndian.AppendUint32(buf, mode)
	buf = binary.LittleEndian.AppendUint32(buf, h.stat.Uid)
	buf = binary.LittleEndian.AppendUint32(buf, h.stat.Gid)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(h.stat.Devmajor))
	buf = binary.LittleEndian.AppendUint64(buf, uint64(h.stat.Devminor))
	buf = append(buf, []byte("\x00"+h.stat.Linkname+"\x00")...)

	h.Write(buf)
	statHashBufPool.Put(&buf)
}
