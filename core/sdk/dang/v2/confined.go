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

// resolveDirInRoot is resolveInRoot for a name that must be a directory.
func resolveDirInRoot(op, root, name string) (string, error) {
	resolved, info, err := resolveInRoot(op, root, name)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", &fs.PathError{Op: op, Path: name, Err: syscall.ENOTDIR}
	}
	return resolved, nil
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
	dir, err := resolveDirInRoot("readdir", root, subpath)
	if err != nil {
		return nil, err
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

// dangEntriesLinked reports whether a file of the directory dir that the Dang
// tools read, a .dang file or dang.toml, is a symbolic link. Only a link can
// lead a read of such a file out of dir.
func dangEntriesLinked(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if (filepath.Ext(name) == ".dang" || name == "dang.toml") && entry.Type()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// confinedFS serves the files of root, the root of a mount, as an fs.FS that
// resolves each name within root as readConfinedFile does, in place of
// os.DirFS, which resolves a link against the operating system's root. Only a
// directory or a regular file exists in it: opening a named pipe, which would
// wait for a writer, is an error.
type confinedFS struct {
	root string
}

var (
	_ fs.ReadDirFS  = confinedFS{}
	_ fs.ReadFileFS = confinedFS{}
	_ fs.StatFS     = confinedFS{}
)

// resolve is resolveInRoot for a name an fs.FS is asked for, which must be a
// regular file or a directory.
func (c confinedFS) resolve(op, name string) (string, fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return "", nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	resolved, info, err := resolveInRoot(op, c.root, name)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return "", nil, &fs.PathError{Op: op, Path: name, Err: notRegularError(info.Mode())}
	}
	return resolved, info, nil
}

func (c confinedFS) Open(name string) (fs.File, error) {
	resolved, _, err := c.resolve("open", name)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, confinedError("open", name, err)
	}
	return file, nil
}

func (c confinedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	resolved, err := resolveDirInRoot("readdir", c.root, name)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, confinedError("readdir", name, err)
	}
	return entries, nil
}

func (c confinedFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	return readConfinedFile("readfile", c.root, name)
}

func (c confinedFS) Stat(name string) (fs.FileInfo, error) {
	_, info, err := c.resolve("stat", name)
	return info, err
}
