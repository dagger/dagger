package contenthash

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/layercopy"
	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
	"gotest.tools/v3/assert"
)

// filteredTree writes the tree the tests filter, then applies change to it.
func filteredTree(t *testing.T, change func(root string)) string {
	t.Helper()
	root := t.TempDir()
	assert.NilError(t, os.Chmod(root, 0o755))
	writeFile(t, root, "a.go", "package a")
	writeFile(t, root, "b_test.go", "package a")
	writeFile(t, root, "README.md", "readme")
	writeFile(t, root, "run.sh", "#!/bin/sh")
	assert.NilError(t, os.Chmod(filepath.Join(root, "run.sh"), 0o755))
	writeFile(t, root, "pkg/x/x.go", "package x")
	writeFile(t, root, "pkg/x/x_test.go", "package x")
	writeFile(t, root, "pkg/y/y.go", "package y")
	assert.NilError(t, os.MkdirAll(filepath.Join(root, "pkg/empty"), 0o755))
	writeFile(t, root, "docs/guide.md", "guide")
	writeFile(t, root, "secret/.hidden", "hidden")
	assert.NilError(t, os.Symlink("pkg/x/x.go", filepath.Join(root, "link")))
	assert.NilError(t, os.Symlink("pkg", filepath.Join(root, "dirlink")))
	assert.NilError(t, os.Symlink("nowhere", filepath.Join(root, "dangling")))
	if change != nil {
		change(root)
	}
	return root
}

// copyDigest is the digest of a directory that copying src with filter makes,
// and what ChecksumFiltered says it is without the copy.
func copyDigest(t *testing.T, src string, filter layercopy.Filter) (copied, filtered digest.Digest) {
	t.Helper()
	ctx := context.Background()
	empty := t.TempDir()
	assert.NilError(t, os.Chmod(empty, 0o755))
	header, err := RootHeaderDigest(ctx, bindMountable{empty})
	assert.NilError(t, err)

	dest := t.TempDir()
	assert.NilError(t, os.Chmod(dest, 0o755))
	copier, err := layercopy.NewCopier(layercopy.Mount{Root: dest})
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, copier.Close()) })
	assert.NilError(t, copier.Copy(ctx, layercopy.Mount{Root: src}, "/", "/", layercopy.CopyOptions{
		Filter:          filter,
		CopyDirContents: true,
		ReplaceExisting: true,
	}))
	copied, err = newTestCacheContext(t).Checksum(ctx, bindMountable{dest}, "/", ChecksumOpts{FollowLinks: true})
	assert.NilError(t, err)

	filtered, err = newTestCacheContext(t).checksumFiltered(ctx, bindMountable{src}, "/", filter, header)
	assert.NilError(t, err)
	return copied, filtered
}

var filteredCases = []struct {
	name   string
	filter layercopy.Filter
}{
	{"everything", layercopy.Filter{}},
	{"a package", layercopy.Filter{Include: []string{"pkg/x"}}},
	{"its go files", layercopy.Filter{Include: []string{"pkg/x/*.go"}}},
	{"packages without tests", layercopy.Filter{Include: []string{"pkg/**"}, Exclude: []string{"**/*_test.go"}}},
	{"all but two directories", layercopy.Filter{Exclude: []string{"docs", "secret"}}},
	{"go files and a package", layercopy.Filter{Include: []string{"*.go", "pkg/y"}}},
	{"an empty directory", layercopy.Filter{Include: []string{"pkg/empty"}}},
	{"links", layercopy.Filter{Include: []string{"link", "dirlink", "dangling"}}},
	{"a script", layercopy.Filter{Include: []string{"run.sh"}}},
	{"a file", layercopy.Filter{Include: []string{"README.md"}}},
	{"no file", layercopy.Filter{Include: []string{"nonexistent"}}},
	{"nothing", layercopy.Filter{Exclude: []string{"**"}}},
	{"all but a file of an excluded directory", layercopy.Filter{Exclude: []string{"pkg/**", "!pkg/y"}}},
	{"a hidden file", layercopy.Filter{Include: []string{"secret/.hidden"}}},
}

// The digest of a filtered directory is the digest of the copy it stands for,
// whatever the filter selects, and two filters give one digest when their
// copies are equal, and different digests when they are not.
func TestChecksumFilteredIsTheCopysDigest(t *testing.T) {
	src := filteredTree(t, nil)
	copied := map[string]digest.Digest{}
	filtered := map[string]digest.Digest{}
	for _, tc := range filteredCases {
		c, f := copyDigest(t, src, tc.filter)
		assert.Equal(t, f, c, tc.name)
		copied[tc.name], filtered[tc.name] = c, f
	}
	for i, a := range filteredCases {
		for _, b := range filteredCases[i+1:] {
			assert.Equal(t, filtered[a.name] == filtered[b.name], copied[a.name] == copied[b.name], "%s and %s", a.name, b.name)
		}
	}
}

// What a change of the tree does to the digest of what a filter selects is
// what it does to the copy's: a change to what is selected changes the digest,
// and a change to what is not leaves it as it is.
func TestChecksumFilteredFollowsWhatIsSelected(t *testing.T) {
	filter := layercopy.Filter{Include: []string{"pkg/**", "link", "dirlink"}, Exclude: []string{"**/*_test.go"}}
	base, baseFiltered := copyDigest(t, filteredTree(t, nil), filter)
	assert.Equal(t, baseFiltered, base)

	for _, tc := range []struct {
		name     string
		change   func(root string)
		selected bool
	}{
		{"content of a selected file", func(root string) { writeFile(t, root, "pkg/x/x.go", "package x // changed") }, true},
		{"mode of a selected file", func(root string) { assert.NilError(t, os.Chmod(filepath.Join(root, "pkg/x/x.go"), 0o755)) }, true},
		{"name of a selected file", func(root string) {
			assert.NilError(t, os.Rename(filepath.Join(root, "pkg/y/y.go"), filepath.Join(root, "pkg/y/z.go")))
		}, true},
		{"a selected file moved to another directory", func(root string) {
			assert.NilError(t, os.Rename(filepath.Join(root, "pkg/y/y.go"), filepath.Join(root, "pkg/x/y.go")))
		}, true},
		{"mode of a selected directory", func(root string) { assert.NilError(t, os.Chmod(filepath.Join(root, "pkg/x"), 0o700)) }, true},
		{"an empty directory added to a selected one", func(root string) { assert.NilError(t, os.Mkdir(filepath.Join(root, "pkg/x/new"), 0o755)) }, true},
		{"a selected directory emptied", func(root string) { assert.NilError(t, os.Remove(filepath.Join(root, "pkg/empty"))) }, true},
		{"target of a selected link", func(root string) {
			assert.NilError(t, os.Remove(filepath.Join(root, "link")))
			assert.NilError(t, os.Symlink("pkg/y/y.go", filepath.Join(root, "link")))
		}, true},
		{"a selected link made a file", func(root string) {
			assert.NilError(t, os.Remove(filepath.Join(root, "link")))
			writeFile(t, root, "link", "pkg/x/x.go")
		}, true},
		{"content of an excluded file", func(root string) { writeFile(t, root, "pkg/x/x_test.go", "package x // changed") }, false},
		{"content of a file outside the include", func(root string) { writeFile(t, root, "docs/guide.md", "changed") }, false},
		{"mode of a directory outside the include", func(root string) { assert.NilError(t, os.Chmod(filepath.Join(root, "docs"), 0o700)) }, false},
		{"a file added outside the include", func(root string) { writeFile(t, root, "extra.txt", "extra") }, false},
		{"a link added outside the include", func(root string) {
			assert.NilError(t, os.Symlink("a.go", filepath.Join(root, "other")))
		}, false},
		{"mode of the root", func(root string) { assert.NilError(t, os.Chmod(root, 0o700)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copied, filtered := copyDigest(t, filteredTree(t, tc.change), filter)
			assert.Equal(t, filtered, copied)
			assert.Equal(t, copied != base, tc.selected)
			assert.Equal(t, filtered != baseFiltered, tc.selected)
		})
	}
}

// A filter that reads files can't be answered from the digests of a snapshot.
func TestChecksumFilteredRefusesGitignore(t *testing.T) {
	root := filteredTree(t, nil)
	_, err := newTestCacheContext(t).checksumFiltered(context.Background(), bindMountable{root}, "/", layercopy.Filter{Gitignore: true}, "")
	assert.ErrorContains(t, err, "gitignore")
}

// The root is a subdirectory of the snapshot, as a directory selected below
// its root is.
func TestChecksumFilteredBelowTheRoot(t *testing.T) {
	ctx := context.Background()
	src := filteredTree(t, nil)
	empty := t.TempDir()
	assert.NilError(t, os.Chmod(empty, 0o755))
	header, err := RootHeaderDigest(ctx, bindMountable{empty})
	assert.NilError(t, err)
	filter := layercopy.Filter{Include: []string{"x/*.go", "empty"}}

	dest := t.TempDir()
	assert.NilError(t, os.Chmod(dest, 0o755))
	copier, err := layercopy.NewCopier(layercopy.Mount{Root: dest})
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, copier.Close()) })
	assert.NilError(t, copier.Copy(ctx, layercopy.Mount{Root: src}, "/pkg", "/", layercopy.CopyOptions{Filter: filter, CopyDirContents: true, ReplaceExisting: true}))
	want, err := newTestCacheContext(t).Checksum(ctx, bindMountable{dest}, "/", ChecksumOpts{FollowLinks: true})
	assert.NilError(t, err)

	got, err := newTestCacheContext(t).checksumFiltered(ctx, bindMountable{src}, "/pkg", filter, header)
	assert.NilError(t, err)
	assert.Equal(t, got, want)
}

// generatedTree writes a tree of directories, files, links and empty
// directories of various modes and contents, in which the names recur, so that
// different filters select different but overlapping files.
func generatedTree(t *testing.T, rng *rand.Rand) string {
	t.Helper()
	root := t.TempDir()
	assert.NilError(t, os.Chmod(root, 0o755))
	pick := func(from ...string) string { return from[rng.Intn(len(from))] }
	dirs := []string{""}
	for range 10 + rng.Intn(25) {
		parent := dirs[rng.Intn(len(dirs))]
		switch rng.Intn(6) {
		case 0:
			name := filepath.Join(parent, pick("a", "b", "c", "d"))
			if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
				continue
			}
			assert.NilError(t, os.Chmod(filepath.Join(root, name), pick2(rng, 0o755, 0o700)))
			dirs = append(dirs, name)
		case 1:
			name := filepath.Join(parent, pick("x.go", "y.go", "x_test.go", "z.md", "w.txt", ".hid", "run.sh"))
			if _, err := os.Lstat(filepath.Join(root, name)); err == nil {
				continue
			}
			writeFile(t, root, name, pick("one", "two", "package x"))
			assert.NilError(t, os.Chmod(filepath.Join(root, name), pick2(rng, 0o644, 0o755, 0o600)))
		case 2:
			name := filepath.Join(parent, pick("link", "dirlink", "dangling"))
			if _, err := os.Lstat(filepath.Join(root, name)); err == nil {
				continue
			}
			assert.NilError(t, os.Symlink(pick("x.go", "a", "../b", "nowhere", "/a/x.go"), filepath.Join(root, name)))
		default:
			name := filepath.Join(parent, pick("x.go", "y.go", "z.md", "w.txt"))
			if _, err := os.Lstat(filepath.Join(root, name)); err == nil {
				continue
			}
			writeFile(t, root, name, pick("one", "two", "package x"))
		}
	}
	return root
}

func pick2(rng *rand.Rand, a, b os.FileMode, more ...os.FileMode) os.FileMode {
	all := append([]os.FileMode{a, b}, more...)
	return all[rng.Intn(len(all))]
}

// Whatever tree and filter are generated, the digest of the filtered directory
// is that of the copy, and two filters of a tree give one digest exactly when
// their copies are equal.
func TestChecksumFilteredOfGeneratedTrees(t *testing.T) {
	includes := []string{"*.go", "a", "a/**", "b/*", "**/*.md", "*", "c", "a/b", "**/x.go", "run.sh", ".hid", "link*", "**/d", "a/*/x.go"}
	excludes := []string{"**/*_test.go", "a/b", "*.md", "b", "!a/b/x.go", "**/.hid", "d/**", "link*", "**/c"}
	for seed := range int64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			src := generatedTree(t, rng)
			var filters []layercopy.Filter
			filters = append(filters, layercopy.Filter{})
			for range 14 {
				var f layercopy.Filter
				for range rng.Intn(4) {
					f.Include = append(f.Include, includes[rng.Intn(len(includes))])
				}
				for range rng.Intn(3) {
					f.Exclude = append(f.Exclude, excludes[rng.Intn(len(excludes))])
				}
				filters = append(filters, f)
			}
			copied := make([]digest.Digest, len(filters))
			filtered := make([]digest.Digest, len(filters))
			for i, f := range filters {
				copied[i], filtered[i] = copyDigest(t, src, f)
				assert.Equal(t, filtered[i], copied[i], "include %v exclude %v", f.Include, f.Exclude)
			}
			for i := range filters {
				for j := i + 1; j < len(filters); j++ {
					assert.Equal(t, filtered[i] == filtered[j], copied[i] == copied[j], "%v and %v", filters[i], filters[j])
				}
			}
		})
	}
}

// emptyHeader is the digest of the header of an empty directory, as a copy
// makes it.
func emptyHeader(t *testing.T) digest.Digest {
	t.Helper()
	empty := t.TempDir()
	assert.NilError(t, os.Chmod(empty, 0o755))
	header, err := RootHeaderDigest(context.Background(), bindMountable{empty})
	assert.NilError(t, err)
	return header
}

// A selected entry with an extended attribute the digest counts is not
// answered, because the copy may not keep it. One that is not selected does not
// matter.
func TestChecksumFilteredRefusesXattrs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, path, selected string }{
		{"a file", "pkg/x/x.go", "pkg/x"},
		{"a directory", "pkg/x", "pkg/x/*.go"},
		{"the marker of an overlay layer", "pkg/x", "pkg/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filteredTree(t, nil)
			attr := "user.test"
			if tc.name == "the marker of an overlay layer" {
				attr = "user.overlay.opaque"
			}
			if err := unix.Setxattr(filepath.Join(src, tc.path), attr, []byte("x"), 0); err != nil {
				t.Skipf("no extended attributes here: %v", err)
			}
			_, err := newTestCacheContext(t).checksumFiltered(ctx, bindMountable{src}, "/", layercopy.Filter{Include: []string{tc.selected}}, emptyHeader(t))
			assert.ErrorContains(t, err, "extended attribute")

			// What is not selected is answered, as the copy has it.
			copied, filtered := copyDigest(t, src, layercopy.Filter{Include: []string{"pkg/y"}})
			assert.Equal(t, filtered, copied)
		})
	}
}

// A name with the byte the checksum of a directory seeks to when it skips what
// is below the directory is not answered. A selection without it is.
func TestChecksumFilteredRefusesANameWithAnFFByte(t *testing.T) {
	src := filteredTree(t, func(root string) { writeFile(t, root, "pkg/x/\xffx", "odd") })
	_, err := newTestCacheContext(t).checksumFiltered(context.Background(), bindMountable{src}, "/", layercopy.Filter{Include: []string{"pkg"}}, emptyHeader(t))
	assert.ErrorContains(t, err, "0xff")

	copied, filtered := copyDigest(t, src, layercopy.Filter{Include: []string{"pkg/y"}})
	assert.Equal(t, filtered, copied)
}

// A selected entry whose record holds a digest of another algorithm, as a
// snapshot saved before the engine hashed with SHA-256 does, is not answered,
// because the copy hashes it again.
func TestChecksumFilteredRefusesADigestOfAnotherAlgorithm(t *testing.T) {
	ctx := context.Background()
	src := filteredTree(t, nil)
	cc := newTestCacheContext(t)
	_, err := cc.Checksum(ctx, bindMountable{src}, "/", ChecksumOpts{FollowLinks: true})
	assert.NilError(t, err)

	cc.mu.Lock()
	txn := cc.tree.Txn()
	key := convertPathToKey(keyPath("/pkg/x/x.go"))
	cr, ok := txn.Get(key)
	assert.Assert(t, ok)
	txn.Insert(key, &CacheRecord{Type: cr.Type, Digest: digest.NewDigestFromBytes(hashutil.XXH3, []byte("12345678"))})
	cc.tree = txn.Commit()
	cc.mu.Unlock()

	_, err = cc.checksumFiltered(ctx, bindMountable{src}, "/", layercopy.Filter{Include: []string{"pkg/x"}}, emptyHeader(t))
	assert.ErrorContains(t, err, "xxh3")

	got, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", layercopy.Filter{Include: []string{"pkg/y"}}, emptyHeader(t))
	assert.NilError(t, err)
	want, _ := copyDigest(t, src, layercopy.Filter{Include: []string{"pkg/y"}})
	assert.Equal(t, got, want)
}
