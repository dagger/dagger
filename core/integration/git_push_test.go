package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/githttpauth"

	"dagger.io/dagger"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type gitPushReceipt struct {
	ID                                 core.ID
	Ref, PreviousSHA, SHA, Disposition string
}

func pushGitRef(ctx context.Context, c *dagger.Client, source *core.GitRef, destination *core.GitRepository, branch string, expected *string) (gitPushReceipt, error) {
	var response struct{ Node struct{ Push gitPushReceipt } }
	id, err := source.ID(ctx)
	if err != nil {
		return gitPushReceipt{}, err
	}
	var dest any
	if destination != nil {
		dest, err = destination.ID(ctx)
		if err != nil {
			return gitPushReceipt{}, err
		}
	}
	err = c.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!, $to: ID, $branch: String!, $expected: String) { node(id:$id) { ... on GitRef { push(to:$to, branch:$branch, expectedRemoteSha:$expected) { id ref previousSha sha disposition } } } }`,
		Variables: map[string]any{"id": id, "to": dest, "branch": branch, "expected": expected},
	}, &dagger.Response{Data: &response})
	return response.Node.Push, err
}

func pushRemoteSHA(ctx context.Context, t *testctx.T, c *dagger.Client, service *core.Service, url, ref string) string {
	t.Helper()
	out, err := core.NewQuery(c).Container().From(alpineImage).WithExec([]string{"apk", "add", "git"}).
		WithServiceBinding("remote", service).WithEnvVariable("CACHEBUST", rand.Text()).
		WithExec([]string{"git", "ls-remote", url, ref}).Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (GitSuite) TestPushWorkspaces(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	service, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "base"))
	_, err := service.Start(ctx)
	require.NoError(t, err)
	repo := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service})
	baseRef := repo.Branch("main")
	baseSHA, err := baseRef.CommitSHA(ctx)
	require.NoError(t, err)
	result, err := pushGitRef(ctx, c, baseRef, nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, "UP_TO_DATE", result.Disposition)
	require.Equal(t, "refs/heads/main", result.Ref)
	ws := baseRef.AsWorkspace().WithNewFile("committed", "yes").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "new commit", workspaceCommitDate)
	}).WithNewFile("pending", "not pushed")
	sha, err := ws.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	result, err = pushGitRef(ctx, c, ws.Git().Head(), repo, "main", nil)
	require.NoError(t, err)
	require.Equal(t, "FAST_FORWARD", result.Disposition)
	require.Equal(t, baseSHA, result.PreviousSHA)
	require.Equal(t, sha, result.SHA)
	defaulted, err := pushGitRef(ctx, c, ws.Git().Head(), nil, "default-url", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", defaulted.Disposition)
	require.Equal(t, sha, pushRemoteSHA(ctx, t, c, service, url, "refs/heads/main"))
	result, err = pushGitRef(ctx, c, ws.Git().Head(), repo, "main", nil)
	require.NoError(t, err)
	require.Equal(t, "UP_TO_DATE", result.Disposition, "push is not cached")
	exists, err := repo.Ref(sha).Tree().Exists(ctx, "pending")
	require.NoError(t, err)
	require.False(t, exists)
	// Loading the immutable receipt after the remote changes must not push again.
	_, err = pushGitRef(ctx, c, baseRef, repo, "main", nil)
	require.ErrorContains(t, err, "rejected")
	forced, err := pushGitRef(ctx, c, baseRef, repo, "main", &sha)
	require.NoError(t, err)
	require.Equal(t, "FORCED", forced.Disposition)
	var loaded struct{ Node gitPushReceipt }
	require.NoError(t, c.Do(ctx, &dagger.Request{Query: `query($id:ID!) { node(id:$id) { ... on GitPushResult { ref previousSha sha disposition } } }`, Variables: map[string]any{"id": result.ID}}, &dagger.Response{Data: &loaded}))
	require.Equal(t, sha, loaded.Node.SHA)
	require.Equal(t, baseSHA, pushRemoteSHA(ctx, t, c, service, url, "refs/heads/main"), "loading receipt must not repeat the push")
	// Empty and null both use ordinary push rules: create, no-op, or fast-forward.
	empty := ""
	created, err := pushGitRef(ctx, c, ws.Git().Head(), repo, "feature/new", &empty)
	require.NoError(t, err)
	require.Equal(t, "CREATED", created.Disposition)
	require.Empty(t, created.PreviousSHA)
	repeated, err := pushGitRef(ctx, c, ws.Git().Head(), repo, "feature/new", &empty)
	require.NoError(t, err)
	require.Equal(t, "UP_TO_DATE", repeated.Disposition)
	_, err = pushGitRef(ctx, c, baseRef, repo, "feature/new", &empty)
	require.ErrorContains(t, err, "rejected", "an empty lease must not enable force")
	_, err = pushGitRef(ctx, c, baseRef, repo, "feature/new", &baseSHA)
	require.ErrorContains(t, err, "stale info")
	_, err = pushGitRef(ctx, c, ws.Git().Head(), repo, "feature/new", &baseSHA)
	require.ErrorContains(t, err, "stale lease", "up-to-date pushes must still enforce nonempty leases")
}

func (GitSuite) TestPushValidationAndIsolation(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	service, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "base"))
	repo := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service})
	base := repo.Branch("main")
	sha, err := base.CommitSHA(ctx)
	require.NoError(t, err)
	for _, branch := range []string{"--all", "main:other", "bad..ref", "refs/heads/", "a\nb"} {
		_, err := pushGitRef(ctx, c, base, repo, branch, nil)
		require.ErrorContains(t, err, "invalid push destination")
	}
	_, err = pushGitRef(ctx, c, repo.Ref(sha), repo, "", nil)
	require.ErrorContains(t, err, "explicit branch")
	// A directory-backed source may contain arbitrary checkout configuration.
	// The temporary push repository must not inherit it or run its hooks.
	dir := base.Tree().WithNewFile(".git/hooks/pre-push", "#!/bin/sh\nexit 1\n", core.DirectoryWithNewFileOpts{Permissions: 0o755}).
		WithNewFile(".git/config", "[core]\nrepositoryformatversion = 0\n[push]\nfollowTags = true\n[remote \"origin\"]\npushurl = file:///not-a-destination\n")
	local := dir.AsGit()
	_, err = pushGitRef(ctx, c, local.Head(), local, "main", nil)
	require.ErrorContains(t, err, "destination must be a remote")
	_, err = pushGitRef(ctx, c, local.Head(), nil, "main", nil)
	require.ErrorContains(t, err, "no remote URL")
	result, err := pushGitRef(ctx, c, local.Head(), repo, "isolated", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", result.Disposition)
	require.Equal(t, sha, result.SHA)
}

func (GitSuite) TestPushGoSDK(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	service, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "base"))
	_, err := service.Start(ctx)
	require.NoError(t, err)
	repo := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service})
	base := repo.Branch("main")
	baseSHA, err := base.CommitSHA(ctx)
	require.NoError(t, err)
	tip := base.AsWorkspace().WithNewFile("next", "next").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "next", workspaceCommitDate)
	}).Git().Head()
	tipSHA, err := tip.CommitSHA(ctx)
	require.NoError(t, err)
	opts := core.GitRefPushOpts{To: repo, Branch: "sdk", ExpectedRemoteSHA: ""}
	disposition, err := base.Push(opts).Disposition(ctx)
	require.NoError(t, err)
	require.Equal(t, core.GitPushDispositionCreated, disposition)
	disposition, err = tip.Push(opts).Disposition(ctx)
	require.NoError(t, err)
	require.Equal(t, core.GitPushDispositionFastForward, disposition)
	_, err = base.Push(opts).Disposition(ctx)
	require.ErrorContains(t, err, "rejected")
	opts.ExpectedRemoteSHA = tipSHA
	disposition, err = base.Push(opts).Disposition(ctx)
	require.NoError(t, err)
	require.Equal(t, core.GitPushDispositionForced, disposition)
	opts.ExpectedRemoteSHA = baseSHA
	disposition, err = tip.Push(opts).Disposition(ctx)
	require.NoError(t, err)
	require.Equal(t, core.GitPushDispositionFastForward, disposition)
}

func (GitSuite) TestPushHTTPAuth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	service, url := gitPushHTTPService(ctx, t, c)
	repo := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service, HTTPAuthUsername: "writer", HTTPAuthToken: core.NewQuery(c).SetSecret("push-token", "push-test-password")})
	base := repo.Branch("main")
	ws := base.AsWorkspace().WithNewFile("new", "new").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "HTTP push", workspaceCommitDate)
	})
	bad := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service, HTTPAuthUsername: "writer", HTTPAuthToken: core.NewQuery(c).SetSecret("push-wrong", "wrong-push-password")})
	_, err := pushGitRef(ctx, c, ws.Git().Head(), bad, "new", nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "wrong-push-password")
	result, err := pushGitRef(ctx, c, ws.Git().Head(), repo, "new", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", result.Disposition)
	listener, err := core.NewQuery(c).SocketListener(ctx)
	require.NoError(t, err)
	srv, err := githttpauth.Serve(ctx, listener, func(_ context.Context, remote string) (string, string, error) {
		if remote != url {
			return "", "", fmt.Errorf("unexpected remote")
		}
		return "writer", "push-test-password", nil
	}, githttpauth.WithClient(c))
	require.NoError(t, err)
	defer srv.Close()
	dest := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service, HTTPAuthProvider: core.NewQuery(c).GitHTTPAuthProvider(listener.Socket())})
	result, err = pushGitRef(ctx, c, ws.Git().Head(), dest, "provider", nil)
	require.NoError(t, err)
	require.Equal(t, "refs/heads/provider", result.Ref)
	// Defaulting to the original remote retains explicit auth on a remote ref.
	result, err = pushGitRef(ctx, c, base, nil, "http-default", nil)
	require.NoError(t, err)
	require.Equal(t, "refs/heads/http-default", result.Ref)
	// Anonymous reads must not imply anonymous writes, nor inherit the source's token.
	anonymous := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service})
	_, err = pushGitRef(ctx, c, base, anonymous, "anonymous", nil)
	require.Error(t, err)
	// Routing metadata must not transfer source credentials, even when the
	// registered push URL happens to be the source's own authenticated remote.
	repoID, err := repo.ID(ctx)
	require.NoError(t, err)
	var routed any
	err = c.Do(ctx, &dagger.Request{
		Query: `query($repo: ID!, $url: String!) {
			node(id: $repo) { ... on GitRepository {
				withRemote(name: "origin", url: $url, pushUrl: $url) { branch(name: "main") {
					push(branch: "routing-is-not-auth") { disposition }
				} }
			} }
		}`,
		Variables: map[string]any{"repo": repoID, "url": url},
	}, &dagger.Response{Data: &routed})
	require.Error(t, err, "a push URL is not a credential grant")
	require.NotContains(t, err.Error(), "push-test-password")
	header := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service,
		HTTPAuthHeader: core.NewQuery(c).SetSecret("push-header", "Basic "+base64.StdEncoding.EncodeToString([]byte("writer:push-test-password")))})
	_, err = pushGitRef(ctx, c, base, header, "header", nil)
	require.NoError(t, err)
}

func gitPushHTTPService(ctx context.Context, t *testctx.T, c *dagger.Client) (*core.Service, string) {
	t.Helper()
	// Public upload-pack, authenticated receive-pack.
	dir := makeGitDir(c, core.NewQuery(c).Directory().WithNewFile("base", "base"), "main")
	dir = core.NewQuery(c).Container().From(alpineImage).WithExec([]string{"apk", "add", "git"}).WithDirectory("/repos", dir).
		WithExec([]string{"git", "--git-dir=/repos/repo.git", "config", "http.receivepack", "true"}).Directory("/repos")
	service, url := gitSmartHTTPServiceDirAuth(ctx, t, c, "", dir, "writer", core.NewQuery(c).SetSecret("push-password", "push-test-password"), true)
	url += "/repo.git"
	_, err := service.Start(ctx)
	require.NoError(t, err)
	return service, url
}

func (GitSuite) TestPushHTTPCallerCredentials(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	config := filepath.Join(workdir, "gitconfig")
	require.NoError(t, os.WriteFile(config, []byte("[credential]\nhelper = \"!f() { echo username=writer; echo password=push-test-password; }; f\"\n"), 0o600))
	// The source worktree's .git file points outside the test container. Run
	// the caller's credential helper from a valid, independent working directory.
	c := connect(ctx, t, dagger.WithWorkdir(workdir), dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", config))
	service, url := gitPushHTTPService(ctx, t, c)
	repo := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service})
	result, err := pushGitRef(ctx, c, repo.Branch("main"), nil, "implicit", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", result.Disposition)
}

func (GitSuite) TestPushCallerURLRewrite(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	config := filepath.Join(workdir, "gitconfig")
	require.NoError(t, os.WriteFile(config, nil, 0o600))
	c := connect(ctx, t, dagger.WithWorkdir(workdir), dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", config))
	fetchService, fetchURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "fetch"))
	_, err := fetchService.Start(ctx)
	require.NoError(t, err)
	pushService, pushURL := gitPushHTTPService(ctx, t, c)
	fetchRepo := core.NewQuery(c).Git(fetchURL, core.GitOpts{ExperimentalServiceHost: fetchService})
	commit := func(repo *core.GitRepository) *core.GitRef {
		return repo.Branch("main").AsWorkspace().WithNewFile("change", "committed").With(func(ws *core.Workspace) *core.Workspace {
			return ws.WithCommit(ws.Git().Uncommitted(), "push rewrite", workspaceCommitDate)
		}).Git().Head()
	}
	head := commit(fetchRepo)
	sha, err := head.CommitSHA(ctx)
	require.NoError(t, err)
	// A registered origin without a push URL, as a checkout's own
	// remote.origin.url reads back: git rewrites it for push, and so must we.
	registered := commit(fetchRepo.WithRemote("origin", fetchURL))
	registeredSHA, err := registered.CommitSHA(ctx)
	require.NoError(t, err)
	// The fetch transport needs no credentials, while the rewritten push URL
	// requires the caller's HTTP helper. Routing must happen before auth setup.
	configText := fmt.Sprintf("[url %q]\n pushInsteadOf = %s\n[credential]\n helper = \"!f() { echo username=writer; echo password=push-test-password; }; f\"\n", pushURL, fetchURL)
	require.NoError(t, os.WriteFile(config, []byte(configText), 0o600))
	for _, tc := range []struct {
		name string
		head *core.GitRef
		sha  string
		to   *core.GitRepository
	}{
		{name: "implicit", head: head, sha: sha},
		{name: "registered", head: registered, sha: registeredSHA},
		// No explicit service/auth capability: use owner push routing just
		// like an explicit HTTPS destination supplied by a contributor tool.
		{name: "explicit", head: head, sha: sha, to: core.NewQuery(c).Git(fetchURL)},
	} {
		branch := "rewrite-" + tc.name
		result, err := pushGitRef(ctx, c, tc.head, tc.to, branch, nil)
		require.NoError(t, err, tc.name)
		require.Equal(t, "CREATED", result.Disposition, tc.name)
		require.Equal(t, tc.sha, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/"+branch), tc.name)
		require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/"+branch), tc.name)
	}
}

func (GitSuite) TestPushCapturedDestination(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	fetchService, fetchURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "fetch"))
	pushService, pushURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "divergent push history"))
	_, err := fetchService.Start(ctx)
	require.NoError(t, err)
	_, err = pushService.Start(ctx)
	require.NoError(t, err)
	fetchRepo := core.NewQuery(c).Git(fetchURL, core.GitOpts{ExperimentalServiceHost: fetchService})
	fetchSHA, err := fetchRepo.Branch("main").CommitSHA(ctx)
	require.NoError(t, err)
	pushSHA := pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/main")

	checkout := core.NewQuery(c).Container().From(golangImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithServiceBinding("fetch", fetchService).
		WithExec([]string{"git", "clone", fetchURL, "/work"}).
		WithWorkdir("/work").
		WithExec([]string{"git", "config", "remote.origin.pushurl", pushURL})
	// The capture's owner exits before this recipe is restored by the outer
	// client. Routing data must survive without carrying any authorization.
	recipe, err := sink.captureShellRecipe(ctx, t, checkout, `llm | with-workspace --workspace $(current-workspace | snapshot)`)
	require.NoError(t, err)
	frozen := core.Ref[*core.LLM](core.NewQuery(c), core.ID(strings.TrimSpace(recipe))).Workspace()
	head, err := frozen.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, fetchSHA, head, "push URL must not change the fetch source")
	// Exercise propagation through both commit and pull repository rebuilds.
	committed := frozen.WithNewFile("new", "committed").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "commit before push", workspaceCommitDate)
	})
	updated := snapshotWorkspace(ctx, t, c, frozen.WithCommitsFrom(committed))
	sha, err := updated.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	_, err = pushGitRef(ctx, c, updated.Git().Head(), nil, "main", nil)
	require.ErrorContains(t, err, "rejected", "default push must reach the divergent push remote, not the fetch remote")
	require.Equal(t, fetchSHA, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/main"))
	require.Equal(t, pushSHA, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/main"))
	result, err := pushGitRef(ctx, c, updated.Git().Head(), nil, "new-branch", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", result.Disposition)
	require.Equal(t, sha, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/new-branch"))
	require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/new-branch"))
	_, err = pushGitRef(ctx, c, updated.Git().Head(), fetchRepo, "explicit", nil)
	require.NoError(t, err)
	require.Equal(t, sha, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/explicit"))
	require.Empty(t, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/explicit"))

	// Git pushes to every configured pushurl, but capture retains only the
	// first: a push routes to one destination. An explicit to remains usable.
	multiRecipe, err := sink.captureShellRecipe(ctx, t,
		checkout.WithExec([]string{"git", "config", "--add", "remote.origin.pushurl", fetchURL}),
		`llm | with-workspace --workspace $(current-workspace | snapshot)`)
	require.NoError(t, err)
	multi := core.Ref[*core.LLM](core.NewQuery(c), core.ID(strings.TrimSpace(multiRecipe))).Workspace()
	multiHead, err := multi.Git().Head().CommitSHA(ctx)
	require.NoError(t, err)
	_, err = pushGitRef(ctx, c, multi.Git().Head(), nil, "multiple", nil)
	require.NoError(t, err)
	require.Equal(t, multiHead, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/multiple"))
	require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/multiple"))
	_, err = pushGitRef(ctx, c, multi.Git().Head(), fetchRepo, "multiple-explicit", nil)
	require.NoError(t, err)

	// A registered remote can be pushed to by name, without an explicit to.
	pushByName := func(source *core.GitRef, remote, branch string) (gitPushReceipt, error) {
		var response struct{ Node struct{ Push gitPushReceipt } }
		id, err := source.ID(ctx)
		require.NoError(t, err)
		err = c.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!, $remote: String!, $branch: String!) { node(id:$id) { ... on GitRef { push(remote:$remote, branch:$branch) { id ref previousSha sha disposition } } } }`,
			Variables: map[string]any{"id": id, "remote": remote, "branch": branch},
		}, &dagger.Response{Data: &response})
		return response.Node.Push, err
	}
	mirror := fetchRepo.WithRemote("mirror", fetchURL, core.GitRepositoryWithRemoteOpts{PushURL: pushURL}).Branch("main")
	named, err := pushByName(mirror, "mirror", "named-remote")
	require.NoError(t, err)
	require.Equal(t, "CREATED", named.Disposition)
	require.Equal(t, fetchSHA, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/named-remote"))
	require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/named-remote"))
	// Unregistered names fail closed rather than guessing a destination.
	_, err = pushByName(mirror, "unknown", "named-unknown")
	require.ErrorContains(t, err, "no remote named")
	require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/named-unknown"))
	require.Empty(t, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/named-unknown"))

	// Omitting pushUrl replaces any previous override and falls back to the
	// registered URL, including when origin replaces a remote backend's URL.
	for _, remote := range []string{"origin", "mirror"} {
		fallback := fetchRepo.WithRemote(remote, fetchURL, core.GitRepositoryWithRemoteOpts{PushURL: fetchURL}).
			WithRemote(remote, pushURL).Branch("main")
		branch := "fallback-" + remote
		_, err := pushByName(fallback, remote, branch)
		require.NoError(t, err)
		require.Equal(t, fetchSHA, pushRemoteSHA(ctx, t, c, pushService, pushURL, "refs/heads/"+branch))
		require.Empty(t, pushRemoteSHA(ctx, t, c, fetchService, fetchURL, "refs/heads/"+branch))
	}
}
