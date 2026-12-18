package dangv2

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/dagger/dagger/util/fsxutil"
)

// A module's source directory, or a directory the Dang tools read, is a view
// into a snapshot that Directory.Mount mounts whole. The engine's Directory
// operations resolve a symlink within the directory they read, so the readers
// of Dang source do the same: they resolve each name under the root of the
// mount with fsxutil.RootPath, which clamps a link at the root, and open only
// what that gives.

// resolveInRoot resolves name, a slash-separated path relative to root, with
// every symlink on it, the last included, followed within root. It returns the
// path to open and its Lstat, which is that of the file the link names. A
// missing file is an fs.ErrNotExist error that names name, as op saw it, and
// not the path of the mount.
func resolveInRoot(op, root, name string) (string, fs.FileInfo, error) {
	resolved, err := fsxutil.RootPath(root, name)
	if err != nil {
		return "", nil, confinedError(op, name, err)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, confinedError(op, name, err)
	}
	return resolved, info, nil
}

// confinedError is err as an error that names the file by name, the path the
// caller knows it by, keeping only what went wrong: the path of the mount and
// the link steps it took are not the caller's.
func confinedError(op, name string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return &fs.PathError{Op: op, Path: name, Err: err}
}

// notRegularError is the error of a file that is not a regular file, such as a
// named pipe, which is never opened: opening one waits for a writer.
func notRegularError(mode fs.FileMode) error {
	if mode.IsDir() {
		return syscall.EISDIR
	}
	return errors.New("not a regular file")
}

// readConfinedFile reads the regular file name in root, resolved within root.
func readConfinedFile(op, root, name string) ([]byte, error) {
	resolved, info, err := resolveInRoot(op, root, name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &fs.PathError{Op: op, Path: name, Err: notRegularError(info.Mode())}
	}
	content, err := os.ReadFile(resolved)
	if err != nil {
		return nil, confinedError(op, name, err)
	}
	return content, nil
}

// readConfinedDangFiles reads the .dang files at the top level of the
// directory subpath of root, the root of a mount, as a module's Dang source:
// each file is resolved within root and must be a regular file, so a link to a
// file root does not have, or a named pipe, is an error that names the file by
// its path in root. A directory named like a source file is not one.
func readConfinedDangFiles(root, subpath string) ([]dangSourceFile, error) {
	if subpath == "" {
		subpath = "."
	}
	dir, info, err := resolveInRoot("readdir", root, subpath)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: subpath, Err: syscall.ENOTDIR}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, confinedError("readdir", subpath, err)
	}
	var files []dangSourceFile
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".dang" {
			continue
		}
		content, err := readConfinedFile("read", root, filepath.Join(subpath, entry.Name()))
		if err != nil {
			return nil, err
		}
		files = append(files, dangSourceFile{name: entry.Name(), content: content})
	}
	return files, nil
}
