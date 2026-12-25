package core

// These tests cover Changeset values produced by comparing directories. They
// verify added, removed, and modified paths, patch/export output, merging, and
// use from generated module bindings.

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type ChangesetSuite struct{}

func TestChangeset(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ChangesetSuite{})
}

func (ChangesetSuite) TestChangeset(ctx context.Context, t *testctx.T) {
	t.Run("removedPaths basic", func(ctx context.Context, t *testctx.T) {
		// Create a directory with files
		c := connect(ctx, t)

		// Create initial directory with multiple files
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("dir/file2.txt", "content2").
			WithNewFile("removed.txt", "to be removed")

		// Create new directory without one of the files
		newDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("dir/file2.txt", "content2")

		changes := newDir.Changes(oldDir)

		removedPaths, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)

		require.Contains(t, removedPaths, "removed.txt")
		require.NotContains(t, removedPaths, "file1.txt")
		require.NotContains(t, removedPaths, "dir/file2.txt")
	})

	t.Run("removedPaths with directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with subdirectories and nested files
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep").
			WithNewFile("remove-dir/file.txt", "remove").
			WithNewFile("remove-dir/subdir/nested.txt", "nested").
			WithNewDirectory("empty-dir")

		// Create new directory without the subdirectories
		newDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep")

		changes := newDir.Changes(oldDir)

		removedPaths, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)

		// Should include the directories with trailing slash
		require.Contains(t, removedPaths, "remove-dir/")
		require.Contains(t, removedPaths, "empty-dir/")

		// Should NOT include individual files in the removed directory
		require.NotContains(t, removedPaths, "remove-dir/file.txt")
		require.NotContains(t, removedPaths, "remove-dir/subdir/")
		require.NotContains(t, removedPaths, "remove-dir/subdir/nested.txt")

		// Should not include files that weren't removed
		require.NotContains(t, removedPaths, "keep.txt")
	})

	t.Run("removedPaths mixed files and directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with mix of files and directories
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep").
			WithNewFile("remove-file.txt", "remove me").
			WithNewFile("remove-dir/file.txt", "in dir").
			WithNewFile("keep-dir/file.txt", "keep dir")

		// Create new directory keeping some files and directories
		newDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep").
			WithNewFile("keep-dir/file.txt", "keep dir")

		changes := newDir.Changes(oldDir)

		removedPaths, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)

		// Should include individual removed files
		require.Contains(t, removedPaths, "remove-file.txt")

		// Should include removed directory but not its contents
		require.Contains(t, removedPaths, "remove-dir/")
		require.NotContains(t, removedPaths, "remove-dir/file.txt")

		// Should not include kept items
		require.NotContains(t, removedPaths, "keep.txt")
		require.NotContains(t, removedPaths, "keep-dir/")
		require.NotContains(t, removedPaths, "keep-dir/file.txt")
	})

	t.Run("addedFiles basic", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with some files
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("existing.txt", "content1").
			WithNewFile("dir/existing2.txt", "content2")

		// Create new directory with additional files
		newDir := core.NewQuery(c).Directory().
			WithNewFile("existing.txt", "content1").
			WithNewFile("dir/existing2.txt", "content2").
			WithNewFile("added.txt", "new content").
			WithNewFile("dir/added2.txt", "new content2").
			WithNewFile("new-dir/added3.txt", "new content3")

		changes := newDir.Changes(oldDir)

		addedFiles, err := changes.AddedPaths(ctx)
		require.NoError(t, err)

		// Should include added files
		require.Contains(t, addedFiles, "added.txt")
		require.Contains(t, addedFiles, "dir/added2.txt")
		require.Contains(t, addedFiles, "new-dir/added3.txt")

		// Should not include existing files
		require.NotContains(t, addedFiles, "existing.txt")
		require.NotContains(t, addedFiles, "dir/existing2.txt")
	})

	t.Run("addedFiles excludes directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep").
			WithNewFile("old-dir/file.txt", "new")

		newDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep").
			WithNewFile("old-dir/new-file.txt", "new").
			WithNewFile("new-dir/file.txt", "new").
			WithNewDirectory("empty-dir")

		changes := newDir.Changes(oldDir)

		addedFiles, err := changes.AddedPaths(ctx)
		require.NoError(t, err)

		// Should include added files only
		require.Contains(t, addedFiles, "new-dir/file.txt")

		// Should only include NEW directories
		require.NotContains(t, addedFiles, "old-dir/")
		require.Contains(t, addedFiles, "new-dir/")
		require.Contains(t, addedFiles, "empty-dir/")

		// Should not include existing files
		require.NotContains(t, addedFiles, "keep.txt")
	})

	t.Run("modifiedPaths basic", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("unchanged.txt", "same content").
			WithNewFile("changed.txt", "original content").
			WithNewFile("dir/changed2.txt", "original content2").
			WithNewFile("will-be-removed.txt", "remove me")

		// Create new directory with changes
		newDir := core.NewQuery(c).Directory().
			WithNewFile("unchanged.txt", "same content").
			WithNewFile("changed.txt", "modified content").
			WithNewFile("dir/changed2.txt", "modified content2").
			WithNewFile("added.txt", "new file")

		changes := newDir.Changes(oldDir)

		modifiedPaths, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)

		// Should include changed files
		require.Contains(t, modifiedPaths, "changed.txt")
		require.Contains(t, modifiedPaths, "dir/changed2.txt")

		// Should not include unchanged files
		require.NotContains(t, modifiedPaths, "unchanged.txt")

		// Should not include added files
		require.NotContains(t, modifiedPaths, "added.txt")

		// Should not include removed files
		require.NotContains(t, modifiedPaths, "will-be-removed.txt")
	})

	t.Run("modifiedPaths with empty changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create identical directories
		dir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("dir/file2.txt", "content2")

		changes := dir.Changes(dir)

		modifiedPaths, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)

		// Should be empty when no changes
		require.Empty(t, modifiedPaths)
	})

	t.Run("modifiedPaths excludes directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithNewFile("dir/file.txt", "old content")

		newDir := core.NewQuery(c).Directory().
			WithNewFile("dir/file.txt", "new content").
			WithNewFile("dir/added.txt", "added content")

		changes := newDir.Changes(oldDir)

		modifiedPaths, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)

		// Should include changed files only
		require.Contains(t, modifiedPaths, "dir/file.txt")

		// Should NOT include directories or added files
		require.NotContains(t, modifiedPaths, "dir/")
		require.NotContains(t, modifiedPaths, "dir/added.txt")
	})

	t.Run("diffStats basic", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithNewFile("mod.txt", "one\nold\n").
			WithNewFile("remove.txt", "gone\n")

		newDir := core.NewQuery(c).Directory().
			WithNewFile("mod.txt", "one\nnew\n").
			WithNewFile("add.txt", "hello\n")

		var diffStats []struct {
			Path         string `json:"path"`
			OldPath      string `json:"oldPath"`
			Kind         string `json:"kind"`
			AddedLines   int    `json:"addedLines"`
			RemovedLines int    `json:"removedLines"`
		}
		err := core.NewQuery(c).QueryBuilder().
			Select("node").
			Arg("id", newDir.Changes(oldDir)).
			InlineFragment("Changeset").
			Select("diffStats").
			Bind(&diffStats).Execute(ctx)
		require.NoError(t, err)

		// Results are sorted by path.
		require.Len(t, diffStats, 3)
		require.Equal(t, "add.txt", diffStats[0].Path)
		require.Equal(t, "ADDED", diffStats[0].Kind)
		require.Equal(t, 1, diffStats[0].AddedLines)

		require.Equal(t, "mod.txt", diffStats[1].Path)
		require.Equal(t, "MODIFIED", diffStats[1].Kind)
		require.Equal(t, 1, diffStats[1].AddedLines)
		require.Equal(t, 1, diffStats[1].RemovedLines)

		require.Equal(t, "remove.txt", diffStats[2].Path)
		require.Equal(t, "REMOVED", diffStats[2].Kind)
		require.Equal(t, 1, diffStats[2].RemovedLines)
	})

	t.Run("diffStats rename includes oldPath", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithNewFile("old.txt", "same\ncontent\n")

		newDir := core.NewQuery(c).Directory().
			WithNewFile("new.txt", "same\ncontent\n")

		var diffStats []struct {
			Path         string `json:"path"`
			OldPath      string `json:"oldPath"`
			Kind         string `json:"kind"`
			AddedLines   int    `json:"addedLines"`
			RemovedLines int    `json:"removedLines"`
		}
		err := core.NewQuery(c).QueryBuilder().
			Select("node").
			Arg("id", newDir.Changes(oldDir)).
			InlineFragment("Changeset").
			Select("diffStats").
			Bind(&diffStats).Execute(ctx)
		require.NoError(t, err)

		require.Len(t, diffStats, 1)
		require.Equal(t, "new.txt", diffStats[0].Path)
		require.Equal(t, "old.txt", diffStats[0].OldPath)
		require.Equal(t, "RENAMED", diffStats[0].Kind)
	})

	t.Run("diffStats includes nested removed paths", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create a directory tree that will be entirely removed.
		// This tests whether DiffStats emits entries for every nested
		// file and subdirectory (current behavior via AllRemoved) or
		// only the top-level collapsed directory.
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "stay\n").
			WithNewFile("dir/file1.txt", "one\ntwo\n").
			WithNewFile("dir/file2.txt", "three\n").
			WithNewFile("dir/sub/deep.txt", "deep\n")

		newDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "stay\n")

		var diffStats []struct {
			Path         string `json:"path"`
			Kind         string `json:"kind"`
			AddedLines   int    `json:"addedLines"`
			RemovedLines int    `json:"removedLines"`
		}
		err := core.NewQuery(c).QueryBuilder().
			Select("node").
			Arg("id", newDir.Changes(oldDir)).
			InlineFragment("Changeset").
			Select("diffStats").
			Bind(&diffStats).Execute(ctx)
		require.NoError(t, err)

		// Collect returned paths for inspection.
		paths := make([]string, len(diffStats))
		for i, s := range diffStats {
			paths[i] = s.Path
		}

		// Current behavior: AllRemoved is uncollapsed, so DiffStats
		// returns entries for the parent dir, the nested subdir, AND
		// every removed file. This is intentional so that
		// patchpreview.foldRemovedDirs can fold them at the rendering
		// layer with summed line counts.
		require.Contains(t, paths, "dir/")
		require.Contains(t, paths, "dir/sub/")
		require.Contains(t, paths, "dir/file1.txt")
		require.Contains(t, paths, "dir/file2.txt")
		require.Contains(t, paths, "dir/sub/deep.txt")

		// All entries should be REMOVED.
		for _, s := range diffStats {
			if s.Path == "keep.txt" {
				continue
			}
			require.Equal(t, "REMOVED", s.Kind, "path %s should be REMOVED", s.Path)
		}

		// Verify line counts on the files (dirs have 0 lines).
		for _, s := range diffStats {
			switch s.Path {
			case "dir/file1.txt":
				require.Equal(t, 2, s.RemovedLines)
			case "dir/file2.txt":
				require.Equal(t, 1, s.RemovedLines)
			case "dir/sub/deep.txt":
				require.Equal(t, 1, s.RemovedLines)
			}
		}

		// By contrast, removedPaths (the public API) collapses nested
		// entries under the parent directory.
		removedPaths, err := newDir.Changes(oldDir).RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"dir/"}, removedPaths)
	})

	t.Run("layer basic", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("unchanged.txt", "same content").
			WithNewFile("changed.txt", "original content").
			WithNewFile("dir/changed2.txt", "original content2").
			WithNewFile("will-be-removed.txt", "remove me")

		// Create new directory with changes
		newDir := core.NewQuery(c).Directory().
			WithNewFile("unchanged.txt", "same content").
			WithNewFile("changed.txt", "modified content").
			WithNewFile("dir/changed2.txt", "modified content2").
			WithNewFile("added.txt", "new file")

		changes := newDir.Changes(oldDir)
		layer := changes.Layer()

		// Verify layer contains modified files
		entries, err := layer.Entries(ctx)
		require.NoError(t, err)

		require.Contains(t, entries, "changed.txt")
		require.Contains(t, entries, "dir/")
		require.Contains(t, entries, "added.txt")

		// Verify layer excludes unchanged and removed files
		require.NotContains(t, entries, "unchanged.txt")
		require.NotContains(t, entries, "will-be-removed.txt")

		// Verify file contents in layer
		changedContent, err := layer.File("changed.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified content", changedContent)

		addedContent, err := layer.File("added.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new file", addedContent)

		// Verify nested file in layer
		dirEntries, err := layer.Directory("dir").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, dirEntries, "changed2.txt")

		changed2Content, err := layer.File("dir/changed2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified content2", changed2Content)
	})

	t.Run("layer with only added files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with some files
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("existing.txt", "content1").
			WithNewFile("dir/existing2.txt", "content2")

		// Create new directory with additional files (no modifications)
		newDir := core.NewQuery(c).Directory().
			WithNewFile("existing.txt", "content1").
			WithNewFile("dir/existing2.txt", "content2").
			WithNewFile("added.txt", "new content").
			WithNewFile("dir/added2.txt", "new content2").
			WithNewFile("new-dir/added3.txt", "new content3")

		changes := newDir.Changes(oldDir)
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)

		// Should include added files
		require.Contains(t, entries, "added.txt")
		require.Contains(t, entries, "dir/")
		require.Contains(t, entries, "new-dir/")

		// Should not include existing files
		require.NotContains(t, entries, "existing.txt")

		// Verify added files have correct content
		addedContent, err := layer.File("added.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new content", addedContent)

		added2Content, err := layer.File("dir/added2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new content2", added2Content)

		added3Content, err := layer.File("new-dir/added3.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new content3", added3Content)
	})

	t.Run("layer excludes removed files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with files to be removed and modified
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("keep-and-change.txt", "original").
			WithNewFile("remove-me.txt", "will be removed").
			WithNewFile("remove-dir/file.txt", "in removed dir")

		// Create new directory without removed files but with changes
		newDir := core.NewQuery(c).Directory().
			WithNewFile("keep-and-change.txt", "modified").
			WithNewFile("new-file.txt", "newly added")

		changes := newDir.Changes(oldDir)
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)

		// Should include modified and added files
		require.Contains(t, entries, "keep-and-change.txt")
		require.Contains(t, entries, "new-file.txt")

		// Should NOT include removed files or directories
		require.NotContains(t, entries, "remove-me.txt")
		require.NotContains(t, entries, "remove-dir/")

		// Verify modified file has new content
		modifiedContent, err := layer.File("keep-and-change.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified", modifiedContent)
	})

	t.Run("layer with empty changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create identical directories
		dir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("dir/file2.txt", "content2")

		changes := dir.Changes(dir)
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)

		// Should be empty when no changes
		require.Empty(t, entries)
	})

	t.Run("layer with nested directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with nested structure
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("root.txt", "root content").
			WithNewFile("level1/file.txt", "level1 original").
			WithNewFile("level1/level2/file.txt", "level2 original").
			WithNewFile("level1/level2/level3/deep.txt", "deep original")

		// Create new directory with changes at various levels
		newDir := core.NewQuery(c).Directory().
			WithNewFile("root.txt", "root content").                       // unchanged
			WithNewFile("level1/file.txt", "level1 modified").             // changed
			WithNewFile("level1/level2/file.txt", "level2 original").      // unchanged
			WithNewFile("level1/level2/level3/deep.txt", "deep modified"). // changed
			WithNewFile("level1/level2/level3/added.txt", "newly added").  // added
			WithNewFile("level1/added-level2/new.txt", "added in new dir") // added in new dir

		changes := newDir.Changes(oldDir)
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)

		// Should include directories with changes
		require.Contains(t, entries, "level1/")

		// Verify nested structure is preserved
		level1Entries, err := layer.Directory("level1").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, level1Entries, "file.txt")
		require.Contains(t, level1Entries, "level2/")
		require.Contains(t, level1Entries, "added-level2/")

		level2Entries, err := layer.Directory("level1/level2").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, level2Entries, "level3/")

		level3Entries, err := layer.Directory("level1/level2/level3").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, level3Entries, "deep.txt")
		require.Contains(t, level3Entries, "added.txt")

		// Verify file contents
		modifiedContent, err := layer.File("level1/file.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "level1 modified", modifiedContent)

		deepContent, err := layer.File("level1/level2/level3/deep.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "deep modified", deepContent)

		addedContent, err := layer.File("level1/level2/level3/added.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "newly added", addedContent)

		newDirContent, err := layer.File("level1/added-level2/new.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "added in new dir", newDirContent)

		// Verify root.txt is NOT included (unchanged)
		require.NotContains(t, entries, "root.txt")
	})

	t.Run("layer is scoped to subdirectory changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithDirectory("public", core.NewQuery(c).Directory())

		newDir := oldDir.
			WithNewFile("Gemfile", "source \"https://rubygems.org\"").
			WithDirectory("public", core.NewQuery(c).Directory().
				WithNewFile("asset_foo", "foo").
				WithNewFile("asset_bar", "bar"))

		changes := newDir.Directory("/public").Changes(oldDir.Directory("/public"))
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"asset_foo", "asset_bar"}, entries)
		require.NotContains(t, entries, "Gemfile")
		require.NotContains(t, entries, "public/")
	})

	t.Run("layer ignores out-of-scope changes when scoped to subdirectory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithDirectory("public", core.NewQuery(c).Directory())

		newDir := oldDir.
			WithNewFile("Gemfile", "source \"https://rubygems.org\"")

		changes := newDir.Directory("/public").Changes(oldDir.Directory("/public"))
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("layer is relative to nested scoped path", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithDirectory("assets", core.NewQuery(c).Directory().
				WithDirectory("public", core.NewQuery(c).Directory()))

		newDir := oldDir.
			WithNewFile("Gemfile", "source \"https://rubygems.org\"").
			WithDirectory("assets", core.NewQuery(c).Directory().
				WithDirectory("public", core.NewQuery(c).Directory().
					WithNewFile("asset_foo", "foo").
					WithNewFile("asset_bar", "bar")))

		changes := newDir.Directory("/assets/public").Changes(oldDir.Directory("/assets/public"))
		layer := changes.Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"asset_foo", "asset_bar"}, entries)
		require.NotContains(t, entries, "assets/")
		require.NotContains(t, entries, "public/")
	})

	t.Run("scoped layer can be applied at explicit destination", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithDirectory("public", core.NewQuery(c).Directory())

		newDir := oldDir.
			WithDirectory("public", core.NewQuery(c).Directory().
				WithNewFile("asset_foo", "foo").
				WithNewFile("asset_bar", "bar"))

		layer := newDir.Directory("/public").Changes(oldDir.Directory("/public")).Layer()

		entries, err := layer.Entries(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"asset_foo", "asset_bar"}, entries)

		applied := core.NewQuery(c).Directory().WithDirectory("public", layer)
		publicEntries, err := applied.Directory("public").Entries(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"asset_foo", "asset_bar"}, publicEntries)
	})

	t.Run("test withChanges can be applied on subdir", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create initial directory with a single file
		oldDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1")

		// Create new directory with multiple files
		newDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("file2.txt", "content2") // new file

		changes := newDir.Changes(oldDir)

		addedFiles, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, addedFiles, []string{"file2.txt"})

		modifiedFiles, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, modifiedFiles)

		removedFiles, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, removedFiles)

		// apply changes to a subdirectory
		d := core.NewQuery(c).Directory().WithNewDirectory("subdir").Directory("/subdir").WithChanges(changes)

		entries, err := d.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"file2.txt"}, entries)

		s, err := d.File("file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, s, "content2")

		// The subdirectory is its own root: ".." stays in it.
		entries, err = d.Directory("..").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"file2.txt"}, entries)
	})

	t.Run("test changes are restricted to subdir", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		oldDir := core.NewQuery(c).Directory().
			WithNewFile("ignored.txt", "").
			WithNewDirectory("new-dir").
			Directory("/new-dir").
			WithNewFile("file1.txt", "content1").
			WithTimestamps(0) // without this file1.txt will have different timestamps, which would cause it to show up as being modified

		newDir := core.NewQuery(c).Directory().
			WithNewDirectory("new-dir").
			Directory("/new-dir").
			WithNewFile("file1.txt", "content1").
			WithNewFile("file2.txt", "content2"). // new file
			WithTimestamps(0)

		changes := newDir.Changes(oldDir)

		addedFiles, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, addedFiles, []string{"file2.txt"})

		modifiedFiles, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, modifiedFiles)

		removedFiles, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, removedFiles)

		// re-create the same "new-dir" directory structure, and apply changes to it
		d := core.NewQuery(c).Directory().WithNewDirectory("new-dir").Directory("/new-dir").WithChanges(changes)

		// make sure we only got file2.txt added
		entries, err := d.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"file2.txt"}, entries)

		// The subdirectory is its own root: ".." stays in it, and
		// ignored.txt from the old directory's parent didn't show up.
		entries, err = d.Directory("..").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"file2.txt"}, entries)
	})
}

func (s ChangesetSuite) TestExport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleMainFixture(t, c, "test", "go/changeset-export").
		With(daggerCall("dir", "-o", "./outdir"))

	t.Run("export", func(ctx context.Context, t *testctx.T) {
		modGen := modGen

		entries, err := modGen.Directory("./outdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"bar.txt", "emptydir/", "foo.txt"}, entries)

		modGen, err = modGen.With(daggerCall("update", "export", "--path", "./outdir")).Sync(ctx)
		require.NoError(t, err)

		entries, err = modGen.Directory("./outdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"baz.txt", "foo.txt"}, entries)

		contents, err := modGen.File("./outdir/foo.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "foo\nbaz", contents)

		contents, err = modGen.File("./outdir/baz.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "im new here", contents)
	})

	t.Run("output flag", func(ctx context.Context, t *testctx.T) {
		modGen := modGen

		entries, err := modGen.Directory("./outdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"bar.txt", "emptydir/", "foo.txt"}, entries)

		modGen, err = modGen.With(daggerCall("update", "-o", "./outdir")).Sync(ctx)
		require.NoError(t, err)

		entries, err = modGen.Directory("./outdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"baz.txt", "foo.txt"}, entries)

		contents, err := modGen.File("./outdir/foo.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "foo\nbaz", contents)

		contents, err = modGen.File("./outdir/baz.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "im new here", contents)
	})

	t.Run("no changes", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerCall("no-changes")).Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "no changes to apply")
	})
}

// A same-size edit of a file with a fixed time, as Git checkouts give, must reach the next read of the host.
func (ChangesetSuite) TestExportStampsCurrentTime(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dir := t.TempDir()
	path := filepath.Join(dir, "version.txt")
	gitTime := time.Date(1980, time.January, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.WriteFile(path, []byte("AAAA\n"), 0o644))
	require.NoError(t, os.Chtimes(path, gitTime, gitTime))

	before := core.NewQuery(c).Host().Directory(dir)
	contents, err := before.File("version.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "AAAA\n", contents)

	after := before.WithNewFile("version.txt", "BBBB\n").WithTimestamps(int(gitTime.Unix()))
	_, err = after.Changes(before).Export(ctx, dir)
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NotEqual(t, gitTime.Unix(), info.ModTime().Unix())
	contents, err = core.NewQuery(c).Host().File(path, core.HostFileOpts{NoCache: true}).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "BBBB\n", contents)
}

func (s ChangesetSuite) TestWithChanges(ctx context.Context, t *testctx.T) {
	s.testChangeApplying(t, func(dest *core.Directory, source *core.Changeset) *core.Directory {
		return dest.WithChanges(source)
	}, false)
	s.testWithChangesSymlinks(t)
}

// Directory.withChanges with an empty changeset opens its own snapshot handle
// rather than sharing the parent's ref instance, so collecting the derived
// cache entry (session close plus cache prune) never invalidates the parent's
// still-cached snapshot: later uses of the parent from any session keep
// working instead of failing with "invalid immutable ref". A dedicated nested
// engine is used because the test requires an unrestricted prune of the
// engine-wide cache.
func (ChangesetSuite) TestWithChangesEmptyChangesetKeepsParentSnapshot(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngineContainer(c)), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { engineSvc.Stop(ctx) })

	keeper, err := dagger.Connect(ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { keeper.Close() })

	parentOf := func(cl *dagger.Client) *core.Directory {
		return core.NewQuery(cl).Directory().WithNewFile("marker.txt", "shared parent")
	}

	// keeper takes shared ownership of the parent's cache entry so it outlives
	// the second session below.
	_, err = parentOf(keeper).Sync(ctx)
	require.NoError(t, err)

	// A second session derives a directory from the same parent by applying an
	// empty changeset, evaluates it, and disconnects.
	secondSession, err := dagger.Connect(ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	_, err = parentOf(secondSession).WithChanges(core.NewQuery(secondSession).Changeset()).Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, secondSession.Close())

	// The closed session's cache refs release asynchronously, and the derived
	// entry is only collected once a prune removes its persisted edge. Keep
	// pruning and re-mounting the parent long enough to cover both; with the
	// shared-handle bug the glob fails with "invalid immutable ref" as soon as
	// the derived entry is collected.
	deadline := time.Now().Add(20 * time.Second)
	for {
		require.NoError(t, core.NewQuery(keeper).Engine().LocalCache().Prune(ctx))
		// Vary the pattern so each call is a fresh (uncached) evaluation that
		// has to mount the parent snapshot.
		pattern := fmt.Sprintf("*%d*", time.Now().UnixNano())
		_, err := parentOf(keeper).Glob(ctx, pattern)
		require.NoError(t, err)
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
}

func (s ChangesetSuite) TestChangesAsPatch(ctx context.Context, t *testctx.T) {
	s.testChangeApplying(t, func(dest *core.Directory, source *core.Changeset) *core.Directory {
		return dest.WithPatchFile(source.AsPatch())
	}, true)
}

func (ChangesetSuite) testChangeApplying(t *testctx.T, apply func(*core.Directory, *core.Changeset) *core.Directory, leaveDirs bool) {
	t.Run("basic usage with added, changed, and removed files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "unchanged").
			WithNewFile("change.txt", "original").
			WithNewFile("remove.txt", "will be removed").
			WithNewFile("subdir/nested.txt", "nested original")

		// Create before directory (same as base)
		beforeDir := baseDir

		// Create after directory with changes
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "unchanged").           // unchanged
			WithNewFile("change.txt", "modified").          // changed
			WithNewFile("add.txt", "newly added").          // added
			WithNewFile("subdir/nested.txt", "nested mod"). // changed in subdir
			WithNewFile("subdir/new.txt", "new in subdir")  // added in subdir
		// Note: remove.txt is not included (removed)

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		// Should have: keep.txt, change.txt (modified), add.txt (new), subdir/ (with changes)
		// Should NOT have: remove.txt (removed)
		require.Contains(t, entries, "keep.txt")
		require.Contains(t, entries, "change.txt")
		require.Contains(t, entries, "add.txt")
		require.Contains(t, entries, "subdir/")
		require.NotContains(t, entries, "remove.txt")

		// Verify file contents
		keepContent, err := resultDir.File("keep.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "unchanged", keepContent)

		changeContent, err := resultDir.File("change.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified", changeContent)

		addContent, err := resultDir.File("add.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "newly added", addContent)

		// Verify subdirectory entries
		subdirEntries, err := resultDir.Directory("subdir").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, subdirEntries, "nested.txt")
		require.Contains(t, subdirEntries, "new.txt")

		// Verify subdirectory file contents
		nestedContent, err := resultDir.File("subdir/nested.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "nested mod", nestedContent)

		newInSubdirContent, err := resultDir.File("subdir/new.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new in subdir", newInSubdirContent)
	})

	t.Run("renamed file", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// A file whose identical content moves to a new path reads as a
		// rename to git. AsPatch shells out to `git diff --no-prefix
		// --no-index` between the a/ and b/ mount dirs, which strips those
		// dirs from ---/+++ lines but not from "rename from"/"rename to"
		// lines, so it emits renames as a delete plus an add that git apply
		// accepts. Applying such a changeset must land the rename.
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "unchanged").
			WithNewFile("old-name.txt", "same content across the rename\n")

		beforeDir := baseDir

		afterDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "unchanged").
			WithNewFile("new-name.txt", "same content across the rename\n")

		changes := afterDir.Changes(beforeDir)

		resultDir := apply(baseDir, changes)

		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "keep.txt")
		require.Contains(t, entries, "new-name.txt")
		require.NotContains(t, entries, "old-name.txt")

		renamedContent, err := resultDir.File("new-name.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "same content across the rename\n", renamedContent)
	})

	t.Run("only added files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory with some files
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("existing.txt", "existing content")

		// Create before directory (same as base)
		beforeDir := baseDir

		// Create after directory with additional files
		afterDir := baseDir.
			WithNewFile("new1.txt", "new content 1").
			WithNewFile("dir/new2.txt", "new content 2")

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		require.Contains(t, entries, "existing.txt")
		require.Contains(t, entries, "new1.txt")
		require.Contains(t, entries, "dir/")

		// Verify content
		existingContent, err := resultDir.File("existing.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "existing content", existingContent)

		new1Content, err := resultDir.File("new1.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new content 1", new1Content)

		new2Content, err := resultDir.File("dir/new2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new content 2", new2Content)
	})

	t.Run("only changed files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "original 1").
			WithNewFile("dir/file2.txt", "original 2")

		// Create before directory (same as base)
		beforeDir := baseDir

		// Create after directory with modifications
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "modified 1").
			WithNewFile("dir/file2.txt", "modified 2")

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result
		file1Content, err := resultDir.File("file1.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified 1", file1Content)

		file2Content, err := resultDir.File("dir/file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified 2", file2Content)
	})

	t.Run("only removed files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep this").
			WithNewFile("remove1.txt", "remove this").
			WithNewFile("dir/remove2.txt", "remove this too")

		// Create before directory (same as base)
		beforeDir := baseDir

		// Create after directory with files removed
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep this")
		// Note: remove1.txt and dir/remove2.txt are not included

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result
		entries, err := resultDir.Glob(ctx, "**")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"keep.txt"}, entries)

		// Verify content of kept file
		keepContent, err := resultDir.File("keep.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "keep this", keepContent)
	})

	t.Run("no changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("file1.txt", "content1").
			WithNewFile("dir/file2.txt", "content2")

		// Create identical before and after directories
		beforeDir := baseDir
		afterDir := baseDir

		// Create changes (should be empty)
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result is identical to the original
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		originalEntries, err := baseDir.Entries(ctx)
		require.NoError(t, err)

		require.ElementsMatch(t, originalEntries, entries)

		// Verify file contents are unchanged
		file1Content, err := resultDir.File("file1.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "content1", file1Content)

		file2Content, err := resultDir.File("dir/file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "content2", file2Content)
	})

	t.Run("applying changes to different base directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create before directory
		beforeDir := core.NewQuery(c).Directory().
			WithNewFile("common.txt", "before").
			WithNewFile("only-in-before.txt", "before only")

		// Create after directory with changes
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("common.txt", "after").
			WithNewFile("only-in-after.txt", "after only")
		// Note: only-in-before.txt is removed

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to a different base directory
		differentBaseDir := core.NewQuery(c).Directory().
			WithNewFile("common.txt", "base version").
			WithNewFile("only-in-before.txt", "base has this too").
			WithNewFile("base-specific.txt", "only in base")

		resultDir := differentBaseDir.WithChanges(changes)

		// Verify the result
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		require.Contains(t, entries, "common.txt")
		require.Contains(t, entries, "only-in-after.txt")
		require.Contains(t, entries, "base-specific.txt")
		require.NotContains(t, entries, "only-in-before.txt") // Should be removed

		// Verify contents
		commonContent, err := resultDir.File("common.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "after", commonContent) // Should be the "after" version

		afterOnlyContent, err := resultDir.File("only-in-after.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "after only", afterOnlyContent)

		baseSpecificContent, err := resultDir.File("base-specific.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "only in base", baseSpecificContent) // Should be preserved
	})

	t.Run("complex nested structure changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create complex base directory
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("root.txt", "root content").
			WithNewFile("level1/file1.txt", "level1 content").
			WithNewFile("level1/level2/file2.txt", "level2 content").
			WithNewFile("level1/level2/level3/file3.txt", "level3 content").
			WithNewFile("another/path/file.txt", "another content")

		beforeDir := baseDir

		// Create after directory with complex changes
		afterDir := baseDir.
			WithNewFile("root.txt", "modified root").              // changed
			WithNewFile("level1/level2/file2.txt", "modified l2"). // changed
			WithNewFile("level1/level2/newfile.txt", "new file").  // added
			WithNewFile("new/deep/path/newfile.txt", "deep new").  // added deep
			WithNewFile("another/different.txt", "different")      // added

		changes := afterDir.Changes(beforeDir)
		resultDir := apply(baseDir, changes)

		// Verify structure
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "root.txt")
		require.Contains(t, entries, "level1/")
		require.Contains(t, entries, "new/")
		require.Contains(t, entries, "another/")

		// Verify changed content
		rootContent, err := resultDir.File("root.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified root", rootContent)

		l2Content, err := resultDir.File("level1/level2/file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "modified l2", l2Content)

		// Verify added files
		newFileContent, err := resultDir.File("level1/level2/newfile.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new file", newFileContent)

		deepNewContent, err := resultDir.File("new/deep/path/newfile.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "deep new", deepNewContent)

		// Verify another/different.txt was added
		differentContent, err := resultDir.File("another/different.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "different", differentContent)
	})

	if leaveDirs {
		return
	}

	t.Run("removed entire directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory with nested structure
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep this").
			WithNewFile("removedir/file1.txt", "remove me").
			WithNewFile("removedir/subdir/file2.txt", "remove me too").
			WithNewDirectory("emptydir")

		// Create before directory (same as base)
		beforeDir := baseDir

		// Create after directory without the directories
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("keep.txt", "keep this")

		// Create changes
		changes := afterDir.Changes(beforeDir)

		// Apply changes to the base directory
		resultDir := apply(baseDir, changes)

		// Verify the result
		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		require.Contains(t, entries, "keep.txt")
		require.NotContains(t, entries, "removedir/")
		require.NotContains(t, entries, "emptydir/")

		// Verify we can't access removed files
		_, err = resultDir.File("removedir/file1.txt").Contents(ctx)
		require.Error(t, err)
	})

	t.Run("empty directories handling", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Create base directory with empty directories
		baseDir := core.NewQuery(c).Directory().
			WithNewFile("file.txt", "content").
			WithNewDirectory("empty1").
			WithNewDirectory("empty2")

		beforeDir := baseDir

		// Create after directory removing one empty dir and adding another
		afterDir := core.NewQuery(c).Directory().
			WithNewFile("file.txt", "content").
			WithNewDirectory("empty2").
			WithNewDirectory("new-empty")

		changes := afterDir.Changes(beforeDir)
		resultDir := apply(baseDir, changes)

		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)

		require.Contains(t, entries, "file.txt")
		require.Contains(t, entries, "empty2/")
		require.Contains(t, entries, "new-empty/")
		require.NotContains(t, entries, "empty1/")

		// Verify directories are actually directories
		exists, err := resultDir.Directory("empty2").Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, exists) // Should be empty

		exists2, err := resultDir.Directory("new-empty").Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, exists2) // Should be empty
	})

	t.Run("empty directories in subdirectory target", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		beforeDir := core.NewQuery(c).Directory().
			WithNewDirectory("base").
			Directory("/base")

		afterDir := core.NewQuery(c).Directory().
			WithNewDirectory("base").
			Directory("/base").
			WithNewDirectory("new-empty")

		changes := afterDir.Changes(beforeDir)

		resultDir := core.NewQuery(c).Directory().
			WithNewDirectory("subdir").
			Directory("/subdir").
			WithChanges(changes)

		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "new-empty/")

		// The subdirectory is its own root: ".." stays in it.
		parentEntries, err := resultDir.Directory("..").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"new-empty/"}, parentEntries)
	})

	t.Run("file replaced by empty directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		beforeDir := core.NewQuery(c).Directory().
			WithNewFile("node", "file")

		afterDir := core.NewQuery(c).Directory().
			WithNewDirectory("node")

		changes := afterDir.Changes(beforeDir)

		baseDir := core.NewQuery(c).Directory().
			WithNewFile("node", "different base file")

		resultDir := baseDir.WithChanges(changes)

		entries, err := resultDir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "node/")

		nodeEntries, err := resultDir.Directory("node").Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, nodeEntries)
	})

	t.Run("file replaced by directory hides older lower directory contents", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		seed := core.NewQuery(c).Container().
			WithDirectory("/node", core.NewQuery(c).Directory().WithNewFile("hidden.txt", "hidden")).
			WithoutDirectory("/node").
			WithNewFile("/node", "file")

		seedRef, err := seed.Publish(ctx, registryRef("with-changes-file-to-dir-opaque-seed"))
		require.NoError(t, err)

		baseDir := core.NewQuery(c).Container().From(seedRef).Rootfs()
		beforeDir := core.NewQuery(c).Directory()
		afterDir := core.NewQuery(c).Directory().WithNewFile("node/new.txt", "new")
		changes := afterDir.Changes(beforeDir)

		resultDir := baseDir.WithChanges(changes)

		nodeEntries, err := resultDir.Directory("node").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"new.txt"}, nodeEntries)
	})

	t.Run("directory replaced by file", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		beforeDir := core.NewQuery(c).Directory().
			WithNewFile("node/old.txt", "old")

		afterDir := core.NewQuery(c).Directory().
			WithNewFile("node", "now file")

		changes := afterDir.Changes(beforeDir)

		resultDir := beforeDir.WithChanges(changes)

		stat, err := resultDir.Stat(ctx, "node", core.DirectoryStatOpts{
			DoNotFollowSymlinks: true,
		})
		require.NoError(t, err)
		require.NotNil(t, stat)
		fileType, err := stat.FileType(ctx)
		require.NoError(t, err)
		require.Equal(t, core.FileTypeRegularType, fileType)

		contents, err := resultDir.File("node").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "now file", contents)
	})
}

func (ChangesetSuite) testWithChangesSymlinks(t *testctx.T) {
	t.Run("symlink changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		beforeDir := core.NewQuery(c).Directory().
			WithNewFile("target-old.txt", "old").
			WithNewFile("target-new.txt", "new").
			WithNewFile("keep-target.txt", "keep").
			WithSymlink("target-old.txt", "retarget").
			WithSymlink("keep-target.txt", "remove-link").
			WithNewFile("file-to-link", "regular").
			WithSymlink("target-old.txt", "link-to-file").
			WithNewFile("link-dir-target/file.txt", "dir target").
			WithSymlink("link-dir-target", "remove-dir-link")

		afterDir := core.NewQuery(c).Directory().
			WithNewFile("target-old.txt", "old").
			WithNewFile("target-new.txt", "new").
			WithNewFile("keep-target.txt", "keep").
			WithSymlink("target-new.txt", "retarget").
			WithSymlink("target-new.txt", "file-to-link").
			WithNewFile("link-to-file", "now regular").
			WithNewFile("link-dir-target/file.txt", "dir target").
			WithSymlink("target-new.txt", "new-link").
			WithSymlink("missing-target.txt", "dangling-link")

		resultDir := beforeDir.WithChanges(afterDir.Changes(beforeDir))

		assertFileType := func(p string, expected core.FileType) {
			stat, err := resultDir.Stat(ctx, p, core.DirectoryStatOpts{
				DoNotFollowSymlinks: true,
			})
			require.NoError(t, err)
			require.NotNil(t, stat)
			fileType, err := stat.FileType(ctx)
			require.NoError(t, err)
			require.Equal(t, expected, fileType, p)
		}

		assertFileType("retarget", core.FileTypeSymlinkType)
		assertFileType("file-to-link", core.FileTypeSymlinkType)
		assertFileType("new-link", core.FileTypeSymlinkType)
		assertFileType("dangling-link", core.FileTypeSymlinkType)
		assertFileType("link-to-file", core.FileTypeRegularType)

		contents, err := resultDir.File("retarget").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new", contents)

		contents, err = resultDir.File("file-to-link").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new", contents)

		contents, err = resultDir.File("new-link").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new", contents)

		contents, err = resultDir.File("link-to-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "now regular", contents)

		exists, err := resultDir.Exists(ctx, "remove-link", core.DirectoryExistsOpts{
			DoNotFollowSymlinks: true,
		})
		require.NoError(t, err)
		require.False(t, exists)

		contents, err = resultDir.File("keep-target.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "keep", contents)

		exists, err = resultDir.Exists(ctx, "remove-dir-link", core.DirectoryExistsOpts{
			DoNotFollowSymlinks: true,
		})
		require.NoError(t, err)
		require.False(t, exists)

		contents, err = resultDir.File("link-dir-target/file.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "dir target", contents)
	})
}

func (ChangesetSuite) TestEmpty(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	baseDir := core.NewQuery(c).Directory().
		WithNewFile("file.txt", "content")

	// empty
	empty, err := baseDir.Changes(baseDir).IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)

	// empty - added + removed
	addedAndRemovedDir := baseDir.
		WithNewFile("newfile.txt", "new").
		WithoutFile("newfile.txt")
	empty, err = addedAndRemovedDir.Changes(baseDir).IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)

	// not empty - modified
	modifiedDir := baseDir.WithNewFile("file.txt", "modified")
	empty, err = modifiedDir.Changes(baseDir).IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)

	// not empty - added
	addedDir := baseDir.WithNewFile("newfile.txt", "new")
	empty, err = addedDir.Changes(baseDir).IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)

	// not empty - removed
	removedDir := baseDir.WithoutFile("file.txt")
	empty, err = removedDir.Changes(baseDir).IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)
}

func (ChangesetSuite) TestChangesetMerge(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	baseDir := core.NewQuery(c).Directory().
		WithNewFile("filea.txt", "initial file a content").
		WithNewFile("fileb.txt", "initial file b content").
		WithNewFile("filec.txt", "initial file c content").
		WithNewFile("filed.txt", "initial file d content").
		WithNewFile("filee.txt", "initial file e content")
	original := baseDir.
		WithNewFile("filea.txt", "file a modified in original").
		WithNewFile("fileb.txt", "file b modified in original").
		WithoutFile("filec.txt").
		WithNewFile("filef.txt", "file f added in original").
		WithNewFile("fileg.txt", "file g added in original").
		Changes(baseDir)

	t.Run("initial state", func(ctx context.Context, t *testctx.T) {
		modifiedPaths, err := original.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, modifiedPaths, []string{"filea.txt", "fileb.txt"})
		addedPaths, err := original.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, addedPaths, []string{"filef.txt", "fileg.txt"})
		removedPaths, err := original.RemovedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, removedPaths, []string{"filec.txt"})
	})

	t.Run("no conflicts", func(ctx context.Context, t *testctx.T) {
		other := baseDir.
			WithNewFile("filee.txt", "file e modified in other").
			WithNewFile("fileh.txt", "file h added in other").
			WithoutFile("filed.txt").
			Changes(baseDir)

		// ensure resulting changeset contains modifications from both
		// changesets
		res, err := original.WithChangeset(other).Sync(ctx)
		require.NoError(t, err)
		modifiedPath, err := res.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, modifiedPath, []string{"filea.txt", "fileb.txt", "filee.txt"})
		addedPath, err := res.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, addedPath, []string{"filef.txt", "fileg.txt", "fileh.txt"})
		removedPaths, err := res.RemovedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, removedPaths, []string{"filec.txt", "filed.txt"})
	})

	t.Run("with conflict", func(ctx context.Context, t *testctx.T) {
		// this will cause multiple conflicts:
		// - on filea.txt, file is modified in both changesets
		// - on fileb.txt, file is modified in 'original' changeset and removed in 'other' changeset
		// - on filec.txt, file is removed in 'original' changeset and modified in 'other' changeset
		// - on filef.txt, file is added in both changesets
		other := baseDir.
			WithNewFile("filea.txt", "file a modified in other").
			WithoutFile("fileb.txt").
			WithNewFile("filec.txt", "file c modified in other").
			WithNewFile("filef.txt", "file f added in other").
			WithNewFile("filee.txt", "file e modified in other").
			WithNewFile("filei.txt", "file i added in other").
			Changes(baseDir)

		// Conflict resolution strategies:
		// - FAIL_EARLY: fail before merge if file-level conflicts detected
		// - FAIL: attempt merge, fail if git merge fails
		// - LEAVE_CONFLICT_MARKERS: keep conflict markers, keep modified for modify/delete
		// - PREFER_OURS: use -X ours, resolve modify/delete by preferring ours
		// - PREFER_THEIRS: use -X theirs, resolve modify/delete by preferring theirs

		t.Run("fail early", func(ctx context.Context, t *testctx.T) {
			// FAIL_EARLY checks file-level conflicts before attempting merge
			_, err := original.WithChangeset(other, core.ChangesetWithChangesetOpts{
				OnConflict: core.ChangesetMergeConflictFailEarly,
			}).Sync(ctx)
			require.ErrorContains(t, err, "filea.txt")
			require.ErrorContains(t, err, "fileb.txt")
			require.ErrorContains(t, err, "filec.txt")
			require.ErrorContains(t, err, "filef.txt")
		})

		t.Run("fail", func(ctx context.Context, t *testctx.T) {
			// FAIL is the default - attempts merge and fails if conflicts occur
			_, err := original.WithChangeset(other).Sync(ctx)
			require.Error(t, err)
			// explicit FAIL
			_, err = original.WithChangeset(other, core.ChangesetWithChangesetOpts{
				OnConflict: core.ChangesetMergeConflictFail,
			}).Sync(ctx)
			require.Error(t, err)
		})

		t.Run("leave conflict markers", func(ctx context.Context, t *testctx.T) {
			res, err := original.WithChangeset(other, core.ChangesetWithChangesetOpts{
				OnConflict: core.ChangesetMergeConflictLeaveConflictMarkers,
			}).Sync(ctx)
			require.NoError(t, err)

			// For files modified in both changesets, content should have conflict markers
			c, err := res.After().File("filea.txt").Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, c, "<<<<<<<")
			require.Contains(t, c, "=======")
			require.Contains(t, c, ">>>>>>>")

			// For modify/delete conflicts, keep the modified version
			// fileb.txt: modified in original, removed in other -> keep original's modification
			c, err = res.After().File("fileb.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file b modified in original", c)
			// filec.txt: removed in original, modified in other -> keep other's modification
			c, err = res.After().File("filec.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file c modified in other", c)

			// For files added in both, content should have conflict markers
			c, err = res.After().File("filef.txt").Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, c, "<<<<<<<")
		})

		t.Run("prefer ours", func(ctx context.Context, t *testctx.T) {
			res, err := original.WithChangeset(other, core.ChangesetWithChangesetOpts{
				OnConflict: core.ChangesetMergeConflictPreferOurs,
			}).Sync(ctx)
			require.NoError(t, err)

			modifiedPaths, err := res.ModifiedPaths(ctx)
			require.NoError(t, err)
			addedPaths, err := res.AddedPaths(ctx)
			require.NoError(t, err)
			removedPaths, err := res.RemovedPaths(ctx)
			require.NoError(t, err)

			// - on filea.txt, file is modified in both changesets
			require.Contains(t, modifiedPaths, "filea.txt")
			c, err := res.After().File("filea.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file a modified in original", c)
			// - on fileb.txt, file is modified in 'original' changeset and removed in 'other' changeset
			require.Contains(t, modifiedPaths, "fileb.txt")
			c, err = res.After().File("fileb.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file b modified in original", c)
			// - on filec.txt, file is removed in 'original' changeset and modified in 'other' changeset
			require.Contains(t, removedPaths, "filec.txt")
			// - on filef.txt, file is added in both changesets
			require.Contains(t, addedPaths, "filef.txt")
			c, err = res.After().File("filef.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file f added in original", c)

			// ensure other changes are still applied
			require.Contains(t, modifiedPaths, "filee.txt")
			require.Contains(t, addedPaths, "fileg.txt")
			require.Contains(t, addedPaths, "filei.txt")
		})

		t.Run("prefer theirs", func(ctx context.Context, t *testctx.T) {
			res, err := original.WithChangeset(other, core.ChangesetWithChangesetOpts{
				OnConflict: core.ChangesetMergeConflictPreferTheirs,
			}).Sync(ctx)
			require.NoError(t, err)

			modifiedPaths, err := res.ModifiedPaths(ctx)
			require.NoError(t, err)
			addedPaths, err := res.AddedPaths(ctx)
			require.NoError(t, err)
			removedPaths, err := res.RemovedPaths(ctx)
			require.NoError(t, err)

			// - on filea.txt, file is modified in both changesets
			require.Contains(t, modifiedPaths, "filea.txt")
			c, err := res.After().File("filea.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file a modified in other", c)
			// - on fileb.txt, file is modified in 'original' changeset and removed in 'other' changeset
			require.Contains(t, removedPaths, "fileb.txt")
			// - on filec.txt, file is removed in 'original' changeset and modified in 'other' changeset
			require.Contains(t, modifiedPaths, "filec.txt")
			c, err = res.After().File("filec.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file c modified in other", c)
			// - on filef.txt, file is added in both changesets
			require.Contains(t, addedPaths, "filef.txt")
			c, err = res.After().File("filef.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "file f added in other", c)

			// ensure other changes are still applied
			require.Contains(t, modifiedPaths, "filee.txt")
			require.Contains(t, addedPaths, "fileg.txt")
			require.Contains(t, addedPaths, "filei.txt")
		})
	})

	t.Run("sequential merge", func(ctx context.Context, t *testctx.T) {
		// Create three independent changesets from the same base, each modifying different files
		changeset1 := baseDir.
			WithNewFile("filea.txt", "file a modified in changeset1").
			WithNewFile("file1.txt", "file 1 added in changeset1").
			Changes(baseDir)

		changeset2 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset2").
			WithNewFile("file2.txt", "file 2 added in changeset2").
			WithoutFile("filec.txt").
			Changes(baseDir)

		changeset3 := baseDir.
			WithNewFile("filed.txt", "file d modified in changeset3").
			WithNewFile("file3.txt", "file 3 added in changeset3").
			WithoutFile("filee.txt").
			Changes(baseDir)

		// Merge changesets sequentially using WithChangeset
		merged, err := changeset1.WithChangeset(changeset2).Sync(ctx)
		require.NoError(t, err)
		res, err := merged.WithChangeset(changeset3).Sync(ctx)
		require.NoError(t, err)

		// Verify the merged changeset contains changes from all three
		modifiedPaths, err := res.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, modifiedPaths, []string{"filea.txt", "fileb.txt", "filed.txt"})

		addedPaths, err := res.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, addedPaths, []string{"file1.txt", "file2.txt", "file3.txt"})

		removedPaths, err := res.RemovedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, removedPaths, []string{"filec.txt", "filee.txt"})

		// Verify file contents from each changeset are present
		content, err := res.After().File("filea.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file a modified in changeset1", content)

		content, err = res.After().File("fileb.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file b modified in changeset2", content)

		content, err = res.After().File("filed.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file d modified in changeset3", content)

		content, err = res.After().File("file1.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file 1 added in changeset1", content)

		content, err = res.After().File("file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file 2 added in changeset2", content)

		content, err = res.After().File("file3.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file 3 added in changeset3", content)
	})
}

func (ChangesetSuite) TestWithChangesets(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	baseDir := core.NewQuery(c).Directory().
		WithNewFile("filea.txt", "initial file a content").
		WithNewFile("fileb.txt", "initial file b content").
		WithNewFile("filec.txt", "initial file c content").
		WithNewFile("filed.txt", "initial file d content").
		WithNewFile("filee.txt", "initial file e content")

	t.Run("empty array returns unchanged changeset", func(ctx context.Context, t *testctx.T) {
		original := baseDir.
			WithNewFile("filea.txt", "file a modified").
			WithNewFile("newfile.txt", "new file").
			Changes(baseDir)

		// WithChangesets with empty array should return unchanged changeset
		res, err := original.WithChangesets([]*core.Changeset{}).Sync(ctx)
		require.NoError(t, err)

		// Verify the changeset is unchanged
		modifiedPaths, err := res.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"filea.txt"}, modifiedPaths)

		addedPaths, err := res.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"newfile.txt"}, addedPaths)
	})

	t.Run("single element delegates to WithChangeset", func(ctx context.Context, t *testctx.T) {
		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			Changes(baseDir)

		other := baseDir.
			WithNewFile("fileb.txt", "file b modified in other").
			WithNewFile("newfile.txt", "new file").
			Changes(baseDir)

		// WithChangesets with single element should work like WithChangeset
		res, err := original.WithChangesets([]*core.Changeset{other}).Sync(ctx)
		require.NoError(t, err)

		modifiedPaths, err := res.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"filea.txt", "fileb.txt"}, modifiedPaths)

		addedPaths, err := res.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"newfile.txt"}, addedPaths)
	})

	t.Run("multiple changesets no conflicts", func(ctx context.Context, t *testctx.T) {
		// Create base changeset
		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			WithNewFile("file1.txt", "file 1 added in original").
			Changes(baseDir)

		// Create multiple independent changesets from the same base
		changeset1 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset1").
			WithNewFile("file2.txt", "file 2 added in changeset1").
			Changes(baseDir)

		changeset2 := baseDir.
			WithNewFile("filec.txt", "file c modified in changeset2").
			WithNewFile("file3.txt", "file 3 added in changeset2").
			WithoutFile("filed.txt").
			Changes(baseDir)

		changeset3 := baseDir.
			WithNewFile("filee.txt", "file e modified in changeset3").
			WithNewFile("file4.txt", "file 4 added in changeset3").
			Changes(baseDir)

		for _, tc := range []struct {
			name  string
			build func() (*core.Changeset, error)
		}{
			{
				name: "from original",
				build: func() (*core.Changeset, error) {
					return original.WithChangesets([]*core.Changeset{changeset1, changeset2, changeset3}).Sync(ctx)
				},
			},
			{
				name: "merge array",
				build: func() (*core.Changeset, error) {
					return core.NewQuery(c).Changeset().WithChangesets([]*core.Changeset{original, changeset1, changeset2, changeset3}).Sync(ctx)
				},
			},
		} {
			t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
				// Merge all changesets at once using octopus merge
				res, err := tc.build()
				require.NoError(t, err)

				// Verify the merged changeset contains changes from all changesets
				modifiedPaths, err := res.ModifiedPaths(ctx)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"filea.txt", "fileb.txt", "filec.txt", "filee.txt"}, modifiedPaths)

				addedPaths, err := res.AddedPaths(ctx)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"file1.txt", "file2.txt", "file3.txt", "file4.txt"}, addedPaths)

				removedPaths, err := res.RemovedPaths(ctx)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"filed.txt"}, removedPaths)

				// Verify file contents from each changeset are present
				content, err := res.After().File("filea.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "file a modified in original", content)

				content, err = res.After().File("fileb.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "file b modified in changeset1", content)

				content, err = res.After().File("filec.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "file c modified in changeset2", content)

				content, err = res.After().File("filee.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "file e modified in changeset3", content)
			})
		}
	})

	t.Run("with conflicts - fail early", func(ctx context.Context, t *testctx.T) {
		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			Changes(baseDir)

		// Create changesets with conflicts
		changeset1 := baseDir.
			WithNewFile("filea.txt", "file a modified in changeset1"). // conflict with original
			Changes(baseDir)

		changeset2 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset2").
			Changes(baseDir)

		// FAIL_EARLY should detect conflicts before attempting merge
		_, err := original.WithChangesets([]*core.Changeset{changeset1, changeset2}, core.ChangesetWithChangesetsOpts{
			OnConflict: core.ChangesetsMergeConflictFailEarly,
		}).Sync(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "filea.txt")
	})

	t.Run("with conflicts between other changesets - fail early", func(ctx context.Context, t *testctx.T) {
		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			Changes(baseDir)

		// Create changesets that conflict with each other (not with original)
		changeset1 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset1").
			Changes(baseDir)

		changeset2 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset2"). // conflict with changeset1
			Changes(baseDir)

		// FAIL_EARLY should detect conflicts between any pair of changesets
		_, err := original.WithChangesets([]*core.Changeset{changeset1, changeset2}, core.ChangesetWithChangesetsOpts{
			OnConflict: core.ChangesetsMergeConflictFailEarly,
		}).Sync(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "fileb.txt")
	})

	t.Run("with conflicts - fail", func(ctx context.Context, t *testctx.T) {
		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			Changes(baseDir)

		// Create changesets with conflicts
		changeset1 := baseDir.
			WithNewFile("filea.txt", "file a modified in changeset1"). // conflict with original
			Changes(baseDir)

		// FAIL is the default - attempts merge and fails if conflicts occur
		_, err := original.WithChangesets([]*core.Changeset{changeset1}).Sync(ctx)
		require.Error(t, err)

		// explicit FAIL
		_, err = original.WithChangesets([]*core.Changeset{changeset1}, core.ChangesetWithChangesetsOpts{
			OnConflict: core.ChangesetsMergeConflictFail,
		}).Sync(ctx)
		require.Error(t, err)
	})

	t.Run("a rename in one changeset and an edit of the renamed file in another", func(ctx context.Context, t *testctx.T) {
		// Git follows the rename and applies the edit to the new name, as the
		// merge of two changesets does.
		const before = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
		const edited = "one\ntwo\nthree\nfour\nfive\nsix\nseven\nEIGHT\n"
		start := core.NewQuery(c).Directory().
			WithNewFile("old.txt", before).
			WithNewFile("other.txt", "other\n")
		rename := start.WithoutFile("old.txt").WithNewFile("new.txt", before).Changes(start)
		edit := start.WithNewFile("old.txt", edited).Changes(start)
		unrelated := start.WithNewFile("third.txt", "third\n").Changes(start)

		requireRenamed := func(ctx context.Context, t *testctx.T, merged *core.Changeset, entries []string) {
			after := merged.After()
			names, err := after.Entries(ctx)
			require.NoError(t, err)
			require.ElementsMatch(t, entries, names)
			content, err := after.File("new.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, edited, content)
		}

		twoWay, err := rename.WithChangeset(edit).Sync(ctx)
		require.NoError(t, err)
		requireRenamed(ctx, t, twoWay, []string{"new.txt", "other.txt"})

		several, err := rename.WithChangesets([]*core.Changeset{edit, unrelated}).Sync(ctx)
		require.NoError(t, err)
		requireRenamed(ctx, t, several, []string{"new.txt", "other.txt", "third.txt"})
	})

	t.Run("comparison with sequential merge", func(ctx context.Context, t *testctx.T) {
		// Create the same changesets and verify that WithChangesets produces
		// equivalent results to sequential WithChangeset calls

		original := baseDir.
			WithNewFile("filea.txt", "file a modified in original").
			Changes(baseDir)

		changeset1 := baseDir.
			WithNewFile("fileb.txt", "file b modified in changeset1").
			WithNewFile("file1.txt", "file 1 added").
			Changes(baseDir)

		changeset2 := baseDir.
			WithNewFile("filec.txt", "file c modified in changeset2").
			WithNewFile("file2.txt", "file 2 added").
			Changes(baseDir)

		// Sequential merge
		seqMerged, err := original.WithChangeset(changeset1).Sync(ctx)
		require.NoError(t, err)
		seqResult, err := seqMerged.WithChangeset(changeset2).Sync(ctx)
		require.NoError(t, err)

		// Octopus merge
		octopusResult, err := original.WithChangesets([]*core.Changeset{changeset1, changeset2}).Sync(ctx)
		require.NoError(t, err)

		// Both should have the same paths
		seqModified, err := seqResult.ModifiedPaths(ctx)
		require.NoError(t, err)
		octopusModified, err := octopusResult.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, seqModified, octopusModified)

		seqAdded, err := seqResult.AddedPaths(ctx)
		require.NoError(t, err)
		octopusAdded, err := octopusResult.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, seqAdded, octopusAdded)

		// Verify content is the same
		seqContent, err := seqResult.After().File("filea.txt").Contents(ctx)
		require.NoError(t, err)
		octopusContent, err := octopusResult.After().File("filea.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, seqContent, octopusContent)

		seqContent, err = seqResult.After().File("fileb.txt").Contents(ctx)
		require.NoError(t, err)
		octopusContent, err = octopusResult.After().File("fileb.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, seqContent, octopusContent)

		seqContent, err = seqResult.After().File("filec.txt").Contents(ctx)
		require.NoError(t, err)
		octopusContent, err = octopusResult.After().File("filec.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, seqContent, octopusContent)
	})

	t.Run("many changesets", func(ctx context.Context, t *testctx.T) {
		// Test with many changesets (simulating the 10-20 changeset use case)
		original := baseDir.Changes(baseDir) // empty changeset

		changesets := make([]*core.Changeset, 10)
		for i := range 10 {
			changesets[i] = baseDir.
				WithNewFile(fmt.Sprintf("newfile%d.txt", i), fmt.Sprintf("content from changeset %d", i)).
				Changes(baseDir)
		}

		res, err := original.WithChangesets(changesets).Sync(ctx)
		require.NoError(t, err)

		// Verify all added files are present
		addedPaths, err := res.AddedPaths(ctx)
		require.NoError(t, err)
		require.Len(t, addedPaths, 10)

		for i := range 10 {
			content, err := res.After().File(fmt.Sprintf("newfile%d.txt", i)).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("content from changeset %d", i), content)
		}
	})
}

// A host workspace's changeset holds only the touched paths and their parent
// directories. Removing such a file leaves its parents empty, and the merge
// must keep them: a removed parent is exported as a removal of the whole host
// directory.
func (ChangesetSuite) TestMergeKeepsDirectoriesARemovalEmpties(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)

	before := q.Directory().WithNewFile("a/b/gen.txt", "generated")
	removal := before.WithoutFile("a/b/gen.txt").Changes(before)

	t.Run("one changeset", func(ctx context.Context, t *testctx.T) {
		merged := q.Changeset().WithChangesets([]*core.Changeset{removal})

		removed, err := merged.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a/b/gen.txt"}, removed)

		entries, err := merged.After().Glob(ctx, "**")
		require.NoError(t, err)
		require.Equal(t, []string{"a/", "a/b/"}, entries)
	})

	t.Run("octopus merge", func(ctx context.Context, t *testctx.T) {
		addition := before.WithNewFile("c.txt", "c").Changes(before)
		merged := q.Changeset().WithChangesets([]*core.Changeset{removal, addition})

		removed, err := merged.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a/b/gen.txt"}, removed)

		entries, err := merged.After().Glob(ctx, "**")
		require.NoError(t, err)
		require.Equal(t, []string{"a/", "a/b/", "c.txt"}, entries)
	})

	t.Run("removed directory stays removed", func(ctx context.Context, t *testctx.T) {
		dirRemoval := before.WithoutDirectory("a").Changes(before)
		merged := q.Changeset().WithChangesets([]*core.Changeset{dirRemoval})

		removed, err := merged.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a/"}, removed)

		entries, err := merged.After().Glob(ctx, "**")
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("directory replaced by a file stays a file", func(ctx context.Context, t *testctx.T) {
		replacement := before.WithoutDirectory("a").WithNewFile("a", "file").Changes(before)
		merged := q.Changeset().WithChangesets([]*core.Changeset{replacement})

		removed, err := merged.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a/"}, removed)
		added, err := merged.AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, added)

		entries, err := merged.After().Glob(ctx, "**")
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, entries)
		contents, err := merged.After().File("a").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file", contents)
	})
}

// TestMergedDirectoryReplay restores the actual merge output embedded in a
// conversation on a different engine. Replaying on the producing engine would
// let its cache hide a directory with synthetic, non-replayable provenance.
func (ChangesetSuite) TestMergedDirectoryReplay(ctx context.Context, t *testctx.T) {
	for _, mode := range []string{"two-way", "octopus", "chained"} {
		t.Run(mode, func(ctx context.Context, t *testctx.T) {
			c, sink := connectWithTrace(ctx, t)
			before := core.NewQuery(c).Directory().WithNewFile("base.txt", "base\n")
			ours := before.WithNewFile("base.txt", "ours\n").Changes(before)
			theirs := before.WithNewFile("added.txt", "theirs\n").Changes(before)
			third := before.WithNewFile("third.txt", "third\n").Changes(before)
			var merged *core.Changeset
			wantBase := "ours\n"
			switch mode {
			case "two-way":
				// Preserve non-default conflict resolution in the recipe too.
				theirs = before.WithNewFile("base.txt", "theirs\n").
					WithNewFile("added.txt", "theirs\n").Changes(before)
				merged = ours.WithChangeset(theirs, core.ChangesetWithChangesetOpts{
					OnConflict: core.ChangesetMergeConflictPreferTheirs,
				})
				wantBase = "theirs\n"
			case "octopus":
				merged = ours.WithChangesets([]*core.Changeset{theirs, third})
			case "chained":
				merged = ours.WithChangeset(theirs).WithChangeset(third)
			}
			after, err := merged.After().Sync(ctx)
			require.NoError(t, err)
			portable, err := sink.captureLLMRecipe(ctx, t, c, core.NewQuery(c).LLM().WithWorkspace(after.AsWorkspace()))
			require.NoError(t, err)

			engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngineContainer(c)), 0, "tcp")
			require.NoError(t, err)
			t.Cleanup(func() { _ = engineSvc.Stop(ctx) })
			target, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, target.Close()) })

			restored := core.Ref[*core.LLM](core.NewQuery(target), portable).Workspace()
			content, err := restored.File("base.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, wantBase, content)
			content, err = restored.File("added.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "theirs\n", content)
			if mode != "two-way" {
				content, err = restored.File("third.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "third\n", content)
			}

			var id call.ID
			require.NoError(t, id.Decode(string(portable)))
			dag, err := id.ToProto()
			require.NoError(t, err)
			for _, vertex := range dag.GetRecipe().CallsByDigest {
				require.NotEqual(t, "changeset_merge_output", vertex.Field)
			}
		})
	}
}

// Changesets that modify different regions of the same file must all survive
// a merge. Merge branches are populated with full-file content, but git
// re-derives line-level hunks against the merge base, so the content overlay
// must not coarsen merging to whole-file granularity.
func (ChangesetSuite) TestSameFileRegionMerge(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("line%d", i+1)
	}
	base := core.NewQuery(c).Directory().WithNewFile("f.txt", strings.Join(lines, "\n")+"\n")

	withLine := func(in []string, n int, text string) []string {
		out := slices.Clone(in)
		out[n-1] = text
		return out
	}
	fileContent := func(in []string) string {
		return strings.Join(in, "\n") + "\n"
	}
	edit := func(n int, text string) *core.Changeset {
		return base.
			WithNewFile("f.txt", fileContent(withLine(lines, n, text))).
			Changes(base)
	}

	top := edit(1, "TOP-EDIT")
	mid := edit(15, "MID-EDIT")
	bot := edit(30, "BOT-EDIT")

	t.Run("two-way", func(ctx context.Context, t *testctx.T) {
		merged, err := top.WithChangeset(mid).Sync(ctx)
		require.NoError(t, err)
		content, err := merged.After().File("f.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t,
			fileContent(withLine(withLine(lines, 1, "TOP-EDIT"), 15, "MID-EDIT")),
			content)
	})

	t.Run("octopus", func(ctx context.Context, t *testctx.T) {
		merged, err := core.NewQuery(c).Changeset().
			WithChangesets([]*core.Changeset{top, mid, bot}).
			Sync(ctx)
		require.NoError(t, err)
		content, err := merged.After().File("f.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t,
			fileContent(withLine(withLine(withLine(lines, 1, "TOP-EDIT"), 15, "MID-EDIT"), 30, "BOT-EDIT")),
			content)
	})

	// Overlapping edits still conflict; only separate regions compose. (Where
	// exactly nearby-but-disjoint edits stop composing is git's merge
	// heuristics, deliberately not pinned here.)
	t.Run("overlapping edits conflict", func(ctx context.Context, t *testctx.T) {
		_, err := edit(10, "A-EDIT").WithChangeset(edit(10, "B-EDIT")).Sync(ctx)
		require.Error(t, err)
	})
}

// TestMergePhantomStatOnlyChanges pins that stat-only differences between
// content-identical snapshots cannot corrupt the git-backed changeset merge.
//
// A changeset's declared paths come from a content comparison, but its
// materialized diff comes from the stat-sensitive snapshot differ, so a file
// whose content is identical yet whose timestamps diverge (as happens when
// content-addressed caching pairs physically different materializations of
// the same tree) rides along in the diff without ever being declared. When
// the changeset's before directory carries a .git directory, that phantom can
// include .git/HEAD. The merge never applies content under the
// workspace-root .git directory, so it cannot clobber the temporary
// repository's HEAD, land the ours commit on the wrong branch, and silently
// resolve the merge to the other side.
func (ChangesetSuite) TestMergePhantomStatOnlyChanges(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	baseDir := core.NewQuery(c).Directory().
		WithNewFile(".git/HEAD", "ref: refs/heads/master\n").
		WithNewFile("app.txt", "original app content").
		WithNewFile("other.txt", "untouched content")

	// Restamping changes every file's mtime while leaving content identical,
	// standing in for dedup handing Before and After physically different but
	// content-equal snapshots.
	restamped := baseDir.WithTimestamps(1700000000)

	// Precondition: the snapshot differ flags stat-only changes, so the
	// phantom entries exist for the merge to defend against. If this ever
	// fails, diffs became content-defined and this scenario is obsolete.
	diffEntries, err := baseDir.Diff(restamped).Entries(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, diffEntries)

	ours := restamped.
		WithNewFile("app.txt", "app edited in ours").
		Changes(baseDir)

	// The declared paths stay clean: content comparison sees only the real
	// edit, none of the phantom entries.
	modified, err := ours.ModifiedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app.txt"}, modified)
	added, err := ours.AddedPaths(ctx)
	require.NoError(t, err)
	require.Empty(t, added)

	theirs := baseDir.
		WithNewFile("added.txt", "added in theirs").
		Changes(baseDir)

	merged := ours.WithChangeset(theirs)

	modified, err = merged.ModifiedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app.txt"}, modified)
	added, err = merged.AddedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"added.txt"}, added)

	result := baseDir.WithChanges(merged)
	appContent, err := result.File("app.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "app edited in ours", appContent)
	addedContent, err := result.File("added.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "added in theirs", addedContent)
	otherContent, err := result.File("other.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "untouched content", otherContent)
	headContent, err := result.File(".git/HEAD").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "ref: refs/heads/master\n", headContent)
}

func (ChangesetSuite) TestFilter(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := core.NewQuery(c).Directory().WithNewFile("src/edit.txt", "old").WithNewFile("src/delete.txt", "delete").WithNewFile("docs/readme.txt", "docs")
	all := before.WithNewFile("src/edit.txt", "new").WithoutFile("src/delete.txt").WithNewFile("src/add.txt", "added").WithNewFile("docs/readme.txt", "new docs").Changes(before)
	selected := all.Filter(core.ChangesetFilterOpts{Include: []string{"src/**"}, Exclude: []string{"src/add.txt"}})
	added, err := selected.AddedPaths(ctx)
	require.NoError(t, err)
	require.Empty(t, added)
	removed, err := selected.RemovedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"src/delete.txt"}, removed)
	modified, err := selected.ModifiedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"src/edit.txt"}, modified)
	// Filtering retains unrelated baseline content, not just matching files.
	baseline, err := selected.Before().File("docs/readme.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "docs", baseline)
	after, err := selected.After().File("docs/readme.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "docs", after)
}

// Selecting a single deletion must not remove its siblings. Filtering both
// sides down to the selected path leaves the after side without the parent
// directory at all, and re-applying that selection to the complete baseline
// must treat it as one file removal, not a directory removal.
func (ChangesetSuite) TestFilterDeletionKeepsSiblings(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := core.NewQuery(c).Directory().WithNewFile("src/a.txt", "a").WithNewFile("src/b.txt", "b")
	all := before.WithoutFile("src/a.txt").WithNewFile("other.txt", "other").Changes(before)
	selected := all.Filter(core.ChangesetFilterOpts{Include: []string{"src/a.txt"}})

	removed, err := selected.RemovedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"src/a.txt"}, removed)
	added, err := selected.AddedPaths(ctx)
	require.NoError(t, err)
	require.Empty(t, added)

	entries, err := selected.After().Directory("src").Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b.txt"}, entries)

	applied, err := before.WithChanges(selected).Directory("src").Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b.txt"}, applied)

	// A directory that really is gone on the after side still reports as
	// removed, and applying the selection removes it.
	t.Run("whole directory", func(ctx context.Context, t *testctx.T) {
		before := core.NewQuery(c).Directory().WithNewFile("src/a.txt", "a").WithNewFile("src/b.txt", "b").WithNewFile("keep.txt", "keep")
		all := before.WithoutDirectory("src").WithNewFile("other.txt", "other").Changes(before)
		unfiltered, err := all.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"src/"}, unfiltered)
		selected := all.Filter(core.ChangesetFilterOpts{Include: []string{"src/**"}})
		removed, err := selected.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, unfiltered, removed)
		entries, err := before.WithChanges(selected).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"keep.txt"}, entries)
	})
}

func (ChangesetSuite) TestFilterRemovedDirectoryKeepsUnselectedEntries(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	before := core.NewQuery(c).Directory().WithNewFile("src/a.txt", "a").WithNewFile("src/b.txt", "b").
		WithNewFile("src/nested/c.txt", "c").WithNewFile("src/nested/d.txt", "d").
		WithNewDirectory("src/empty").WithNewFile("keep.txt", "keep")
	all := before.WithoutDirectory("src").WithNewFile("other.txt", "other").Changes(before)
	for _, tc := range []struct {
		name    string
		filter  core.ChangesetFilterOpts
		removed []string
		after   *core.Directory
	}{
		{
			name:    "include one file",
			filter:  core.ChangesetFilterOpts{Include: []string{"src/a.txt"}},
			removed: []string{"src/a.txt"},
			after:   before.WithoutFile("src/a.txt"),
		},
		{
			name:    "exclude siblings",
			filter:  core.ChangesetFilterOpts{Include: []string{"src/**"}, Exclude: []string{"src/b.txt", "src/nested", "src/empty"}},
			removed: []string{"src/a.txt"},
			after:   before.WithoutFile("src/a.txt"),
		},
		{
			name:    "nested file",
			filter:  core.ChangesetFilterOpts{Include: []string{"src/nested/c.txt"}},
			removed: []string{"src/nested/c.txt"},
			after:   before.WithoutFile("src/nested/c.txt"),
		},
		{
			name:    "whole subdirectory",
			filter:  core.ChangesetFilterOpts{Include: []string{"src/nested/**"}},
			removed: []string{"src/nested/"},
			after:   before.WithoutDirectory("src/nested"),
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			selected := all.Filter(tc.filter)
			removed, err := selected.RemovedPaths(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.removed, removed)
			equal, err := selected.After().Changes(tc.after).IsEmpty(ctx)
			require.NoError(t, err)
			require.True(t, equal, "filtered after must preserve unselected entries")
			equal, err = before.WithChanges(selected).Changes(tc.after).IsEmpty(ctx)
			require.NoError(t, err)
			require.True(t, equal, "applying the selection must preserve unselected entries")
		})
	}
}

// A merge conflict is reported by the call that asks for the merge, as before
// merges saved their operation.
func (ChangesetSuite) TestMergeConflictAtCall(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	seed := rand.Text()
	change := func(contents string) *core.Changeset {
		before := core.NewQuery(c).Directory().WithNewFile("data", "base "+seed+"\n")
		return before.WithNewFile("data", contents).Changes(before)
	}
	_, err := change("ours\n").WithChangeset(change("theirs\n")).ID(ctx)
	require.ErrorContains(t, err, "conflict")
}
