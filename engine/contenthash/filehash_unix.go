//go:build !windows
// +build !windows

package contenthash

import (
	"os"
	"syscall"

	"github.com/containerd/continuity/sysx"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"

	"golang.org/x/sys/unix"
)

func setUnixOpt(path string, fi os.FileInfo, stat *fstypes.Stat) error {
	s := fi.Sys().(*syscall.Stat_t)

	stat.Uid = s.Uid
	stat.Gid = s.Gid

	if !fi.IsDir() {
		if s.Mode&syscall.S_IFLNK == 0 && (s.Mode&syscall.S_IFBLK != 0 ||
			s.Mode&syscall.S_IFCHR != 0) {
			//nolint:unconvert // Rdev is uint64 on linux but int32 on darwin
			stat.Devmajor = int64(unix.Major(uint64(s.Rdev)))
			//nolint:unconvert // Rdev is uint64 on linux but int32 on darwin
			stat.Devminor = int64(unix.Minor(uint64(s.Rdev)))
		}
	}

	attrs, err := sysx.LListxattr(path)
	if err != nil {
		return err
	}
	if len(attrs) > 0 {
		stat.Xattrs = map[string][]byte{}
		for _, attr := range attrs {
			v, err := sysx.LGetxattr(path, attr)
			if err == nil {
				stat.Xattrs[attr] = v
			}
		}
	}
	return nil
}

// pathHasCountedXattr reports whether the entry at path has an extended
// attribute the digest of its header counts.
func pathHasCountedXattr(path string) (bool, error) {
	attrs, err := sysx.LListxattr(path)
	if err != nil {
		return false, err
	}
	for _, attr := range attrs {
		if xattrCounted(attr) {
			return true, nil
		}
	}
	return false, nil
}
