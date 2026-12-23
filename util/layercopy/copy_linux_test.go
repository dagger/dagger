//go:build linux

package layercopy

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/continuity/sysx"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCopyFileHardlinksFromSource(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "file.txt"), []byte("hello"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.CopyFile(context.Background(), Mount{Root: srcRoot}, "/file.txt", "/copied.txt", CopyOptions{
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	srcInfo, err := os.Stat(filepath.Join(srcRoot, "file.txt"))
	require.NoError(t, err)
	dstInfo, err := os.Stat(filepath.Join(dstRoot, "copied.txt"))
	require.NoError(t, err)
	require.Equal(t, statInode(srcInfo.Sys().(*syscall.Stat_t)), statInode(dstInfo.Sys().(*syscall.Stat_t)))
}

func TestCopyFileDisableHardlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "file.txt"), []byte("hello"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.CopyFile(context.Background(), Mount{Root: srcRoot}, "/file.txt", "/copied.txt", CopyOptions{
		ReplaceExisting:  true,
		DisableHardlinks: true,
	})
	require.NoError(t, err)

	srcInfo, err := os.Stat(filepath.Join(srcRoot, "file.txt"))
	require.NoError(t, err)
	dstInfo, err := os.Stat(filepath.Join(dstRoot, "copied.txt"))
	require.NoError(t, err)
	require.NotEqual(t, statInode(srcInfo.Sys().(*syscall.Stat_t)), statInode(dstInfo.Sys().(*syscall.Stat_t)))

	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "file.txt"), []byte("mutated"), 0o644))
	got, err := os.ReadFile(filepath.Join(dstRoot, "copied.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))
}

func TestCopyDirectoryDisableSourceHardlinksPreservesInternalHardlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "file.txt"), []byte("hello"), 0o644))
	require.NoError(t, os.Link(filepath.Join(srcRoot, "file.txt"), filepath.Join(srcRoot, "linked.txt")))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/", CopyOptions{
		CopyDirContents:        true,
		ReplaceExisting:        true,
		DisableSourceHardlinks: true,
	})
	require.NoError(t, err)

	srcInfo, err := os.Stat(filepath.Join(srcRoot, "file.txt"))
	require.NoError(t, err)
	dstInfo, err := os.Stat(filepath.Join(dstRoot, "file.txt"))
	require.NoError(t, err)
	dstLinkInfo, err := os.Stat(filepath.Join(dstRoot, "linked.txt"))
	require.NoError(t, err)

	srcInode := statInode(srcInfo.Sys().(*syscall.Stat_t))
	dstInode := statInode(dstInfo.Sys().(*syscall.Stat_t))
	dstLinkInode := statInode(dstLinkInfo.Sys().(*syscall.Stat_t))
	require.NotEqual(t, srcInode, dstInode)
	require.Equal(t, dstInode, dstLinkInode)

	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "file.txt"), []byte("mutated"), 0o644))
	got, err := os.ReadFile(filepath.Join(dstRoot, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))
}

func TestCopyOverlaySourceStopsAtNonDirectoryLayer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	lowerRoot := filepath.Join(root, "lower")
	middleRoot := filepath.Join(root, "middle")
	upperRoot := filepath.Join(root, "upper")
	viewRoot := filepath.Join(root, "view")
	dstRoot := filepath.Join(root, "dst")

	for _, dir := range []string{
		filepath.Join(lowerRoot, "d", "sub"),
		middleRoot,
		filepath.Join(upperRoot, "d"),
		filepath.Join(viewRoot, "d"),
		dstRoot,
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(lowerRoot, "d", "old.txt"), []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(lowerRoot, "d", "sub", "deep.txt"), []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(middleRoot, "d"), []byte("cover"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upperRoot, "d", "new.txt"), []byte("new"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "d", "new.txt"), []byte("new"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type: "overlay",
			Options: []string{
				"lowerdir=" + strings.Join([]string{upperRoot, middleRoot, lowerRoot}, ":"),
			},
		},
	}, "/", "/", CopyOptions{
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	contents, err := os.ReadFile(filepath.Join(dstRoot, "d", "new.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(contents))
	require.NoFileExists(t, filepath.Join(dstRoot, "d", "old.txt"))
	require.NoDirExists(t, filepath.Join(dstRoot, "d", "sub"))
}

func TestCopyOverlaySourceDoesNotFollowSymlinkLayer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	lowerRoot := filepath.Join(root, "lower")
	upperRoot := filepath.Join(root, "upper")
	viewRoot := filepath.Join(root, "view")
	dstRoot := filepath.Join(root, "dst")

	for _, dir := range []string{
		filepath.Join(lowerRoot, "target"),
		filepath.Join(upperRoot, "d"),
		filepath.Join(viewRoot, "d"),
		dstRoot,
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(lowerRoot, "target", "hidden.txt"), []byte("hidden"), 0o644))
	require.NoError(t, os.Symlink("target", filepath.Join(lowerRoot, "d")))
	require.NoError(t, os.WriteFile(filepath.Join(upperRoot, "d", "visible.txt"), []byte("visible"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "d", "visible.txt"), []byte("visible"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type: "overlay",
			Options: []string{
				"lowerdir=" + strings.Join([]string{upperRoot, lowerRoot}, ":"),
			},
		},
	}, "/", "/", CopyOptions{
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	contents, err := os.ReadFile(filepath.Join(dstRoot, "d", "visible.txt"))
	require.NoError(t, err)
	require.Equal(t, "visible", string(contents))
	require.NoFileExists(t, filepath.Join(dstRoot, "d", "hidden.txt"))
}

func TestCopierScopesOverlaySourceCacheByMount(t *testing.T) {
	t.Parallel()

	copier := &Copier{sourceCaches: map[sourceCacheKey]*sourceCache{}}
	firstMount := &mount.Mount{Type: "overlay", Options: []string{"lowerdir=/first"}}
	secondMount := &mount.Mount{Type: "overlay", Options: []string{"lowerdir=/first"}}

	first, err := copier.sourceForCopy(Mount{Root: "/view", Mount: firstMount})
	require.NoError(t, err)
	repeated, err := copier.sourceForCopy(Mount{Root: "/view", Mount: firstMount})
	require.NoError(t, err)
	differentRoot, err := copier.sourceForCopy(Mount{Root: "/other", Mount: firstMount})
	require.NoError(t, err)
	differentMount, err := copier.sourceForCopy(Mount{Root: "/view", Mount: secondMount})
	require.NoError(t, err)

	require.Same(t, first.cache, repeated.cache)
	require.NotSame(t, first.cache, differentRoot.cache)
	require.NotSame(t, first.cache, differentMount.cache)
	require.Len(t, copier.sourceCaches, 3)
}

func TestOverlayAncestorMinLayerCachesCumulativeBounds(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layers := []string{
		filepath.Join(root, "lower"),
		filepath.Join(root, "middle"),
		filepath.Join(root, "upper"),
	}
	require.NoError(t, os.MkdirAll(filepath.Join(layers[0], "a", "b"), 0o755))
	require.NoError(t, os.MkdirAll(layers[1], 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(layers[1], "a"), []byte("cover"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(layers[2], "a", "b"), 0o755))

	cache := &sourceCache{ancestorMinLayers: map[string]int{}}
	src := &source{overlay: true, layers: layers, cache: cache}
	minLayer, err := src.overlayAncestorMinLayer("a/b/file.txt")
	require.NoError(t, err)
	require.Equal(t, 1, minLayer)
	require.Equal(t, map[string]int{
		"":    0,
		"a":   1,
		"a/b": 1,
	}, cache.ancestorMinLayers)

	minLayer, err = src.overlayAncestorMinLayer("a/b/other.txt")
	require.NoError(t, err)
	require.Equal(t, 1, minLayer)
}

// TestCopierSharesLowerLayerAnswersAcrossSources checks that a second source
// of one copy doesn't ask the filesystem again about a lowerdir the first
// already asked about, and that the copy never keeps an upperdir's answers.
func TestCopierSharesLowerLayerAnswersAcrossSources(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	firstTop := filepath.Join(root, "first")
	secondTop := filepath.Join(root, "second")
	upper := filepath.Join(root, "upper")
	for _, dir := range []string{shared, firstTop, secondTop, upper} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "a"), 0o755))
	}

	copier := &Copier{sourceCaches: map[sourceCacheKey]*sourceCache{}, lowerHides: map[string]bool{}}
	first, err := copier.sourceForCopy(Mount{Root: "/first", Mount: &mount.Mount{
		Type:    "overlay",
		Options: []string{"lowerdir=" + firstTop + ":" + shared},
	}})
	require.NoError(t, err)
	_, err = first.overlayAncestorMinLayer("a/file.txt")
	require.NoError(t, err)
	learned := len(copier.lowerHides)
	require.Contains(t, copier.lowerHides, filepath.Join(shared, "a"))

	// A second source on the same lowerdir asks only about its own layers.
	second, err := copier.sourceForCopy(Mount{Root: "/second", Mount: &mount.Mount{
		Type:    "overlay",
		Options: []string{"lowerdir=" + secondTop + ":" + shared, "upperdir=" + upper},
	}})
	require.NoError(t, err)
	var probed []string
	second.onLayerProbe = func(path string) { probed = append(probed, path) }
	_, err = second.overlayAncestorMinLayer("a/file.txt")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		upper, filepath.Join(upper, "a"),
		secondTop, filepath.Join(secondTop, "a"),
	}, probed)
	require.Len(t, copier.lowerHides, learned+2)
	require.NotContains(t, copier.lowerHides, upper)
	require.NotContains(t, copier.lowerHides, filepath.Join(upper, "a"))
}

// TestCopyFileOverlaySourcesShareLowerLayers copies a file from several
// overlay sources, in one copy, that share lowerdirs but stack them
// differently: each source must see the file from its own top visible layer.
func TestCopyFileOverlaySourcesShareLowerLayers(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	base := filepath.Join(root, "base")
	opaque := filepath.Join(root, "opaque")
	plain := filepath.Join(root, "plain")
	dstRoot := filepath.Join(root, "dst")
	for _, dir := range []string{filepath.Join(base, "a"), filepath.Join(opaque, "a"), filepath.Join(plain, "a"), dstRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(base, "a", "file.txt"), []byte("base"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(opaque, "a", "file.txt"), []byte("opaque"), 0o644))
	require.NoError(t, unix.Lsetxattr(filepath.Join(opaque, "a"), "user.overlay.opaque", []byte{'y'}, 0))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	// Each source's view holds the file it shows, as its mounted overlay would.
	for _, c := range []struct {
		dest   string
		lowers []string
		from   string
	}{
		{"one.txt", []string{opaque, base}, opaque},
		{"two.txt", []string{plain, base}, base},
		{"three.txt", []string{plain, opaque, base}, opaque},
	} {
		want := filepath.Base(c.from)
		viewRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(viewRoot, "a"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "a", "file.txt"), []byte(want), 0o644))
		err := copier.CopyFile(context.Background(), Mount{
			Root: viewRoot,
			Mount: &mount.Mount{
				Type:    "overlay",
				Options: []string{"lowerdir=" + strings.Join(c.lowers, ":")},
			},
		}, "/a/file.txt", "/"+c.dest, CopyOptions{})
		require.NoError(t, err, c.dest)

		got, err := os.ReadFile(filepath.Join(dstRoot, c.dest))
		require.NoError(t, err)
		require.Equal(t, want, string(got), c.dest)
		// The copy links the visible layer's file.
		fromInfo, err := os.Stat(filepath.Join(c.from, "a", "file.txt"))
		require.NoError(t, err)
		gotInfo, err := os.Stat(filepath.Join(dstRoot, c.dest))
		require.NoError(t, err)
		require.True(t, os.SameFile(fromInfo, gotInfo), c.dest)
	}
}

// A file copied from an overlay is the one the view shows: the topmost layer
// holding it, above a layer that hides a stale copy below it. Its ancestors'
// layers aren't read; only a directory's walk needs them.
func TestCopyFileFromOverlayLinksTheVisibleLayer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	lowerRoot := filepath.Join(root, "lower")
	middleRoot := filepath.Join(root, "middle")
	upperRoot := filepath.Join(root, "upper")
	viewRoot := filepath.Join(root, "view")
	dstRoot := filepath.Join(root, "dst")

	for _, dir := range []string{
		filepath.Join(lowerRoot, "d", "e"),
		filepath.Join(middleRoot, "d"),
		filepath.Join(upperRoot, "d", "e"),
		filepath.Join(viewRoot, "d", "e"),
		dstRoot,
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	// middle's d/e is a file, so lower's d/e/f.txt is hidden.
	require.NoError(t, os.WriteFile(filepath.Join(lowerRoot, "d", "e", "f.txt"), []byte("lower"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(middleRoot, "d", "e"), []byte("cover"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upperRoot, "d", "e", "f.txt"), []byte("upper"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "d", "e", "f.txt"), []byte("upper"), 0o644))
	// middle's d/g.txt shows through upper's d, which doesn't hold it.
	require.NoError(t, os.WriteFile(filepath.Join(lowerRoot, "d", "g.txt"), []byte("lower"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(middleRoot, "d", "g.txt"), []byte("middle"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "d", "g.txt"), []byte("middle"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})
	src := Mount{Root: viewRoot, Mount: &mount.Mount{
		Type:    "overlay",
		Options: []string{"lowerdir=" + strings.Join([]string{upperRoot, middleRoot, lowerRoot}, ":")},
	}}
	for _, test := range []struct{ path, layer string }{
		{"d/e/f.txt", upperRoot},
		{"d/g.txt", middleRoot},
	} {
		dst := strings.ReplaceAll(test.path, "/", "-")
		require.NoError(t, copier.CopyFile(context.Background(), src, "/"+test.path, "/"+dst, CopyOptions{}))
		want, err := os.Stat(filepath.Join(test.layer, test.path))
		require.NoError(t, err)
		got, err := os.Stat(filepath.Join(dstRoot, dst))
		require.NoError(t, err)
		require.Equal(t, statInode(want.Sys().(*syscall.Stat_t)), statInode(got.Sys().(*syscall.Stat_t)), test.path)
	}
	require.Empty(t, copier.sourceCaches[sourceCacheKey{root: src.Root, mount: src.Mount}].ancestorMinLayers)
}

// CopyFileFromLayer links only what the topmost layer itself holds as a regular
// file, and gives the same file as a copy through a view of the layers. Each
// other case changes nothing, and a copy through the view gives the old result.
func TestCopyFileFromLayer(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// lower and upper make the layers, and view what the overlay shows.
		lower, upper, view func(t *testing.T, root string)
		fromLayer          bool
		// want is the file's contents through the view; empty when the view
		// doesn't show it.
		want string
	}{
		{
			name:      "in the topmost layer",
			upper:     func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "upper") },
			view:      func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "upper") },
			fromLayer: true,
			want:      "upper",
		},
		{
			name:      "shadowing a lower layer's file",
			lower:     func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			upper:     func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "upper") },
			view:      func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "upper") },
			fromLayer: true,
			want:      "upper",
		},
		{
			name:  "only in a lower layer",
			lower: func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			upper: func(t *testing.T, root string) { writeLayerFile(t, root, "d/other", "upper") },
			view:  func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			want:  "lower",
		},
		{
			name:  "deleted in the topmost layer",
			lower: func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			upper: func(t *testing.T, root string) { makeLayerWhiteout(t, root, "d/f") },
		},
		{
			name:  "parent deleted in the topmost layer",
			lower: func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			upper: func(t *testing.T, root string) { makeLayerWhiteout(t, root, "d") },
		},
		{
			name: "a symlink in the topmost layer",
			upper: func(t *testing.T, root string) {
				writeLayerFile(t, root, "d/g", "target")
				require.NoError(t, os.Symlink("g", filepath.Join(root, "d/f")))
			},
			view: func(t *testing.T, root string) {
				writeLayerFile(t, root, "d/g", "target")
				require.NoError(t, os.Symlink("g", filepath.Join(root, "d/f")))
			},
			want: "target",
		},
		{
			name: "under a symlink in the topmost layer",
			upper: func(t *testing.T, root string) {
				writeLayerFile(t, root, "e/f", "target")
				require.NoError(t, os.Symlink("e", filepath.Join(root, "d")))
			},
			view: func(t *testing.T, root string) {
				writeLayerFile(t, root, "e/f", "target")
				require.NoError(t, os.Symlink("e", filepath.Join(root, "d")))
			},
			want: "target",
		},
		{
			// Deleted with no whiteout: a file in the layer in place of the parent
			// directory hides everything the lower layers held under it.
			name:  "parent replaced by a file in the topmost layer",
			lower: func(t *testing.T, root string) { writeLayerFile(t, root, "d/f", "lower") },
			upper: func(t *testing.T, root string) { writeLayerFile(t, root, "d", "upper") },
		},
		{
			// A whiteout is a character device, which many test environments can't
			// make: the check they share is for a regular file.
			name: "another kind of file in the topmost layer",
			upper: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "d"), 0o755))
				require.NoError(t, unix.Mkfifo(filepath.Join(root, "d/f"), 0o644))
			},
		},
		{
			name:  "a directory in the topmost layer",
			upper: func(t *testing.T, root string) { writeLayerFile(t, root, "d/f/g", "below") },
		},
		{
			name: "no layer",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			lower, upper, view, dst := filepath.Join(root, "lower"), filepath.Join(root, "upper"), filepath.Join(root, "view"), filepath.Join(root, "dst")
			for _, dir := range []string{lower, upper, view, dst} {
				require.NoError(t, os.MkdirAll(dir, 0o755))
			}
			for dir, make := range map[string]func(*testing.T, string){lower: test.lower, upper: test.upper, view: test.view} {
				if make != nil {
					make(t, dir)
				}
			}
			layer := upper
			if test.name == "no layer" {
				layer = filepath.Join(root, "gone")
			}
			copier, err := NewCopier(Mount{Root: dst})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, copier.Close()) })

			linked, err := copier.CopyFileFromLayer(context.Background(), layer, "/d/f", "/f", CopyOptions{})
			require.NoError(t, err)
			require.Equal(t, test.fromLayer, linked)
			if linked {
				want, err := os.Stat(filepath.Join(upper, "d/f"))
				require.NoError(t, err)
				got, err := os.Stat(filepath.Join(dst, "f"))
				require.NoError(t, err)
				require.Equal(t, statInode(want.Sys().(*syscall.Stat_t)), statInode(got.Sys().(*syscall.Stat_t)))
			} else {
				_, err := os.Lstat(filepath.Join(dst, "f"))
				require.ErrorIs(t, err, os.ErrNotExist, "nothing is left behind")
			}

			// Either way, the file a copy through the view gives is the file
			// the layer link gave.
			viewDst := filepath.Join(root, "viewdst")
			require.NoError(t, os.MkdirAll(viewDst, 0o755))
			viewCopier, err := NewCopier(Mount{Root: viewDst})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, viewCopier.Close()) })
			err = viewCopier.CopyFile(context.Background(), Mount{Root: view, Mount: &mount.Mount{
				Type:    "overlay",
				Options: []string{"lowerdir=" + upper + ":" + lower},
			}}, "/d/f", "/f", CopyOptions{})
			if test.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			viaView, err := os.ReadFile(filepath.Join(viewDst, "f"))
			require.NoError(t, err)
			require.Equal(t, test.want, string(viaView))
			if linked {
				viaLayer, err := os.ReadFile(filepath.Join(dst, "f"))
				require.NoError(t, err)
				require.Equal(t, string(viaView), string(viaLayer))
				layerInfo, err := os.Stat(filepath.Join(dst, "f"))
				require.NoError(t, err)
				viewInfo, err := os.Stat(filepath.Join(viewDst, "f"))
				require.NoError(t, err)
				require.Equal(t, viewInfo.Mode(), layerInfo.Mode())
			}
		})
	}
}

func writeLayerFile(t *testing.T, root, rel, contents string) {
	t.Helper()
	path := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o640))
}

func makeLayerWhiteout(t *testing.T, root, rel string) {
	t.Helper()
	path := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	if err := unix.Mknod(path, unix.S_IFCHR, 0); err != nil {
		t.Skipf("can't make a whiteout here: %v", err)
	}
}

// An empty file may be an overlay whiteout, whatever its kind says, so it's left
// to a copy through the view to say what it is.
func TestCopyFileFromLayerLeavesEmptyFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	layer, dst := filepath.Join(root, "layer"), filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	writeLayerFile(t, layer, "d/f", "")
	copier, err := NewCopier(Mount{Root: dst})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, copier.Close()) })
	linked, err := copier.CopyFileFromLayer(context.Background(), layer, "/d/f", "/f", CopyOptions{})
	require.NoError(t, err)
	require.False(t, linked)
	_, err = os.Lstat(filepath.Join(dst, "f"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// A file gone between resolving it and linking it falls back, rather than
// failing differently from the mount a fallback uses.
func TestCopyFileFromLayerFileGoneBeforeTheLink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	layer, dst := filepath.Join(root, "layer"), filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	writeLayerFile(t, layer, "d/f", "layer")
	copier, err := NewCopier(Mount{Root: dst})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, copier.Close()) })
	resolved := false
	copier.afterLayerResolve = func(path string) {
		resolved = true
		require.NoError(t, os.Remove(path))
	}
	linked, err := copier.CopyFileFromLayer(context.Background(), layer, "/d/f", "/f", CopyOptions{})
	require.NoError(t, err)
	require.True(t, resolved)
	require.False(t, linked)
	_, err = os.Lstat(filepath.Join(dst, "f"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Once linked, a file's bytes don't need the layer it came from.
func TestCopyFileFromLayerSurvivesTheLayer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	layer, dst := filepath.Join(root, "layer"), filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	writeLayerFile(t, layer, "d/f", "layer")
	copier, err := NewCopier(Mount{Root: dst})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, copier.Close()) })
	linked, err := copier.CopyFileFromLayer(context.Background(), layer, "/d/f", "/f", CopyOptions{})
	require.NoError(t, err)
	require.True(t, linked)
	require.NoError(t, os.RemoveAll(layer))
	got, err := os.ReadFile(filepath.Join(dst, "f"))
	require.NoError(t, err)
	require.Equal(t, "layer", string(got))
}

func TestCopyFileDestPathHintIsDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "archive.tar"), []byte("not really a tar"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.CopyFile(context.Background(), Mount{Root: srcRoot}, "/archive.tar", "/out", CopyOptions{
		ReplaceExisting:   true,
		DestPathHintIsDir: true,
	})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dstRoot, "out", "archive.tar"))
	require.NoError(t, err)
	require.Equal(t, "not really a tar", string(got))
}

func TestCopyDirectoryCreatesFilteredParents(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "a", "b"), 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "a", "b", "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "a", "skip.txt"), []byte("skip"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/out", CopyOptions{
		Filter: Filter{
			Include: []string{"a/b/keep.txt"},
		},
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dstRoot, "out", "a", "b", "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
	_, err = os.Stat(filepath.Join(dstRoot, "out", "a", "skip.txt"))
	require.True(t, os.IsNotExist(err))
}

func TestCopyDirectoryOnlyCopiesSparsePaths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "a", "b"), 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "a", "b", "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "a", "skip.txt"), []byte("skip"), 0o644))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/out", CopyOptions{
		Filter: Filter{
			Only: map[string]struct{}{
				"a/b/keep.txt":  {},
				"a/deleted.txt": {},
			},
		},
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dstRoot, "out", "a", "b", "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
	_, err = os.Stat(filepath.Join(dstRoot, "out", "a", "skip.txt"))
	require.True(t, os.IsNotExist(err))
}

func TestCopyEntryMissingSourceAfterFilter(t *testing.T) {
	t.Parallel()

	missingErr := &os.PathError{Op: "lstat", Path: "/src/gone.txt", Err: os.ErrNotExist}

	t.Run("excluded", func(t *testing.T) {
		matcher, err := newMatcher("/src", "", Filter{
			Only: map[string]struct{}{
				"keep.txt": {},
			},
		})
		require.NoError(t, err)

		err = (&Copier{}).copyEntry(context.Background(), &source{}, matcher, sourceEntry{
			Rel:      "gone.txt",
			ViewPath: "/src/gone.txt",
			RealPath: "/src/gone.txt",
			StatErr:  missingErr,
		}, "/dst/gone.txt", CopyOptions{}, matchState{}, nil, resolvedParent{})
		require.NoError(t, err)
	})

	t.Run("included", func(t *testing.T) {
		matcher, err := newMatcher("/src", "", Filter{
			Only: map[string]struct{}{
				"gone.txt": {},
			},
		})
		require.NoError(t, err)

		err = (&Copier{}).copyEntry(context.Background(), &source{}, matcher, sourceEntry{
			Rel:      "gone.txt",
			ViewPath: "/src/gone.txt",
			RealPath: "/src/gone.txt",
			StatErr:  missingErr,
		}, "/dst/gone.txt", CopyOptions{}, matchState{}, nil, resolvedParent{})
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	// A plain directory's listing leaves a non-directory's stat until the
	// filter keeps it: a path gone, or one that can't be stat'ed, fails the
	// copy only if the filter keeps it.
	dir := t.TempDir()
	tooLong := filepath.Join(dir, strings.Repeat("x", 300))
	for _, tc := range []struct {
		name    string
		path    string
		wantErr error
	}{
		{"missing", filepath.Join(dir, "gone.txt"), os.ErrNotExist},
		{"unstatable", tooLong, syscall.ENAMETOOLONG},
	} {
		ent := sourceEntry{
			Rel:      filepath.Base(tc.path),
			ViewPath: tc.path,
			RealPath: tc.path,
			unstated: true,
		}
		t.Run(tc.name+" unstated excluded", func(t *testing.T) {
			matcher, err := newMatcher(dir, "", Filter{Only: map[string]struct{}{"keep.txt": {}}})
			require.NoError(t, err)
			err = (&Copier{}).copyEntry(context.Background(), &source{}, matcher, ent, "/dst/x", CopyOptions{}, matchState{}, nil, resolvedParent{})
			require.NoError(t, err)
		})
		t.Run(tc.name+" unstated included", func(t *testing.T) {
			matcher, err := newMatcher(dir, "", Filter{Only: map[string]struct{}{ent.Rel: {}}})
			require.NoError(t, err)
			err = (&Copier{}).copyEntry(context.Background(), &source{}, matcher, ent, "/dst/x", CopyOptions{}, matchState{}, nil, resolvedParent{})
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestCopyDirectoryFollowsOverlayDestSymlinkDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "usr", "lib64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "usr", "lib64", "libfoo.so"), []byte("foo"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(viewRoot, "usr", "lib"), 0o755))
	require.NoError(t, os.Symlink("lib", filepath.Join(viewRoot, "usr", "lib64")))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))

	copier, err := NewCopier(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/", CopyOptions{
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(upperRoot, "usr", "lib", "libfoo.so"))
	require.NoError(t, err)
	require.Equal(t, "foo", string(got))
	_, err = os.Lstat(filepath.Join(upperRoot, "usr", "lib64"))
	require.True(t, os.IsNotExist(err))
	link, err := os.Readlink(filepath.Join(viewRoot, "usr", "lib64"))
	require.NoError(t, err)
	require.Equal(t, "lib", link)
}

func TestMkdirReplaceExistingOverlayLowerFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.Mkdir(viewRoot, 0o755))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "node"), []byte("old"), 0o644))

	copier, err := NewCopier(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot, "userxattr"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Mkdir(context.Background(), "/node", CopyOptions{
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(upperRoot, "node"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	requireOpaqueDir(t, filepath.Join(upperRoot, "node"))
}

func TestMkdirReplaceExistingHiddenUpperPath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.Mkdir(viewRoot, 0o755))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upperRoot, "node"), []byte("hidden"), 0o644))

	copier, err := NewCopier(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot, "userxattr"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Mkdir(context.Background(), "/node", CopyOptions{
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(upperRoot, "node"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	requireOpaqueDir(t, filepath.Join(upperRoot, "node"))
}

func TestRemoveForReplaceDirectoryOverOverlayLowerFileMarksOpaque(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "node"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "node", "new.txt"), []byte("new"), 0o644))
	require.NoError(t, os.Mkdir(viewRoot, 0o755))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "node"), []byte("old"), 0o644))

	dst, err := newDestination(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot, "userxattr"},
		},
	})
	require.NoError(t, err)

	srcInfo, err := os.Stat(filepath.Join(srcRoot, "node"))
	require.NoError(t, err)

	realPath, err := dst.removeForReplace("/node", resolvedParent{}, srcInfo, CopyOptions{
		ReplaceExisting: true,
	})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(upperRoot, "node"), realPath)

	info, err := os.Stat(filepath.Join(upperRoot, "node"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	requireOpaqueDir(t, filepath.Join(upperRoot, "node"))
}

func TestCopyDirectoryReplaceExistingOverlayLowerFileMarksOpaque(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "node"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "node", "new.txt"), []byte("new"), 0o644))
	require.NoError(t, os.Mkdir(viewRoot, 0o755))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(viewRoot, "node"), []byte("old"), 0o644))

	copier, err := NewCopier(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot, "userxattr"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/node", "/node", CopyOptions{
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(upperRoot, "node", "new.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	requireOpaqueDir(t, filepath.Join(upperRoot, "node"))
}

func requireOpaqueDir(t *testing.T, path string) {
	t.Helper()

	val, err := sysx.LGetxattr(path, "user.overlay.opaque")
	require.NoError(t, err)
	require.Equal(t, []byte{'y'}, val)
}

// TestMaterializeDeepOverlayAncestors covers materializing several levels of
// pre-existing view directories into an empty upper in one step. Ancestors are
// resolved once and then created parent-first; creating them in any other
// order fails because the parent does not exist yet.
func TestMaterializeDeepOverlayAncestors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	viewRoot := filepath.Join(root, "view")
	upperRoot := filepath.Join(root, "upper")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "leaf.txt"), []byte("leaf"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(viewRoot, "a", "b", "c", "d"), 0o755))
	require.NoError(t, os.Mkdir(upperRoot, 0o755))

	copier, err := NewCopier(Mount{
		Root: viewRoot,
		Mount: &mount.Mount{
			Type:    "overlay",
			Options: []string{"upperdir=" + upperRoot},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, copier.Close())
	})

	err = copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/a/b/c/d", CopyOptions{
		CopyDirContents: true,
		ReplaceExisting: true,
	})
	require.NoError(t, err)

	for _, dir := range []string{"a", "a/b", "a/b/c", "a/b/c/d"} {
		info, err := os.Lstat(filepath.Join(upperRoot, dir))
		require.NoErrorf(t, err, "ancestor %q was not materialized", dir)
		require.True(t, info.IsDir())
	}
	got, err := os.ReadFile(filepath.Join(upperRoot, "a", "b", "c", "d", "leaf.txt"))
	require.NoError(t, err)
	require.Equal(t, "leaf", string(got))
}

func TestForgetSourceLinksBetweenCopies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "A"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "B"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "A", "a"), []byte("A"), 0o644))
	require.NoError(t, os.Link(filepath.Join(srcRoot, "A", "a"), filepath.Join(srcRoot, "A", "b")))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "B", "a"), []byte("B"), 0o644))

	mode := os.FileMode(0o640)
	for _, tc := range []struct {
		name   string
		copies [][2]string
		opts   CopyOptions
		want   map[string]string
	}{
		{
			// The second copy replaces the destination the first linked.
			name:   "same file twice",
			copies: [][2]string{{"/A/a", "/a"}, {"/A/a", "/a"}},
			opts:   CopyOptions{ReplaceExisting: true},
			want:   map[string]string{"a": "A"},
		},
		{
			// A/b is A/a's inode, but /a holds B/a's content by then.
			name:   "replaced link",
			copies: [][2]string{{"/A/a", "/a"}, {"/B/a", "/a"}, {"/A/b", "/b"}},
			opts:   CopyOptions{ReplaceExisting: true, Mode: &mode},
			want:   map[string]string{"a": "B", "b": "A"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dstRoot := filepath.Join(root, strings.ReplaceAll(tc.name, " ", "-"))
			require.NoError(t, os.Mkdir(dstRoot, 0o755))
			copier, err := NewCopier(Mount{Root: dstRoot})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, copier.Close())
			})
			for _, cp := range tc.copies {
				copier.ForgetSourceLinks()
				require.NoError(t, copier.CopyFile(context.Background(), Mount{Root: srcRoot}, cp[0], cp[1], tc.opts))
			}
			for name, want := range tc.want {
				got, err := os.ReadFile(filepath.Join(dstRoot, name))
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
		})
	}
}

// filterTestTree is a source tree for the include-filter tests. Directories
// end in a slash.
var filterTestTree = []string{
	"a/",
	"a/b/",
	"a/b/keep.txt",
	"a/b/other.go",
	"a/b/c/",
	"a/b/c/deep.txt",
	"a/skip.txt",
	"a/sibling/",
	"a/sibling/x/",
	"a/sibling/x/y.txt",
	"ab/",
	"ab/z.txt",
	"top.txt",
	"other/",
	"other/b/",
	"other/b/keep.txt",
}

func writeFilterTestTree(t *testing.T, root string) {
	t.Helper()
	for _, p := range filterTestTree {
		path := filepath.Join(root, p)
		if strings.HasSuffix(p, "/") {
			require.NoError(t, os.MkdirAll(path, 0o755))
			continue
		}
		require.NoError(t, os.WriteFile(path, []byte(p), 0o644))
	}
}

// filteredCopy copies srcRoot into a new destination with the given filter.
// It returns the copied paths, directories ending in a slash, and the source
// directories the copy read. If noPrune is set, the copy walks the whole tree,
// as it did before the filters pruned directories.
func filteredCopy(t *testing.T, srcRoot string, filter Filter, noPrune bool) (copied []string, read []string) {
	t.Helper()

	dstRoot := t.TempDir()
	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)

	src, err := copier.sourceForCopy(Mount{Root: srcRoot})
	require.NoError(t, err)
	src.onReadDir = func(rel string) {
		read = append(read, rel)
	}
	m, err := newMatcher(srcRoot, "", filter)
	require.NoError(t, err)
	if noPrune {
		m.onlyPrefixIncludes = false
		// As if a last "!" exclude pattern could match anywhere.
		m.reincludes = []reinclude{{index: math.MaxInt}}
		m.excludedTrees = nil
	}
	require.NoError(t, copier.copy(context.Background(), src, m, "/", "/out", CopyOptions{
		Filter:          filter,
		CopyDirContents: true,
		ReplaceExisting: true,
	}))
	require.NoError(t, copier.Close())

	outRoot := filepath.Join(dstRoot, "out")
	require.NoError(t, filepath.WalkDir(outRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(outRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			rel += "/"
		}
		copied = append(copied, rel)
		return nil
	}))
	return copied, read
}

func TestCopyDirectoryIncludeSkipsNonMatchingDirs(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	writeFilterTestTree(t, srcRoot)

	copied, read := filteredCopy(t, srcRoot, Filter{
		Include: []string{"a/b/keep.txt"},
	}, false)
	require.Equal(t, []string{"a/", "a/b/", "a/b/keep.txt"}, copied)
	// Only the root and the directories on the way to the include pattern are
	// read. The non-matching siblings a/b/c, a/sibling, ab and other are not.
	require.ElementsMatch(t, []string{"", "a", "a/b"}, read)

	copied, read = filteredCopy(t, srcRoot, Filter{
		Include: []string{"a/b/*"},
	}, false)
	require.Equal(t, []string{"a/", "a/b/", "a/b/c/", "a/b/c/deep.txt", "a/b/keep.txt", "a/b/other.go"}, copied)
	require.ElementsMatch(t, []string{"", "a", "a/b", "a/b/c"}, read)
}

func TestCopyDirectoryIncludePruningKeepsCopiedPaths(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	writeFilterTestTree(t, srcRoot)

	for _, tc := range []struct {
		name   string
		filter Filter
		// prunes is whether the copy walks fewer directories than the full tree.
		prunes bool
	}{
		{name: "literal file", filter: Filter{Include: []string{"a/b/keep.txt"}}, prunes: true},
		{name: "literal dir", filter: Filter{Include: []string{"a/b"}}, prunes: true},
		{name: "trailing star", filter: Filter{Include: []string{"a/b/*"}}, prunes: true},
		{name: "trailing double star", filter: Filter{Include: []string{"a/**"}}, prunes: true},
		{name: "dir name prefix of sibling", filter: Filter{Include: []string{"a"}}, prunes: true},
		{name: "several literals", filter: Filter{Include: []string{"top.txt", "other/b"}}, prunes: true},
		{name: "literal with exclude", filter: Filter{Include: []string{"a"}, Exclude: []string{"a/b/c"}}, prunes: true},
		{name: "literal with negation", filter: Filter{Include: []string{"a", "!a/b"}}, prunes: true},
		{name: "negation of a sibling", filter: Filter{Include: []string{"a/b/keep.txt", "!other"}}, prunes: true},
		{name: "leading dot slash", filter: Filter{Include: []string{"./a/b/keep.txt"}}, prunes: true},
		{name: "leading slash", filter: Filter{Include: []string{"/a/b/keep.txt"}}, prunes: true},
		{name: "wildcard in dir", filter: Filter{Include: []string{"*/b/keep.txt"}}},
		{name: "wildcard in name", filter: Filter{Include: []string{"a/b/*.go"}}},
		{name: "question mark", filter: Filter{Include: []string{"a/?/keep.txt"}}},
		{name: "character class", filter: Filter{Include: []string{"[ao]*/b"}}},
		{name: "wildcard dir then trailing double star", filter: Filter{Include: []string{"a/*/**"}}},
		{name: "trailing double star then star", filter: Filter{Include: []string{"a/**/*"}}},
		{name: "double star in middle", filter: Filter{Include: []string{"a/**/deep.txt"}}},
		{name: "leading double star", filter: Filter{Include: []string{"**/keep.txt"}}},
		{name: "double star only", filter: Filter{Include: []string{"**"}}},
		{name: "wildcard mixed with literal", filter: Filter{Include: []string{"top.txt", "*/x"}}},
		{name: "wildcard with negation", filter: Filter{Include: []string{"**/*.txt", "!a/sibling"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want, fullRead := filteredCopy(t, srcRoot, tc.filter, true)
			got, read := filteredCopy(t, srcRoot, tc.filter, false)
			require.Equal(t, want, got)
			if tc.prunes {
				require.Less(t, len(read), len(fullRead))
			} else {
				require.ElementsMatch(t, fullRead, read)
			}
		})
	}
}

func TestCopyDirContentsRootMetadata(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	selected := filepath.Join(srcRoot, "selected")
	require.NoError(t, os.MkdirAll(selected, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(selected, "file.txt"), []byte("hello"), 0o644))
	require.NoError(t, os.Chmod(selected, 0o750))
	require.NoError(t, sysx.LSetxattr(selected, "user.root", []byte("selected"), 0))
	if os.Geteuid() == 0 {
		require.NoError(t, os.Chown(selected, 1234, 2345))
	}
	stamp := time.Unix(1600000000, 123456789)
	require.NoError(t, os.Chtimes(selected, stamp, stamp))
	want, err := os.Stat(selected)
	require.NoError(t, err)

	for _, keep := range []bool{false, true} {
		dstRoot := filepath.Join(root, fmt.Sprintf("dst-%t", keep))
		require.NoError(t, os.Mkdir(dstRoot, 0o755))
		copier, err := NewCopier(Mount{Root: dstRoot})
		require.NoError(t, err)
		require.NoError(t, copier.Copy(context.Background(), Mount{Root: srcRoot}, "/selected", "/", CopyOptions{
			CopyDirContents:  true,
			CopyRootMetadata: keep,
		}))
		require.NoError(t, copier.Close())

		got, err := os.Stat(dstRoot)
		require.NoError(t, err)
		if !keep {
			require.Equal(t, os.FileMode(0o755), got.Mode().Perm())
			continue
		}
		require.Equal(t, want.Mode(), got.Mode())
		wantStat, gotStat := want.Sys().(*syscall.Stat_t), got.Sys().(*syscall.Stat_t)
		require.Equal(t, wantStat.Uid, gotStat.Uid)
		require.Equal(t, wantStat.Gid, gotStat.Gid)
		require.True(t, got.ModTime().Equal(stamp), "mtime %s", got.ModTime())
		value, err := sysx.LGetxattr(dstRoot, "user.root")
		require.NoError(t, err)
		require.Equal(t, "selected", string(value))
	}
}

// A file's second name is linked to its first, which is the source's own inode.
// Applying metadata to that inode again would change the source: a chown clears
// the file's capabilities.
func TestCopyHardlinkedFileKeepsCapability(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("setting a file capability needs root")
	}

	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	require.NoError(t, os.Mkdir(srcRoot, 0o755))
	require.NoError(t, os.Mkdir(dstRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "a"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Link(filepath.Join(srcRoot, "a"), filepath.Join(srcRoot, "b")))
	// VFS_CAP_REVISION_2 with the effective flag, permitting CAP_NET_BIND_SERVICE.
	capability := []byte{1, 0, 0, 2, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	require.NoError(t, sysx.LSetxattr(filepath.Join(srcRoot, "a"), "security.capability", capability, 0))

	copier, err := NewCopier(Mount{Root: dstRoot})
	require.NoError(t, err)
	require.NoError(t, copier.Copy(context.Background(), Mount{Root: srcRoot}, "/", "/", CopyOptions{CopyDirContents: true}))
	require.NoError(t, copier.Close())

	for _, file := range []string{
		filepath.Join(srcRoot, "a"),
		filepath.Join(dstRoot, "a"),
		filepath.Join(dstRoot, "b"),
	} {
		got, err := sysx.LGetxattr(file, "security.capability")
		require.NoError(t, err, file)
		require.Equal(t, capability, got, file)
	}
}

func TestCopyDirectoryExcludeSkipsRejectedDirs(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	writeFilterTestTree(t, srcRoot)

	copied, read := filteredCopy(t, srcRoot, Filter{Exclude: []string{"a/b", "other"}}, false)
	require.Equal(t, []string{"a/", "a/sibling/", "a/sibling/x/", "a/sibling/x/y.txt", "a/skip.txt", "ab/", "ab/z.txt", "top.txt"}, copied)
	require.ElementsMatch(t, []string{"", "a", "a/sibling", "a/sibling/x", "ab"}, read)

	// Excluded directories on the way to what a "!" pattern re-includes are
	// still read, and no others.
	copied, read = filteredCopy(t, srcRoot, Filter{Exclude: []string{"**", "!a/b/c/deep.txt"}}, false)
	require.Equal(t, []string{"a/", "a/b/", "a/b/c/", "a/b/c/deep.txt"}, copied)
	require.ElementsMatch(t, []string{"", "a", "a/b", "a/b/c"}, read)

	// "a/**" rejects what a holds, not a itself, which is copied unread.
	copied, read = filteredCopy(t, srcRoot, Filter{Exclude: []string{"a/**"}}, false)
	require.Equal(t, []string{"a/", "ab/", "ab/z.txt", "other/", "other/b/", "other/b/keep.txt", "top.txt"}, copied)
	require.ElementsMatch(t, []string{"", "ab", "other", "other/b"}, read)
}

func TestCopyDirectoryExcludeKeepsNewlineNames(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot, "x", "foo"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "x", "foo", "n\nl"), nil, 0o644))

	// A wildcard makes the pattern a regexp, whose "." matches no newline, so
	// "*/foo/**" does not reject this file, and "x/foo/**" does.
	copied, _ := filteredCopy(t, srcRoot, Filter{Exclude: []string{"*/foo/**"}}, false)
	require.Equal(t, []string{"x/", "x/foo/", "x/foo/n\nl"}, copied)

	copied, read := filteredCopy(t, srcRoot, Filter{Exclude: []string{"x/foo/**"}}, false)
	require.Equal(t, []string{"x/", "x/foo/"}, copied)
	require.ElementsMatch(t, []string{"", "x"}, read)
}

func TestCopyDirectoryExcludeKeepsNonUTF8Names(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(srcRoot, "\xff"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcRoot, "\xff", "file.txt"), nil, 0o644))

	// A regexp's U+FFFD matches a byte that isn't UTF-8.
	copied, _ := filteredCopy(t, srcRoot, Filter{Exclude: []string{"*", "!\ufffd/fil?.txt"}}, false)
	require.Equal(t, []string{"\xff/", "\xff/file.txt"}, copied)

	// With one "*" as its only wildcard, the U+FFFD is compared as it is.
	copied, _ = filteredCopy(t, srcRoot, Filter{Exclude: []string{"*", "!\ufffd/*.txt"}}, false)
	require.Empty(t, copied)
}

// A pattern whose only wildcard is one "*" or "**/*" matches its other
// characters as they are, though a regexp would read some of them another way.
func TestCopyDirectoryExcludeMatchesOneStarPatternsLiterally(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	for _, dir := range []string{"a", "a{1}", "a|b", "\ufeffa"} {
		require.NoError(t, os.Mkdir(filepath.Join(srcRoot, dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(srcRoot, dir, "f.txt"), nil, 0o644))
	}
	all := []string{"a/", "a/f.txt", "a{1}/", "a{1}/f.txt", "a|b/", "a|b/f.txt", "\ufeffa/", "\ufeffa/f.txt"}

	for _, tc := range []struct {
		pattern  string
		excluded string
	}{
		{pattern: "a{1}/*.txt", excluded: "a{1}/f.txt"},
		{pattern: "a{1}/**/*.txt", excluded: "a{1}/f.txt"},
		{pattern: "a|b/*", excluded: "a|b/f.txt"},
		{pattern: "\ufeffa/*.txt", excluded: "\ufeffa/f.txt"},
	} {
		want := slices.DeleteFunc(slices.Clone(all), func(path string) bool { return path == tc.excluded })
		copied, _ := filteredCopy(t, srcRoot, Filter{Exclude: []string{tc.pattern}}, false)
		require.Equal(t, want, copied, tc.pattern)
	}
}

func TestCopyDirectoryExcludePruningKeepsCopiedPaths(t *testing.T) {
	t.Parallel()

	srcRoot := t.TempDir()
	writeFilterTestTree(t, srcRoot)

	exclude := func(patterns ...string) Filter { return Filter{Exclude: patterns} }
	for _, tc := range []struct {
		name   string
		filter Filter
		// prunes is whether the copy walks fewer directories than the full tree.
		prunes bool
	}{
		{name: "dir", filter: exclude("a/b"), prunes: true},
		{name: "name prefix of sibling", filter: exclude("a"), prunes: true},
		{name: "trailing double star", filter: exclude("a/b/**"), prunes: true},
		{name: "trailing double star at the top", filter: exclude("a/**"), prunes: true},
		{name: "several trailing double stars", filter: exclude("a/b/**", "other/**", "top.txt/**"), prunes: true},
		{name: "trailing star", filter: exclude("a/*"), prunes: true},
		{name: "star at root", filter: exclude("*"), prunes: true},
		{name: "double star at root", filter: exclude("**"), prunes: true},
		{name: "rooted double star", filter: exclude("/**")},
		{name: "trailing slash", filter: exclude("a/b/"), prunes: true},
		{name: "leading dot slash", filter: exclude("./a/b"), prunes: true},
		{name: "leading slash", filter: exclude("/a")},
		{name: "dot dot", filter: exclude("other/../a"), prunes: true},
		{name: "wildcard dir", filter: exclude("*/b"), prunes: true},
		{name: "wildcard dir then double star", filter: exclude("*/b/**"), prunes: true},
		{name: "leading double star", filter: exclude("**/b"), prunes: true},
		{name: "question mark", filter: exclude("?/b"), prunes: true},
		{name: "character class", filter: exclude("[ao]*/b"), prunes: true},

		{name: "negation alone", filter: exclude("!a")},
		{name: "negation before the exclude", filter: exclude("!a/b/c/deep.txt", "a"), prunes: true},
		{name: "negation after the exclude", filter: exclude("a", "!a/b/c/deep.txt"), prunes: true},
		{name: "negated dir", filter: exclude("a", "!a/b"), prunes: true},
		{name: "negated by its own name", filter: exclude("**", "a/**", "!a"), prunes: true},
		{name: "negation under a double star", filter: exclude("a/**", "!a/b/keep.txt"), prunes: true},
		{name: "negation elsewhere", filter: exclude("a", "!other/b/keep.txt"), prunes: true},
		{name: "wildcard negation anywhere", filter: exclude("a", "!**/*.txt")},
		{name: "wildcard negation under a dir", filter: exclude("a", "ab", "!a/*/keep.txt"), prunes: true},
		{name: "wildcard negation dir", filter: exclude("*", "!*/b"), prunes: false},
		{name: "negation with leading dot slash", filter: exclude("a", "!./a/b/keep.txt")},
		// Each of these "!" patterns matches paths its spelling doesn't start with.
		{name: "negation with a byte order mark", filter: exclude("a", "!\ufeffa/*.tx?")},
		{name: "negation with an alternation", filter: exclude("other", "!x/*|b/keep.txt")},
		{name: "negation with a repetition", filter: exclude("a", "!a{1}/*.tx?")},
		{name: "literal negation with braces", filter: exclude("a", "!x{1}|y"), prunes: true},
		// With one "*" their text matches as it is, but the copy still walks a.
		{name: "one star negation with a byte order mark", filter: exclude("a", "!\ufeffa/*.txt")},
		{name: "one star negation with a repetition", filter: exclude("a", "!a{1}/*.txt")},
		{name: "junk in a negated dir", filter: exclude("*", "!a", "**/c"), prunes: true},
		{name: "negation before a later exclude", filter: exclude("**", "!**/*.txt", "a/b"), prunes: true},
		{name: "wildcard negation before the exclude", filter: exclude("!**/*.txt", "a"), prunes: true},
		{name: "wildcard negation before a trailing double star", filter: exclude("!**/*.txt", "a/**"), prunes: true},

		{name: "include and exclude", filter: Filter{Include: []string{"a"}, Exclude: []string{"a/b"}}, prunes: true},
		{name: "include in an excluded dir", filter: Filter{Include: []string{"a/b/keep.txt"}, Exclude: []string{"a/b"}}, prunes: true},
		{name: "wildcard include and exclude", filter: Filter{Include: []string{"**/*.txt"}, Exclude: []string{"a", "other/**"}}, prunes: true},
		{name: "only and exclude", filter: Filter{Only: map[string]struct{}{"a/b/keep.txt": {}, "top.txt": {}}, Exclude: []string{"a/b"}}, prunes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want, fullRead := filteredCopy(t, srcRoot, tc.filter, true)
			got, read := filteredCopy(t, srcRoot, tc.filter, false)
			require.Equal(t, want, got)
			if tc.prunes {
				require.Less(t, len(read), len(fullRead))
			} else {
				require.ElementsMatch(t, fullRead, read)
			}
		})
	}
}
