package dagql

import (
	"fmt"
	"testing"
)

// The sizes of cache that the benchmarks of the state term run at: the order of
// what a long run of an engine leaves after a prune, and of what an engine with
// a large memory ceiling holds (about 7 KB are counted for each result, so a
// ceiling of 16 GiB is about two million).
var stateBenchSizes = []int{150_000, 1_000_000, 2_000_000}

// stateBenchCache is a cache of n real entries, each with the structures that
// the first entries of a workload have: about half have their snapshot links,
// a third their lazy state and a quarter their complete parts. Each entry is
// made with a few small allocations next to it, so that, as in an engine, the
// entries are spread over the heap and not in one array.
func stateBenchCache(n int) *Cache {
	c := stateTestCache()
	c.resultsByID = make(map[sharedResultID]*sharedResult, n)
	var scatter [64][]byte
	for i := range n {
		res := &sharedResult{id: sharedResultID(i + 1)}
		if i%2 == 0 {
			res.snapshotState()
		}
		if i%3 == 0 {
			res.lazyState()
		}
		if i%4 == 0 {
			res.completeParts.Store(&rowCompleteParts{})
		}
		c.resultsByID[res.id] = res
		scatter[i%64] = make([]byte, 96+(i%5)*48)
	}
	return c
}

// BenchmarkStateChargingPass is what a pass that visits every entry adds to
// itself by charging each one: the loop over the entries, a charge of each (its
// lock of the ledger, its three pointer reads and its recorded charge) and the
// sums of the pass, with nothing else in the loop. The steady pass finds every
// charge right, and the first pass charges every entry. The pass is the loop of
// a metadata prune's snapshot or of the publication of the usage measurements,
// which hold the graph lock for the whole of their own loop, so this time is
// what they hold it longer by. A size is built when its first sub-benchmark
// runs.
func BenchmarkStateChargingPass(b *testing.B) {
	for _, rows := range stateBenchSizes {
		var c *Cache
		cache := func() *Cache {
			if c == nil {
				c = stateBenchCache(rows)
			}
			return c
		}
		pass := func(c *Cache) int64 {
			var refresh stateRefresh
			c.egraphMu.RLock()
			for _, res := range c.resultsByID {
				refresh.add(c.chargeRow(res))
			}
			c.egraphMu.RUnlock()
			c.publishRefresh(&refresh)
			return refresh.bytes
		}
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			b.Run("steady", func(b *testing.B) {
				c := cache()
				pass(c)
				b.ReportAllocs()
				b.ResetTimer()
				var sink int64
				for range b.N {
					sink += pass(c)
				}
				if sink == 0 {
					b.Fatal("nothing charged")
				}
			})
			b.Run("first", func(b *testing.B) {
				c := cache()
				b.ReportAllocs()
				b.ResetTimer()
				var sink int64
				for range b.N {
					b.StopTimer()
					c.chargeMu.Lock()
					for _, res := range c.resultsByID {
						res.charged = 0
					}
					c.state = stateLedger{}
					c.chargeMu.Unlock()
					b.StartTimer()
					sink += pass(c)
				}
				if sink == 0 {
					b.Fatal("nothing charged")
				}
			})
		})
	}
}
