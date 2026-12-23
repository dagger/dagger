package core

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/layercopy"
)

// gitSparseFilesField is the GitRepository field a read's own tree comes from.
const gitSparseFilesField = "__sparseFiles"

// GitSparseRead is a filtered read of a Git workspace that copies out of a tree
// of its own: directory().withDirectory("/", source, include, exclude), whose
// source is GitRepository.__sparseFiles or a directory of it. It is found in
// the read's call, so it is the same whether or not anything has read the read,
// on this engine or another.
type GitSparseRead struct {
	// Repo is the repository the tree is written from.
	Repo *dagql.ResultCallRef
	// Tree is the __sparseFiles result the read copies from.
	Tree *dagql.ResultCallRef
	// Dir is the directory of the tree the read copies, "" for its root.
	Dir string
	// Files and Dirs are what the tree holds (GitSparseReadFiles).
	Files, Dirs []string
	// Include and Exclude are the copy's filters.
	Include, Exclude []string
}

// GitSparseReadOfCall returns the read call makes, or nil if it makes none.
func GitSparseReadOfCall(ctx context.Context, call *dagql.ResultCall) (*GitSparseRead, error) {
	if call == nil || call.Field != "withDirectory" || call.Module != nil {
		return nil, nil
	}
	base, err := call.ReceiverCall(ctx)
	if err != nil {
		return nil, err
	}
	// The copy is into Query.directory, the empty directory.
	if base == nil || base.Field != "directory" || base.Receiver != nil || base.Module != nil || len(base.Args) > 0 {
		return nil, nil
	}
	read := &GitSparseRead{}
	source := gitSparseCopySource(call, read)
	if source == nil {
		return nil, nil
	}
	read.Tree = source
	tree, err := call.RefCall(ctx, source)
	if err != nil {
		return nil, err
	}
	if tree != nil && tree.Field == "directory" && tree.Module == nil {
		if len(tree.Args) != 1 || tree.Args[0].Name != "path" || tree.Args[0].Value == nil || tree.Args[0].Value.Kind != dagql.ResultCallLiteralKindString {
			return nil, nil
		}
		if dir := tree.Args[0].Value.StringValue; !SubdirectoryIsSelf(dir) {
			read.Dir = cleanReadPath(dir)
		}
		read.Tree = tree.Receiver
		tree, err = tree.ReceiverCall(ctx)
		if err != nil {
			return nil, err
		}
	}
	if tree == nil || tree.Field != gitSparseFilesField || tree.Module != nil || tree.Receiver == nil {
		return nil, nil
	}
	read.Repo = tree.Receiver
	read.Files, read.Dirs, err = gitSparseFilesCallArgs(tree)
	if err != nil {
		return nil, err
	}
	return read, nil
}

// gitSparseCopySource returns what call, a withDirectory, copies, and sets
// read's filters to the copy's. It returns nil unless call copies to the root
// and has no argument but its source and filters.
func gitSparseCopySource(call *dagql.ResultCall, read *GitSparseRead) (source *dagql.ResultCallRef) {
	for _, arg := range call.Args {
		var ok bool
		switch arg.Name {
		case "path":
			ok = arg.Value != nil && arg.Value.Kind == dagql.ResultCallLiteralKindString && arg.Value.StringValue == "/"
		case "source":
			ok = arg.Value != nil && arg.Value.Kind == dagql.ResultCallLiteralKindResultRef
			if ok {
				source = arg.Value.ResultRef
			}
		case "include":
			read.Include, ok = callStrings(arg.Value)
		case "exclude":
			read.Exclude, ok = callStrings(arg.Value)
		}
		if !ok {
			return nil
		}
	}
	return source
}

// gitSparseFilesCallArgs returns the arguments of a __sparseFiles call.
func gitSparseFilesCallArgs(call *dagql.ResultCall) (files, dirs []string, _ error) {
	for _, arg := range call.Args {
		var ok bool
		switch arg.Name {
		case "files":
			files, ok = callStrings(arg.Value)
		case "dirs":
			dirs, ok = callStrings(arg.Value)
		}
		if !ok {
			return nil, nil, fmt.Errorf("%s: bad argument %q", gitSparseFilesField, arg.Name)
		}
	}
	return files, dirs, nil
}

func callStrings(lit *dagql.ResultCallLiteral) ([]string, bool) {
	if lit == nil || lit.Kind != dagql.ResultCallLiteralKindList {
		return nil, false
	}
	values := make([]string, len(lit.ListItems))
	for i, item := range lit.ListItems {
		if item == nil || item.Kind != dagql.ResultCallLiteralKindString {
			return nil, false
		}
		values[i] = item.StringValue
	}
	return values, true
}

// entries returns each of the read's files by its path, from the tree's root,
// and its mode.
func (r *GitSparseRead) entries() (map[string]string, error) {
	entries := make(map[string]string, len(r.Files))
	for _, f := range r.Files {
		mode, rest, ok1 := strings.Cut(f, " ")
		_, p, ok2 := strings.Cut(rest, " ")
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("sparse read: bad entry %q", f)
		}
		entries[p] = mode
	}
	return entries, nil
}

// cleanReadPath returns p, a path of a read, as the selectors of a Directory
// take it: cleaned before any link is followed (ResolveInDir), "" for the read
// itself.
func cleanReadPath(p string) string {
	return strings.TrimPrefix(path.Clean("/"+p), "/")
}

// SubdirectoryIsSelf reports whether Directory.directory takes p for the
// directory itself, as it does any path cleanDotsAndSlashes leaves nothing of,
// such as ":". Other selectors take such a path literally.
func SubdirectoryIsSelf(p string) bool {
	return cleanDotsAndSlashes(p) == ""
}

// atOrUnder reports whether p is dir or below it.
func atOrUnder(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// Narrow returns what of the read's tree holds everything at and under p, a
// path of the read, that a copy of the read's tree gets there, or false if only
// the whole tree can answer for p or p takes all of it.
//
// The narrowed tree holds the entries at and under p with the .gitattributes
// files that apply to them, so it is what a read of p alone writes, and a
// commit that changes nothing there leaves it as it was. Only the whole tree
// answers for a path reached through a symlink, whose target may be anywhere,
// and for a tree whose root has the files a directory's user names are read
// from (etc/passwd and etc/group, or an etc that is a link).
func (r *GitSparseRead) Narrow(p string) (*GitSparseReadFiles, bool) {
	if cleanReadPath(p) == "" {
		return nil, false
	}
	full := path.Join(r.Dir, cleanReadPath(p))
	entries, err := r.entries()
	if err != nil {
		return nil, false
	}
	etc := path.Join(r.Dir, "etc")
	if entries[etc] == gitModeSymlink {
		return nil, false
	}
	if _, ok := entries[etc+"/passwd"]; ok {
		return nil, false
	}
	if _, ok := entries[etc+"/group"]; ok {
		return nil, false
	}
	// A symlink leads elsewhere, and a file on the way is an error the whole
	// tree reports.
	for at := full; at != "." && at != ""; at = path.Dir(at) {
		mode, ok := entries[at]
		if ok && (mode == gitModeSymlink || at != full) {
			return nil, false
		}
	}
	// Kept: what's at or under p, the attribute files of the directories on
	// the way to it, and those directories.
	ancestor := func(d string) bool { return atOrUnder(full, d) }
	narrowed := &GitSparseReadFiles{}
	for _, f := range r.Files {
		_, rest, _ := strings.Cut(f, " ")
		_, file, _ := strings.Cut(rest, " ")
		parent := path.Dir(file)
		if parent == "." {
			parent = ""
		}
		if atOrUnder(file, full) || (path.Base(file) == ".gitattributes" && ancestor(parent)) {
			narrowed.Files = append(narrowed.Files, f)
		}
	}
	for _, d := range r.Dirs {
		if atOrUnder(d, full) || ancestor(d) {
			narrowed.Dirs = append(narrowed.Dirs, d)
		}
	}
	if len(narrowed.Files) == len(r.Files) && len(narrowed.Dirs) == len(r.Dirs) {
		return nil, false
	}
	return narrowed, true
}

// Exists answers Directory.exists for p from the read's list, without its
// files, as the read's copy answers it. It's not answered for a path the list
// can't settle: one through a symlink, or through a file, which is an error.
func (r *GitSparseRead) Exists(p string, expected ExistsType) (exists, answered bool, _ error) {
	if p == "" {
		return false, true, nil
	}
	switch expected {
	case "", ExistsTypeDirectory, ExistsTypeRegular, ExistsTypeSymlink:
	default:
		return false, false, nil
	}
	rel := cleanReadPath(p)
	if rel == "" {
		return expected == "" || expected == ExistsTypeDirectory, true, nil
	}
	entries, err := r.entries()
	if err != nil {
		return false, false, err
	}
	paths := make([]string, 0, len(entries)+len(r.Dirs))
	for file := range entries {
		paths = append(paths, file)
	}
	for _, d := range r.Dirs {
		paths = append(paths, d+"/")
	}
	// The copy holds what its filters select and the directories above that.
	files, dirs, err := layercopy.NewPathTree(paths).SelectedPaths(r.Dir, layercopy.Filter{Include: r.Include, Exclude: r.Exclude})
	if err != nil {
		return false, false, err
	}
	held := map[string]bool{} // whether each path held is a directory
	hold := func(p string, isDir bool) {
		if isDir {
			held[p] = true
		} else if !held[p] {
			held[p] = false
		}
		for parent := path.Dir(p); parent != "." && parent != "/"; parent = path.Dir(parent) {
			held[parent] = true
		}
	}
	for _, f := range files {
		hold(f, false)
	}
	for _, d := range dirs {
		hold(d, true)
	}
	target := path.Join(r.Dir, rel)
	// Each path from the read's root to the target, which the list gives from
	// the tree's root.
	at := r.Dir
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		at = path.Join(at, part)
		isDir, ok := held[at]
		switch {
		case !ok:
			return false, true, nil
		case !isDir && entries[at] == gitModeSymlink:
			return false, false, nil
		case !isDir && i < len(parts)-1:
			return false, false, nil
		}
	}
	isDir := held[target]
	switch expected {
	case ExistsTypeDirectory:
		return isDir, true, nil
	case ExistsTypeRegular:
		return !isDir, true, nil
	case ExistsTypeSymlink:
		return false, true, nil
	default:
		return true, true, nil
	}
}
