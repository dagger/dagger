package layercopy

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
)

// cleanRel normalizes a path into a slash-relative form: it cleans the path
// and strips a leading separator so it can be used as a map key shared between
// the matcher, source, and destination implementations.
func cleanRel(p string) string {
	p = filepath.Clean(p)
	if p == "." || p == string(filepath.Separator) {
		return ""
	}
	return strings.TrimPrefix(p, string(filepath.Separator))
}

type Mount struct {
	Root  string
	Mount *mount.Mount
	// Boundary, if set, is a directory in the mount, with its symlinks
	// resolved, that paths in it stay within: see BoundedRootPath.
	Boundary string
}

type sourceCacheKey struct {
	root  string
	mount *mount.Mount
}

type sourceCache struct {
	// ancestorMinLayers maps an ancestor path to the lowest visible layer after
	// applying every visibility bound from the source root through that path.
	ancestorMinLayers map[string]int
}

type Ownership struct {
	UID int
	GID int
}

type XAttrErrorHandler func(dst, src, xattrKey string, err error) error

type Filter struct {
	Only      map[string]struct{}
	Include   []string
	Exclude   []string
	Gitignore bool
}

type CopyOptions struct {
	Filter            Filter
	Chown             *Ownership
	Mode              *os.FileMode
	XAttrErrorHandler XAttrErrorHandler
	DisableXAttrs     bool
	CopyDirContents   bool
	ReplaceExisting   bool
	DestPathHintIsDir bool

	// CopyRootMetadata, with CopyDirContents, also gives the destination
	// directory the source directory's own mode, ownership, xattrs and times.
	CopyRootMetadata bool

	// DisableHardlinks disables all hardlink creation, including hardlink
	// preservation between entries created by this copy.
	DisableHardlinks bool

	// DisableSourceHardlinks disables hardlinking from source paths into the
	// destination while still preserving hardlinks within this copy.
	DisableSourceHardlinks bool
}

type Copier struct {
	dest         *destination
	sourceCaches map[sourceCacheKey]*sourceCache
	lowerHides   map[string]bool

	// afterLayerResolve, if set, is called once CopyFileFromLayer has resolved
	// a file, before it links it. Tests use it to take the file away there.
	afterLayerResolve func(realPath string)
}

// SelectionOptions controls access to a directory selection's source.
type SelectionOptions struct {
	Source SelectionSource
}

// SelectionSource supplies pinned entries from a logical filesystem. Open
// must confine access and return an O_PATH descriptor without following the
// final link. A held parent permits a one-component child open. Children
// adds mountpoints to names read from the pinned directory.
type SelectionSource interface {
	Open(name string, parent *os.Root) (*os.File, error)
	Children(name string, names []string) ([]string, error)
}
