package core

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func liveGitCheckoutForTest(git dagql.ObjectResult[*WorkspaceGit]) *LiveGitCheckout {
	return &LiveGitCheckout{
		Git:       git,
		SessionID: "session",
		ClientID:  "client",
		Epoch:     "1",
		Owner:     "host:here",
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
		require.Equal(t, []string{checkout.SessionID, checkout.ClientID, checkout.Epoch, checkout.Owner}, []string{restored.SessionID, restored.ClientID, restored.Epoch, restored.Owner})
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

// A checkout names a tree of a ref by what shapes the tree, so another client's
// checkout of the same commits, with other work in it, names it the same. One with the
// whole history is made on a copy of the checkout's .git, so only a checkout of the same
// owner does.
func TestLiveGitCheckoutTreeManifest(t *testing.T) {
	ref := &gitutil.Ref{Name: "refs/heads/main", SHA: strings.Repeat("a", 40)}
	tags := GitTags{{Name: "refs/tags/v1", Object: strings.Repeat("b", 40), Peeled: ref.SHA}}
	type tree struct {
		checkout *LiveGitCheckout
		repo     *GitRepository
		ref      gitutil.Ref
		GitTreeShape
	}
	manifest := func(change func(*tree)) string {
		tree := tree{
			checkout: liveGitCheckoutForTest(dagql.ObjectResult[*WorkspaceGit]{}),
			repo:     &GitRepository{Remotes: []GitRemote{{Name: "origin", URL: "https://example.com/repo"}}},
			ref:      *ref, GitTreeShape: GitTreeShape{Tags: tags},
		}
		tree.checkout.State.Shallow = []string{strings.Repeat("1", 40), strings.Repeat("2", 40)}
		change(&tree)
		return tree.checkout.TreeManifest(tree.repo, &tree.ref, tree.GitTreeShape).String()
	}
	want := manifest(func(*tree) {})
	upstream := "origin"
	for name, change := range map[string]func(*tree){
		"client and session": func(tree *tree) {
			tree.checkout.ClientID, tree.checkout.SessionID, tree.checkout.Epoch = "other", "other", "2"
		},
		"other refs": func(tree *tree) {
			tree.checkout.State.StateDigest, tree.checkout.State.Refs = strings.Repeat("e", 64), nil
		},
		"boundaries in another order": func(tree *tree) { slices.Reverse(tree.checkout.State.Shallow) },
		"negative depth":              func(tree *tree) { tree.Depth = -1 },
	} {
		require.Equal(t, want, manifest(change), name)
	}
	seen := map[string]string{want: "the tree"}
	for name, change := range map[string]func(*tree){
		"commit":   func(tree *tree) { tree.ref.SHA = strings.Repeat("c", 40) },
		"ref name": func(tree *tree) { tree.ref.Name = "" },
		"depth":    func(tree *tree) { tree.Depth = 1 },
		"no tags":  func(tree *tree) { tree.Tags = nil },
		"tag made anew": func(tree *tree) {
			tree.Tags = GitTags{{Name: "refs/tags/v1", Object: strings.Repeat("c", 40), Peeled: ref.SHA}}
		},
		"boundaries":      func(tree *tree) { tree.checkout.State.Shallow = tree.checkout.State.Shallow[:1] },
		"remote URL":      func(tree *tree) { tree.repo.Remotes[0].URL = "https://example.com/fork" },
		"push URL":        func(tree *tree) { tree.repo.Remotes[0].PushURL = "https://example.com/fork" },
		"upstream remote": func(tree *tree) { tree.repo.UpstreamRemote = &upstream },
		"no .git":         func(tree *tree) { tree.DiscardGitDir = true },
		"owner":           func(tree *tree) { tree.checkout.Owner = "host:elsewhere" },
		"no known owner":  func(tree *tree) { tree.checkout.Owner = "" },
		"no known owner, and another client": func(tree *tree) {
			tree.checkout.Owner, tree.checkout.ClientID = "", "other"
		},
	} {
		got := manifest(change)
		require.Empty(t, seen[got], name)
		seen[got] = name
	}

	// A tree of a limited depth is a pack of what it shows, whoever it is made for.
	limited := func(owner string) string {
		return manifest(func(tree *tree) { tree.Depth, tree.checkout.Owner = 1, owner })
	}
	require.Equal(t, limited("host:here"), limited("host:elsewhere"))
	require.Equal(t, limited("host:here"), limited(""))

	// Without .git, the tree is the files of the commit.
	files := func(change func(*tree)) string {
		return manifest(func(tree *tree) {
			tree.DiscardGitDir = true
			change(tree)
		})
	}
	want = files(func(*tree) {})
	for name, change := range map[string]func(*tree){
		"owner":      func(tree *tree) { tree.checkout.Owner = "host:elsewhere" },
		"ref name":   func(tree *tree) { tree.ref.Name = "" },
		"depth":      func(tree *tree) { tree.Depth = 1 },
		"tags":       func(tree *tree) { tree.Tags = nil },
		"boundaries": func(tree *tree) { tree.checkout.State.Shallow = nil },
	} {
		require.Equal(t, want, files(change), name)
	}
	for name, change := range map[string]func(*tree){
		"commit":     func(tree *tree) { tree.ref.SHA = strings.Repeat("c", 40) },
		"remote URL": func(tree *tree) { tree.repo.Remotes[0].URL = "https://example.com/fork" },
	} {
		require.NotEqual(t, want, files(change), name)
	}
}

// liveGitClientsServer is an engine that has a record of the clients in known,
// and the connection of each that it still has one of. caller is the one that asks.
type liveGitClientsServer struct {
	*mockServer
	caller *engine.ClientMetadata
	known  map[string]*grpc.ClientConn
}

// clientConnForTest is the connection of a client, which breaks when the client is
// gone.
func clientConnForTest(t *testing.T, gone bool) *grpc.ClientConn {
	t.Helper()
	listener, server := bufconn.Listen(1<<10), grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///client", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	conn.Connect()
	for state := conn.GetState(); state != connectivity.Ready; state = conn.GetState() {
		require.True(t, conn.WaitForStateChange(t.Context(), state))
	}
	if gone {
		server.Stop()
		require.True(t, conn.WaitForStateChange(t.Context(), connectivity.Ready))
	}
	return conn
}

func (s *liveGitClientsServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return s.caller, nil
}

func (s *liveGitClientsServer) SpecificClientMetadata(_ context.Context, id string) (*engine.ClientMetadata, error) {
	if _, ok := s.known[id]; !ok {
		return nil, ErrClientRecordNotFound
	}
	return &engine.ClientMetadata{ClientID: id}, nil
}

func (s *liveGitClientsServer) SpecificClientAttachableConn(_ context.Context, id string, opts SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	conn, ok := s.known[id]
	if !ok {
		return nil, false, ErrClientRecordNotFound
	}
	if conn == nil && !opts.IfAvailable {
		return nil, false, errors.New("waits for a client that has gone")
	}
	return conn, conn != nil, nil
}

// A checkout is read through the client that described it. When that has gone,
// from its session or with it, one on the same host stands in for it.
func TestLiveGitCheckoutClientContext(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "live-checkout-client")
	envCtx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	ws := env.attach(t, envCtx, cache, srv, "workspace", &Workspace{ClientID: "client", hostPath: "/checkout"}).(dagql.ObjectResult[*Workspace])
	checkout := liveGitCheckoutForTest(env.attach(t, envCtx, cache, srv, "workspace-git", &WorkspaceGit{Workspace: ws}).(dagql.ObjectResult[*WorkspaceGit]))
	readBy := func(caller *engine.ClientMetadata, known map[string]*grpc.ClientConn) (string, error) {
		server := &liveGitClientsServer{mockServer: &mockServer{}, caller: caller, known: known}
		ctx := engine.ContextWithClientMetadata(ContextWithQuery(t.Context(), &Query{Server: server}), caller)
		clientCtx, err := checkout.clientContext(ctx)
		if err != nil {
			return "", err
		}
		client, err := engine.ClientMetadataFromContext(clientCtx)
		require.NoError(t, err)
		return client.ClientID, nil
	}
	here := &engine.ClientMetadata{ClientID: "later", SessionID: "later", ClientStableID: "here"}
	elsewhere := &engine.ClientMetadata{ClientID: "elsewhere", SessionID: "later", ClientStableID: "elsewhere"}

	type clients = map[string]*grpc.ClientConn
	got, err := readBy(elsewhere, clients{"client": clientConnForTest(t, false)})
	require.NoError(t, err)
	require.Equal(t, "client", got)
	for name, known := range map[string]clients{
		"of another session":                  nil,
		"gone":                                {"client": nil},
		"gone without closing its connection": {"client": clientConnForTest(t, true)},
	} {
		got, err = readBy(here, known)
		require.NoError(t, err, name)
		require.Equal(t, "later", got, name)
	}
	_, err = readBy(elsewhere, nil)
	require.ErrorIs(t, err, ErrClientRecordNotFound)
	require.ErrorContains(t, err, "/checkout")
	got, err = readBy(elsewhere, clients{"client": nil})
	require.NoError(t, err)
	require.Equal(t, "client", got, "a client that is still connecting is waited for")
	checkout.Owner = ""
	_, err = readBy(here, nil)
	require.ErrorIs(t, err, ErrClientRecordNotFound, "a checkout of no known owner")
}

// A tree that another client asked for is read from the checkout that the reader
// has of the same tree, whichever session that client is of. A reader that has none
// reads one whose client is still connected.
func TestSessionGitRepository(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "live-checkout-session")
	ctx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*WorkspaceGit]{}))
	live := func(session, client string) dagql.ObjectResult[*GitRepository] {
		ws := env.attach(t, ctx, cache, srv, client+"-workspace", &Workspace{ClientID: client, hostPath: "/" + client}).(dagql.ObjectResult[*Workspace])
		checkout := liveGitCheckoutForTest(env.attach(t, ctx, cache, srv, client+"-git", &WorkspaceGit{Workspace: ws}).(dagql.ObjectResult[*WorkspaceGit]))
		checkout.SessionID, checkout.ClientID = session, client
		repo, err := NewLiveGitRepository(checkout)
		require.NoError(t, err)
		return env.attach(t, ctx, cache, srv, client+"-repo", repo).(dagql.ObjectResult[*GitRepository])
	}
	ref := &gitutil.Ref{Name: "refs/heads/main", SHA: strings.Repeat("a", 40)}
	tags := GitTags{{Name: "refs/tags/v1", Object: strings.Repeat("b", 40), Peeled: ref.SHA}}
	ended := live("earlier", "ended")
	exited, first, second := live(env.session, "exited"), live(env.session, "first"), live(env.session, "second")
	connected := map[string]*grpc.ClientConn{
		"exited": clientConnForTest(t, true), "first": clientConnForTest(t, false),
		"second": clientConnForTest(t, false), "given": clientConnForTest(t, false),
	}

	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	remember := func(query *Query, repos ...dagql.ObjectResult[*GitRepository]) {
		for _, repo := range repos {
			checkout := repo.Self().Backend.(*LocalGitRepository).Checkout
			query.RememberLiveGitTree(checkout.TreeManifest(repo.Self(), ref, GitTreeShape{Tags: tags}), checkout.ClientID, repo)
		}
	}
	for _, tc := range []struct {
		name   string
		reader string
		repo   dagql.ObjectResult[*GitRepository]
		depth  int
		tags   GitTags
		known  []dagql.ObjectResult[*GitRepository]
		want   dagql.ObjectResult[*GitRepository]
	}{
		{"nothing else gives the tree", "first", ended, 0, tags, nil, ended},
		{"its own", "first", first, 0, tags, []dagql.ObjectResult[*GitRepository]{first, second}, first},
		{"of an ended session", "first", ended, 0, tags, []dagql.ObjectResult[*GitRepository]{first}, first},
		{"of a client that has gone", "second", exited, 0, tags, []dagql.ObjectResult[*GitRepository]{exited, second}, second},
		{"of a client that is there", "second", first, 0, tags, []dagql.ObjectResult[*GitRepository]{first, second}, second},
		{"given to a client without a checkout", "given", first, 0, tags, []dagql.ObjectResult[*GitRepository]{first, second}, first},
		{"given by a client that has gone", "given", exited, 0, tags, []dagql.ObjectResult[*GitRepository]{exited, second}, second},
		{"another tree", "first", ended, 1, tags, []dagql.ObjectResult[*GitRepository]{first}, ended},
		{"a tree with other tags", "first", ended, 0, nil, []dagql.ObjectResult[*GitRepository]{first}, ended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &engine.ClientMetadata{ClientID: tc.reader, SessionID: env.session}
			query := &Query{Server: &liveGitClientsServer{mockServer: query.Server.(*persistedFamiliesTestQueryServer).mockServer, caller: reader, known: connected}}
			remember(query, tc.known...)
			got, err := sessionGitRepository(engine.ContextWithClientMetadata(ContextWithQuery(ctx, query), reader), tc.repo, ref, GitTreeShape{Depth: tc.depth, Tags: tc.tags})
			require.NoError(t, err)
			require.Same(t, tc.want.Self(), got.Self())
		})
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
