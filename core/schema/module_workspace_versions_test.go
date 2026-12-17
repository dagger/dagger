package schema

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

// workspaceVersionsTest is a Git workspace an agent edits: a value workspace
// over a ref's tree, each edit a new version of it.
type workspaceVersionsTest struct {
	t   *testing.T
	e   *transferTestEngine
	ctx context.Context
}

// base is the workspace over files, without edits, as the ref's tree.
func (w workspaceVersionsTest) base(files map[string]string) dagql.ObjectResult[*core.Workspace] {
	w.t.Helper()
	selectors := []dagql.Selector{{Field: "directory"}}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		selectors = append(selectors, dagql.Selector{Field: "withNewFile", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(path)},
			{Name: "contents", Value: dagql.NewString(files[path])},
		}})
	}
	var root dagql.ObjectResult[*core.Directory]
	require.NoError(w.t, w.e.dag.Select(w.ctx, w.e.dag.Root(), &root, selectors...))

	repo := objectResult(w.t, w.e.dag, "versions-repo", &core.GitRepository{
		URL: dagql.NonNull(dagql.String("https://example.com/acme/repo")),
	})
	ref := objectResult(w.t, w.e.dag, "versions-ref", &core.GitRef{
		Repo: repo,
		Ref:  &gitutil.Ref{Name: "refs/heads/main", SHA: strings.Repeat("a", 40)},
	})
	ws := &core.Workspace{ConfigFile: "dagger.toml", Cwd: "."}
	ws.SetRootfs(root)
	ws.SetSource(&core.WorkspaceSourceGitRef{Ref: ref.Result})
	res := objectResult(w.t, w.e.dag, "versions-workspace", ws)
	identity, ok, err := ws.ContentIdentity(w.ctx)
	require.NoError(w.t, err)
	require.True(w.t, ok)
	res, err = res.WithContentDigest(w.ctx, identity)
	require.NoError(w.t, err)
	attached, err := w.e.cache.AttachResult(w.ctx, "agent-session", w.e.dag, res)
	require.NoError(w.t, err)
	return attached.(dagql.ObjectResult[*core.Workspace])
}

// edit is the version of ws an agent's write of path makes.
func (w workspaceVersionsTest) edit(ws dagql.ObjectResult[*core.Workspace], path, contents string) dagql.ObjectResult[*core.Workspace] {
	w.t.Helper()
	var edited dagql.ObjectResult[*core.Workspace]
	require.NoError(w.t, w.e.dag.Select(w.ctx, ws, &edited, dagql.Selector{Field: "withNewFile", Args: []dagql.NamedInput{
		{Name: "path", Value: dagql.NewString(path)},
		{Name: "contents", Value: dagql.NewString(contents)},
	}}))
	_, hasEdits := edited.Self().OverlayChanges()
	require.True(w.t, hasEdits, "an edit is kept on top of the ref's tree")
	return edited
}

// source is the module source at path in ws, read as the loader of a value
// workspace's modules reads it (anchored) or as any other caller does.
func (w workspaceVersionsTest) source(ws dagql.ObjectResult[*core.Workspace], path string, anchored bool) dagql.ObjectResult[*core.ModuleSource] {
	w.t.Helper()
	args := []dagql.NamedInput{{Name: "path", Value: dagql.NewString(path)}}
	if anchored {
		args = append(args, dagql.NamedInput{Name: "callAnchored", Value: dagql.Boolean(true)})
	}
	var src dagql.ObjectResult[*core.ModuleSource]
	require.NoError(w.t, w.e.dag.Select(w.ctx, ws, &src, dagql.Selector{Field: "moduleSource", Args: args}))
	return src
}

// identity is the content digest a source's result carries: its content
// identity, which loading a module from it is keyed by.
func (w workspaceVersionsTest) identity(src dagql.ObjectResult[*core.ModuleSource]) string {
	w.t.Helper()
	frame, err := src.ResultCall()
	require.NoError(w.t, err)
	require.NotEmpty(w.t, frame.ContentDigest(), "a source read from a Git workspace has a content identity")
	return frame.ContentDigest().String()
}

func (w workspaceVersionsTest) module(src dagql.ObjectResult[*core.ModuleSource]) dagql.ObjectResult[*core.Module] {
	w.t.Helper()
	var mod dagql.ObjectResult[*core.Module]
	require.NoError(w.t, w.e.dag.Select(w.ctx, src, &mod, dagql.Selector{Field: "asModule"}))
	return mod
}

var workspaceVersionsTestFiles = map[string]string{
	"dagger.toml":     "[modules.mod]\nsource = \"mod\"\n\n[modules.other]\nsource = \"other\"\n",
	"mod/dagger.json": `{"name":"mod","dependencies":[{"name":"dep","source":"../dep"}]}`,
	"mod/main.txt":    "mod",
	"dep/dagger.json": `{"name":"dep"}`,
	"dep/lib.txt":     "dep",

	"other/dagger.json": `{"name":"other"}`,
	"scratch/notes.txt": "notes",
}

// An agent's write of a file makes a new version of its workspace, and each
// version loads the workspace's modules. A module whose load reads the same
// in both versions is the same source in both, so it is loaded once: a write
// outside every module loads nothing again. Before, a source named the
// version it was read from, so every write loaded every module again, each
// with schemas of its own for its dependencies.
//
// What a load reads still decides: a write to a module's own files, to its
// config, or to a dependency's files makes it another source, and leaves the
// modules that read none of it as they were.
func TestModuleSourceIdentityHoldsAcrossWorkspaceVersions(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	w := workspaceVersionsTest{t: t, e: e, ctx: e.session(t, "agent")}

	first := w.edit(w.base(workspaceVersionsTestFiles), "scratch/notes.txt", "first")
	second := w.edit(first, "scratch/more.txt", "second")
	mod := w.identity(w.source(first, "/mod", true))
	other := w.identity(w.source(first, "/other", true))

	t.Run("a write outside the module", func(t *testing.T) {
		require.Equal(t, mod, w.identity(w.source(second, "/mod", true)), "the module's source is the one the version before read")
		loaded := w.module(w.source(first, "/mod", true))
		again := w.module(w.source(second, "/mod", true))
		require.True(t, again.HitCache(), "the module is the one the version before loaded")
		loadedID, ok := dagql.CacheResultNumber(loaded)
		require.True(t, ok)
		againID, ok := dagql.CacheResultNumber(again)
		require.True(t, ok)
		require.Equal(t, loadedID, againID)
	})

	t.Run("a write to the module's own files", func(t *testing.T) {
		edited := w.edit(second, "mod/main.txt", "changed")
		require.NotEqual(t, mod, w.identity(w.source(edited, "/mod", true)), "the module's files changed")
		require.Equal(t, other, w.identity(w.source(edited, "/other", true)), "another module's didn't")
		require.False(t, w.module(w.source(edited, "/mod", true)).HitCache(), "the module is loaded again")
	})

	t.Run("a write to a dependency's files", func(t *testing.T) {
		edited := w.edit(second, "dep/lib.txt", "changed")
		require.NotEqual(t, mod, w.identity(w.source(edited, "/mod", true)), "the module's dependency changed")
		require.Equal(t, other, w.identity(w.source(edited, "/other", true)), "another module doesn't depend on it")
	})

	t.Run("a write to the module's config", func(t *testing.T) {
		edited := w.edit(second, "mod/dagger.json", `{"name":"mod"}`)
		require.NotEqual(t, mod, w.identity(w.source(edited, "/mod", true)), "the module no longer has a dependency")
		require.Equal(t, other, w.identity(w.source(edited, "/other", true)), "another module's config didn't change")
	})

	t.Run("a write that restores the files", func(t *testing.T) {
		edited := w.edit(w.edit(second, "mod/main.txt", "changed"), "mod/main.txt", "mod")
		require.Equal(t, mod, w.identity(w.source(edited, "/mod", true)), "the module's files are what they were")
	})

	t.Run("a source read for any other caller", func(t *testing.T) {
		// Nothing says which workspace such a caller's calls act in, so the
		// source stays the version's: what its functions read through it,
		// they read from that version.
		require.NotEqual(t, w.identity(w.source(first, "/mod", false)), w.identity(w.source(second, "/mod", false)))
		require.NotEqual(t, mod, w.identity(w.source(first, "/mod", false)))
	})
}

// A module loaded once for several versions of a workspace holds the version
// that loaded it first. What a call reads of the workspace through it, a
// function's contextual directory or file, it reads from the workspace the
// call acts in: the one bound to the call, as an agent binds its own to its
// tool calls, or the one the function call it runs in carries, for a call a
// module's code makes. So a call made after a write reads what was written,
// from the module the write didn't load again.
func TestSharedModuleReadsTheWorkspaceItsCallActsIn(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	w := workspaceVersionsTest{t: t, e: e, ctx: e.session(t, "agent")}

	first := w.edit(w.base(workspaceVersionsTestFiles), "scratch/notes.txt", "first")
	second := w.edit(first, "scratch/notes.txt", "second")
	w.module(w.source(first, "/mod", true))
	mod := w.module(w.source(second, "/mod", true))
	require.True(t, mod.HitCache(), "the second version's module is the first's")
	src := mod.Self().ContextSource.Value.Self()

	contents := func(ctx context.Context, file dagql.AnyObjectResult) string {
		t.Helper()
		var got dagql.String
		require.NoError(t, e.dag.Select(ctx, file, &got, dagql.Selector{Field: "contents"}))
		return string(got)
	}
	directory := func(ctx context.Context) string {
		t.Helper()
		dir, err := src.LoadContextDir(ctx, e.dag, "/scratch", core.CopyFilter{})
		require.NoError(t, err)
		var file dagql.ObjectResult[*core.File]
		require.NoError(t, e.dag.Select(ctx, dir, &file, dagql.Selector{Field: "file", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("notes.txt")},
		}}))
		return contents(ctx, file)
	}
	file := func(ctx context.Context) string {
		t.Helper()
		f, err := src.LoadContextualFile(ctx, e.dag, "/scratch/notes.txt")
		require.NoError(t, err)
		return contents(ctx, f)
	}

	for _, tc := range []struct {
		name string
		read func(context.Context) string
	}{
		{"a contextual directory", directory},
		{"a contextual file", file},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, "second", tc.read(core.WorkspaceToContext(w.ctx, second)), "a call bound to the second version reads what it wrote")
			require.Equal(t, "first", tc.read(core.WorkspaceToContext(w.ctx, first)), "a call bound to the first version reads that version")

			// A call a module's code makes has no workspace bound to it:
			// the function call it runs in carries the one it acts in.
			caller := &core.FunctionCall{}
			caller.SetCallWorkspace(second)
			e.srv.enclosingFunctionCall = caller
			defer func() { e.srv.enclosingFunctionCall = nil }()
			require.Equal(t, "second", tc.read(w.ctx), "a call made by a function that acts in the second version reads it")
		})
	}
}

// The modules a value workspace installs are loaded with the settings its
// config gives them. A write to the config that changes a module's settings
// loads that module again, and leaves the others as they were; a write to
// the config that changes no entry loads nothing again.
func TestWorkspaceConfigWriteLoadsOnlyTheModulesItChanges(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	w := workspaceVersionsTest{t: t, e: e, ctx: e.session(t, "agent")}

	load := func(ws dagql.ObjectResult[*core.Workspace]) map[string]dagql.ObjectResult[*core.Module] {
		t.Helper()
		loaded, failures, err := (&workspaceSchema{}).workspaceOverlayModulesWithLoadFailures(w.ctx, ws, nil, core.ModuleLoadStrict)
		require.NoError(t, err)
		require.Empty(t, failures)
		mods := map[string]dagql.ObjectResult[*core.Module]{}
		for _, mod := range loaded {
			mods[mod.name] = mod.mod
		}
		require.Len(t, mods, 2)
		return mods
	}
	same := func(a, b dagql.ObjectResult[*core.Module]) bool {
		t.Helper()
		aID, ok := dagql.CacheResultNumber(a)
		require.True(t, ok)
		bID, ok := dagql.CacheResultNumber(b)
		require.True(t, ok)
		return aID == bID
	}

	first := w.edit(w.base(workspaceVersionsTestFiles), "scratch/notes.txt", "first")
	loaded := load(first)

	unrelated := load(w.edit(first, "scratch/more.txt", "second"))
	require.True(t, same(loaded["mod"], unrelated["mod"]), "a write outside the modules loads nothing again")
	require.True(t, same(loaded["other"], unrelated["other"]), "a write outside the modules loads nothing again")

	config := workspaceVersionsTestFiles["dagger.toml"]
	commented := load(w.edit(first, "dagger.toml", "# a comment\n"+config))
	require.True(t, same(loaded["mod"], commented["mod"]), "a write to the config that changes no entry loads nothing again")
	require.True(t, same(loaded["other"], commented["other"]), "a write to the config that changes no entry loads nothing again")

	changed := load(w.edit(first, "dagger.toml", strings.ReplaceAll(config, "source = \"other\"", "source = \"other\"\nlegacy-default-path = true")))
	require.True(t, same(loaded["mod"], changed["mod"]), "a write to another module's entry leaves this module as it was")
	require.False(t, same(loaded["other"], changed["other"]), "a write to a module's entry loads it again")

	// A legacy module reads its contextual arguments from the workspace's
	// root, which a call reads from the workspace it acts in: the root is no
	// part of the module either.
	legacy := w.edit(first, "dagger.toml", strings.ReplaceAll(config, "source = \"other\"", "source = \"other\"\nlegacy-default-path = true"))
	later := load(w.edit(legacy, "scratch/more.txt", "second"))
	require.True(t, same(changed["other"], later["other"]), "a write outside a legacy module loads nothing again")
}
