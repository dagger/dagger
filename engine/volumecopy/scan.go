package volumecopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// racyWindow is how close to a state's scan a file's change time must be for a
// save to read the file again. The kernel's clock for change times ticks every
// few milliseconds, so a file written after the scan, in the tick of the
// scan's last look at it, keeps the change time the state recorded.
const racyWindow = 20_000_000 // ns

// node is what a walk of the volume finds of one path.
type node struct {
	path   string
	kind   Kind
	mode   uint32
	uid    uint32
	gid    uint32
	mtime  int64
	ctime  int64
	size   int64
	dev    uint64
	ino    uint64
	nlink  uint64
	target string
}

type scanned struct {
	nodes []node
	// skipped counts what a volume's copy leaves out: sockets, pipes and
	// devices.
	skipped int
	dev     uint64
}

// scan lists everything under root, sorted by path, with the root first. It
// lists many directories at once, and counts the entries it has listed in
// progress, when that is not nil.
func scan(ctx context.Context, root string, workers int, progress *Progress) (*scanned, error) {
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		return nil, fmt.Errorf("stat %s: %w", root, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	res := &scanned{dev: uint64(st.Dev)} //nolint:unconvert // types differ by platform
	res.nodes = append(res.nodes, nodeOf("", &st, ""))
	if progress != nil {
		progress.Entries.Add(1)
	}

	var mu sync.Mutex
	eg, ctx := errgroup.WithContext(ctx)
	// sem bounds the directories being read at once. It is released before a
	// directory's children are started, so a walk never waits for its own.
	sem := make(chan struct{}, max(workers, 1)*4)
	var walk func(rel string)
	walk = func(rel string) {
		eg.Go(func() error {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
			local, subdirs, skipped, err := listDir(root, rel)
			<-sem
			if err != nil {
				return err
			}
			mu.Lock()
			res.nodes = append(res.nodes, local...)
			res.skipped += skipped
			mu.Unlock()
			if progress != nil {
				progress.Entries.Add(int64(len(local)))
			}
			for _, p := range subdirs {
				walk(p)
			}
			return nil
		})
	}
	walk("")
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	slices.SortFunc(res.nodes[1:], func(a, b node) int { return strings.Compare(a.path, b.path) })
	return res, nil
}

// listDir lists the directory at rel under root: its entries, which of them
// are directories, and how many it left out. A path that vanishes while the
// walk is on it is left out too.
func listDir(root, rel string) (nodes []node, subdirs []string, skipped int, _ error) {
	dir := root
	if rel != "" {
		dir = root + "/" + rel
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, 0, nil
		}
		return nil, nil, 0, fmt.Errorf("list %s: %w", dir, err)
	}
	nodes = make([]node, 0, len(des))
	for _, de := range des {
		p := de.Name()
		if rel != "" {
			p = rel + "/" + p
		}
		var st unix.Stat_t
		if err := unix.Lstat(root+"/"+p, &st); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return nil, nil, 0, fmt.Errorf("stat %s: %w", p, err)
		}
		var target string
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			subdirs = append(subdirs, p)
		case unix.S_IFREG:
		case unix.S_IFLNK:
			target, err = os.Readlink(root + "/" + p)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return nil, nil, 0, fmt.Errorf("read link %s: %w", p, err)
			}
		default:
			skipped++
			continue
		}
		nodes = append(nodes, nodeOf(p, &st, target))
	}
	return nodes, subdirs, skipped, nil
}

func nodeOf(path string, st *unix.Stat_t, target string) node {
	n := node{
		path:   path,
		mode:   st.Mode & 0o7777,
		uid:    st.Uid,
		gid:    st.Gid,
		mtime:  st.Mtim.Nano(),
		ctime:  st.Ctim.Nano(),
		size:   st.Size,
		dev:    uint64(st.Dev), //nolint:unconvert // types differ by platform
		ino:    st.Ino,
		nlink:  uint64(st.Nlink), //nolint:unconvert // types differ by platform
		target: target,
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		n.kind = KindDir
		n.size = 0
	case unix.S_IFLNK:
		n.kind = KindSymlink
		n.size = 0
	default:
		n.kind = KindFile
	}
	return n
}

// xattrSkipped are the extended attributes that belong to a file system's own
// bookkeeping and mean nothing on another.
var xattrSkipped = []string{"trusted.overlay.", "user.overlay."}

// readXattrs lists a path's extended attributes, without following a symlink,
// sorted by name.
func readXattrs(path string) ([]Xattr, error) {
	names, err := listXattr(path)
	if err != nil {
		return nil, err
	}
	var out []Xattr
	for _, name := range names {
		if hasAnyPrefix(name, xattrSkipped) {
			continue
		}
		value, ok, err := getXattr(path, name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, Xattr{Name: name, Value: value})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func listXattr(path string) ([]string, error) {
	for {
		size, err := unix.Llistxattr(path, nil)
		if err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENODATA) {
				return nil, nil
			}
			return nil, fmt.Errorf("list extended attributes of %s: %w", path, err)
		}
		if size == 0 {
			return nil, nil
		}
		buf := make([]byte, size)
		n, err := unix.Llistxattr(path, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list extended attributes of %s: %w", path, err)
		}
		var names []string
		for _, name := range bytes.Split(buf[:n], []byte{0}) {
			if len(name) > 0 {
				names = append(names, string(name))
			}
		}
		return names, nil
	}
}

// getXattr reads one attribute; ok is false when it is gone.
func getXattr(path, name string) (value []byte, ok bool, _ error) {
	for {
		size, err := unix.Lgetxattr(path, name, nil)
		if errors.Is(err, unix.ENODATA) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read extended attribute %s of %s: %w", name, path, err)
		}
		buf := make([]byte, size)
		n, err := unix.Lgetxattr(path, name, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if errors.Is(err, unix.ENODATA) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read extended attribute %s of %s: %w", name, path, err)
		}
		return buf[:n], true, nil
	}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
