package dagql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A call's span reports the complete parts of its result, and their sizes on
// an engine with the remote cache (Cache.spanPartKeysAndSizes, which reads
// them with completeParts). BenchmarkCompleteParts reads them for a result of
// each kind of value, as a span does, and reports what the read costs:
//
//   - describes: the value describes its parts from its live value, as a File,
//     a Directory and a Container do, and its encoding is a record's payload;
//   - encodes: its family describes parts, but the value can't describe itself
//     now (a File or Directory with a pending transfer, a Container with an
//     acquired output), so its encoding is described;
//   - none: its family describes no parts, as most of a session's records
//     (modules, functions, types) do, and its encoding is a record's payload.
//
// With reader=true the read has a snapshot manager that reads sizes, as an
// engine with the remote cache has; with reader=false it reads the keys alone.
// Each operation reads the parts of a row of its own, as a span reads those of
// the call's result, once per revision of its value. The payload each value
// would encode to is built the way a record's is, of a record's size
// (mergeBenchBody), and what a File, a Directory or a Container builds of its
// payload to describe itself is not in the read: it is the same before and
// after a change to how the parts are listed.
func BenchmarkCompleteParts(b *testing.B) {
	for _, kind := range []string{"describes", "encodes", "none"} {
		for _, withReader := range []bool{true, false} {
			name := kind + "/reader=false"
			if withReader {
				name = kind + "/reader=true"
			}
			b.Run(name, func(b *testing.B) {
				ctx := cacheTestContext(context.Background())
				c, err := NewCache(ctx, "", nil, nil)
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, c.CloseDiscardingPersistence()) })
				srv := newDagqlServerForTest(b, &persistCodecRoot{})
				srv.InstallObject(NewClass(srv, ClassOpts[*completeBenchValue]{}))
				srv.InstallObject(NewClass(srv, ClassOpts[*completeBenchPlain]{}))
				ctx = srvToContext(ContextWithCache(ctx, c), srv)
				var reader partSizeReader
				if withReader {
					reader = completeBenchSizes{}
				}
				var value Typed
				switch kind {
				case "describes":
					value = &completeBenchValue{snapshot: "snap", bulk: mergeBenchBody("describes", 44)}
				case "encodes":
					value = &completeBenchValue{snapshot: "snap", bulk: mergeBenchBody("encodes", 44), cant: true}
				default:
					value = &completeBenchPlain{bulk: mergeBenchBody("none", 44)}
				}
				res := persistedListTestResult(b, ctx, c, srv, "complete-parts", value)
				row := res.cacheSharedResult()
				want := 1
				if kind == "none" {
					want = 0
				}
				var allocated, mallocs uint64
				var elapsed time.Duration
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					row.completeParts.Store(nil)
					before := completeBenchMemStats()
					b.StartTimer()
					started := time.Now()
					keys, _, err := c.completeParts(ctx, row, reader)
					elapsed += time.Since(started)
					b.StopTimer()
					after := completeBenchMemStats()
					allocated += after.TotalAlloc - before.TotalAlloc
					mallocs += after.Mallocs - before.Mallocs
					require.NoError(b, err)
					require.Len(b, keys, want)
					b.StartTimer()
				}
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N)/1000, "read-us")
				b.ReportMetric(float64(allocated)/float64(b.N), "read-B")
				b.ReportMetric(float64(mallocs)/float64(b.N), "read-allocs")
			})
		}
	}
}
