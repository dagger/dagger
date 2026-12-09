package dagql

import (
	"fmt"
	"io"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// heapAfterCollections is the heap the program holds after the heap has stopped
// falling. Two collections leave it falling after a test that built a large heap,
// such as TestTransferRoundTripState: the objects that test left keep falling over
// the next collections and over a short wait (with two goroutines running, 41 MB
// fell to 10.9 MB in one collection, to 10.6 MB over seven more, and to 10.0 MB
// over 200 ms and another), so a test that read the heap before and after
// building 74 KB read a fall of 270 KB.
//
// It collects, with a wait of 10 ms before each collection after the first, and
// stops when three readings in a row are within 2 KiB of the one before. A heap
// that holds still for 30 ms and falls later is taken as settled. After 100
// collections it stops and returns the last reading, settled or not.
func heapAfterCollections() uint64 {
	const (
		within = 2 << 10
		steady = 3
		most   = 100
	)
	var last uint64
	run := 0
	for i := 0; i < most && run < steady; i++ {
		if i > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if i > 0 && math.Abs(float64(m.HeapAlloc)-float64(last)) < within {
			run++
		} else {
			run = 0
		}
		last = m.HeapAlloc
	}
	return last
}

// The cache's estimate follows the heap its results take. A cache of calls with
// a receiver, arguments of five kinds, a result argument and extra digests is
// built the way the engine builds one, and the estimate, which counts the graph
// by its results, terms and class slots and each frame by what it holds, is
// compared with the heap a collection finds live. The estimate is meant to sit
// within a band of the heap, not to equal it: a ratio below the band lets the
// engine hold more than the budget, and one above it prunes what it could keep.
func TestMetadataEstimateTracksTheHeapOfMixedCalls(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const n = 30000
	base := heapAfterCollections()
	c, _, _ := benchmarkMetadataPruneCache(t, n, benchmarkMetadataMixed, "", io.Discard)
	heap := heapAfterCollections() - base
	estimate := c.MetadataEstimate()
	runtime.KeepAlive(c)

	ratio := float64(estimate.EstimatedBytes) / float64(heap)
	t.Logf("%d results, %d terms, %d class slots: estimated %d bytes (%d of them frames), the heap holds %d, ratio %.2f (%d bytes a result estimated, %d held)",
		estimate.ResultCount, estimate.TermCount, estimate.ClassSlotCount, estimate.EstimatedBytes, estimate.FrameBytes,
		heap, ratio, estimate.EstimatedBytes/int64(n), heap/n)
	// The calls are leaner than the engine's results, which also hold the
	// state of snapshots and of lazy evaluation that the cache graph's weights
	// stand for: this graph holds about half of what the engine's does for a
	// result, so the estimate sits above the heap here and below 1.4 where the
	// engine's own heap is the measure.
	require.InDelta(t, 1.2, ratio, 0.4, "estimated bytes against live heap")
}

// The bytes the frames count for themselves follow the heap they take: each
// frame is cloned as the cache clones it to publish it, and the sum of what the
// clones counted is compared with what a collection finds live.
func TestFrameBytesTrackTheHeapOfClonedFrames(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const n = 30000
	base := heapAfterCollections()
	frames := make([]*ResultCall, 0, n)
	for i := range n {
		frame, _ := benchmarkMetadataFixtureCall(benchmarkMetadataMixed, i, nil)
		frames = append(frames, frame.clone())
	}
	heap := heapAfterCollections() - base - uint64(n)*uint64(pointerBytes)
	var counted int64
	for _, frame := range frames {
		counted += frame.totalBytes()
	}
	runtime.KeepAlive(frames)

	ratio := float64(counted) / float64(heap)
	t.Logf("%d frames: counted %d bytes, the heap holds %d, ratio %.2f (%d bytes a frame counted, %d held)",
		n, counted, heap, ratio, counted/n, heap/n)
	require.InDelta(t, 1.1, ratio, 0.3, "counted bytes against live heap")
}

// The memos a frame makes once it is used are counted as an average for each
// spine (resultCallDigestMemoBytes and resultCallModuleIDsMemoBytes), and the
// averages come from a reachability profile of an engine at rest. They stand for
// what each memo takes where it exists, so the memos are made by the code that
// makes them, on frames that have none of them, and the heap each kind takes is
// compared with the size it is taken to have: a digest is "xxh3:" and 16 hex
// digits, a string of 24 bytes, the telemetry memo is an object of 24 with a
// digest behind it, and the module-ID memo is an object of 32, with the backing
// array of its IDs behind it (at its capacity, 8 bytes for each ID) when a frame
// references a module.
// When a memo takes more, the averages need to be read again from a profile.
func TestFrameMemosTakeWhatTheAveragesOfTheirAllowancesAreOf(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const n = 30000
	frames := make([]*ResultCall, n)
	moduleFrames := make([]*ResultCall, n)
	for i := range frames {
		frames[i] = &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType(NewInt(0).Type()),
			Field: "withNewFile",
			Args: []*ResultCallArg{{
				Name:  "path",
				Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: fmt.Sprintf("/work/src/file-%d.go", i)},
			}},
		}
		// A frame that references one module, whose own frame is inline.
		module := &ResultCall{Kind: ResultCallKindField, Type: &ResultCallType{NamedType: "Module"}, Field: fmt.Sprintf("module-%d", i)}
		moduleFrames[i] = &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType(NewInt(0).Type()),
			Field: "withModule",
			Args:  []*ResultCallArg{{Name: "module", Value: moduleRefLiteral(uint64(i+1), module)}},
		}
	}

	heapOf := func(makeMemo func(frame *ResultCall)) float64 {
		before := heapAfterCollections()
		for _, frame := range frames {
			makeMemo(frame)
		}
		after := heapAfterCollections()
		return float64(int64(after)-int64(before)) / n
	}
	telemetry := heapOf(func(frame *ResultCall) {
		dig, err := frame.contentPreferredDigestForTelemetry(nil)
		require.NoError(t, err)
		require.Len(t, dig, len("xxh3:")+16)
	})
	recipe := heapOf(func(frame *ResultCall) {
		dig, err := frame.deriveRecipeDigest(nil)
		require.NoError(t, err)
		require.Len(t, dig, len("xxh3:")+16)
	})
	var cache *Cache
	moduleIDs := heapOf(func(frame *ResultCall) {
		ids, err := cache.ModuleResultIDs(t.Context(), frame)
		require.NoError(t, err)
		require.Empty(t, ids)
	})
	// The same for frames that reference a module: the memo of the referring frame
	// keeps the ID, and the module's own frame, which has no references, gets an
	// empty memo, which the walk makes too.
	before := heapAfterCollections()
	for i, frame := range moduleFrames {
		ids, err := cache.ModuleResultIDs(t.Context(), frame)
		require.NoError(t, err)
		require.Equal(t, []uint64{uint64(i + 1)}, ids)
		require.Equal(t, ids, frame.moduleResultIDs.Load().ids, "the memo keeps the IDs")
	}
	withModule := float64(int64(heapAfterCollections())-int64(before)) / n
	runtime.KeepAlive(frames)
	runtime.KeepAlive(moduleFrames)
	t.Logf("a memo takes: content-preferred digest for telemetry %.1f bytes, recipe digest %.1f, module IDs %.1f (a frame with no module), %.1f (a frame with one module, and the memo of its module's frame)",
		telemetry, recipe, moduleIDs, withModule)
	require.InDelta(t, 48, telemetry, 2)
	require.InDelta(t, 24, recipe, 2)
	require.InDelta(t, 32, moduleIDs, 2)
	// Two memos of 32 and the storage of one ID, 8 bytes that the tiny allocator
	// rounds into a block of 16 it can share: 72 to 80.
	require.InDelta(t, 76, withModule, 6)

	// An average over the spines is under what the memos take on a spine that has
	// them all, and over nothing.
	require.Greater(t, int64(resultCallDigestMemoBytes), int64(0))
	require.Less(t, float64(resultCallDigestMemoBytes), telemetry+recipe)
	require.Greater(t, int64(resultCallModuleIDsMemoBytes), int64(0))
	require.Less(t, float64(resultCallModuleIDsMemoBytes), moduleIDs)
}
