package schema

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	gitsession "github.com/dagger/dagger/engine/session/git"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// The qualification test must only Peek: any attempt to mount/evaluate this
// snapshot panics through the deliberately unimplemented embedded interface.
type workspaceExportTestSnapshot struct{ bkcache.ImmutableRef }

// workspaceCheckoutSnapshot is what one materialization of workspaceCheckoutBackend
// made. A tree that shares it opens it by its ID.
type workspaceCheckoutSnapshot struct {
	bkcache.ImmutableRef
	id string
}

func (s *workspaceCheckoutSnapshot) SnapshotID() string            { return s.id }
func (s *workspaceCheckoutSnapshot) Release(context.Context) error { return nil }

type workspaceCheckoutServer struct{ *currentTypeDefsTestServer }

func (workspaceCheckoutServer) SnapshotManager() bkcache.SnapshotManager {
	return workspaceCheckoutSnapshots{}
}

type workspaceCheckoutSnapshots struct{ bkcache.SnapshotManager }

func (workspaceCheckoutSnapshots) GetBySnapshotID(_ context.Context, id string, _ ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	return &workspaceCheckoutSnapshot{id: id}, nil
}

type workspaceCheckoutRequest struct {
	discard bool
	depth   int
	ownTag  bool
	remotes []core.GitRemote
}

type workspaceCheckoutBackend struct {
	core.GitRefBackend
	mu            sync.Mutex
	requests      []workspaceCheckoutRequest
	allowCheckout <-chan struct{}
}

func (b *workspaceCheckoutBackend) Tree(ctx context.Context, _ *dagql.Server, discard bool, depth int, ownTag bool, remotes []core.GitRemote, _ *string) (*core.Directory, error) {
	b.mu.Lock()
	b.requests = append(b.requests, workspaceCheckoutRequest{discard, depth, ownTag, remotes})
	id := fmt.Sprintf("checkout-%d", len(b.requests))
	b.mu.Unlock()
	if b.allowCheckout != nil {
		select {
		case <-b.allowCheckout:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(5 * time.Second):
			return nil, errors.New("checkout backend was not released")
		}
	}
	// Each backend invocation produces a distinct materialization. Comparing
	// content digests would miss redundant copies of identical checkout data.
	// The accessors are what every real backend sets and what recording the
	// completed producer requires.
	dir := &core.Directory{Dir: new(core.LazyAccessor[string, *core.Directory]), Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory])}
	dir.Dir.SetValue("/")
	dir.Snapshot.SetValue(&workspaceCheckoutSnapshot{id: id})
	return dir, nil
}

func TestWorkspaceGitCheckoutReuse(t *testing.T) {
	for _, discard := range []bool{false, true} {
		for _, order := range []string{"tree first", "workspace first", "concurrent"} {
			t.Run(fmt.Sprintf("discard=%t/%s", discard, order), func(t *testing.T) {
				// Keep the cache and every use of its result channels in one bubble.
				synctest.Test(t, func(t *testing.T) {
					testWorkspaceGitCheckoutReuse(t, discard, order)
				})
			})
		}
	}
}

func testWorkspaceGitCheckoutReuse(t *testing.T, discard bool, order string) {
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "caller", SessionID: "checkout-test"})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	// Main's shallow tree path reads the platform from the current query.
	server := workspaceCheckoutServer{&currentTypeDefsTestServer{platform: core.Platform{OS: "linux", Architecture: "arm64"}}}
	query := core.NewRoot(server)
	ctx = core.ContextWithQuery(ctx, query)
	srv, err := dagql.NewServer(ctx, query)
	require.NoError(t, err)
	server.dag = srv
	srv.InstallObject(dagql.NewClass[*core.Directory](srv))
	srv.InstallObject(dagql.NewClass[*core.GitRepository](srv))
	srv.InstallObject(dagql.NewClass[*core.Workspace](srv))
	git := &gitSchema{}
	wsSchema := &workspaceSchema{}
	installGitTagSnapshot(srv)
	dagql.Fields[*core.GitRef]{
		dagql.NodeFuncWithDynamicInputs("tree", git.tree, git.treeCacheKey),
		dagql.NodeFuncWithDynamicInputs("__fullCheckout", git.fullCheckout, git.fullCheckoutCacheKey),
		dagql.NodeFuncWithDynamicInputs("__taggedCheckout", git.taggedCheckout, git.taggedCheckoutCacheKey),
	}.Install(srv)
	dagql.Fields[*core.WorkspaceGit]{
		dagql.NodeFunc("head", wsSchema.workspaceGitHead),
		dagql.NodeFunc("__checkout", wsSchema.workspaceGitFullCheckout),
	}.Install(srv)
	backend := &workspaceCheckoutBackend{}
	remotes := []core.GitRemote{{Name: "upstream", URL: "https://example.com/upstream.git"}}
	sha := strings.Repeat("a", 40)
	url, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	cacheGitRemoteListing(t, ctx, cache, url, &gitutil.Remote{})
	ref := objectResult(t, srv, "checkout-ref", &core.GitRef{
		Repo: objectResult(t, srv, "checkout-repo", &core.GitRepository{
			Backend:       &core.RemoteGitRepository{URL: url},
			URL:           dagql.NonNull(dagql.String(url.Remote())),
			DiscardGitDir: discard,
			Remotes:       remotes,
		}),
		Backend: backend,
		Ref:     &gitutil.Ref{Name: sha, SHA: sha},
	})
	// Publish the synthetic fixture before sharing it across calls, as
	// a production GitRef returned by the schema would be published.
	attachedRef, err := cache.AttachResult(ctx, "checkout-test", srv, ref)
	require.NoError(t, err)
	ref = attachedRef.(dagql.ObjectResult[*core.GitRef])
	base := &core.Workspace{}
	base.SetSource(core.NewWorkspaceSourceGitRef(ref.Result))
	overlay := &core.Workspace{}
	overlay.SetSource(core.NewWorkspaceSourceOverlay(base.Source(), nil, nil, dagql.ObjectResult[*core.Changeset]{}))
	workspaces := []dagql.ObjectResult[*core.WorkspaceGit]{
		objectResult(t, srv, "checkout-base-git", &core.WorkspaceGit{Workspace: objectResult(t, srv, "checkout-base", base)}),
		objectResult(t, srv, "checkout-overlay-git", &core.WorkspaceGit{Workspace: objectResult(t, srv, "checkout-overlay", overlay)}),
	}
	var tree dagql.ObjectResult[*core.Directory]
	checkouts := make([]dagql.ObjectResult[*core.Directory], len(workspaces))
	selectTree := func(ctx context.Context) error {
		if err := srv.Select(ctx, ref, &tree, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
			{Name: "depth", Value: dagql.NewInt(0)},
			{Name: "discardGitDir", Value: dagql.NewBoolean(false)},
			{Name: "includeTags", Value: dagql.NewBoolean(false)},
		}}); err != nil || discard {
			return err
		}
		if tree.Self().Lazy.IsEvaluated() {
			return errors.New("a tree is checked out when it is read")
		}
		return cache.Evaluate(ctx, tree)
	}
	selectWorkspace := func(ctx context.Context, i int) error {
		return srv.Select(ctx, workspaces[i], &checkouts[i], dagql.Selector{Field: "__checkout"})
	}
	switch order {
	case "tree first":
		require.NoError(t, selectTree(ctx))
		for i := range workspaces {
			require.NoError(t, selectWorkspace(ctx, i))
		}
	case "workspace first":
		for i := range workspaces {
			require.NoError(t, selectWorkspace(ctx, i))
		}
		require.NoError(t, selectTree(ctx))
	case "concurrent":
		// Hold the retained checkout while concurrent selectors reach quiescence.
		// The cache intentionally permits redundant execution if a flight
		// finishes between another caller's lookup and singleflight check.
		// synctest makes overlap deterministic without a scheduler delay.
		callCtx, cancel := context.WithCancel(ctx)
		allowCheckout := make(chan struct{})
		backend.allowCheckout = allowCheckout
		release := sync.OnceFunc(func() { close(allowCheckout) })
		var workers sync.WaitGroup
		errs := make([]error, 1+len(workspaces))
		workers.Go(func() { errs[0] = selectTree(callCtx) })
		for i := range workspaces {
			workers.Go(func() { errs[i+1] = selectWorkspace(callCtx, i) })
		}
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		t.Cleanup(func() {
			release()
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("checkout selectors did not exit during cleanup")
			}
		})
		synctest.Wait()
		release()
		select {
		case <-done:
			require.NoError(t, errors.Join(errs...))
		case <-time.After(5 * time.Second):
			t.Fatal("checkout selectors did not finish after backend release")
		}
		backend.allowCheckout = nil
		if t.Failed() {
			return
		}
	}
	if !discard {
		var implicit dagql.ObjectResult[*core.Directory]
		require.NoError(t, srv.Select(ctx, ref, &implicit, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
			{Name: "depth", Value: dagql.NewInt(0)},
		}}))
		require.Same(t, tree.Self(), implicit.Self(), "omitted defaults share the materialization")
	}
	require.Same(t, checkouts[0].Self(), checkouts[1].Self(), "pending edits must not reconstruct HEAD")
	retained, discarded := 0, 0
	for _, req := range backend.requests {
		require.Zero(t, req.depth)
		require.False(t, req.ownTag)
		require.Equal(t, remotes, req.remotes)
		if req.discard {
			discarded++
		} else {
			retained++
		}
	}
	require.Equal(t, 1, retained, "materialize the retained checkout only once")
	if discard {
		// Lazy trees call the backend when evaluated, not when selected.
		require.NoError(t, cache.Evaluate(ctx, tree))
		discarded = len(backend.requests) - retained
		require.Equal(t, 1, discarded, "public tree must still honor keepGitDir=false")
		require.NotSame(t, tree.Self(), checkouts[0].Self())
	} else {
		require.Zero(t, discarded)
		public, ok := tree.Self().Snapshot.Peek()
		require.True(t, ok)
		full, ok := checkouts[0].Self().Snapshot.Peek()
		require.True(t, ok)
		require.Equal(t, full.SnapshotID(), public.SnapshotID(), "a full tree without tags is the workspace's checkout")
	}
	// A default source tree is still shallow, not the full checkout.
	var shallow dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, ref, &shallow, dagql.Selector{Field: "tree"}))
	var tagged dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, ref, &tagged, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
		{Name: "depth", Value: dagql.NewInt(0)},
		{Name: "includeTags", Value: dagql.NewBoolean(true)},
	}}))
	if discard {
		// Without .git, depth and tags shape nothing in the tree: every
		// spelling is one call and one materialization.
		require.Same(t, tree.Self(), shallow.Self())
		require.Same(t, tree.Self(), tagged.Self())
		var explicit dagql.ObjectResult[*core.Directory]
		require.NoError(t, srv.Select(ctx, ref, &explicit, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
			{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
			{Name: "depth", Value: dagql.NewInt(1)},
			{Name: "includeTags", Value: dagql.NewBoolean(false)},
		}}))
		require.Same(t, tree.Self(), explicit.Self())
		require.Equal(t, 1, discarded, "one checkout for every spelling")
		return
	}
	require.NotSame(t, tree.Self(), shallow.Self())
	require.NoError(t, cache.Evaluate(ctx, shallow))
	require.Equal(t, 1, backend.requests[len(backend.requests)-1].depth)
	var explicitShallow dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, ref, &explicitShallow, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
		{Name: "discardGitDir", Value: dagql.NewBoolean(false)},
		{Name: "depth", Value: dagql.NewInt(1)},
		{Name: "includeTags", Value: dagql.NewBoolean(false)},
	}}))
	require.Same(t, shallow.Self(), explicitShallow.Self(), "explicit defaults share the materialization")
	require.NotSame(t, tree.Self(), tagged.Self())
	require.False(t, tagged.Self().Lazy.(*core.DirectoryGitTreeLazy).IsEvaluated(), "tags are added when the tree is read")
	// Without .git, depth and tags shape nothing in the tree.
	var discarded1, discarded2 dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, ref, &discarded1, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
		{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
	}}))
	require.NoError(t, srv.Select(ctx, ref, &discarded2, dagql.Selector{Field: "tree", Args: []dagql.NamedInput{
		{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
		{Name: "depth", Value: dagql.NewInt(0)},
		{Name: "includeTags", Value: dagql.NewBoolean(true)},
	}}))
	require.Same(t, discarded1.Self(), discarded2.Self())
	require.NotSame(t, shallow.Self(), discarded1.Self())
}

func TestWorkspaceModulesWithoutConfig(t *testing.T) {
	ctx := t.Context()
	srv, err := dagql.NewServer(ctx, &core.Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass[*core.Workspace](srv))
	ws := objectResult(t, srv, "workspace", &core.Workspace{})
	s := &workspaceSchema{}

	modules, err := s.modules(ctx, ws, struct{}{})
	require.NoError(t, err)
	require.NotNil(t, modules)
	require.Empty(t, modules)

	args := struct{ Name string }{Name: "example"}
	_, err = s.module(ctx, ws, args)
	require.EqualError(t, err, `module "example" is not installed in the workspace`)

	env := "dev"
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{WorkspaceEnv: &env})
	_, err = s.module(ctx, ws, args)
	require.EqualError(t, err, `workspace env "dev" requires dagger.toml`)
}

func TestWorkspaceExportBaseCandidate(t *testing.T) {
	for _, scenario := range []string{"matching origin", "matching no remote", "matching implicit origin", "origin mismatch", "extra remote", "sha256", "diverged", "rewritten", "routing mismatch", "push mismatch", "live", "mutable ref", "unevaluated", "remote backend", "directory", "overlay"} {
		t.Run(scenario, func(t *testing.T) {
			srv, err := dagql.NewServer(t.Context(), &core.Query{})
			require.NoError(t, err)
			srv.InstallObject(dagql.NewClass[*core.Directory](srv))
			srv.InstallObject(dagql.NewClass[*core.GitRepository](srv))
			srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
			dir := &core.Directory{Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]), Dir: new(core.LazyAccessor[string, *core.Directory])}
			if scenario != "unevaluated" {
				dir.Snapshot.SetValue(&workspaceExportTestSnapshot{})
				dir.Dir.SetValue("/")
			}
			backend := &core.LocalGitRepository{Directory: objectResult(t, srv, "export-directory", dir)}
			sha := strings.Repeat("a", 40)
			if scenario == "sha256" {
				// The initial reuse guard follows IsCommitSHA's SHA-1 contract;
				// SHA-256 captures retain the existing reconstruction path.
				sha = strings.Repeat("a", 64)
			}
			repo := &core.GitRepository{
				Backend: backend,
				URL:     dagql.NonNull(dagql.String("https://example.com/origin.git")),
				Remotes: []core.GitRemote{{Name: "origin", URL: "https://example.com/origin.git", PushURL: "ssh://git@example.com/push.git"}},
			}
			metadata := &gitsession.CaptureGitMetadata{HeadSha: sha, RemoteUrl: string(repo.URL.Value), RemotePushUrl: repo.Remotes[0].PushURL}
			switch scenario {
			case "matching no remote":
				repo.URL, repo.Remotes = dagql.Nullable[dagql.String]{}, nil
				metadata.RemoteUrl, metadata.RemotePushUrl = "", ""
			case "matching implicit origin":
				repo.Remotes = nil
				metadata.RemotePushUrl = ""
			case "origin mismatch":
				repo.Remotes[0].URL = "https://example.com/other.git"
			case "extra remote":
				repo.Remotes = append(repo.Remotes, core.GitRemote{Name: "mirror", URL: "https://example.com/mirror.git"})
			case "diverged", "rewritten":
				metadata.HeadSha = strings.Repeat("b", 40)
			case "routing mismatch":
				metadata.RemoteUrl = "https://example.com/other.git"
			case "push mismatch":
				metadata.RemotePushUrl = ""
			case "remote backend":
				repo.Backend = &core.RemoteGitRepository{}
			}
			gitRef := &gitutil.Ref{Name: sha, SHA: sha}
			if scenario == "mutable ref" {
				gitRef.Name = "refs/heads/main"
			}
			refBackend, err := backend.Get(t.Context(), gitRef)
			require.NoError(t, err)
			ref := objectResult(t, srv, "export-ref", &core.GitRef{Repo: objectResult(t, srv, "export-repo", repo), Backend: refBackend, Ref: gitRef})
			ws := &core.Workspace{}
			ws.SetSource(core.NewWorkspaceSourceGitRef(ref.Result))
			switch scenario {
			case "live":
				ws.ClientID = "another-client"
			case "directory":
				ws.SetSource(core.NewWorkspaceSourceDirectory(backend.Directory))
			case "overlay":
				// Qualification must use the frozen base, not After or rootfs.
				ws.SetSource(core.NewWorkspaceSourceOverlay(ws.Source(), nil, nil, dagql.ObjectResult[*core.Changeset]{}))
			}
			got, ok := workspaceExportBaseCandidate(ws, metadata)
			want := scenario == "matching origin" || scenario == "matching no remote" || scenario == "matching implicit origin" || scenario == "overlay"
			require.Equal(t, want, ok)
			if want {
				require.Same(t, ref.Self(), got.Self())
			}
		})
	}
}

func TestWorkspaceExportCompositionSkipsReconstruction(t *testing.T) {
	for _, remote := range []bool{false, true} {
		for _, reuse := range []bool{false, true} {
			t.Run(fmt.Sprintf("remote=%t/reuse=%t", remote, reuse), func(t *testing.T) {
				ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "caller", SessionID: "export-test"})
				cache, err := dagql.NewCache(ctx, "", nil, nil)
				require.NoError(t, err)
				ctx = dagql.ContextWithCache(ctx, cache)
				srv, err := dagql.NewServer(ctx, &core.Query{})
				require.NoError(t, err)
				srv.InstallObject(dagql.NewClass[*core.GitRepository](srv))
				stop := errors.New("injected composition boundary")
				var hostPacks, remoteLoads, bundleImports int
				dagql.Fields[*core.Query]{
					dagql.Func("host", func(context.Context, *core.Query, struct{}) (*core.Host, error) { return &core.Host{}, nil }),
					dagql.Func("git", func(context.Context, *core.Query, struct{ URL string }) (*core.GitRepository, error) {
						remoteLoads++
						return nil, stop
					}),
					dagql.Func("blob", func(context.Context, *core.Query, struct {
						Name        string
						Contents    dagql.Bytes
						Permissions int
					}) (*core.File, error) {
						bundleImports++
						return nil, stop
					}),
				}.Install(srv)
				dagql.Fields[*core.Host]{dagql.Func("__gitDir", func(_ context.Context, _ *core.Host, args struct {
					Path        string
					StateDigest string
				}) (*core.Directory, error) {
					hostPacks++
					require.Equal(t, "/caller/destination", args.Path)
					require.Equal(t, "captured-state", args.StateDigest)
					return nil, stop
				})}.Install(srv)
				captured := &core.Workspace{}
				captured.SetHostPath("/caller/destination")
				metadata := &gitsession.CaptureGitMetadata{CheckoutStateDigest: "captured-state"}
				if remote {
					metadata.RemoteUrl = "https://example.com/origin.git"
				}
				var base dagql.ObjectResult[*core.GitRepository]
				if reuse {
					base = objectResult(t, srv, "export-owned-base", &core.GitRepository{})
				}
				_, err = (&workspaceSchema{}).checkpointCapturedGitCompositionWithBase(ctx, srv, captured, metadata, []byte("captured bundle"), "", base)
				require.ErrorContains(t, err, stop.Error())
				if reuse {
					require.Zero(t, hostPacks, "must not invoke Host.__gitDir/PackGitCheckout")
					require.Zero(t, remoteLoads, "must not resolve/fetch the remote")
					require.Equal(t, 1, bundleImports, "captured bundle remains authoritative")
				} else if remote {
					require.Equal(t, 1, remoteLoads)
				} else {
					require.Equal(t, 1, hostPacks)
				}
			})
		}
	}
}

func TestWorkspaceSnapshotScopesSSHAuth(t *testing.T) {
	for _, tc := range []struct {
		name, remote, socket string
		wantSocket           bool
	}{
		{"SSH with agent", "ssh://git@example.com/private.git", "/agent.sock", true},
		{"SSH without agent", "ssh://git@example.com/private.git", "", false},
		{"HTTPS with agent", "https://example.com/private.git", "/agent.sock", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
				ClientID: "owner", SessionID: "snapshot-test", SSHAuthSocketPath: tc.socket,
			})
			cache, err := dagql.NewCache(ctx, "", nil, nil)
			require.NoError(t, err)
			ctx = dagql.ContextWithCache(ctx, cache)
			srv, err := dagql.NewServer(ctx, &core.Query{})
			require.NoError(t, err)
			srv.InstallObject(dagql.NewClass[*core.Socket](srv))
			stop := errors.New("injected remote boundary")
			var scoped, loaded bool
			dagql.Fields[*core.Query]{
				dagql.Func("host", func(context.Context, *core.Query, struct{}) (*core.Host, error) { return &core.Host{}, nil }),
				dagql.Func("git", func(_ context.Context, _ *core.Query, args struct {
					URL                 string
					SSHAuthSocket       dagql.Optional[dagql.ID[*core.Socket]] `name:"sshAuthSocket"`
					SSHAuthSocketScoped bool                                   `name:"sshAuthSocketScoped" default:"false"`
				}) (*core.GitRepository, error) {
					loaded = true
					require.Equal(t, tc.remote, args.URL)
					require.Equal(t, tc.wantSocket, args.SSHAuthSocket.Valid)
					require.Equal(t, tc.wantSocket, args.SSHAuthSocketScoped)
					return nil, stop
				}),
			}.Install(srv)
			dagql.Fields[*core.Host]{
				dagql.Func("_sshAuthSocket", func(ctx context.Context, _ *core.Host, args struct {
					Remote dagql.Optional[dagql.String] `name:"remote"`
				}) (*core.Socket, error) {
					scoped = true
					require.Equal(t, dagql.Opt(dagql.NewString(tc.remote)), args.Remote, "the remote is recorded for a resumed load to ask about")
					caller, err := engine.ClientMetadataFromContext(ctx)
					require.NoError(t, err)
					require.Equal(t, "owner", caller.ClientID)
					require.Equal(t, tc.socket, caller.SSHAuthSocketPath)
					return &core.Socket{Kind: core.SocketKindSSHHandle, Handle: "snapshot-auth"}, nil
				}),
			}.Install(srv)
			_, err = (&workspaceSchema{}).checkpointCapturedGitComposition(ctx, srv, &core.Workspace{},
				&gitsession.CaptureGitMetadata{RemoteUrl: tc.remote}, nil, "")
			require.ErrorContains(t, err, stop.Error())
			require.True(t, loaded)
			require.Equal(t, tc.wantSocket, scoped)
		})
	}
}

func TestCheckpointHostHistorySkipsBundles(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	owner, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	url, err := gitutil.ParseURL("https://example.test/repo.git")
	require.NoError(t, err)
	anchor := strings.Repeat("a", 40)
	repo := resolverAttach(t, ctx, srv, cache, "captured-host-repo", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: url}})
	ref := resolverAttach(t, ctx, srv, cache, "captured-host-ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: anchor, Name: anchor}})
	frozen := &core.Workspace{}
	frozen.SetSource(core.NewWorkspaceSourceGitRef(ref.Result))
	captured := &core.Workspace{ClientID: owner.ClientID}
	captured.SetHostPath("/approved")
	metadata := &gitsession.CaptureGitMetadata{RemoteUrl: url.Remote(), BaseSha: anchor, HeadSha: anchor}
	// A clean remote snapshot qualifies with the same route and metadata. No
	// host IO is needed, even without an attached engine/server on the Query.
	registered, attrs := checkpointHostHistoryOutcome(t, ctx, func(ctx context.Context) bool {
		return registerCheckpointHostHistory(ctx, &core.Query{}, captured, frozen, metadata, false)
	})
	require.True(t, registered)
	require.Equal(t, map[string]string{"git.history.donor_registered": "true"}, attrs)
	for _, scenario := range []string{"dirty", "unpushed"} {
		t.Run(scenario, func(t *testing.T) {
			copy := *metadata
			if scenario == "dirty" {
				copy.WorktreeSha = strings.Repeat("b", 40)
			} else {
				copy.HeadSha = strings.Repeat("b", 40)
			}
			// Even if a future composition keeps a remote base after applying a
			// bundle, it must not register a donor. A nil Query makes any attempt
			// to touch the registry fail, rather than merely returning no pack.
			registered, attrs := checkpointHostHistoryOutcome(t, ctx, func(ctx context.Context) bool {
				return registerCheckpointHostHistory(ctx, nil, captured, frozen, &copy, true)
			})
			require.False(t, registered)
			require.Equal(t, map[string]string{"git.history.donor_skipped": "bundle-backed capture"}, attrs)
		})
	}
}

// checkpointHostHistoryOutcome runs a registration under a recorded span and
// returns its result with the git.history.donor_* attributes it recorded.
func checkpointHostHistoryOutcome(t *testing.T, ctx context.Context, register func(context.Context) bool) (bool, map[string]string) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.WithoutCancel(ctx))
	ctx, span := provider.Tracer("workspace-test").Start(ctx, "Workspace.snapshot")
	registered := register(ctx)
	span.End()
	attrs := map[string]string{}
	for _, ended := range recorder.Ended() {
		for _, kv := range ended.Attributes() {
			if strings.HasPrefix(string(kv.Key), "git.history.donor_") {
				attrs[string(kv.Key)] = kv.Value.String()
			}
		}
	}
	return registered, attrs
}

// Capture supports SHA-256 checkouts, but donation is SHA-1 only. A clean
// remote-backed SHA-256 capture registers nothing, records why, and still
// succeeds.
func TestCheckpointHostHistorySkipsSHA256(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	owner, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	url, err := gitutil.ParseURL("https://example.test/repo.git")
	require.NoError(t, err)
	anchor := strings.Repeat("a", 64)
	repo := resolverAttach(t, ctx, srv, cache, "captured-sha256-repo", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: url}})
	ref := resolverAttach(t, ctx, srv, cache, "captured-sha256-ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: anchor, Name: anchor}})
	frozen := &core.Workspace{}
	frozen.SetSource(core.NewWorkspaceSourceGitRef(ref.Result))
	captured := &core.Workspace{ClientID: owner.ClientID}
	captured.SetHostPath("/approved")
	metadata := &gitsession.CaptureGitMetadata{RemoteUrl: url.Remote(), BaseSha: anchor, HeadSha: anchor}
	registered, attrs := checkpointHostHistoryOutcome(t, ctx, func(ctx context.Context) bool {
		return registerCheckpointHostHistory(ctx, &core.Query{}, captured, frozen, metadata, false)
	})
	require.False(t, registered)
	require.Equal(t, map[string]string{"git.history.donor_skipped": "captured anchor is not a full SHA-1"}, attrs)
}

func TestWorkspacePrivateSourceFieldsAreNotGraphQLFields(t *testing.T) {
	typ := reflect.TypeOf(core.Workspace{})
	for _, name := range []string{"source", "rootfs", "mounts", "mountPoints", "hostPath", "ClientID", "userConfigKey", "userConfigOverlay"} {
		field, ok := typ.FieldByName(name)
		require.True(t, ok, "missing Workspace field %s", name)
		require.NotEqual(t, "true", field.Tag.Get("field"), "Workspace.%s must stay private", name)
	}
}

// TestEffectiveWorkspaceConfigBytesAppliesUserOverlay verifies the schema-level
// effective-config path merges in the same order as module loading: base
// config, then the workspace's user-level overlay, then the selected env.
func TestEffectiveWorkspaceConfigBytesAppliesUserOverlay(t *testing.T) {
	t.Parallel()

	baseCfg := func() *workspace.Config {
		return &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"aws": {
					Source:   "github.com/dagger/aws",
					Settings: map[string]any{"profile": "shared", "region": "us-east-1"},
				},
			},
		}
	}
	ws := &core.Workspace{}
	ws.SetUserConfigOverlay(&workspace.UserWorkspaceOverlay{
		Modules: map[string]workspace.EnvModuleOverlay{
			"aws": {Settings: map[string]any{"profile": "alice-dev"}},
		},
		Env: map[string]workspace.EnvOverlay{
			"dev": {Modules: map[string]workspace.EnvModuleOverlay{
				"aws": {Settings: map[string]any{"region": "us-west-2"}},
			}},
		},
	})

	t.Run("without env", func(t *testing.T) {
		t.Parallel()
		data, err := effectiveWorkspaceConfigBytes(ws, baseCfg(), "")
		require.NoError(t, err)

		profile, err := workspace.ReadConfigValue(data, "modules.aws.settings.profile")
		require.NoError(t, err)
		require.Equal(t, "alice-dev", profile)

		region, err := workspace.ReadConfigValue(data, "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", region)
	})

	t.Run("with user-defined env", func(t *testing.T) {
		t.Parallel()
		data, err := effectiveWorkspaceConfigBytes(ws, baseCfg(), "dev")
		require.NoError(t, err)

		region, err := workspace.ReadConfigValue(data, "modules.aws.settings.region")
		require.NoError(t, err)
		require.Equal(t, "us-west-2", region)
	})

	t.Run("no overlay leaves config unchanged", func(t *testing.T) {
		t.Parallel()
		data, err := effectiveWorkspaceConfigBytes(&core.Workspace{}, baseCfg(), "")
		require.NoError(t, err)

		profile, err := workspace.ReadConfigValue(data, "modules.aws.settings.profile")
		require.NoError(t, err)
		require.Equal(t, "shared", profile)
	})
}

func TestWorkspaceMountedPath(t *testing.T) {
	ws := (&core.Workspace{}).
		WithMounted(dagql.ObjectResult[*core.Directory]{}, ".refs/notes.txt").
		WithMounted(dagql.ObjectResult[*core.Directory]{}, "deps/vendored")

	t.Run("at or under a mount point", func(t *testing.T) {
		cases := []struct {
			in      string
			mounted bool
		}{
			{".refs/notes.txt", true},
			{"deps/vendored", true},
			{"deps/vendored/lib/util.go", true},
			// parents of mount points are not themselves mounted
			{".refs", false},
			{"deps", false},
			{".", false},
			// prefix-only matches are rejected
			{"deps/vendored-extra", false},
			{".refs/notes.txt.bak", false},
			{"src/main.go", false},
		}
		for _, tc := range cases {
			t.Run(tc.in, func(t *testing.T) {
				require.Equal(t, tc.mounted, ws.MountedPath(tc.in))
			})
		}
	})

	t.Run("mounts under", func(t *testing.T) {
		cases := []struct {
			in    string
			under bool
		}{
			{".", true},
			{".refs", true},
			{"deps", true},
			// mount points themselves have no mounts strictly below
			{"deps/vendored", false},
			{"src", false},
			{"deps/vendored-extra", false},
		}
		for _, tc := range cases {
			t.Run(tc.in, func(t *testing.T) {
				require.Equal(t, tc.under, ws.HasMountsUnder(tc.in))
			})
		}
	})

	t.Run("no mounts", func(t *testing.T) {
		empty := &core.Workspace{}
		require.False(t, empty.MountedPath("anything"))
		require.False(t, empty.HasMountsUnder("."))
		require.False(t, empty.IsMountPoint("anything"))
	})

	t.Run("mount points", func(t *testing.T) {
		require.True(t, ws.IsMountPoint("deps/vendored"))
		require.True(t, ws.IsMountPoint(".refs/notes.txt"))
		require.False(t, ws.IsMountPoint("deps/vendored/lib"))
		require.False(t, ws.IsMountPoint("deps"))
		require.NoError(t, guardMountPointRemoval(ws, "deps/vendored/lib"))
		require.ErrorContains(t, guardMountPointRemoval(ws, "deps/vendored"), "use withoutMount")
	})

	t.Run("swapping the mounts tree keeps mount points", func(t *testing.T) {
		swapped := ws.WithMountsDir(dagql.ObjectResult[*core.Directory]{})
		require.Equal(t, ws.MountPoints(), swapped.MountPoints())
	})
}

// TestSplitPatchAtMounts covers how Workspace.withPatchFile divides a patch
// between the overlay and the mounts tree.
func TestSplitPatchAtMounts(t *testing.T) {
	ws := (&core.Workspace{}).
		WithMounted(dagql.ObjectResult[*core.Directory]{}, ".refs/notes.txt").
		WithMounted(dagql.ObjectResult[*core.Directory]{}, "deps/vendored")
	section := func(old, new string, cp bool) core.PatchSection {
		return core.PatchSection{
			PatchFilePaths: core.PatchFilePaths{Old: old, New: new, Copy: cp},
			Patch:          []byte("diff --git a/" + old + " b/" + new + "\n"),
		}
	}

	root, mounted, err := splitPatchAtMounts(ws, []core.PatchSection{
		section("src/main.go", "src/main.go", false),
		section("deps/vendored/lib.go", "deps/vendored/lib.go", false),
		section("", "deps/vendored/new.go", false),
		section(".refs/notes.txt", ".refs/notes.txt", false),
		section("deps/vendored/a.go", "deps/vendored/b.go", false),
		section("deps/other.go", "", false),
	})
	require.NoError(t, err)
	paths := func(sections []workspacePatchSection) (out []string) {
		for _, s := range sections {
			out = append(out, s.oldPath+">"+s.newPath)
		}
		return out
	}
	require.Equal(t, []string{"src/main.go>src/main.go", "deps/other.go>"}, paths(root))
	require.Equal(t, []string{
		"deps/vendored/lib.go>deps/vendored/lib.go",
		">deps/vendored/new.go",
		".refs/notes.txt>.refs/notes.txt",
		"deps/vendored/a.go>deps/vendored/b.go",
	}, paths(mounted))

	for name, tc := range map[string]struct {
		section core.PatchSection
		err     string
	}{
		"rename out of a mount":    {section("deps/vendored/a.go", "src/a.go", false), "across a workspace mount boundary"},
		"copy into a mount":        {section("src/a.go", "deps/vendored/a.go", true), "across a workspace mount boundary"},
		"delete a file mount":      {section(".refs/notes.txt", "", false), "is a mount point"},
		"rename a mount point":     {section("deps/vendored", "deps/vendored/x", false), "is a mount point"},
		"names the workspace root": {section("", ".", false), "patch names the workspace root"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := splitPatchAtMounts(ws, []core.PatchSection{tc.section})
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// TestInitialWorkspaceConfigOmitsCheckGenerated verifies the default dagger.toml
// (written by dagger module install) does not set check-generated: the
// engine never writes it by default, and an absent setting already behaves as
// check-generated = true.
func TestInitialWorkspaceConfigOmitsCheckGenerated(t *testing.T) {
	t.Parallel()

	require.Contains(t, initialWorkspaceConfig, "# Dagger workspace configuration")
	require.Contains(t, initialWorkspaceConfig, "[modules]")
	require.NotContains(t, initialWorkspaceConfig, "check-generated")

	cfg, err := workspace.ParseConfig([]byte(initialWorkspaceConfig))
	require.NoError(t, err)
	require.Nil(t, cfg.CheckGenerated)
}

func TestMatchWorkspaceInclude(t *testing.T) {
	node := modTreeNode("go", "lint")

	t.Run("empty include matches everything", func(t *testing.T) {
		match, err := matchWorkspaceInclude(node, nil)
		require.NoError(t, err)
		require.True(t, match)
	})

	t.Run("module-prefixed pattern matches", func(t *testing.T) {
		match, err := matchWorkspaceInclude(node, []string{"go:lint"})
		require.NoError(t, err)
		require.True(t, match)
	})

	t.Run("wildcard module pattern matches", func(t *testing.T) {
		match, err := matchWorkspaceInclude(node, []string{"go:**"})
		require.NoError(t, err)
		require.True(t, match)
	})

	t.Run("other module does not match", func(t *testing.T) {
		match, err := matchWorkspaceInclude(node, []string{"helm:**"})
		require.NoError(t, err)
		require.False(t, match)
	})
}

func TestCurrentArtifactOverlayNarrowing(t *testing.T) {
	for _, name := range []string{"github", "macos"} {
		wanted := overlayIncludedModuleNames([]string{"GitHub", "macOS", "broken"}, []string{name + ":lint"})
		require.Equal(t, map[string]struct{}{name: {}}, wanted)
	}
}

func TestMatchWorkspaceIncludeCurrentSpelling(t *testing.T) {
	mod, err := dagql.NewResultForCall(&core.Module{SourceOverrides: &core.SourceOverrides{EngineVersion: "v1.0.0-beta.20"}}, &dagql.ResultCall{})
	require.NoError(t, err)
	node := modTreeNode("e2e-tests", "k8SCluster", "e2ETest")
	node.OriginalModule = dagql.ObjectResult[*core.Module]{Result: mod}
	for _, tc := range []struct {
		pattern string
		want    bool
	}{
		{"e2e-tests:k8s-cluster:e2e-test", true},
		{"e2e-tests:k8s-cluster", true},
		{"e2e-tests:*:e2e-*", true},
		{"{e2e-tests,other}:k8s-cluster", true},
		{"e-2-e-tests:k-8-s-cluster:e-2-e-test", false},
	} {
		match, err := matchWorkspaceInclude(node, []string{tc.pattern})
		require.NoError(t, err)
		require.Equal(t, tc.want, match, tc.pattern)
	}
	node.Parent.Parent.WorkspaceMain = true
	match, err := matchWorkspaceInclude(node, []string{"k8s-cluster:e2e-test"})
	require.NoError(t, err)
	require.True(t, match)
	require.Equal(t, "e2ETest", node.Name, "include matching does not rename GraphQL fields")
}

func TestWorkspaceConfigWithCompatFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("no config and no compat returns empty config", func(t *testing.T) {
		cfg, err := workspaceConfigWithCompatFallback(ctx, &core.Workspace{})
		require.NoError(t, err)
		require.Empty(t, cfg.Modules)
		require.Empty(t, cfg.Ports)
	})

	t.Run("compat workspace projects skips and port mappings", func(t *testing.T) {
		compat, err := workspace.ParseCompatWorkspace([]byte(`{
			"name": "app",
			"toolchains": [{
				"name": "hello-with-services",
				"source": "./hello-with-services",
				"ignoreServices": ["redis", "infra:database"],
				"portMappings": {
					"web": ["3000:80"]
				}
			}]
		}`))
		require.NoError(t, err)
		require.NotNil(t, compat)

		ws := &core.Workspace{}
		ws.SetCompatWorkspace(compat)
		cfg, err := workspaceConfigWithCompatFallback(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, []string{"redis", "infra:database"}, cfg.Modules["hello-with-services"].Up.Skip)
		require.Equal(t, workspace.PortMapping{
			BackendService: "hello-with-services:web",
			BackendPort:    80,
		}, cfg.Ports["3000"])
	})
}

func TestArtifactNodesByInclude(t *testing.T) {
	for _, test := range []struct {
		name    string
		main    bool
		include []string
		want    int
	}{
		{"qualified", false, []string{"app:generate-*"}, 2},
		{"main", true, []string{"generate-*"}, 2},
		{"main qualified alias", true, []string{"app:generate-*"}, 2},
		{"single ordinary module requires prefix", false, []string{"generate-*"}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			nodes := []*core.ModTreeNode{
				modTreeNode("app", "generate-files"),
				modTreeNode("app", "generate-other-files"),
			}
			matched := 0
			for _, node := range nodes {
				node.Parent.WorkspaceMain = test.main
				match, err := matchWorkspaceInclude(node, test.include)
				require.NoError(t, err)
				if match {
					matched++
				}
			}
			require.Equal(t, test.want, matched)
		})
	}
}

// A generator selector also includes its stale check.
func TestGenerateCheckPatterns(t *testing.T) {
	for _, test := range []struct {
		name     string
		main     bool
		patterns []string
		// included is whether the patterns select the check as `dagger check`
		// arguments or --skip values.
		included bool
	}{
		{"check name", false, []string{"alpha-sdk:generate:stale"}, true},
		{"generator name", false, []string{"alpha-sdk:generate"}, true},
		{"module name", false, []string{"alpha-sdk"}, true},
		{"single segment wildcard on the generator", false, []string{"alpha-sdk:*"}, true},
		{"wildcard on the check name", false, []string{"alpha-sdk:*:stale"}, true},
		{"main check name", true, []string{"generate:stale"}, true},
		{"main generator name", true, []string{"generate"}, true},
		{"module-local check name", false, []string{"generate:stale"}, false},
		{"module-local generator name", false, []string{"generate"}, false},
		{"other leaf", false, []string{"alpha-sdk:generate:other"}, false},
		{"other module", false, []string{"beta-sdk:generate:stale"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := modTreeNode("alpha-sdk", "generate", "stale")
			node.Parent.Parent.WorkspaceMain = test.main
			match, err := matchWorkspaceInclude(node, test.patterns)
			require.NoError(t, err)
			require.Equal(t, test.included, match)
		})
	}
}

func TestResolveWorkspacePath(t *testing.T) {
	t.Run("relative path resolves from workspace cwd", func(t *testing.T) {
		got, err := resolveWorkspacePath("src", "services/payment")
		require.NoError(t, err)
		require.Equal(t, "services/payment/src", got)
	})

	t.Run("dot resolves to workspace cwd", func(t *testing.T) {
		got, err := resolveWorkspacePath(".", "services/payment")
		require.NoError(t, err)
		require.Equal(t, "services/payment", got)
	})

	t.Run("absolute path resolves from workspace root", func(t *testing.T) {
		got, err := resolveWorkspacePath("/shared/config", "services/payment")
		require.NoError(t, err)
		require.Equal(t, "shared/config", got)
	})

	t.Run("root absolute path resolves to workspace root", func(t *testing.T) {
		got, err := resolveWorkspacePath("/", "services/payment")
		require.NoError(t, err)
		require.Equal(t, ".", got)
	})

	t.Run("relative path cannot escape workspace root", func(t *testing.T) {
		got, err := resolveWorkspacePath("../../..", "services/payment")
		require.ErrorContains(t, err, "escapes workspace root", fmt.Sprintf("got %q instead of an error", got))
	})

	// A path typed on Windows reaches the Linux engine spelled with
	// backslashes, where filepath reads the whole thing as one element: the
	// segments never separate, "\.." never collapses, and the escape guard
	// above never sees a "..".
	t.Run("windows separators", func(t *testing.T) {
		for _, tc := range []struct{ arg, base, want string }{
			{`src\gen`, "services/payment", "services/payment/src/gen"},
			{`..\shared`, "services/payment", "services/shared"},
			{`\shared\config`, "services/payment", "shared/config"},
		} {
			got, err := resolveWorkspacePath(tc.arg, tc.base)
			require.NoError(t, err)
			require.Equal(t, tc.want, got, tc.arg)
		}

		got, err := resolveWorkspacePath(`..\..\..`, "services/payment")
		require.ErrorContains(t, err, "escapes workspace root", fmt.Sprintf("got %q instead of an error", got))
	})
}

func TestWorkspacePathInOrLeadingToCwd(t *testing.T) {
	cwd := ".dagger/modules/myapp"

	for _, path := range []string{
		".dagger/modules/myapp",
		".dagger/modules/myapp/main.go",
		".dagger/",
		"./.dagger/",
		".dagger/modules/",
	} {
		require.True(t, workspacePathInOrLeadingToCwd(path, cwd), path)
	}

	for _, path := range []string{"README.md", ".dagger/modules/other"} {
		require.False(t, workspacePathInOrLeadingToCwd(path, cwd), path)
	}
}

func TestWorkspaceAPIPath(t *testing.T) {
	t.Run("boundary root is slash", func(t *testing.T) {
		require.Equal(t, "/", workspaceAPIPath(""))
		require.Equal(t, "/", workspaceAPIPath("."))
	})

	t.Run("nested path is absolute from boundary", func(t *testing.T) {
		require.Equal(t, "/services/payment", workspaceAPIPath("services/payment"))
	})
}

func TestWorkspacePathRelativeToCwd(t *testing.T) {
	tests := []struct {
		name        string
		rootRelPath string
		cwd         string
		want        string
	}{
		{
			name:        "root cwd",
			rootRelPath: "dagger.toml",
			cwd:         ".",
			want:        "dagger.toml",
		},
		{
			name:        "nested cwd",
			rootRelPath: "app/dagger.toml",
			cwd:         "app/sub",
			want:        "../dagger.toml",
		},
		{
			name:        "selected workspace cwd",
			rootRelPath: "selected/dagger.toml",
			cwd:         "selected",
			want:        "dagger.toml",
		},
		{
			name:        "no path",
			rootRelPath: "",
			cwd:         "app/sub",
			want:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := workspacePathRelativeToCwd(tt.rootRelPath, tt.cwd)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestWorkspaceRootfsRequiresDirectory(t *testing.T) {
	_, err := workspaceRootfs(&core.Workspace{})
	require.ErrorContains(t, err, "workspace has no root filesystem")
}

func TestWorkspaceMigrationWarningsKeepsGapWarningsAggregated(t *testing.T) {
	plan := &workspace.MigrationPlan{
		Warnings: []string{
			"old setting one",
			"old setting two",
		},
		MigrationGapCount:   2,
		MigrationReportPath: ".dagger/migration-report.md",
	}

	appendWorkspaceMigrationNonGapWarnings(plan, []string{"hint warning"})

	require.Equal(t, []string{
		"hint warning",
		"2 old setting(s) need review; see .dagger/migration-report.md",
	}, workspaceMigrationWarnings(plan))
}

func TestWorkspaceMigrationRootPath(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")
	ws := &core.Workspace{}
	ws.SetHostPath(root)
	plan := &workspace.MigrationPlan{
		ProjectRoot: filepath.Join(root, "services", "api"),
	}

	got, err := workspaceMigrationRootPath(ws, plan, workspace.ConfigFileName)
	require.NoError(t, err)
	require.Equal(t, filepath.Join("services", "api", workspace.ConfigFileName), got)
}

func TestWorkspaceMigrationParentPlans(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")
	ws := &core.Workspace{}
	ws.SetHostPath(root)

	t.Run("plain module in a subdirectory gets no parent workspace", func(t *testing.T) {
		// Setup run from a module subdirectory migrates just the module: the
		// config converts in place and no workspace is created anywhere — no
		// runtime pin, no explicit-loading warning, no migration report.
		plain := testRuntimeCompatWorkspace(t, filepath.Join(root, "modules", "video"), `{
  "name": "video",
  "sdk": {"source": "go"}
}`)

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{plain}, nil)
		require.NoError(t, err)
		require.Empty(t, plans)
	})

	t.Run("plain root module creates root parent with SDK module", func(t *testing.T) {
		plain := testRuntimeCompatWorkspace(t, root, `{
  "name": "myapp",
  "sdk": {"source": "go"}
}`)

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{plain}, nil)
		require.NoError(t, err)
		require.Len(t, plans, 1)
		require.Equal(t, root, plans[0].ProjectRoot)
		cfg, err := workspace.ParseConfig(plans[0].WorkspaceConfigData)
		require.NoError(t, err)
		sdk := cfg.Modules["dagger-go-sdk"]
		require.Equal(t, "go", sdk.Source)
		require.Equal(t, "dagger-go-sdk", cfg.SDKs["go"].Module)
		require.Equal(t, []string{
			"Root module requires explicit loading. If your scripts rely on implicit loading, change them to `dagger -m . ...`.",
		}, plans[0].Warnings)
		require.Equal(t, filepath.Join(workspace.LockDirName, "migration-report.md"), plans[0].MigrationReportPath)
		require.Contains(t, string(plans[0].MigrationReportData), "## Root module requires explicit loading")
		require.Contains(t, string(plans[0].MigrationReportData), "**This works**: `dagger -m . call --help`")
		require.Contains(t, string(plans[0].MigrationReportData), "**This no longer works**: `dagger call --help`")
	})

	t.Run("subdirectory toolchains config installs SDK in the hoisted root plan", func(t *testing.T) {
		// A subdirectory config with toolchains hoists them into a dagger.toml
		// planned at the workspace root; its SDK runtime pin and the
		// explicit-loading warning land on that hoisted plan.
		moduleRepo := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api"), `{
  "name": "api",
  "sdk": {"source": "go"},
  "toolchains": [{"name": "tc", "source": "./tc"}]
}`)
		migrated := &workspace.MigrationPlan{
			ProjectRoot:         root,
			ModuleProjectRoot:   filepath.Join(root, "services", "api"),
			WorkspaceConfigData: []byte(initialWorkspaceConfig),
		}

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{moduleRepo}, []*workspace.MigrationPlan{migrated})
		require.NoError(t, err)
		require.Empty(t, plans)
		cfg, err := workspace.ParseConfig(migrated.WorkspaceConfigData)
		require.NoError(t, err)
		sdk := cfg.Modules["dagger-go-sdk"]
		require.Equal(t, "go", sdk.Source)
		require.Equal(t, "dagger-go-sdk", cfg.SDKs["go"].Module)
		require.Equal(t, []string{
			"services/api requires explicit loading. If your scripts rely on implicit loading, change them to `dagger -m services/api ...`.",
		}, workspaceMigrationWarnings(migrated))
		require.Equal(t, filepath.Join(workspace.LockDirName, "migration-report.md"), migrated.MigrationReportPath)
		require.Contains(t, string(migrated.MigrationReportData), "## services/api requires explicit loading")
	})

	t.Run("project-style module at the root is not assigned a runtime pin", func(t *testing.T) {
		// A must-migrate config at the workspace root with its source in a
		// subdirectory installs the module into its own migrated workspace
		// config with the SDK registered; the parent-plan flow must leave
		// it alone entirely.
		project := testRuntimeCompatWorkspace(t, root, `{
  "name": "api",
  "sdk": {"source": "go"},
  "source": "src"
}`)
		migrated := &workspace.MigrationPlan{
			ProjectRoot:         root,
			WorkspaceConfigData: []byte(initialWorkspaceConfig),
		}

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{project}, []*workspace.MigrationPlan{migrated})
		require.NoError(t, err)
		require.Empty(t, plans)
		cfg, err := workspace.ParseConfig(migrated.WorkspaceConfigData)
		require.NoError(t, err)
		require.Empty(t, cfg.Modules)
		require.Empty(t, workspaceMigrationWarnings(migrated))
	})

	t.Run("subdirectory module without toolchains gets no runtime pin", func(t *testing.T) {
		// A subdirectory config that must migrate only because its source is
		// in a subdirectory is the module-only case: no workspace is planned
		// anywhere, so there is no runtime pin and no warning.
		project := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api"), `{
  "name": "api",
  "sdk": {"source": "go"},
  "source": "src"
}`)

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{project}, nil)
		require.NoError(t, err)
		require.Empty(t, plans)
	})

	t.Run("subdirectory module-only migration leaves discovered dependency SDKs unrecorded", func(t *testing.T) {
		// With no workspace planned anywhere, a discovered local dependency has
		// no config to record its SDK in; the install is skipped rather than
		// failing the migration.
		plain := testRuntimeCompatWorkspace(t, filepath.Join(root, "modules", "video"), `{
  "name": "video",
  "sdk": {"source": "go"},
  "dependencies": [{"name": "dep", "source": "./dep"}]
}`)
		dep := testRuntimeCompatWorkspace(t, filepath.Join(root, "modules", "video", "dep"), `{
  "name": "dep",
  "sdk": {"source": "go"}
}`)
		dep.DiscoveredLocalModule = true

		plans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{plain, dep}, nil)
		require.NoError(t, err)
		require.Empty(t, plans)
		plans, err = workspaceMigrationInstallDiscoveredModuleSDKs(nil, plans, []*workspace.CompatWorkspace{plain, dep})
		require.NoError(t, err)
		require.Empty(t, plans)
	})

	t.Run("parent SDK module name conflicts get a stable alternate name", func(t *testing.T) {
		moduleRepo := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api"), `{
  "name": "api",
  "sdk": {"source": "go"},
  "toolchains": [{"name": "tc", "source": "./tc"}]
}`)
		migrated := &workspace.MigrationPlan{
			ProjectRoot:       root,
			ModuleProjectRoot: filepath.Join(root, "services", "api"),
			WorkspaceConfigData: []byte(`[modules.dagger-go-sdk]
source = "github.com/acme/custom-go-sdk"
`),
		}

		_, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{moduleRepo}, []*workspace.MigrationPlan{migrated})
		require.NoError(t, err)
		cfg, err := workspace.ParseConfig(migrated.WorkspaceConfigData)
		require.NoError(t, err)
		require.Equal(t, "github.com/acme/custom-go-sdk", cfg.Modules["dagger-go-sdk"].Source)
		sdk := cfg.Modules["dagger-go-sdk-2"]
		require.Equal(t, "go", sdk.Source)
		require.Equal(t, "dagger-go-sdk-2", cfg.SDKs["go"].Module)
	})

	t.Run("module repo runtime pin and discovered dependency share one SDK install", func(t *testing.T) {
		// One SDK install serves every module in the repo: the hoisted
		// runtime pin and a discovered local dependency using the same runtime
		// must collapse into a single [modules.<sdk>] entry in the root plan.
		moduleRepo := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api"), `{
  "name": "api",
  "sdk": {"source": "go"},
  "toolchains": [{"name": "tc", "source": "./tc"}]
}`)
		dep := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api", "libs", "dep"), `{
  "name": "dep",
  "sdk": {"source": "go"}
}`)
		dep.DiscoveredLocalModule = true
		migrated := &workspace.MigrationPlan{
			ProjectRoot:         root,
			ModuleProjectRoot:   filepath.Join(root, "services", "api"),
			WorkspaceConfigData: []byte(initialWorkspaceConfig),
		}

		parentPlans, err := workspaceMigrationParentPlansForPlainModules(ws, []*workspace.CompatWorkspace{moduleRepo, dep}, []*workspace.MigrationPlan{migrated})
		require.NoError(t, err)
		parentPlans, err = workspaceMigrationInstallDiscoveredModuleSDKs([]*workspace.MigrationPlan{migrated}, parentPlans, []*workspace.CompatWorkspace{moduleRepo, dep})
		require.NoError(t, err)
		require.Empty(t, parentPlans)

		cfg, err := workspace.ParseConfig(migrated.WorkspaceConfigData)
		require.NoError(t, err)
		require.Len(t, cfg.Modules, 1, "one SDK install serves every module in the repo")
		sdk := cfg.Modules["dagger-go-sdk"]
		require.Equal(t, "go", sdk.Source)
		require.Len(t, cfg.SDKs["go"].Scopes, 2)
		scope, ok := cfg.SDKs["go"].Scopes[filepath.ToSlash(filepath.Join("services", "api", "libs", "dep"))]
		require.True(t, ok)
		require.True(t, scope.IsModule)
		// "dep" matches the scope directory name, so it is inferred and not written.
		require.Empty(t, scope.Name)
	})
}

func TestWorkspaceMigrationModuleConfigConversions(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")

	plain := testRuntimeCompatWorkspace(t, filepath.Join(root, ".dagger", "modules", "video"), `{
  "name": "video",
  "sdk": {"source": "go"},
  "dependencies": [
    {"name": "dep", "source": "github.com/acme/dep@main", "pin": "sha256:abc"},
    {"name": "local", "source": "./local"}
  ]
}`)
	rootSDKOnly := testRuntimeCompatWorkspace(t, root, `{
  "name": "app",
  "sdk": {"source": "go"}
}`)
	workspaceConfig := testRuntimeCompatWorkspace(t, filepath.Join(root, "services", "api"), `{
  "name": "api",
  "sdk": {"source": "go"},
  "source": "src"
}`)
	noSDKPlain, err := workspaceMigrationCompatWorkspaceForLegacyConfig([]byte(`{
  "name": "data"
}`), filepath.Join(root, "modules", "data", workspace.LegacyModuleConfigFileName))
	require.NoError(t, err)
	require.NotNil(t, noSDKPlain)

	ws := &core.Workspace{}
	ws.SetHostPath(root)
	conversions, err := workspaceMigrationModuleConfigConversions(ws, []*workspace.CompatWorkspace{
		plain,
		rootSDKOnly,
		workspaceConfig,
		noSDKPlain,
	})
	require.NoError(t, err)
	require.Len(t, conversions, 4, "every selected shape without toolchains converts in place, including a subdirectory config with a source subdir")
	require.Equal(t, filepath.Join(root, ".dagger", "modules", "video"), conversions[0].ProjectRoot)
	cfg, err := modules.ParseModuleConfigForFilename(conversions[0].ConfigData, workspace.ModuleConfigFileName)
	require.NoError(t, err)
	require.Equal(t, "video", cfg.Name)
	require.Equal(t, "go", cfg.SDK.Source)
	require.Equal(t, "github.com/acme/dep@main", cfg.Dependencies[0].Source)
	require.Equal(t, "sha256:abc", cfg.Dependencies[0].Pin)
	require.Equal(t, "./local", cfg.Dependencies[1].Source)

	// A root sdk-only config is the "repo is just a dagger module" shape and
	// converts in place rather than being left as legacy.
	require.Equal(t, root, conversions[1].ProjectRoot)
	cfg, err = modules.ParseModuleConfigForFilename(conversions[1].ConfigData, workspace.ModuleConfigFileName)
	require.NoError(t, err)
	require.Equal(t, "app", cfg.Name)
	require.Equal(t, "go", cfg.SDK.Source)

	// A subdirectory config that must migrate only because its source is in a
	// subdirectory is the plain "migrate this one module" case: it converts in
	// place with its source preserved, and no workspace is created for it.
	require.Equal(t, filepath.Join(root, "services", "api"), conversions[2].ProjectRoot)
	cfg, err = modules.ParseModuleConfigForFilename(conversions[2].ConfigData, workspace.ModuleConfigFileName)
	require.NoError(t, err)
	require.Equal(t, "api", cfg.Name)
	require.Equal(t, "src", cfg.Source)

	require.Equal(t, filepath.Join(root, "modules", "data"), conversions[3].ProjectRoot)
	cfg, err = modules.ParseModuleConfigForFilename(conversions[3].ConfigData, workspace.ModuleConfigFileName)
	require.NoError(t, err)
	require.Equal(t, "data", cfg.Name)
	require.Nil(t, cfg.SDK)
}

func TestWorkspaceMigrationJoinRelPathAndScope(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dir         string
		source      string
		wantDir     string
		projectRoot string
		wantWithin  bool
	}{
		{name: "child from root", dir: ".", source: "./toolchain", wantDir: "toolchain", projectRoot: "", wantWithin: true},
		{name: "nested child", dir: "libs/foo", source: "./sub", wantDir: "libs/foo/sub", projectRoot: "", wantWithin: true},
		{name: "sibling within project dir", dir: "app/libs/foo", source: "../bar", wantDir: "app/libs/bar", projectRoot: "app", wantWithin: true},
		{name: "self", dir: "libs/foo", source: ".", wantDir: "libs/foo", projectRoot: "", wantWithin: true},
		{name: "escapes workspace root", dir: ".", source: "../shared", wantDir: "../shared", projectRoot: "", wantWithin: false},
		{name: "sibling outside project", dir: "app", source: "../hello", wantDir: "hello", projectRoot: "app", wantWithin: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := workspaceMigrationJoinRelPath(tc.dir, tc.source)
			require.Equal(t, tc.wantDir, got)
			require.Equal(t, tc.wantWithin, workspaceMigrationWithinProject(tc.projectRoot, got))
		})
	}

	// An absolute source must be caught before joining: path.Join silently
	// strips the leading slash and rebases it under the referrer, so the scope
	// check alone would not flag it — the DFS special-cases path.IsAbs first.
	require.Equal(t, "app/tmp/foo", workspaceMigrationJoinRelPath("app", "/tmp/foo"))
	require.True(t, path.IsAbs("/tmp/foo"))
}

func TestWorkspaceMigrationDiscoveredLocalModuleConversions(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")

	// A normal toolchain (sdk + non-root source) would look "workspace-shaped"
	// to mustMigrateToWorkspaceConfig, but as a discovered local module it must
	// convert in place, keeping its source.
	toolchain := testRuntimeCompatWorkspace(t, filepath.Join(root, "toolchain"), `{
  "name": "tc",
  "sdk": {"source": "go"},
  "source": "src"
}`)
	toolchain.DiscoveredLocalModule = true

	// A discovered module that owns toolchains is a genuine nested workspace and
	// must be left as legacy, not converted in place.
	nested := testRuntimeCompatWorkspace(t, filepath.Join(root, "nested"), `{
  "name": "nested",
  "sdk": {"source": "go"},
  "toolchains": [{"name": "x", "source": "./x"}]
}`)
	nested.DiscoveredLocalModule = true

	ws := &core.Workspace{}
	ws.SetHostPath(root)
	conversions, err := workspaceMigrationModuleConfigConversions(ws, []*workspace.CompatWorkspace{toolchain, nested})
	require.NoError(t, err)
	require.Len(t, conversions, 1, "the normal toolchain converts; the nested workspace is left as legacy")
	require.Equal(t, filepath.Join(root, "toolchain"), conversions[0].ProjectRoot)
	cfg, err := modules.ParseModuleConfigForFilename(conversions[0].ConfigData, workspace.ModuleConfigFileName)
	require.NoError(t, err)
	require.Equal(t, "tc", cfg.Name)
	require.Equal(t, "go", cfg.SDK.Source)
	require.Equal(t, "src", cfg.Source)
}

func TestWorkspaceMigrationLegacyLockProjectRootsIncludesModuleConfigConversions(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")

	require.Equal(t, []string{
		root,
		filepath.Join(root, "modules", "video"),
		filepath.Join(root, "modules", "data"),
	}, workspaceMigrationLegacyLockProjectRoots(workspaceMigrationPlanBundle{
		WorkspacePlans: []*workspace.MigrationPlan{
			{ProjectRoot: root},
		},
		ModuleConfigConversions: []workspaceMigrationModuleConfigConversion{
			{ProjectRoot: filepath.Join(root, "modules", "video")},
			{ProjectRoot: filepath.Join(root, "modules", "data")},
		},
	}))
}

func TestEnvScopedConfigKeyQuotesDynamicSegments(t *testing.T) {
	cfg := &workspace.Config{
		Modules: map[string]workspace.ModuleEntry{
			"my.module": {Source: "modules/my.module"},
		},
		Env: map[string]workspace.EnvOverlay{
			"review env": {},
		},
	}

	key, err := envScopedConfigKey(cfg, "review env", `modules."my.module".settings."some.key"`, workspaceConfigMustExist)
	require.NoError(t, err)
	require.Equal(t, `env."review env".modules."my.module".settings."some.key"`, key)
}

func TestPlanWorkspaceEnvInstallConfig(t *testing.T) {
	t.Run("creates the env and records the module in its overlay", func(t *testing.T) {
		cfg := &workspace.Config{Modules: map[string]workspace.ModuleEntry{}}

		plan, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "dep")
		require.NoError(t, err)
		require.True(t, plan.Changed)
		require.True(t, plan.Added)
		require.Equal(t, "dep", cfg.Env["dev"].Modules["dep"].Source)
		require.Empty(t, cfg.Modules)
	})

	t.Run("reinstall with the same source is a no-op", func(t *testing.T) {
		cfg := &workspace.Config{
			Env: map[string]workspace.EnvOverlay{
				"dev": {Modules: map[string]workspace.EnvModuleOverlay{
					"dep": {Source: "dep"},
				}},
			},
		}

		plan, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "dep")
		require.NoError(t, err)
		require.False(t, plan.Changed)
	})

	t.Run("conflicting source in the same env is rejected", func(t *testing.T) {
		cfg := &workspace.Config{
			Env: map[string]workspace.EnvOverlay{
				"dev": {Modules: map[string]workspace.EnvModuleOverlay{
					"dep": {Source: "dep"},
				}},
			},
		}

		_, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "other/dep")
		require.ErrorContains(t, err, `module "dep" already exists in env "dev"`)
	})

	t.Run("base module with another source is overridden, not rejected", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"dep": {Source: "base/dep"},
			},
		}

		plan, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "dep")
		require.NoError(t, err)
		require.True(t, plan.Changed)
		require.Equal(t, "dep", cfg.Env["dev"].Modules["dep"].Source)
		require.Equal(t, "base/dep", cfg.Modules["dep"].Source)
		require.Empty(t, cfg.Env["dev"].Modules["dep"].Pin)
	})

	t.Run("redundant overlay of a base module carries the base pin", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"dep": {Source: "github.com/foo/dep", Pin: "abc123"},
			},
		}

		plan, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "github.com/foo/dep")
		require.NoError(t, err)
		require.True(t, plan.Changed)
		require.Equal(t, "github.com/foo/dep", cfg.Env["dev"].Modules["dep"].Source)
		require.Equal(t, "abc123", cfg.Env["dev"].Modules["dep"].Pin)
	})

	t.Run("settings-only overlay entry is upgraded in place", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"dep": {Source: "base/dep"},
			},
			Env: map[string]workspace.EnvOverlay{
				"dev": {Modules: map[string]workspace.EnvModuleOverlay{
					"dep": {Settings: map[string]any{"region": "eu"}},
				}},
			},
		}

		plan, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "dep", "dep")
		require.NoError(t, err)
		require.True(t, plan.Changed)
		require.True(t, plan.Added)
		entry := cfg.Env["dev"].Modules["dep"]
		require.Equal(t, "dep", entry.Source)
		require.Equal(t, map[string]any{"region": "eu"}, entry.Settings)
	})

	t.Run("SDK installs are rejected under an env selection", func(t *testing.T) {
		cfg := &workspace.Config{}

		_, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{AsSdk: true}, "go-sdk", "go-sdk")
		require.ErrorContains(t, err, `SDKs cannot be installed in env "dev"`)
		require.Empty(t, cfg.Env)
	})

	t.Run("re-sourcing a base SDK entry is rejected", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"go-sdk": {Source: "sdk/go"},
			},
			SDKs: map[string]workspace.SDKEntry{"go": {Module: "go-sdk"}},
		}

		_, err := planWorkspaceEnvInstallConfig(cfg, "dev", workspaceInstallArgs{}, "go-sdk", "other/go")
		require.ErrorContains(t, err, `module "go-sdk" is an SDK; SDKs cannot be installed in env "dev"`)
		require.Empty(t, cfg.Env)
	})
}

func TestPlanWorkspaceInstallConfigSDKNames(t *testing.T) {
	t.Parallel()

	cfg := &workspace.Config{
		Modules: map[string]workspace.ModuleEntry{
			"dagger-go-sdk": {Source: "github.com/dagger/go-sdk"},
		},
		SDKs: map[string]workspace.SDKEntry{"go": {Module: "dagger-go-sdk"}},
	}

	_, err := planWorkspaceInstallConfig(cfg, workspaceInstallArgs{AsSdk: true}, "go-sdk", "github.com/acme/go-sdk")
	require.EqualError(t, err, `SDK "go" is already provided by module "dagger-go-sdk"; use dagger mod update dagger-go-sdk --version VERSION or --source SOURCE to change its version or source`)
	require.NotContains(t, cfg.Modules, "go-sdk")

	plan, err := planWorkspaceInstallConfig(cfg, workspaceInstallArgs{AsSdk: true, AsSdkName: "custom-go"}, "go-sdk", "github.com/acme/go-sdk")
	require.NoError(t, err)
	require.True(t, plan.Changed)
	require.True(t, plan.Added)
	require.Equal(t, "go-sdk", cfg.SDKs["custom-go"].Module)
}

func TestPlanWorkspaceInstallConfigOverSourcelessOverride(t *testing.T) {
	cfg := &workspace.Config{
		Include: []workspace.IncludeEntry{{Source: "github.com/acme/base@v1"}},
		Modules: map[string]workspace.ModuleEntry{
			"dep": {
				Pin:      "1111111111111111111111111111111111111111",
				Settings: map[string]any{"region": "eu"},
			},
		},
	}

	plan, err := planWorkspaceInstallConfig(cfg, workspaceInstallArgs{}, "dep", "github.com/acme/dep@v2")
	require.NoError(t, err)
	require.True(t, plan.Changed)

	entry := cfg.Modules["dep"]
	require.Equal(t, "github.com/acme/dep@v2", entry.Source)
	require.Empty(t, entry.Pin, "a pin recorded for the inherited ref must not travel to a different source")
	require.Equal(t, map[string]any{"region": "eu"}, entry.Settings, "the overrides survive the install")
}

func TestEnvScopedConfigKeyMissingEnv(t *testing.T) {
	cfg := &workspace.Config{
		Modules: map[string]workspace.ModuleEntry{
			"aws": {Source: "modules/aws"},
		},
	}

	// Writes create the env, so the key maps even when the env is undefined.
	key, err := envScopedConfigKey(cfg, "staging", "modules.aws.settings.region", workspaceConfigInitIfMissing)
	require.NoError(t, err)
	require.Equal(t, "env.staging.modules.aws.settings.region", key)

	// Unsets still require the env to exist.
	_, err = envScopedConfigKey(cfg, "staging", "modules.aws.settings.region", workspaceConfigMustExist)
	require.ErrorContains(t, err, `workspace env "staging" is not defined`)
}

func TestWorkspaceSettingConfigKeyQuotesDynamicSegments(t *testing.T) {
	require.Equal(t,
		`modules."my.module".settings."some.key"`,
		workspaceSettingConfigKey("my.module", "some.key"),
	)
}

func TestWorkspaceMigrationRootTargetPathsRejectsDuplicates(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")
	ws := &core.Workspace{}
	ws.SetHostPath(root)

	_, err := workspaceMigrationRootTargetPaths(ws, workspaceMigrationPlanBundle{
		WorkspacePlans: []*workspace.MigrationPlan{
			{ProjectRoot: root},
		},
		ParentPlans: []workspaceMigrationParentPlan{
			{ProjectRoot: root},
		},
	})
	require.ErrorContains(t, err, `migration target "dagger.toml" is planned more than once`)

	_, err = workspaceMigrationRootTargetPaths(ws, workspaceMigrationPlanBundle{
		WorkspacePlans: []*workspace.MigrationPlan{
			{
				ProjectRoot:              root,
				MigratedModuleConfigData: []byte("{}"),
				MigratedModuleConfigPath: workspace.ModuleConfigFileName,
			},
		},
		ModuleConfigConversions: []workspaceMigrationModuleConfigConversion{
			{ProjectRoot: root},
		},
	})
	require.ErrorContains(t, err, `migration target "dagger-module.toml" is planned more than once`)
}

func TestWorkspaceMigrationHiddenPath(t *testing.T) {
	require.True(t, workspaceMigrationHiddenPath(filepath.Join(".git", "hooks", workspace.LegacyModuleConfigFileName)))
	require.True(t, workspaceMigrationHiddenPath(filepath.Join("app", ".dagger", "modules", workspace.LegacyModuleConfigFileName)))
	require.False(t, workspaceMigrationHiddenPath(filepath.Join(workspace.LockDirName, "modules", "app", workspace.LegacyModuleConfigFileName)))
	require.True(t, workspaceMigrationHiddenPath(filepath.Join(workspace.LockDirName, "modules", "app", ".hidden", workspace.LegacyModuleConfigFileName)))
	require.True(t, workspaceMigrationHiddenPath(filepath.Join("app", ".hidden", workspace.LegacyModuleConfigFileName)))
	require.False(t, workspaceMigrationHiddenPath(filepath.Join("app", "modules", workspace.LegacyModuleConfigFileName)))
}

func TestWorkspaceMigrationFilterLegacyLockDataRemovesModuleResolve(t *testing.T) {
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("", "oci-sha", []any{"alpine:latest"}, "sha256:deadbeef"))
	require.NoError(t, lock.SetLookup("", workspaceMigrationLockModulesResolveOperation, []any{"github.com/acme/mod@main"}, "0123456789abcdef0123456789abcdef01234567"))

	data, err := lock.Marshal()
	require.NoError(t, err)

	filteredData, err := workspaceMigrationFilterLegacyLockData(data)
	require.NoError(t, err)
	filtered, err := workspace.ParseLock(filteredData)
	require.NoError(t, err)

	container, ok := filtered.GetLookup("", "oci-sha", []any{"alpine:latest"})
	require.True(t, ok)
	require.Equal(t, "sha256:deadbeef", container)

	_, ok = filtered.GetLookup("", workspaceMigrationLockModulesResolveOperation, []any{"github.com/acme/mod@main"})
	require.False(t, ok)
}

func TestWorkspaceMigrationUniqueSortedPaths(t *testing.T) {
	require.Equal(t, []string{
		"dagger.json",
		filepath.Join("modules", "api", "dagger.json"),
		filepath.Join("modules", "web", "dagger.json"),
	}, workspaceMigrationUniqueSortedPaths([]string{
		filepath.Join("modules", "web", "dagger.json"),
		"dagger.json",
		filepath.Join("modules", "api", "dagger.json"),
		"dagger.json",
		filepath.Join("modules", "web", "dagger.json"),
	}))
}

func TestWorkspaceMigrationHasExplicitConfigAncestor(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(string(filepath.Separator), "repo")
	configPath := filepath.Join(root, "services", "api", workspace.ConfigFileName)
	statFS := core.StatFSFunc(func(_ context.Context, path string) (string, *core.Stat, error) {
		if filepath.Clean(path) != configPath {
			return "", nil, os.ErrNotExist
		}
		return filepath.Dir(path), &core.Stat{Name: filepath.Base(path)}, nil
	})

	got, err := workspaceMigrationHasExplicitConfigAncestor(ctx, statFS, root, filepath.Join(root, "services", "api", "modules", "child"))
	require.NoError(t, err)
	require.True(t, got)

	got, err = workspaceMigrationHasExplicitConfigAncestor(ctx, statFS, root, filepath.Join(root, "services", "other"))
	require.NoError(t, err)
	require.False(t, got)
}

func testRuntimeCompatWorkspace(t *testing.T, projectRoot string, data string) *workspace.CompatWorkspace {
	t.Helper()

	compatWorkspace, err := workspace.ParseRuntimeCompatWorkspaceAt([]byte(data), filepath.Join(projectRoot, workspace.LegacyModuleConfigFileName))
	require.NoError(t, err)
	require.NotNil(t, compatWorkspace)
	return compatWorkspace
}

func TestWorkspaceFilterWithDirectoryArgs(t *testing.T) {
	args := workspaceFilterWithDirectoryArgs(nil, core.CopyFilter{
		Include: []string{"app/**"},
		Exclude: []string{".git"},
	}, false)

	require.Len(t, args, 4)
	require.Equal(t, "path", args[0].Name)
	require.Equal(t, "source", args[1].Name)
	require.Equal(t, "include", args[2].Name)
	require.Equal(t, "exclude", args[3].Name)
}

func modTreeNode(parts ...string) *core.ModTreeNode {
	parent := &core.ModTreeNode{}
	for _, part := range parts {
		parent = &core.ModTreeNode{
			Parent: parent,
			Name:   part,
		}
	}
	return parent
}

func TestSelectsNone(t *testing.T) {
	// An edit of a file, a removed directory with its file and an added empty one.
	touched := []string{"app/main.go", "docs/old/", "docs/old/page.md", "added/"}
	for _, tc := range []struct {
		include, exclude []string
		gitignore        bool
		want             bool
	}{
		{include: []string{"sdk/**"}, want: true},
		{include: []string{"**/*.py"}, want: true},
		{include: []string{"app/**", "!app/main.go"}, want: true},
		{exclude: []string{"app", "docs", "added"}, want: true},
		{exclude: []string{"*", "!sdk"}, want: true},
		{include: []string{"app"}},
		{include: []string{"**/*.go"}},
		{include: []string{"docs/old"}},
		{include: []string{"added"}},
		{exclude: []string{"app", "docs"}},
		{exclude: []string{"*", "!docs"}},
		{include: []string{"sdk/**"}, gitignore: true, want: true},
		{gitignore: true},
	} {
		got, err := selectsNone(touched, core.CopyFilter{Include: tc.include, Exclude: tc.exclude}, tc.gitignore)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "include %v exclude %v gitignore %v", tc.include, tc.exclude, tc.gitignore)
	}

	// An edited .gitignore changes what a copy of any file below it selects.
	got, err := selectsNone([]string{"sdk/.gitignore"}, core.CopyFilter{Include: []string{"app/**"}}, true)
	require.NoError(t, err)
	require.False(t, got)
	got, err = selectsNone([]string{"sdk/.gitignore"}, core.CopyFilter{Include: []string{"app/**"}}, false)
	require.NoError(t, err)
	require.True(t, got)
}
