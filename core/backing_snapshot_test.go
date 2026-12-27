package core

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
)

var backingKinds = []string{"cache volume", "git mirror", "filesync mirror"}

// importedBacking is one backing row of the given kind, exported by A and
// imported into B's persistent cache, not yet used on B.
type importedBacking struct {
	kind  string
	store *testutil.Store
	path  string
	rowID uint64
	// bundle is what A exported and B merged.
	bundle dagql.ValueBundle
	ctx    context.Context
	cache  *dagql.Cache
	srv    *dagql.Server
}

func installBackingClasses(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*CacheVolume]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*RemoteGitMirror]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ClientFilesyncMirror]{}))
}

func newImportedBacking(t *testing.T, kind string) *importedBacking {
	t.Helper()
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	aCtx, a, aSrv := transferCache(t, aStore, "", "a")
	installBackingClasses(aSrv)
	aQuery, err := CurrentQuery(aCtx)
	require.NoError(t, err)
	var root dagql.AnyResult
	switch kind {
	case "cache volume":
		vol := NewCache("k", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")
		require.NoError(t, vol.InitializeSnapshot(aCtx))
		root = attachTransferObject(t, aCtx, a, aSrv, "a", "vol", vol)
	case "git mirror":
		mirror := NewRemoteGitMirror("https://example.invalid/repo.git")
		require.NoError(t, mirror.EnsureCreated(aCtx, aQuery))
		root = attachTransferObject(t, aCtx, a, aSrv, "a", "mirror", mirror)
	case "filesync mirror":
		mirror := &ClientFilesyncMirror{StableClientID: "stable"}
		require.NoError(t, mirror.EnsureCreated(aCtx, aQuery))
		root = attachTransferObject(t, aCtx, a, aSrv, "a", "filesync", mirror)
	}
	var bundle dagql.ValueBundle
	require.NoError(t, a.WithExportedValues(aCtx, dagql.ValueSelection{Roots: []dagql.AnyResult{root}}, config.RefConfig{}, func(_ context.Context, v *dagql.ExportedValues) error {
		bundle = v.Bundle
		return nil
	}))

	path := filepath.Join(t.TempDir(), "b.db")
	bCtx, b, bSrv := transferCache(t, bStore, path, "first")
	installBackingClasses(bSrv)
	importedReply, err := b.MergeValues(bCtx, dagql.CloudCacheID, protocoltest.Download(bundle))
	imported := importedReply.Imported()
	require.NoError(t, err)
	return &importedBacking{kind: kind, store: bStore, path: path, rowID: imported[len(imported)-1].ResultID, bundle: bundle, ctx: bCtx, cache: b, srv: bSrv}
}

func (ib *importedBacking) session(name string) context.Context {
	return engine.ContextWithClientMetadata(ib.ctx, &engine.ClientMetadata{ClientID: name, SessionID: name})
}

func (ib *importedBacking) load(t *testing.T, ctx context.Context, session string) dagql.AnyResult {
	t.Helper()
	row, err := ib.cache.LoadResultByResultID(ctx, session, ib.srv, ib.rowID)
	require.NoError(t, err)
	return row
}

func backingLinks(t *testing.T, row dagql.AnyResult) []dagql.PersistedSnapshotRefLink {
	t.Helper()
	return row.Unwrap().(interface {
		PersistedSnapshotRefLinks() []dagql.PersistedSnapshotRefLink
	}).PersistedSnapshotRefLinks()
}

// ensure does what the production sites do with the row: the cache volume
// through WithMountedCache, the mirrors through the helper their sites call.
func (ib *importedBacking) ensure(ctx context.Context, row dagql.AnyResult) (bkcache.MutableRef, error) {
	switch row := row.(type) {
	case dagql.ObjectResult[*CacheVolume]:
		_, err := (&Container{}).WithMountedCache(ctx, "/cache", row)
		return row.Self().getSnapshot(), err
	case dagql.ObjectResult[*RemoteGitMirror]:
		err := EnsureBackingSnapshot(ctx, row)
		row.Self().mu.Lock()
		defer row.Self().mu.Unlock()
		return row.Self().snapshot, err
	case dagql.ObjectResult[*ClientFilesyncMirror]:
		err := EnsureBackingSnapshot(ctx, row)
		row.Self().mu.Lock()
		defer row.Self().mu.Unlock()
		return row.Self().snapshot, err
	}
	panic("unexpected row")
}

// use ensures the snapshot, mounts it and writes through it.
func (ib *importedBacking) use(t *testing.T, ctx context.Context, row dagql.AnyResult) string {
	t.Helper()
	ref, err := ib.ensure(ctx, row)
	require.NoError(t, err)
	mountable, err := ref.Mount(ctx, false)
	require.NoError(t, err)
	mounts, release, err := mountable.Mount()
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	require.NoError(t, os.WriteFile(filepath.Join(mounts[0].Source, "used"), []byte(ib.kind), 0o600))
	if release != nil {
		require.NoError(t, release())
	}
	return ref.SnapshotID()
}

// restart closes B cleanly, collects, reloads the store and reopens the cache,
// which must keep its persistence.
func (ib *importedBacking) restart(t *testing.T) (context.Context, *dagql.Cache, *dagql.Server) {
	t.Helper()
	require.NoError(t, ib.cache.Close(ib.ctx))
	ib.store.GC(t)
	ib.store.Reload(t)
	ctx, restarted, srv := transferCache(t, ib.store, ib.path, "restarted")
	installBackingClasses(srv)
	require.Equal(t, dagql.CachePersistenceResetNone, restarted.PersistenceResetReason())
	ib.ctx, ib.cache, ib.srv = ctx, restarted, srv
	return ctx, restarted, srv
}

// An imported backing row arrives with no snapshot and creates one at first
// use. The row must own it: the session that created it ends, a real collection
// runs, and the snapshot is still mountable; then a clean restart keeps the
// cache instead of finding a saved link to a removed snapshot.
func TestImportedBackingSnapshotIsOwnedByItsRow(t *testing.T) {
	for _, kind := range backingKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ib := newImportedBacking(t, kind)
			row := ib.load(t, ib.ctx, "first")
			require.Empty(t, backingLinks(t, row), "the imported row starts without a snapshot")
			snapshotID := ib.use(t, ib.ctx, row)

			require.NoError(t, ib.cache.ReleaseSession(ib.ctx, "first"))
			ib.store.GC(t)
			second := ib.session("second")
			require.Equal(t, snapshotID, ib.use(t, second, ib.load(t, second, "second")), "the live row still mounts its snapshot after the collection")
			require.NoError(t, ib.cache.ReleaseSession(second, "second"))
			ib.store.GC(t)

			ctx, _, _ := ib.restart(t)
			require.Equal(t, snapshotID, ib.use(t, ctx, ib.load(t, ctx, "restarted")), "the restarted row reopens the same snapshot")
		})
	}
}

// A fetch holds its git mirror for as long as it runs. A merge that lands on
// the mirror's row meanwhile must commit without waiting for the fetch.
func TestMergeCommitsWhileGitMirrorIsInUse(t *testing.T) {
	t.Parallel()
	ib := newImportedBacking(t, "git mirror")
	mirror := ib.load(t, ib.ctx, "first").(dagql.ObjectResult[*RemoteGitMirror])
	query, err := CurrentQuery(ib.ctx)
	require.NoError(t, err)

	// As a fetch does: make the row's snapshot, then take the mirror.
	require.NoError(t, EnsureBackingSnapshot(ib.ctx, mirror))
	_, release, err := mirror.Self().acquire(ib.ctx, query)
	require.NoError(t, err)
	release = sync.OnceFunc(release)

	var reply dagql.MergeReply
	var mergeErr error
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		reply, mergeErr = ib.cache.MergeValues(ib.ctx, dagql.CloudCacheID, protocoltest.Download(ib.bundle))
	}()
	// The merge ends before the cache closes, whatever the test finds.
	defer func() {
		release()
		<-merged
	}()

	// The merge either returns, or is seen waiting on the mirror's lock.
	blocked := returnsOrBlocks(t, merged, "(*RemoteGitMirror).EncodePersistedObject(")
	if blocked != "" {
		release()
		<-merged
		t.Fatalf("the merge waited for the mirror in use, and returned (error: %v) once it was released. It was waiting here:\n%s", mergeErr, blocked)
	}

	require.NoError(t, mergeErr)
	imported := reply.Imported()
	require.Equal(t, ib.rowID, imported[len(imported)-1].ResultID, "the merge landed on the row in use")
}

// The row's release waits for a use of the mirror to end, so that no snapshot
// in use is released.
func TestGitMirrorReleaseWaitsForItsUse(t *testing.T) {
	t.Parallel()
	ib := newImportedBacking(t, "git mirror")
	mirror := ib.load(t, ib.ctx, "first").(dagql.ObjectResult[*RemoteGitMirror])
	query, err := CurrentQuery(ib.ctx)
	require.NoError(t, err)
	require.NoError(t, EnsureBackingSnapshot(ib.ctx, mirror))
	_, release, err := mirror.Self().acquire(ib.ctx, query)
	require.NoError(t, err)
	release = sync.OnceFunc(release)

	var releaseErr error
	released := make(chan struct{})
	go func() {
		defer close(released)
		releaseErr = mirror.Self().OnRelease(ib.ctx)
	}()
	defer func() {
		release()
		<-released
	}()

	blocked := returnsOrBlocks(t, released, "(*RemoteGitMirror).OnRelease(")
	require.NotEmpty(t, blocked, "the row's release returned while the mirror was in use")
	require.NotEmpty(t, mirror.Self().CacheUsageIdentities(), "the mirror in use keeps its snapshot")

	release()
	<-released
	require.NoError(t, releaseErr)
	require.Empty(t, mirror.Self().CacheUsageIdentities(), "the release drops the snapshot once the use ends")
}

// returnsOrBlocks waits for the calling test's goroutine either to close done,
// and returns "", or to be seen waiting on a mutex in fn, and returns its
// stack. A mutex wait is not a durable synctest wait, so the stacks are read.
func returnsOrBlocks(t *testing.T, done <-chan struct{}, fn string) string {
	t.Helper()
	var blocked string
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
		}
		buf := make([]byte, 4<<20)
		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "[sync.Mutex.Lock") &&
				strings.Contains(stack, fn) &&
				strings.Contains(stack, t.Name()+".func") {
				blocked = stack
				return true
			}
		}
		return false
	}, 30*time.Second, time.Millisecond, "neither returned nor seen waiting in %s", fn)
	return blocked
}
