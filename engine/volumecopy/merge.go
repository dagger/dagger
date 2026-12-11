package volumecopy

import (
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"
)

// MergeStats says what a merge added and what it left out.
type MergeStats struct {
	// Files, Dirs, Symlinks and Links count the entries added. A link counted
	// among the files is a hard link whose first path was not added, so that it
	// was added as a file with that path's contents.
	Files, Dirs, Symlinks, Links int
	// Skipped counts the entries of the other manifests that were left out: a
	// path the volume has, or beneath a directory the volume has a file or
	// link at.
	Skipped int
}

// Merge returns the manifest of base with the entries of each of others added
// whose paths base lacks, the earlier of the others first. It never replaces
// or removes an entry: a path that base has stays as base has it, the root
// too, and when an other has a directory where the merge has a file or link,
// nothing beneath that directory is added. A directory both have is entered, so
// that what only the other has beneath it is added.
//
// A hard link is added as a link if its first path was added from the same
// manifest, and otherwise as a file with that path's contents, since it can
// only be linked to a file of its own manifest.
//
// The result names the objects and packs of base, and those of the others that
// an added file needs. It shares what it does not change with its arguments,
// which it does not modify.
//
//nolint:gocyclo // one pass in path order that decides each added path, with the state its cases share
func Merge(base *Manifest, others ...*Manifest) (*Manifest, MergeStats) {
	var stats MergeStats
	m := &Manifest{
		Name:    base.Name,
		Objects: slices.Clone(base.Objects),
		Packs:   slices.Clone(base.Packs),
	}
	// The kind of each path of the merge, to tell what a path of another
	// manifest would join or hit.
	kinds := make(map[string]Kind, len(base.Entries))
	for i := range base.Entries {
		kinds[base.Entries[i].Path] = base.Entries[i].Kind
	}
	objects := make(map[digest.Digest]uint32, len(m.Objects))
	for i, o := range m.Objects {
		objects[o.Digest] = uint32(i)
	}
	type packKey struct {
		object    uint32
		off, size int64
	}
	packs := make(map[packKey]uint32, len(m.Packs))
	for i, p := range m.Packs {
		if _, ok := packs[packKey{p.Object, p.Off, p.Size}]; !ok {
			packs[packKey{p.Object, p.Off, p.Size}] = uint32(i)
		}
	}

	var added []Entry
	for _, other := range others {
		// Where a pack of this manifest is in the merge, once a file needs it.
		packAt := map[uint32]uint32{}
		remap := func(extents []Extent) []Extent {
			out := make([]Extent, len(extents))
			for i, x := range extents {
				at, ok := packAt[x.Pack]
				if !ok {
					p := other.Packs[x.Pack]
					oi, ok := objects[other.Objects[p.Object].Digest]
					if !ok {
						oi = uint32(len(m.Objects))
						m.Objects = append(m.Objects, other.Objects[p.Object])
						objects[other.Objects[p.Object].Digest] = oi
					}
					p.Object = oi
					at, ok = packs[packKey{oi, p.Off, p.Size}]
					if !ok {
						at = uint32(len(m.Packs))
						m.Packs = append(m.Packs, p)
						packs[packKey{oi, p.Off, p.Size}] = at
					}
					packAt[x.Pack] = at
				}
				out[i] = Extent{Pack: at, Off: x.Off, Len: x.Len}
			}
			return out
		}
		byPath := map[string]*Entry{}
		for i := range other.Entries {
			if other.Entries[i].Kind == KindFile {
				byPath[other.Entries[i].Path] = &other.Entries[i]
			}
		}
		// The directories of this manifest that the merge has something else
		// at, and so nothing beneath them can be added, and the paths that
		// were added from it.
		blocked := map[string]struct{}{}
		from := map[string]struct{}{}
		for i := range other.Entries {
			e := &other.Entries[i]
			if e.Path == "" {
				continue
			}
			if underAny(blocked, e.Path) {
				stats.Skipped++
				continue
			}
			if have, ok := kinds[e.Path]; ok {
				if e.Kind == KindDir && have == KindDir {
					continue
				}
				if e.Kind == KindDir {
					blocked[e.Path] = struct{}{}
				}
				stats.Skipped++
				continue
			}
			if kinds[parentPath(e.Path)] != KindDir {
				if e.Kind == KindDir {
					blocked[e.Path] = struct{}{}
				}
				stats.Skipped++
				continue
			}
			ne := *e
			switch e.Kind {
			case KindDir:
				stats.Dirs++
			case KindSymlink:
				stats.Symlinks++
			case KindFile:
				ne.Extents = remap(e.Extents)
				stats.Files++
			case KindHardlink:
				if _, ok := from[e.Target]; ok {
					stats.Links++
					break
				}
				first := byPath[e.Target]
				if first == nil {
					stats.Skipped++
					continue
				}
				// A link carries no extended attributes: they are the inode's,
				// and the first path has them.
				ne.Kind, ne.Target = KindFile, ""
				ne.Size, ne.Hash, ne.Extents, ne.Xattrs = first.Size, first.Hash, remap(first.Extents), first.Xattrs
				stats.Files++
			}
			added = append(added, ne)
			kinds[e.Path] = ne.Kind
			from[e.Path] = struct{}{}
		}
	}

	slices.SortFunc(added, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	m.Entries = make([]Entry, 0, len(base.Entries)+len(added))
	i, j := 0, 0
	for i < len(base.Entries) || j < len(added) {
		if j == len(added) || (i < len(base.Entries) && base.Entries[i].Path < added[j].Path) {
			m.Entries = append(m.Entries, base.Entries[i])
			i++
		} else {
			m.Entries = append(m.Entries, added[j])
			j++
		}
	}
	return m, stats
}

// parentPath is the directory a path is in, "" for the root's children.
func parentPath(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// underAny reports whether a directory of the set is an ancestor of p.
func underAny(dirs map[string]struct{}, p string) bool {
	if len(dirs) == 0 {
		return false
	}
	for i := strings.IndexByte(p, '/'); i >= 0; {
		if _, ok := dirs[p[:i]]; ok {
			return true
		}
		next := strings.IndexByte(p[i+1:], '/')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return false
}
