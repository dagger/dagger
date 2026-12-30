package core

import (
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func liveGitCheckoutForTest(git dagql.ObjectResult[*WorkspaceGit]) *LiveGitCheckout {
	return &LiveGitCheckout{
		Git:         git,
		SessionID:   "session",
		ClientID:    "client",
		Epoch:       "1",
		StateDigest: strings.Repeat("d", 64),
		HeadSHA:     strings.Repeat("a", 40),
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
	dir := env.directory(t, ctx, cache, srv, "git-dir", "git-dir-snapshot")
	checkout := liveGitCheckoutForTest(git)
	repo := env.attach(t, ctx, cache, srv, "live-repo", &GitRepository{Backend: &LocalGitRepository{Directory: dir, Checkout: checkout}, Remote: &gitutil.Remote{}})
	repoID, gitID := persistedRowID(t, cache, repo), persistedRowID(t, cache, git)
	require.Equal(t, map[string]uint64{
		"objectJSON.local.directoryResultID":    persistedRowID(t, cache, dir),
		"objectJSON.local.checkout.gitResultID": gitID,
	}, assertPersistedRefsMatchOwnership(t, ctx, cache, repo))

	for range 2 {
		ctx, cache, srv = env.restart(t, ctx, cache)
		install(srv)
		loaded, err := cache.LoadResultByResultID(ctx, env.session, srv, repoID)
		require.NoError(t, err)
		restored := loaded.Unwrap().(*GitRepository).Backend.(*LocalGitRepository).Checkout
		require.NotNil(t, restored)
		require.Equal(t, gitID, persistedRowID(t, cache, restored.Git))
		require.Equal(t, "/checkout", restored.Git.Self().Workspace.Self().HostPath())
		want := *checkout
		want.Git = restored.Git
		require.Equal(t, want, *restored)
	}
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
		"ref state":   func(checkout *LiveGitCheckout) { checkout.StateDigest = strings.Repeat("e", 64) },
		"other place": func(checkout *LiveGitCheckout) { checkout.Git = workspaceGit("elsewhere", "/elsewhere") },
	} {
		other := liveGitCheckoutForTest(git)
		change(other)
		require.NotEqual(t, base, inputs(other), name)
	}

	for name, clear := range map[string]func(*LiveGitCheckout){
		"workspace": func(checkout *LiveGitCheckout) { checkout.Git = dagql.ObjectResult[*WorkspaceGit]{} },
		"client":    func(checkout *LiveGitCheckout) { checkout.ClientID = "" },
		"state":     func(checkout *LiveGitCheckout) { checkout.StateDigest = "" },
		"HEAD":      func(checkout *LiveGitCheckout) { checkout.HeadSHA = "" },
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
	backend := &LocalGitRepository{Checkout: liveGitCheckoutForTest(git)}
	repo := &GitRepository{Backend: backend, Remote: &gitutil.Remote{}}
	before := backend.Checkout

	clone := repo.CloneWithBackend(repo.Backend)
	owned, err := clone.AttachDependencyResults(ctx, nil, func(res dagql.AnyResult) (dagql.AnyResult, error) { return res, nil })
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Same(t, before, backend.Checkout)
	require.Equal(t, before, clone.Backend.(*LocalGitRepository).Checkout)
}
