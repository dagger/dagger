package filesync

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
	"github.com/containerd/continuity/sysx"
	bkcontenthash "github.com/dagger/dagger/engine/contenthash"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkcontainerd "github.com/dagger/dagger/engine/snapshots/containerd"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/fsutil"
	"github.com/dagger/dagger/internal/fsutil/types"
	"github.com/dagger/dagger/util/fsxutil"
	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
)

func TestLocalCopyOnlyPaths(t *testing.T) {
	t.Parallel()

	only := map[string]struct{}{
		"project":               {},
		"project/README.md":     {},
		"project/src/main.go":   {},
		"projector/unrelated":   {},
		"elsewhere/ignored.txt": {},
	}

	got := localCopyOnlyPaths(only, "project")

	assert.Assert(t, is.DeepEqual(map[string]struct{}{
		"":            {},
		"README.md":   {},
		"src/main.go": {},
	}, got))
}

// The path of a change is in the directory the sync copies when it is that
// directory or begins with it and a separator, as the copy's own rule is. A
// sibling whose name begins with the directory's, as sub*x does with sub*, is
// not in it, or what the content hasher records of the sibling would be taken
// for what the copy holds.
func TestCutCopyPath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		copyPath, path string
		want           string
		in             bool
	}{
		{"sub", "sub", "", true},
		{"sub", "sub/a", "/a", true},
		{"a/b", "a/b/c/d", "/c/d", true},
		{"sub*", "sub*/x/b", "/x/b", true},
		{"sub", "other/a", "other/a", false},
		{"sub", "sub2/a", "sub2/a", false},
		{"sub*", "sub*x/b", "sub*x/b", false},
		{"a/b", "a", "a", false},
		{"a/b", "a/bc/d", "a/bc/d", false},
	} {
		t.Run(tc.copyPath+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			got, in := (&localFS{copyPath: tc.copyPath}).cutCopyPath(tc.path)
			assert.Equal(t, got, tc.want)
			assert.Equal(t, in, tc.in)
		})
	}
}

// A hard link names its source by a path relative to the directory the sync
// walks, while the content hasher's paths are relative to the directory the sync
// copies, so the link's name is cut by that as the path of the change is, or it
// finds a different file of the copy, or none. The name is the one this sync
// gave, and not the one in the change the cache applied, which another sync may
// have made.
func TestHandledStatCutsTheLinkNameOfThisSync(t *testing.T) {
	t.Parallel()

	applied := func(mode os.FileMode, linkname string) *HashedStatInfo {
		return &HashedStatInfo{
			StatInfo:      StatInfo{Stat: &types.Stat{Path: "sub/b", Mode: uint32(mode), Linkname: linkname}},
			dgst:          digest.FromString("the attributes"),
			contentHashed: true,
		}
	}
	for _, tc := range []struct {
		name string
		// copyPath is the directory the sync copies.
		copyPath string
		// own is the link name in this sync's stat, and applied the one in the
		// applied change.
		own, applied string
		appliedMode  os.FileMode
		want         string
	}{
		{"a source in the copy", "sub", "sub/a", "sub/a", 0o644, "/a"},
		{"a source in a directory of the copy", "sub", "sub/d/a", "sub/d/a", 0o644, "/d/a"},
		{"a source in the copy of a nested path", "a/b", "a/b/c/x", "a/b/c/x", 0o644, "/c/x"},
		{"a source outside the copy", "sub", "other/x", "other/x", 0o644, "../other/x"},
		{"a source outside the copy that its pattern matches", "sub*", "sub!/a", "sub!/a", 0o644, "../sub!/a"},
		{"a source in a parent of the copy", "sub/deep", "sub/a", "sub/a", 0o644, "../sub/a"},
		{"a source in a sibling whose name begins as the copy's does", "sub*", "sub*x/a", "sub*x/a", 0o644, "../sub*x/a"},
		{"no copy path", "", "sub/a", "sub/a", 0o644, "sub/a"},
		{"the name of another sync's change", "", "a", "sub/a", 0o644, "a"},
		{"the name of another sync's change, with a copy path", "sub", "sub/a", "other/a", 0o644, "/a"},
		{"this sync's file is no link", "", "", "sub/a", 0o644, ""},
		{"a symlink, whose name is its target", "sub", "../elsewhere", "../elsewhere", 0o777 | os.ModeSymlink, "../elsewhere"},
		{"a file that is no link", "sub", "", "", 0o644, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			change := applied(tc.appliedMode, tc.applied)
			before := *change.Stat
			local := &localFS{copyPath: tc.copyPath}

			got := local.handledStat(change, &types.Stat{Path: "sub/b", Mode: uint32(tc.appliedMode), Linkname: tc.own})

			assert.Equal(t, got.Linkname, tc.want)
			assert.Equal(t, got.Digest(), change.Digest())
			assert.Equal(t, got.ContentHashed(), true)
			assert.Equal(t, got.Stat.Path, before.Path)
			assert.Equal(t, got.Stat.Mode, before.Mode)
			// the stat the change cache shares is not changed
			assert.DeepEqual(t, *change.Stat, before)
		})
	}
}

// The change that makes a hard link is cached for every sync of the client's
// files while one holds it, and carries the name that the sync that made it gave
// to the link's source. That name is relative to the directory that sync reads.
// A sync of another directory, one inside it, takes the cached change and must
// not read the source's name from it: the other sync's name for the same file
// is a different path, and names another file of this one's tree.
func TestSyncOfAHardLinkAnotherSyncHolds(t *testing.T) {
	ctx := context.Background()
	repo := writeTree(t, map[string]string{
		"sub/a":     "the bytes of the link and its source",
		"sub/sub/a": "an unrelated file of the same directory",
	})
	assert.NilError(t, os.Link(filepath.Join(repo, "sub", "a"), filepath.Join(repo, "sub", "b")))

	snapshotter, err := native.NewSnapshotter(t.TempDir())
	assert.NilError(t, err)
	t.Cleanup(func() {
		assert.NilError(t, snapshotter.Close())
	})
	cacheManager, err := bkcache.NewSnapshotManager(bkcache.SnapshotManagerOpt{
		Snapshotter:   bkcontainerd.NewSnapshotter("native", snapshotter, "filesync-test"),
		MountPoolRoot: t.TempDir(),
	})
	assert.NilError(t, err)
	t.Cleanup(func() {
		assert.NilError(t, cacheManager.Close())
	})

	// The mirror has the directories of the client's path, as a sync of them
	// leaves it.
	mirrorRoot := t.TempDir()
	assert.NilError(t, os.MkdirAll(filepath.Join(mirrorRoot, "repo", "sub"), 0o755))
	mirror := NewMirrorSharedState(mirrorRoot)
	outer, err := newLocalFS(mirror, "repo", nil, nil, nil, "")
	assert.NilError(t, err)
	inner, err := newLocalFS(mirror, "repo/sub", nil, nil, nil, "")
	assert.NilError(t, err)

	// The outer sync reads the repository, and gives b the name sub/a for its
	// source. Its change of b stays held, as it does while the sync is going on.
	outerFS, err := fsutil.NewFS(repo)
	assert.NilError(t, err)
	outerRef, _, err := outer.Sync(ctx, readFS{outerFS}, cacheManager, false)
	assert.NilError(t, err)
	assert.NilError(t, outerRef.Release(ctx))
	var link *types.Stat
	assert.NilError(t, outerFS.Walk(ctx, "", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// the walk names a link's source by the file it has seen before
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if path == "sub/b" {
			link = info.Sys().(*types.Stat)
		}
		return nil
	}))
	assert.Assert(t, link != nil)
	assert.Equal(t, link.Linkname, "sub/a")
	held, err := outer.Hardlink(ctx, ChangeKindAdd, "sub/b", link)
	assert.NilError(t, err)
	t.Cleanup(held.release)

	// The inner sync reads the directory sub, where the same link has the
	// source a.
	innerFS, err := fsutil.NewFS(filepath.Join(repo, "sub"))
	assert.NilError(t, err)
	innerRef, _, err := inner.Sync(ctx, readFS{innerFS}, cacheManager, false)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, innerRef.Release(ctx)) })

	a, err := bkcontenthash.Checksum(ctx, innerRef, "/a", bkcontenthash.ChecksumOpts{})
	assert.NilError(t, err)
	b, err := bkcontenthash.Checksum(ctx, innerRef, "/b", bkcontenthash.ChecksumOpts{})
	assert.NilError(t, err)
	assert.Equal(t, b, a, "the link has the digest of its own source")
}

// A file the mirror holds without its hash xattr, as every file is after a
// release that moved the key, is hashed again when a sync finds it unchanged.
// For the second name of a hard link, that hash is the one the engine computes
// from the file on disk: the file's size, as a regular file. A sync that
// leaves the first name out keeps the repaired record as the hash of the
// link, and Directory.digest returns it as the digest of the tree, so a hash
// of the link's own attributes would be a wrong digest.
func TestSyncRepairsTheHashOfAHardLinkWithTheSizeOfItsFile(t *testing.T) {
	t.Parallel()

	const content = "the bytes of the link and its source"
	repo := writeTree(t, map[string]string{"sub/a": content})
	assert.NilError(t, os.Link(filepath.Join(repo, "sub", "a"), filepath.Join(repo, "sub", "b")))
	store := testutil.NewStore(t)
	mirrorRoot := t.TempDir()
	local, err := newLocalFS(NewMirrorSharedState(mirrorRoot), "", nil, nil, nil, "")
	assert.NilError(t, err)
	syncRepo := func() bkcache.ImmutableRef {
		t.Helper()
		base, err := fsutil.NewFS(repo)
		assert.NilError(t, err)
		client, err := fsxutil.NewGitIgnoreMarkedFS(base, nil)
		assert.NilError(t, err)
		ref, _ := syncPublished(t, store, local, client)
		return ref
	}

	// the digest of the file as the engine hashes it from disk
	info, err := os.Lstat(filepath.Join(repo, "sub", "b"))
	assert.NilError(t, err)
	h, err := bkcontenthash.NewFileHash(filepath.Join(repo, "sub", "b"), info)
	assert.NilError(t, err)
	_, err = h.Write([]byte(content))
	assert.NilError(t, err)
	want := digest.NewDigest(digest.SHA256, h)

	// The first sync writes a with its hash xattr, which its link shares.
	first := syncRepo()
	defer first.Release(context.Background())
	got, err := bkcontenthash.Checksum(context.Background(), first, "/sub/a", bkcontenthash.ChecksumOpts{})
	assert.NilError(t, err)
	assert.Equal(t, got, want, "the hash a sync writes")

	// The second leaves a out and finds b unchanged, with no xattr to read.
	assert.NilError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("sub/a\n"), 0o644))
	assert.NilError(t, sysx.Removexattr(filepath.Join(mirrorRoot, "sub", "b"), hashXattrKey))
	second := syncRepo()
	defer second.Release(context.Background())
	got, err = bkcontenthash.Checksum(context.Background(), second, "/sub/b", bkcontenthash.ChecksumOpts{})
	assert.NilError(t, err)
	assert.Equal(t, got, want, "the hash a sync repairs")
	xattr, err := sysx.Getxattr(filepath.Join(mirrorRoot, "sub", "b"), hashXattrKey)
	assert.NilError(t, err)
	assert.Equal(t, digest.Digest(xattr), want, "the hash it leaves for the next sync")
}

// Regression: with "foo/" ignored but "!foo/bar.txt" re-included, Sync skipped
// creating foo/ in the mirror and then failed to write foo/bar.txt.
func TestSyncReincludedFileUnderIgnoredParent(t *testing.T) {
	t.Parallel()

	clientRoot := writeTree(t, map[string]string{
		".gitignore":      "foo/\n!foo/bar.txt\n",
		"foo/bar.txt":     "keep",
		"foo/ignored.txt": "drop",
	})
	base, err := fsutil.NewFS(clientRoot)
	assert.NilError(t, err)
	client, err := fsxutil.NewGitIgnoreMarkedFS(base, nil)
	assert.NilError(t, err)

	mirrorRoot := t.TempDir()
	local, err := newLocalFS(NewMirrorSharedState(mirrorRoot), "", nil, nil, nil, "")
	assert.NilError(t, err)

	// Sync runs in two stages: write the client's files into the mirror, then
	// copy the mirror into an immutable snapshot. The bug was in the first
	// stage (foo/ was never created, so writing foo/bar.txt failed), so
	// forParents=true stops Sync right after it, keeping the test simple:
	// no cache manager needed (nil).
	_, _, err = local.Sync(context.Background(), readFS{client}, nil, true)
	assert.NilError(t, err)

	got, err := os.ReadFile(filepath.Join(mirrorRoot, "foo/bar.txt"))
	assert.NilError(t, err)
	assert.Equal(t, string(got), "keep")

	_, err = os.ReadFile(filepath.Join(mirrorRoot, "foo/ignored.txt"))
	assert.Assert(t, os.IsNotExist(err))
}

// Verify that a full sync records the ignored parent directory it creates for
// a re-included child, so parent checksums do not report "not found".
func TestSyncReincludedFileUnderIgnoredParentCacheContext(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clientRoot := writeTree(t, map[string]string{
		".gitignore":      "foo/\n!foo/bar.txt\n",
		"foo/bar.txt":     "keep",
		"foo/ignored.txt": "drop",
	})
	base, err := fsutil.NewFS(clientRoot)
	assert.NilError(t, err)
	client, err := fsxutil.NewGitIgnoreMarkedFS(base, nil)
	assert.NilError(t, err)

	local, err := newLocalFS(NewMirrorSharedState(t.TempDir()), "", nil, nil, nil, "")
	assert.NilError(t, err)

	snapshotter, err := native.NewSnapshotter(t.TempDir())
	assert.NilError(t, err)
	t.Cleanup(func() {
		assert.NilError(t, snapshotter.Close())
	})
	cacheManager, err := bkcache.NewSnapshotManager(bkcache.SnapshotManagerOpt{
		Snapshotter:   bkcontainerd.NewSnapshotter("native", snapshotter, "filesync-test"),
		MountPoolRoot: t.TempDir(),
	})
	assert.NilError(t, err)
	t.Cleanup(func() {
		assert.NilError(t, cacheManager.Close())
	})

	syncAndAssertParentChecksum := func() {
		t.Helper()

		ref, _, err := local.Sync(ctx, readFS{client}, cacheManager, false)
		assert.NilError(t, err)
		defer func() {
			assert.NilError(t, ref.Release(context.Background()))
		}()

		dgst, err := bkcontenthash.Checksum(ctx, ref, "/foo", bkcontenthash.ChecksumOpts{})
		assert.NilError(t, err)
		assert.Assert(t, dgst != "")
	}

	syncAndAssertParentChecksum() // cold mirror
	syncAndAssertParentChecksum() // warm mirror, re-included file is ChangeKindNone
}

type readFS struct {
	fsutil.FS
}

func (r readFS) ReadFile(_ context.Context, path string) (io.ReadCloser, error) {
	return r.Open(path)
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()

	root := t.TempDir()
	for path, contents := range files {
		fullPath := filepath.Join(root, path)
		assert.NilError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		assert.NilError(t, os.WriteFile(fullPath, []byte(contents), 0o644))
	}
	return root
}

// A snapshot reused by content hash must be owned by the syncing operation,
// so its donor's release and GC before publication cannot collect it.
func TestSyncReusedSnapshotSurvivesDonorRelease(t *testing.T) {
	t.Parallel()

	store := testutil.NewStore(t)
	client, err := fsutil.NewFS(writeTree(t, map[string]string{"dagger.json": `{"name":"test"}`}))
	assert.NilError(t, err)
	local, err := newLocalFS(NewMirrorSharedState(t.TempDir()), "", nil, nil, nil, "")
	assert.NilError(t, err)

	donor, donorOwner := syncPublished(t, store, local, client)
	ctx, releaseOp, err := bkcache.WithLazyLease(context.Background(), store.Leases, bkcache.MakeTemporary)
	assert.NilError(t, err)
	defer releaseOp(context.Background())
	reused, _, err := local.Sync(ctx, readFS{client}, store.Manager, false)
	assert.NilError(t, err)
	defer reused.Release(context.Background())
	assert.Equal(t, reused.SnapshotID(), donor.SnapshotID())

	assert.NilError(t, donor.Release(context.Background()))
	assert.NilError(t, store.Manager.RemoveLease(context.Background(), donorOwner))
	store.GC(t)

	assert.NilError(t, store.Manager.AttachLease(context.Background(), "published-reuse", reused.SnapshotID()))
	defer store.Manager.RemoveLease(context.Background(), "published-reuse")
	assertSyncedFile(t, reused, "dagger.json", `{"name":"test"}`)
}

// A content-hash candidate collected before the operation leases it is
// skipped, and Sync falls back to a fresh copy.
func TestSyncCollectedCandidateFallsBackToCopy(t *testing.T) {
	t.Parallel()

	store := testutil.NewStore(t)
	client, err := fsutil.NewFS(writeTree(t, map[string]string{"dagger.json": `{"name":"test"}`}))
	assert.NilError(t, err)
	local, err := newLocalFS(NewMirrorSharedState(t.TempDir()), "", nil, nil, nil, "")
	assert.NilError(t, err)

	donor, donorOwner := syncPublished(t, store, local, client)
	donorSnapshot := donor.SnapshotID()
	collected := false
	store.BeforeAdd = func(_ context.Context, _ leases.Lease, resource leases.Resource) error {
		if resource.ID == donorSnapshot && !collected {
			collected = true
			assert.NilError(t, donor.Release(context.Background()))
			assert.NilError(t, store.Manager.RemoveLease(context.Background(), donorOwner))
			store.GC(t)
		}
		return nil
	}
	ctx, releaseOp, err := bkcache.WithLazyLease(context.Background(), store.Leases, bkcache.MakeTemporary)
	assert.NilError(t, err)
	defer releaseOp(context.Background())
	copied, _, err := local.Sync(ctx, readFS{client}, store.Manager, false)
	assert.NilError(t, err)
	defer copied.Release(context.Background())
	assert.Assert(t, collected)
	assert.Assert(t, copied.SnapshotID() != donorSnapshot)
	assertSyncedFile(t, copied, "dagger.json", `{"name":"test"}`)
}

// syncPublished syncs under its own operation lease and hands the snapshot to
// an owner lease, as publishing a result does.
func syncPublished(t *testing.T, store *testutil.Store, local *localFS, client fsutil.FS) (bkcache.ImmutableRef, string) {
	t.Helper()
	ctx, releaseOp, err := bkcache.WithLazyLease(context.Background(), store.Leases, bkcache.MakeTemporary)
	assert.NilError(t, err)
	ref, _, err := local.Sync(ctx, readFS{client}, store.Manager, false)
	assert.NilError(t, err)
	owner := "published-" + ref.SnapshotID()
	assert.NilError(t, store.Manager.AttachLease(context.Background(), owner, ref.SnapshotID()))
	assert.NilError(t, releaseOp(context.Background()))
	return ref, owner
}

func assertSyncedFile(t *testing.T, ref bkcache.ImmutableRef, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(testutil.Root(t, ref), name))
	assert.NilError(t, err)
	assert.Equal(t, string(got), want)
}

// A symlink's permission bits belong to the client's host: macOS records the
// umask the link was created under, and Linux has none to set. The mirror's
// link is the same whatever the client sent, so the digest must be too, on a
// cold mirror and on a warm one.
func TestSyncDigestIgnoresSymlinkPermissions(t *testing.T) {
	t.Parallel()

	root := writeTree(t, map[string]string{"notes.md": "hello"})
	assert.NilError(t, os.Symlink("notes.md", filepath.Join(root, "latest.md")))

	syncWithLinkPermissions := func(perm os.FileMode) (cold, warm digest.Digest) {
		t.Helper()

		base, err := fsutil.NewFS(root)
		assert.NilError(t, err)
		client, err := fsutil.NewFilterFS(base, &fsutil.FilterOpt{
			Map: func(_ string, st *types.Stat) fsutil.MapResult {
				if os.FileMode(st.Mode)&os.ModeSymlink != 0 {
					st.Mode = uint32(os.ModeSymlink | perm)
				}
				return fsutil.MapResultKeep
			},
		})
		assert.NilError(t, err)

		store := testutil.NewStore(t)
		local, err := newLocalFS(NewMirrorSharedState(t.TempDir()), "", nil, nil, nil, "")
		assert.NilError(t, err)
		ctx, releaseOp, err := bkcache.WithLazyLease(context.Background(), store.Leases, bkcache.MakeTemporary)
		assert.NilError(t, err)
		defer releaseOp(context.Background())

		sync := func() digest.Digest {
			ref, dgst, err := local.Sync(ctx, readFS{client}, store.Manager, false)
			assert.NilError(t, err)
			defer ref.Release(context.Background())
			target, err := os.Readlink(filepath.Join(testutil.Root(t, ref), "latest.md"))
			assert.NilError(t, err)
			assert.Equal(t, target, "notes.md")
			return dgst
		}
		return sync(), sync()
	}

	linuxCold, linuxWarm := syncWithLinkPermissions(0o777)
	macCold, macWarm := syncWithLinkPermissions(0o755)
	assert.Equal(t, linuxCold, linuxWarm)
	assert.Equal(t, macCold, linuxCold)
	assert.Equal(t, macWarm, linuxCold)
}
