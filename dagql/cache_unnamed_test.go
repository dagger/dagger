package dagql

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// unnamedTestSet stores the part snapshot of the entry numbered number, whose
// layers are the named blobs (sizes as storedLayersTestLayer gives them), in
// the packs, and returns the change the write returned, after it checks the
// kept measure of the pool against a walk.
func unnamedTestSet(t *testing.T, ctx context.Context, cloud *Cache, number uint64, layers []string, packs map[string]string) RemoteChange {
	t.Helper()
	exported := make([]snapshots.ExportLayer, len(layers))
	for i, name := range layers {
		exported[i] = storedLayersTestLayer(name, name)
	}
	var packed map[digest.Digest]digest.Digest
	if packs != nil {
		packed = map[digest.Digest]digest.Digest{}
		for layer, pack := range packs {
			packed[testDigest(layer)] = testDigest(pack)
		}
	}
	stored, change, err := cloud.SetStoredPart(ctx, number, storedLayersTestPart("snapshot", exported, packed), 0)
	require.NoError(t, err)
	require.True(t, stored)
	require.NoError(t, cloud.VerifyPoolMeasure())
	return change
}

// unnamedDigests are the digests of the named blobs and packs, sorted, as a
// change reports them.
func unnamedDigests(names ...string) []digest.Digest {
	out := make([]digest.Digest, len(names))
	for i, name := range names {
		out[i] = testDigest(name)
	}
	slices.Sort(out)
	return out
}

// A write that replaces a part reports the blobs it leaves named by no entry
// of the pool, and no blob an entry of the pool still names, or the
// replacement names again: the replaced part's own layers, shared ones
// among them, are not reported while another entry or the new part names
// them.
func TestAReplacedPartReportsTheBlobsNoPoolEntryNamesAnyMore(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	first := storedPruneTestRoot(t, ctx, cloud, "unnamed-first")
	second := storedPruneTestRoot(t, ctx, cloud, "unnamed-second")

	// Two entries share a base, and the first has a top of its own.
	require.Empty(t, unnamedTestSet(t, ctx, cloud, first, []string{"base", "first-top"}, nil).UnnamedBlobs, "storing a part leaves nothing unnamed")
	require.Empty(t, unnamedTestSet(t, ctx, cloud, second, []string{"base"}, nil).UnnamedBlobs)

	// The first's part is replaced: its top goes, its base stays (the
	// replacement names it, and the second does).
	change := unnamedTestSet(t, ctx, cloud, first, []string{"base", "first-top-2"}, nil)
	require.Equal(t, unnamedDigests("first-top"), change.UnnamedBlobs)

	// A replacement with the same layers leaves none: the write takes the
	// blobs out of the pool's count and puts them back.
	change = unnamedTestSet(t, ctx, cloud, first, []string{"base", "first-top-2"}, nil)
	require.Empty(t, change.UnnamedBlobs)

	// Without the base the first names none of it, and the second still does.
	change = unnamedTestSet(t, ctx, cloud, first, []string{"first-top-3"}, nil)
	require.Equal(t, unnamedDigests("first-top-2"), change.UnnamedBlobs, "the base is the second's")

	// The second's replacement leaves the base named by nobody.
	change = unnamedTestSet(t, ctx, cloud, second, []string{"second-top"}, nil)
	require.Equal(t, unnamedDigests("base"), change.UnnamedBlobs)
	require.Empty(t, change.UnnamedPacks)
}

// The change hook gets the blobs and the packs a write left unnamed with the
// rest of its take: the write returns them, and the part its take handed the
// hook names the same.
func TestChangeHookGetsTheBlobsAndPacksAWriteLeftUnnamed(t *testing.T) {
	t.Parallel()
	log := &changeHookLog{}
	ctx, cloud := storedPartTestCache(t, WithBlobStore(), WithChangeHook(log.add))
	root := storedPruneTestRoot(t, ctx, cloud, "unnamed-hook")
	unnamedTestSet(t, ctx, cloud, root, []string{"base", "top"}, map[string]string{"base": "pack-one", "top": "pack-two"})
	change := unnamedTestSet(t, ctx, cloud, root, []string{"base"}, map[string]string{"base": "pack-one"})
	require.Equal(t, unnamedDigests("top"), change.UnnamedBlobs)
	require.Equal(t, unnamedDigests("pack-two"), change.UnnamedPacks)
	calls := log.all()
	require.NotEmpty(t, calls)
	requireTheHookGot(t, change, calls[len(calls)-1])
}

// A take that has only objects marked unnamed, and no entry, holding or
// candidate, is a change all the same: the running change carries the
// objects, and the hook gets them in the take's own part. Without them the
// service, which notes what the hook gets, would never hold them.
func TestChangeHookGetsATakeThatOnlyHasUnnamedObjects(t *testing.T) {
	t.Parallel()
	log := &changeHookLog{}
	_, cloud := storedPartTestCache(t, WithBlobStore(), WithChangeHook(log.add))
	cloud.egraphMu.Lock()
	cloud.initEgraphLocked()
	cloud.unnamedLocked(false, testDigest("lone-blob"))
	cloud.unnamedLocked(true, testDigest("lone-pack"))
	var total RemoteChange
	cloud.takeChangesLocked(&total)
	cloud.egraphMu.Unlock()

	require.Equal(t, unnamedDigests("lone-blob"), total.UnnamedBlobs)
	require.Equal(t, unnamedDigests("lone-pack"), total.UnnamedPacks)
	calls := log.all()
	require.Len(t, calls, 1, "the take reached the hook")
	require.Equal(t, unnamedDigests("lone-blob"), calls[0].UnnamedBlobs)
	require.Equal(t, unnamedDigests("lone-pack"), calls[0].UnnamedPacks)
	require.Zero(t, calls[0].At, "no entry, holding or candidate was marked")
}

// The packs a part's layers are stored in are reported as the blobs are: a
// pack goes with the last entry of the pool that names it, whether a part
// drops for its blob or for its pack.
func TestDroppedStoredPartsReportTheBlobsAndPacksNoPoolEntryNamesAnyMore(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	first := storedPruneTestRoot(t, ctx, cloud, "unnamed-dropped-first")
	second := storedPruneTestRoot(t, ctx, cloud, "unnamed-dropped-second")
	unnamedTestSet(t, ctx, cloud, first, []string{"base", "first-top"}, map[string]string{"base": "pack-one", "first-top": "pack-one"})
	unnamedTestSet(t, ctx, cloud, second, []string{"base", "second-top"}, map[string]string{"base": "pack-one", "second-top": "pack-two"})

	// The store lost the first's top: its part goes, and with it the top,
	// which no other entry names. Its base and its pack are the second's.
	dropped, change, err := cloud.DropStoredParts(testDigest("first-top"))
	require.NoError(t, err)
	require.Len(t, dropped, 1)
	require.NoError(t, cloud.VerifyPoolMeasure())
	require.Equal(t, unnamedDigests("first-top"), change.UnnamedBlobs)
	require.Empty(t, change.UnnamedPacks, "the second names the first's pack too")

	// The store lost the second's pack: its part goes, and with it everything
	// only it names, the pack the first used too.
	dropped, change, err = cloud.DropStoredPack(testDigest("pack-two"))
	require.NoError(t, err)
	require.Len(t, dropped, 1)
	require.NoError(t, cloud.VerifyPoolMeasure())
	require.Equal(t, unnamedDigests("base", "second-top"), change.UnnamedBlobs)
	require.Equal(t, unnamedDigests("pack-one", "pack-two"), change.UnnamedPacks)
}

// A prune that drops the value of an entry reports the blobs and the packs its
// stored parts named, which no entry of the pool names now, in the change it
// hands back at its end: the entry leaves the pool before its stored parts
// clear (removePrunedEdge), so the report comes from the pool's count and not
// from the parts.
func TestAPruneReportsTheBlobsAndPacksOfTheValuesItDropped(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	older := storedPruneTestRoot(t, ctx, cloud, "unnamed-prune-older")
	newer := storedPruneTestRoot(t, ctx, cloud, "unnamed-prune-newer")
	unnamedTestSet(t, ctx, cloud, older, []string{"base", "older-top"}, map[string]string{"base": "pack-shared", "older-top": "pack-older"})
	unnamedTestSet(t, ctx, cloud, newer, []string{"base", "newer-top"}, map[string]string{"base": "pack-shared", "newer-top": "pack-newer"})
	storedPruneTestUse(cloud, older, time.Now().Add(-2*time.Hour))
	storedPruneTestUse(cloud, newer, time.Now().Add(-time.Hour))
	usage, err := cloud.BlobCacheUsage()
	require.NoError(t, err)

	// The memory stage drops the older root, and what only it kept.
	report, err := cloud.PruneMetadataEstimate(ctx, usage.PoolBytes-1, usage.PoolBytes-2)
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedPersistedRootCount)
	require.NoError(t, cloud.VerifyPoolMeasure())
	require.Equal(t, unnamedDigests("older-top"), report.Change.UnnamedBlobs, "the base is the newer's")
	require.Equal(t, unnamedDigests("pack-older"), report.Change.UnnamedPacks)

	// The rest of the pool goes, and the base and the shared pack with it.
	report, err = cloud.PruneMetadataEstimate(ctx, 2, 1)
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedPersistedRootCount)
	require.Equal(t, unnamedDigests("base", "newer-top"), report.Change.UnnamedBlobs)
	require.Equal(t, unnamedDigests("pack-newer", "pack-shared"), report.Change.UnnamedPacks)
}

// A blob that a prune's drops left named by no entry of the pool, and that a
// write stored again before the marks were handed back, is not reported by
// anything: the write that names it takes the prune's pending marks, and
// finds it named, and the prune's own hand-back has nothing left. A write that
// only runs beside the prune and names something else is not held up by it.
func TestABlobStoredAgainBesideAPruneIsNotReported(t *testing.T) {
	t.Parallel()
	held, release := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	ctx := cacheTestContext(t.Context())
	cloud, err := NewCache(ctx, "", nil, func(ctx context.Context) error {
		holdOnce.Do(func() { close(held) })
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}, WithBlobStore())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	releaseAfter := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAfter)

	older := storedPruneTestRoot(t, ctx, cloud, "unnamed-beside-older")
	newer := storedPruneTestRoot(t, ctx, cloud, "unnamed-beside-newer")
	third := storedPruneTestRoot(t, ctx, cloud, "unnamed-beside-third")
	unnamedTestSet(t, ctx, cloud, older, []string{"base", "older-top"}, nil)
	unnamedTestSet(t, ctx, cloud, newer, []string{"base"}, nil)
	storedPruneTestUse(cloud, older, time.Now().Add(-2*time.Hour))
	storedPruneTestUse(cloud, newer, time.Now().Add(-time.Hour))
	storedPruneTestUse(cloud, third, time.Now())
	usage, err := cloud.BlobCacheUsage()
	require.NoError(t, err)

	type pruned struct {
		report CacheMetadataPruneReport
		err    error
	}
	done := make(chan pruned, 1)
	go func() {
		report, err := cloud.PruneMetadataEstimate(ctx, usage.PoolBytes-1, usage.PoolBytes-2)
		done <- pruned{report, err}
	}()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the prune never reached its snapshot collection")
	}

	// The prune has dropped the older root, which left its top named by no
	// entry of the pool, and has not handed its marks back. A write that
	// names the top again takes them.
	change := unnamedTestSet(t, ctx, cloud, third, []string{"older-top"}, nil)
	require.Empty(t, change.UnnamedBlobs, "named again by the write that took the mark")

	releaseAfter()
	var got pruned
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the prune never returned")
	}
	require.NoError(t, got.err)
	require.Equal(t, 1, got.report.RemovedPersistedRootCount)
	require.Empty(t, got.report.Change.UnnamedBlobs, "the prune's own hand-back has nothing to report")
}

// A sweep's live read keeps what a write left named by no entry of the pool
// until a change has reported it. A prune that has dropped a root and not yet
// handed its marks back leaves the root's blob and pack named by no stored
// part, and a read of the stored parts alone would give them to a sweep as
// free before the caller of the prune has the change that tells it to hold
// them. Once the prune hands the change back, the objects are in the change,
// and not in the live read.
func TestTheLiveReadKeepsWhatAWriteLeftUnnamedUntilItsChangeIsHandedBack(t *testing.T) {
	t.Parallel()
	held, release := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	ctx := cacheTestContext(t.Context())
	cloud, err := NewCache(ctx, "", nil, func(ctx context.Context) error {
		holdOnce.Do(func() { close(held) })
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}, WithBlobStore())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	releaseAfter := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAfter)

	older := storedPruneTestRoot(t, ctx, cloud, "unnamed-live-older")
	newer := storedPruneTestRoot(t, ctx, cloud, "unnamed-live-newer")
	unnamedTestSet(t, ctx, cloud, older, []string{"base", "older-top"}, map[string]string{"base": "pack-shared", "older-top": "pack-older"})
	unnamedTestSet(t, ctx, cloud, newer, []string{"base"}, map[string]string{"base": "pack-shared"})
	storedPruneTestUse(cloud, older, time.Now().Add(-2*time.Hour))
	storedPruneTestUse(cloud, newer, time.Now().Add(-time.Hour))
	usage, err := cloud.BlobCacheUsage()
	require.NoError(t, err)

	type pruned struct {
		report CacheMetadataPruneReport
		err    error
	}
	done := make(chan pruned, 1)
	go func() {
		report, err := cloud.PruneMetadataEstimate(ctx, usage.PoolBytes-1, usage.PoolBytes-2)
		done <- pruned{report, err}
	}()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the prune never reached its snapshot collection")
	}

	// The prune has dropped the older root and not handed its marks back: no
	// stored part names the root's top or its pack, and the live read keeps
	// them with what the newer root names.
	blobs, err := cloud.LiveBlobs()
	require.NoError(t, err)
	require.Equal(t, unnamedDigests("base", "older-top"), blobs)
	packs, err := cloud.LivePacks()
	require.NoError(t, err)
	require.Equal(t, unnamedDigests("pack-older", "pack-shared"), packs)

	releaseAfter()
	var got pruned
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the prune never returned")
	}
	require.NoError(t, got.err)
	require.Equal(t, unnamedDigests("older-top"), got.report.Change.UnnamedBlobs)
	require.Equal(t, unnamedDigests("pack-older"), got.report.Change.UnnamedPacks)

	// The change has been handed back: the objects are its caller's to hold.
	blobs, err = cloud.LiveBlobs()
	require.NoError(t, err)
	require.Equal(t, unnamedDigests("base"), blobs)
	packs, err = cloud.LivePacks()
	require.NoError(t, err)
	require.Equal(t, unnamedDigests("pack-shared"), packs)
}
