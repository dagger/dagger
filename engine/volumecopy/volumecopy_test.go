package volumecopy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
	"weak"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"
	"golang.org/x/sys/unix"
	"gotest.tools/v3/golden"
)

// fixture builds a tree with what a cache volume holds: many small files,
// files that are cut in extents, copies of the same contents, empty files,
// read-only files and directories, links, other owners and extended
// attributes.
type fixture struct {
	t      *testing.T
	root   string
	rng    *rand.ChaCha8
	xattrs bool
	asRoot bool
	medium []byte
}

func newFixture(t *testing.T) *fixture {
	var seed [32]byte
	copy(seed[:], "volumecopy test fixture")
	f := &fixture{t: t, root: t.TempDir(), rng: rand.NewChaCha8(seed), asRoot: os.Getuid() == 0}
	t.Cleanup(func() { makeWritable(f.root) })
	return f
}

// makeWritable lets the test's temporary directory be removed by a user
// that doesn't own what is in it.
func makeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
}

func (f *fixture) random(n int) []byte {
	b := make([]byte, n)
	_, _ = f.rng.Read(b)
	return b
}

// text is data that compresses well.
func (f *fixture) text(n int) []byte {
	var sb strings.Builder
	for i := 0; sb.Len() < n; i++ {
		fmt.Fprintf(&sb, "line %d of a file that a build tool wrote, with words repeated: cache cache cache\n", i%97)
	}
	return []byte(sb.String()[:n])
}

func (f *fixture) at(i int) time.Time {
	return time.Date(2020, 1, 2, 3, 4, 5, 123456789, time.UTC).Add(time.Duration(i)*time.Second + time.Duration(i*7919)*time.Nanosecond)
}

func (f *fixture) write(path string, data []byte, mode os.FileMode, i int) {
	f.t.Helper()
	full := filepath.Join(f.root, path)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(f.t, os.WriteFile(full, data, 0o600))
	require.NoError(f.t, os.Chmod(full, mode))
	require.NoError(f.t, os.Chtimes(full, f.at(i), f.at(i)))
}

func (f *fixture) build() {
	t := f.t
	for i := 0; i < 300; i++ {
		var data []byte
		size := (i * 977) % 40000
		if i%2 == 0 {
			data = f.text(size)
		} else {
			data = f.random(size)
		}
		f.write(fmt.Sprintf("d%d/e%d/file%03d", i%7, i%3, i), data, 0o644, i)
	}
	f.write("empty", nil, 0o644, 301)
	f.write("exec.sh", f.text(100), 0o755, 302)
	f.write("private", f.random(10), 0o600, 303)
	f.write("readonly", f.random(20), 0o444, 304)
	f.write("group-write", f.random(30), 0o664, 305)
	f.write("setuid", f.random(40), os.FileMode(0o755)|os.ModeSetuid, 306)

	// A file of 300 KiB, and another with its contents.
	f.medium = f.random(300 << 10)
	f.write("medium/a", f.medium, 0o644, 307)
	f.write("other/medium-copy", f.medium, 0o640, 308)
	// A file of 9 MiB, which is three extents, and another with its contents.
	big := f.random(9 << 20)
	f.write("big/data", big, 0o644, 309)
	f.write("big/data-copy", big, 0o644, 310)
	// A read-only file of 5 MiB.
	f.write("big/ro", f.random(5<<20), 0o444, 311)
	// Read-only directories, as Go's module cache has.
	f.write("ro/a/file", f.text(1000), 0o444, 312)
	f.write("ro/b", f.text(500), 0o444, 313)

	require.NoError(t, os.MkdirAll(filepath.Join(f.root, "links"), 0o755))
	require.NoError(t, os.Symlink("../d0/e0/file000", filepath.Join(f.root, "links/relative")))
	require.NoError(t, os.Symlink("/absolute/target", filepath.Join(f.root, "links/absolute")))
	require.NoError(t, os.Symlink("missing", filepath.Join(f.root, "links/dangling")))
	f.write("hl/one", f.text(2000), 0o644, 314)
	require.NoError(t, os.Link(filepath.Join(f.root, "hl/one"), filepath.Join(f.root, "hl/two")))
	require.NoError(t, os.MkdirAll(filepath.Join(f.root, "d2"), 0o755))
	require.NoError(t, os.Link(filepath.Join(f.root, "hl/one"), filepath.Join(f.root, "d2/hardlink")))

	if err := unix.Lsetxattr(filepath.Join(f.root, "exec.sh"), "user.volumecopy", []byte("a value"), 0); err == nil {
		f.xattrs = true
		require.NoError(t, unix.Lsetxattr(filepath.Join(f.root, "d0"), "user.dir", []byte{0, 1, 2}, 0))
		require.NoError(t, unix.Lsetxattr(filepath.Join(f.root, "big/data"), "user.big", nil, 0))
	}
	if f.asRoot {
		require.NoError(t, os.Lchown(filepath.Join(f.root, "readonly"), 1234, 5678))
		require.NoError(t, os.Lchown(filepath.Join(f.root, "d1/e1/file001"), 11, 22))
		require.NoError(t, os.Lchown(filepath.Join(f.root, "d3"), 33, 44))
		require.NoError(t, os.Lchown(filepath.Join(f.root, "links/relative"), 55, 66))
		require.NoError(t, os.Lchown(filepath.Join(f.root, "big/ro"), 77, 88))
	}
	require.NoError(t, os.Chmod(filepath.Join(f.root, "ro/a"), 0o555))
	require.NoError(t, os.Chmod(filepath.Join(f.root, "ro"), 0o555))
	require.NoError(t, os.Chmod(filepath.Join(f.root, "d4"), 0o750))
	f.setDirTimes()
}

// setDirTimes gives every directory a time of its own, deepest first, after
// everything is made.
func (f *fixture) setDirTimes() {
	var dirs []string
	require.NoError(f.t, filepath.WalkDir(f.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return err
	}))
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for i, d := range dirs {
		require.NoError(f.t, os.Chtimes(d, f.at(1000+i), f.at(1000+i)))
	}
}

type entryInfo struct {
	Kind   string
	Mode   uint32
	UID    uint32
	GID    uint32
	Mtime  int64
	Size   int64
	Sum    string
	Target string
	Xattrs string
}

// snapshot describes everything under root, and which paths are hard links to
// each other.
func snapshot(t *testing.T, root string) (map[string]entryInfo, []string) {
	t.Helper()
	infos := map[string]entryInfo{}
	groups := map[uint64][]string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			rel = ""
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		info := entryInfo{Mode: st.Mode & 0o7777, UID: st.Uid, GID: st.Gid, Mtime: st.Mtim.Nano()}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			info.Kind = "dir"
		case unix.S_IFLNK:
			info.Kind = "symlink"
			info.Target, err = os.Readlink(p)
			if err != nil {
				return err
			}
		case unix.S_IFREG:
			info.Kind, info.Size = "file", st.Size
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			info.Sum = hex.EncodeToString(sum[:])
			if st.Nlink > 1 {
				groups[st.Ino] = append(groups[st.Ino], rel)
			}
		}
		xs, err := readXattrs(p)
		if err != nil {
			return err
		}
		info.Xattrs = fmt.Sprintf("%q", xs)
		infos[rel] = info
		return nil
	}))
	var links []string
	for _, g := range groups {
		sort.Strings(g)
		links = append(links, strings.Join(g, " "))
	}
	sort.Strings(links)
	return infos, links
}

func requireSameTree(t *testing.T, want, got string) {
	t.Helper()
	wantInfos, wantLinks := snapshot(t, want)
	gotInfos, gotLinks := snapshot(t, got)
	var diffs []string
	for p, w := range wantInfos {
		g, ok := gotInfos[p]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("%q is missing", p))
		} else if g != w {
			diffs = append(diffs, fmt.Sprintf("%q is %+v, and should be %+v", p, g, w))
		}
	}
	for p := range gotInfos {
		if _, ok := wantInfos[p]; !ok {
			diffs = append(diffs, fmt.Sprintf("%q should not be there", p))
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 10 {
		diffs = append(diffs[:10], fmt.Sprintf("and %d more", len(diffs)-10))
	}
	require.Empty(t, diffs, "the trees differ")
	require.Equal(t, wantLinks, gotLinks, "the hard links differ")
}

// dirFetcher serves objects from files named by their digests.
type dirFetcher struct {
	dirs    []string
	hook    func(ctx context.Context, obj Object, off int64) error
	corrupt func(obj Object) bool

	cur, max atomic.Int64
	mu       sync.Mutex
	seen     map[digest.Digest]int
}

func (f *dirFetcher) Fetch(ctx context.Context, obj Object, off int64, p []byte) error {
	n := f.cur.Add(1)
	defer f.cur.Add(-1)
	for {
		m := f.max.Load()
		if n <= m || f.max.CompareAndSwap(m, n) {
			break
		}
	}
	f.mu.Lock()
	if f.seen == nil {
		f.seen = map[digest.Digest]int{}
	}
	f.seen[obj.Digest]++
	f.mu.Unlock()
	if f.hook != nil {
		if err := f.hook(ctx, obj, off); err != nil {
			return err
		}
	}
	for _, d := range f.dirs {
		file, err := os.Open(filepath.Join(d, obj.Digest.Encoded()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer file.Close()
		if _, err := file.ReadAt(p, off); err != nil {
			return err
		}
		if f.corrupt != nil && f.corrupt(obj) && len(p) > 0 {
			p[0] ^= 0xff
		}
		return nil
	}
	return fmt.Errorf("the object %s is in none of the directories", obj.Digest)
}

func (f *dirFetcher) fetched(d digest.Digest) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[d]
}

func testPool() *Pool {
	return NewPool(PoolOptions{Connections: 8, Workers: 4, InFlight: 8 << 20, Idle: 10 * time.Second})
}

func saveTree(t *testing.T, root string, prev *State, mod func(*SaveOptions)) (*Saved, string) {
	t.Helper()
	dir := t.TempDir()
	opts := SaveOptions{Name: "test volume", Dir: dir, Workers: 4}
	if mod != nil {
		mod(&opts)
	}
	res, err := Save(context.Background(), root, prev, opts)
	require.NoError(t, err)
	// No object is named twice.
	seen := map[digest.Digest]bool{}
	for _, o := range res.Objects {
		require.False(t, seen[o.Digest], "the object %s is in the copy twice", o.Digest)
		seen[o.Digest] = true
	}
	for _, o := range res.New {
		require.True(t, seen[o.Digest], "the new object %s is not in the copy", o.Digest)
	}
	require.Len(t, res.State.Manifest.Objects, len(res.Objects)-1)
	return res, dir
}

func fillTree(t *testing.T, objects []Object, dirs ...string) (string, *Filled) {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	filled, err := testPool().Fill(context.Background(), &dirFetcher{dirs: dirs}, objects, root)
	require.NoError(t, err)
	return root, filled
}

// pass lets the time of the files written so far be further in the past than
// the window in which a save reads a file again.
func pass() { time.Sleep(3 * racyWindow / 1_000_000 * time.Millisecond) }

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	t.Logf("as root: %v, with extended attributes: %v", fx.asRoot, fx.xattrs)
	pass()
	res, dir := saveTree(t, fx.root, nil, nil)

	require.Equal(t, res.New[0].Digest, res.Objects[0].Digest, "the manifest is first")
	require.Equal(t, 2, res.Stats.Deduped, "the two copies of contents are stored once")
	require.Zero(t, res.Stats.Unchanged)
	require.NotEmpty(t, res.State.Manifest.Packs)
	t.Logf("saved %d entries in %d new objects, %d packs: %d bytes raw, %d packed", res.Stats.Entries, res.Stats.NewObjects, res.Stats.NewPacks, res.Stats.PackedRawBytes, res.Stats.PackedBytes)

	// Every file that has contents has its hash, in the state of the save and
	// in the manifest the fill read.
	root, filled := fillTree(t, res.Objects, dir)
	hashes := 0
	for i, e := range res.State.Manifest.Entries {
		require.Equal(t, e.Hash, filled.State.Manifest.Entries[i].Hash, e.Path)
		if e.Kind != KindFile || e.Size == 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(fx.root, e.Path))
		require.NoError(t, err)
		require.Equal(t, xxh3.Hash128(data).Bytes(), e.Hash, e.Path)
		hashes++
	}
	require.Greater(t, hashes, 300)
	requireSameTree(t, fx.root, root)
	require.Zero(t, filled.Stats.XattrErrors)
	if fx.xattrs {
		xs, err := readXattrs(filepath.Join(root, "exec.sh"))
		require.NoError(t, err)
		require.Equal(t, []Xattr{{Name: "user.volumecopy", Value: []byte("a value")}}, xs)
	}

	// A save of the filled volume, at once, finds nothing changed, and its copy
	// is the same: that is also so for the hard linked files, whose change times
	// the links moved.
	res2, _ := saveTree(t, root, filled.State, nil)
	require.Zero(t, res2.Stats.Changed)
	require.Equal(t, res2.Stats.Files, res2.Stats.Unchanged)
	require.True(t, res2.Unchanged, "the copy is the one before")
	require.Empty(t, res2.New)
}

func TestSaveOnTop(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res1, dir1 := saveTree(t, fx.root, nil, nil)
	pass()

	// Change the volume in the ways that tools do.
	r := func(p string) string { return filepath.Join(fx.root, p) }
	require.NoError(t, os.WriteFile(r("d0/e0/file000"), fx.random(12345), 0o644))
	// Other contents of the same size, with the time put back.
	old, err := os.Stat(r("d1/e1/file001"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(r("d1/e1/file001"), fx.random(int(old.Size())), 0o644))
	require.NoError(t, os.Chtimes(r("d1/e1/file001"), old.ModTime(), old.ModTime()))
	fx.write("new/small", fx.random(500), 0o644, 2001)
	fx.write("new/medium", fx.random(400<<10), 0o644, 2002)
	fx.write("new/medium-copy", fx.medium, 0o644, 2003)
	require.NoError(t, os.Remove(r("d2/e2/file002")))
	require.NoError(t, os.RemoveAll(r("d3")))
	require.NoError(t, os.Rename(r("d4"), r("d4-renamed")))
	require.NoError(t, os.Chmod(r("exec.sh"), 0o700))
	require.NoError(t, os.Chtimes(r("private"), fx.at(3001), fx.at(3001)))
	appendTo, err := os.OpenFile(r("big/data"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = appendTo.Write(fx.random(1 << 20))
	require.NoError(t, err)
	require.NoError(t, appendTo.Close())
	if fx.xattrs {
		require.NoError(t, unix.Lsetxattr(r("exec.sh"), "user.volumecopy", []byte("another value"), 0))
	}
	fx.setDirTimes()
	pass()

	res2, dir2 := saveTree(t, fx.root, res1.State, nil)
	t.Logf("the second save: %+v", res2.Stats)
	require.False(t, res2.Unchanged)
	require.Greater(t, res2.Stats.Unchanged, res2.Stats.Changed*2, "most files are as they were")
	require.GreaterOrEqual(t, res2.Stats.Deduped, 1, "a new file with the contents of an old one is not stored again")
	require.GreaterOrEqual(t, res2.Stats.Touched, 2, "files that only changed their mode or their time keep their packs")
	require.Less(t, res2.Stats.PackedRawBytes, int64(14<<20), "the save packed what changed")

	root, _ := fillTree(t, res2.Objects, dir1, dir2)
	requireSameTree(t, fx.root, root)

	// And once more, with nothing changed: the same copy.
	pass()
	res3, _ := saveTree(t, fx.root, res2.State, nil)
	require.True(t, res3.Unchanged)
}

func TestIdenticalObjectsAreOne(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fx := &fixture{t: t, root: root, rng: rand.NewChaCha8([32]byte{4})}
	data := fx.random(1000)
	fx.write("a", data, 0o644, 1)
	pass()
	res1, dir1 := saveTree(t, root, nil, nil)
	require.Len(t, res1.State.Manifest.Objects, 1)

	// A file with the contents of the first, which a save packs as it did the
	// first, makes the same object.
	fx.write("b", data, 0o644, 2)
	pass()
	res2, dir2 := saveTree(t, root, res1.State, nil)
	require.Len(t, res2.State.Manifest.Objects, 1, "the object is the same")
	require.Zero(t, res2.Stats.NewObjects)
	require.Len(t, res2.New, 1, "and only the manifest is new")
	require.Equal(t, 1, res2.Stats.NewPacks)

	filled, _ := fillTree(t, res2.Objects, dir1, dir2)
	requireSameTree(t, root, filled)
}

func TestSpecialFilesAreLeftOut(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fx := &fixture{t: t, root: root, rng: rand.NewChaCha8([32]byte{3})}
	fx.write("file", fx.random(100), 0o644, 1)
	require.NoError(t, unix.Mkfifo(filepath.Join(root, "pipe"), 0o644))
	l, err := net.Listen("unix", filepath.Join(root, "socket"))
	require.NoError(t, err)
	defer l.Close()
	pass()
	res, dir := saveTree(t, root, nil, nil)
	require.Equal(t, 2, res.Stats.Skipped)
	filled, _ := fillTree(t, res.Objects, dir)
	_, err = os.Lstat(filepath.Join(filled, "file"))
	require.NoError(t, err)
	for _, name := range []string{"pipe", "socket"} {
		_, err = os.Lstat(filepath.Join(filled, name))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

// contentFiles counts the files of a copy that have contents.
func contentFiles(m *Manifest) int {
	n := 0
	for _, e := range m.Entries {
		if e.Kind == KindFile && e.Size > 0 {
			n++
		}
	}
	return n
}

func TestRacyFile(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res, _ := saveTree(t, fx.root, nil, nil)
	// A state that says it was scanned long before the files were written can
	// not vouch for any of them.
	st := res.State
	st.ScanStart = 0
	res2, _ := saveTree(t, fx.root, st, nil)
	require.Zero(t, res2.Stats.Unchanged)
	require.Equal(t, res2.Stats.Files, res2.Stats.Changed)
	// Every file with contents is read, and none is packed again.
	require.Equal(t, contentFiles(res.State.Manifest), res2.Stats.Touched)
	require.Zero(t, res2.Stats.PackedRawBytes)
	require.True(t, res2.Unchanged, "the copy is the one before")
}

func TestTouchedFiles(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res1, dir1 := saveTree(t, fx.root, nil, nil)
	pass()

	// A tool that sets the time of every file it reads, as Go's build cache
	// does, and one that changes a mode and sets it back.
	var files int
	require.NoError(t, filepath.WalkDir(fx.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		return os.Chtimes(p, fx.at(5000+files), fx.at(5000+files))
	}))
	pass()

	res2, dir2 := saveTree(t, fx.root, res1.State, nil)
	t.Logf("the second save: %+v", res2.Stats)
	require.Zero(t, res2.Stats.Unchanged)
	require.Equal(t, contentFiles(res1.State.Manifest), res2.Stats.Touched, "every file with contents was read, and was as it was")
	require.Zero(t, res2.Stats.PackedRawBytes)
	require.Zero(t, res2.Stats.NewPacks)
	require.Zero(t, res2.Stats.NewObjects, "no data object is made")
	require.Zero(t, res2.Stats.Dropped)
	require.Len(t, res2.New, 1, "only the manifest is new, for the new times")
	require.False(t, res2.Unchanged)

	root, _ := fillTree(t, res2.Objects, dir1, dir2)
	requireSameTree(t, fx.root, root)
}

func TestRepackWhenMostlyDead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fx := &fixture{t: t, root: root, rng: rand.NewChaCha8([32]byte{1})}
	// Sixteen files of 1 MiB: four packs of four files, each its own object.
	for i := 0; i < 16; i++ {
		fx.write(fmt.Sprintf("f%02d", i), fx.random(1<<20), 0o644, i)
	}
	pass()
	small := func(o *SaveOptions) { o.objectMax = 1 << 20; o.smallObject = 1 }
	res1, dir1 := saveTree(t, root, nil, small)
	require.Len(t, res1.State.Manifest.Objects, 4)
	pass()

	// Three of the first pack's four files go: it is three quarters dead.
	for i := 0; i < 3; i++ {
		require.NoError(t, os.Remove(filepath.Join(root, fmt.Sprintf("f%02d", i))))
	}
	res2, dir2 := saveTree(t, root, res1.State, small)
	require.Equal(t, 1, res2.Stats.Dropped, "the mostly dead object is dropped")
	require.Equal(t, 1, res2.Stats.NewPacks, "and its live file is packed again")
	require.Len(t, res2.State.Manifest.Objects, 4)
	for _, o := range res2.State.Manifest.Objects {
		require.NotEqual(t, res1.State.Manifest.Objects[0].Digest, o.Digest, "the old object is not in the copy")
	}

	f := &dirFetcher{dirs: []string{dir1, dir2}}
	filled := t.TempDir()
	_, err := testPool().Fill(context.Background(), f, res2.Objects, filled)
	require.NoError(t, err)
	require.Zero(t, f.fetched(res1.State.Manifest.Objects[0].Digest), "nothing downloads the dropped object")
	requireSameTree(t, root, filled)

	// One of two packs that are mostly live stays.
	require.NoError(t, os.Remove(filepath.Join(root, "f04")))
	pass()
	res3, _ := saveTree(t, root, res2.State, small)
	require.Zero(t, res3.Stats.Dropped)
	require.Zero(t, res3.Stats.NewPacks)
}

func TestMergeSmallObjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fx := &fixture{t: t, root: root, rng: rand.NewChaCha8([32]byte{2})}
	var dirs []string
	var prev *State
	var res *Saved
	for i := 0; i <= MaxSmallObjects+1; i++ {
		fx.write(fmt.Sprintf("file%02d", i), fx.random(1000), 0o644, i)
		pass()
		var dir string
		res, dir = saveTree(t, root, prev, nil)
		dirs = append(dirs, dir)
		prev = res.State
		if i < MaxSmallObjects {
			require.Len(t, res.State.Manifest.Objects, i+1, "each save adds a small object")
		}
	}
	require.Len(t, res.State.Manifest.Objects, 1, "more than %d small objects are packed together", MaxSmallObjects)
	require.Equal(t, MaxSmallObjects+1, res.Stats.Dropped)
	filled := t.TempDir()
	_, err := testPool().Fill(context.Background(), &dirFetcher{dirs: dirs[len(dirs)-1:]}, res.Objects, filled)
	require.NoError(t, err)
	requireSameTree(t, root, filled)
}

func TestFillRefusesWhatIsNotTheCopy(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res, dir := saveTree(t, fx.root, nil, nil)

	t.Run("a pack that was changed", func(t *testing.T) {
		pk := res.State.Manifest.Packs[0]
		f := &dirFetcher{dirs: []string{dir}, corrupt: func(o Object) bool { return o.Digest == res.State.Manifest.Objects[pk.Object].Digest }}
		_, err := testPool().Fill(context.Background(), f, res.Objects, t.TempDir())
		require.ErrorContains(t, err, "digest")
	})
	t.Run("a manifest that was changed", func(t *testing.T) {
		f := &dirFetcher{dirs: []string{dir}, corrupt: func(o Object) bool { return o.Digest == res.Objects[0].Digest }}
		_, err := testPool().Fill(context.Background(), f, res.Objects, t.TempDir())
		require.ErrorContains(t, err, "digest")
	})
	t.Run("an object that is missing", func(t *testing.T) {
		_, err := testPool().Fill(context.Background(), &dirFetcher{dirs: []string{dir}}, res.Objects[:1], t.TempDir())
		require.ErrorContains(t, err, "does not have")
	})
}

func TestFillStallsAndStops(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res, dir := saveTree(t, fx.root, nil, nil)
	hang := func(ctx context.Context, obj Object, _ int64) error {
		if obj.Digest == res.Objects[0].Digest {
			return nil
		}
		<-ctx.Done()
		return context.Cause(ctx)
	}

	t.Run("no pack arrives", func(t *testing.T) {
		pool := NewPool(PoolOptions{Connections: 4, Workers: 2, Idle: 200 * time.Millisecond})
		start := time.Now()
		_, err := pool.Fill(context.Background(), &dirFetcher{dirs: []string{dir}, hook: hang}, res.Objects, t.TempDir())
		require.ErrorIs(t, err, errIdle)
		require.Less(t, time.Since(start), 5*time.Second)
	})
	t.Run("the caller gives up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := testPool().Fill(ctx, &dirFetcher{dirs: []string{dir}, hook: hang}, res.Objects, t.TempDir())
		require.ErrorIs(t, err, context.Canceled)
	})
}

// A pass whose context ends runs no more calls than those that had begun, and
// returns the cause of the end though no call failed: a fill that was cancelled
// would otherwise report that it succeeded.
func TestForEachStopsWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	const workers, n, cancelAt = 4, 20000, 50
	stopped := errors.New("the engine is stopping")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	// The count and the cancellation are one step, so a call that counts itself
	// after it began after the cancellation. Only a worker that had passed its
	// check of the context can begin one, and each of the others can once.
	var mu sync.Mutex
	var calls, afterCancel int
	err := forEach(ctx, n, workers, func(context.Context, int) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		switch {
		case calls == cancelAt:
			cancel(stopped)
		case calls > cancelAt:
			afterCancel++
		}
		return nil
	})
	require.ErrorIs(t, err, stopped)
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, calls, cancelAt)
	require.LessOrEqual(t, afterCancel, workers-1, "calls began after the context ended")
}

// A pass whose context has ended makes no goroutine for its calls: a fill's
// pass over hundreds of thousands of directories would otherwise be held until
// its producer had gone through them all. The test counts allocations, one of
// which the producer makes for each goroutine, so it does not run in parallel
// with the others.
func TestForEachMakesNoGoroutinesOnceItsContextEnded(t *testing.T) {
	stopped := errors.New("the engine is stopping")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(stopped)
	var calls atomic.Int64
	var err error
	allocs := testing.AllocsPerRun(3, func() {
		err = forEach(ctx, 100000, 4, func(context.Context, int) error {
			calls.Add(1)
			return nil
		})
	})
	require.ErrorIs(t, err, stopped)
	require.Zero(t, calls.Load())
	require.Less(t, allocs, 1000.0, "the pass made a goroutine for each of its calls")
}

// A call that the producer waited to start while the context ended does not
// run: its function may not look at the context, and would succeed, so that
// the pass, with no call left to start, would return nil.
func TestForEachDoesNotRunACallThatWaitedForAWorkerWhenItsContextEnded(t *testing.T) {
	t.Parallel()
	stopped := errors.New("the engine is stopping")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	first, release := make(chan struct{}), make(chan struct{})
	var second atomic.Bool
	result := make(chan error, 1)
	go func() {
		result <- forEach(ctx, 2, 1, func(_ context.Context, i int) error {
			if i == 0 {
				close(first)
				<-release
				return nil
			}
			second.Store(true)
			return nil
		})
	}()
	<-first
	// The producer has checked the context and waits for the only worker. If
	// it has not got there yet, it finds the context ended instead, and the
	// test cannot fail on it.
	time.Sleep(50 * time.Millisecond)
	cancel(stopped)
	close(release)
	select {
	case err := <-result:
		require.ErrorIs(t, err, stopped)
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not end")
	}
	require.False(t, second.Load(), "a call began after the context ended")
}

// A fill that is cancelled while its workers write packs stops each worker at
// the next file of its pack: a pack of a Go build cache holds hundreds of
// files, and the engine's stop waits for the fills. The fixture's packs hold
// hundreds of small files.
func TestFillCancelledWhileItWritesStopsAtTheNextFile(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res, dir := saveTree(t, fx.root, nil, nil)
	const workers = 4
	newPool := func() *Pool {
		return NewPool(PoolOptions{Connections: 8, Workers: workers, Idle: 10 * time.Second})
	}
	fillRoot := func() string {
		root := t.TempDir()
		t.Cleanup(func() { makeWritable(root) })
		return root
	}

	var all atomic.Int64
	pool := newPool()
	pool.writeHook = func(string) { all.Add(1) }
	_, err := pool.Fill(context.Background(), &dirFetcher{dirs: []string{dir}}, res.Objects, fillRoot())
	require.NoError(t, err)
	cancelAt := int(all.Load() / 4)
	require.Greater(t, cancelAt, 40, "the packs hold many files, so a worker has files left when the fill is cancelled")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The count and the cancellation are one step: a write that counts itself
	// after it began after the cancellation, and only a worker that had passed
	// its check of the context can begin one.
	var mu sync.Mutex
	var started, afterCancel int
	pool = newPool()
	pool.writeHook = func(string) {
		mu.Lock()
		defer mu.Unlock()
		started++
		switch {
		case started == cancelAt:
			cancel()
		case started > cancelAt:
			afterCancel++
		}
	}
	_, err = pool.Fill(ctx, &dirFetcher{dirs: []string{dir}}, res.Objects, fillRoot())
	require.ErrorIs(t, err, context.Canceled)
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, started, cancelAt, "the fill ended before the write it was cancelled at")
	require.LessOrEqual(t, afterCancel, workers-1, "files were written after the cancellation")
}

// A fill is idle only while it works and makes no progress. A fill that waits
// for the pool's connections or memory behind other fills has not stalled,
// and a long step of finishing the files is progress.
//
// Each subtest runs in a synctest bubble, with a pool of its own that its fill
// measures time by. Time moves only while every goroutine waits, so the speed
// of the host can neither make a fill that works idle, nor give an idle fill
// more time.
func TestFillIdleOnlyWhileWorking(t *testing.T) {
	t.Parallel()
	const idle = 200 * time.Millisecond
	// watched runs check on a fill that has a watchdog.
	watched := func(t *testing.T, check func(t *testing.T, fl *fill, ctx context.Context)) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			pool := NewPool(PoolOptions{Idle: idle})
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			fl := &fill{p: pool, cancel: cancel}
			fl.touch()
			defer fl.watch(ctx)()
			check(t, fl, ctx)
		})
	}
	t.Run("waiting for the pool", func(t *testing.T) {
		watched(t, func(t *testing.T, _ *fill, ctx context.Context) {
			time.Sleep(3 * idle)
			synctest.Wait()
			require.NoError(t, ctx.Err())
		})
	})
	t.Run("working with no progress", func(t *testing.T) {
		watched(t, func(t *testing.T, fl *fill, ctx context.Context) {
			began := time.Now()
			fl.begin()
			select {
			case <-ctx.Done():
				require.ErrorIs(t, context.Cause(ctx), errIdle)
				// The watchdog looks every quarter of the idle time, and stops the
				// fill at the first look that finds it idle for longer than that.
				stopped := time.Since(began)
				require.Greater(t, stopped, idle)
				require.LessOrEqual(t, stopped, idle+idle/4)
			case <-time.After(5 * time.Second):
				t.Fatal("a fill that works and makes no progress is not stopped")
			}
		})
	})
	t.Run("working with progress", func(t *testing.T) {
		// The fill works for 600 ms, three times the idle time, and is touched
		// every 50 ms, so the watchdog stops it only if it does not count a touch
		// as progress.
		watched(t, func(t *testing.T, fl *fill, ctx context.Context) {
			fl.begin()
			for range 12 {
				time.Sleep(50 * time.Millisecond)
				fl.touch()
			}
			fl.end()
			synctest.Wait()
			require.NoError(t, ctx.Err())
		})
	})
	t.Run("working after waiting", func(t *testing.T) {
		// A fill that has waited for longer than the idle time, and then begins
		// to work, has just made progress: it is not idle for what it waited.
		watched(t, func(t *testing.T, fl *fill, ctx context.Context) {
			time.Sleep(idle + 50*time.Millisecond)
			fl.begin()
			time.Sleep(idle / 2)
			fl.end()
			synctest.Wait()
			require.NoError(t, ctx.Err())
		})
	})
}

func TestFillsShareAPool(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	res, dir := saveTree(t, fx.root, nil, nil)
	pool := NewPool(PoolOptions{Connections: 3, Workers: 2, InFlight: 2 << 20})
	f := &dirFetcher{dirs: []string{dir}}
	var wg sync.WaitGroup
	roots := make([]string, 3)
	errs := make([]error, 3)
	for i := range roots {
		roots[i] = t.TempDir()
		root := roots[i]
		t.Cleanup(func() { makeWritable(root) })
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = pool.Fill(context.Background(), f, res.Objects, roots[i])
		}()
	}
	wg.Wait()
	for i := range roots {
		require.NoError(t, errs[i])
		requireSameTree(t, fx.root, roots[i])
	}
	require.LessOrEqual(t, f.max.Load(), int64(3), "the fills share the pool's connections")
}

// packVolume saves a volume of n files of about 3 MiB, which are a pack each
// as two of them don't share one, of random contents, which stay about as
// large packed, or of text, which packs into a few KiB.
func packVolume(t *testing.T, n int, random bool) (*Saved, string) {
	t.Helper()
	fx := newFixture(t)
	for i := range n {
		size := 3<<20 - i*17
		var data []byte
		if random {
			data = fx.random(size)
		} else {
			data = fx.text(size)
		}
		fx.write(fmt.Sprintf("file%02d", i), data, 0o644, i)
	}
	pass()
	return saveTree(t, fx.root, nil, nil)
}

// bufWatch is a Fetcher that keeps, for each pack the fill reads, how large
// the pack is, how large the buffer it was read into is, and a weak pointer
// to that buffer.
type bufWatch struct {
	Fetcher
	manifest digest.Digest
	mu       sync.Mutex
	packs    []watchedBuf
}

type watchedBuf struct {
	size, capacity int
	buf            weak.Pointer[byte]
}

func (w *bufWatch) Fetch(ctx context.Context, obj Object, off int64, p []byte) error {
	if obj.Digest != w.manifest && len(p) > 0 {
		w.mu.Lock()
		w.packs = append(w.packs, watchedBuf{size: len(p), capacity: cap(p), buf: weak.Make(unsafe.SliceData(p))})
		w.mu.Unlock()
	}
	return w.Fetcher.Fetch(ctx, obj, off, p)
}

// fillWatched fills a volume of res on pool, and returns what its fetcher saw
// of the packs' buffers.
func fillWatched(t *testing.T, pool *Pool, res *Saved, dir string) *bufWatch {
	t.Helper()
	w := &bufWatch{Fetcher: &dirFetcher{dirs: []string{dir}}, manifest: res.Objects[0].Digest}
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	_, err := pool.Fill(context.Background(), w, res.Objects, root)
	require.NoError(t, err)
	return w
}

// A pack takes of the pool's budget its own size, which is the size of the
// buffer it is read into, and the whole budget when it is larger.
func TestPoolChargesAPackItsSize(t *testing.T) {
	t.Parallel()
	pool := testPool()
	require.Equal(t, int64(1), pool.charge(1))
	require.Equal(t, int64(3<<20), pool.charge(3<<20))
	require.Equal(t, int64(4<<20+100), pool.charge(4<<20+100), "a pack of 4 MiB that doesn't compress")
	require.Equal(t, int64(8<<20), pool.charge(9<<20), "a pack larger than the budget takes all of it")
}

// A fill holds each pack in a buffer of the size the pack is charged of the
// pool's budget, so that the pool holds for its packs what its budget says,
// whatever the packs before it were. The pool here fills a volume of large
// packs first, as an engine's fills before this one did, and then a volume of
// small ones: the buffers of the large packs must not carry on to the small
// ones, which would hold 3 MiB each for a charge of a few hundred bytes.
func TestFillHoldsWhatItCharges(t *testing.T) {
	t.Parallel()
	// Both volumes are saved before the first fill, so that the collections
	// they cause don't empty the pool between the fills.
	large, largeDir := packVolume(t, 4, true)
	small, smallDir := packVolume(t, 8, false)
	pool := testPool()
	fillWatched(t, pool, large, largeDir)
	w := fillWatched(t, pool, small, smallDir)

	require.Len(t, w.packs, 8, "a read for each pack")
	for _, b := range w.packs {
		require.Less(t, b.size, 1<<20, "the packs of the second volume are small")
		require.Equal(t, pool.charge(int64(b.size)), int64(b.capacity), "the buffer of a pack of %d bytes", b.size)
	}
}

// A pack is charged the budget its own size from before it is fetched until
// its worker has unpacked it, and the budget is whole again once the fill
// ends. The fetcher here probes the budget as the one pack is read: what is
// left is the budget less the pack's size, to the byte.
func TestFillChargesTheBudgetTheSizeOfEachPack(t *testing.T) {
	t.Parallel()
	res, dir := packVolume(t, 1, true)
	pool := testPool()
	probe := &budgetProbe{Fetcher: &dirFetcher{dirs: []string{dir}}, pool: pool, manifest: res.Objects[0].Digest}
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	_, err := pool.Fill(context.Background(), probe, res.Objects, root)
	require.NoError(t, err)

	require.Equal(t, 1, probe.packs, "a read for the pack")
	require.True(t, probe.leftFits, "the budget less the pack is free while the pack is read")
	require.False(t, probe.morethanleft, "and a byte more is not")
	require.True(t, pool.budget.TryAcquire(pool.budgetMax), "the whole budget is free once the fill ended")
	pool.budget.Release(pool.budgetMax)
}

// budgetProbe is a Fetcher that tries the pool's budget as a pack is read.
type budgetProbe struct {
	Fetcher
	pool     *Pool
	manifest digest.Digest

	mu                     sync.Mutex
	packs                  int
	leftFits, morethanleft bool
}

func (b *budgetProbe) Fetch(ctx context.Context, obj Object, off int64, p []byte) error {
	if obj.Digest != b.manifest {
		left := b.pool.budgetMax - int64(len(p))
		fits := b.pool.budget.TryAcquire(left)
		if fits {
			b.pool.budget.Release(left)
		}
		more := b.pool.budget.TryAcquire(left + 1)
		if more {
			b.pool.budget.Release(left + 1)
		}
		b.mu.Lock()
		b.packs++
		b.leftFits, b.morethanleft = fits, more
		b.mu.Unlock()
	}
	return b.Fetcher.Fetch(ctx, obj, off, p)
}

// Once a fill ends, the pool keeps no buffer of its packs that the collector
// can't free, so that what the fill held is not held for the next fill, which
// may need other sizes, or for none. The zstd decoders in the scratch pool
// keep a reference to the pack they unpacked last until the pool drops them,
// one pack for each decoder: that is the decoders' and is not what this test
// is about, so it clears the scratch pool first.
//
// It does not run in parallel with the other tests. It makes one collection,
// and while other fills ran, that collection now and then kept the buffer of a
// pack, which the next collection freed. In runs of the test alone, no buffer
// was held after the collection. A heap dump taken after such a collection
// showed no reference left to the buffer, so what kept it was not seen. A
// possible explanation, not confirmed: the collector scans conservatively a
// goroutine that the runtime stopped in the middle of a function, and the
// scheduler does not restore the general registers when it switches
// goroutines, so a register can still hold a pointer to a pack from a worker
// that ran before on the same thread. The test can't make a second collection
// to be sure: a sync.Pool of buffers keeps them through one collection and
// drops them in the next, so a second collection would let a pool that keeps
// them pass.
func TestFillLeavesNoPackBufferInThePool(t *testing.T) {
	pool := testPool()
	res, dir := packVolume(t, 4, true)
	w := fillWatched(t, pool, res, dir)
	require.Len(t, w.packs, 4, "a read for each pack")

	pool.scratch = sync.Pool{}
	runtime.GC()
	for _, b := range w.packs {
		require.Nil(t, b.buf.Value(), "the buffer of a pack of %d bytes, of %d, is held after the fill ended and a collection", b.size, b.capacity)
	}
	runtime.KeepAlive(pool)
}

// The zstd decoder of a worker keeps a reference to the pack it unpacked last,
// until the pool drops it: a decoder holds no more than that one pack, however
// many packs it unpacked. The pool here has one worker, and every pack is
// unpacked by the one decoder the test made, which the test keeps alive. The
// pack buffers are not what holds the pack, and the budget doesn't count it.
func TestFillLeavesNoMoreThanAPackForADecoder(t *testing.T) {
	t.Parallel()
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(4*PackRawMax))
	require.NoError(t, err)
	t.Cleanup(dec.Close)
	sc := &scratch{dec: dec, raw: make([]byte, 0, PackRawMax)}
	pool := NewPool(PoolOptions{Connections: 8, Workers: 1, InFlight: 8 << 20, Idle: 10 * time.Second})
	pool.scratch.New = func() any { return sc }
	res, dir := packVolume(t, 8, true)
	w := fillWatched(t, pool, res, dir)
	require.Len(t, w.packs, 8, "a read for each pack")

	runtime.GC()
	runtime.GC()
	held, bytes := 0, 0
	for _, b := range w.packs {
		if b.buf.Value() != nil {
			held++
			bytes += b.capacity
		}
	}
	t.Logf("%d of %d packs, %d bytes, are held by the one decoder", held, len(w.packs), bytes)
	require.LessOrEqual(t, held, 1, "a pack for the decoder at most")
	runtime.KeepAlive(sc)
	runtime.KeepAlive(pool)
}

func TestManifest(t *testing.T) {
	t.Parallel()
	m := &Manifest{
		Name:    "a volume",
		Objects: []Object{{Digest: digest.FromString("one"), Size: 1000}},
		Packs:   []Pack{{Object: 0, Off: 0, Size: 600, Raw: 5000, Sum: sha256.Sum256([]byte("pack"))}},
		Entries: []Entry{
			{Path: "", Kind: KindDir, Mode: 0o755, Mtime: 5},
			{Path: "a", Kind: KindDir, Mode: 0o555, UID: 3, GID: 4, Mtime: -7, Xattrs: []Xattr{{Name: "user.x", Value: []byte("v")}}},
			{Path: "a/b", Kind: KindFile, Mode: 0o4755, Size: 300, Mtime: 1 << 60, Extents: []Extent{{Pack: 0, Off: 10, Len: 300}}},
			{Path: "a/big", Kind: KindFile, Mode: 0o644, Size: 600, Hash: [16]byte{1}, Extents: []Extent{{Pack: 0, Off: 0, Len: 200}, {Pack: 0, Off: 200, Len: 400}}},
			{Path: "a/empty", Kind: KindFile, Mode: 0o644, Extents: []Extent{}},
			{Path: "a/link", Kind: KindSymlink, Mode: 0o777, Target: "../b"},
			{Path: "a/same", Kind: KindHardlink, Mode: 0o4755, Target: "a/b"},
		},
	}
	got, err := ParseManifest(m.Marshal())
	require.NoError(t, err)
	require.Equal(t, m, got)

	st := &State{Manifest: m, ManifestDigest: digest.FromString("m"), Dev: 9, ScanStart: 77, Stats: make([]FileStat, len(m.Entries))}
	st.Stats[2] = FileStat{Ino: 12, Ctime: 34}
	st.Stats[3] = FileStat{Ino: 56, Ctime: -78}
	got2, err := ParseState(st.Marshal())
	require.NoError(t, err)
	require.Equal(t, st, got2)

	bad := func(name string, mod func(m *Manifest)) {
		t.Run(name, func(t *testing.T) {
			c := *m
			c.Entries = append([]Entry(nil), m.Entries...)
			mod(&c)
			_, err := decodeManifest(c.encode())
			require.ErrorIs(t, err, errCorrupt)
		})
	}
	bad("a path that leaves the volume", func(m *Manifest) { m.Entries[3].Path = "a/../../c" })
	bad("an absolute path", func(m *Manifest) { m.Entries[2].Path = "/etc/passwd" })
	bad("entries out of order", func(m *Manifest) { m.Entries[2], m.Entries[3] = m.Entries[3], m.Entries[2] })
	bad("a path twice", func(m *Manifest) { m.Entries[3].Path = "a/b" })
	bad("a first entry that is not the root", func(m *Manifest) { m.Entries[0].Path = "x" })
	bad("extents that do not add up to the size", func(m *Manifest) { m.Entries[2].Size = 301 })
	bad("an extent past its pack", func(m *Manifest) {
		m.Entries[2].Extents = []Extent{{Pack: 0, Off: 4900, Len: 300}}
		m.Entries[2].Size = 300
	})
	bad("a pack that is not there", func(m *Manifest) { m.Entries[2].Extents = []Extent{{Pack: 3, Off: 0, Len: 300}} })
	bad("a hard link to a path that leaves the volume", func(m *Manifest) { m.Entries[6].Target = "../x" })
	bad("a mode that is not one", func(m *Manifest) { m.Entries[1].Mode = 0o170000 })

	data := m.encode()
	for _, n := range []int{0, 3, 10, len(data) / 2, len(data) - 1} {
		_, err := decodeManifest(data[:n])
		require.Error(t, err, "a manifest cut at %d bytes", n)
	}
	_, err = ParseManifest([]byte("not a manifest"))
	require.Error(t, err)
}

// Engines of different releases share cache volumes, so a manifest that one
// release writes is read by another. The sample holds what is written before
// compression, so that a new compressor leaves it as it is.
func TestManifestWireSample(t *testing.T) {
	t.Parallel()
	const changed = `The volume copy manifest's wire form changed, or the sample did. Engines of different releases share cache volumes, and one reads what another wrote.
Raise volumecopy.FormatVersion, and write the sample again with "go test ./engine/volumecopy -run TestManifestWireSample -update".`
	// Every field has a value of its own, so that fields that trade places
	// show.
	m := &Manifest{
		Name:    "a volume",
		Objects: []Object{{Digest: digest.FromString("one"), Size: 1000}, {Digest: digest.FromString("two"), Size: 2000}},
		Packs: []Pack{
			{Object: 0, Off: 1, Size: 600, Raw: 5000, Sum: sha256.Sum256([]byte("pack"))},
			{Object: 1, Off: 2, Size: 700, Raw: 900, Sum: sha256.Sum256([]byte("other pack"))},
		},
		Entries: []Entry{
			{Path: "", Kind: KindDir, Mode: 0o755, UID: 1, GID: 2, Mtime: 5},
			{Path: "a", Kind: KindDir, Mode: 0o555, UID: 3, GID: 4, Mtime: -7, Xattrs: []Xattr{{Name: "user.x", Value: []byte("v")}}},
			{Path: "a/big", Kind: KindFile, Mode: 0o644, UID: 5, GID: 6, Mtime: 8, Size: 600, Hash: [16]byte{1, 2, 3}, Extents: []Extent{{Pack: 0, Off: 10, Len: 200}, {Pack: 1, Off: 20, Len: 400}}},
			{Path: "a/empty", Kind: KindFile, Mode: 0o4755, UID: 7, GID: 9, Mtime: 11, Extents: []Extent{}},
			{Path: "a/link", Kind: KindSymlink, Mode: 0o777, UID: 12, GID: 13, Mtime: 14, Target: "../b"},
			{Path: "a/same", Kind: KindHardlink, Mode: 0o600, UID: 15, GID: 16, Mtime: 17, Target: "a/big"},
		},
	}
	golden.AssertBytes(t, m.encode(), "manifest.dvcm", changed)

	// An object holds the manifest as one zstd frame, whichever compressor
	// wrote it.
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	raw, err := dec.DecodeAll(m.Marshal(), nil)
	require.NoError(t, err, changed)
	require.Equal(t, golden.Get(t, "manifest.dvcm"), raw, changed)
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	defer enc.Close()
	got, err := ParseManifest(enc.EncodeAll(golden.Get(t, "manifest.dvcm"), nil))
	require.NoError(t, err, changed)
	require.Equal(t, m, got, changed)
}

// A save that ends well has counted, in its Progress, what its stats say.
func TestSaveCountsItsProgress(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	var progress Progress
	res, _ := saveTree(t, fx.root, nil, func(o *SaveOptions) { o.Progress = &progress })
	require.Positive(t, res.Stats.HashedBytes, "the fixture has files that a save hashes")
	require.Positive(t, res.Stats.PackedBytes)
	require.Equal(t, int64(res.Stats.Entries), progress.Entries.Load())
	require.Equal(t, res.Stats.HashedBytes, progress.HashedBytes.Load())
	require.Equal(t, res.Stats.PackedRawBytes, progress.PackedRawBytes.Load())
	require.Equal(t, res.Stats.PackedBytes, progress.PackedBytes.Load())
}

// A save that fails after it has scanned, hashed and compressed says how far it
// got, though Save returns no stats: here its packs cannot be written.
func TestSaveThatFailsSaysHowFarItGot(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	whole, _ := saveTree(t, fx.root, nil, nil)

	var progress Progress
	_, err := Save(context.Background(), fx.root, nil, SaveOptions{
		Name: "test volume", Dir: filepath.Join(t.TempDir(), "missing"), Workers: 4, Progress: &progress,
	})
	require.Error(t, err)
	require.Equal(t, int64(whole.Stats.Entries), progress.Entries.Load(), "the scan finished")
	require.Equal(t, whole.Stats.HashedBytes, progress.HashedBytes.Load(), "the hash pass finished")
	require.Positive(t, progress.PackedRawBytes.Load(), "a pack was compressed before the failure")
	require.Positive(t, progress.PackedBytes.Load())
	require.LessOrEqual(t, progress.PackedBytes.Load(), whole.Stats.PackedBytes)
	isWhole, known := progress.Whole()
	require.True(t, known, "the scan ended")
	require.True(t, isWhole)
}

// A save says whether it makes a copy of the whole volume from the choice of
// the state it builds on, which a state of another device does not survive.
func TestSaveSaysWhetherItMakesAWholeCopy(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	whole := func(prev *State) (res *Saved, whole, known bool) {
		var progress Progress
		res, _ = saveTree(t, fx.root, prev, func(o *SaveOptions) { o.Progress = &progress })
		whole, known = progress.Whole()
		return res, whole, known
	}

	first, isWhole, known := whole(nil)
	require.True(t, known)
	require.True(t, isWhole, "there is no state to build on")

	pass()
	_, isWhole, known = whole(first.State)
	require.True(t, known)
	require.False(t, isWhole, "the state is of this device")

	otherDevice := *first.State
	otherDevice.Dev++
	_, isWhole, known = whole(&otherDevice)
	require.True(t, known)
	require.True(t, isWhole, "a state of another device is not built on")

	// A scan that fails has not chosen yet.
	var progress Progress
	_, err := Save(context.Background(), filepath.Join(t.TempDir(), "missing"), first.State,
		SaveOptions{Name: "test volume", Dir: t.TempDir(), Workers: 4, Progress: &progress})
	require.Error(t, err)
	_, known = progress.Whole()
	require.False(t, known)
}

// A save has the same copy whatever its reads, its workers and its buffers: the
// packs are read into buffers that the workers give back to be read into again,
// and a buffer that was given back too early, or a pack read into the wrong
// one, would change the copy. The fixture makes more packs than the smallest
// windows have buffers.
func TestSaveIsTheSameWhateverItsReadsAndBuffers(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	fx.build()
	pass()
	want, _ := saveTree(t, fx.root, nil, nil)
	require.Greater(t, want.Stats.NewPacks, 3, "the fixture makes more packs than the smallest windows have buffers")

	for _, c := range []struct{ workers, reads, window int }{
		{1, 1, 1},
		{4, 1, 1},
		{2, 3, 2},
		{4, 64, 2},
		{1, 32, 64},
	} {
		got, _ := saveTree(t, fx.root, nil, func(o *SaveOptions) {
			o.Workers, o.Reads, o.Window = c.workers, c.reads, c.window
		})
		require.Equal(t, want.State.ManifestDigest, got.State.ManifestDigest, "workers %d, reads %d, buffers %d", c.workers, c.reads, c.window)
		require.Equal(t, want.Objects, got.Objects, "workers %d, reads %d, buffers %d", c.workers, c.reads, c.window)
	}
}

// A save compresses its packs into buffers it keeps for the next pack: the
// workers and the packs waiting to be written hold two for each worker at
// most, whatever the number of packs. A save of 12 packs that made a buffer
// for each, as it did before, compressed into 12. The copy is the same as one
// compressed by a single worker, which a buffer given back to be compressed
// into before its pack was written would change.
func TestSaveCompressesIntoBuffersItKeeps(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	for i := range 12 {
		fx.write(fmt.Sprintf("file%02d", i), fx.random(3<<20), 0o644, i)
	}
	pass()
	var want *Saved
	for _, workers := range []int{1, 3} {
		buffers, written := map[*byte]bool{}, 0
		got, _ := saveTree(t, fx.root, nil, func(o *SaveOptions) {
			o.Workers = workers
			o.outHook = func(comp []byte) {
				buffers[unsafe.SliceData(comp)] = true
				written++
			}
		})
		require.Equal(t, 12, got.Stats.NewPacks, "a pack for each file, as 3 MiB files don't share one")
		require.Equal(t, got.Stats.NewPacks, written, "the hook is told of each pack the writer writes")
		require.LessOrEqual(t, len(buffers), 2*workers, "buffers that %d workers compressed 12 packs into", workers)
		if want == nil {
			want = got
			continue
		}
		require.Equal(t, want.State.ManifestDigest, got.State.ManifestDigest, "workers %d", workers)
		require.Equal(t, want.Objects, got.Objects, "workers %d", workers)
	}
}

// saveFrames match the frames of the goroutines a save starts: the save's own,
// the dispatcher, the readers and the workers of the pack stage, and the ones
// of the passes that read many files at once.
var saveFrames = regexp.MustCompile(`volumecopy\.(Save|forEach|readSeg|\(\*saver\)|\(\*packer\))`)

// requireNoSaveGoroutines checks that no goroutine of a save is left. Save
// returns once the goroutines it started have ended, but the runtime may take a
// moment to forget one that has just returned.
func requireNoSaveGoroutines(t *testing.T) {
	t.Helper()
	var stacks bytes.Buffer
	require.Eventually(t, func() bool {
		stacks.Reset()
		return pprof.Lookup("goroutine").WriteTo(&stacks, 2) == nil && !saveFrames.Match(stacks.Bytes())
	}, 5*time.Second, 10*time.Millisecond, "a goroutine of the save is left:\n%s", &stacks)
}

// requireNothingWritten checks that a save that ended in an error left no object.
func requireNothingWritten(t *testing.T, dir string) {
	t.Helper()
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left, "a save that failed left objects")
}

// A save that is cancelled while it reads returns the cancellation at once,
// starts no read after it but those that had passed their check of it, and
// leaves no goroutine and no object. The engine cancels a save that outlasts
// the time it has.
//
// It does not run in parallel with the other tests, because it looks for the
// goroutines of saves in the whole process.
func TestSaveCancelledWhileItReadsStopsAndLeavesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.build()
	pass()
	const reads = 4

	var all atomic.Int64
	saveTree(t, fx.root, nil, func(o *SaveOptions) {
		o.Reads = reads
		o.readHook = func(string) { all.Add(1) }
	})
	cancelAt := int(all.Load() / 4)
	require.Greater(t, cancelAt, 20, "the fixture has files to read after the cancellation")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The count and the cancellation are one step, so a read that counts itself
	// after it began after the cancellation. Only a reader that was between its
	// check of the context and its read when the other cancelled can do that,
	// and each of the others can be, once.
	var mu sync.Mutex
	var started, afterCancel int
	var cancelled time.Time
	dir := t.TempDir()
	_, err := Save(ctx, fx.root, nil, SaveOptions{
		Name: "test volume", Dir: dir, Workers: 4, Reads: reads,
		readHook: func(string) {
			mu.Lock()
			defer mu.Unlock()
			started++
			if !cancelled.IsZero() {
				afterCancel++
			}
			if started == cancelAt {
				cancelled = time.Now()
				cancel()
			}
		},
	})
	back := time.Now()
	require.ErrorIs(t, err, context.Canceled)
	mu.Lock()
	defer mu.Unlock()
	require.False(t, cancelled.IsZero(), "the save ended before the read it was cancelled at")
	require.Less(t, back.Sub(cancelled), 5*time.Second, "the save returned late")
	require.LessOrEqual(t, afterCancel, reads-1, "reads began after the cancellation")
	require.Less(t, int64(started), all.Load(), "the save read everything though it was cancelled")
	requireNothingWritten(t, dir)
	requireNoSaveGoroutines(t)
}

// A save cancelled while all its readers are in a read, with its dispatcher
// waiting to queue the next one and its workers waiting for a pack, does not
// return while a reader is in a read, ends once the reads end, and the readers
// read nothing more.
func TestSaveCancelledWhileItsReadersAreBusyStopsAndLeavesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.build()
	pass()
	const reads = 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	// The readers are released if the test fails before it releases them.
	releaseReaders := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseReaders)
	var started atomic.Int64
	dir := t.TempDir()
	result := make(chan error, 1)
	go func() {
		_, err := Save(ctx, fx.root, nil, SaveOptions{
			Name: "test volume", Dir: dir, Workers: 4, Reads: reads,
			readHook: func(string) {
				started.Add(1)
				<-release
			},
		})
		result <- err
	}()
	require.Eventually(t, func() bool { return started.Load() == reads }, 10*time.Second, time.Millisecond, "the readers did not all begin a read")
	cancel()
	select {
	case err := <-result:
		t.Fatalf("the save returned with its readers in a read: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseReaders()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the save did not end after the reads did")
	}
	require.Equal(t, int64(reads), started.Load(), "reads began after the cancellation")
	requireNothingWritten(t, dir)
	requireNoSaveGoroutines(t)
}

// A read that fails ends the save with its error, at once, and leaves no
// goroutine and no object: here a file is gone when its turn to be read comes.
func TestSaveWhoseReadFailsStopsAndLeavesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.build()
	pass()

	dir := t.TempDir()
	var once sync.Once
	_, err := Save(context.Background(), fx.root, nil, SaveOptions{
		Name: "test volume", Dir: dir, Workers: 4, Reads: 4,
		readHook: func(path string) {
			if strings.HasSuffix(path, "file100") {
				once.Do(func() {
					if err := os.Remove(filepath.Join(fx.root, path)); err != nil {
						t.Errorf("remove %s: %v", path, err)
					}
				})
			}
		},
	})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "file100")
	requireNothingWritten(t, dir)
	requireNoSaveGoroutines(t)
}

// A save that is cancelled while it hashes a big file stops reading it: the
// file of 9 MiB, which takes ten reads of a buffer, is cancelled at its first,
// and only the reads of the files whose reads had passed their check of the
// cancellation begin after it.
func TestSaveCancelledWhileItHashesStopsReadingTheFiles(t *testing.T) {
	fx := newFixture(t)
	fx.build()
	pass()
	const reads = 4

	var bigReads atomic.Int64
	saveTree(t, fx.root, nil, func(o *SaveOptions) {
		o.Reads = reads
		o.hashHook = func(_ context.Context, path string) {
			if strings.HasSuffix(path, "big/data") {
				bigReads.Add(1)
			}
		}
	})
	require.Greater(t, bigReads.Load(), int64(reads), "the big file takes more reads of a buffer than the save has files in its reads")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The cancellation and the count of the reads after it are one step.
	var mu sync.Mutex
	var cancelled bool
	var afterCancel int
	dir := t.TempDir()
	_, err := Save(ctx, fx.root, nil, SaveOptions{
		Name: "test volume", Dir: dir, Workers: 4, Reads: reads,
		hashHook: func(_ context.Context, path string) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case cancelled:
				afterCancel++
			case strings.HasSuffix(path, "big/data"):
				cancelled = true
				cancel()
			}
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	mu.Lock()
	defer mu.Unlock()
	require.True(t, cancelled, "the save ended before its read of the big file")
	require.LessOrEqual(t, afterCancel, reads-1, "reads of buffers began after the cancellation")
	requireNothingWritten(t, dir)
	requireNoSaveGoroutines(t)
}

// A file that fails to hash ends the reads of the others, though the save's
// context has not ended: one of two big files shrinks while it is read, and the
// other, held in the middle of its hash until its context ends, reads no more
// than the buffer it was about to read.
func TestSaveWhoseHashOfAFileFailsStopsTheHashOfTheOthers(t *testing.T) {
	fx := newFixture(t)
	fx.build()
	pass()

	var mu sync.Mutex
	calls := map[string]int{}
	// held is closed when the copy is held at its second read, so that the
	// other file shrinks with it in the middle of its hash.
	held := make(chan struct{})
	_, err := Save(context.Background(), fx.root, nil, SaveOptions{
		Name: "test volume", Dir: t.TempDir(), Workers: 4,
		// The five files that are hashed are all read at once.
		Reads: 5,
		hashHook: func(ctx context.Context, path string) {
			mu.Lock()
			calls[path]++
			n := calls[path]
			mu.Unlock()
			switch {
			case strings.HasSuffix(path, "big/data") && n == 2:
				select {
				case <-held:
				case <-time.After(10 * time.Second):
					t.Error("the copy of the big file was not held at its second read")
				}
				// The next read of this file is its end, short of its size.
				if err := os.Truncate(path, 1<<20); err != nil {
					t.Errorf("truncate %s: %v", path, err)
				}
			case strings.HasSuffix(path, "big/data-copy") && n == 2:
				close(held)
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error("the context a file is hashed in did not end when another file failed")
				}
			}
		},
	})
	require.ErrorContains(t, err, "changed while it was read")
	mu.Lock()
	defer mu.Unlock()
	var copyReads int
	for path, n := range calls {
		if strings.HasSuffix(path, "big/data-copy") {
			copyReads = n
		}
	}
	require.Equal(t, 2, copyReads, "the file went on being read after another failed")
	requireNoSaveGoroutines(t)
}
