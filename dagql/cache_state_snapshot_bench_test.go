package dagql

import (
	"fmt"
	"io"
	"testing"
)

// BenchmarkStateSnapshotLoop is the time of a metadata prune snapshot and of a
// disk prune snapshot (which publishes the usage measurements first) of a cache
// of real results, at 200,000, 1,000,000 and 2,000,000 of them. It names the
// loops that the charge of the state term is part of, so that what the charge
// adds to them can be told from what they cost: the same benchmark runs on a
// tree without the state term.
//
// Run each size in a fresh process with -benchtime=3x: a cache of two million
// results holds on the order of 14 GiB.
func BenchmarkStateSnapshotLoop(b *testing.B) {
	for _, rows := range []int{200_000, 1_000_000, 2_000_000} {
		var c *Cache
		cache := func() *Cache {
			if c == nil {
				c, _, _ = benchmarkMetadataPruneCache(b, rows, benchmarkMetadataMinimal, "", io.Discard)
			}
			return c
		}
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			b.Run("metadata", func(b *testing.B) {
				c := cache()
				direct := metadataDirectResultBytes(c.MetadataEstimate())
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					snapshot := c.snapshotPruneState(pruneSnapshotMetadata, direct)
					if len(snapshot.results) != rows {
						b.Fatalf("snapshot results: got %d, want %d", len(snapshot.results), rows)
					}
				}
			})
			b.Run("disk", func(b *testing.B) {
				c := cache()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					snapshot := c.snapshotPruneState(pruneSnapshotDisk, 0)
					if len(snapshot.results) != rows {
						b.Fatalf("snapshot results: got %d, want %d", len(snapshot.results), rows)
					}
				}
			})
		})
	}
}
