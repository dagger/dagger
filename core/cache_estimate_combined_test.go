package core

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/containerd/containerd/v2/plugins/snapshots/native"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkcontainerd "github.com/dagger/dagger/engine/snapshots/containerd"
)

// wholeCache is an engine's cache with the parts the engine adds to its memory
// estimate beside the graph: real core values for the results, a real snapshot
// manager, and a real in-memory metadata database, which the cache reads as its
// external bytes the way the engine wires them (snapshotMemoryBytes of
// engine/server). The snapshots are mutable refs, which the manager keeps a
// record of and which releasing removes.
type wholeCache struct {
	t       *testing.T
	ctx     context.Context
	session string
	cache   *dagql.Cache
	srv     *dagql.Server
	manager bkcache.SnapshotManager
	db      *bolt.DB
	refs    []bkcache.MutableRef
	buckets int
	freed   int

	// The results the populations depend on, as a real call graph's do: the
	// container that its calls take as their receiver, and the files that
	// the containers mount.
	parent   dagql.ObjectResult[*Container]
	parentID uint64
	files    []dagql.ObjectResult[*File]
}

func newWholeCache(t *testing.T) *wholeCache {
	t.Helper()
	snapshotter, err := native.NewSnapshotter(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshotter.Close()) })
	manager, err := bkcache.NewSnapshotManager(bkcache.SnapshotManagerOpt{
		Snapshotter:   bkcontainerd.NewSnapshotter("native", snapshotter, "estimate-test"),
		MountPoolRoot: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	db, err := bolt.Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	w := &wholeCache{t: t, session: "whole-cache-session", manager: manager, db: db}
	cache, err := dagql.NewCache(t.Context(), "", nil, w.collectSnapshots,
		dagql.WithExternalBytes(func() int64 { return bolt.TotalMemoryBytes() + manager.MemoryBytes() }))
	require.NoError(t, err)
	w.cache = cache
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	w.srv = newCoreDagqlServerForTest(t, root)
	server.dag = w.srv
	w.srv.InstallObject(dagql.NewClass(w.srv, dagql.ClassOpts[*Container]{Typed: &Container{}}))
	w.srv.InstallObject(dagql.NewClass(w.srv, dagql.ClassOpts[*File]{Typed: &File{}}))
	w.ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(t.Context(), cache), root),
		&engine.ClientMetadata{ClientID: w.session, SessionID: w.session})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(w.ctx)
		require.NoError(t, cache.ReleaseSession(ctx, w.session))
		require.NoError(t, cache.Close(ctx))
	})
	return w
}

// persistedCall is a field call of the type with one argument of argBytes bytes,
// as a request makes it. A receiver, when there is one, is a result of the cache.
func persistedCall(typ dagql.Typed, field string, i, argBytes int, receiver uint64) *dagql.ResultCall {
	call := &dagql.ResultCall{
		Kind:  dagql.ResultCallKindField,
		Type:  dagql.NewResultCallType(typ.Type()),
		Field: field,
		Args: []*dagql.ResultCallArg{{
			Name:  "input",
			Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: fmt.Sprintf("%s-%d-%s", field, i, string(make([]byte, argBytes)))},
		}},
	}
	if receiver != 0 {
		call.Receiver = &dagql.ResultCallRef{ResultID: receiver}
	}
	return call
}

// addShared makes the container and the files that the populations' calls and
// mounts depend on.
func (w *wholeCache) addShared() {
	w.t.Helper()
	call := persistedCall(&Container{}, "shared-container", 0, 8, 0)
	res, err := w.cache.GetOrInitCall(w.ctx, w.session, w.srv, &dagql.CallRequest{ResultCall: call, IsPersistable: true},
		func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCall(&Container{}, w.srv, call)
		})
	require.NoError(w.t, err)
	w.parent = res.(dagql.ObjectResult[*Container])
	id, err := w.parent.ID()
	require.NoError(w.t, err)
	w.parentID = id.EngineResultID()
	for i := range 4 {
		call := persistedCall(&File{}, "shared-file", i, 8, w.parentID)
		res, err := w.cache.GetOrInitCall(w.ctx, w.session, w.srv, &dagql.CallRequest{ResultCall: call, IsPersistable: true},
			func(context.Context) (dagql.AnyResult, error) {
				return dagql.NewObjectResultForCall(&File{}, w.srv, call)
			})
		require.NoError(w.t, err)
		w.files = append(w.files, res.(dagql.ObjectResult[*File]))
	}
}

// addScalars adds n light results: an Int each, the field of the shared
// container with a small argument, as most of a real graph's results are.
func (w *wholeCache) addScalars(n int) {
	w.t.Helper()
	for i := range n {
		call := persistedCall(dagql.NewInt(0), "scalar", i, 16, w.parentID)
		_, err := w.cache.GetOrInitCall(w.ctx, w.session, w.srv, &dagql.CallRequest{ResultCall: call, IsPersistable: true},
			func(context.Context) (dagql.AnyResult, error) {
				return dagql.NewResultForCall(dagql.NewInt(int64(i)), call)
			})
		require.NoError(w.t, err)
	}
}

// addContainers adds n heavy results: a container with the fields of a real
// one, whose call carries a larger argument, takes the shared container as its
// receiver, and mounts files. The container keeps the recipe that mounted them,
// which holds the files, and the mount holds the copy that evaluating the recipe
// made of them, as an evaluated one does.
func (w *wholeCache) addContainers(n int) {
	w.t.Helper()
	for i := range n {
		ctr := realisticContainer(i)
		files := make([]MountedFile, 12)
		for j := range files {
			files[j] = MountedFile{Name: fmt.Sprintf("/mnt/files/dir-%d/file-%d.txt", i, j), File: w.files[j%len(w.files)]}
		}
		ctr.Lazy = &ContainerWithMountedFilesLazy{LazyState: NewLazyState(), Parent: w.parent, Target: "/mnt/files", Files: files}
		ctr.Mounts = append(ctr.Mounts, ContainerMount{Target: "/mnt/files", FilesSource: &FilesMountSource{Files: slices.Clone(files)}})
		call := persistedCall(ctr, "withMountedFiles", i, 512, w.parentID)
		_, err := w.cache.GetOrInitCall(w.ctx, w.session, w.srv, &dagql.CallRequest{ResultCall: call, IsPersistable: true},
			func(context.Context) (dagql.AnyResult, error) {
				return dagql.NewObjectResultForCall(ctr, w.srv, call)
			})
		require.NoError(w.t, err)
	}
}

// addSnapshots makes n snapshots in the manager and n records in the database.
func (w *wholeCache) addSnapshots(n int) {
	w.t.Helper()
	for i := range n {
		ref, err := w.manager.New(w.ctx, nil, bkcache.WithDescription(fmt.Sprintf("estimate test snapshot %d", i)))
		require.NoError(w.t, err)
		w.refs = append(w.refs, ref)
	}
	require.NoError(w.t, w.db.Update(func(tx *bolt.Tx) error {
		for range n {
			w.buckets++
			bucket, err := tx.CreateBucket([]byte(fmt.Sprintf("lease-%d", w.buckets)))
			if err != nil {
				return err
			}
			for _, key := range []string{"labels", "snapshots", "content", "created"} {
				if err := bucket.Put([]byte(key), make([]byte, 192)); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// collectSnapshots is the snapshot collection that a prune runs when it removed
// roots: it releases the older half of the snapshots, and so frees what the
// manager and the database held for them.
func (w *wholeCache) collectSnapshots(ctx context.Context) error {
	n := len(w.refs) / 2
	for _, ref := range w.refs[:n] {
		if err := ref.Release(ctx); err != nil {
			return err
		}
	}
	// The released refs are not kept reachable by the slice that is left.
	clear(w.refs[:n])
	w.refs = w.refs[n:]
	return w.db.Update(func(tx *bolt.Tx) error {
		for range n {
			w.freed++
			if err := tx.DeleteBucket([]byte(fmt.Sprintf("lease-%d", w.freed))); err != nil {
				return err
			}
		}
		return nil
	})
}

// The estimate follows the heap of a whole cache, not only of each part: results
// of light scalars, of heavy containers with snapshots and a metadata database
// behind them, and a mix of both, measured through MetadataEstimate() as the
// engine reads it, and again after a prune that removes about half. The
// per-component tests each build their own fixture, so none of them can show a
// part counted twice or left out where parts meet, or the external bytes falling
// when a prune collects the snapshots.
//
// It reads the whole process's heap, so it is not parallel.
func TestMetadataEstimateTracksTheHeapOfAWholeCacheBeforeAndAfterAPrune(t *testing.T) {
	for _, pop := range []struct {
		name       string
		scalars    int
		containers int
		snapshots  int
	}{
		{"light scalars", 6000, 0, 0},
		{"heavy containers", 0, 600, 300},
		{"mixed", 3000, 300, 150},
	} {
		t.Run(pop.name, func(t *testing.T) {
			w := newWholeCache(t)
			baseHeap := int64(liveHeapBytes())
			base := w.cache.MetadataEstimate()

			w.addShared()
			w.addScalars(pop.scalars)
			w.addContainers(pop.containers)
			w.addSnapshots(pop.snapshots)
			before := w.cache.MetadataEstimate()
			heap := int64(liveHeapBytes()) - baseHeap
			counted := before.EstimatedBytes - base.EstimatedBytes
			ratio := float64(counted) / float64(heap)
			// Every count and byte term of the sample, with the empty cache's, so
			// that the estimate under other weights can be worked out from the log.
			t.Logf("empty cache: %d results, %d terms, %d class slots, %d digests, %d edges, offers %d, state %d, usage %d, chains %d, estimate %d", base.ResultCount, base.TermCount, base.ClassSlotCount, base.DigestCount, base.EdgeCount, base.OfferOwnerBytes, base.StateBytes, base.UsageBytes, base.UsageChainBytes, base.EstimatedBytes)
			t.Logf("%d results, %d terms, %d class slots, %d digests, %d edges: estimate %d bytes (graph %d, frames %d, payloads %d, offers %d, state %d, usage %d, chains %d, external %d), heap %d, ratio %.2f",
				before.ResultCount, before.TermCount, before.ClassSlotCount, before.DigestCount, before.EdgeCount, counted,
				counted-before.FrameBytes-before.PayloadBytes-before.OfferOwnerBytes-(before.StateBytes-base.StateBytes)-(before.UsageBytes-base.UsageBytes)-(before.UsageChainBytes-base.UsageChainBytes)-(before.ExternalBytes-base.ExternalBytes),
				before.FrameBytes, before.PayloadBytes, before.OfferOwnerBytes, before.StateBytes-base.StateBytes, before.UsageBytes-base.UsageBytes, before.UsageChainBytes-base.UsageChainBytes, before.ExternalBytes-base.ExternalBytes, heap, ratio)
			require.GreaterOrEqual(t, ratio, 0.8, "the estimate does not fall short of the live heap")
			require.LessOrEqual(t, ratio, 1.4, "the estimate does not run over the live heap")
			if pop.snapshots > 0 {
				require.Greater(t, before.ExternalBytes-base.ExternalBytes, int64(20_000*(pop.snapshots/100)), "the snapshots' external bytes are counted")
			}

			// A prune that removes about half of what the results hold.
			ctx := context.WithoutCancel(w.ctx)
			require.NoError(t, w.cache.ReleaseSession(ctx, w.session))
			report, err := w.cache.PruneMetadataEstimate(ctx, before.EstimatedBytes*3/4, before.EstimatedBytes/2, dagql.WithRemovableOnly())
			require.NoError(t, err)
			require.True(t, report.Triggered || report.RemovedPersistedRootCount > 0, "the prune removed roots: %+v", report)
			after := w.cache.MetadataEstimate()
			heapAfter := int64(liveHeapBytes()) - baseHeap
			ratioAfter := float64(after.EstimatedBytes-base.EstimatedBytes) / float64(heapAfter)
			t.Logf("after the prune: %d of %d results left, %d terms, %d class slots, %d digests, %d edges, estimate %d (frames %d, payloads %d, offers %d, state %d, usage %d, chains %d, external %d), heap %d, ratio %.2f",
				after.ResultCount, before.ResultCount, after.TermCount, after.ClassSlotCount, after.DigestCount, after.EdgeCount, after.EstimatedBytes-base.EstimatedBytes,
				after.FrameBytes, after.PayloadBytes, after.OfferOwnerBytes, after.StateBytes-base.StateBytes, after.UsageBytes-base.UsageBytes, after.UsageChainBytes-base.UsageChainBytes, after.ExternalBytes-base.ExternalBytes, heapAfter, ratioAfter)
			require.Less(t, after.ResultCount, before.ResultCount)
			require.Less(t, after.EstimatedBytes, before.EstimatedBytes*7/10, "the estimate fell")
			require.Less(t, heapAfter, heap*8/10, "the heap fell with it")
			require.GreaterOrEqual(t, ratioAfter, 0.8, "the estimate does not fall short of the live heap after the prune")
			require.LessOrEqual(t, ratioAfter, 1.4, "the estimate does not run over the live heap after the prune")
			if pop.snapshots > 0 {
				require.Less(t, after.ExternalBytes, before.ExternalBytes, "the collected snapshots' external bytes fell")
				require.Less(t, report.AfterPrune.ExternalBytes, report.Before.ExternalBytes, "the prune's report shows them fall")
			}
		})
	}
}
