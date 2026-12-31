package client

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/dagger/dagger/internal/fsutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Reserve the local key even when CI has selected a different one. Capture
// the names and file identities for each transfer without loading either key.
type identityFiles struct {
	paths   []string
	staging []string
	keys    []os.FileInfo
}

func protectedIdentities() identityFiles {
	var files identityFiles
	configured, _ := clientidentity.ConfiguredPath()
	for i, name := range []string{clientidentity.DefaultPath(), configured} {
		if name == "" {
			continue
		}
		// Use the same path as the key loader. Abs cleans the path, which can
		// change its target when a symlink precedes a ".." component.
		if info, err := os.Stat(name); err == nil && info.Mode().IsRegular() {
			files.keys = append(files.keys, info)
		}
		if filepath.Clean(name) != name {
			if resolved, err := filepath.EvalSymlinks(name); err == nil {
				name = resolved
			}
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			continue
		}
		files.paths = append(files.paths, abs)
		if i == 0 {
			files.staging = append(files.staging, filepath.Join(filepath.Dir(abs), ".identity-"))
		}
		if resolved, err := resolveHostPath(abs); err == nil && resolved != abs {
			files.paths = append(files.paths, resolved)
			if i == 0 {
				files.staging = append(files.staging, filepath.Join(filepath.Dir(resolved), ".identity-"))
			}
		}
	}
	return files
}

func (files identityFiles) sameFile(info os.FileInfo) bool {
	for _, key := range files.keys {
		if os.SameFile(key, info) {
			return true
		}
	}
	return false
}

func (files identityFiles) reserved(name string) bool {
	for _, key := range files.paths {
		if name == key {
			return true
		}
	}
	for _, prefix := range files.staging {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func (files identityFiles) protected(name string) bool {
	if files.reserved(name) {
		return true
	}
	if len(files.keys) == 0 {
		return false
	}
	info, err := os.Stat(name)
	return err == nil && files.sameFile(info)
}

// Most files in a directory walk need no extra stat. Hard links have the
// same size as the key. Check the open descriptor again before sending data.
func (files identityFiles) exclude(name string, size int64, mode os.FileMode) bool {
	if files.reserved(name) {
		return true
	}
	for _, key := range files.keys {
		if mode&os.ModeSymlink != 0 || size == key.Size() {
			return files.protected(name)
		}
	}
	return false
}

func (files identityFiles) visible(name string) bool { return !files.protected(name) }

// External search tools and recursive exports operate on whole subtrees.
// Reject overlapping operations before the tool can open or replace a key.
func (files identityFiles) overlaps(name string) bool {
	if files.protected(name) {
		return true
	}
	resolved, err := resolveHostPath(name)
	if err != nil {
		return true
	}
	for _, key := range files.paths {
		if pathWithin(key, resolved) || pathWithin(key, name) {
			return true
		}
	}
	return files.protected(resolved)
}

func identityDenied() error {
	return status.Error(codes.PermissionDenied, "file sync cannot access a Dagger identity key")
}

// Recheck the open file, including hard links, before sending any data.
// Filtering a directory listing alone does not check the file we actually read.
type identityFS struct {
	fsutil.FS
	files identityFiles
}

func (f identityFS) Open(name string) (io.ReadCloser, error) {
	r, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	file, ok := r.(*os.File)
	if !ok {
		r.Close()
		return nil, identityDenied()
	}
	info, err := file.Stat()
	if err != nil || f.files.sameFile(info) {
		r.Close()
		return nil, identityDenied()
	}
	return r, nil
}
