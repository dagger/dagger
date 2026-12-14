package snapshots

import (
	"context"
	"os"
)

// implicitDir is a directory that a layer applied apart made for entries it
// has no header for, as the extraction made it: its owner, group and mode are
// what Lstat showed right after its mkdir. Applied onto its parent, the layer's
// extraction gives such a directory the attributes the layers below have for
// it, and what the kernel hands to what is made under it, and the directory
// made here, with nothing below, may differ from that. The commit of the layer
// compares the two: appliedApartMatches.
type implicitDir struct {
	// path is the directory's path in the layer, with a leading slash.
	path string
	// uid, gid and mode are the directory's, right after its mkdir.
	uid, gid uint32
	mode     os.FileMode
	// entries says the layer created an entry directly in the directory
	// after it made it, which sets the directory's mtime as it does when
	// the layer is applied onto its parent. A whiteout counts, an opaque
	// marker doesn't.
	entries bool
}

// implicitDirs collects the implicit directories of one layer's apply, one
// for each time the extraction made one, in that order: a directory the layer
// removes and an entry then makes again is there twice. It holds them once
// the extraction has succeeded: the apply returns before the collector is
// read.
type implicitDirs struct {
	dirs []implicitDir
}

type implicitDirsKey struct{}

// withImplicitDirs returns ctx with a collector for the layer applied under
// it: an applier that extracts in place fills it.
func withImplicitDirs(ctx context.Context) (context.Context, *implicitDirs) {
	c := &implicitDirs{}
	return context.WithValue(ctx, implicitDirsKey{}, c), c
}

// implicitDirsFrom returns ctx's collector, or nil when the apply under ctx
// has none to fill.
func implicitDirsFrom(ctx context.Context) *implicitDirs {
	c, _ := ctx.Value(implicitDirsKey{}).(*implicitDirs)
	return c
}
