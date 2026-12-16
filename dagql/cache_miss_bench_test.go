package dagql

import (
	"context"
	"io"
	"testing"
)

var (
	benchmarkCacheMissSink  AnyResult
	benchmarkResultCallSink *ResultCall
)

// BenchmarkCacheMiss measures GetOrInitCall on a miss, one new call after
// another into one growing cache: the request's frame is cloned and published,
// the value's payload measured, the terms and classes indexed. The calls and
// values are made before each timed chunk, so the time and allocations are the
// cache's own. It is the path whose cost a change to what a miss records
// shows in.
func BenchmarkCacheMiss(b *testing.B) {
	const chunk = 512
	for _, fixture := range []benchmarkMetadataFixture{
		benchmarkMetadataMinimal,
		benchmarkMetadataRich,
		benchmarkMetadataShared,
		benchmarkMetadataMixed,
	} {
		b.Run(string(fixture), func(b *testing.B) {
			ctx := benchmarkMetadataContext(b, io.Discard)
			c, err := NewCache(ctx, "", nil, nil)
			if err != nil {
				b.Fatal(err)
			}
			const sessionID = "cache-miss-benchmark"
			var sharedDependency AnyResult
			if fixture == benchmarkMetadataShared || fixture == benchmarkMetadataMixed {
				call := cacheTestIntCall(string(fixture) + "-receiver")
				sharedDependency, err = c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{
					ResultCall: call,
				}, func(context.Context) (AnyResult, error) {
					return cacheTestIntResult(call, 0), nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}

			type miss struct {
				call   *ResultCall
				result AnyResult
			}
			// The timer has run through the making of the cache, its context
			// and the shared receiver. Resetting it keeps their time and
			// allocations out of every figure, and the estimate is read as the
			// growth the misses cause.
			estimatedBefore := c.MetadataEstimate().EstimatedBytes
			b.ReportAllocs()
			b.ResetTimer()
			for made := 0; made < b.N; {
				n := min(chunk, b.N-made)
				b.StopTimer()
				misses := make([]miss, n)
				for j := range misses {
					misses[j].call, misses[j].result = benchmarkMetadataFixtureCall(fixture, made+j, sharedDependency)
				}
				b.StartTimer()
				for _, m := range misses {
					res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{
						ResultCall:    m.call,
						IsPersistable: true,
					}, func(context.Context) (AnyResult, error) {
						return m.result, nil
					})
					if err != nil {
						b.Fatal(err)
					}
					benchmarkCacheMissSink = res
				}
				made += n
			}
			b.StopTimer()
			if b.N > 0 {
				b.ReportMetric(float64(c.MetadataEstimate().EstimatedBytes-estimatedBefore)/float64(b.N), "estimated-B/miss")
			}
		})
	}
}

// BenchmarkResultCallClone measures the deep clone of a frame, which a miss
// makes once to publish it: a call with eight string arguments, as the rich
// fixture has.
func BenchmarkResultCallClone(b *testing.B) {
	frame, _ := benchmarkMetadataFixtureCall(benchmarkMetadataRich, 0, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchmarkResultCallSink = frame.clone()
	}
}

// BenchmarkResultCallCloneDetached measures the clone that copies every string
// of the same frame, which a miss makes once, where the request's frame becomes
// the result's.
func BenchmarkResultCallCloneDetached(b *testing.B) {
	frame, _ := benchmarkMetadataFixtureCall(benchmarkMetadataRich, 0, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchmarkResultCallSink = frame.cloneDetached()
	}
}

// BenchmarkResultCallFork measures the fork of a frame, which each element of
// a list result takes from the list's frame.
func BenchmarkResultCallFork(b *testing.B) {
	frame, _ := benchmarkMetadataFixtureCall(benchmarkMetadataRich, 0, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchmarkResultCallSink = frame.fork()
	}
}
