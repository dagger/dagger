package dagql

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"gotest.tools/v3/assert"
)

// chainsTestMemo builds a memo of snapshot chains as the usage passes do: each
// row's snapshot has a chain of snapshots under it, the parent that the manager
// returns for each is a string made for the memo, and a chain is resolved with
// the memo's own code. It returns the memo's two maps.
func chainsTestMemo(rows []string, tag int) (map[string]string, map[string][]string) {
	parents := map[string]string{}
	chains := map[string][]string{}
	for k, top := range rows {
		length := 3 + k%20
		id := top
		for j := range length {
			parent := ""
			if j < length-1 {
				parent = fmt.Sprintf("%025x", tag+k*100+j)
			}
			parents[id] = parent
			id = parent
		}
	}
	resolve := snapshotChains{parents: parents, chains: chains}
	for _, top := range rows {
		if _, ok := resolve.chain(top); !ok {
			panic("unresolved chain")
		}
	}
	return parents, chains
}

// The bytes of the usage chains' memo follow the heap it takes: the memo is built
// as above, with its row-owned snapshot IDs made before the heap is read (they
// belong to the rows' state, which another term counts), and the bytes the
// function gives are compared with what a collection finds live.
func TestSnapshotChainBytesTrackTheHeapOfTheMemo(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	for _, n := range []int{50, 500, 5000} {
		rows := make([]string, n)
		for i := range rows {
			rows[i] = fmt.Sprintf("%025x", i)
		}
		base := heapAfterCollections()
		parents, chains := chainsTestMemo(rows, 1_000_000)
		heap := int64(heapAfterCollections() - base)
		counted := snapshotChainBytes(parents, chains)
		runtime.KeepAlive(parents)
		runtime.KeepAlive(chains)
		// The rows' array is live at the first reading, and the maps keep its
		// strings but not the array, so it stays live to the second.
		runtime.KeepAlive(rows)
		ratio := float64(counted) / float64(heap)
		t.Logf("%d rows, %d links, %d chains: counted %d bytes, heap %d, ratio %.3f", n, len(parents), len(chains), counted, heap, ratio)
		if ratio < 0.88 || ratio > 1.12 {
			t.Errorf("%d rows: counted %d against heap %d", n, counted, heap)
		}
	}
}

// The memo is a term of the estimate of its own: it is what the last usage pass
// kept, the estimate counts it as it stands, and no result is credited with it.
func TestUsageChainBytesAreAFixedTermOfTheEstimate(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	assert.Equal(t, int64(0), c.MetadataEstimate().UsageChainBytes)

	rows := make([]string, 200)
	for i := range rows {
		rows[i] = fmt.Sprintf("%025x", i)
	}
	parents, chains := chainsTestMemo(rows, 1_000_000)
	c.keepSnapshotChains(snapshotChains{parents: parents, chains: chains})
	kept := c.MetadataEstimate()
	assert.Equal(t, snapshotChainBytes(parents, chains), kept.UsageChainBytes)
	assert.Assert(t, kept.UsageChainBytes > 100_000, "the memo takes what its maps and chains take")
	assert.Equal(t, kept.UsageChainBytes, kept.EstimatedBytes, "nothing else is in the estimate of an empty cache")

	// The next pass keeps what it visited, which is less, and the term follows.
	smallParents, smallChains := chainsTestMemo(rows[:20], 1_000_000)
	c.keepSnapshotChains(snapshotChains{parents: smallParents, chains: smallChains})
	assert.Equal(t, snapshotChainBytes(smallParents, smallChains), c.MetadataEstimate().UsageChainBytes)
	assert.Assert(t, c.MetadataEstimate().UsageChainBytes < kept.UsageChainBytes)

	// A blob-backed cache's estimate is its pool's.
	blob := stateTestCache()
	blob.blobBacked = true
	blob.keepSnapshotChains(snapshotChains{parents: parents, chains: chains})
	assert.Equal(t, int64(0), blob.MetadataEstimate().UsageChainBytes)
}

// The memo is not credited to any result, because removing results does not free
// it: a prune's snapshot credits the results the same bytes with the memo as
// without it. A removable-only pass counts the results' bytes only, so a memo
// that puts the estimate over the maximum, with the removable bytes at it, removes
// nothing, where a pass that plans from the estimate removes the roots that the
// memo's bytes are owed from.
func TestUsageChainBytesAreCreditedToNoResultAndEvictNothingOnTheirOwn(t *testing.T) {
	t.Parallel()

	const coldRoots = 3
	c, coldIDs := removableOnlyFixture(t, coldRoots)
	settleState(c)
	without := c.snapshotPruneState(pruneSnapshotMetadata, 0)
	withoutEstimate := c.MetadataEstimate().EstimatedBytes
	probe, err := c.PruneMetadataEstimate(t.Context(), withoutEstimate-1, 1, WithRemovableOnly())
	assert.NilError(t, err)
	removable := probe.RemovableBytes
	assert.Assert(t, removable > 0)
	// Control: at the estimate itself, with no memo, a pass that plans from the
	// estimate is owed nothing.
	control, err := c.PruneMetadataEstimate(t.Context(), withoutEstimate, 1)
	assert.NilError(t, err)
	assert.Equal(t, 0, control.RemovedPersistedRootCount)
	assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))

	rows := make([]string, 300)
	for i := range rows {
		rows[i] = fmt.Sprintf("%025x", i)
	}
	parents, chains := chainsTestMemo(rows, 1_000_000)
	c.keepSnapshotChains(snapshotChains{parents: parents, chains: chains})
	memo := snapshotChainBytes(parents, chains)
	assert.Assert(t, memo > 0)

	with := c.snapshotPruneState(pruneSnapshotMetadata, 0)
	assert.Equal(t, len(without.results), len(with.results))
	for id, res := range without.results {
		assert.Equal(t, res.directResultBytes, with.results[id].directResultBytes, "result %d", id)
	}

	// The estimate is over the maximum by the memo and the session's bytes, and
	// the removable bytes are at it.
	maximum := removable
	assert.Assert(t, c.MetadataEstimate().EstimatedBytes > maximum)
	report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1, WithRemovableOnly())
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, removable, report.RemovableBytes, "the memo is not removable")
	assert.Equal(t, 0, report.RemovedPersistedRootCount)
	assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
	assert.Equal(t, memo, report.AfterPrune.UsageChainBytes, "a prune does not free the memo")

	// The same maximum, for a pass that plans from the estimate: it is owed the
	// memo's bytes, and removes the roots it can for them.
	report, err = c.PruneMetadataEstimate(t.Context(), withoutEstimate, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.RemovedPersistedRootCount > 0, "%+v", report)
	assert.Equal(t, memo, c.MetadataEstimate().UsageChainBytes, "the memo stays after the roots are gone")
}

// Two usage passes that overlap leave the bytes of the memo that was kept last:
// the memo and its bytes change in one hold of the mutex, so a reader that holds
// it never sees the bytes of the other pass's memo.
func TestOverlappingPassesKeepAMemoWithItsOwnBytes(t *testing.T) {
	t.Parallel()

	c := stateTestCache()
	memos := make([]snapshotChains, 3)
	for i, rows := range []int{1, 5, 30} {
		names := make([]string, rows)
		for k := range names {
			names[k] = fmt.Sprintf("%025x", k)
		}
		parents, chains := chainsTestMemo(names, 1_000_000)
		memos[i] = snapshotChains{parents: parents, chains: chains}
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mismatches atomic.Int64
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			c.usageSnapshotChainsMu.Lock()
			memo := c.usageSnapshotChains
			held := c.usageChainBytes.Load()
			c.usageSnapshotChainsMu.Unlock()
			if memo.parents != nil && held != snapshotChainBytes(memo.parents, memo.chains) {
				mismatches.Add(1)
			}
		}
	})
	var writers sync.WaitGroup
	for w := range 4 {
		writers.Go(func() {
			for i := range 10000 {
				c.keepSnapshotChains(memos[(i+w)%len(memos)])
			}
		})
	}
	writers.Wait()
	close(stop)
	wg.Wait()
	assert.Equal(t, int64(0), mismatches.Load(), "a reader saw a memo with the bytes of another")
	c.usageSnapshotChainsMu.Lock()
	kept := c.usageSnapshotChains
	c.usageSnapshotChainsMu.Unlock()
	assert.Equal(t, snapshotChainBytes(kept.parents, kept.chains), c.MetadataEstimate().UsageChainBytes)
}

// A pass that plans from the estimate plans from its total with the memo of
// snapshot chains as its snapshot read it. A usage pass keeps a memo outside the
// graph lock, so the memo can change between the pass's first reading and its
// snapshot, across the maximum either way, and the plan follows the memo the
// snapshot saw.
func TestManualPrunePlansFromTheMemoTermOfItsSnapshot(t *testing.T) {
	t.Parallel()

	for _, rises := range []bool{false, true} {
		name := "the memo shrinks across the maximum"
		if rises {
			name = "the memo grows across the maximum"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const coldRoots = 3
			c, coldIDs := removableOnlyFixture(t, coldRoots)
			rows := make([]string, 300)
			for i := range rows {
				rows[i] = fmt.Sprintf("%025x", i)
			}
			bigParents, bigChains := chainsTestMemo(rows, 1_000_000)
			big := snapshotChains{parents: bigParents, chains: bigChains}
			small := snapshotChains{parents: map[string]string{}, chains: map[string][]string{}}
			bigBytes := snapshotChainBytes(bigParents, bigChains)
			smallBytes := snapshotChainBytes(small.parents, small.chains)
			assert.Assert(t, bigBytes > 100_000)

			if !rises {
				c.keepSnapshotChains(big)
			}
			settleState(c)
			before := c.MetadataEstimate()
			// The first reading is over the maximum by one byte when the memo
			// shrinks, and at it when it grows.
			maximum := before.EstimatedBytes - 1
			c.pruneBeforeSnapshot = func() { c.keepSnapshotChains(small) }
			if rises {
				maximum = before.EstimatedBytes
				c.pruneBeforeSnapshot = func() { c.keepSnapshotChains(big) }
			}
			report, err := c.PruneMetadataEstimate(t.Context(), maximum, 1)
			assert.NilError(t, err)
			assert.Assert(t, report.Triggered)
			if rises {
				assert.Equal(t, int64(0), report.Before.UsageChainBytes)
				assert.Assert(t, report.RemovedPersistedRootCount > 0, "the memo the snapshot saw puts the estimate over: %+v", report)
				assert.Equal(t, bigBytes, report.AfterPrune.UsageChainBytes)
			} else {
				assert.Equal(t, bigBytes, report.Before.UsageChainBytes)
				assert.Equal(t, 0, report.RemovedPersistedRootCount, "the memo shrank and the estimate is under: %+v", report)
				assert.Equal(t, coldRoots, retainedResultCount(c, coldIDs))
				assert.Equal(t, smallBytes, report.AfterPrune.UsageChainBytes)
				assert.Equal(t, before.EstimatedBytes-(bigBytes-smallBytes), report.AfterPrune.EstimatedBytes)
			}
		})
	}
}
