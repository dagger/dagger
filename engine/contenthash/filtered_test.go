package contenthash

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dagger/dagger/internal/fsutil"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"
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
	{"a file that a later pattern brings back", layercopy.Filter{Exclude: []string{"pkg/x/x.go", "!pkg"}}},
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

// A copy selects what the last matching pattern says, so a "!" pattern after a
// match brings back what the match rejected, and a key follows it. A Dockerfile's
// patterns keep moby's rule (Filter.DockerMatching), which rejects the file: the
// list tells the two rules apart.
func TestChecksumFilteredFollowsTheLastMatchingPattern(t *testing.T) {
	src := filteredTree(t, nil)
	exclude := []string{"pkg/x/x.go", "!pkg"}

	copied, filtered := copyDigest(t, src, layercopy.Filter{Exclude: exclude})
	assert.Equal(t, filtered, copied)
	everything, _ := copyDigest(t, src, layercopy.Filter{})
	assert.Equal(t, copied, everything, "the later !pkg brings back pkg/x/x.go")

	moby, _ := copyDigest(t, src, layercopy.Filter{Exclude: exclude, DockerMatching: true})
	assert.Assert(t, moby != copied, "moby's rule rejects pkg/x/x.go")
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

// syncedInfo is what a sync hands HandleChange for an entry: its stat, its
// digest, and whether the change says the digest covers the entry's content.
type syncedInfo struct {
	*statInfo
	dgst   digest.Digest
	covers bool
}

func (s syncedInfo) Digest() digest.Digest { return s.dgst }

func (s syncedInfo) ContentHashed() bool { return s.covers }

// syncEntry hands HandleChange the entry at rel of root, as a sync does. The
// digest of a file is of its content. That of a hard link a sync made is of the
// link's stat, which the sender sends with no size, and nothing of the content,
// and the change does not say it covers the content.
func syncEntry(t *testing.T, cc *cacheContext, root, rel, hardLinkTo string) {
	t.Helper()
	fp := filepath.Join(root, rel)
	fi, err := os.Lstat(fp)
	assert.NilError(t, err)
	stat := &fstypes.Stat{Path: rel, Mode: uint32(fi.Mode()), Size_: fi.Size(), ModTime: fi.ModTime().UnixNano()}
	assert.NilError(t, setUnixOpt(fp, fi, stat))
	if fi.Mode()&os.ModeSymlink != 0 {
		stat.Linkname, err = os.Readlink(fp)
		assert.NilError(t, err)
	}
	var dgst digest.Digest
	if hardLinkTo != "" {
		stat.Linkname = hardLinkTo
		stat.Size_ = 0
		entry := *stat
		entry.Xattrs = nil
		h, err := NewFromStat(&entry)
		assert.NilError(t, err)
		dgst = digest.NewDigest(digest.SHA256, h)
	} else {
		dgst, err = prepareDigest(fp, rel, fi)
		assert.NilError(t, err)
	}
	assert.NilError(t, cc.HandleChange(fsutil.ChangeKindAdd, "/"+rel, syncedInfo{&statInfo{stat}, dgst, hardLinkTo == ""}, nil))
}

// A hard link's record is answered when a sync found its source, and not when it
// did not: the digest the link comes with is of its stat alone, which two files
// with other content share. The link names its source by a path relative to the
// root of the tree, and the source is not found by a name that leaves the tree,
// or one that names a symlink or a directory, however late the entries arrive.
// Every other entry is answered whatever the link is.
func TestChecksumFilteredOfAHardLink(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	assert.NilError(t, os.Chmod(src, 0o755))
	writeFile(t, src, "a", "content of a")
	assert.NilError(t, os.Link(filepath.Join(src, "a"), filepath.Join(src, "b")))
	writeFile(t, src, "c", "content of c")
	writeFile(t, src, "other/x", "content of x")
	assert.NilError(t, os.Symlink("a", filepath.Join(src, "link")))

	for _, tc := range []struct {
		name string
		// linkname is the name the sync gives for the source of b.
		linkname string
		// linkFirst is whether b is handed over before the entries.
		linkFirst bool
		// answered is whether a filter that selects b is answered.
		answered bool
	}{
		{"the source is at the name", "a", false, true},
		{"the source is handed over after the link", "a", true, true},
		{"no entry is at the name", "sub/a", false, false},
		{"the name leaves the tree", "../a", false, false},
		{"the name leaves the tree before the entries", "../a", true, false},
		{"a symlink is at the name", "link", false, false},
		{"a symlink is handed over after the link", "link", true, false},
		{"a directory is at the name", "other", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newTestCacheContext(t)
			if tc.linkFirst {
				syncEntry(t, cc, src, "b", tc.linkname)
			}
			syncEntry(t, cc, src, "other", "")
			syncEntry(t, cc, src, "a", "")
			syncEntry(t, cc, src, "c", "")
			syncEntry(t, cc, src, "other/x", "")
			syncEntry(t, cc, src, "link", "")
			if !tc.linkFirst {
				syncEntry(t, cc, src, "b", tc.linkname)
			}

			for _, filter := range []layercopy.Filter{
				{Include: []string{"a"}},
				{Include: []string{"c", "other"}},
				{Include: []string{"link"}},
				{Include: []string{"b"}},
				{Include: []string{"a", "b"}},
				{},
			} {
				got, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", filter, emptyHeader(t))
				selectsB := len(filter.Include) == 0 || slices.Contains(filter.Include, "b")
				if selectsB && !tc.answered {
					assert.ErrorContains(t, err, "cover its content", "%v", filter.Include)
					continue
				}
				assert.NilError(t, err, "%v", filter.Include)
				want, _ := copyDigest(t, src, filter)
				assert.Equal(t, got, want, "%v", filter.Include)
			}
		})
	}
}

// A hard link whose change says its digest covers the content is answered
// whether or not its source is found: a file that was not changed since an
// earlier sync has the digest of its content in an extended attribute, which a
// link to it shares.
func TestChecksumFilteredOfAHardLinkWithTheDigestOfItsContent(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	assert.NilError(t, os.Chmod(src, 0o755))
	writeFile(t, src, "a", "content of a")
	assert.NilError(t, os.Link(filepath.Join(src, "a"), filepath.Join(src, "b")))

	cc := newTestCacheContext(t)
	syncEntry(t, cc, src, "a", "")
	// b is the link a sync read the digest of from the file, and names a source
	// that this sync has no entry for.
	fp := filepath.Join(src, "b")
	fi, err := os.Lstat(fp)
	assert.NilError(t, err)
	stat := &fstypes.Stat{Path: "b", Mode: uint32(fi.Mode()), ModTime: fi.ModTime().UnixNano(), Linkname: "elsewhere/a"}
	assert.NilError(t, setUnixOpt(fp, fi, stat))
	dgst, err := prepareDigest(fp, "b", fi)
	assert.NilError(t, err)
	assert.NilError(t, cc.HandleChange(fsutil.ChangeKindAdd, "/b", syncedInfo{&statInfo{stat}, dgst, true}, nil))

	filter := layercopy.Filter{Include: []string{"b"}}
	got, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", filter, emptyHeader(t))
	assert.NilError(t, err)
	want, _ := copyDigest(t, src, filter)
	assert.Equal(t, got, want)
}

// A file or symlink record is answered only when it says its digest covers the
// content: a scan says so, the save keeps it, and a record without it, as an
// engine saved before the field, is not answered.
func TestChecksumFilteredRefusesRecordsThatDoNotSayTheyCoverTheContent(t *testing.T) {
	ctx := context.Background()
	src := filteredTree(t, nil)
	md := &savedRefMetadata{saves: make(chan []byte, 8)}
	cc, err := newCacheContext(md)
	assert.NilError(t, err)
	filter := layercopy.Filter{Include: []string{"pkg/x", "a.go", "link"}}

	// The files are read once, to make the records.
	fileReadCounterEnable = true
	t.Cleanup(func() { fileReadCounterEnable = false })
	fileReadCounter.Store(0)
	first, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", filter, emptyHeader(t))
	assert.NilError(t, err)
	assert.Assert(t, fileReadCounter.Load() > 0)
	want, _ := copyDigest(t, src, filter)
	assert.Equal(t, first, want)

	// And they are answered again with no read.
	fileReadCounter.Store(0)
	again, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", filter, emptyHeader(t))
	assert.NilError(t, err)
	assert.Equal(t, again, first)
	assert.Equal(t, fileReadCounter.Load(), uint64(0))

	// The save keeps what the records say.
	cc.mu.Lock()
	assert.NilError(t, cc.saveLocked())
	cc.mu.Unlock()
	var saved CacheRecords
	assert.NilError(t, saved.Unmarshal(<-md.saves))
	var files int
	for _, p := range saved.Paths {
		if (p.Record.Type == CacheRecordTypeFile || p.Record.Type == CacheRecordTypeSymlink) && p.Record.Digest != "" {
			files++
			assert.Assert(t, p.Record.ContentHashed, "%q", convertKeyToPath([]byte(p.Path)))
		}
	}
	assert.Assert(t, files > 0)

	// Records without the field are not answered, except those of directories.
	cc.mu.Lock()
	txn := cc.tree.Txn()
	cc.tree.Root().Walk(func(k []byte, cr *CacheRecord) bool {
		if cr.Type == CacheRecordTypeFile || cr.Type == CacheRecordTypeSymlink {
			old := *cr
			old.ContentHashed = false
			txn.Insert(k, &old)
		}
		return false
	})
	cc.tree = txn.Commit()
	cc.mu.Unlock()
	_, err = cc.checksumFiltered(ctx, bindMountable{src}, "/", filter, emptyHeader(t))
	assert.ErrorContains(t, err, "cover its content")

	links := layercopy.Filter{Include: []string{"link", "dirlink", "dangling"}}
	_, err = cc.checksumFiltered(ctx, bindMountable{src}, "/", links, emptyHeader(t))
	assert.ErrorContains(t, err, "cover its content")

	directories := layercopy.Filter{Include: []string{"pkg/empty"}}
	got, err := cc.checksumFiltered(ctx, bindMountable{src}, "/", directories, emptyHeader(t))
	assert.NilError(t, err)
	want, _ = copyDigest(t, src, directories)
	assert.Equal(t, got, want)
}
