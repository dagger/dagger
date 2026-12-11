package observer

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/contenthash"
	"github.com/dagger/dagger/util/hashutil"
)

// Paths are what a run read of one directory, as paths in it: what a record
// keeps of Reads.
type Paths struct {
	// Looked are the paths found in the directory.
	Looked []string
	// Listed are the directories in it whose names were read.
	Listed []string
	// Absent are the paths found missing from it. Paths under one of them are
	// missing too and are left out.
	Absent []string
}

// Classify sorts the reads of a filesystem into the paths of the directory at
// selector in it, which is on disk at root. The directory is as the run was
// given it: a name the run made itself is one it found missing.
func Classify(root, selector string, reads Reads) (Paths, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return Paths{}, err
	}
	defer dir.Close()
	selector = path.Join(".", selector)
	// inDir is p as a path of the directory, if it is in it.
	inDir := func(p string) (string, bool) {
		if selector == "." {
			return p, true
		}
		if p == selector {
			return ".", true
		}
		return strings.CutPrefix(p, selector+"/")
	}

	// The directory itself is always read: a stat of the mount point reaches
	// it without a lookup. So is every directory on the way to a path read.
	looked := map[string]bool{".": true}
	for _, p := range reads.Looked {
		if p, ok := inDir(p); ok {
			for ; p != "."; p = path.Dir(p) {
				looked[p] = true
			}
		}
	}
	var out Paths
	missing := map[string]bool{}
	for _, p := range slices.SortedFunc(maps.Keys(looked), byDepth) {
		if parent := path.Dir(p); p != "." && missing[parent] {
			missing[p] = true
			continue
		}
		switch _, err := dir.Lstat(p); {
		case err == nil:
			out.Looked = append(out.Looked, p)
		case isMissing(err):
			missing[p] = true
			out.Absent = append(out.Absent, p)
		default:
			return Paths{}, fmt.Errorf("read %q: %w", p, err)
		}
	}
	for _, p := range reads.Listed {
		p, ok := inDir(p)
		if !ok {
			continue
		}
		// A directory the run made lists only what the run put there.
		switch info, err := dir.Lstat(p); {
		case err == nil && info.IsDir():
			out.Listed = append(out.Listed, p)
		case err != nil && !isMissing(err):
			return Paths{}, fmt.Errorf("read %q: %w", p, err)
		}
	}
	slices.Sort(out.Looked)
	slices.Sort(out.Listed)
	slices.Sort(out.Absent)
	// Records are saved as JSON, which would save two names that are not UTF-8
	// as one.
	for _, p := range slices.Concat(out.Looked, out.Listed, out.Absent) {
		if !utf8.ValidString(p) {
			return Paths{}, fmt.Errorf("read %q: not UTF-8", p)
		}
	}
	return out, nil
}

// Digest is what the paths hold in the directory on disk at root. Two
// directories give the same one when each read of the paths sees the same in
// both. fileDigest is the digest of a regular file's metadata and contents.
// It fails when it can't tell what a path holds.
func Digest(root string, fileDigest func(p string) (digest.Digest, error), paths Paths) (digest.Digest, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	h := hashutil.NewHasher()
	defer func() {
		if h != nil {
			h.Close()
		}
	}()

	for _, p := range paths.Looked {
		entry := "missing"
		info, err := dir.Lstat(p)
		switch {
		case err == nil && info.Mode().IsRegular():
			d, err := fileDigest(p)
			if err != nil {
				return "", fmt.Errorf("digest %q: %w", p, err)
			}
			entry = d.String()
		case err == nil:
			header, err := contenthash.NewFileHash(filepath.Join(root, p), info)
			if err != nil {
				return "", fmt.Errorf("digest %q: %w", p, err)
			}
			entry = digest.NewDigest(digest.SHA256, header).String()
		case !isMissing(err):
			return "", fmt.Errorf("read %q: %w", p, err)
		}
		h = h.WithString("looked").WithString(p).WithDelim().WithString(entry).WithDelim()
	}
	for _, p := range paths.Listed {
		h = h.WithString("listed").WithString(p).WithDelim()
		info, err := dir.Lstat(p)
		switch {
		case err == nil && info.IsDir():
			entries, err := fs.ReadDir(dir.FS(), p)
			if err != nil {
				return "", fmt.Errorf("list %q: %w", p, err)
			}
			for _, entry := range entries {
				h = h.WithString(entry.Name()).WithDelim().WithString(entry.Type().String()).WithDelim()
			}
		case err == nil || isMissing(err):
			h = h.WithString("not a directory").WithDelim()
		default:
			return "", fmt.Errorf("list %q: %w", p, err)
		}
		h = h.WithDelim()
	}
	for _, p := range paths.Absent {
		found := "no"
		switch _, err := dir.Lstat(p); {
		case err == nil:
			found = "yes"
		case !isMissing(err):
			return "", fmt.Errorf("read %q: %w", p, err)
		}
		h = h.WithString("absent").WithString(p).WithDelim().WithString(found).WithDelim()
	}
	out := digest.Digest(h.DigestAndClose())
	h = nil
	return out, nil
}

// isMissing reports whether err says there is nothing at a path.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// byDepth orders paths with every parent before its children.
func byDepth(a, b string) int {
	depth := func(p string) int {
		if p == "." {
			return 0
		}
		return strings.Count(p, "/") + 1
	}
	if d := depth(a) - depth(b); d != 0 {
		return d
	}
	return strings.Compare(a, b)
}
