package core

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func (WorkspaceSuite) TestWorkspaceGitDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	daemon, url := gitService(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("base.txt", "base").WithNewFile("removed.txt", "remove me"))
	const upstreamURL = "https://example.com/upstream/repo.git"
	const upstreamPushURL = "ssh://git@example.com/upstream/repo.git"
	base := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: daemon}).
		WithRemote("upstream", upstreamURL, core.GitRepositoryWithRemoteOpts{PushURL: upstreamPushURL}).
		Head().AsWorkspace()
	baseSHA, err := base.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	// Check the remote backend directly, before commits switch to a local one.
	clean := workspaceGitDirectoryContainer(c, base)
	out, err := clean.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, baseSHA, strings.TrimSpace(out))
	assertWorkspaceFullCheckout(ctx, t, c, base, []string{baseSHA})
	out, err = clean.WithExec([]string{"git", "remote", "get-url", "origin"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, url, strings.TrimSpace(out))
	out, err = clean.WithExec([]string{"git", "remote", "get-url", "upstream"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, upstreamURL, strings.TrimSpace(out))
	out, err = clean.WithExec([]string{"git", "remote", "get-url", "--push", "upstream"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, upstreamPushURL, strings.TrimSpace(out))

	ws := base.WithNewFile("committed.txt", "agent commit").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "agent commit", workspaceCommitDate)
	}).
		WithNewFile("base.txt", "pending edit").
		WithoutFile("removed.txt").
		WithNewFile("untracked.txt", "pending addition")
	head, err := ws.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	entries, err := ws.Directory("/").Entries(ctx)
	require.NoError(t, err)
	require.NotContains(t, entries, ".git")
	require.NotContains(t, entries, ".git/")
	gitEntries, err := ws.Git().Directory().Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, gitEntries, "HEAD")
	require.Contains(t, gitEntries, "objects/")
	require.Contains(t, gitEntries, "index")
	require.NotContains(t, gitEntries, ".git", "return metadata contents, not a checkout")
	require.NotContains(t, gitEntries, ".git/")
	assertWorkspaceFullCheckout(ctx, t, c, ws, []string{head, baseSHA})

	// Explicit depth zero must use the same full retained checkout as the
	// metadata mount. The Go SDK omits zero-valued depth, so use GraphQL here.
	refID, err := ws.Git().Head().ID(ctx)
	require.NoError(t, err)
	var fullTree struct {
		Node struct {
			Tree struct{ ID core.ID }
		}
	}
	require.NoError(t, c.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on GitRef { tree(depth: 0, discardGitDir: false) { id } } } }`,
		Variables: map[string]any{"id": refID},
	}, &dagger.Response{Data: &fullTree}))
	publicCheckout := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedDirectory("/src", core.Ref[*core.Directory](core.NewQuery(c), fullTree.Node.Tree.ID)).WithWorkdir("/src")
	out, err = publicCheckout.WithExec([]string{"git", "log", "--format=%H"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{head, baseSHA}, strings.Fields(out))
	out, err = publicCheckout.WithExec([]string{"git", "remote", "get-url", "--push", "upstream"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, upstreamPushURL, strings.TrimSpace(out))

	ctr := workspaceGitDirectoryContainer(c, ws)
	out, err = ctr.WithExec([]string{"git", "log", "--format=%H"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{head, baseSHA}, strings.Fields(out))
	// Commits rebuild the repository engine-side; the origin remote survives.
	out, err = ctr.WithExec([]string{"git", "remote", "get-url", "origin"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, url, strings.TrimSpace(out))
	out, err = ctr.WithExec([]string{"git", "remote", "get-url", "upstream"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, upstreamURL, strings.TrimSpace(out))
	out, err = ctr.WithExec([]string{"git", "remote", "get-url", "--push", "upstream"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, upstreamPushURL, strings.TrimSpace(out))
	out, err = ctr.WithExec([]string{"git", "rev-parse", "--is-shallow-repository"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "false\n", out)
	out, err = ctr.WithExec([]string{"git", "status", "--porcelain"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, " M base.txt\n D removed.txt\n?? untracked.txt\n", out)
	_, err = ctr.WithExec([]string{"git", "bundle", "create", "/tmp/history.bundle", "HEAD"}).
		WithExec([]string{"git", "bundle", "verify", "/tmp/history.bundle"}).Sync(ctx)
	require.NoError(t, err)

	// Git can write into the mounted metadata, without changing the Workspace.
	_, err = ctr.WithExec([]string{"git", "add", "-A"}).
		WithExec([]string{"git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "container edit"}).Sync(ctx)
	require.NoError(t, err)
	again, err := ws.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, head, again)

	_, err = core.NewQuery(c).Directory().WithNewFile("file.txt", "no repository").AsWorkspace().Git().Directory().Entries(ctx)
	require.Error(t, err)
}

// Exercise the same internal result used by commits and saves. Selecting the
// public metadata view must not change the cached full checkout's root.
func assertWorkspaceFullCheckout(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace, history []string) {
	t.Helper()
	id, err := ws.ID(ctx)
	require.NoError(t, err)
	var result struct {
		Node struct {
			Git struct {
				Checkout struct{ ID core.ID } `json:"__checkout"`
			}
		}
	}
	require.NoError(t, c.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Workspace { git { __checkout { id } } } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &result}))
	checkout := core.Ref[*core.Directory](core.NewQuery(c), result.Node.Git.Checkout.ID)
	_, err = ws.Git().Directory().Entries(ctx)
	require.NoError(t, err)
	entries, err := checkout.Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, entries, ".git/")
	require.NotContains(t, entries, "HEAD", "checkout is not rooted at its metadata directory")
	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedDirectory("/src", checkout).WithWorkdir("/src")
	out, err := ctr.WithExec([]string{"git", "log", "--format=%H"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, history, strings.Fields(out))
	out, err = ctr.WithExec([]string{"git", "rev-parse", "--is-shallow-repository"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "false\n", out)
	out, err = ctr.WithExec([]string{"git", "status", "--porcelain"}).Stdout(ctx)
	require.NoError(t, err)
	require.Empty(t, out, "checkout excludes pending workspace edits")
}

func workspaceGitDirectoryContainer(c *dagger.Client, ws *core.Workspace) *core.Container {
	return core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedDirectory("/src", ws.Directory("/")).
		WithMountedDirectory("/src/.git", ws.Git().Directory()).
		WithWorkdir("/src")
}

func (WorkspaceSuite) TestWorkspaceGitDirectoryWorktree(ctx context.Context, t *testctx.T) {
	_, git := workspaceExportCheckout(ctx, t)
	const originURL = "https://example.com/origin/repo.git"
	git("remote", "add", "origin", originURL)
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "-b", "feature", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, "feature.txt"), []byte("feature"), 0o644))
	git("-C", linked, "add", ".")
	git("-C", linked, "commit", "-m", "feature")
	head := git("-C", linked, "rev-parse", "HEAD")
	// A staged edit must become an unstaged edit against the reconstructed HEAD.
	require.NoError(t, os.WriteFile(filepath.Join(linked, "base.txt"), []byte("dirty"), 0o644))
	git("-C", linked, "add", "base.txt")
	c := connect(ctx, t, dagger.WithWorkdir(linked))
	live := core.NewQuery(c).CurrentWorkspace()
	frozen := snapshotWorkspace(ctx, t, c, live)
	assertWorkspaceFullCheckout(ctx, t, c, frozen, strings.Fields(git("-C", linked, "log", "--format=%H")))
	for _, tc := range []struct {
		name string
		ws   *core.Workspace
	}{{"live", live}, {"snapshot", frozen}} {
		t.Logf("checking %s workspace", tc.name)
		ctr := workspaceGitDirectoryContainer(c, tc.ws)
		out, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, head, strings.TrimSpace(out))
		out, err = ctr.WithExec([]string{"git", "rev-list", "--count", "HEAD"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "2\n", out)
		out, err = ctr.WithExec([]string{"git", "status", "--porcelain"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, " M base.txt\n", out)
		// The host checkout's origin remote survives the canonical
		// reconstruction, so remote-aware tooling (gh, git fetch) can still
		// resolve the repository from the mounted metadata.
		out, err = ctr.WithExec([]string{"git", "remote", "get-url", "origin"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, originURL, strings.TrimSpace(out))
		// This is the nested CLI flow needed by tui-qa: capture a real Git
		// workspace, with no pointer back to the original host checkout.
		out, err = ctr.WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			With(daggerQuery(`{ currentWorkspace { snapshot { git { head { commit } } } } }`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"currentWorkspace":{"snapshot":{"git":{"head":{"commit":"`+head+`"}}}}}`, out)
	}
	// The metadata remains bound to the captured HEAD when the source advances.
	git("-C", linked, "commit", "-m", "later")
	out, err := workspaceGitDirectoryContainer(c, frozen).WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, head, strings.TrimSpace(out))
	require.NotEqual(t, head, git("-C", linked, "rev-parse", "HEAD"))
}

func (WorkspaceSuite) TestWorkspaceGitDirectoryOriginCredentials(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name   string
		origin string
		keep   bool
	}{
		{"https", "https://example.invalid/repo.git", true},
		{"ssh username", "ssh://git@example.invalid/repo.git", true},
		{"scp username", "git@example.invalid:repo.git", true},
		{"https password", "https://user:FAKE_REVIEW_TOKEN@example.invalid/repo.git", false},
		{"https username token", "https://FAKE_REVIEW_TOKEN@example.invalid/repo.git", false},
		{"ssh password", "ssh://git:FAKE_REVIEW_TOKEN@example.invalid/repo.git", false},
		{"malformed URL", "https://user:FAKE_REVIEW_TOKEN@bad%host/repo.git", false},
		{"query token", "https://example.invalid/repo.git?token=FAKE_REVIEW_TOKEN", false},
		{"fragment token", "https://example.invalid/repo.git#FAKE_REVIEW_TOKEN", false},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			root, git := workspaceExportCheckout(ctx, t)
			git("remote", "add", "origin", tc.origin)
			c := connect(ctx, t, dagger.WithWorkdir(root))
			config, err := core.NewQuery(c).CurrentWorkspace().Git().Directory().File("config").Contents(ctx)
			require.NoError(t, err)
			require.NotContains(t, config, "FAKE_REVIEW_TOKEN")
			if tc.keep {
				require.Contains(t, config, "url = "+tc.origin)
			} else {
				require.NotContains(t, config, `[remote "origin"]`)
			}
			// Omitting reconstruction metadata never changes the host's routing.
			require.Equal(t, tc.origin, git("config", "--get", "remote.origin.url"))
		})
	}
}

// The .git directory of a workspace has the tags of its checkout as they are when
// a client asks, though the commit it is at stays the same. What is uncommitted
// doesn't show in it.
func (WorkspaceSuite) TestWorkspaceGitDirectoryTags(ctx context.Context, t *testctx.T) {
	root, git := workspaceExportCheckout(ctx, t)
	git("branch", "-M", "main")
	git("tag", "light")
	git("tag", "-a", "-m", "first", "annotated")
	git("tag", "-a", "-m", "nested", "nested", "annotated")
	git("checkout", "-q", "-b", "side")
	git("commit", "-q", "--allow-empty", "-m", "side")
	git("tag", "side")
	git("checkout", "-q", "main")
	hostTags := func() map[string]string {
		tags := map[string]string{}
		for line := range strings.Lines(git("for-each-ref", "--merged=main", "--format=%(refname:lstrip=2) %(objectname)", "refs/tags")) {
			name, object, _ := strings.Cut(strings.TrimSpace(line), " ")
			tags[name] = object
		}
		return tags
	}
	read := func() (digest string) {
		t.Helper()
		// A client of its own, as each dagger invocation is.
		c := connect(ctx, t, dagger.WithWorkdir(root))
		ws := core.NewQuery(c).CurrentWorkspace()
		dir := ws.Git().Directory()
		require.Equal(t, hostTags(), gitDirTags(ctx, t, c, dir))
		// A workspace of the tag has it as the checkout does, and not at its commit.
		ofTag := ws.Git().Head().AsRepository().Tag("annotated").AsWorkspace().
			Git().Head().AsRepository().Uncommitted().After()
		require.Equal(t, hostTags()["annotated"], gitDirTags(ctx, t, c, ofTag.Directory(".git"))["annotated"])
		digest, err := dir.Digest(ctx)
		require.NoError(t, err)
		require.NoError(t, c.Close())
		return digest
	}
	require.Len(t, hostTags(), 3)
	first := read()
	require.NoError(t, os.WriteFile(filepath.Join(root, "base.txt"), []byte("dirty"), 0o644))
	require.Equal(t, first, read(), "an uncommitted edit")
	git("tag", "added")
	added := read()
	require.NotEqual(t, first, added)
	git("tag", "-f", "-a", "-m", "second", "annotated")
	annotated := read()
	require.NotEqual(t, added, annotated, "a tag made anew at the same commit")
	git("tag", "-d", "light", "added", "nested")
	require.NotEqual(t, annotated, read())
}

// What an engine-side commit, reset or pull stores of a workspace keeps the tags
// that only the workspace has, and finds those of the remote it began from.
func (WorkspaceSuite) TestWorkspaceGitDirectoryTagsOfCommits(ctx context.Context, t *testctx.T) {
	commit := func(ws *core.Workspace, name string) *core.Workspace {
		return ws.WithNewFile(name, name).With(func(ws *core.Workspace) *core.Workspace {
			return ws.WithCommit(ws.Git().Uncommitted(), name, workspaceCommitDate)
		})
	}
	reset := func(ws *core.Workspace, target string) *core.Workspace {
		return ws.WithReset(target, core.WorkspaceWithResetOpts{Hard: true})
	}

	t.Run("checkout", func(ctx context.Context, t *testctx.T) {
		root, git := workspaceExportCheckout(ctx, t)
		git("tag", "-a", "-m", "first", "first")
		git("commit", "-q", "--allow-empty", "-m", "second")
		git("tag", "second")
		first, second := git("rev-parse", "first"), git("rev-parse", "second")
		c := connect(ctx, t, dagger.WithWorkdir(root))
		ws := snapshotWorkspace(ctx, t, c, core.NewQuery(c).CurrentWorkspace())
		both := map[string]string{"first": first, "second": second}
		committed := commit(ws, "added.txt")
		require.Equal(t, both, gitDirTags(ctx, t, c, committed.Git().Directory()))
		back := reset(committed, "second")
		require.Equal(t, both, gitDirTags(ctx, t, c, back.Git().Directory()))
		require.Equal(t, map[string]string{"first": first}, gitDirTags(ctx, t, c, reset(back, "first").Git().Directory()))
		pulled, err := applyWorkspacePull(ctx, c, commit(ws, "ours.txt"), committed, nil, 100)
		require.NoError(t, err)
		require.Equal(t, both, gitDirTags(ctx, t, c, pulled.Git().Directory()))
	})

	t.Run("remote", func(ctx context.Context, t *testctx.T) {
		const hostname = "workspace-git-directory-tags"
		c := connect(ctx, t)
		serveGitDaemon(ctx, t, c, hostname, gitTagsRepoScript)
		listed := gitDirTags(ctx, t, c, gitTagsRepo(c, gitTagsRepoScript).Directory(".git"))
		delete(listed, "on-side")
		ws := core.NewQuery(c).Git("git://" + hostname + "/repo.git").Branch("main").AsWorkspace()
		require.Equal(t, listed, gitDirTags(ctx, t, c, ws.Git().Directory()))
		committed := commit(ws, "added.txt")
		require.Equal(t, listed, gitDirTags(ctx, t, c, committed.Git().Directory()))
		delete(listed, "v2")
		require.Equal(t, listed, gitDirTags(ctx, t, c, reset(committed, "v1").Git().Directory()))
	})
}

// A session can ask for the .git directory of its checkout and end without
// reading it. A later one that asks for the same directory finds that call, and
// reads its own checkout: the first may be gone.
func (WorkspaceSuite) TestWorkspaceGitDirectoryOfEndedSession(ctx context.Context, t *testctx.T) {
	first, git := workspaceExportCheckout(ctx, t)
	git("tag", "-a", "-m", "tag", "v1")
	tag := git("rev-parse", "v1")
	second := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.CopyFS(second, os.DirFS(first)))

	c := connect(ctx, t, dagger.WithWorkdir(first))
	_, err := core.NewQuery(c).CurrentWorkspace().Git().Directory().ID(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	require.NoError(t, os.RemoveAll(first))

	c = connect(ctx, t, dagger.WithWorkdir(second))
	dir := core.NewQuery(c).CurrentWorkspace().Git().Directory()
	require.Equal(t, map[string]string{"v1": tag}, gitDirTags(ctx, t, c, dir))
}

// A client can ask for the .git directory of its checkout and exit without reading
// it, while its session goes on. Another client of the session that asks for the
// same directory reads its own checkout.
func (WorkspaceSuite) TestWorkspaceGitDirectoryOfExitedClient(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := gitRepoBase(t, c).
		WithNewFile("file.txt", rand.Text()).
		WithExec([]string{"sh", "-c", "git add . && git commit -q -m init && git tag -a -m tag v1"})
	tag, err := base.WithExec([]string{"git", "rev-parse", "v1"}).Stdout(ctx)
	require.NoError(t, err)
	out, err := base.
		With(daggerQuery(`{ currentWorkspace { git { directory { id } } } }`)).
		WithExec([]string{"cp", "-a", "/work", "/elsewhere"}).
		WithExec([]string{"rm", "-rf", "/work/.git"}).
		WithWorkdir("/elsewhere").
		With(daggerQuery(`{ currentWorkspace { git { directory { file(path: "refs/tags/v1") { contents } } } } }`)).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, strings.TrimSpace(tag))
}

// The .git directory of a checkout is made once for every checkout that gives the
// same one, wherever it is and whatever else it holds: nothing of the second is
// packed. It is made in place of what the client packed, whose history isn't
// copied.
func (WorkspaceSuite) TestWorkspaceGitDirectoryShared(ctx context.Context, t *testctx.T) {
	first := newHostCheckout(ctx, t)
	first.commit(t, "a.txt", rand.Text())
	first.git("tag", "-a", "-m", "tag", "v1")
	second := hostCheckout{dir: filepath.Join(t.TempDir(), "elsewhere")}
	require.NoError(t, os.CopyFS(second.dir, os.DirFS(first.dir)))
	second.write(t, "a.txt", "edited")

	type answer struct {
		CurrentWorkspace struct {
			Git struct {
				Directory struct{ File struct{ Contents string } }
			}
		}
	}
	const query = `{ currentWorkspace { git { directory { file(path: "refs/tags/v1") { contents } } } } }`
	for i, checkout := range []hostCheckout{first, second} {
		got, spans := hostCheckoutQuery[answer](ctx, t, checkout, query)
		require.Equal(t, first.git("rev-parse", "v1"), strings.TrimSpace(got.CurrentWorkspace.Git.Directory.File.Contents))
		require.Equal(t, i == 0, slices.Contains(spans, "pack host git checkout"), "packed in session %d", i)
		require.Equal(t, i == 0, slices.Contains(spans, "materialize copy-on-write git checkout"), "checked out in session %d", i)
		require.NotContains(t, spans, "materialize local git checkout", "the history was copied")
	}
}
