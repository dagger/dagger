package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const workspaceRegressionTimeout = 30 * time.Second

// These tests define the source-backed Workspace contract. A Workspace has a
// private source backend internally, but callers only see Workspace behavior:
// filesystem reads, git state, module/config behavior, and functional updates.

// TestSyntheticWorkspaceSourceIsPrivateInSchema asserts that the backend source
// is an implementation detail. The schema should expose constructors and
// behavior, not a public backend enum or source-discriminator field.
func (WorkspaceSuite) TestSyntheticWorkspaceSourceIsPrivateInSchema(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	res, err := testutil.QueryWithClient[syntheticWorkspaceSchemaResult](c, t, `{
		workspace: __type(name: "Workspace") {
			fields {
				name
			}
		}
		directory: __type(name: "Directory") {
			fields {
				name
			}
		}
		gitRef: __type(name: "GitRef") {
			fields {
				name
			}
		}
		schema: __schema {
			types {
				name
			}
		}
	}`, nil)
	require.NoError(t, err)

	requireGraphQLField(t, res.Directory.Fields, "asWorkspace")
	requireGraphQLField(t, res.GitRef.Fields, "asWorkspace")
	requireGraphQLField(t, res.Workspace.Fields, "withNewFile")
	requireGraphQLField(t, res.Workspace.Fields, "withNewDirectory")
	requireGraphQLField(t, res.Workspace.Fields, "withDirectory")
	requireGraphQLField(t, res.Workspace.Fields, "withChanges")
	requireGraphQLField(t, res.Workspace.Fields, "changes")

	for _, field := range []string{"backend", "backendKind", "source", "sourceKind", "workspaceSource", "hostPath", "rootfs", "clientID", "clientId"} {
		requireNoGraphQLField(t, res.Workspace.Fields, field)
	}
	requireNoGraphQLType(t, res.Schema.Types, "WorkspaceSource")
	requireNoGraphQLType(t, res.Schema.Types, "WorkspaceBackend")
}

// TestDirectoryBackedSyntheticWorkspaceUsesSourceContent asserts the core
// caller contract for Directory.asWorkspace: the supplied Directory is the
// workspace source. Filesystem APIs resolve from cwd, absolute paths resolve
// from the source root, and filters run against source content rather than a
// host workspace.
func (WorkspaceSuite) TestDirectoryBackedSyntheticWorkspaceUsesSourceContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := syntheticWorkspaceSource(c).AsWorkspace(core.DirectoryAsWorkspaceOpts{
		Cwd: "/app/nested",
	})

	cwd, err := ws.Cwd(ctx)
	require.NoError(t, err)
	require.Equal(t, "/app/nested", cwd)

	leaf, err := ws.File("leaf.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "leaf", leaf)

	root, err := ws.File("/README.md").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "root readme", root)

	found, err := ws.FindUp(ctx, "workspace.marker")
	require.NoError(t, err)
	require.Equal(t, "/workspace.marker", found)

	filtered, err := ws.Directory("/app", core.WorkspaceDirectoryOpts{Gitignore: true}).Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, filtered, "main.txt")
	requireEntry(t, filtered, "nested")
	requireNoEntry(t, filtered, "debug.log")

	unfiltered, err := ws.Directory("/app").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, unfiltered, "debug.log")
}

// TestGitRefBackedSyntheticWorkspaceUsesSelectedRef asserts the git-source
// contract: GitRef.asWorkspace keeps the selected ref as the source of truth.
// Filesystem reads come from that ref, ignored files that were never committed
// are absent, and workspace.git reports clean git state without depending on a
// materialized .git directory.
func (WorkspaceSuite) TestGitRefBackedSyntheticWorkspaceUsesSelectedRef(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ref := syntheticWorkspaceGitRef(ctx, t, c)
	refID, err := ref.ID(ctx)
	require.NoError(t, err)

	loadedRef := core.Ref[*core.GitRef](core.NewQuery(c), refID)
	commit, err := loadedRef.CommitSHA(ctx)
	require.NoError(t, err)

	ws := loadedRef.AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: "/app"})

	cwd, err := ws.Cwd(ctx)
	require.NoError(t, err)
	require.Equal(t, "/app", cwd)

	main, err := ws.File("main.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "app main", main)

	root, err := ws.File("/README.md").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "root readme", root)

	filtered, err := ws.Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true}).Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, filtered, "main.txt")
	requireNoEntry(t, filtered, "debug.log")

	unfiltered, err := ws.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireNoEntry(t, unfiltered, "debug.log")

	head, err := ws.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(commit), strings.TrimSpace(head))

	empty, err := ws.Git().Uncommitted().IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)
}

func (WorkspaceSuite) TestValueBackedWorkspaceLoadsModulesFromTree(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const gitAgentDoc = "Agent loaded from the GitRef workspace tree."
	source := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.git-agent]\nsource = \"./modules/git-agent\"\n").
		WithNewFile("modules/git-agent/dagger.json", `{"name":"git-agent","engineVersion":"v1.0.0-beta.20","sdk":"dang"}`).
		WithNewFile("modules/git-agent/main.dang", `type GitAgent {
  agent(base: LLM!): LLM! @agent {
    base.withTools(currentNode)
  }

  """`+gitAgentDoc+`"""
  fromGit(): String! {
    "git"
  }

  verify: Void @check {
    null
  }

  generate(workdir: Directory! @defaultPath(path: ".")): Changeset! @generate {
    workdir.withNewFile("generated.txt", "generated").changes(workdir)
  }

  web: Service! @up {
    container.from("nginx:alpine").asService
  }

  sandbox: Container! {
    container.from("alpine")
  }
}
`)
	gitDaemon, repoURL := gitService(ctx, t, c, source)
	for _, tc := range []struct {
		name string
		ws   *core.Workspace
	}{
		{"directory", source.AsWorkspace()},
		{"git", core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head().AsWorkspace()},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			ws := tc.ws
			modules, err := ws.Modules(ctx)
			require.NoError(t, err)
			require.Len(t, modules, 1)
			name, err := modules[0].Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "git-agent", name)

			composed, err := composeArtifactAgents(ctx, c, ws, nil)
			require.NoError(t, err)
			tools, err := composed.Tools(ctx)
			require.NoError(t, err)
			require.Contains(t, tools, "## fromGit")
			require.Contains(t, tools, gitAgentDoc)

			checks, err := ws.Artifacts().FilterTypes([]string{"Check"}).WithoutURI("**/stale").Items(ctx)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			checkName, err := checks[0].URI(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#GitAgent.verify", checkName)

			generators, err := ws.Artifacts().FilterTypes([]string{"Generator"}).Items(ctx)
			require.NoError(t, err)
			require.Len(t, generators, 1)
			generatorName, err := generators[0].URI(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#GitAgent.generate", generatorName)

			services, err := ws.Artifacts().FilterTypes([]string{"Service"}).Items(ctx)
			require.NoError(t, err)
			require.Len(t, services, 1)
			serviceName, err := services[0].URI(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#GitAgent.web", serviceName)

			terminals, err := ws.Artifacts().FilterTypes([]string{"Container", "Directory"}).Items(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, terminals)

			passed, err := artifactValue[*core.Check](ctx, t, c, &checks[0]).Pass(ctx)
			require.NoError(t, err)
			require.True(t, passed)
		})
	}
}

// A frozen workspace's modules load at once, as a live workspace's do. Their Git
// server answers for one only once it has been asked for the other too, so
// loading one after the other can't load both.
func (WorkspaceSuite) TestValueBackedWorkspaceLoadsModulesConcurrently(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	module := func(name, object string) *core.Directory {
		return core.NewQuery(c).Directory().
			WithNewFile("dagger-module.toml", "name = \""+name+"\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile("main.dang", "type "+object+" {\n  pub verify: Void @check { null }\n}\n")
	}
	svc := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		With(gitUserConfig).
		WithDirectory("/src/first", module("first", "First")).
		WithDirectory("/src/second", module("second", "Second")).
		WithExec([]string{"sh", "-ec", `
			for m in first second; do
				cd /src/$m
				git init -q
				git add .
				git commit -qm $m
				git clone -q --bare . /repos/$m.git
			done
		`}).
		// git daemon runs this for every request, with the repository second.
		// Once a request has waited in vain, every later one is refused, so
		// that no retry gets through.
		WithNewFile("/hook.sh", `#!/bin/sh
case "$2" in
*/first.git) own=first other=second ;;
*/second.git) own=second other=first ;;
*) exit 0 ;;
esac
touch /tmp/$own
for _ in $(seq 300); do
	test -e /tmp/failed && exit 1
	test -e /tmp/$other && exit 0
	sleep 0.1
done
touch /tmp/failed
echo "no request for $other.git while $own.git waited" >&2
exit 1
`, core.ContainerWithNewFileOpts{Permissions: 0755}).
		WithExposedPort(9418).
		WithDefaultArgs([]string{"git", "daemon", "--verbose", "--export-all", "--base-path=/repos", "--access-hook=/hook.sh"}).
		AsService()
	ip := startedServiceIP(ctx, t, c, svc)
	ws := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", fmt.Sprintf("[modules.first]\nsource = \"git://%[1]s/first.git\"\n[modules.second]\nsource = \"git://%[1]s/second.git\"\n", ip)).
		AsWorkspace()

	checks, err := ws.Artifacts().FilterTypes([]string{"Check"}).Items(ctx)
	require.NoError(t, err)
	var uris []string
	for _, check := range checks {
		uri, err := check.URI(ctx)
		require.NoError(t, err)
		uris = append(uris, uri)
	}
	// A module that failed to load is listed too, so the count wouldn't do.
	require.ElementsMatch(t, []string{"dag://#First.verify", "dag://#Second.verify"}, uris)
}

func (WorkspaceSuite) TestGitRefBackedSyntheticWorkspaceGeneratorLoadingIsBestEffort(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	source := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.good]
source = "./modules/good"

[modules.bad]
source = "./modules/bad"
`).
		WithNewFile("modules/good/dagger.json", `{"name":"good","engineVersion":"v1.0.0-beta.20","sdk":"dang"}`).
		WithNewFile("modules/good/main.dang", `type Good {
  generate(workdir: Directory! @defaultPath(path: ".")): Changeset! @generate {
    workdir.withNewFile("generated.txt", "generated").changes(workdir)
  }
}
`).
		WithNewFile("modules/bad/dagger.json", `{"name":"bad","engineVersion":"v1.0.0-beta.20","sdk":"dang"}`).
		WithNewFile("modules/bad/main.dang", "this is not valid Dang")
	gitDaemon, repoURL := gitService(ctx, t, c, source)
	ws := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Head().
		AsWorkspace()

	// Type filters keep load failures, so the broken module is reported
	// next to the generators that loaded.
	items, err := ws.Artifacts().FilterTypes([]string{"Generator"}).Items(ctx)
	require.NoError(t, err)
	var generators, loadFailures []string
	for _, item := range items {
		message, err := item.LoadError(ctx)
		require.NoError(t, err)
		if message != "" {
			loadFailures = append(loadFailures, message)
			continue
		}
		uri, err := item.URI(ctx)
		require.NoError(t, err)
		generators = append(generators, uri)
	}
	require.Equal(t, []string{"dag://#Good.generate"}, generators)
	require.Len(t, loadFailures, 1)
	require.Contains(t, loadFailures[0], `module "bad"`)

	// checks loads best-effort too, but reports a module it cannot load as a
	// check that fails rather than as an error (see
	// TestChecksReportUnloadableModules).
	checks, err := ws.Artifacts().FilterTypes([]string{"Check"}).Items(ctx)
	require.NoError(t, err)
	checkNames := make([]string, 0, len(checks))
	for _, check := range checks {
		checkName, err := check.URI(ctx)
		require.NoError(t, err)
		checkNames = append(checkNames, checkName)
	}
	require.Contains(t, checkNames, "dag://bad/load?type:Check=/bad/load")

	selected, err := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: []string{"good"}}).FilterTypes([]string{"Generator"}).Items(ctx)
	require.NoError(t, err)
	require.Len(t, selected, 1)
}

// TestGitRefBackedSyntheticWorkspaceRoundTripsFromID asserts the simplest ID
// contract for GitRef.asWorkspace: a workspace returned from a Git ref can be
// saved as an ID, loaded again, and still reads files from that Git ref.
func (WorkspaceSuite) TestGitRefBackedSyntheticWorkspaceRoundTripsFromID(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ref := syntheticWorkspaceGitRef(ctx, t, c)
	refID, err := ref.ID(ctx)
	require.NoError(t, err)

	controlCtx, cancel := context.WithTimeout(ctx, workspaceRegressionTimeout)
	defer cancel()

	loadedRef := core.Ref[*core.GitRef](core.NewQuery(c), refID)

	commit, err := loadedRef.CommitSHA(controlCtx)
	require.NoError(t, err)

	directMain, err := loadedRef.
		Tree(core.GitRefTreeOpts{DiscardGitDir: true}).
		File("app/main.txt").
		Contents(controlCtx)
	require.NoError(t, err, "direct GitRef.tree read should work before GitRef.asWorkspace ID round-trip")
	require.Equal(t, "app main", directMain)

	queryCtx, cancel := context.WithTimeout(ctx, workspaceRegressionTimeout)
	defer cancel()

	workspaceID, err := loadedRef.
		AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: "/app"}).
		ID(queryCtx)
	require.NoError(t, err)

	loaded := core.Ref[*core.Workspace](core.NewQuery(c), workspaceID)

	cwd, err := loaded.Cwd(queryCtx)
	require.NoError(t, err)
	require.Equal(t, "/app", cwd)

	main, err := loaded.File("main.txt").Contents(queryCtx)
	require.NoError(t, err)
	require.Equal(t, "app main", main)

	root, err := loaded.File("/README.md").Contents(queryCtx)
	require.NoError(t, err)
	require.Equal(t, "root readme", root)

	head, err := loaded.Git().Head().CommitSHA(queryCtx)
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(commit), strings.TrimSpace(head))

	empty, err := loaded.Git().Uncommitted().IsEmpty(queryCtx)
	require.NoError(t, err)
	require.True(t, empty)
}

// TestOverlayWorkspaceFunctionalWritesDoNotMutateBaseSource asserts the
// functional-write contract. Writing to a Workspace returns an overlay
// Workspace; the base source remains readable and unchanged.
func (WorkspaceSuite) TestOverlayWorkspaceFunctionalWritesDoNotMutateBaseSource(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ws := core.NewQuery(c).Directory().
		WithNewFile("app/base.txt", "base").
		AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/app"})

	before, err := ws.File("base.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "base", before)

	beforeEntries, err := ws.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, beforeEntries, "base.txt")
	requireNoEntry(t, beforeEntries, "new.txt")

	changed := ws.WithNewFile("base.txt", "changed")
	after, err := changed.File("base.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "changed", after)

	added := changed.WithNewFile("new.txt", "new")
	newFile, err := added.File("new.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "new", newFile)

	afterEntries, err := added.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, afterEntries, "base.txt")
	requireEntry(t, afterEntries, "new.txt")

	afterBase, err := ws.File("base.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "base", afterBase)

	afterBaseEntries, err := ws.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, afterBaseEntries, "base.txt")
	requireNoEntry(t, afterBaseEntries, "new.txt")
}

// TestOverlayWorkspaceFunctionalRemovesDoNotMutateBaseSource asserts the
// functional-remove contract mirrors Directory.withoutFile /
// Directory.withoutDirectory: removing from a Workspace returns an overlay
// Workspace whose reads reflect the removal, while the base source remains
// readable and unchanged.
func (WorkspaceSuite) TestOverlayWorkspaceFunctionalRemovesDoNotMutateBaseSource(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ws := core.NewQuery(c).Directory().
		WithNewFile("app/keep.txt", "keep").
		WithNewFile("app/drop.txt", "drop").
		WithNewFile("app/sub/inner.txt", "inner").
		AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/app"})

	withoutFile := ws.WithoutFile("drop.txt")
	fileEntries, err := withoutFile.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, fileEntries, "keep.txt")
	requireNoEntry(t, fileEntries, "drop.txt")

	removed, err := withoutFile.Changes(core.WorkspaceChangesOpts{From: ws}).RemovedPaths(ctx)
	require.NoError(t, err)
	require.Contains(t, removed, "drop.txt")

	withoutDir := ws.WithoutDirectory("sub")
	dirEntries, err := withoutDir.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, dirEntries, "keep.txt")
	requireNoEntry(t, dirEntries, "sub")

	// The base source is untouched by either removal.
	baseEntries, err := ws.Directory(".").Entries(ctx)
	require.NoError(t, err)
	requireEntry(t, baseEntries, "keep.txt")
	requireEntry(t, baseEntries, "drop.txt")
	requireEntry(t, baseEntries, "sub")
}

// TestOverlayWorkspaceWithoutFiles removes several files in one step, as
// Directory.withoutFiles does: relative paths resolve from the cwd, absolute
// ones from the root, and the parents they empty stay.
func (WorkspaceSuite) TestOverlayWorkspaceWithoutFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ws := core.NewQuery(c).Directory().
		WithNewFile("app/keep.txt", "keep").
		WithNewFile("app/drop.txt", "drop").
		WithNewFile("app/sub/inner.txt", "inner").
		WithNewFile("top.txt", "top").
		AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/app"})

	t.Run("cwd-relative and absolute paths", func(ctx context.Context, t *testctx.T) {
		removed := ws.WithoutFiles([]string{"drop.txt", "sub/inner.txt", "/top.txt", "missing.txt"})
		entries, err := removed.Directory(".").Entries(ctx)
		require.NoError(t, err)
		requireEntry(t, entries, "keep.txt")
		requireNoEntry(t, entries, "drop.txt")
		// Emptying a directory keeps it, as with Directory.withoutFiles.
		requireEntry(t, entries, "sub")
		subEntries, err := removed.Directory("sub").Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, subEntries)
		rootEntries, err := removed.Directory("/").Entries(ctx)
		require.NoError(t, err)
		requireNoEntry(t, rootEntries, "top.txt")

		paths, err := removed.WithWorkdir(".").Changes(core.WorkspaceChangesOpts{From: ws}).RemovedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"app/drop.txt", "app/sub/inner.txt", "top.txt"}, paths)

		// The base source is untouched.
		baseEntries, err := ws.Directory(".").Entries(ctx)
		require.NoError(t, err)
		requireEntry(t, baseEntries, "drop.txt")
	})

	t.Run("paths in a mount are removed from the mount", func(ctx context.Context, t *testctx.T) {
		mounted := ws.WithMountedDirectory("vendor", core.NewQuery(c).Directory().
			WithNewFile("lib.txt", "lib").
			WithNewFile("keep.txt", "kept"))
		removed := mounted.WithoutFiles([]string{"drop.txt", "vendor/lib.txt"})
		_, err := removed.File("vendor/lib.txt").Contents(ctx)
		require.Error(t, err)
		kept, err := removed.File("vendor/keep.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "kept", kept)
		// Only the workspace's own removal is pending.
		paths, err := removed.WithWorkdir(".").Changes(core.WorkspaceChangesOpts{From: mounted}).RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"app/drop.txt"}, paths)

		// The mount point itself is not a file to remove.
		_, err = mounted.WithoutFiles([]string{"drop.txt", "vendor"}).File("keep.txt").Contents(ctx)
		require.ErrorContains(t, err, "is a mount point and cannot be removed")
	})
}

// TestOverlayWorkspaceFunctionalWritesRoundTripFromID asserts that each
// functional write returns a real Workspace ID. Loading the ID should show the
// file introduced by that one write.
func (WorkspaceSuite) TestOverlayWorkspaceFunctionalWritesRoundTripFromID(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	baseDir := core.NewQuery(c).Directory().WithNewFile("base.txt", "base")
	baseWorkspace := baseDir.AsWorkspace()
	sourceDir := core.NewQuery(c).Directory().WithNewFile("nested.txt", "nested")
	changedDir := baseDir.WithNewFile("patched.txt", "patched")
	changes := changedDir.Changes(baseDir)

	for _, tc := range []struct {
		name  string
		apply func(*core.Workspace) *core.Workspace
		path  string
		want  string
	}{
		{
			name: "withNewFile",
			apply: func(ws *core.Workspace) *core.Workspace {
				return ws.WithNewFile("file.txt", "file")
			},
			path: "file.txt",
			want: "file",
		},
		{
			name: "withNewDirectory",
			apply: func(ws *core.Workspace) *core.Workspace {
				return ws.WithNewDirectory("dir", sourceDir)
			},
			path: "dir/nested.txt",
			want: "nested",
		},
		{
			name: "withChanges",
			apply: func(ws *core.Workspace) *core.Workspace {
				return ws.WithChanges(changes)
			},
			path: "patched.txt",
			want: "patched",
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			queryCtx, cancel := context.WithTimeout(ctx, workspaceRegressionTimeout)
			defer cancel()

			workspaceID, err := tc.apply(baseWorkspace).ID(queryCtx)
			require.NoError(t, err)

			loadCtx, cancel := context.WithTimeout(ctx, workspaceRegressionTimeout)
			defer cancel()

			got, err := core.Ref[*core.Workspace](core.NewQuery(c), workspaceID).
				File(tc.path).
				Contents(loadCtx)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestOverlayGitRefWorkspaceReportsOverlayAsUncommitted asserts how functional
// writes compose with git state: the overlay keeps the base ref's commit and
// reports the overlay as uncommitted workspace state.
func (WorkspaceSuite) TestOverlayGitRefWorkspaceReportsOverlayAsUncommitted(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ref := syntheticWorkspaceGitRef(ctx, t, c)
	refID, err := ref.ID(ctx)
	require.NoError(t, err)

	loadedRef := core.Ref[*core.GitRef](core.NewQuery(c), refID)
	commit, err := loadedRef.CommitSHA(ctx)
	require.NoError(t, err)
	baseCommit := strings.TrimSpace(commit)

	ws := loadedRef.AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: "/app"})

	cleanHead, err := ws.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, baseCommit, strings.TrimSpace(cleanHead))

	cleanEmpty, err := ws.Git().Uncommitted().IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, cleanEmpty)

	changed := ws.WithNewFile("overlay.txt", "overlay")
	overlayFile, err := changed.File("overlay.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "overlay", overlayFile)

	changedHead, err := changed.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, baseCommit, strings.TrimSpace(changedHead))

	changedEmpty, err := changed.Git().Uncommitted().IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, changedEmpty)
}

// TestChainedOverlayGitRefWorkspaceReportsAllOverlayChanges asserts that
// uncommitted state is cumulative over nested overlays. A Git-backed workspace
// with two functional writes should report both writes as uncommitted, not just
// the diff from the immediate parent overlay to the latest overlay.
func (WorkspaceSuite) TestChainedOverlayGitRefWorkspaceReportsAllOverlayChanges(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ref := syntheticWorkspaceGitRef(ctx, t, c)
	refID, err := ref.ID(ctx)
	require.NoError(t, err)

	queryCtx, cancel := context.WithTimeout(ctx, workspaceRegressionTimeout)
	defer cancel()

	changed := core.Ref[*core.GitRef](core.NewQuery(c), refID).
		AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: "/app"}).
		WithNewFile("a.txt", "a").
		WithNewFile("b.txt", "b")

	a, err := changed.File("a.txt").Contents(queryCtx)
	require.NoError(t, err)
	require.Equal(t, "a", a)

	b, err := changed.File("b.txt").Contents(queryCtx)
	require.NoError(t, err)
	require.Equal(t, "b", b)

	addedPaths, err := changed.Git().Uncommitted().AddedPaths(queryCtx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app/a.txt", "app/b.txt"}, addedPaths)
}

// TestSyntheticWorkspaceManagementAPIsDoNotDependOnHostState asserts that
// value workspaces read and build against their own snapshot rather than the
// caller's current session. Only export remains local-Git-specific.
func (WorkspaceSuite) TestSyntheticWorkspaceManagementAPIsDoNotDependOnHostState(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := syntheticWorkspaceSource(c).AsWorkspace()

	assertSyntheticWorkspaceListsAreEmpty(ctx, t, ws)

	updated := ws.WithModule("github.com/dagger/dagger/modules/wolfi@v0.20.2")
	added, err := updated.Changes(core.WorkspaceChangesOpts{From: ws}).AddedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"dagger.lock", "dagger.toml"}, added)

	modules, err := updated.Modules(ctx)
	require.NoError(t, err)
	require.Len(t, modules, 1)
	name, err := modules[0].Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "wolfi", name)

	baseModules, err := ws.Modules(ctx)
	require.NoError(t, err)
	require.Empty(t, baseModules)

	err = updated.Export(ctx)
	require.Error(t, err)
	require.ErrorContains(t, err, "cannot export a synthetic workspace")
}

// TestSyntheticWorkspaceFindUpValidatesNames asserts that Workspace.findUp
// searches for one path element while walking parents. Slash and parent
// segments would turn a name lookup into path traversal, but "." is kept as the
// current-directory sentinel used by existing SDK code.
func (WorkspaceSuite) TestSyntheticWorkspaceFindUpValidatesNames(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := syntheticWorkspaceSource(c).AsWorkspace(core.DirectoryAsWorkspaceOpts{
		Cwd: "/app/nested",
	})

	currentDir, err := ws.FindUp(ctx, ".")
	require.NoError(t, err)
	require.Equal(t, "/app/nested", currentDir)

	for _, name := range []string{"", "..", "../workspace.marker", "nested/leaf.txt", `nested\leaf.txt`} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			_, err := ws.FindUp(ctx, name)
			require.Error(t, err)
		})
	}
}

func syntheticWorkspaceSource(c *dagger.Client) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile(".gitignore", "*.log\nbuild/\n").
		WithNewFile("README.md", "root readme").
		WithNewFile("workspace.marker", "root marker").
		WithNewFile("root.log", "ignored").
		WithNewFile("build/root.bin", "ignored").
		WithNewFile("app/main.txt", "app main").
		WithNewFile("app/debug.log", "ignored").
		WithNewFile("app/nested/leaf.txt", "leaf")
}

func syntheticWorkspaceGitRef(ctx context.Context, t *testctx.T, c *dagger.Client) *core.GitRef {
	t.Helper()
	gitDaemon, repoURL := gitService(ctx, t, c, syntheticWorkspaceSource(c))
	return core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head()
}

func assertSyntheticWorkspaceListsAreEmpty(ctx context.Context, t *testctx.T, ws *core.Workspace) {
	t.Helper()

	checks, err := ws.Artifacts().FilterTypes([]string{"Check"}).Items(ctx)
	require.NoError(t, err)
	require.Empty(t, checks)

	generators, err := ws.Artifacts().FilterTypes([]string{"Generator"}).Items(ctx)
	require.NoError(t, err)
	require.Empty(t, generators)

	services, err := ws.Artifacts().FilterTypes([]string{"Service"}).Items(ctx)
	require.NoError(t, err)
	require.Empty(t, services)

	modules, err := ws.Modules(ctx)
	require.NoError(t, err)
	require.Empty(t, modules)

	envs, err := ws.EnvList(ctx)
	require.NoError(t, err)
	require.Empty(t, envs)
}

func requireGraphQLField(t require.TestingT, fields []graphqlField, name string) {
	if hasGraphQLField(fields, name) {
		return
	}
	require.Failf(t, "missing GraphQL field", "expected field %q in %v", name, graphqlFieldNames(fields))
}

func requireNoGraphQLField(t require.TestingT, fields []graphqlField, name string) {
	if !hasGraphQLField(fields, name) {
		return
	}
	require.Failf(t, "unexpected GraphQL field", "did not expect field %q in %v", name, graphqlFieldNames(fields))
}

func requireNoGraphQLType(t require.TestingT, types []graphqlType, name string) {
	for _, typ := range types {
		if typ.Name == name {
			require.Failf(t, "unexpected GraphQL type", "did not expect type %q in schema", name)
		}
	}
}

func hasGraphQLField(fields []graphqlField, name string) bool {
	for _, field := range fields {
		if field.Name == name {
			return true
		}
	}
	return false
}

func graphqlFieldNames(fields []graphqlField) []string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, field.Name)
	}
	return names
}

func requireEntry(t require.TestingT, entries []string, name string) {
	if hasWorkspaceEntry(entries, name) {
		return
	}
	require.Failf(t, "missing workspace entry", "expected %q in %v", name, entries)
}

func requireNoEntry(t require.TestingT, entries []string, name string) {
	if !hasWorkspaceEntry(entries, name) {
		return
	}
	require.Failf(t, "unexpected workspace entry", "did not expect %q in %v", name, entries)
}

func hasWorkspaceEntry(entries []string, name string) bool {
	for _, entry := range entries {
		if entry == name || entry == name+"/" {
			return true
		}
	}
	return false
}

type syntheticWorkspaceSchemaResult struct {
	Workspace graphqlType `json:"workspace"`
	Directory graphqlType `json:"directory"`
	GitRef    graphqlType `json:"gitRef"`
	Schema    struct {
		Types []graphqlType `json:"types"`
	} `json:"schema"`
}

type graphqlType struct {
	Name   string         `json:"name"`
	Fields []graphqlField `json:"fields"`
}

type graphqlField struct {
	Name string `json:"name"`
}

type directoryEntries struct {
	Entries []string `json:"entries"`
}

// TestGitRepositoryWorkspaceSelectsUncommittedConfig asserts that a dirty
// repository's workspace selects its config file from the files the
// uncommitted changes leave, not from head's.
func (WorkspaceSuite) TestGitRepositoryWorkspaceSelectsUncommittedConfig(ctx context.Context, t *testctx.T) {
	const (
		rootConfig = "[modules.probe]\nsource = \"./probe\"\nsettings.greeting = \"from-root\"\n"
		subConfig  = "[modules.probe]\nsource = \"../probe\"\nsettings.greeting = \"from-sub\"\n"
	)
	configFromSub := func(ctx context.Context, t *testctx.T, committed map[string]string, edit []string) string {
		c := connect(ctx, t)
		content := core.NewQuery(c).Directory().WithNewFile("sub/keep.txt", "keep")
		for path, contents := range committed {
			content = content.WithNewFile(path, contents)
		}
		repo := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithDirectory("/repo", content).
			WithWorkdir("/repo").
			WithExec([]string{"sh", "-ec", "git init && git add -A && git -c user.name=Test -c user.email=test@example.com commit -m initial"}).
			WithExec(edit).
			Directory("/repo").
			AsGit()
		config, err := repo.AsWorkspace(core.GitRepositoryAsWorkspaceOpts{Cwd: "sub"}).ConfigRead(ctx)
		require.NoError(t, err)
		return config
	}

	t.Run("an untracked nearer config is selected", func(ctx context.Context, t *testctx.T) {
		config := configFromSub(ctx, t,
			map[string]string{"dagger.toml": rootConfig},
			[]string{"sh", "-ec", "printf '%s' \"$0\" > sub/dagger.toml", subConfig})
		require.Contains(t, config, "from-sub")
	})

	t.Run("a removed nearer config is no longer selected", func(ctx context.Context, t *testctx.T) {
		config := configFromSub(ctx, t,
			map[string]string{"dagger.toml": rootConfig, "sub/dagger.toml": subConfig},
			[]string{"rm", "sub/dagger.toml"})
		require.Contains(t, config, "from-root")
	})
}
