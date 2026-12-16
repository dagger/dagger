package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// sparseShareQueryServer is the part of an engine a shared sparse tree build
// reads from its Query: the snapshot store and its leases.
type sparseShareQueryServer struct {
	*mockServer
	store *testutil.Store
}

func (s *sparseShareQueryServer) SnapshotManager() bkcache.SnapshotManager { return s.store.Manager }

func (s *sparseShareQueryServer) LeaseManager() *bkcache.LeaseManager {
	return s.store.Leases.(*bkcache.LeaseManager)
}

// sparseShareEnv is what the sessions of one engine share while they ask for
// the same sparse tree: a snapshot store and the dagql cache.
type sparseShareEnv struct {
	store *testutil.Store
	cache *dagql.Cache
	query *Query
}

func newSparseShareEnv(t *testing.T) *sparseShareEnv {
	t.Helper()
	store := testutil.NewStore(t)
	cache, err := dagql.NewCache(t.Context(), "", store.Manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	return &sparseShareEnv{
		store: store,
		cache: cache,
		query: &Query{Server: &sparseShareQueryServer{mockServer: &mockServer{}, store: store}},
	}
}

// requireOperationLeasesReleased fails the test unless every operation lease
// the sessions' calls and builds took has been deleted.
func (env *sparseShareEnv) requireOperationLeasesReleased(t *testing.T) {
	t.Helper()
	held, err := env.store.Leases.List(t.Context())
	require.NoError(t, err)
	for _, lease := range held {
		// The label bkcache gives the lease an operation scope creates.
		require.NotEqual(t, "true", lease.Labels["dagger.io/operation"], "lease %s is still held", lease.ID)
	}
}

// sparseShareSession is one session's call for the sparse tree, as its
// resolver makes it.
type sparseShareSession struct {
	ctx context.Context
	// cancel is the caller of the call giving up on it.
	cancel context.CancelFunc
	// endCall is the resolver ending the call: it releases the operation lease
	// the resolver gave the call.
	endCall func()
	// remove removes the session, as its closing does: its scope is closed
	// before anything it holds is torn down.
	remove func()
}

func (env *sparseShareEnv) session(t *testing.T, id string) *sparseShareSession {
	t.Helper()
	// Leases are issued like a session's: under its authority, which refuses
	// to extend the scope once the session is removed.
	authority := engine.NewClientScopeAuthority()
	var lease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	lease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLeaseWithDelegation(kind, owner, func() {},
			func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
				if authority.Closed() {
					return nil, fmt.Errorf("session %q is closed", id)
				}
				return lease(kind, owner), nil
			}, nil, authority)
	}
	root := lease(engine.ClientLeaseRequest, "test request")
	t.Cleanup(root.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{SessionID: id, ClientID: id + "-client"}, root)
	require.NoError(t, err)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, env.cache), env.query)
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	ctx, release, err := bkcache.WithLazyLease(ctx, env.query.LeaseManager(), bkcache.MakeTemporary)
	require.NoError(t, err)
	return &sparseShareSession{
		ctx:     ctx,
		cancel:  cancel,
		endCall: func() { require.NoError(t, release(context.WithoutCancel(ctx))) },
		remove:  authority.Close,
	}
}

type sparseShareResult struct {
	dir *Directory
	err error
}

// ask is the session asking for the sparse tree of key, built with build.
func (s *sparseShareSession) ask(env *sparseShareEnv, key string, build *sparseShareBuild) <-chan sparseShareResult {
	done := make(chan sparseShareResult, 1)
	go func() {
		dir, err := shareGitSparseTree(s.ctx, env.query, key, build.build)
		done <- sparseShareResult{dir, err}
	}()
	return done
}

// sparseShareBuild is a build that makes a snapshot as buildSparseTree does,
// writing and committing it under the lease its context carries. It stops
// after its writes, until the test lets it commit, to hold the build open while
// the sessions waiting for it change.
type sparseShareBuild struct {
	env     *sparseShareEnv
	content string
	runs    atomic.Int32
	// written is closed once a run has written its files.
	written     chan struct{}
	writtenOnce sync.Once
	// proceed lets the run commit when it is closed.
	proceed chan struct{}
	// fail, when set, is asked once the run may proceed, and fails the run
	// with the error it returns.
	fail func(ctx context.Context) error
}

func (env *sparseShareEnv) newBuild(content string) *sparseShareBuild {
	return &sparseShareBuild{
		env:     env,
		content: content,
		written: make(chan struct{}),
		proceed: make(chan struct{}),
	}
}

func (b *sparseShareBuild) build(ctx context.Context) (_ bkcache.ImmutableRef, rerr error) {
	b.runs.Add(1)
	mutable, err := b.env.query.SnapshotManager().New(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			mutable.Release(context.WithoutCancel(ctx))
		}
	}()
	mounted, err := mutable.Mount(ctx, false)
	if err != nil {
		return nil, err
	}
	mounter := bkcache.LocalMounter(mounted)
	root, err := mounter.Mount()
	if err != nil {
		return nil, err
	}
	file := filepath.Join(root, "file")
	err = errors.Join(
		os.WriteFile(file, []byte(b.content), 0o640),
		os.Chtimes(file, testutil.FileTime, testutil.FileTime),
		mounter.Unmount(),
	)
	if err != nil {
		return nil, err
	}
	b.writtenOnce.Do(func() { close(b.written) })
	select {
	case <-b.proceed:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if b.fail != nil {
		if err := b.fail(ctx); err != nil {
			return nil, err
		}
	}
	return mutable.Commit(ctx)
}

// awaitBuildWritten waits until the build has written its files. The call that
// runs it returns first when the build fails before that, and its error is what
// failed.
func awaitBuildWritten(t *testing.T, build *sparseShareBuild, result <-chan sparseShareResult) {
	t.Helper()
	select {
	case <-build.written:
	case got := <-result:
		t.Fatalf("the call returned before its build wrote its files: %v", got.err)
	}
}

// awaitSharedBuildWaiters waits until n sessions' calls wait for a shared
// sparse tree build, without relying on a delay. A call that has joined a build
// is in the cache's wait, which the goroutines' stacks show.
func awaitSharedBuildWaiters(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		buf := make([]byte, 1<<20)
		for {
			size := runtime.Stack(buf, true)
			if size < len(buf) {
				buf = buf[:size]
				break
			}
			buf = make([]byte, 2*len(buf))
		}
		waiting := 0
		for stack := range strings.SplitSeq(string(buf), "\n\n") {
			if strings.Contains(stack, "(*Cache).waitArbitrary(") && strings.Contains(stack, "joinGitSparseTreeBuild(") {
				waiting++
			}
		}
		return waiting >= n
	}, 10*time.Second, 5*time.Millisecond)
}

func requireSparseTree(t *testing.T, dir *Directory, content string) {
	t.Helper()
	snap, ok := dir.Snapshot.Peek()
	require.True(t, ok)
	testutil.CheckFile(t, snap, "file", content)
	require.NoError(t, snap.Release(t.Context()))
}

// A session whose call started a build can end its call while another session
// still waits for the build. The build holds the snapshot under a lease of its
// own, so the waiting session gets the tree.
func TestSharedGitSparseTreeOutlivesTheCallThatStartedIt(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b := env.session(t, "a"), env.session(t, "b")
	build := env.newBuild("tree")

	aResult := a.ask(env, "key", build)
	awaitBuildWritten(t, build, aResult)
	// The build B would run if it didn't join A's, which the test checks it
	// doesn't.
	joiner := env.newBuild("joiner")
	close(joiner.proceed)
	bResult := b.ask(env, "key", joiner)
	awaitSharedBuildWaiters(t, 2)

	// A's caller gives up, and A's resolver ends the call, with the build
	// still to commit.
	a.cancel()
	require.ErrorIs(t, (<-aResult).err, context.Canceled)
	a.endCall()
	close(build.proceed)

	got := <-bResult
	require.NoError(t, got.err)
	requireSparseTree(t, got.dir, "tree")
	require.EqualValues(t, 1, build.runs.Load(), "the build ran once")
	require.Zero(t, joiner.runs.Load(), "the waiting session built nothing")

	// The build's snapshot and lease are released with the last session that
	// owns it.
	require.NoError(t, env.cache.ReleaseSession(t.Context(), "b"))
	env.requireOperationLeasesReleased(t)
}

// A build whose session is removed while another session waits for it fails
// when it reaches for what its session held, and the waiting session builds the
// tree itself.
func TestSharedGitSparseTreeIsTakenOverFromARemovedSession(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b := env.session(t, "a"), env.session(t, "b")
	aBuild := env.newBuild("from a")
	// What A's build fails on once its session is gone, as reaching for its
	// credentials or its services does.
	aBuild.fail = func(ctx context.Context) error {
		if scope, ok := engine.ClientScopeFromContext(ctx); ok && scope.Lease().SessionClosed() {
			return errors.New("the session's credentials are gone")
		}
		return nil
	}
	bBuild := env.newBuild("from b")
	close(bBuild.proceed)

	aResult := a.ask(env, "key", aBuild)
	awaitBuildWritten(t, aBuild, aResult)
	bResult := b.ask(env, "key", bBuild)
	awaitSharedBuildWaiters(t, 2)

	a.remove()
	a.cancel()
	require.Error(t, (<-aResult).err)
	a.endCall()
	close(aBuild.proceed)

	got := <-bResult
	require.NoError(t, got.err)
	requireSparseTree(t, got.dir, "from b")
	require.EqualValues(t, 1, aBuild.runs.Load())
	require.EqualValues(t, 1, bBuild.runs.Load(), "the waiting session took the build over")

	require.NoError(t, env.cache.ReleaseSession(t.Context(), "b"))
	env.requireOperationLeasesReleased(t)
}

// Sessions that wait for a build that failed on its own, with every session
// still there, get its failure: the next run would fail the same way, and a
// failed sparse tree is read from the full tree.
func TestSharedGitSparseTreeFailureReachesEverySessionWaiting(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b := env.session(t, "a"), env.session(t, "b")
	failure := errors.New("git failed")
	aBuild := env.newBuild("from a")
	aBuild.fail = func(context.Context) error { return failure }
	bBuild := env.newBuild("from b")
	close(bBuild.proceed)

	aResult := a.ask(env, "key", aBuild)
	awaitBuildWritten(t, aBuild, aResult)
	bResult := b.ask(env, "key", bBuild)
	awaitSharedBuildWaiters(t, 2)
	close(aBuild.proceed)

	require.ErrorIs(t, (<-aResult).err, failure)
	require.ErrorIs(t, (<-bResult).err, failure)
	require.EqualValues(t, 1, aBuild.runs.Load())
	require.Zero(t, bBuild.runs.Load(), "the waiting session didn't build again")
	// The failed build released the lease it took.
	env.requireOperationLeasesReleased(t)
}

// A waiter takes a build over only while it is still waiting and its own
// session is there to build with: one that gave up builds nothing, and one
// whose session was removed too fails instead of building again.
func TestSharedGitSparseTreeTakeoverNeedsALiveWaiter(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b := env.session(t, "a"), env.session(t, "b")
	aBuild := env.newBuild("from a")
	aBuild.fail = func(context.Context) error { return errors.New("the session's credentials are gone") }
	bBuild := env.newBuild("from b")
	close(bBuild.proceed)

	aResult := a.ask(env, "key", aBuild)
	awaitBuildWritten(t, aBuild, aResult)
	bResult := b.ask(env, "key", bBuild)
	awaitSharedBuildWaiters(t, 2)

	a.remove()
	b.cancel()
	require.ErrorIs(t, (<-bResult).err, context.Canceled)
	close(aBuild.proceed)
	require.Error(t, (<-aResult).err)
	require.Zero(t, bBuild.runs.Load(), "a session that gave up builds nothing")
	env.requireOperationLeasesReleased(t)
}

// Two repositories with the same URL and commit, reached through different
// services, are different remotes, so their sparse trees are different builds.
// That holds for services that share a content digest and a hostname: what each
// depends on, such as its own credentials, is in its recipe.
func TestGitSparseTreeServicesKey(t *testing.T) {
	ctx, cache, srv := transferCache(t, testutil.NewStore(t), "", "svc")
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Service]{}))
	first := attachTransferObject(t, ctx, cache, srv, "svc", "first", &Service{})
	second := attachTransferObject(t, ctx, cache, srv, "svc", "second", &Service{})
	// Two services made from different recipes that have the same content.
	content := digest.FromString("same content")
	firstSame, err := first.WithContentDigest(ctx, content)
	require.NoError(t, err)
	secondSame, err := second.WithContentDigest(ctx, content)
	require.NoError(t, err)
	firstDigest, err := firstSame.ContentPreferredDigest(ctx)
	require.NoError(t, err)
	secondDigest, err := secondSame.ContentPreferredDigest(ctx)
	require.NoError(t, err)
	require.Equal(t, firstDigest, secondDigest, "the services have one content digest")
	firstRecipe, err := firstSame.RecipeDigest(ctx)
	require.NoError(t, err)
	secondRecipe, err := secondSame.RecipeDigest(ctx)
	require.NoError(t, err)
	require.NotEqual(t, firstRecipe, secondRecipe, "the services have two recipes")

	key := func(bindings ...ServiceBinding) string {
		got, err := (&RemoteGitRepository{Services: bindings}).servicesKey(ctx)
		require.NoError(t, err)
		return got
	}
	require.Empty(t, key(), "a repository reached directly adds nothing to the key")
	require.NotEmpty(t, key(ServiceBinding{Service: firstSame, Hostname: "git"}))
	require.Equal(t,
		key(ServiceBinding{Service: firstSame, Hostname: "git"}),
		key(ServiceBinding{Service: firstSame, Hostname: "git"}),
		"one service under one name is one key")
	require.NotEqual(t,
		key(ServiceBinding{Service: firstSame, Hostname: "git"}),
		key(ServiceBinding{Service: secondSame, Hostname: "git"}),
		"two services of one content under one name are two keys")
	require.NotEqual(t,
		key(ServiceBinding{Service: firstSame, Hostname: "git"}),
		key(ServiceBinding{Service: firstSame, Hostname: "other"}),
		"one service under two names is two keys")
}
