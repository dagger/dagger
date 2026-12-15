package layercopy

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// PathTree is a directory tree known only from its paths, such as a Git tree
// whose files aren't on disk. It answers what a copy of the tree would select
// without reading any file.
type PathTree struct {
	// children lists each directory's entries, by the directory's path from
	// the tree's root ("" is the root).
	children map[string][]pathTreeEntry
	// dirs holds every directory, by its path from the tree's root.
	dirs map[string]struct{}
}

type pathTreeEntry struct {
	name  string
	isDir bool
}

// NewPathTree builds a tree from the slash-separated paths of everything in it
// that isn't a directory. Their parents are its directories. A path ending in a
// slash is a directory, which names one with nothing in it.
func NewPathTree(files []string) *PathTree {
	t := &PathTree{
		children: map[string][]pathTreeEntry{},
		dirs:     map[string]struct{}{"": {}},
	}
	for _, file := range files {
		if dir, ok := strings.CutSuffix(file, "/"); ok {
			t.add(dir, true)
			continue
		}
		t.add(file, false)
	}
	return t
}

func (t *PathTree) add(p string, isDir bool) {
	if isDir {
		if _, known := t.dirs[p]; known {
			return
		}
		t.dirs[p] = struct{}{}
	}
	parent := path.Dir(p)
	if parent == "." {
		parent = ""
	}
	t.children[parent] = append(t.children[parent], pathTreeEntry{name: path.Base(p), isDir: isDir})
	if parent != "" {
		t.add(parent, true)
	}
}

// IsDir reports whether rel, a slash-separated path from the tree's root, is
// one of its directories.
func (t *PathTree) IsDir(rel string) bool {
	_, ok := t.dirs[strings.TrimPrefix(path.Clean("/"+rel), "/")]
	return ok
}

// PathTreeEntry is an entry of one of a PathTree's directories.
type PathTreeEntry struct {
	Name  string
	IsDir bool
}

// Children returns the entries of the directory rel, sorted by name, as a walk
// of a directory on disk visits them.
func (t *PathTree) Children(rel string) []PathTreeEntry {
	entries := t.children[strings.TrimPrefix(path.Clean("/"+rel), "/")]
	out := make([]PathTreeEntry, len(entries))
	for i, entry := range entries {
		out[i] = PathTreeEntry{Name: entry.name, IsDir: entry.isDir}
	}
	slices.SortFunc(out, func(a, b PathTreeEntry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// SelectedFiles returns what a Copy of the directory root with this filter
// selects other than directories, as paths from the tree's root. It visits the
// tree as the copy does, with the copy's own matcher, so the two can't disagree
// on a pattern. A gitignore filter reads files, so it can't be answered here.
func (t *PathTree) SelectedFiles(root string, filter Filter) ([]string, error) {
	files, _, err := t.SelectedPaths(root, filter)
	return files, err
}

// SelectedPaths is SelectedFiles, also returning the directories the copy
// selects itself, which it writes even when it selects nothing in them.
func (t *PathTree) SelectedPaths(root string, filter Filter) (files, dirs []string, _ error) {
	if filter.Gitignore {
		return nil, nil, fmt.Errorf("path tree can't apply a gitignore filter")
	}
	m, err := newMatcher("", "", filter)
	if err != nil {
		return nil, nil, err
	}
	root = strings.TrimPrefix(path.Clean("/"+root), "/")
	var selected, selectedDirs []string
	var walk func(rel string, parent matchState) error
	walk = func(rel string, parent matchState) error {
		for _, entry := range t.children[path.Join(root, rel)] {
			childRel := path.Join(rel, entry.name)
			include, state, err := m.includePath(childRel, "", entry.isDir, parent)
			if err != nil {
				return err
			}
			if !entry.isDir {
				if include {
					selected = append(selected, path.Join(root, childRel))
				}
				continue
			}
			if include {
				selectedDirs = append(selectedDirs, path.Join(root, childRel))
			}
			if !m.shouldDescend(childRel, state) || !m.mayHoldIncluded(childRel, state) {
				continue
			}
			if err := walk(childRel, state); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", matchState{}); err != nil {
		return nil, nil, err
	}
	slices.Sort(selected)
	slices.Sort(selectedDirs)
	return selected, selectedDirs, nil
}
