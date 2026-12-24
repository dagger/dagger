package changereason

import (
	"slices"
	"strings"
)

// Module is a module as far as its source directories are read from it.
type Module struct {
	Name   string
	Source *ModuleSource
	// Dependencies are the modules it depends on.
	Dependencies []Module
}

// ModuleSource is where a module is.
type ModuleSource struct {
	Kind              string
	SourceRootSubpath string
	SourceSubpath     string
	OriginalSubpath   string
}

// SourceDirs lists the directories of the module and of those it depends on:
// the directory its config is in, and the one its source is in, which can be
// below it. A module read from a directory, as the sides of a change are, has
// only the directory its config is in, and a source directory only when it has
// an SDK: a module with an entrypoint has none.
//
// A module of the workspace has no Git source on the sides that are read: the
// sides of a change that reads Git are copies of a tree with no URL, and so are
// the copies of --changed on a workspace given by a URL. The copies of --changed
// on a local workspace are of the workspace itself. A Git source is a module
// from another repository, whose paths are not in the workspace and are not
// listed.
func (m Module) SourceDirs() []string {
	var dirs []string
	if m.Source != nil && !strings.HasPrefix(m.Source.Kind, "GIT") {
		for _, dir := range []string{m.Source.SourceRootSubpath, m.Source.OriginalSubpath, m.Source.SourceSubpath} {
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
	}
	for _, dep := range m.Dependencies {
		dirs = append(dirs, dep.SourceDirs()...)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}
