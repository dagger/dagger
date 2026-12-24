package changereason

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModuleSourceDirs(t *testing.T) {
	// As the engine reads them: a module read from a directory has its root,
	// and a source subpath when it has an SDK; a local one also has its
	// original subpath.
	dir := func(root, subpath string) *ModuleSource {
		return &ModuleSource{Kind: "DIR_SOURCE", SourceRootSubpath: root, SourceSubpath: subpath}
	}
	app := Module{
		Name:   "app",
		Source: dir("app", "app/src"),
		Dependencies: []Module{
			{Source: dir("libs/util", "libs/util")},
			// A module with an entrypoint has no SDK, and so no source subpath.
			{Source: dir("tools/entry", "")},
			{Source: &ModuleSource{Kind: "LOCAL_SOURCE", SourceRootSubpath: "libs/local", OriginalSubpath: "libs/local", SourceSubpath: "libs/local"}, Dependencies: []Module{{Source: dir("libs/deep", "libs/deep/src")}}},
			{Source: &ModuleSource{Kind: "GIT_SOURCE", SourceRootSubpath: "sdk/go", SourceSubpath: "sdk/go"}, Dependencies: []Module{{Source: dir("libs/under-git", "libs/under-git")}}},
			{},
		},
	}
	// The directory a module's config is in, which holds dagger.json, and the
	// one its source is in, which can be below it. A module from another
	// repository is not in the workspace, and neither are its directories.
	require.Equal(t, []string{"app", "app/src", "libs/deep", "libs/deep/src", "libs/local", "libs/under-git", "libs/util", "tools/entry"}, app.SourceDirs())
}
