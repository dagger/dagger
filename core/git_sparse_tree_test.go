package core

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
)

// sparseManifestTestServer is the query's route to the dagql server, which is
// the only one a workspace load has: its context carries no server of its own.
type sparseManifestTestServer struct {
	queryServer
	srv *dagql.Server
}

type queryServer = Server

func (s *sparseManifestTestServer) Server(context.Context) (*dagql.Server, error) {
	return s.srv, nil
}

// TestGitSparseTreeManifestOfAMergedRecord reads the manifest of the lists of a
// sparse tree this engine holds only as another engine's record, as a question about it
// that misses does when loading a workspace asks it: from a context with no
// dagql server. Failing here leaves the workspace reading its full checkout,
// whatever the sparse tree holds.
func TestGitSparseTreeManifestOfAMergedRecord(t *testing.T) {
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	actx, a, asrv := transferCache(t, aStore, filepath.Join(t.TempDir(), "a.db"), "a")
	bctx, b, bsrv := transferCache(t, bStore, filepath.Join(t.TempDir(), "b.db"), "b")

	ref, _ := aStore.Build(t, nil, gitSparseManifestFile, "fdagger.toml\x00agone.txt\x00")
	original := attachTransferObject(t, actx, a, asrv, "a", "sparseLists", partTestDirectory(ref, "/"))
	require.NoError(t, a.Evaluate(actx, original))

	require.NoError(t, a.WithExportedValues(actx, dagql.ValueSelection{
		Roots:   []dagql.AnyResult{original},
		Outputs: []dagql.SelectedValueOutput{{Result: original, Address: dagql.PersistedPartAddress{Part: "snapshot"}}},
	}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.Len(t, exported.Chains.Entries, 1)
		b.SetPartContentSource(partTestContentSource{&testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}})
		reply, err := b.MergeValues(bctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		require.NoError(t, err)
		imported := reply.Imported()
		loaded, err := b.LoadResultByResultID(bctx, "", bsrv, imported[0].ResultID)
		require.NoError(t, err)

		query, err := CurrentQuery(bctx)
		require.NoError(t, err)
		ctx := ContextWithQuery(dagql.ContextWithServer(bctx, nil), &Query{
			Server: &sparseManifestTestServer{queryServer: query.Server, srv: bsrv},
		})
		root := loaded.(dagql.ObjectResult[*Directory])

		covered, err := GitSparseTreeCovers(ctx, root, "dagger.toml")
		require.NoError(t, err)
		require.True(t, covered)
		covered, err = GitSparseTreeCovers(ctx, root, "gone.txt")
		require.NoError(t, err)
		require.False(t, covered)
		return nil
	}))
}

// partPathContentSource serves each part an offer names from the provider of
// the directory path its value has, so that a test whose parts are directories
// at different paths counts what is read of each.
type partPathContentSource map[string]content.InfoReaderProvider

func (partPathContentSource) Available(dagql.PersistedPartOffer, time.Time) bool { return true }

func (s partPathContentSource) Provider(_ context.Context, offer dagql.PersistedPartOffer, _ *dagql.PartDemandState) content.InfoReaderProvider {
	return s[offer.Value.Path]
}

// mergedGitWorkspace is what serves the sparse tree of a Git workspace merged
// from another cache: a provider of the lists' content and one of the tree's
// files, each counting its reads, and failing them while its flag is set.
type mergedGitWorkspace struct {
	Lists, Tree         *testutil.Provider
	ListsDown, TreeDown atomic.Bool
	// ListsBlocked makes a read of the lists wait until its context is done.
	ListsBlocked atomic.Bool
}

// mergedGitEnv is the engine that merged a Git workspace, and the workspace as
// that engine loaded it.
type mergedGitEnv struct {
	Ctx   context.Context
	Store *testutil.Store
	Cache *dagql.Cache
	Srv   *dagql.Server
	Ws    *Workspace
	// ID is the workspace's result number in the engine, and Path the file of
	// the engine's persistence.
	ID   uint64
	Path string
}

// The commit's tree as a merged Git workspace's lists hold it: dagger.toml is in
// the sparse tree and gone.txt only in the full one.
const (
	mergedGitManifest = "fdagger.toml\x00agone.txt\x00"
	mergedGitObjects  = "100644 1111111111111111111111111111111111111111 dagger.toml\x00100644 2222222222222222222222222222222222222222 gone.txt\x00"
)

// withMergedGitWorkspace merges a Git workspace's record, with its sparse tree,
// from one cache into another, and passes use the workspace as the receiving
// engine loads it. The lists and the files of the sparse tree are two
// directories, each served by a provider of m, which may fail its reads from
// the start.
func withMergedGitWorkspace(
	t *testing.T,
	m *mergedGitWorkspace,
	use func(env *mergedGitEnv),
) {
	t.Helper()
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	actx, a, asrv := transferCache(t, aStore, filepath.Join(t.TempDir(), "a.db"), "a")
	bPath := filepath.Join(t.TempDir(), "b.db")
	bctx, b, bsrv := transferCache(t, bStore, bPath, "b")
	for _, srv := range []*dagql.Server{asrv, bsrv} {
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRepository]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRef]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	}

	url, err := gitutil.ParseURL("https://example.com/repo.git")
	require.NoError(t, err)
	remote := &RemoteGitRepository{URL: url, Platform: Platform{OS: "linux", Architecture: "amd64"}}
	repo := attachTransferObject(t, actx, a, asrv, "a", "repo", &GitRepository{Backend: remote, Remote: &gitutil.Remote{}})
	gitRef := &gitutil.Ref{SHA: strings.Repeat("a", 40)}
	ref := attachTransferObject(t, actx, a, asrv, "a", "ref", &GitRef{Repo: repo, Ref: gitRef, Backend: &RemoteGitRef{Ref: gitRef, repo: remote}})

	listsSnapshot, _ := aStore.BuildWith(t, nil, func(root string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, gitSparseManifestFile), []byte(mergedGitManifest), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, gitSparseObjectsFile), []byte(mergedGitObjects), 0o644))
	})
	treeSnapshot, _ := aStore.BuildWith(t, nil, func(root string) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, gitSparseTreeDir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, gitSparseTreeDir, "dagger.toml"), []byte("from the sparse tree"), 0o644))
	})
	lists := attachTransferObject(t, actx, a, asrv, "a", "sparseLists", partTestDirectory(listsSnapshot, "/"))
	root := attachTransferObject(t, actx, a, asrv, "a", "sparseTree", partTestDirectory(treeSnapshot, "/"+gitSparseTreeDir))
	require.NoError(t, a.Evaluate(actx, lists))
	require.NoError(t, a.Evaluate(actx, root))

	ws := &Workspace{Address: "https://example.com/repo.git", Cwd: "."}
	ws.SetSource(&WorkspaceSourceGitRef{Ref: ref.Result, Sparse: &GitSparseTree{Root: root, ListsDir: lists}})
	original := attachTransferObject(t, actx, a, asrv, "a", "workspace", ws)

	require.NoError(t, a.WithExportedValues(actx, dagql.ValueSelection{
		Roots: []dagql.AnyResult{original},
		Outputs: []dagql.SelectedValueOutput{
			{Result: root, Address: dagql.PersistedPartAddress{Part: "snapshot"}},
			{Result: lists, Address: dagql.PersistedPartAddress{Part: "snapshot"}},
		},
	}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.Len(t, exported.Chains.Entries, 2, "the tree's chain and the lists' are offered")
		down := func(flag *atomic.Bool) func(context.Context, ocispec.Descriptor) error {
			return func(context.Context, ocispec.Descriptor) error {
				if flag.Load() {
					return errPartInjectedProvider
				}
				return nil
			}
		}
		// The entries are in the order of the outputs.
		m.Tree = &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider, BeforeRead: down(&m.TreeDown)}
		m.Lists = &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[1].Provider, BeforeRead: func(ctx context.Context, desc ocispec.Descriptor) error {
			if m.ListsBlocked.Load() {
				<-ctx.Done()
				return context.Cause(ctx)
			}
			return down(&m.ListsDown)(ctx, desc)
		}}
		b.SetPartContentSource(partPathContentSource{"/" + gitSparseTreeDir: m.Tree, "/": m.Lists})
		reply, err := b.MergeValues(bctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		require.NoError(t, err)
		imported := reply.Imported()
		// A result is decoded on the server it is given, and the context of the
		// load may carry none.
		loaded, err := b.LoadResultByResultID(dagql.ContextWithServer(bctx, nil), "", bsrv, imported[0].ResultID)
		require.NoError(t, err)
		use(&mergedGitEnv{Ctx: bctx, Store: bStore, Cache: b, Srv: bsrv, Ws: loaded.(dagql.ObjectResult[*Workspace]).Self(), ID: imported[0].ResultID, Path: bPath})
		return nil
	}))
}

// TestGitWorkspaceKeepsItsSparseTreeInAMergedRecord merges a Git workspace's
// record between two caches. An engine can use such a record in place of the
// workspace it loaded, since the two have one identity. Without its sparse
// tree, the workspace reads its config from the full tree, which checks the
// whole repository out.
func TestGitWorkspaceKeepsItsSparseTreeInAMergedRecord(t *testing.T) {
	t.Parallel()
	withMergedGitWorkspace(t, &mergedGitWorkspace{}, func(env *mergedGitEnv) {
		ctx := env.Ctx
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok, "a merged Git workspace must keep its sparse tree")
		covered, err := GitSparseTreeCovers(ctx, sparse.ListsDir, "dagger.toml")
		require.NoError(t, err)
		require.True(t, covered)
		covered, err = GitSparseTreeCovers(ctx, sparse.ListsDir, "gone.txt")
		require.NoError(t, err)
		require.False(t, covered)
	})
}

// TestGitWorkspaceReadsFullTreeWithoutSparseContent checks a merged workspace
// whose sparse tree's content can't be had, its lists or its files: its reads
// must come from the full tree, with its files, and not fail. The record
// promises content the engine doesn't hold yet, so this is where a merged
// sparse tree can let a read down.
func TestGitWorkspaceReadsFullTreeWithoutSparseContent(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	m.ListsDown.Store(true)
	m.TreeDown.Store(true)
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		ctx, bStore, cache, srv := env.Ctx, env.Store, env.Cache, env.Srv
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok, "a merged Git workspace must keep its sparse tree")
		installGitSparseTreeQuestions(srv)

		fullRef, _ := bStore.Build(t, nil, "dagger.toml", "from the full tree")
		full := attachTransferObject(t, ctx, cache, srv, "b", "fullTree", partTestDirectory(fullRef, "/"))
		fs := &GitSparseTreeFS{Sparse: sparse, Full: full}

		// Twice: a failure must keep sending reads to the full tree, not only
		// the first one.
		for range 2 {
			dir, onSparse := fs.dirFor(ctx, "dagger.toml")
			require.False(t, onSparse)
			require.Same(t, full.Self(), dir.Self())
			dir, onSparse = fs.dirFor(ctx, "gone.txt")
			require.False(t, onSparse)
			require.Same(t, full.Self(), dir.Self())
			require.NoError(t, MountRef(ctx, fullRef, func(root string, _ *mount.Mount) error {
				got, err := os.ReadFile(filepath.Join(root, "dagger.toml"))
				require.NoError(t, err)
				require.Equal(t, "from the full tree", string(got))
				return nil
			}, mountRefAsReadOnly))

			// A filtered read's route: it reads the full tree on this error.
			_, err := sparse.ReadSource(ctx, ".", CopyFilter{Include: []string{"dagger.toml"}})
			require.ErrorIs(t, err, errPartInjectedProvider)
		}
	})
}

// listsHeld is whether the engine holds the lists' snapshot of sparse.
func listsHeld(sparse *GitSparseTree) bool {
	_, held := sparse.ListsDir.Self().Snapshot.Peek()
	return held
}

// treeHeld is whether the engine holds the files' snapshot of sparse.
func treeHeld(sparse *GitSparseTree) bool {
	_, held := sparse.Root.Self().Snapshot.Peek()
	return held
}

// mergedGitFileDigest is what names a read of dagger.toml by its file, as the
// lists of the merged workspaces hold it.
func mergedGitFileDigest(t *testing.T) digest.Digest {
	t.Helper()
	want, ok := gitSparseTestManifest(
		gitSparseTestEntry{gitModeFile, strings.Repeat("1", 40), "dagger.toml"},
		gitSparseTestEntry{gitModeFile, strings.Repeat("2", 40), "gone.txt"},
	).fileDigest("dagger.toml")
	require.True(t, ok)
	return want
}

// A Git workspace merged from another cache is loaded as a session loads it,
// and loading asks for the lists of its sparse tree in the background. The
// lists are small compared with the tree's files, so the engine comes to hold them
// without reading any of the files, and names a read of the workspace by the
// files it selects as the engine that made the record did. Until the lists
// are held, a read has no such name and runs as it does without one.
func TestGitWorkspaceHoldsItsListsWithoutItsFilesAfterAMerge(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		ctx := env.Ctx
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok)
		require.Eventually(t, func() bool { return listsHeld(sparse) }, 30*time.Second, 5*time.Millisecond, "the lists are asked for when the workspace is loaded")
		require.Positive(t, m.Lists.Reads.Load(), "they came from the record's content")
		require.False(t, treeHeld(sparse), "the tree's files are not held")

		got, ok := sparse.FileDigest(ctx, "dagger.toml")
		require.True(t, ok, "a read is named by the files it selects once the lists are held")
		require.Equal(t, mergedGitFileDigest(t), got)
		_, ok = sparse.CopyDigest(ctx, "", CopyFilter{Include: []string{"*.toml"}}, false)
		require.True(t, ok)
		require.Zero(t, m.Tree.Reads.Load(), "naming reads read none of the tree's files")
		require.False(t, treeHeld(sparse))
	})
}

// The lists are asked for once. A call that finds them not held starts no
// second fetch, which a workspace's every read would make, and one that can't
// get them leaves the reads that ask unnamed. A fetch that failed doesn't
// stop a tree that is loaded again from asking: it is not held, and the next
// load asks.
func TestGitWorkspaceAsksForItsListsOnce(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	m.ListsDown.Store(true)
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		ctx := env.Ctx
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok)
		require.Eventually(t, func() bool { return m.Lists.Reads.Load() > 0 }, 30*time.Second, 5*time.Millisecond, "loading asked for the lists")
		// Wait until the attempt that failed has stopped reading.
		var last int64
		var still int
		require.Eventually(t, func() bool {
			now := m.Lists.Reads.Load()
			if now == last {
				still++
			} else {
				still = 0
			}
			last = now
			return still >= 3
		}, 30*time.Second, 100*time.Millisecond)
		attempts := m.Lists.Reads.Load()
		require.False(t, listsHeld(sparse))
		_, ok = sparse.FileDigest(ctx, "dagger.toml")
		require.False(t, ok, "a read has no name where the lists are not held")

		for range 5 {
			sparse.DemandLists(ctx, env.Srv)
			_, ok = sparse.FileDigest(ctx, "dagger.toml")
			require.False(t, ok)
		}
		require.Never(t, func() bool { return m.Lists.Reads.Load() > attempts }, 500*time.Millisecond, 10*time.Millisecond, "the lists were asked for again")

		// The tree as another load makes it asks again, and gets them now.
		m.ListsDown.Store(false)
		reloaded := &GitSparseTree{Root: sparse.Root, ListsDir: sparse.ListsDir}
		reloaded.DemandLists(ctx, env.Srv)
		require.Eventually(t, func() bool { return listsHeld(reloaded) }, 30*time.Second, 5*time.Millisecond)
		got, ok := reloaded.FileDigest(ctx, "dagger.toml")
		require.True(t, ok)
		require.Equal(t, mergedGitFileDigest(t), got)
		require.Zero(t, m.Tree.Reads.Load())
	})
}

// requestScopeContext is ctx as a request of the engine has it: under a scope
// that holds a lease of the request, which the caller releases when the request
// returns.
func requestScopeContext(t *testing.T, ctx context.Context, session string) (context.Context, *engine.ClientLifecycleLease) {
	t.Helper()
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	request := newLease(engine.ClientLeaseRequest, "request")
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: session, SessionID: session}, request)
	require.NoError(t, err)
	scoped, err := engine.ContextWithClientScope(ctx, scope)
	require.NoError(t, err)
	return scoped, request
}

// The request that loads a workspace returns before the lists are fetched, and
// releases its lease of the client's scope. The fetch holds one of its own, which
// it took while the request's was held, so that the lists are had all the same.
func TestGitWorkspaceAsksForItsListsAfterItsRequestReturns(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	m.ListsDown.Store(true)
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok)
		// The load's own attempt has failed and stopped.
		var last int64
		var still int
		require.Eventually(t, func() bool {
			now := m.Lists.Reads.Load()
			if now > 0 && now == last {
				still++
			} else {
				still = 0
			}
			last = now
			return still >= 3
		}, 30*time.Second, 100*time.Millisecond)
		require.False(t, listsHeld(sparse))
		m.ListsDown.Store(false)

		ctx, request := requestScopeContext(t, env.Ctx, "b")
		fresh := &GitSparseTree{Root: sparse.Root, ListsDir: sparse.ListsDir}
		fresh.DemandLists(ctx, env.Srv)
		request.Release()
		require.Eventually(t, func() bool { return listsHeld(fresh) }, 30*time.Second, 5*time.Millisecond, "the fetch outlives the request that asked for it")
	})
}

// A fetch of the lists that has stalled doesn't hold the release of its
// session: the release waits for every operation of the session, so the fetch
// ends when the release starts.
func TestGitWorkspaceDoesNotHoldItsSessionForItsLists(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	m.ListsBlocked.Store(true)
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		require.Eventually(t, func() bool { return m.Lists.Reads.Load() > 0 }, 30*time.Second, 5*time.Millisecond, "loading asked for the lists, and the fetch stalls")
		require.NoError(t, env.Cache.ReleaseSession(env.Ctx, "b"))
		waitCtx, cancel := context.WithTimeout(env.Ctx, 10*time.Second)
		defer cancel()
		require.NoError(t, env.Cache.WaitSessionRelease(waitCtx, "b"), "the release of the session waits for a fetch of the lists that stalls")
	})
}

// A Git workspace restored after the engine restarts has the lists of its
// sparse tree as it had them, restored lazily like any directory, and asks for
// them when it is loaded: the lists' result is part of the workspace's record,
// so a restart keeps it, and the files' snapshot is still not held.
func TestGitWorkspaceAsksForItsRestoredLists(t *testing.T) {
	t.Parallel()
	m := &mergedGitWorkspace{}
	withMergedGitWorkspace(t, m, func(env *mergedGitEnv) {
		sparse, ok := env.Ws.GitSparseTree()
		require.True(t, ok)
		require.Eventually(t, func() bool { return listsHeld(sparse) }, 30*time.Second, 5*time.Millisecond)

		require.NoError(t, env.Cache.ReleaseSession(env.Ctx, "b"))
		require.NoError(t, env.Cache.Close(env.Ctx))
		env.Store.Reload(t)
		bctx, b, bsrv := transferCache(t, env.Store, env.Path, "restart")
		require.Equal(t, dagql.CachePersistenceResetNone, b.PersistenceResetReason())
		for _, class := range []func(*dagql.Server){
			func(srv *dagql.Server) { srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRepository]{})) },
			func(srv *dagql.Server) { srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRef]{})) },
			func(srv *dagql.Server) { srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{})) },
		} {
			class(bsrv)
		}
		b.SetPartContentSource(partPathContentSource{"/" + gitSparseTreeDir: m.Tree, "/": m.Lists})
		loaded, err := b.LoadResultByResultID(dagql.ContextWithServer(bctx, nil), "restart", bsrv, env.ID)
		require.NoError(t, err)
		restored, ok := loaded.(dagql.ObjectResult[*Workspace]).Self().GitSparseTree()
		require.True(t, ok)
		require.NotNil(t, restored.ListsDir.Self(), "the lists are part of the restored record")
		require.Eventually(t, func() bool { return listsHeld(restored) }, 30*time.Second, 5*time.Millisecond, "loading the restored workspace asks for its lists")
		require.False(t, treeHeld(restored))
		require.Zero(t, m.Tree.Reads.Load())
		got, ok := restored.FileDigest(bctx, "dagger.toml")
		require.True(t, ok)
		require.Equal(t, mergedGitFileDigest(t), got)
	})
}

// installGitSparseTreeQuestions installs the sparse tree's question as
// core/schema declares it (gitSchema.sparseTreeFields), which this package
// can't import.
func installGitSparseTreeQuestions(srv *dagql.Server) {
	dagql.Fields[*Directory]{
		dagql.NodeFunc("__gitSparseCovers", func(ctx context.Context, parent dagql.ObjectResult[*Directory], args struct{ Path string }) (dagql.Boolean, error) {
			covered, err := GitSparseTreeCovers(ctx, parent, args.Path)
			return dagql.NewBoolean(covered), err
		}).IsPersistable(),
	}.Install(srv)
}

// TestGitSparseReadSource checks where each read of a Git workspace's tree
// comes from, given which of the commit's paths a sparse tree holds.
func TestGitSparseReadSource(t *testing.T) {
	manifest := func(entries ...string) *gitSparseManifest {
		return parseGitSparseManifest([]byte(strings.Join(entries, "\x00") + "\x00"))
	}
	// The plan held the module, but not the root module's files, as a
	// workspace whose modules build from them has it.
	planned := manifest(
		"f.gitignore",
		"fgo.mod",
		"autil/a.go",
		"autil/b.go",
		"fmod/dagger.json",
		"fmod/main.go",
		"amod/big.bin",
		"fmod/sub/.gitignore",
		"fmod/sub/x.txt",
		"fmod/sub/y.txt",
		"lmod/link",
		"aoutside/.gitignore",
		"aoutside/z.txt",
	)
	for _, tc := range []struct {
		name   string
		m      *gitSparseManifest
		dir    string
		filter CopyFilter
		want   GitSparseReadSource
	}{
		{"what the plan holds", planned, "mod", CopyFilter{Include: []string{"dagger.json", "main.go"}}, GitSparseReadPlanned},
		{"what the plan holds, with gitignore", planned, "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadPlanned},
		{"files the plan missed", planned, "", CopyFilter{Include: []string{"go.mod", "util/*.go"}}, GitSparseReadOwn},
		{"files the plan missed, with gitignore", planned, "", CopyFilter{Include: []string{"go.mod", "util/*.go"}, Gitignore: true}, GitSparseReadOwn},
		{"ignore files below the read the plan missed", planned, "", CopyFilter{Include: []string{"go.mod"}, Gitignore: true}, GitSparseReadOwn},
		{"ignore files beside the read the plan missed don't count", planned, "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadPlanned},
		{"everything in a directory the plan holds", planned, "mod/sub", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadPlanned},
		{"every file of a directory the plan holds", planned, "mod/sub", CopyFilter{Include: []string{"**"}}, GitSparseReadPlanned},
		{"everything in a directory the plan missed", planned, "outside", CopyFilter{Include: []string{"**"}}, GitSparseReadOwn},
		{"everything in a directory the plan missed, with gitignore", planned, "outside", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadOwn},
		{"everything in a directory with a symlink out of it", manifest("fapp/main.go", "lapp/outward", "foutside/x.txt"), "app", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadPlanned},
		{"everything in the repository the plan holds", manifest("fapp/main.go", "lapp/outward", "foutside/x.txt"), "", CopyFilter{Exclude: []string{"**/.git"}}, GitSparseReadPlanned},
		{"everything in the repository the plan missed", planned, "", CopyFilter{Exclude: []string{"**/.git"}}, GitSparseReadOwn},
		{"through a symlink", planned, "mod/link", CopyFilter{Include: []string{"x"}}, GitSparseReadFull},
		{"a path the commit doesn't have", planned, "no/such/dir", CopyFilter{Include: []string{"x"}}, GitSparseReadPlanned},
		{"a tree from before sparse trees held ignore files", manifest("a.gitignore", "fmod/dagger.json", "fmod/main.go"), "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadOwn},
		{"an ignore file that's a symlink", manifest("l.gitignore", "fmod/dagger.json", "fmod/main.go"), "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadFull},
		{"submodules", manifest("gvendor/sub"), "", CopyFilter{Include: []string{"vendor/sub/x"}}, GitSparseReadFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.m.readSource(tc.dir, tc.filter)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGitSparseReadFiles checks what identifies a read that gets a sparse tree
// of its own: its files with their modes and object IDs, the attribute files
// that apply to them, the ignore files a gitignore filter reads, and the
// directories it holds. Anything that can change the read's result must be in
// it, or a later commit could reuse an earlier commit's files.
func TestGitSparseReadFiles(t *testing.T) {
	var objects, manifest strings.Builder
	for _, e := range []struct{ mode, oid, path string }{
		{"100644", "a0", ".gitattributes"},
		{"100644", "a1", "data/.gitattributes"},
		{"100644", "a2", "other/.gitattributes"},
		{"100644", "i0", ".gitignore"},
		{"100644", "i1", "data/sub/.gitignore"},
		{"100644", "i2", "other/.gitignore"},
		{"100755", "f0", "data/run.sh"},
		{"100644", "f1", "data/sub/keep.txt"},
		{"100644", "f2", "other/x.txt"},
	} {
		objects.WriteString(e.mode + " " + e.oid + " " + e.path + "\x00")
		manifest.WriteString("a" + e.path + "\x00")
	}
	m := parseGitSparseManifest([]byte(manifest.String()))
	m.objects = parseGitSparseObjects([]byte(objects.String()))

	got, err := m.readFiles("data", CopyFilter{Include: []string{"run.sh", "sub/*.txt"}})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 f1 data/sub/keep.txt",
		"100755 f0 data/run.sh",
	}, got.Files)
	require.Equal(t, []string{"data", "data/sub"}, got.Dirs)

	// Everything in a directory is the same list, with every file it holds.
	got, err = m.readFiles("data", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 f1 data/sub/keep.txt",
		"100644 i0 .gitignore",
		"100644 i1 data/sub/.gitignore",
		"100755 f0 data/run.sh",
	}, got.Files)
	require.Equal(t, []string{"data", "data/sub"}, got.Dirs)

	got, err = m.readFiles("data", CopyFilter{Include: []string{"run.sh"}, Gitignore: true})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 i0 .gitignore",
		"100644 i1 data/sub/.gitignore",
		"100755 f0 data/run.sh",
	}, got.Files)
}

// gitSparseTestEntry is a path of a commit's tree for a test.
type gitSparseTestEntry struct{ mode, oid, path string }

// gitSparseTestManifest is the manifest and objects list of a sparse tree
// holding entries, as the engine reads them.
func gitSparseTestManifest(entries ...gitSparseTestEntry) *gitSparseManifest {
	var objects, manifest strings.Builder
	for _, e := range entries {
		objects.WriteString(e.mode + " " + e.oid + " " + e.path + "\x00")
		mark := byte(gitSparseEntryAbsent)
		switch e.mode {
		case gitModeSymlink:
			mark = gitSparseEntrySymlink
		case gitModeGitlink:
			mark = gitSparseEntryGitlink
		}
		manifest.WriteByte(mark)
		manifest.WriteString(e.path + "\x00")
	}
	m := parseGitSparseManifest([]byte(manifest.String()))
	m.objects = parseGitSparseObjects([]byte(objects.String()))
	return m
}

// TestGitSparseReadDigests checks what names a read of a Git workspace by its
// files: two commits that give a read the same files give it one digest, and
// anything that can change what the read returns changes it. A digest that
// left something out would give a commit another commit's files.
func TestGitSparseReadDigests(t *testing.T) {
	const reg, exe, link = gitModeFile, gitModeExecutable, gitModeSymlink
	base := []gitSparseTestEntry{
		{reg, "a0", ".gitattributes"},
		{reg, "a1", "docs/.gitattributes"},
		{reg, "a2", "other/.gitattributes"},
		{reg, "i0", ".gitignore"},
		{reg, "i1", "docs/sub/.gitignore"},
		{reg, "r0", "docs/README.md"},
		{reg, "r0", "a/README.md"},
		{exe, "s0", "docs/run.sh"},
		{reg, "k0", "docs/sub/keep.txt"},
		{reg, "x0", "other/x.txt"},
		{reg, "m0", "main.go"},
	}
	// with returns the entries with the changes, which replace the entry of
	// their path or add one, or remove it when the oid is "-".
	with := func(changes ...gitSparseTestEntry) *gitSparseManifest {
		var out []gitSparseTestEntry
		for _, e := range base {
			keep := true
			for _, c := range changes {
				keep = keep && c.path != e.path
			}
			if keep {
				out = append(out, e)
			}
		}
		for _, c := range changes {
			if c.oid != "-" {
				out = append(out, c)
			}
		}
		return gitSparseTestManifest(out...)
	}
	same := with()

	type digestOf func(m *gitSparseManifest) (string, bool)
	file := func(p string) digestOf {
		return func(m *gitSparseManifest) (string, bool) {
			d, ok := m.fileDigest(p)
			return d.String(), ok
		}
	}
	copied := func(dir string, filter CopyFilter, gitignore bool) digestOf {
		return func(m *gitSparseManifest) (string, bool) {
			d, ok := m.copyDigest(dir, filter, gitignore)
			return d.String(), ok
		}
	}
	view := func(dir string) digestOf {
		return func(m *gitSparseManifest) (string, bool) {
			d, ok := m.viewDigest(dir)
			return d.String(), ok
		}
	}
	// differs asserts that the read has a digest from each tree and that they
	// differ.
	differs := func(t *testing.T, read digestOf, a, b *gitSparseManifest) {
		t.Helper()
		da, ok := read(a)
		require.True(t, ok)
		db, ok := read(b)
		require.True(t, ok)
		require.NotEqual(t, da, db)
	}
	// equal asserts that the read has one digest from both trees.
	equal := func(t *testing.T, read digestOf, a, b *gitSparseManifest) {
		t.Helper()
		da, ok := read(a)
		require.True(t, ok)
		db, ok := read(b)
		require.True(t, ok)
		require.Equal(t, da, db)
	}
	none := func(t *testing.T, read digestOf, m *gitSparseManifest) {
		t.Helper()
		d, ok := read(m)
		require.False(t, ok, "digest %q", d)
	}

	t.Run("a file", func(t *testing.T) {
		read := file("docs/run.sh")
		equal(t, read, same, with(gitSparseTestEntry{reg, "m1", "main.go"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "x1", "other/x.txt"}))
		// attributes apply from a file's directory and the ones above it, not
		// from another directory or one below
		equal(t, read, same, with(gitSparseTestEntry{reg, "a9", "other/.gitattributes"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "a9", "docs/sub/.gitattributes"}))
		differs(t, read, same, with(gitSparseTestEntry{exe, "s1", "docs/run.sh"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "s0", "docs/run.sh"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "a9", ".gitattributes"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "a9", "docs/.gitattributes"}))
	})
	t.Run("a file's attributes decide by the file's path", func(t *testing.T) {
		// two paths of one blob read the same bytes only if the attributes
		// that apply to each do, so neither digest can stand for the other
		docs, other := file("docs/README.md"), file("a/README.md")
		dd, ok := docs(same)
		require.True(t, ok)
		do, ok := other(same)
		require.True(t, ok)
		require.NotEqual(t, dd, do)
		differs(t, other, same, with(gitSparseTestEntry{reg, "a9", "a/.gitattributes"}))
		equal(t, docs, same, with(gitSparseTestEntry{reg, "a9", "a/.gitattributes"}))
	})
	t.Run("a file with no digest", func(t *testing.T) {
		none(t, file("no/such/file"), same)
		none(t, file("docs"), same)
		none(t, file("docs/run.sh/under"), same)
		none(t, file("link"), with(gitSparseTestEntry{link, "l0", "link"}))
		none(t, file("link/x.txt"), with(gitSparseTestEntry{link, "l0", "link"}, gitSparseTestEntry{reg, "x9", "real/x.txt"}))
		none(t, file("sub"), with(gitSparseTestEntry{gitModeGitlink, "g0", "sub"}))
		none(t, file("main.go"), with(gitSparseTestEntry{gitModeGitlink, "g0", "vendor/sub"}))
		none(t, file("main.go"), &gitSparseManifest{tree: same.tree, entries: same.entries})
	})

	t.Run("a copy", func(t *testing.T) {
		goFiles := CopyFilter{Include: []string{"*.md", "*.sh"}}
		read := copied("docs", goFiles, false)
		equal(t, read, same, with(gitSparseTestEntry{reg, "m1", "main.go"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "x1", "docs/sub/keep.txt"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "i9", "docs/sub/.gitignore"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "r1", "docs/README.md"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "z0", "docs/new.md"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "s0", "docs/run.sh"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "-", "docs/README.md"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "a9", ".gitattributes"}))
		// what roots and filters the read is part of its digest
		dd, _ := read(same)
		for name, other := range map[string]digestOf{
			"another directory": copied("docs/sub", goFiles, false),
			"another include":   copied("docs", CopyFilter{Include: []string{"*.md"}}, false),
			"an exclude":        copied("docs", CopyFilter{Include: goFiles.Include, Exclude: []string{"**/sub"}}, false),
			"gitignore":         copied("docs", goFiles, true),
		} {
			do, ok := other(same)
			require.True(t, ok, name)
			require.NotEqual(t, dd, do, name)
		}
	})
	t.Run("a copy with gitignore reads the ignore files", func(t *testing.T) {
		read := copied("docs", CopyFilter{Include: []string{"*.md"}}, true)
		equal(t, read, same, with(gitSparseTestEntry{reg, "m1", "main.go"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "i9", ".gitignore"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "i9", "docs/sub/.gitignore"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "i9", "other/.gitignore"}))
		none(t, read, with(gitSparseTestEntry{link, "i9", ".gitignore"}))
		none(t, read, with(gitSparseTestEntry{link, "i9", "docs/sub/.gitignore"}))
		// without gitignore, no ignore file is read
		equal(t, copied("docs", CopyFilter{Include: []string{"*.md"}}, false), same, with(gitSparseTestEntry{reg, "i9", ".gitignore"}))
		// a symlink in the files the copy selects is a link in it, and the same one
		withLink := with(gitSparseTestEntry{link, "l0", "docs/link"})
		differs(t, copied("docs", CopyFilter{Include: []string{"link"}}, false), withLink, with(gitSparseTestEntry{link, "l1", "docs/link"}))
	})
	t.Run("a copy with no digest", func(t *testing.T) {
		filter := CopyFilter{Include: []string{"*.md"}}
		none(t, copied("no/such/dir", filter, false), same)
		none(t, copied("main.go", filter, false), same)
		none(t, copied("link/docs", filter, false), with(gitSparseTestEntry{link, "l0", "link"}))
		none(t, copied("docs", CopyFilter{}, false), same)
		none(t, copied("docs", filter, false), with(gitSparseTestEntry{gitModeGitlink, "g0", "vendor/sub"}))
		d, ok := copied("", filter, false)(same)
		require.True(t, ok, "the root has a digest %q", d)
		d2, ok := copied(".", filter, false)(same)
		require.True(t, ok)
		require.Equal(t, d, d2, "the root is one directory however it is spelled")
	})

	t.Run("a view", func(t *testing.T) {
		read := view("docs")
		equal(t, read, same, with(gitSparseTestEntry{reg, "m1", "main.go"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "x1", "other/x.txt"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "a9", "other/.gitattributes"}))
		equal(t, read, same, with(gitSparseTestEntry{reg, "i9", ".gitignore"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "k1", "docs/sub/keep.txt"}))
		differs(t, read, same, with(gitSparseTestEntry{exe, "k0", "docs/sub/keep.txt"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "z0", "docs/sub/new.txt"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "-", "docs/sub/keep.txt"}))
		differs(t, read, same, with(gitSparseTestEntry{reg, "a9", ".gitattributes"}))
		// it is rooted where it is, as a view's content digest is
		dd, _ := read(same)
		ds, _ := view("docs/sub")(same)
		require.NotEqual(t, dd, ds)
		// and is no copy of the same files
		dc, _ := copied("docs", CopyFilter{Include: []string{"**"}}, false)(same)
		require.NotEqual(t, dd, dc)
	})
	t.Run("a view with no digest", func(t *testing.T) {
		none(t, view("docs"), with(gitSparseTestEntry{link, "l1", "docs/out"}))
		none(t, view("docs"), with(gitSparseTestEntry{link, "l1", "docs/sub/out"}))
		none(t, view("docs"), with(gitSparseTestEntry{gitModeGitlink, "g0", "docs/vendor"}))
		none(t, view("docs"), with(gitSparseTestEntry{gitModeGitlink, "g0", "vendor/sub"}))
		none(t, view("docs"), with(gitSparseTestEntry{link, "a9", "docs/.gitattributes"}))
		none(t, view("docs"), with(gitSparseTestEntry{link, "a9", ".gitattributes"}))
		none(t, view("no/such/dir"), same)
		none(t, view("main.go"), same)
		none(t, view("link/docs"), with(gitSparseTestEntry{link, "l0", "link"}))
		none(t, view(""), same)
		none(t, view("."), same)
		// a symlink somewhere the view can't reach changes nothing
		d, ok := view("docs")(with(gitSparseTestEntry{link, "l1", "other/out"}))
		require.True(t, ok)
		dd, _ := view("docs")(same)
		require.Equal(t, dd, d)
	})
	t.Run("a name that selects other files than its own", func(t *testing.T) {
		// the read of a file includes its name as a pattern, which here
		// selects the file that has no brackets
		m := with(gitSparseTestEntry{reg, "b0", "docs/a[1].txt"}, gitSparseTestEntry{reg, "b1", "docs/a1.txt"})
		none(t, file("docs/a[1].txt"), m)
		_, ok := file("docs/a1.txt")(m)
		require.True(t, ok)
	})
	t.Run("a directory is rooted where it is", func(t *testing.T) {
		// docs holds only sub, so the two directories select the same files,
		// and the trees they make differ in where those files are
		only := gitSparseTestManifest(gitSparseTestEntry{reg, "k0", "docs/sub/keep.txt"})
		dd, ok := view("docs")(only)
		require.True(t, ok)
		ds, ok := view("docs/sub")(only)
		require.True(t, ok)
		require.NotEqual(t, dd, ds)
		everything := CopyFilter{Include: []string{"**"}}
		cd, ok := copied("docs", everything, false)(only)
		require.True(t, ok)
		cs, ok := copied("docs/sub", everything, false)(only)
		require.True(t, ok)
		require.NotEqual(t, cd, cs)
	})
	t.Run("both spellings of a path are one read", func(t *testing.T) {
		a, _ := view("docs")(same)
		b, _ := view("/docs/")(same)
		require.Equal(t, a, b)
		fa, _ := file("docs/run.sh")(same)
		fb, _ := file("/docs/run.sh")(same)
		require.Equal(t, fa, fb)
	})
}

// TestFetchPooled checks that a reader fetching for the readers waiting with
// it isn't failed by their objects: a pooled fetch that fails is retried with
// the reader's own objects, and with none when the mirror holds them all. It
// checks too what the request counts: the reader's objects, those of them the
// mirror lacked, and others' objects that were fetched; and that it says what
// the first request brought only when that one succeeded.
func TestFetchPooled(t *testing.T) {
	const gone = "gone"
	for _, tc := range []struct {
		name    string
		have    []string
		own     []string
		pooled  []string
		wantErr bool
		fetched [][]string
		counts  gitBlobFetch
		brought []string
	}{
		{"own present, a pooled object gone", []string{"a"}, []string{"a"}, []string{gone}, false, [][]string{{gone}}, gitBlobFetch{selected: 1, requests: []int{1}}, nil},
		{"own missing, a pooled object gone", nil, []string{"a"}, []string{gone}, false, [][]string{{"a", gone}, {"a"}}, gitBlobFetch{selected: 1, missing: 1, requests: []int{2, 1}}, nil},
		{"own gone", nil, []string{gone}, nil, true, [][]string{{gone}, {gone}}, gitBlobFetch{selected: 1, missing: 1, requests: []int{1, 1}}, nil},
		{"all fetched in one request", nil, []string{"a"}, []string{"b"}, false, [][]string{{"a", "b"}}, gitBlobFetch{selected: 1, missing: 1, pooled: 1, requests: []int{2}}, []string{"a", "b"}},
		{"some held, an object at two paths", []string{"a"}, []string{"a", "b", "b"}, []string{"a", "b", "c"}, false, [][]string{{"b", "c"}}, gitBlobFetch{selected: 2, missing: 1, pooled: 1, requests: []int{2}}, []string{"b", "c"}},
		{"nothing missing", []string{"a", "b"}, []string{"a"}, []string{"b"}, false, nil, gitBlobFetch{selected: 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			have := map[string]bool{}
			for _, oid := range tc.have {
				have[oid] = true
			}
			var fetched [][]string
			counts, err := fetchPooled(context.Background(), tc.own, tc.pooled, nil,
				func(oids []string) ([]string, error) {
					var missing []string
					for _, oid := range oids {
						if !have[oid] {
							missing = append(missing, oid)
						}
					}
					slices.Sort(missing)
					return slices.Compact(missing), nil
				},
				func(oids []string, withTrees bool) error {
					require.False(t, withTrees)
					fetched = append(fetched, oids)
					if slices.Contains(oids, gone) {
						return errors.New("remote: object " + gone + " not found")
					}
					for _, oid := range oids {
						have[oid] = true
					}
					return nil
				})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.fetched, fetched)
			var brought []string
			if counts.first != nil {
				brought, counts.first = counts.first.blobs, nil
			}
			require.Equal(t, tc.brought, brought)
			require.Equal(t, tc.counts, counts)
		})
	}
}

// TestGitSparsePartsFetched checks which part of a read reports an earlier
// request: one that asks for nothing, and has a file that the request brought
// along with the files of the part that made it.
func TestGitSparsePartsFetched(t *testing.T) {
	t.Parallel()
	start, end := time.Unix(100, 1), time.Unix(101, 2)
	// asked is a part's fetch that asked the remote for blobs.
	asked := func(blobs ...string) gitBlobFetch {
		return gitBlobFetch{selected: 1, missing: 1, first: &gitBlobRequest{start: start, end: end, blobs: blobs}}
	}
	held := gitBlobFetch{selected: 1}

	var parts gitSparseParts
	require.Nil(t, parts.fetched([]string{"a"}, nil, asked("a")))
	require.True(t, parts.asked.Load())
	require.Nil(t, parts.fetched([]string{"a"}, nil, held), "no request has asked for the rest")

	// b's request asks for the rest of the read, whose "a" the mirror holds,
	// and for another reader's "z".
	require.Nil(t, parts.fetched([]string{"b"}, []string{"a", "b", "c", "d"}, asked("b", "c", "d", "z")), "its own span has the request")
	// A part with a file of the same content as one of b's has only "b".
	for _, own := range []string{"b", "c", "d"} {
		earlier := parts.fetched([]string{own}, nil, held)
		require.NotNil(t, earlier, own)
		require.Equal(t, attribute.StringSlice(telemetryattrs.CacheSharedIntervalAttr, []string{"100000000001", "101000000002"}), earlier.attribute())
	}
	require.Nil(t, parts.fetched([]string{"a"}, nil, held), "the request didn't bring it")
	require.Nil(t, parts.fetched([]string{"z"}, nil, held), "it isn't the read's")

	var failed gitSparseParts
	require.Nil(t, failed.fetched([]string{"b"}, []string{"b", "c"}, gitBlobFetch{selected: 1, missing: 1, requests: []int{2, 1}}))
	require.True(t, failed.asked.Load())
	require.Nil(t, failed.fetched([]string{"c"}, nil, held), "the request with the rest failed")
}

// gitReadTestFiles is a read of n files of one directory, and their objects.
func gitReadTestFiles(dir string, n int) (files, oids []string) {
	for i := range n {
		oid := fmt.Sprintf("%040x", sha1.Sum(fmt.Appendf(nil, "%s/%d", dir, i)))
		files = append(files, fmt.Sprintf("100644 %s %s/f%d", oid, dir, i))
		oids = append(oids, oid)
	}
	slices.Sort(oids)
	return files, oids
}

// A small reader that takes the mirror while a wide one waits asks for the wide
// one's directory, not for each of its files.
func TestFetchPooledAsksForAWaitingReadersTree(t *testing.T) {
	t.Parallel()
	wide, wideOids := gitReadTestFiles("wide", 150)
	small, smallOids := gitReadTestFiles("small", 1)
	wideTrees, smallTrees := gitReadTrees(wide), gitReadTrees(small)

	pool := newGitBlobPool()
	pool.add(wideOids, wideTrees)
	pool.add(smallOids, smallTrees)
	pooled, trees := pool.drain()
	maps.Copy(trees, smallTrees)

	var fetched []string
	counts, err := fetchPooled(context.Background(), smallOids, pooled, trees,
		func(ids []string) (missing []string, _ error) {
			for _, id := range ids {
				// The mirror has the trees of the wide directory, and none of
				// the small read's, which selects only one file of its own.
				if _, held := wideTrees[id]; !held {
					missing = append(missing, id)
				}
			}
			slices.Sort(missing)
			return slices.Compact(missing), nil
		},
		func(ids []string, withTrees bool) error {
			require.True(t, withTrees)
			fetched = ids
			return nil
		})
	require.NoError(t, err)
	require.Len(t, fetched, 2)
	require.Contains(t, wideTrees, fetched[0])
	require.Equal(t, smallOids[0], fetched[1])
	// The request brought the small read's file and the wide one's.
	require.NotNil(t, counts.first)
	require.Contains(t, counts.first.blobs, smallOids[0])
	require.Len(t, counts.first.blobs, 151)
	counts.first = nil
	require.Equal(t, gitBlobFetch{selected: 1, missing: 1, pooled: 150, requests: []int{2}, trees: 1}, counts)
}

func TestChooseGitTrees(t *testing.T) {
	t.Parallel()
	ids := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%04d", prefix, i)
		}
		return out
	}
	a, b := ids("a", 100), ids("b", 100)
	both := slices.Concat(a, b)
	trees := map[string][]string{"both": both, "a": a, "b": b}
	all := func(string) bool { return true }
	for _, tc := range []struct {
		name    string
		lacking []string
		held    func(string) bool
		picked  []string
		rest    []string
	}{
		{"too few lacking to ask for a tree", a[:99], all, nil, a[:99]},
		{"a directory's tree covers those under it", both, all, []string{"both"}, nil},
		{"a mirror without the trees", both, func(string) bool { return false }, nil, both},
		{"exactly half of a directory lacking is not enough", a, all, []string{"a"}, nil},
		{"more than half of a directory lacking is", slices.Concat(a, b[:1]), all, []string{"both"}, nil},
		{"the lacking files no tree brings", slices.Concat(a, b[:30]), func(id string) bool { return id != "both" }, []string{"a"}, b[:30]},
		{"a tree the mirror lacks, and those under it", both, func(id string) bool { return id != "both" }, []string{"a", "b"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			picked, rest := chooseGitTrees(tc.lacking, trees, tc.held)
			require.Equal(t, tc.picked, picked)
			require.Equal(t, tc.rest, rest)
		})
	}
}

// A read's computed tree IDs are git's, for each directory it selects whole.
func TestGitReadTrees(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			source := t.TempDir()
			gitMirrorTestRun(t, source, "init", "--quiet", "--object-format="+format, "--initial-branch=main")
			// a/ sorts after a-b and a.txt, and before a0.
			for _, p := range []string{"a/x", "a/deeper/y", "a-b", "a.txt", "a0", "bin/run.sh", "other/z"} {
				require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte("contents of "+p+"\n"), 0o644))
			}
			require.NoError(t, os.Chmod(filepath.Join(source, "bin/run.sh"), 0o755))
			require.NoError(t, os.Symlink("../a0", filepath.Join(source, "a/link")))
			gitMirrorTestRun(t, source, "add", "-A")
			submodule := strings.Repeat("1", len(gitMirrorTestRun(t, source, "hash-object", "a0")))
			gitMirrorTestRun(t, source, "update-index", "--add", "--cacheinfo", "160000,"+submodule+",a/module")
			gitMirrorTestRun(t, source, "-c", "user.name=Dagger", "-c", "user.email=dagger@localhost", "commit", "--quiet", "-m", "base")

			var files []string
			for line := range strings.SplitSeq(gitMirrorTestRun(t, source, "ls-tree", "-r", "HEAD"), "\n") {
				meta, p, _ := strings.Cut(line, "\t")
				fields := strings.Fields(meta)
				files = append(files, fields[0]+" "+fields[2]+" "+p)
			}
			blobs := func(rev string) []string {
				var oids []string
				for line := range strings.SplitSeq(gitMirrorTestRun(t, source, "ls-tree", "-r", rev), "\n") {
					if fields := strings.Fields(line); fields[0] != gitModeGitlink {
						oids = append(oids, fields[2])
					}
				}
				slices.Sort(oids)
				return slices.Compact(oids)
			}

			trees := gitReadTrees(files)
			for _, dir := range []string{"", "a", "a/deeper", "bin", "other"} {
				id := gitMirrorTestRun(t, source, "rev-parse", "HEAD:"+dir)
				require.Equal(t, blobs("HEAD:"+dir), trees[id], "directory %q", dir)
			}

			// A read that leaves a file out has only the trees of the
			// directories it still selects whole.
			partial := gitReadTrees(slices.DeleteFunc(files, func(f string) bool { return strings.HasSuffix(f, " a/x") }))
			for _, dir := range []string{"", "a"} {
				require.NotContains(t, partial, gitMirrorTestRun(t, source, "rev-parse", "HEAD:"+dir), "directory %q", dir)
			}
			for _, dir := range []string{"a/deeper", "bin", "other"} {
				require.Contains(t, partial, gitMirrorTestRun(t, source, "rev-parse", "HEAD:"+dir), "directory %q", dir)
			}
		})
	}
}

// gitTreeFetchTestMirror is a blobless mirror of a one-commit source with the
// given number of files in dir/, holding the commit's trees and none of the
// files. It returns the source, the mirror and the files' read.
func gitTreeFetchTestMirror(t *testing.T, n int) (source, mirror string, files, oids []string) {
	t.Helper()
	source = t.TempDir()
	gitMirrorTestRun(t, source, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.Mkdir(filepath.Join(source, "dir"), 0o755))
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(source, "dir", fmt.Sprintf("f%d", i)), fmt.Appendf(nil, "file %d\n", i), 0o644))
	}
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "-c", "user.name=Dagger", "-c", "user.email=dagger@localhost", "commit", "--quiet", "-m", "base")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowFilter", "true")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowAnySHA1InWant", "true")
	for line := range strings.SplitSeq(gitMirrorTestRun(t, source, "ls-tree", "-r", "HEAD"), "\n") {
		meta, p, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		files = append(files, fields[0]+" "+fields[2]+" "+p)
		oids = append(oids, fields[2])
	}

	mirror = t.TempDir()
	gitMirrorTestRun(t, mirror, "init", "--bare", "--quiet")
	gitMirrorTestRun(t, mirror, "remote", "add", "origin", "file://"+source)
	gitMirrorTestRun(t, mirror, "config", "extensions.partialClone", "origin")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.promisor", "true")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.partialCloneFilter", "blob:none")
	// As the engine configures its mirrors.
	gitMirrorTestRun(t, mirror, "config", "gc.autoDetach", "false")
	gitMirrorTestRun(t, mirror, "config", "maintenance.autoDetach", "false")
	gitMirrorTestRun(t, mirror, "fetch", "--quiet", "--filter=blob:none", "origin", "main")
	return source, mirror, files, oids
}

// fetchGitTestRead fetches a read's files into mirror as SparseFiles does,
// writing git's trace of the fetches to trace.
func fetchGitTestRead(t *testing.T, mirror, trace string, files, oids []string) gitBlobFetch {
	t.Helper()
	ctx := context.Background()
	git := gitutil.NewEngineGitCLI(gitutil.WithDir(mirror))
	counts, err := fetchPooled(ctx, oids, nil, gitReadTrees(files),
		func(ids []string) ([]string, error) { return gitMissingObjects(ctx, git, ids) },
		func(ids []string, withTrees bool) error {
			_, err := git.New(gitutil.WithEnv("GIT_TRACE="+trace)).RunWithStdin(ctx,
				strings.NewReader(strings.Join(ids, "\n")+"\n"), gitFetchByIDArgs(withTrees)...)
			return err
		})
	require.NoError(t, err)
	return counts
}

// The files a fetch of a tree brings are kept as those of a fetch by their IDs
// are, and the fetch repacks nothing.
func TestFetchGitTreeKeepsItsFiles(t *testing.T) {
	t.Parallel()
	_, mirror, files, oids := gitTreeFetchTestMirror(t, 120)
	trace := filepath.Join(t.TempDir(), "trace")

	counts := fetchGitTestRead(t, mirror, trace, files, oids)
	// The tree brought the files.
	require.NotNil(t, counts.first)
	require.ElementsMatch(t, oids, counts.first.blobs)
	counts.first = nil
	require.Equal(t, gitBlobFetch{selected: 120, missing: 120, requests: []int{1}, trees: 1}, counts)

	traced, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.NotContains(t, string(traced), "maintenance run")
	require.NotContains(t, string(traced), "git repack")

	packs, err := filepath.Glob(filepath.Join(mirror, "objects/pack/*.pack"))
	require.NoError(t, err)
	for _, pack := range packs {
		require.FileExists(t, strings.TrimSuffix(pack, ".pack")+".promisor")
	}
	require.Contains(t, gitMirrorTestRun(t, mirror, "count-objects", "-v"), "count: 0\n")
	require.Equal(t, "blob:none", gitMirrorTestRun(t, mirror, "config", "remote.origin.partialCloneFilter"))

	gitMirrorTestRun(t, mirror, "gc", "--quiet", "--prune=now")
	missing, err := gitMissingObjects(context.Background(), gitutil.NewEngineGitCLI(gitutil.WithDir(mirror)), oids)
	require.NoError(t, err)
	require.Empty(t, missing)
}

// A remote that gives no tree still gives the read its files.
func TestFetchGitTreeRefused(t *testing.T) {
	t.Parallel()
	source, mirror, files, oids := gitTreeFetchTestMirror(t, 120)
	gitMirrorTestRun(t, source, "config", "uploadpackfilter.blob:limit.allow", "false")

	counts := fetchGitTestRead(t, mirror, filepath.Join(t.TempDir(), "trace"), files, oids)
	require.Equal(t, gitBlobFetch{selected: 120, missing: 120, requests: []int{1, 120}, trees: 1}, counts)

	missing, err := gitMissingObjects(context.Background(), gitutil.NewEngineGitCLI(gitutil.WithDir(mirror)), oids)
	require.NoError(t, err)
	require.Empty(t, missing)
}

// gitSparseTestPartialMirror is a blobless mirror of a one-commit source
// holding the commit's trees and only the contents of held, as a sparse tree
// leaves the engine's mirror. It returns the mirror, the commit and each
// path's object ID.
func gitSparseTestPartialMirror(t *testing.T, held ...string) (mirror, sha string, oids map[string]string) {
	t.Helper()
	source := t.TempDir()
	gitMirrorTestRun(t, source, "init", "--quiet", "--initial-branch=main")
	for _, p := range []string{"held.txt", "missing.txt", "dir/also-missing.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte("contents of "+p+"\n"), 0o644))
	}
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "-c", "user.name=Dagger", "-c", "user.email=dagger@localhost", "commit", "--quiet", "-m", "base")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowFilter", "true")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowAnySHA1InWant", "true")
	sha = gitMirrorTestRun(t, source, "rev-parse", "HEAD")
	oids = map[string]string{}
	for _, p := range []string{"held.txt", "missing.txt", "dir/also-missing.txt"} {
		oids[p] = gitMirrorTestRun(t, source, "rev-parse", "HEAD:"+p)
	}

	mirror = t.TempDir()
	gitMirrorTestRun(t, mirror, "init", "--bare", "--quiet")
	gitMirrorTestRun(t, mirror, "remote", "add", "origin", "file://"+source)
	gitMirrorTestRun(t, mirror, "config", "extensions.partialClone", "origin")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.promisor", "true")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.partialCloneFilter", "blob:none")
	gitMirrorTestRun(t, mirror, "fetch", "--quiet", "--filter=blob:none", "--depth=1", "origin", sha)
	for _, p := range held {
		gitMirrorTestRun(t, mirror, "-c", "fetch.negotiationAlgorithm=noop", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--filter=blob:none", "origin", oids[p])
	}
	return mirror, sha, oids
}

// TestGitTreeFilesListsOnlyTheTree asserts that reading a commit's tree in a
// blobless mirror lists the tree and no more: not every object of the commit,
// which on an empty mirror is all of them.
func TestGitTreeFilesListsOnlyTheTree(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mirror, sha, _ := gitSparseTestPartialMirror(t, "held.txt")

	var commands []string
	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(mirror), gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
		gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			commands = append(commands, strings.Join(cmd.Args[1:], " "))
			return cmd.Run()
		}))

	files, err := LoadGitTreeFiles(ctx, git, sha, nil)
	require.NoError(t, err)
	require.True(t, files.Has("dir/also-missing.txt"))
	require.NotEmpty(t, commands)
	for _, c := range commands {
		require.NotContains(t, c, "rev-list", "reading the tree must not walk the commit's objects")
	}
}

// TestListTreeFilesWritesAFileAndRemovesIt asserts that git writes the listing
// into a file of the engine's temp dir itself, not into a pipe that Go empties,
// and that the file is gone afterward, whether the listing worked or not.
func TestListTreeFilesWritesAFileAndRemovesIt(t *testing.T) {
	// not parallel: it sets the engine's temp dir
	ctx := t.Context()
	mirror, sha, _ := gitSparseTestPartialMirror(t, "held.txt")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	left := func() []string {
		entries, err := os.ReadDir(tmp)
		require.NoError(t, err)
		return slices.Collect(func(yield func(string) bool) {
			for _, e := range entries {
				if !yield(e.Name()) {
					return
				}
			}
		})
	}

	var stdout any
	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(mirror), gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
		gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			stdout = cmd.Stdout
			require.Len(t, left(), 1, "the file exists while git runs")
			return cmd.Run()
		}))

	listing, err := listTreeFiles(ctx, git, sha)
	require.NoError(t, err)
	require.IsType(t, (*os.File)(nil), stdout, "git writes the listing itself")
	require.Contains(t, string(listing), "\tdir/also-missing.txt\x00")
	require.Contains(t, string(listing), "\theld.txt\x00")
	require.Empty(t, left())

	_, err = listTreeFiles(ctx, git, strings.Repeat("0", 40))
	require.Error(t, err)
	require.Empty(t, left(), "a failed listing leaves no file")
}

// TestGitMissingObjects asserts that what a fetch of some objects would take is
// exactly the ones the mirror lacks, and that it asks the mirror about those
// objects only.
func TestGitMissingObjects(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mirror, _, oids := gitSparseTestPartialMirror(t, "held.txt")

	var stdin []string
	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(mirror), gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
		gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			if cmd.Stdin != nil {
				in, err := io.ReadAll(cmd.Stdin)
				if err != nil {
					return err
				}
				stdin = append(stdin, string(in))
				cmd.Stdin = strings.NewReader(string(in))
			}
			return cmd.Run()
		}))

	asked := []string{oids["held.txt"], oids["missing.txt"], oids["dir/also-missing.txt"]}
	lacking, err := gitMissingObjects(ctx, git, asked)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{oids["missing.txt"], oids["dir/also-missing.txt"]}, lacking)
	require.Equal(t, []string{strings.Join(slices.Sorted(slices.Values(asked)), "\n") + "\n"}, stdin)
}

// TestGitTreeFilesLoadsContentsByObjectID asserts what a workspace's plan gets
// when it reads files by their object IDs, as __sparseFiles reads them, rather
// than from the mirror: the bytes the mirror holds for each file, in one load
// of the files it asks for, with nothing loaded twice and no mirror held.
//
// The bytes are not a given. checkout-index applies the attributes of the
// files it writes, and cat-file blob doesn't, so a tree whose attributes say
// `* text eol=crlf` writes a file with CRLF line ends when its .gitattributes is
// written along with it. The list the plan sends holds only the files it asks
// for, so none is converted.
func TestGitTreeFilesLoadsContentsByObjectID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := historyRepo(t, "sha1")
	for p, content := range map[string]string{
		".gitattributes":         "* text eol=crlf\n",
		"dagger.toml":            "name = \"ws\"\nsource = \"mod\"\n",
		"mod/dagger-module.toml": "name = \"mod\"\nsdk = \"go\"\n",
		"mod/other.txt":          "not asked for\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte(content), 0o644))
	}
	require.NoError(t, os.Symlink("dagger.toml", filepath.Join(source, "link.toml")))
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "commit", "-m", "base")
	sha := gitMirrorTestRun(t, source, "rev-parse", "HEAD")

	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(filepath.Join(source, ".git")))
	files, err := LoadGitTreeFiles(ctx, git, sha, nil)
	require.NoError(t, err)
	oid := func(p string) string { return gitMirrorTestRun(t, source, "rev-parse", sha+":"+p) }

	// What the mirror holds for each file is the bytes of its object.
	asked := []string{"dagger.toml", "mod/dagger-module.toml"}
	want := map[string][]byte{}
	for _, p := range asked {
		want[p], err = git.Run(ctx, "cat-file", "blob", oid(p))
		require.NoError(t, err)
		require.NotContains(t, string(want[p]), "\r")
	}

	// The write that loads one list, the same one __sparseFiles runs.
	var loads [][]string
	written := func(list []string) GitFileReader {
		root := t.TempDir()
		require.NoError(t, writeSparseFiles(ctx, git, root, list, nil))
		return func(_ context.Context, p string) ([]byte, error) {
			return os.ReadFile(filepath.Join(root, gitSparseTreeDir, p))
		}
	}
	files.load = func(_ context.Context, list []string) (GitFileReader, error) {
		loads = append(loads, list)
		return written(list), nil
	}

	_, err = files.Read(ctx, "dagger.toml")
	require.ErrorContains(t, err, "weren't loaded", "a file is read after it is loaded")

	// A symlink and a path the tree doesn't have have nothing to load; the
	// others are loaded in one request, as the list a read of them would send.
	require.NoError(t, files.Fetch(ctx, []string{"mod/dagger-module.toml", "link.toml", "no/such/path", "dagger.toml", "dagger.toml"}))
	// The list is sorted as a read's is, by what each entry says.
	require.Equal(t, [][]string{slices.Sorted(slices.Values([]string{
		gitModeFile + " " + oid("dagger.toml") + " dagger.toml",
		gitModeFile + " " + oid("mod/dagger-module.toml") + " mod/dagger-module.toml",
	}))}, loads)
	for _, p := range asked {
		got, err := files.Read(ctx, p)
		require.NoError(t, err)
		require.Equal(t, string(want[p]), string(got), p)
	}
	_, err = files.Read(ctx, "link.toml")
	require.ErrorIs(t, err, ErrGitTreeEntryHasNoContents, "a symlink's contents are its target, which a loaded file can't give")
	_, err = files.Read(ctx, "no/such/path")
	require.ErrorIs(t, err, os.ErrNotExist)

	// What was loaded isn't loaded again.
	require.NoError(t, files.Fetch(ctx, asked))
	require.Len(t, loads, 1)

	// The difference this guards: with the attribute file among the files
	// written, the same objects are written with CRLF line ends.
	converted := written([]string{
		gitModeFile + " " + oid(".gitattributes") + " .gitattributes",
		gitModeFile + " " + oid("dagger.toml") + " dagger.toml",
	})
	got, err := converted(ctx, "dagger.toml")
	require.NoError(t, err)
	require.Contains(t, string(got), "\r\n")
	require.NotEqual(t, string(want["dagger.toml"]), string(got))
}

// gitSparseTestMount is GitSparseFilesMount over the mirror git reads, as
// __sparseFiles writes the files it is asked for: into a snapshot of their own,
// with their object times.
func gitSparseTestMount(t *testing.T, git *gitutil.GitCLI) GitSparseFilesMount {
	return func(ctx context.Context, list []string, use func(dir string) error) error {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			return err
		}
		if err := writeSparseFiles(ctx, git, root, list, nil); err != nil {
			return err
		}
		objects := gitCheckoutObjects{}
		for _, entry := range list {
			_, oid, p := splitGitSparseReadFile(entry)
			objects[path.Join(gitSparseTreeDir, p)] = oid
		}
		if err := normalizeGitCheckoutTimes(ctx, root, "", objects); err != nil {
			return err
		}
		return use(filepath.Join(root, gitSparseTreeDir))
	}
}

// referenceSparseTree writes a sparse tree as it was written before its files
// came from a read by object ID: out of the mirror that holds their objects,
// with one checkout-index of the files the manifest marks as held.
func referenceSparseTree(ctx context.Context, files *GitTreeFiles, git *gitutil.GitCLI, snapshotRoot string, marks map[string]byte) error {
	held := make([]string, 0, len(marks))
	for p, mark := range marks {
		if (mark == gitSparseEntryFile || mark == gitSparseEntrySymlink) && files.Has(p) {
			held = append(held, p)
		}
	}
	slices.Sort(held)
	dest := filepath.Join(snapshotRoot, gitSparseTreeDir)
	rootInfo, err := os.Stat(snapshotRoot)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dest, rootInfo.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chmod(dest, rootInfo.Mode().Perm()); err != nil {
		return err
	}
	var index bytes.Buffer
	for _, p := range held {
		entry := files.entries[p]
		fmt.Fprintf(&index, "%s %s\t%s\x00", entry.mode, entry.oid, p)
	}
	indexFile := filepath.Join(snapshotRoot, "index")
	checkout := git.New(gitutil.WithWorkTree(dest), gitutil.WithIndexFile(indexFile))
	if _, err := checkout.RunWithStdin(ctx, &index, "update-index", "-z", "--add", "--index-info"); err != nil {
		return err
	}
	if _, err := checkout.Run(ctx, "checkout-index", "--all", "--force"); err != nil {
		return err
	}
	return os.Remove(indexFile)
}

// gitTestTreeEntry is what a tree holds at a path, as far as a reader of the
// tree can tell.
type gitTestTreeEntry struct {
	Type     os.FileMode
	Perm     os.FileMode
	UID, GID uint32
	Size     int64
	Time     time.Time
	Content  string
}

// gitTestTree lists everything below root.
func gitTestTree(t *testing.T, root string) map[string]gitTestTreeEntry {
	t.Helper()
	out := map[string]gitTestTreeEntry{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		entry := gitTestTreeEntry{Type: info.Mode().Type(), Perm: info.Mode().Perm(), Time: info.ModTime()}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			entry.UID, entry.GID = st.Uid, st.Gid
		}
		switch {
		case info.Mode().IsRegular():
			content, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entry.Size, entry.Content = info.Size(), string(content)
		case info.Mode()&os.ModeSymlink != 0:
			entry.Content, err = os.Readlink(p)
			if err != nil {
				return err
			}
		}
		out[filepath.ToSlash(rel)] = entry
		return nil
	}))
	return out
}

// A sparse tree whose files come from a read by object ID is the tree its files
// come to from the mirror: the same paths and directories, contents with the
// tree's attributes applied, modes, symlinks and their targets, owners and
// times, and for each commit of a history whether it changes a held file, an
// unheld one, or the directories.
func TestGitSparseTreeFromLoadedFilesIsTheTreeFromTheMirror(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := historyRepo(t, "sha1")
	write := func(files map[string]string) {
		for p, content := range files {
			require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte(content), 0o644))
		}
	}
	commit := func(msg string) string {
		gitMirrorTestRun(t, source, "add", "-A")
		gitMirrorTestRun(t, source, "commit", "-m", msg)
		return gitMirrorTestRun(t, source, "rev-parse", "HEAD")
	}
	write(map[string]string{
		// Attributes convert what they cover when written along with it.
		".gitattributes":          "*.txt text eol=crlf\n",
		"sub/.gitattributes":      "*.dat -text\n",
		".gitignore":              "ignored\n",
		"sub/.gitignore":          "also-ignored\n",
		"dagger.toml":             "name = \"ws\"\n",
		"notes.txt":               "line one\nline two\n",
		"sub/deep/held.txt":       "held\nand converted\n",
		"sub/deep/raw.dat":        "raw\nbytes\n",
		"sub/unheld.txt":          "not held\n",
		"unheld-dir/only.txt":     "a directory with no held file\n",
		"unheld-dir/nested/x.txt": "x\n",
	})
	require.NoError(t, os.WriteFile(filepath.Join(source, "run.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Symlink("notes.txt", filepath.Join(source, "link-to-file")))
	require.NoError(t, os.Symlink("unheld-dir/nested", filepath.Join(source, "link-to-dir")))
	require.NoError(t, os.Symlink("../nowhere", filepath.Join(source, "sub", "dangling")))
	x := commit("x")

	// y changes a file no tree holds, and makes a directory.
	write(map[string]string{"sub/unheld.txt": "edited, not held\n", "newdir/deeper/f.txt": "new\n"})
	y := commit("y")
	// z changes a held file.
	write(map[string]string{"dagger.toml": "name = \"ws\"\nsource = \"mod\"\n"})
	z := commit("z")

	planned := []string{"dagger.toml", "sub/deep/held.txt", "run.sh", "sub/deep/raw.dat"}
	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(filepath.Join(source, ".git")))
	build := func(sha string) (reference, loaded map[string]gitTestTreeEntry, held []string) {
		files, err := LoadGitTreeFiles(ctx, git, sha, nil)
		require.NoError(t, err)
		marks := parseGitSparseManifest(files.sparseManifest(planned)).entries

		// A snapshot's root is 0755; a temporary directory's is not.
		referenceRoot, loadedRoot := t.TempDir(), t.TempDir()
		require.NoError(t, os.Chmod(referenceRoot, 0o755))
		require.NoError(t, os.Chmod(loadedRoot, 0o755))
		require.NoError(t, referenceSparseTree(ctx, files, git, referenceRoot, marks))
		require.NoError(t, files.writeSparseDirs(referenceRoot))
		require.NoError(t, normalizeGitCheckoutTimes(ctx, referenceRoot, "", files.checkoutObjects()))

		held = files.heldEntries(marks)
		require.NoError(t, files.writeSparseTree(ctx, layercopy.Mount{Root: loadedRoot}, held, gitSparseTestMount(t, git)))
		require.NoError(t, files.writeSparseDirs(loadedRoot))
		require.NoError(t, normalizeGitCheckoutTimes(ctx, loadedRoot, "", files.checkoutObjects()))
		return gitTestTree(t, referenceRoot), gitTestTree(t, loadedRoot), held
	}

	heldAt := map[string][]string{}
	for name, sha := range map[string]string{"x": x, "y": y, "z": z} {
		reference, loaded, held := build(sha)
		require.Equal(t, reference, loaded, "the tree at %s", name)
		heldAt[name] = held

		// The comparison covers what it is meant to: attributes applied, a
		// mode, symlinks to a file, a directory and nothing, and directories
		// no held file is in.
		require.Equal(t, "held\r\nand converted\r\n", loaded["tree/sub/deep/held.txt"].Content)
		require.Equal(t, "raw\nbytes\n", loaded["tree/sub/deep/raw.dat"].Content)
		require.Equal(t, os.FileMode(0o755), loaded["tree/run.sh"].Perm)
		require.Equal(t, "notes.txt", loaded["tree/link-to-file"].Content)
		require.Equal(t, "unheld-dir/nested", loaded["tree/link-to-dir"].Content)
		require.Equal(t, "../nowhere", loaded["tree/sub/dangling"].Content)
		require.Equal(t, os.ModeDir, loaded["tree/unheld-dir/nested"].Type)
		require.NotContains(t, loaded, "tree/sub/unheld.txt")
		require.NotContains(t, loaded, "tree/notes.txt")
	}

	// A commit that changes no held file lists the files the commit before it
	// listed, which is the same read of them; one that changes a held file
	// doesn't.
	require.Equal(t, heldAt["x"], heldAt["y"])
	require.NotEqual(t, heldAt["y"], heldAt["z"])

	// Nothing held: a tree of directories and no read of any files.
	files, err := LoadGitTreeFiles(ctx, git, x, nil)
	require.NoError(t, err)
	root := t.TempDir()
	require.NoError(t, files.writeSparseTree(ctx, layercopy.Mount{Root: root}, nil, func(context.Context, []string, func(string) error) error {
		return errors.New("a tree that holds no files reads none")
	}))
	require.DirExists(t, filepath.Join(root, gitSparseTreeDir))
}

// TestGitSparseDirs asserts the plan of a sparse tree's directories: every
// directory of the tree, each once, each after its parent.
func TestGitSparseDirs(t *testing.T) {
	t.Parallel()
	paths := []string{
		"top.txt",
		"a/one.txt",
		"a/two.txt",
		"a/b/c/deep.txt",
		"a/b/c/deeper.txt",
		"a.b/file.txt",
		"a-b/file.txt",
		"x/y/z/link",
		".github/workflows/ci.yml",
	}
	dirs := gitSparseDirs(paths)
	require.ElementsMatch(t, []string{".github", ".github/workflows", "a", "a/b", "a/b/c", "a.b", "a-b", "x", "x/y", "x/y/z"}, dirs)
	seen := map[string]int{}
	for i, d := range dirs {
		_, dup := seen[d]
		require.False(t, dup, "directory %q planned twice", d)
		seen[d] = i
	}
	for _, d := range dirs {
		if parent := path.Dir(d); parent != "." {
			require.Less(t, seen[parent], seen[d], "%q planned before its parent %q", d, parent)
		}
	}
	require.Empty(t, gitSparseDirs([]string{"only.txt"}))
}

// A sparse tree's lists are written in path order, so two runs of one commit
// write the same bytes: __sparseWorkspaceLists declares that its content
// follows from its inputs. A tree of many paths ranged in
// map order would write them in another order nearly every time.
func TestGitSparseTreeListsAreInPathOrder(t *testing.T) {
	t.Parallel()
	files := &GitTreeFiles{entries: map[string]gitTreeEntry{}}
	var objects, gitlinks bytes.Buffer
	var paths []string
	for i := range 64 {
		paths = append(paths, fmt.Sprintf("d%02d/f", i))
	}
	for _, p := range paths {
		mode := "100644"
		if strings.HasSuffix(p[:3], "7") {
			mode = gitModeGitlink
			gitlinks.WriteByte(gitSparseEntryGitlink)
			gitlinks.WriteString(p)
			gitlinks.WriteByte(0)
		}
		files.entries[p] = gitTreeEntry{mode: mode, oid: "oid-" + p}
		objects.WriteString(mode + " oid-" + p + " " + p)
		objects.WriteByte(0)
	}
	require.Equal(t, objects.String(), string(files.objectList()))

	require.Equal(t, gitlinks.String(), string(files.submodulesManifest()))
}

// A sparse tree's files have the times a full checkout of the commit gives the
// same paths, those of their object IDs, so what a read selects is the same
// from either. Its lists, and every directory, keep the fixed time.
func TestGitSparseTreeFilesHaveTheirObjectTimes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := historyRepo(t, "sha1")
	for p, content := range map[string]string{
		"a.txt":              "a",
		"dir/b.txt":          "b",
		"dir/deeper/c.txt":   "c",
		"unselected.txt":     "not written to the sparse tree",
		"dir/also-not-there": "nor this",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte(content), 0o644))
	}
	require.NoError(t, os.Symlink("b.txt", filepath.Join(source, "dir", "link")))
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "commit", "-m", "base")
	sha := gitMirrorTestRun(t, source, "rev-parse", "HEAD")

	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(filepath.Join(source, ".git")))
	files, err := LoadGitTreeFiles(ctx, git, sha, nil)
	require.NoError(t, err)
	// The lists and the tree are two snapshots, as __sparseWorkspaceLists and
	// __sparseWorkspaceTree write them.
	manifest := files.sparseManifest([]string{"a.txt", "dir/deeper/c.txt"})
	lists := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(lists, gitSparseObjectsFile), files.objectList(), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(lists, gitSparseManifestFile), manifest, 0o600))
	require.NoError(t, normalizeGitCheckoutTimes(ctx, lists, "", nil))
	root := t.TempDir()
	require.NoError(t, files.writeSparseTree(ctx, layercopy.Mount{Root: root}, files.heldEntries(parseGitSparseManifest(manifest).entries), gitSparseTestMount(t, git)))
	require.NoError(t, files.writeSparseDirs(root))
	require.NoError(t, normalizeGitCheckoutTimes(ctx, root, "", files.checkoutObjects()))

	// The paths written are the two selected, and the symlink every sparse tree holds.
	all := gitTreeObjects(t, source, sha, "")
	written := gitCheckoutObjects{}
	for _, p := range []string{"a.txt", "dir/deeper/c.txt", "dir/link"} {
		written[p] = all[p]
	}
	tree := filepath.Join(root, gitSparseTreeDir)
	requireGitObjectTimes(t, tree, written)

	full := t.TempDir()
	require.NoError(t, doLocalGitTreeCheckout(ctx, gitutil.NewEngineGitCLI(gitutil.WithDir(source)), localTreeCheckoutCLI(full), nil, source, &gitutil.Ref{SHA: sha}))
	for p := range written {
		sparse, err := os.Lstat(filepath.Join(tree, p))
		require.NoError(t, err)
		whole, err := os.Lstat(filepath.Join(full, p))
		require.NoError(t, err)
		require.Equal(t, whole.ModTime().Unix(), sparse.ModTime().Unix(), "time of %s in a sparse tree and in a full checkout", p)
	}

	for _, list := range []string{gitSparseObjectsFile, gitSparseManifestFile} {
		info, err := os.Lstat(filepath.Join(lists, list))
		require.NoError(t, err)
		require.Equal(t, gitCheckoutTime.Unix(), info.ModTime().Unix(), list)
	}
}

// The lock a Git workspace holds is identified by the lists of its sparse tree
// as the engine finds it in the full tree: the file at the canonical path, else
// the one at the legacy path, else none. A file is identified as any read of it
// is, so the same lock at two commits is one identity and an edit to it is
// another; a lock the lists cannot tell is not identified.
func TestGitSparseLockIdentity(t *testing.T) {
	t.Parallel()
	const reg, exe, link = gitModeFile, gitModeExecutable, gitModeSymlink
	tree := func(entries ...gitSparseTestEntry) *gitSparseManifest {
		return gitSparseTestManifest(append([]gitSparseTestEntry{
			{reg, "m0", "main.go"},
			{reg, "x0", "app/x.go"},
		}, entries...)...)
	}
	identity := func(t *testing.T, m *gitSparseManifest, lock string) string {
		t.Helper()
		id, ok := m.lockIdentity(lock)
		require.True(t, ok, "the lists tell the lock at %q", lock)
		return id
	}
	undecided := func(t *testing.T, m *gitSparseManifest, lock string) {
		t.Helper()
		id, ok := m.lockIdentity(lock)
		require.False(t, ok, "identity %q", id)
	}

	t.Run("no lock", func(t *testing.T) {
		t.Parallel()
		// a workspace that holds none has the same identity whatever else it
		// holds, whether or not it has the directory a legacy lock sits in
		require.Equal(t, workspaceLockNone, identity(t, tree(), "dagger.lock"))
		require.Equal(t, workspaceLockNone, identity(t, tree(gitSparseTestEntry{reg, "c0", "docs/readme"}), "dagger.lock"))
		require.Equal(t, workspaceLockNone, identity(t, tree(gitSparseTestEntry{reg, "c0", ".dagger/config"}), "dagger.lock"))
		require.Equal(t, workspaceLockNone, identity(t, tree(), "app/dagger.lock"), "a lock in a directory of the tree")
		require.Equal(t, workspaceLockNone, identity(t, tree(), "nowhere/dagger.lock"), "a lock in a directory the tree does not have")
		// a lock elsewhere is none for the workspace that looks at its own path
		require.Equal(t, workspaceLockNone, identity(t, tree(gitSparseTestEntry{reg, "l0", "app/dagger.lock"}), "dagger.lock"))
	})

	t.Run("a lock that is a file", func(t *testing.T) {
		t.Parallel()
		lock := gitSparseTestEntry{reg, "l0", "dagger.lock"}
		base := identity(t, tree(lock), "dagger.lock")
		require.NotEqual(t, workspaceLockNone, base)
		require.Equal(t, base, identity(t, tree(lock, gitSparseTestEntry{reg, "m1", "main.go"}, gitSparseTestEntry{reg, "n0", "app/new.go"}), "dagger.lock"), "what else a commit holds is not the lock")
		require.Equal(t, base, identity(t, tree(lock, gitSparseTestEntry{reg, "g0", "other/.gitattributes"}), "dagger.lock"), "attributes of another directory do not apply")
		require.NotEqual(t, base, identity(t, tree(gitSparseTestEntry{reg, "l1", "dagger.lock"}), "dagger.lock"), "an edited lock")
		require.NotEqual(t, base, identity(t, tree(gitSparseTestEntry{exe, "l0", "dagger.lock"}), "dagger.lock"), "a lock of another mode")
		require.NotEqual(t, base, identity(t, tree(lock, gitSparseTestEntry{reg, "g0", ".gitattributes"}), "dagger.lock"), "attributes that apply to it")

		nested := gitSparseTestEntry{reg, "l0", "app/dagger.lock"}
		inApp := identity(t, tree(nested), "app/dagger.lock")
		require.NotEqual(t, workspaceLockNone, inApp)
		require.NotEqual(t, base, inApp, "the same file at another path is another read")
		require.NotEqual(t, inApp, identity(t, tree(gitSparseTestEntry{reg, "l1", "app/dagger.lock"}), "app/dagger.lock"))
	})

	t.Run("the legacy lock", func(t *testing.T) {
		t.Parallel()
		legacy := gitSparseTestEntry{reg, "l0", ".dagger/lock"}
		only := identity(t, tree(legacy), "dagger.lock")
		require.NotEqual(t, workspaceLockNone, only, "the engine reads the legacy file where there is no canonical one")
		require.NotEqual(t, only, identity(t, tree(gitSparseTestEntry{reg, "l1", ".dagger/lock"}), "dagger.lock"))

		// the canonical file is the one that is read, whatever the legacy one holds
		both := identity(t, tree(gitSparseTestEntry{reg, "c0", "dagger.lock"}, legacy), "dagger.lock")
		require.Equal(t, both, identity(t, tree(gitSparseTestEntry{reg, "c0", "dagger.lock"}, gitSparseTestEntry{reg, "l1", ".dagger/lock"}), "dagger.lock"))
		require.Equal(t, both, identity(t, tree(gitSparseTestEntry{reg, "c0", "dagger.lock"}), "dagger.lock"))
		require.NotEqual(t, both, only)

		appLegacy := identity(t, tree(gitSparseTestEntry{reg, "l0", "app/.dagger/lock"}), "app/dagger.lock")
		require.NotEqual(t, workspaceLockNone, appLegacy)
	})

	t.Run("a lock the lists cannot tell", func(t *testing.T) {
		t.Parallel()
		// a symlink or a directory where the lock is, or on the way to it
		undecided(t, tree(gitSparseTestEntry{link, "s0", "dagger.lock"}), "dagger.lock")
		undecided(t, tree(gitSparseTestEntry{reg, "d0", "dagger.lock/inside"}), "dagger.lock")
		undecided(t, tree(gitSparseTestEntry{link, "s0", ".dagger"}), "dagger.lock")
		undecided(t, tree(gitSparseTestEntry{reg, "d0", ".dagger"}), "dagger.lock")
		undecided(t, tree(gitSparseTestEntry{link, "s0", "linked"}), "linked/dagger.lock")
		undecided(t, tree(gitSparseTestEntry{link, "s0", "dagger.lock"}, gitSparseTestEntry{reg, "l0", ".dagger/lock"}), "dagger.lock")
		// a legacy lock that is a symlink is no file the engine reads, and its
		// canonical path is absent
		undecided(t, tree(gitSparseTestEntry{link, "s0", ".dagger/lock"}), "dagger.lock")

		// a tree whose lists do not say what it holds
		noObjects := tree()
		noObjects.objects = nil
		undecided(t, noObjects, "dagger.lock")
		submodules := tree(gitSparseTestEntry{reg, "l0", "dagger.lock"})
		submodules.submodules = true
		undecided(t, submodules, "dagger.lock")
	})
}
