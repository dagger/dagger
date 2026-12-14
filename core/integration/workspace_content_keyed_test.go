package core

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// TestFilteredReadsAreContentKeyed asserts that a filtered read from a
// source-backed workspace is identified by the files it selects, not by the
// workspace root it came from. Two roots that differ only outside the
// selection must give reads that downstream work treats as the same input, the
// way host-backed reads already are; a change inside the selection must not.
// This is what lets CI reuse work for unchanged parts of a repository from one
// commit to the next.
func (WorkspaceSuite) TestFilteredReadsAreContentKeyed(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	reads := []struct {
		name string
		read func(*core.Workspace) *core.Directory
	}{
		{"include", func(ws *core.Workspace) *core.Directory {
			return ws.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"app/**"}})
		}},
		{"subpath include", func(ws *core.Workspace) *core.Directory {
			return ws.Directory("/app", core.WorkspaceDirectoryOpts{Include: []string{"**/*.txt"}})
		}},
		{"exclude", func(ws *core.Workspace) *core.Directory {
			return ws.Directory("/", core.WorkspaceDirectoryOpts{Exclude: []string{"other.txt", "linked/marker.txt", ".git"}})
		}},
	}

	backends := []struct {
		name string
		load func(*core.Directory) *core.Workspace
		// lazySubpath is whether a subpath read is left unevaluated until
		// used. A Git root carries a content digest, so a subpath read of it
		// is evaluated, and fails if the subpath is missing, when it is made.
		lazySubpath bool
	}{
		{"directory", func(src *core.Directory) *core.Workspace {
			return src.AsWorkspace()
		}, true},
		{"git", func(src *core.Directory) *core.Workspace {
			gitDaemon, repoURL := gitService(ctx, t, c, src)
			return core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head().AsWorkspace()
		}, false},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(ctx context.Context, t *testctx.T) {
			// Unique per run and backend, so neither earlier runs nor the other
			// backend's reads can satisfy the test.
			nonce := rand.Text()
			source := func(app, other string) *core.Directory {
				return core.NewQuery(c).Directory().
					WithNewFile("app/main.txt", nonce+app).
					WithNewFile("app/nested/leaf.txt", "leaf").
					WithSymlink("../main.txt", "app/nested/inner").
					WithSymlink("../other.txt", "linked/link").
					WithNewFile("linked/marker.txt", nonce+other).
					WithNewFile("other.txt", other)
			}
			baseWS := backend.load(source("", "a"))
			sameWS := backend.load(source("", "b"))
			changedWS := backend.load(source("changed", "a"))

			for _, read := range reads {
				t.Run(read.name, func(ctx context.Context, t *testctx.T) {
					first := uncachedDirectoryToken(ctx, t, c, read.read(baseWS))
					require.Equal(t, first, uncachedDirectoryToken(ctx, t, c, read.read(sameWS)),
						"a read whose selected files are unchanged must reuse work done on it")
					require.NotEqual(t, first, uncachedDirectoryToken(ctx, t, c, read.read(changedWS)),
						"a read whose selected files changed must not reuse work done on it")
				})
			}

			// This change leaves a subpath read without a filter as it was: a
			// view into the root, through which linked/link still reaches the
			// root's file. linked/marker.txt makes each root's linked differ,
			// so the check doesn't depend on how equal views are keyed.
			t.Run("link out of subpath", func(ctx context.Context, t *testctx.T) {
				for _, tc := range []struct {
					ws   *core.Workspace
					want string
				}{{baseWS, "a"}, {sameWS, "b"}} {
					contents, err := tc.ws.Directory("/linked").File("link").Contents(ctx)
					require.NoError(t, err)
					require.Equal(t, tc.want, contents)
				}
			})

			// A filtered read of a subpath the root doesn't have fails only
			// where it is used, so a caller can still handle it: exists reports
			// that the path is missing.
			t.Run("missing subpath", func(ctx context.Context, t *testctx.T) {
				if !backend.lazySubpath {
					t.Skip("this root evaluates subpath reads when they are made")
				}
				read := baseWS.Directory("/missing", core.WorkspaceDirectoryOpts{Include: []string{"**/*.txt"}})
				exists, err := read.Exists(ctx, "main.txt")
				require.NoError(t, err)
				require.False(t, exists)
			})

			t.Run("subpath name", func(ctx context.Context, t *testctx.T) {
				name, err := baseWS.Directory("/app").Name(ctx)
				require.NoError(t, err)
				require.Equal(t, "app/", name)
			})
		})
	}
}

// TestFilteredReadsAreContentKeyedWhenTheEmptyDirectoryHasADigest asserts that
// a filtered read of a Git root is still identified by the files it selects
// once the empty directory has a content digest. A read is a copy into the
// empty directory, which is one result for the whole engine. A copy into a
// directory that has a digest is keyed by the digests of that directory and of
// what it copies, which for a Git root is its commit, and a read must not take
// that key over the files it selects. Observing a directory gives it a content
// digest, and so does syncing it keyed by its content.
func (WorkspaceSuite) TestFilteredReadsAreContentKeyedWhenTheEmptyDirectoryHasADigest(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	_, err := core.NewQuery(c).Directory().Observed().ID(ctx)
	require.NoError(t, err)

	// Unique per run, so neither earlier runs' reads nor the other root's can
	// satisfy the test.
	nonce := rand.Text()
	token := func(other string) string {
		src := core.NewQuery(c).Directory().
			WithNewFile("app/main.txt", nonce).
			WithNewFile("other.txt", other)
		gitDaemon, repoURL := gitService(ctx, t, c, src)
		ws := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head().AsWorkspace()
		return uncachedDirectoryToken(ctx, t, c, ws.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"app/**"}}))
	}
	require.Equal(t, token("a"), token("b"),
		"a read whose selected files are unchanged must reuse work done on it")
}

// TestFilteredReadsOfEditedWorkspace asserts that a filtered read of an edited
// workspace holds what the same read of the edited tree does, whichever tree
// the engine makes it from: a read that selects nothing the edits touch is made
// from the unedited one.
func (WorkspaceSuite) TestFilteredReadsOfEditedWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nonce := rand.Text()
	src := core.NewQuery(c).Directory().
		WithNewFile("app/main.txt", nonce).
		WithNewFile("app/other.txt", "other").
		WithNewFile("docs/guide.md", "guide").
		WithNewFile("docs/old/page.md", "page").
		WithNewFile(".gitignore", "*.log\n")

	gitDaemon, repoURL := gitService(ctx, t, c, src)
	head := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head()

	type edit struct {
		name string
		// ws edits the workspace and tree its files, in the same way.
		ws   func(*core.Workspace, *core.Directory) *core.Workspace
		tree func(*core.Directory) *core.Directory
	}
	changing := func(name string, tree func(*core.Directory) *core.Directory) edit {
		return edit{name, func(ws *core.Workspace, base *core.Directory) *core.Workspace {
			return ws.WithChanges(tree(base).Changes(base))
		}, tree}
	}
	edits := []edit{
		changing("modified file", func(d *core.Directory) *core.Directory {
			return d.WithNewFile("app/main.txt", "changed")
		}),
		changing("removed directory", func(d *core.Directory) *core.Directory {
			return d.WithoutDirectory("docs/old")
		}),
		changing("added files", func(d *core.Directory) *core.Directory {
			return d.WithNewFile("added/new.txt", "new").WithNewFile("app/debug.log", "log").WithNewDirectory("added/empty")
		}),
		changing("file to symlink", func(d *core.Directory) *core.Directory {
			return d.WithoutFile("app/other.txt").WithSymlink("main.txt", "app/other.txt")
		}),
		changing("gitignore", func(d *core.Directory) *core.Directory {
			return d.WithNewFile(".gitignore", "*.md\n")
		}),
		// A change Git does not see, which a copy of the file carries.
		{
			"permissions",
			func(ws *core.Workspace, _ *core.Directory) *core.Workspace {
				return ws.WithNewFile("app/main.txt", nonce, core.WorkspaceWithNewFileOpts{Permissions: 0o600})
			},
			func(d *core.Directory) *core.Directory {
				return d.WithNewFile("app/main.txt", nonce, core.DirectoryWithNewFileOpts{Permissions: 0o600})
			},
		},
	}
	filters := []core.WorkspaceDirectoryOpts{
		{Include: []string{"app/main.txt"}},
		{Include: []string{"app/other.txt"}},
		{Include: []string{"app"}},
		{Include: []string{"app/**", "!app/main.txt"}},
		{Include: []string{"**/*.txt"}},
		{Include: []string{"docs/**"}},
		{Include: []string{"added/**"}},
		{Exclude: []string{"app"}},
		{Exclude: []string{"*", "!docs"}},
		{Exclude: []string{"app/main.txt", "added"}},
		{Include: []string{"app/**", "docs/**"}, Gitignore: true},
		{Gitignore: true},
	}

	for _, backend := range []struct {
		name string
		tree *core.Directory
		ws   *core.Workspace
	}{
		{"directory", src, src.AsWorkspace()},
		{"git", head.Tree(core.GitRefTreeOpts{DiscardGitDir: true}), head.AsWorkspace()},
	} {
		t.Run(backend.name, func(ctx context.Context, t *testctx.T) {
			for _, edit := range edits {
				t.Run(edit.name, func(ctx context.Context, t *testctx.T) {
					edited := edit.ws(backend.ws, backend.tree)
					plain := edit.tree(backend.tree).AsWorkspace()
					for _, filter := range filters {
						want, err := plain.Directory("/", filter).Digest(ctx)
						require.NoError(t, err)
						got, err := edited.Directory("/", filter).Digest(ctx)
						require.NoError(t, err)
						require.Equal(t, want, got, "include %v exclude %v gitignore %v", filter.Include, filter.Exclude, filter.Gitignore)
					}
				})
			}
		})
	}
}

// uncachedDirectoryToken mounts dir into an exec whose output is random, so two
// calls return the same token only when the second was a cache hit.
func uncachedDirectoryToken(ctx context.Context, t *testctx.T, c *dagger.Client, dir *core.Directory) string {
	t.Helper()
	out, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/src", dir).
		WithExec([]string{"sh", "-c", "ls -R /src >/dev/null && cat /proc/sys/kernel/random/uuid"}).
		Stdout(ctx)
	require.NoError(t, err)
	return out
}

// TestGitWorkspaceModulesAreContentKeyed asserts that a module loaded from a
// Git workspace, and a dependency it loads by relative path, are identified by
// their own files rather than by the commit they came from. A commit that
// changes nothing in a module must reuse the work done on it, as it does for a
// local checkout; a commit that changes the module's files must not, even a
// committed file an ignore rule matches. Otherwise every new commit of a
// repository would rebuild every module in it.
func (WorkspaceSuite) TestGitWorkspaceModulesAreContentKeyed(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Unique per run, so earlier runs' work can't satisfy the test.
	nonce := rand.Text()
	tokenFn := func(typeName string) string {
		return `
# ` + nonce + `
type ` + typeName + ` {
  pub token: String! @cache(policy: FunctionCachePolicy.Never) {
    Dagger.container.from("` + alpineImage + `")
      .withMountedDirectory("/src", currentModule.source)
      .withExec(["sh", "-c", "ls -R /src >/dev/null && cat /proc/sys/kernel/random/uuid"])
      .stdout
  }
`
	}
	repo := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.probe]
source = ".dagger/modules/probe"
`).
		WithNewFile("README.md", "first").
		WithNewFile(".dagger/modules/probe/dagger.json", `{"name":"probe","sdk":{"source":"dang"},"dependencies":[{"name":"dep","source":"../dep"}]}`).
		WithNewFile(".dagger/modules/probe/main.dang", tokenFn("Probe")+`
  pub depToken: String! @cache(policy: FunctionCachePolicy.Never) {
    dep.token
  }
}
`).
		WithNewFile(".dagger/modules/dep/dagger.json", `{"name":"dep","sdk":{"source":"dang"}}`).
		WithNewFile(".dagger/modules/dep/main.dang", tokenFn("Dep")+"}\n").
		// A Git tree holds committed files even where an ignore rule matches
		// them, so the dependency's change below is to such a file.
		WithNewFile(".dagger/modules/dep/.gitignore", "extra.txt\n")

	// Three commits: the base, one outside both modules, one in the dependency.
	history := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithDirectory("/repo", repo).
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-c", `set -e
git config --global user.email "root@localhost"
git config --global user.name "Test User"
git init -q -b main
git add -A && git commit -qm base && git tag base
echo second > README.md
git commit -qam outside && git tag outside
echo changed > .dagger/modules/dep/extra.txt
git add -f .dagger/modules/dep/extra.txt && git commit -qm dependency && git tag dependency
`}).
		Directory("/repo")
	remote := strings.TrimSuffix(workspaceSelectionRemoteRef(ctx, t, c, history), "@main")

	tokens := func(tag string) (probe, dep string) {
		t.Helper()
		call := func(fn string) string {
			out, err := core.NewQuery(c).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
				WithWorkdir("/empty").
				With(workspaceSelectionDaggerCall("-W", remote+"@"+tag, "probe", fn)).
				Stdout(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}
		return call("token"), call("dep-token")
	}

	baseProbe, baseDep := tokens("base")
	outsideProbe, outsideDep := tokens("outside")
	require.Equal(t, baseProbe, outsideProbe, "a commit outside the module must reuse work done on it")
	require.Equal(t, baseDep, outsideDep, "a commit outside the dependency must reuse work done on it")

	changedProbe, changedDep := tokens("dependency")
	require.Equal(t, baseProbe, changedProbe, "a commit in another module must reuse work done on this one")
	require.NotEqual(t, baseDep, changedDep, "a commit in the dependency must not reuse work done on it")
}
