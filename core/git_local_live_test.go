package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func liveGitCheckoutForTest(git dagql.ObjectResult[*WorkspaceGit]) *LiveGitCheckout {
	return &LiveGitCheckout{
		Git:       git,
		SessionID: "session",
		ClientID:  "client",
		Epoch:     "1",
		State: &gitsession.CheckoutMetadata{
			StateDigest: strings.Repeat("d", 64),
			HeadSha:     strings.Repeat("a", 40),
			HeadRef:     "refs/heads/main",
			Refs: []*gitsession.CheckoutRef{
				{Name: "refs/heads/main", Sha: strings.Repeat("a", 40)},
				{Name: "refs/tags/v1", Sha: strings.Repeat("b", 40), PeeledSha: strings.Repeat("a", 40)},
				// A name in another encoding than UTF-8, which Git allows.
				{Name: "refs/tags/v2-\xe9", Sha: strings.Repeat("a", 40)},
			},
			Remotes: []*gitsession.CheckoutRemote{{Name: "origin", Url: "https://example.com/repo"}},
			// A message in another encoding than UTF-8.
			HeadCommit: []byte("tree " + strings.Repeat("c", 40) + "\n\n\xe9\n"),
		},
	}
}

// A repository read from a live checkout keeps whose view of the checkout it is,
// and the workspace that the uncommitted changes are read through.
func TestLiveGitCheckoutPersistence(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "live-checkout")
	ctx, cache, srv := env.open(t)
	install := func(srv *dagql.Server) {
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	}
	install(srv)
	ws := env.attach(t, ctx, cache, srv, "workspace", &Workspace{ClientID: "client", hostPath: "/checkout"}).(dagql.ObjectResult[*Workspace])
	git := env.attach(t, ctx, cache, srv, "workspace-git", &WorkspaceGit{Workspace: ws}).(dagql.ObjectResult[*WorkspaceGit])
	checkout := liveGitCheckoutForTest(git)
	live, err := NewLiveGitRepository(checkout)
	require.NoError(t, err)
	repo := env.attach(t, ctx, cache, srv, "live-repo", live)
	repoID, gitID := persistedRowID(t, cache, repo), persistedRowID(t, cache, git)
	// A repository made of one of its refs, whose HEAD is that ref as it was then.
	pinned := live.CloneWithBackend(live.Backend)
	pinned.Remote.Head = &gitutil.Ref{Name: "refs/tags/v2-\xe9", SHA: strings.Repeat("9", 40)}
	pinnedListing, err := pinned.LoadStorageRemote(ctx)
	require.NoError(t, err)
	pinnedHead, err := pinnedListing.Lookup("HEAD")
	require.NoError(t, err)
	require.Equal(t, pinned.Remote.Head, pinnedHead)
	pinnedID := persistedRowID(t, cache, env.attach(t, ctx, cache, srv, "pinned-repo", pinned))
	require.Equal(t, map[string]uint64{
		"objectJSON.local.checkout.gitResultID": gitID,
	}, assertPersistedRefsMatchOwnership(t, ctx, cache, repo))

	for range 2 {
		ctx, cache, srv = env.restart(t, ctx, cache)
		install(srv)
		loaded, err := cache.LoadResultByResultID(ctx, env.session, srv, repoID)
		require.NoError(t, err)
		loadedRepo := loaded.Unwrap().(*GitRepository)
		restored := loadedRepo.Backend.(*LocalGitRepository).Checkout
		require.NotNil(t, restored)
		require.Equal(t, gitID, persistedRowID(t, cache, restored.Git))
		require.Equal(t, "/checkout", restored.Git.Self().Workspace.Self().HostPath())
		require.Equal(t, []string{checkout.SessionID, checkout.ClientID, checkout.Epoch}, []string{restored.SessionID, restored.ClientID, restored.Epoch})
		require.Equal(t, checkout.State, restored.State)
		listing, err := loadedRepo.LoadRemote(ctx)
		require.NoError(t, err)
		require.Equal(t, checkout.listing(), listing)

		loaded, err = cache.LoadResultByResultID(ctx, env.session, srv, pinnedID)
		require.NoError(t, err)
		listing, err = loaded.Unwrap().(*GitRepository).LoadStorageRemote(ctx)
		require.NoError(t, err)
		require.Equal(t, pinnedListing, listing)
		head, err := listing.Lookup("HEAD")
		require.NoError(t, err)
		require.Equal(t, pinnedHead, head)
	}
}

// A checkout's description comes back from a DagQL result as the client gave it.
func TestHostGitCheckoutEncoding(t *testing.T) {
	want := liveGitCheckoutForTest(dagql.ObjectResult[*WorkspaceGit]{}).State
	encoded, err := EncodeHostGitCheckout(want)
	require.NoError(t, err)
	got, err := decodeHostGitCheckout(encoded)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// What identifies a ref of a live checkout tells apart every view that what is
// uncommitted can differ in, and nothing else.
func TestLiveGitCheckoutDigestInputs(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "live-checkout-digest")
	ctx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	workspaceGit := func(name, hostPath string) dagql.ObjectResult[*WorkspaceGit] {
		ws := env.attach(t, ctx, cache, srv, name, &Workspace{ClientID: "client", hostPath: hostPath}).(dagql.ObjectResult[*Workspace])
		return env.attach(t, ctx, cache, srv, name+"-git", &WorkspaceGit{Workspace: ws}).(dagql.ObjectResult[*WorkspaceGit])
	}
	git := workspaceGit("workspace", "/checkout")
	inputs := func(checkout *LiveGitCheckout) []string {
		t.Helper()
		require.NoError(t, checkout.validate())
		// No edits, so there is no other result to count.
		got, err := checkout.DigestInputs(ctx, nil)
		require.NoError(t, err)
		return got
	}
	base := inputs(liveGitCheckoutForTest(git))
	require.Equal(t, base, inputs(liveGitCheckoutForTest(workspaceGit("same-workspace", "/checkout"))), "a client loads its workspace anew for each call")
	for name, change := range map[string]func(*LiveGitCheckout){
		"session":     func(checkout *LiveGitCheckout) { checkout.SessionID = "other" },
		"client":      func(checkout *LiveGitCheckout) { checkout.ClientID = "other" },
		"read epoch":  func(checkout *LiveGitCheckout) { checkout.Epoch = "2" },
		"ref state":   func(checkout *LiveGitCheckout) { checkout.State.StateDigest = strings.Repeat("e", 64) },
		"other place": func(checkout *LiveGitCheckout) { checkout.Git = workspaceGit("elsewhere", "/elsewhere") },
	} {
		other := liveGitCheckoutForTest(git)
		change(other)
		require.NotEqual(t, base, inputs(other), name)
	}

	for name, clear := range map[string]func(*LiveGitCheckout){
		"workspace": func(checkout *LiveGitCheckout) { checkout.Git = dagql.ObjectResult[*WorkspaceGit]{} },
		"client":    func(checkout *LiveGitCheckout) { checkout.ClientID = "" },
		"state":     func(checkout *LiveGitCheckout) { checkout.State.StateDigest = "" },
		"HEAD":      func(checkout *LiveGitCheckout) { checkout.State.HeadSha = "" },
	} {
		incomplete := liveGitCheckoutForTest(git)
		clear(incomplete)
		require.Error(t, incomplete.validate(), name)
	}
}

// A clone of a live repository, such as GitRef.asRepository makes, is published
// while refs of the repository are read. Attaching the clone's dependencies
// leaves the repository as it is.
func TestLiveGitRepositoryCloneAttachment(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "live-checkout-clone")
	ctx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	ws := env.attach(t, ctx, cache, srv, "workspace", &Workspace{ClientID: "client", hostPath: "/checkout"}).(dagql.ObjectResult[*Workspace])
	git := env.attach(t, ctx, cache, srv, "workspace-git", &WorkspaceGit{Workspace: ws}).(dagql.ObjectResult[*WorkspaceGit])
	repo, err := NewLiveGitRepository(liveGitCheckoutForTest(git))
	require.NoError(t, err)
	backend := repo.Backend.(*LocalGitRepository)
	before := backend.Checkout

	clone := repo.CloneWithBackend(repo.Backend)
	owned, err := clone.AttachDependencyResults(ctx, nil, func(res dagql.AnyResult) (dagql.AnyResult, error) { return res, nil })
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Same(t, before, backend.Checkout)
	require.Equal(t, before, clone.Backend.(*LocalGitRepository).Checkout)
}

// A live repository answers from what the client says of its checkout. It
// answers as the repository made of the client's pack of that checkout does.
func TestLiveGitRepositoryMatchesPack(t *testing.T) {
	ctx := t.Context()
	host, home := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", host}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("tag", "light")
	git("tag", "-a", "-m", "annotated", "annotated")
	git("tag", "-a", "-m", "tag of a tag", "nested", "annotated")
	git("branch", "other")
	git("commit", "-q", "--allow-empty", "-m", "second\n\nwith a body")

	env := newPersistedFamiliesTestEnv(t, "live-checkout-pack")
	envCtx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	workspace := env.attach(t, envCtx, cache, srv, "workspace", &Workspace{ClientID: "client", hostPath: host}).(dagql.ObjectResult[*Workspace])
	workspaceGit := env.attach(t, envCtx, cache, srv, "workspace-git", &WorkspaceGit{Workspace: workspace}).(dagql.ObjectResult[*WorkspaceGit])
	compare := func(name string) {
		t.Helper()
		described, err := gitsession.GitAttachable{}.CheckoutState(ctx, &gitsession.CheckoutStateRequest{CheckoutPath: host, WithMetadata: true})
		require.NoError(t, err, name)
		require.Nil(t, described.GetError(), name)
		state := described.GetMetadata()
		live, err := NewLiveGitRepository(&LiveGitCheckout{Git: workspaceGit, ClientID: "client", State: state})
		require.NoError(t, err, name)

		root, bundle := t.TempDir(), filepath.Join(t.TempDir(), "checkout.bundle")
		git("bundle", "create", "-q", bundle, "--branches", "--tags", "HEAD")
		require.NoError(t, reconstructGitDir(ctx, root, &engineutil.GitCheckoutPack{
			HeadSHA:           state.HeadSha,
			HeadRef:           state.HeadRef,
			ObjectFormat:      state.ObjectFormat,
			BundlePath:        bundle,
			Remotes:           state.Remotes,
			UpstreamRemote:    state.UpstreamRemote,
			HasRemoteMetadata: true,
		}, ""), name)
		packed := gitutil.NewEngineGitCLI(gitutil.WithDir(root))

		listing, err := packed.LsRemote(ctx, root)
		require.NoError(t, err, name)
		got, err := live.LoadRemote(ctx)
		require.NoError(t, err, name)
		require.Equal(t, listing, got, name)

		remotes, upstream, err := readGitRemoteSelection(ctx, packed)
		require.NoError(t, err, name)
		require.Equal(t, remotes, live.Remotes, name)
		require.Equal(t, upstream, live.UpstreamRemote, name)

		// The commit is read without mounting the repository.
		raw, err := packed.Run(ctx, "cat-file", "commit", "HEAD")
		require.NoError(t, err, name)
		want, err := parseGitCommitMetadata(state.HeadSha, string(raw))
		require.NoError(t, err, name)
		ref := &gitutil.Ref{SHA: state.HeadSha}
		commit := &GitCommit{Ref: ref, Backend: &LocalGitRef{Ref: ref, repo: live.Backend.(*LocalGitRepository)}}
		meta, err := commit.Metadata(ctx)
		require.NoError(t, err, name)
		require.Equal(t, want, meta, name)
	}

	compare("no remote")
	git("remote", "add", "origin", "https://example.com/repo")
	git("remote", "add", "fork", "https://example.com/fork")
	git("config", "remote.fork.pushurl", "ssh://git@example.com/fork")
	git("config", "branch.main.remote", "fork")
	git("config", "branch.main.merge", "refs/heads/main")
	compare("on a branch")
	git("checkout", "-q", "--detach", "annotated")
	compare("detached")
	git("symbolic-ref", "HEAD", "refs/custom/head")
	git("update-ref", "refs/custom/head", "main")
	compare("on a ref that is no branch")
}
