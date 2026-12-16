package dagql

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// changeHookLog collects what a cache's change hook is called with
// (WithChangeHook), in the order of the calls.
type changeHookLog struct {
	mu    sync.Mutex
	calls []RemoteChange
}

func (l *changeHookLog) add(change RemoteChange) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, change)
}

func (l *changeHookLog) all() []RemoteChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]RemoteChange(nil), l.calls...)
}

// requireTheHookGot checks that the change hook was called with what the
// write that returned change took: all of it, but the candidates, which a
// write returns and the hook never gets.
func requireTheHookGot(t *testing.T, change, got RemoteChange) {
	t.Helper()
	require.Nil(t, got.Candidates, "the hook's change carries no candidates")
	require.Equal(t, change.At, got.At)
	require.Equal(t, change.Entries, got.Entries)
	require.Equal(t, change.Holdings, got.Holdings)
	require.Equal(t, change.UnheldCandidates, got.UnheldCandidates)
	require.Equal(t, change.UnnamedBlobs, got.UnnamedBlobs)
	require.Equal(t, change.UnnamedPacks, got.UnnamedPacks)
	require.Equal(t, change.Saved, got.Saved)
}

// A write's change reaches the hook as it is taken, with what the write
// returns, whatever it returns it after: a merge's commit takes the marks
// under the graph lock and finishes after it, and the change of a write that
// runs in between is taken, and handed to the hook, behind the merge's.
// Notes made as the writes return would name the later write first.
func TestChangeHookGetsEachChangeInTheOrderOfTheTakes(t *testing.T) {
	t.Parallel()
	log := &changeHookLog{}
	ctx, cloud := storedPartTestCache(t, WithBlobStore(), WithChangeHook(log.add))
	first := storedPruneTestRoot(t, ctx, cloud, "hook-first")

	var once, releaseOnce sync.Once
	stalled, release := make(chan struct{}), make(chan struct{})
	cloud.testAfterTransferCommit = func() {
		once.Do(func() { close(stalled) })
		<-release
	}
	// The merge goes on whatever the test asserts.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	bundle, _ := mergeTestSource(t, "hook-second", "hook-second")
	type merged struct {
		root uint64
		err  error
	}
	done := make(chan merged, 1)
	go func() {
		reply, err := cloud.MergeValues(ctx, "cache-a", bundle)
		if err != nil {
			done <- merged{err: err}
			return
		}
		done <- merged{root: reply.Imported()[0].ResultID}
	}()
	select {
	case <-stalled:
	case <-time.After(30 * time.Second):
		t.Fatal("the merge never reached the end of its commit")
	}

	// The merge has taken its marks and has not returned.
	stored, written, err := cloud.SetStoredPart(ctx, first, storedPruneTestPart("snapshot", map[string]int64{"hook-layer": 10}), 0)
	require.NoError(t, err)
	require.True(t, stored)
	calls := log.all()
	require.GreaterOrEqual(t, len(calls), 2)
	later, earlier := calls[len(calls)-1], calls[len(calls)-2]
	requireTheHookGot(t, written, later)
	require.NotEmpty(t, earlier.Entries, "the merge's change reached the hook before the merge returned")
	require.Equal(t, later.At-1, earlier.At, "in the order of the takes")

	releaseOnce.Do(func() { close(release) })
	var m merged
	select {
	case m = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the merge never returned")
	}
	require.NoError(t, m.err)
	require.Contains(t, earlier.Entries, m.root, "the merge's change names the root it merged")
	require.Len(t, log.all(), len(calls), "the merge's return hands the hook nothing more")
}

// A write that takes the marks at several holds returns the running change of
// its takes, and hands the hook each take's own part: a holding a later take
// names again is named with the facts of the later one in the running change
// and by each take in its own part, and no entry or holding is handed twice.
func TestChangeHookGetsEachTakesOwnPart(t *testing.T) {
	t.Parallel()
	log := &changeHookLog{}
	_, cloud := storedPartTestCache(t, WithBlobStore(), WithChangeHook(log.add))
	first, second := HolderKey{"cache-c", 1}, HolderKey{"cache-c", 2}
	cloud.egraphMu.Lock()
	cloud.initEgraphLocked()
	var total RemoteChange
	cloud.markHoldingLocked(first)
	cloud.markEntryLocked(5)
	cloud.markEntryLocked(7)
	cloud.takeChangesLocked(&total)
	cloud.markHoldingLocked(first)
	cloud.markHoldingLocked(second)
	cloud.markEntryLocked(6)
	cloud.markEntryLocked(7)
	cloud.takeChangesLocked(&total)
	cloud.egraphMu.Unlock()

	calls := log.all()
	require.Len(t, calls, 2, "a hand-back for each take")
	require.Equal(t, []uint64{5, 7}, calls[0].Entries)
	require.Equal(t, []uint64{6, 7}, calls[1].Entries, "the second take's own entries, not the running list")
	require.Equal(t, []HolderKey{first}, calls[0].HoldingKeys())
	require.Equal(t, []HolderKey{first, second}, calls[1].HoldingKeys())
	require.Equal(t, calls[1].At-1, calls[0].At)
	require.Equal(t, calls[1].At, total.At, "the running change carries the last take's count")
	require.Equal(t, []uint64{5, 6, 7}, total.Entries, "the running change names each entry once")
	require.Equal(t, []HolderKey{first, second}, total.HoldingKeys())
	for _, held := range total.Holdings {
		require.Equal(t, calls[1].At, held.At, "the later take's facts replace the earlier's")
	}
}

// An upload's start and its end name entries and no hand-back, in the hold of
// the lock for reading: the hook gets them with the change the call returns,
// once the count of uploads has changed. A reader that asks again on hearing
// of the end reads the count at once, in a hold beside the call's own, so
// the hook is called with the count of the upload as the end leaves it, and
// the start's as the start leaves it.
func TestChangeHookGetsAnUploadsStartAndEnd(t *testing.T) {
	t.Parallel()
	log := &changeHookLog{}
	var cloud *Cache
	var mu sync.Mutex
	var uploading []bool
	mount := PersistedPartAddress{Part: "mount:/hook"}
	var root uint64
	ctx, c := storedPartTestCache(t, WithBlobStore(), WithChangeHook(func(change RemoteChange) {
		log.add(change)
		// PartUploading takes uploadsMu: the hook runs outside it.
		mu.Lock()
		defer mu.Unlock()
		uploading = append(uploading, cloud.PartUploading(root, mount))
	}))
	cloud = c
	root = storedPruneTestRoot(t, ctx, cloud, "hook-upload")
	before := len(log.all())

	started := startUpload(t, cloud, root, mount)
	require.NotEmpty(t, started.Entries)
	calls := log.all()
	require.Len(t, calls, before+1)
	requireTheHookGot(t, started, calls[before])
	require.Zero(t, calls[before].At, "an upload's start is no hand-back")
	require.True(t, uploading[before], "the start's count is in when the hook is called")
	_, none := cloud.StartPartUploads(nil, time.Now().Unix())
	require.Empty(t, none.Entries)
	require.Len(t, log.all(), before+1, "a start of nothing names nothing")

	ended, err := cloud.EndPartUploads([]PartUpload{{Number: root, Address: mount}})
	require.NoError(t, err)
	require.NotEmpty(t, ended.Entries)
	calls = log.all()
	require.Len(t, calls, before+2)
	requireTheHookGot(t, ended, calls[before+1])
	require.False(t, uploading[before+1], "the end's count is out when the hook is called")
	require.False(t, cloud.PartUploading(root, mount))
}
