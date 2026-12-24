//go:build linux

package gitutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// Launcher runs Git commands in a View: a mount namespace of their own, whose
// root holds only the View's paths and the tools Git runs, with no network, no
// capability but CAP_DAC_OVERRIDE (keptCapabilities) and no other process to
// see.
//
// The tool directory is a tree of the git binary, its libraries and an "sh"
// that starts only git-upload-pack (cmd/git-view-sh). Each of its entries is
// bound into the root, so a program that a repository's configuration names
// has nothing to run it with.
type Launcher struct {
	// cleanMntNS is a mount namespace that holds none of the mounts of the
	// engine's operations. A view starts from it, unless noOpenTree.
	cleanMntNS *os.File
	// noOpenTree is whether the kernel has no open_tree, which is the case
	// before Linux 5.2. A view's mounts are then bind mounts made in a mount
	// namespace that is a copy of the engine's, rather than trees moved into one
	// that starts from cleanMntNS. The copy holds the engine's mounts until the
	// view is entered, and ends with the view's own pivot_root.
	noOpenTree bool
	// ops are the system calls that differ between kernels.
	ops viewOps
	// netNS is a network namespace without any interface that every command
	// joins. It is nil when it could not be created: a command then makes its
	// own.
	netNS *os.File
	// toolDir is the directory of the tool tree.
	toolDir string
	// rootDir is the directory of the engine's filesystem where a command's
	// root is built, in a mount namespace of the command's own.
	rootDir string
	// err is why no command can run in a view, if so.
	err error
}

// viewOps are the system calls of a Launcher that a kernel may not have, so
// that a test can make it so.
type viewOps struct {
	openTree func(dirfd int, path string, flags uint) (int, error)
}

var systemViewOps = viewOps{openTree: unix.OpenTree}

// NewLauncher is a Launcher of commands whose root is built at rootDir with
// the tool tree at toolDir. A failure to prepare it fails the commands that
// need it, not the engine.
func NewLauncher(ctx context.Context, cleanMntNS *os.File, toolDir, rootDir string) *Launcher {
	return newLauncher(ctx, cleanMntNS, toolDir, rootDir, systemViewOps)
}

func newLauncher(ctx context.Context, cleanMntNS *os.File, toolDir, rootDir string, ops viewOps) *Launcher {
	c := &Launcher{cleanMntNS: cleanMntNS, toolDir: toolDir, rootDir: rootDir, ops: ops}
	// Only a kernel that has no open_tree goes without it: any other error is
	// one that each command reports.
	if fd, err := ops.openTree(unix.AT_FDCWD, "/", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC); err == nil {
		unix.Close(fd)
	} else if errors.Is(err, unix.ENOSYS) {
		c.noOpenTree = true
		slog.WarnContext(ctx, "this kernel has no open_tree: git commands on a directory build their view from a copy of the engine's mount namespace", "error", err)
	}
	if cleanMntNS == nil && !c.noOpenTree {
		c.err = errors.New("no clean mount namespace for the git view")
		slog.WarnContext(ctx, "git commands on a directory can't run", "error", c.err)
		return c
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		c.err = fmt.Errorf("create git view root: %w", err)
		slog.WarnContext(ctx, "git commands on a directory can't run", "error", c.err)
		return c
	}
	netNS, err := newEmptyNetNS()
	if err != nil {
		slog.WarnContext(ctx, "git commands on a directory make a network namespace each", "error", err)
		return c
	}
	c.netNS = netNS
	return c
}

// newEmptyNetNS is a network namespace that has no interface, held open by the
// file.
func newEmptyNetNS() (*os.File, error) {
	type result struct {
		file *os.File
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// The thread is left in the new namespace and is never unlocked, so it
		// ends with this goroutine: no other goroutine runs on it.
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			done <- result{err: fmt.Errorf("unshare network namespace: %w", err)}
			return
		}
		f, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			done <- result{err: fmt.Errorf("open network namespace: %w", err)}
			return
		}
		done <- result{file: f}
	}()
	r := <-done
	return r.file, r.err
}

// Run runs cmd, which names a path of the view for its program, in a view.
func (c *Launcher) Run(ctx context.Context, v View, cmd *exec.Cmd) error {
	if c == nil {
		return errors.New("git confinement is not available")
	}
	if c.err != nil {
		return c.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	plan, err := c.plan(v)
	if err != nil {
		return fmt.Errorf("prepare git view: %w", err)
	}
	defer plan.close()

	done := make(chan error, 1)
	go func() {
		// The thread ends up in a mount namespace of its own, with a root of
		// the view's and with few capabilities. It is never unlocked, so it
		// ends with this goroutine, and no other goroutine ever runs on it.
		runtime.LockOSThread()
		done <- c.runInView(ctx, plan, cmd)
	}()
	return <-done
}

// viewMount is a tree bound into the root of a view.
type viewMount struct {
	// source is the absolute path of the tree in the engine's mount namespace.
	source string
	// target is the absolute path of the tree in the view.
	target string
	// tree is a detached mount of the tree, which is moved into the view. It is
	// nil when the kernel has no open_tree (Launcher.noOpenTree): the tree is
	// then bound from source.
	tree *os.File
	// dir is whether the tree is a directory, or else a file.
	dir bool
	// recursive is whether the mounts below the tree come with it.
	recursive bool
	// set and clear are the attributes (MS_RDONLY and the like) that the tree
	// has in the view, and does not have in it, besides those that it has where
	// it is bound from.
	set, clear uintptr
}

// viewLink is a symbolic link in the root of a view.
type viewLink struct {
	name, target string
}

// viewPlan is what a view is made of, opened in the engine's mount namespace.
type viewPlan struct {
	links  []viewLink
	mounts []viewMount
}

// close releases the files of the trees. A tree that is moved into a view stays
// in it without its file.
func (p *viewPlan) close() {
	for _, m := range p.mounts {
		if m.tree != nil {
			m.tree.Close()
		}
	}
}

// plan opens what the view is made of in the engine's mount namespace.
func (c *Launcher) plan(v View) (_ *viewPlan, rerr error) {
	paths, err := v.paths()
	if err != nil {
		return nil, err
	}
	p := &viewPlan{}
	defer func() {
		if rerr != nil {
			p.close()
		}
	}()
	add := func(m viewMount) error {
		if !c.noOpenTree {
			tree, err := c.openTree(m.source, m.recursive)
			if err != nil {
				return err
			}
			m.tree = tree
		}
		p.mounts = append(p.mounts, m)
		return nil
	}

	// Everything the tools need, to read and run, and nothing to change.
	tools, err := os.ReadDir(c.toolDir)
	if err != nil {
		return nil, fmt.Errorf("read the git tool tree: %w", err)
	}
	for _, tool := range tools {
		path := filepath.Join(c.toolDir, tool.Name())
		if tool.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return nil, fmt.Errorf("read git tool link %s: %w", path, err)
			}
			p.links = append(p.links, viewLink{name: tool.Name(), target: target})
			continue
		}
		if err := add(viewMount{
			source:    path,
			target:    "/" + tool.Name(),
			dir:       tool.IsDir(),
			recursive: true,
			set:       unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV,
		}); err != nil {
			return nil, err
		}
	}

	// The null device, which Git opens and which configuration can name.
	if err := add(viewMount{
		source: "/dev/null",
		target: "/dev/null",
		set:    unix.MS_NOSUID | unix.MS_NOEXEC,
		clear:  unix.MS_NODEV,
	}); err != nil {
		return nil, err
	}

	for _, vp := range paths {
		var st unix.Stat_t
		if err := unix.Stat(vp.path, &st); err != nil {
			return nil, fmt.Errorf("git view path %s: %w", vp.path, err)
		}
		// Nothing in the view can be run or made to act as a device or with
		// another user's privileges, whatever the files are.
		set := uintptr(unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
		if !vp.writable {
			set |= unix.MS_RDONLY
		}
		if err := add(viewMount{
			source: vp.path,
			target: vp.path,
			dir:    st.Mode&unix.S_IFMT == unix.S_IFDIR,
			set:    set,
		}); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// openTree is a detached mount of the tree at path in the engine's mount
// namespace, as a bind mount of it would be.
func (c *Launcher) openTree(path string, recursive bool) (*os.File, error) {
	flags := unix.OPEN_TREE_CLONE | unix.OPEN_TREE_CLOEXEC
	if recursive {
		flags |= unix.AT_RECURSIVE
	}
	fd, err := c.ops.openTree(unix.AT_FDCWD, path, uint(flags))
	if err != nil {
		return nil, fmt.Errorf("open tree %s: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// attach makes the tree of m a mount at dst, which exists, with the attributes
// that m gives it.
func (m viewMount) attach(dst string) error {
	if m.tree != nil {
		if err := unix.MoveMount(int(m.tree.Fd()), "", unix.AT_FDCWD, dst, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
			return fmt.Errorf("move mount %s: %w", m.target, err)
		}
		// The mount is in the view now: its file would only hold the tree open
		// for as long as the command runs.
		m.tree.Close()
	} else {
		flags := uintptr(unix.MS_BIND)
		if m.recursive {
			flags |= unix.MS_REC
		}
		if err := unix.Mount(m.source, dst, "", flags, ""); err != nil {
			return fmt.Errorf("bind mount %s: %w", m.target, err)
		}
	}
	if err := setMountAttributes(dst, m.set, m.clear); err != nil {
		return fmt.Errorf("set attributes of %s: %w", m.target, err)
	}
	return nil
}

// setMountAttributes sets and clears attributes of the mount at path, and
// leaves the others as they are. It does what mount_setattr does, with the
// remount of a bind mount, which every kernel has: a remount sets all the
// attributes of the mount, so it starts from those that the mount has.
func setMountAttributes(path string, set, clear uintptr) error {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return err
	}
	flags := (mountAttributesOf(uint64(st.Flags)) | set) &^ clear
	return unix.Mount("", path, "", unix.MS_BIND|unix.MS_REMOUNT|flags, "")
}

// mountAttributesOf is the mount flags (MS_RDONLY and the like) for the flags
// that statfs reports (ST_RDONLY and the like) of a mount, which have other
// values for some of them.
func mountAttributesOf(statfsFlags uint64) uintptr {
	var flags uintptr
	for _, f := range []struct {
		statfs uint64
		mount  uintptr
	}{
		{unix.ST_RDONLY, unix.MS_RDONLY},
		{unix.ST_NOSUID, unix.MS_NOSUID},
		{unix.ST_NODEV, unix.MS_NODEV},
		{unix.ST_NOEXEC, unix.MS_NOEXEC},
		{unix.ST_NOATIME, unix.MS_NOATIME},
		{unix.ST_NODIRATIME, unix.MS_NODIRATIME},
		{unix.ST_RELATIME, unix.MS_RELATIME},
	} {
		if statfsFlags&f.statfs != 0 {
			flags |= f.mount
		}
	}
	return flags
}

// runInView builds the root of the view, moves to it, and runs cmd in it. It
// must run on a locked thread that is not unlocked afterwards.
func (c *Launcher) runInView(ctx context.Context, plan *viewPlan, cmd *exec.Cmd) error {
	// The root, working directory and umask that the thread changes are its
	// own, and it can move to another mount namespace.
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return fmt.Errorf("unshare fs attributes: %w", err)
	}
	// Start from a mount namespace that holds none of the mounts of the
	// engine's operations, then leave it for a private one, as the engine does
	// for every process it starts. Without open_tree, the trees of the view can't
	// be moved from the engine's mount namespace to another, so the private one
	// is made from it, and holds its mounts until the pivot below.
	if !c.noOpenTree {
		if err := unix.Setns(int(c.cleanMntNS.Fd()), unix.CLONE_NEWNS); err != nil {
			return fmt.Errorf("setns clean mount namespace: %w", err)
		}
	}
	// Processes of the command are in a PID namespace of their own, and so
	// they can only signal each other.
	if err := unix.Unshare(unix.CLONE_NEWNS | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWPID); err != nil {
		return fmt.Errorf("unshare namespaces: %w", err)
	}
	if c.netNS != nil {
		if err := unix.Setns(int(c.netNS.Fd()), unix.CLONE_NEWNET); err != nil {
			return fmt.Errorf("setns empty network namespace: %w", err)
		}
	} else if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("unshare network namespace: %w", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}

	// The root is a file system of memory: it ends with the view, and holds
	// nothing but the paths of the view and an empty /tmp.
	root := c.rootDir
	if err := unix.Mount("tmpfs", root, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0755,size=64m"); err != nil {
		return fmt.Errorf("mount view root: %w", err)
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return fmt.Errorf("create view /tmp: %w", err)
	}
	if err := unix.Chmod(tmp, 0o1777); err != nil {
		return fmt.Errorf("make view /tmp writable: %w", err)
	}
	for _, l := range plan.links {
		if err := os.Symlink(l.target, filepath.Join(root, l.name)); err != nil {
			return fmt.Errorf("create view link %s: %w", l.name, err)
		}
	}
	for _, m := range plan.mounts {
		dst := filepath.Join(root, m.target)
		if m.dir {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return fmt.Errorf("create view path %s: %w", m.target, err)
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return fmt.Errorf("create view path %s: %w", m.target, err)
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return fmt.Errorf("create view path %s: %w", m.target, err)
			}
			f.Close()
		}
		if err := m.attach(dst); err != nil {
			return err
		}
	}
	if err := pivotRoot(root); err != nil {
		return err
	}
	if err := restrictCapabilities(); err != nil {
		return err
	}

	// The command has the umask of a process in a container, not the engine's
	// 0, with which Git leaves what it writes (a checkout's files, say) with
	// mode 666 and 777. It is set after the view is built, whose own paths have
	// modes of their own, and it is the thread's own, so it ends with the
	// thread; the command inherits it.
	syscall.Umask(0o022)

	// A process that dies when the engine does, however it ends the command
	// first: with the command at the top of its PID namespace, killing it
	// kills them all.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
		case <-done:
		}
	}()
	return cmd.Wait()
}

// pivotRoot makes root the root of this thread's mount namespace, and leaves
// nothing of the old root in it.
func pivotRoot(root string) error {
	oldRoot, err := unix.Open("/", unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open old root: %w", err)
	}
	defer unix.Close(oldRoot)
	newRoot, err := unix.Open(root, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open new root: %w", err)
	}
	defer unix.Close(newRoot)
	if err := unix.Fchdir(newRoot); err != nil {
		return fmt.Errorf("chdir to new root: %w", err)
	}
	// With the new root as its own old root, the old root is mounted on top of
	// it, and is then unmounted from there.
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot root: %w", err)
	}
	if err := unix.Fchdir(oldRoot); err != nil {
		return fmt.Errorf("chdir to old root: %w", err)
	}
	if err := unix.Mount("", ".", "", unix.MS_SLAVE|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("make old root slave: %w", err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount old root: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir to root: %w", err)
	}
	return nil
}

// keptCapabilities are the capabilities that a command in a view keeps. The
// files of a Directory can belong to any user and have any mode, as a program
// in the engine's own containers makes them, and Git runs as root: without
// CAP_DAC_OVERRIDE it can't read a file that root has no permission bit for.
// It reaches only the files of the view.
var keptCapabilities = []uintptr{unix.CAP_DAC_OVERRIDE}

// restrictCapabilities removes every capability of this thread but
// keptCapabilities, and from what a program it starts can have, and keeps it
// from gaining any.
func restrictCapabilities() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no new privileges: %w", err)
	}
	var keep [2]uint32
	for _, c := range keptCapabilities {
		keep[c/32] |= 1 << (c % 32)
	}
	kept := func(c uintptr) bool { return keep[c/32]&(1<<(c%32)) != 0 }
	for c := uintptr(0); ; c++ {
		if _, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, c, 0, 0, 0); err != nil {
			if errors.Is(err, unix.EINVAL) {
				break
			}
			return fmt.Errorf("read capability %d of the bounding set: %w", c, err)
		}
		if kept(c) {
			continue
		}
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, err)
		}
	}
	// Kernels before 4.3 have no ambient set, and fail with EINVAL. A program
	// that root starts then gets the capabilities of the bounding set.
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("clear ambient capabilities: %w", err)
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{
		{Effective: keep[0], Permitted: keep[0], Inheritable: keep[0]},
		{Effective: keep[1], Permitted: keep[1], Inheritable: keep[1]},
	}
	if err := unix.Capset(&header, &data[0]); err != nil {
		return fmt.Errorf("set capabilities: %w", err)
	}
	for _, c := range keptCapabilities {
		if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_RAISE, c, 0, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("keep capability %d: %w", c, err)
		}
	}
	return nil
}
