package volumecopy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// tree writes files, which are path to contents, with a time that says whose
// they are.
func tree(t *testing.T, owner int, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	mtime := time.Date(2021, 1, 1, 0, 0, owner, 0, time.UTC)
	for p, data := range files {
		full := filepath.Join(root, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(data), 0o644))
		require.NoError(t, os.Chtimes(full, mtime, mtime))
	}
	return root
}

func readFile(t *testing.T, root, p string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, p))
	require.NoError(t, err)
	return string(data)
}

func inode(t *testing.T, root, p string) uint64 {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, p))
	require.NoError(t, err)
	return info.Sys().(*syscall.Stat_t).Ino
}

// A volume filled from several copies has the files of the first, and the
// files of the others that it lacks, and never another's version of a file it
// has. What is added keeps its contents, time and links, and the next save of
// the volume builds on the objects of all the copies, and writes only a new
// manifest.
func TestFillMergesCopies(t *testing.T) {
	t.Parallel()
	// What b adds has more bytes than what it does not, so that none of its
	// objects is mostly dead.
	more := func(s string) string { return strings.Repeat(s+" ", 400) }
	a := tree(t, 1, map[string]string{
		"shared":         "a's",
		"a-only":         "a only",
		"dir/a-child":    "a child",
		"dir/shared":     "a's too",
		"file-or-dir":    "a file",
		"dir-or-file/in": "a dir",
		"hl/first":       "a's first",
		"hl/sub/empty":   "",
		"a-b":            "a sibling",
		"a":              "a file named a",
	})
	b := tree(t, 2, map[string]string{
		"shared":         "b's",
		"b-only":         more("b only"),
		"dir/b-child":    more("b child"),
		"dir/shared":     "b's too",
		"file-or-dir/in": "b dir under a's file",
		"dir-or-file":    "b file where a has a dir",
		"b-new/deep/er":  more("b new"),
		"links/one":      more("linked"),
		"hl/first":       "b's first",
		"a-c":            more("b sibling"),
		"a/under":        "b dir where a has a file",
	})
	require.NoError(t, os.Link(filepath.Join(b, "links/one"), filepath.Join(b, "links/two")))
	require.NoError(t, os.Link(filepath.Join(b, "b-only"), filepath.Join(b, "b-only-link")))
	// In b, hl/second is a link to its hl/first, and a has a different file there.
	require.NoError(t, os.Link(filepath.Join(b, "hl/first"), filepath.Join(b, "hl/second")))
	require.NoError(t, os.Symlink("shared", filepath.Join(b, "b-symlink")))
	require.NoError(t, os.Symlink("elsewhere", filepath.Join(b, "dir/b-symlink")))
	require.NoError(t, os.Chmod(filepath.Join(b, "b-new"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(b, "dir"), 0o700))

	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)
	merged, stats := Merge(resA.State.Manifest, resB.State.Manifest)
	t.Logf("merged: %+v", stats)
	// What the merge makes is a manifest that a fill accepts.
	parsed, err := ParseManifest(merged.Marshal())
	require.NoError(t, err)
	require.Len(t, parsed.Entries, len(merged.Entries))
	for i, e := range merged.Entries {
		require.Equal(t, e.Path, parsed.Entries[i].Path)
		require.Equal(t, e.Kind, parsed.Entries[i].Kind, e.Path)
		require.Equal(t, e.Size, parsed.Entries[i].Size, e.Path)
		require.Equal(t, e.Hash, parsed.Entries[i].Hash, e.Path)
	}

	fetcher := &dirFetcher{dirs: []string{dirA, dirB}}
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	filled, err := testPool().FillMerged(context.Background(), fetcher, [][]Object{resA.Objects, resB.Objects}, root)
	require.NoError(t, err)
	require.Equal(t, 1, filled.Stats.Merged)
	require.Empty(t, filled.Unmerged)
	require.Empty(t, filled.State.ManifestDigest, "no object holds the merged manifest")

	// What a has is as a has it.
	require.Equal(t, "a's", readFile(t, root, "shared"))
	require.Equal(t, "a's too", readFile(t, root, "dir/shared"))
	require.Equal(t, "a file", readFile(t, root, "file-or-dir"))
	require.Equal(t, "a dir", readFile(t, root, "dir-or-file/in"))
	require.Equal(t, "a's first", readFile(t, root, "hl/first"))
	require.Equal(t, "a file named a", readFile(t, root, "a"))
	require.Equal(t, "a only", readFile(t, root, "a-only"))
	require.Equal(t, "a child", readFile(t, root, "dir/a-child"))
	info, err := os.Stat(filepath.Join(root, "dir"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "a directory both have stays as the first has it")

	// What only b has is added, as b has it.
	require.Equal(t, more("b only"), readFile(t, root, "b-only"))
	require.Equal(t, more("b child"), readFile(t, root, "dir/b-child"))
	require.Equal(t, more("b new"), readFile(t, root, "b-new/deep/er"))
	require.Equal(t, more("b sibling"), readFile(t, root, "a-c"))
	info, err = os.Stat(filepath.Join(root, "b-new/deep/er"))
	require.NoError(t, err)
	require.True(t, time.Date(2021, 1, 1, 0, 0, 2, 0, time.UTC).Equal(info.ModTime()), "a file comes with its time")
	info, err = os.Stat(filepath.Join(root, "b-new"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "a directory the volume lacks comes with its mode")
	target, err := os.Readlink(filepath.Join(root, "b-symlink"))
	require.NoError(t, err)
	require.Equal(t, "shared", target)
	target, err = os.Readlink(filepath.Join(root, "dir/b-symlink"))
	require.NoError(t, err)
	require.Equal(t, "elsewhere", target)
	require.Equal(t, inode(t, root, "links/one"), inode(t, root, "links/two"), "links between added files stay links")
	require.Equal(t, inode(t, root, "b-only"), inode(t, root, "b-only-link"))

	// What would replace something, or be under something else, is left out.
	require.Equal(t, "a file", readFile(t, root, "file-or-dir"))
	require.NoFileExists(t, filepath.Join(root, "file-or-dir/in"))
	require.NoFileExists(t, filepath.Join(root, "a/under"), "nothing is added under a path that is a file")
	require.Equal(t, "a sibling", readFile(t, root, "a-b"), "a path that sorts between a file and its would-be children is not confused with them")
	// A link whose first path is a's file is added as a file of its own.
	require.Equal(t, "b's first", readFile(t, root, "hl/second"))
	require.NotEqual(t, inode(t, root, "hl/first"), inode(t, root, "hl/second"))

	// The next save builds on the objects of both copies and uploads none.
	res, _ := saveTree(t, root, filled.State, nil)
	require.Zero(t, res.Stats.Changed, "nothing changed")
	require.False(t, res.Unchanged)
	require.Len(t, res.New, 1, "only the manifest is new")
	have := map[string]bool{}
	for _, o := range res.Objects {
		have[o.Digest.String()] = true
	}
	for _, o := range append(resA.Objects[1:], resB.Objects[1:]...) {
		require.True(t, have[o.Digest.String()], "the copy keeps the object %s", o.Digest)
	}
}

// Copies that share objects do not name them twice, and the files of one that
// are in the others are not added again.
func TestMergeCopiesThatShareObjects(t *testing.T) {
	t.Parallel()
	root := tree(t, 1, map[string]string{"one": "first", "two": "second"})
	pass()
	res1, dir1 := saveTree(t, root, nil, nil)
	pass()
	require.NoError(t, os.WriteFile(filepath.Join(root, "three"), []byte("third"), 0o644))
	res2, dir2 := saveTree(t, root, res1.State, nil)
	pass()

	merged, stats := Merge(res1.State.Manifest, res2.State.Manifest)
	require.Equal(t, 1, stats.Files, "only the file the first copy lacks")
	require.Equal(t, len(res2.State.Manifest.Objects), len(merged.Objects), "the objects of the second copy, which has those of the first")
	seen := map[string]bool{}
	for _, o := range merged.Objects {
		require.False(t, seen[o.Digest.String()], "the object %s is named twice", o.Digest)
		seen[o.Digest.String()] = true
	}

	out := t.TempDir()
	t.Cleanup(func() { makeWritable(out) })
	_, err := testPool().FillMerged(context.Background(), &dirFetcher{dirs: []string{dir1, dir2}}, [][]Object{res1.Objects, res2.Objects}, out)
	require.NoError(t, err)
	require.Equal(t, "third", readFile(t, out, "three"))
	require.Equal(t, "first", readFile(t, out, "one"))
}

// A copy after the first that cannot be read leaves the fill as the first copy
// would have made it, and is reported.
func TestFillMergeLeavesOutACopyThatCannotBeRead(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"a": "a"})
	b := tree(t, 2, map[string]string{"b": "b"})
	c := tree(t, 3, map[string]string{"c": "c"})
	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)
	resC, dirC := saveTree(t, c, nil, nil)

	fetcher := &dirFetcher{dirs: []string{dirA, dirB, dirC}, corrupt: func(obj Object) bool { return obj.Digest == resB.Objects[0].Digest }}
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	filled, err := testPool().FillMerged(context.Background(), fetcher, [][]Object{resA.Objects, resB.Objects, resC.Objects}, root)
	require.NoError(t, err)
	require.Equal(t, 1, filled.Stats.Merged)
	require.Len(t, filled.Unmerged, 1)
	require.ErrorContains(t, filled.Unmerged[1], "digest")
	require.Equal(t, "a", readFile(t, root, "a"))
	require.Equal(t, "c", readFile(t, root, "c"))
	require.NoFileExists(t, filepath.Join(root, "b"))

	// The first copy's manifest has to be there.
	broken := &dirFetcher{dirs: []string{dirA, dirB}, corrupt: func(obj Object) bool { return obj.Digest == resA.Objects[0].Digest }}
	out := t.TempDir()
	t.Cleanup(func() { makeWritable(out) })
	_, err = testPool().FillMerged(context.Background(), broken, [][]Object{resA.Objects, resB.Objects}, out)
	require.Error(t, err)
}

// inBubble runs f in a synctest bubble, for a test of a fill. The package's
// shared zstd decoder of manifests makes its channels when manifestDecoder
// first makes it, and a bubble that makes it owns them: a test outside of it
// that uses the decoder next, as the tests that run at the same time do,
// crashes the test binary. So it is made here, outside of the bubble.
//
// A fill makes no encoder in the bubble: it parses manifests and compresses
// none, since only a save does (Manifest.Marshal), and an encoder makes its
// channels at its first EncodeAll. A bubble that saved could leave an encoder
// of its own in manifestEncoders, for a test outside of it to take. So f must
// not save.
func inBubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	manifestDecoder()
	synctest.Test(t, f)
}

// A fill that waits for the pool's connections behind other fills has not
// stalled, whether it reads one manifest or several.
//
// The test runs in a synctest bubble, where time moves only while every
// goroutine waits. It waits until the fill's goroutines wait for the
// connection that the test holds, and then moves time to three times the
// pool's idle time. A fill that waits is not working, so it is not stalled
// however long that is, and a fill that counted its wait as work would be
// stopped as stalled during it. The test ends by cancelling the fill while it
// still waits. TestFillMergeFinishesAfterWaitingForConnections lets the fill
// go on.
func TestFillMergeWaitingForConnectionsIsNotStalling(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"a": "a"})
	b := tree(t, 2, map[string]string{"b": "b"})
	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })

	inBubble(t, func(t *testing.T) {
		pool := NewPool(PoolOptions{Connections: 1, Workers: 2, Idle: 300 * time.Millisecond})
		// Another fill has the connection, until the test ends.
		require.NoError(t, pool.conns.Acquire(context.Background(), 1))
		t.Cleanup(func() { pool.conns.Release(1) })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := pool.FillMerged(ctx, &dirFetcher{dirs: []string{dirA, dirB}}, [][]Object{resA.Objects, resB.Objects}, root)
			done <- err
		}()
		// The fill's goroutines wait for the connection.
		synctest.Wait()
		time.Sleep(3 * pool.idle)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the fill ended while it had no connection: %v", err)
		default:
		}

		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, errIdle)
		case <-time.After(30 * time.Second):
			t.Fatal("the fill did not end when it was cancelled")
		}
	})
}

// A fill that has waited for the pool's connection behind another fill goes on
// to read the manifests of all its copies and to make the merged volume. The
// pool's idle time is long, so the test says nothing of the stops of the
// watchdog.
func TestFillMergeFinishesAfterWaitingForConnections(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"a": "a"})
	b := tree(t, 2, map[string]string{"b": "b"})
	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })

	inBubble(t, func(t *testing.T) {
		pool := NewPool(PoolOptions{Connections: 1, Workers: 2, Idle: time.Minute})
		// Another fill has the connection.
		require.NoError(t, pool.conns.Acquire(context.Background(), 1))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := pool.FillMerged(ctx, &dirFetcher{dirs: []string{dirA, dirB}}, [][]Object{resA.Objects, resB.Objects}, root)
			done <- err
		}()
		// The fill's goroutines wait for the connection.
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the fill ended while it had no connection: %v", err)
		default:
		}

		pool.conns.Release(1)
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			cancel()
			t.Fatal("the fill did not finish once it had its connection")
		}
		require.Equal(t, "a", readFile(t, root, "a"))
		require.Equal(t, "b", readFile(t, root, "b"))
	})
}

// When the first copy cannot be read, the fill ends at once, and does not wait
// for the other copies' manifests.
func TestFillMergeFirstCopyFailingEndsTheOthers(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"a": "a"})
	b := tree(t, 2, map[string]string{"b": "b"})
	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)
	fetcher := &dirFetcher{dirs: []string{dirA, dirB}, hook: func(ctx context.Context, obj Object, off int64) error {
		switch obj.Digest {
		case resA.Objects[0].Digest:
			return errors.New("the first copy's manifest is gone")
		case resB.Objects[0].Digest:
			<-ctx.Done()
			return context.Cause(ctx)
		}
		return nil
	}}
	pool := NewPool(PoolOptions{Connections: 4, Workers: 2, Idle: time.Minute})
	start := time.Now()
	_, err := pool.FillMerged(context.Background(), fetcher, [][]Object{resA.Objects, resB.Objects}, t.TempDir())
	require.ErrorContains(t, err, "the first copy's manifest is gone")
	require.Less(t, time.Since(start), 20*time.Second, "it did not wait for the other copy's manifest")
}

// A copy with no objects is left out of the merge, and does not stop the fill.
func TestFillMergeLeavesOutACopyWithNoObjects(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"a": "a"})
	resA, dirA := saveTree(t, a, nil, nil)
	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	filled, err := testPool().FillMerged(context.Background(), &dirFetcher{dirs: []string{dirA}}, [][]Object{resA.Objects, nil}, root)
	require.NoError(t, err)
	require.Len(t, filled.Unmerged, 1)
	require.ErrorContains(t, filled.Unmerged[1], "no manifest")
	require.Equal(t, "a", readFile(t, root, "a"))
	require.Equal(t, resA.Objects[0].Digest, filled.State.ManifestDigest, "nothing was merged")
}

// A hard link added as a file has the extended attributes of its first path,
// since a link carries none of its own.
func TestMergePromotedLinkKeepsExtendedAttributes(t *testing.T) {
	t.Parallel()
	a := tree(t, 1, map[string]string{"first": "a's"})
	b := tree(t, 2, map[string]string{"first": "b's contents"})
	if err := unix.Lsetxattr(filepath.Join(b, "first"), "user.volumecopy", []byte("b's value"), 0); err != nil {
		t.Skipf("no extended attributes here: %v", err)
	}
	require.NoError(t, os.Link(filepath.Join(b, "first"), filepath.Join(b, "second")))
	resA, dirA := saveTree(t, a, nil, nil)
	resB, dirB := saveTree(t, b, nil, nil)

	root := t.TempDir()
	t.Cleanup(func() { makeWritable(root) })
	_, err := testPool().FillMerged(context.Background(), &dirFetcher{dirs: []string{dirA, dirB}}, [][]Object{resA.Objects, resB.Objects}, root)
	require.NoError(t, err)
	require.Equal(t, "b's contents", readFile(t, root, "second"))
	require.NotEqual(t, inode(t, root, "first"), inode(t, root, "second"))
	xs, err := readXattrs(filepath.Join(root, "second"))
	require.NoError(t, err)
	require.Contains(t, xs, Xattr{Name: "user.volumecopy", Value: []byte("b's value")})
}
