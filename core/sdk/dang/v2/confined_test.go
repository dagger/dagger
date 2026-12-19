package dangv2

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// confinedContext builds the root of a mount, as a module context: a module at
// "mod" with a source file of its own, and a file in the root its links may
// name. Beside the root sits a file that is not in it. Every link in these tests
// names a file the test wrote.
func confinedContext(t *testing.T) (root string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "ctx")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "mod"), 0o755))
	writeDangFilesIn(t, root, map[string]string{"shared.dang": "type Shared {\n  pub n: Int! { 1 }\n}\n"})
	writeDangFilesIn(t, filepath.Join(root, "mod"), map[string]string{"main.dang": "type Main {\n  pub n: Int! { 1 }\n}\n"})
	writeDangFilesIn(t, base, map[string]string{"outside.dang": "type Escaped {\n  pub n: Int! { 1 }\n}\n"})
	return root
}

func link(t *testing.T, target, name string) {
	t.Helper()
	require.NoError(t, os.Symlink(target, name))
}

func fileNames(files []dangSourceFile) []string {
	var names []string
	for _, file := range files {
		names = append(names, file.name)
	}
	return names
}

// A link in a module's source resolves within the root of the mount, as the
// engine's Directory operations resolve it: an absolute link is anchored at the
// root, and a sibling link names one of the root's own files.
func TestReadConfinedDangFilesFollowsLinksWithinTheRoot(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	link(t, "/shared.dang", filepath.Join(mod, "abs.dang"))
	link(t, "../shared.dang", filepath.Join(mod, "sib.dang"))
	link(t, "main.dang", filepath.Join(mod, "same.dang"))
	writeDangFilesIn(t, mod, map[string]string{"notes.txt": "not source"})
	require.NoError(t, os.Mkdir(filepath.Join(mod, "dir.dang"), 0o755))

	files, err := readConfinedDangFiles(root, "mod")
	require.NoError(t, err)
	require.Equal(t, []string{"abs.dang", "main.dang", "same.dang", "sib.dang"}, fileNames(files))
	for _, file := range files {
		if file.name == "abs.dang" || file.name == "sib.dang" {
			require.Equal(t, "type Shared {\n  pub n: Int! { 1 }\n}\n", string(file.content), file.name)
		}
	}
}

// A link that leaves the root is clamped at it: the file it names there does not
// exist, though the file beside the root does. The error names the file by its
// path in the root, and none of the engine's.
func TestReadConfinedDangFilesClampsLinksAtTheRoot(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	link(t, "../../outside.dang", filepath.Join(mod, "rel.dang"))

	_, err := readConfinedDangFiles(root, "mod")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, "read mod/rel.dang: no such file or directory", err.Error())
	require.NotContains(t, err.Error(), root)

	// Through a link to a directory above the root, as through the file's.
	require.NoError(t, os.Remove(filepath.Join(mod, "rel.dang")))
	link(t, "../..", filepath.Join(mod, "up"))
	link(t, "up/outside.dang", filepath.Join(mod, "deep.dang"))
	_, err = readConfinedDangFiles(root, "mod")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, "read mod/deep.dang: no such file or directory", err.Error())

	// A source directory that is a link out is the root, not what is above it.
	require.NoError(t, os.Remove(filepath.Join(mod, "deep.dang")))
	link(t, "../..", filepath.Join(root, "escape"))
	files, err := readConfinedDangFiles(root, "escape")
	require.NoError(t, err)
	require.Equal(t, []string{"shared.dang"}, fileNames(files))
}

// returnsWithin is the error of f, which must return within ten seconds: a
// read of a named pipe that opened it would wait for a writer instead.
func returnsWithin(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("reading a named pipe did not return")
		return nil
	}
}

// Only a regular file is read: a named pipe is an error, not a wait for a
// writer, and so is a link to a directory.
func TestReadConfinedDangFilesReadsOnlyRegularFiles(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	require.NoError(t, syscall.Mkfifo(filepath.Join(mod, "pipe.dang"), 0o600))

	read := func() error {
		return returnsWithin(t, func() error {
			_, err := readConfinedDangFiles(root, "mod")
			return err
		})
	}
	err := read()
	require.EqualError(t, err, "read mod/pipe.dang: not a regular file")

	// A link to the pipe, from inside the root, is the pipe.
	require.NoError(t, os.Remove(filepath.Join(mod, "pipe.dang")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "real.pipe"), 0o600))
	link(t, "/real.pipe", filepath.Join(mod, "link.dang"))
	require.EqualError(t, read(), "read mod/link.dang: not a regular file")

	require.NoError(t, os.Remove(filepath.Join(mod, "link.dang")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	link(t, "../sub", filepath.Join(mod, "dirlink.dang"))
	err = read()
	require.ErrorIs(t, err, syscall.EISDIR)
	require.EqualError(t, err, "read mod/dirlink.dang: is a directory")
}

func TestReadConfinedDangFilesMissingDirectory(t *testing.T) {
	root := confinedContext(t)
	_, err := readConfinedDangFiles(root, "nope")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, "readdir nope: no such file or directory", err.Error())

	_, err = readConfinedDangFiles(root, "mod/main.dang")
	require.True(t, errors.Is(err, syscall.ENOTDIR), err)

	files, err := readConfinedDangFiles(root, "")
	require.NoError(t, err)
	require.Equal(t, []string{"shared.dang"}, fileNames(files), "the root itself")
}

// An entrypoint's source is read within its own directory, the root its links
// resolve in: a link inside that directory is the file it names, and a link out
// of it, even to a file of the same context, is a file the directory does not
// have. The copy holds only regular files.
func TestCopyEntrypointDirReadsWithinItsDirectory(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	link(t, "/main.dang", filepath.Join(mod, "abs.dang"))
	link(t, "main.dang", filepath.Join(mod, "same.dang"))

	dir, err := copyEntrypointDir(mod)
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		require.True(t, entry.Type().IsRegular(), "%s is a regular file", entry.Name())
		names = append(names, entry.Name())
	}
	require.Equal(t, []string{"abs.dang", "main.dang", "same.dang"}, names)
	copied, err := os.ReadFile(filepath.Join(dir, "abs.dang"))
	require.NoError(t, err)
	require.Equal(t, "type Main {\n  pub n: Int! { 1 }\n}\n", string(copied))

	// A sibling of the directory is in the context, but not in the directory.
	link(t, "../shared.dang", filepath.Join(mod, "sib.dang"))
	_, err = copyEntrypointDir(mod)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, "read module entrypoint source: read sib.dang: no such file or directory", err.Error())
	require.NotContains(t, err.Error(), root)

	// A named pipe is an error, not a wait for a writer.
	require.NoError(t, os.Remove(filepath.Join(mod, "sib.dang")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(mod, "pipe.dang"), 0o600))
	err = returnsWithin(t, func() error {
		_, err := copyEntrypointDir(mod)
		return err
	})
	require.EqualError(t, err, "read module entrypoint source: read pipe.dang: not a regular file")
}

// The check of the sources member is made on that copy, so a link out of the
// entrypoint's directory is an error of the load, as it is of the run.
func TestDeclaresEntrypointSourcesReadsWithinItsDirectory(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	writeDangFilesIn(t, mod, map[string]string{"main.dang": entrypointSource(sourcesMember, goSDKMethods)})
	link(t, "../shared.dang", filepath.Join(mod, "sib.dang"))

	_, err := DeclaresEntrypointSources(t.Context(), mod, "2.1")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NotContains(t, err.Error(), root)

	require.NoError(t, os.Remove(filepath.Join(mod, "sib.dang")))
	declared, err := DeclaresEntrypointSources(t.Context(), mod, "2.1")
	require.NoError(t, err)
	require.True(t, declared)
}
