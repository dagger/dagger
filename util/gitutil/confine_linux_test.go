package gitutil

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// A kernel that has no open_tree is the only one that a Launcher goes without
// it on: with any other error the Launcher is as with one, and a command
// reports the error. Without a clean mount namespace, only a Launcher that goes
// without open_tree can still run commands, because it makes no use of it.
func TestLauncherWithoutOpenTree(t *testing.T) {
	ctx := context.Background()
	clean, err := os.Open("/dev/null")
	require.NoError(t, err)
	t.Cleanup(func() { clean.Close() })

	for _, tc := range []struct {
		name        string
		openTreeErr error
		cleanMntNS  *os.File
		noOpenTree  bool
		failsClosed bool
	}{
		{name: "open_tree works", cleanMntNS: clean},
		{name: "open_tree works, no clean mount namespace", failsClosed: true},
		{name: "open_tree is not permitted, no clean mount namespace", openTreeErr: unix.EPERM, failsClosed: true},
		{name: "open_tree is not permitted", openTreeErr: unix.EPERM, cleanMntNS: clean},
		{name: "kernel has no open_tree", openTreeErr: unix.ENOSYS, cleanMntNS: clean, noOpenTree: true},
		{name: "kernel has no open_tree, no clean mount namespace", openTreeErr: unix.ENOSYS, noOpenTree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := viewOps{openTree: func(int, string, uint) (int, error) {
				if tc.openTreeErr != nil {
					return -1, tc.openTreeErr
				}
				return unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
			}}
			c := newLauncher(ctx, tc.cleanMntNS, t.TempDir(), t.TempDir(), ops)
			require.Equal(t, tc.noOpenTree, c.noOpenTree)
			if tc.failsClosed {
				require.Error(t, c.err)
			} else {
				require.NoError(t, c.err)
			}
		})
	}
}

// A mount's flags are reported by statfs as flags of their own, and a remount
// sets the mount's flags again: those that the mount has stay if they come
// back as the flags that the remount takes.
func TestMountAttributesOf(t *testing.T) {
	require.Zero(t, mountAttributesOf(0))
	require.Equal(t,
		uintptr(unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOATIME|unix.MS_NODIRATIME|unix.MS_RELATIME),
		mountAttributesOf(unix.ST_RDONLY|unix.ST_NOSUID|unix.ST_NODEV|unix.ST_NOEXEC|unix.ST_NOATIME|unix.ST_NODIRATIME|unix.ST_RELATIME),
	)
	// Flags of the file system that no remount of a mount sets are left out.
	require.Zero(t, mountAttributesOf(unix.ST_SYNCHRONOUS|unix.ST_MANDLOCK))
	require.Equal(t, uintptr(unix.MS_NOSUID), mountAttributesOf(unix.ST_NOSUID|unix.ST_SYNCHRONOUS))
}

// A view built with open_tree and one built without it (before Linux 5.2) have
// the same paths, with the same attributes: the paths that a command may write
// to are the only ones that it can, nothing runs from them, and nothing else is
// there. It takes CAP_SYS_ADMIN to make mount namespaces, so it runs
// privileged, in test-split's testEbpf.
func TestLauncherViews(t *testing.T) {
	if err := mountNamespaces(); err != nil {
		t.Skipf("a view is a mount namespace, which takes CAP_SYS_ADMIN; testEbpf runs this privileged: %v", err)
	}
	toolDir := gitToolTree(t)
	clean := cleanMountNamespace(t)

	for _, tc := range []struct {
		name string
		ops  func(opened *int) viewOps
	}{
		{name: "open_tree", ops: func(opened *int) viewOps {
			return viewOps{openTree: func(dirfd int, path string, flags uint) (int, error) {
				*opened++
				return unix.OpenTree(dirfd, path, flags)
			}}
		}},
		{name: "kernel has no open_tree", ops: func(opened *int) viewOps {
			return viewOps{openTree: func(int, string, uint) (int, error) {
				*opened++
				return -1, unix.ENOSYS
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			writable, readOnly, outside := t.TempDir(), t.TempDir(), t.TempDir()
			content := "a file of the view\n"
			require.NoError(t, os.WriteFile(filepath.Join(readOnly, "file"), []byte(content), 0o644))
			// Not a program that the view's root can start: it has no
			// interpreter, so what makes it fail to start is that its mount
			// doesn't allow it.
			require.NoError(t, os.WriteFile(filepath.Join(writable, "program"), []byte("#!/nonexistent\n"), 0o755))

			var opened int
			launcher := newLauncher(ctx, clean, toolDir, filepath.Join(t.TempDir(), "root"), tc.ops(&opened))
			require.NoError(t, launcher.err)
			require.Equal(t, tc.name != "open_tree", launcher.noOpenTree)
			probed := opened
			view := View{ReadWrite: []string{writable}, ReadOnly: []string{readOnly}}

			run := func(dir, program string, args ...string) (string, error) {
				cmd := exec.Command(program, args...)
				cmd.Dir = dir
				cmd.Env = []string{"PATH=/usr/bin", "HOME=/tmp", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				err := launcher.Run(ctx, view, cmd)
				return strings.TrimSpace(out.String()), err
			}
			git := func(dir string, args ...string) (string, error) {
				return run(dir, "/usr/bin/git", args...)
			}

			// A path to write to can be written to, with the modes that a process
			// in a container writes, though the engine's own umask is 0.
			engineUmask := syscall.Umask(0)
			defer syscall.Umask(engineUmask)
			out, err := git(writable, "init", "-q")
			require.NoError(t, err, out)
			require.DirExists(t, filepath.Join(writable, ".git"))
			for name, mode := range map[string]os.FileMode{".git": 0o755, ".git/HEAD": 0o644} {
				info, err := os.Stat(filepath.Join(writable, name))
				require.NoError(t, err)
				require.Equal(t, mode, info.Mode().Perm(), name)
			}

			// A path to read from can be read, and nothing is written to it.
			out, err = git(readOnly, "hash-object", "file")
			require.NoError(t, err, out)
			require.Equal(t, fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content))), out)
			out, err = git(readOnly, "init", "-q")
			require.Error(t, err, out)
			require.NoDirExists(t, filepath.Join(readOnly, ".git"))

			// The null device works as one, though the mount that it comes from
			// may not allow devices.
			out, err = git(writable, "hash-object", "/dev/null")
			require.NoError(t, err, out)
			require.Equal(t, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", out)

			// Nothing of the view runs, whatever its mode.
			_, err = run(writable, filepath.Join(writable, "program"))
			require.ErrorIs(t, err, syscall.EACCES)

			// Nothing but the view's paths is there.
			out, err = git(outside, "init", "-q")
			require.Error(t, err, out)
			require.NoDirExists(t, filepath.Join(outside, ".git"))

			// A kernel without open_tree is never asked for one, after the
			// Launcher found out that it has none.
			if launcher.noOpenTree {
				require.Equal(t, probed, opened, "the launcher opened a tree")
			} else {
				require.Greater(t, opened, probed, "the launcher opened no tree")
			}
		})
	}
}

// mountNamespaces reports whether this process may make mount namespaces. The
// probe's thread is locked and ends with its goroutine, namespace and all.
func mountNamespaces() error {
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_FS); err != nil {
			errCh <- err
			return
		}
		errCh <- unix.Unshare(unix.CLONE_NEWNS)
	}()
	return <-errCh
}

// cleanMountNamespace is a mount namespace of its own, made as the engine makes
// its clean one at startup.
func cleanMountNamespace(t *testing.T) *os.File {
	t.Helper()
	type result struct {
		file *os.File
		err  error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
			done <- result{err: err}
			return
		}
		f, err := os.Open("/proc/thread-self/ns/mnt")
		done <- result{file: f, err: err}
	}()
	r := <-done
	require.NoError(t, r.err)
	t.Cleanup(func() { r.file.Close() })
	return r.file
}

// gitToolTree is a tool tree of the git binary and its libraries, at the paths
// they have in the engine's image (builder.go's gitViewScript).
func gitToolTree(t *testing.T) string {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "usr/bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "usr/lib"), 0o755))
	require.NoError(t, os.Symlink("usr/bin", filepath.Join(dir, "bin")))
	require.NoError(t, os.Symlink("usr/lib", filepath.Join(dir, "lib")))
	require.NoError(t, os.Symlink("usr/lib", filepath.Join(dir, "lib64")))
	copyFile(t, git, filepath.Join(dir, "usr/bin/git"))

	// The dynamic loader lists the libraries of a program when asked, as ldd
	// does, which the test's image may not have.
	list := exec.Command(git)
	list.Env = []string{"LD_TRACE_LOADED_OBJECTS=1"}
	out, err := list.Output()
	require.NoError(t, err, "list the libraries of the git binary")
	for _, field := range strings.Fields(string(out)) {
		if !strings.HasPrefix(field, "/") {
			continue
		}
		libDir, err := filepath.EvalSymlinks(filepath.Dir(field))
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, libDir), 0o755))
		copyFile(t, field, filepath.Join(dir, libDir, filepath.Base(field)))
	}
	return dir
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	src, err := os.Open(from)
	require.NoError(t, err)
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(dst, src)
	require.NoError(t, err)
	require.NoError(t, dst.Close())
}
