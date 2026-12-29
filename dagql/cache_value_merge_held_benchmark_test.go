package dagql

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// BenchmarkCloudMergeHeldRows merges into a Cloud an engine's export that is
// almost all held rows, the shape of a stopping engine's last export: one
// root over n leaves the Cloud already holds from the engine, each leaf sent
// as a held row. With outputs, each held row carries an output at its
// pending part, which the commit checks against the Cloud's compressed copy
// of the row, as exports that select parts do; the leaves' records are
// about the size of a module's. It reports the prepare's and the commit's
// time a merge, and of the commit, its warming and its hold of the graph
// lock (MergeReply.Warm, CommitHold), each per held row.
func BenchmarkCloudMergeHeldRows(b *testing.B) {
	for _, outputs := range []bool{false, true} {
		for _, n := range []int{1_000, 10_000, 48_800} {
			name := fmt.Sprint(n)
			if outputs {
				name += "/outputs"
			}
			b.Run(name, func(b *testing.B) {
				ctx := cacheTestContext(context.Background())
				engine, err := NewCache(ctx, "", nil, nil)
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, engine.CloseDiscardingPersistence()) })
				srv := newDagqlServerForTest(b, &persistCodecRoot{})
				srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
				ectx := srvToContext(ContextWithCache(ctx, engine), srv)
				publishValue := func(field string, value *transferTestValue) AnyResult {
					frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(value.Type())}
					res, err := engine.GetOrInitCall(ectx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
						return NewResultForCall(value, frame)
					})
					require.NoError(b, err)
					return res
				}
				publish := func(field string) AnyResult {
					return publishValue(field, &transferTestValue{Text: field})
				}
				root := publish("root")
				held := map[uint64]digest.Digest{}
				var leaves []AnyResult
				for i := range n {
					var leaf AnyResult
					if outputs {
						leaf = publishValue(fmt.Sprintf("leaf-%d", i), &transferTestValue{Text: "pending", Fields: mergeBenchBody(fmt.Sprintf("leaf-%d", i), 10)})
					} else {
						leaf = publish(fmt.Sprintf("leaf-%d", i))
					}
					transferTestDependency(engine, ectx, root, leaf)
					recipe, err := leaf.cacheSharedResult().loadResultCall().deriveRecipeDigest(engine)
					require.NoError(b, err)
					held[uint64(leaf.cacheSharedResult().id)] = recipe
					leaves = append(leaves, leaf)
				}
				full := benchExportBundle(b, ectx, engine, root)
				leavesOnly := benchExportBundle(b, ectx, engine, leaves...)
				heldBundle := full
				heldBundle.Values = append([]TransferredValue(nil), full.Values...)
				for i, row := range heldBundle.Values {
					if recipe, ok := held[row.SenderNumber]; ok {
						heldBundle.Values[i] = TransferredValue{Ordinal: row.Ordinal, SenderNumber: row.SenderNumber, SenderReplacements: row.SenderReplacements, Record: PersistedRecord{ResultID: row.SenderNumber}, ExpiresAtUnix: row.ExpiresAtUnix, Held: recipe}
						if outputs {
							heldBundle.Outputs = append(heldBundle.Outputs, TransferredOutput{Ordinal: row.Ordinal, Address: PersistedPartAddress{Part: "snapshot"}, State: "pending"})
						}
					}
				}

				cctx := cacheTestContext(context.Background())
				cloud, err := NewCache(cctx, "", nil, nil, WithBlobStore())
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, cloud.CloseDiscardingPersistence()) })
				_, err = cloud.MergeValues(cctx, "engine", leavesOnly)
				require.NoError(b, err)
				// The Cloud's copies are compressed, as a busy Cloud's are by
				// the time an engine's later exports hold them.
				storedTestCompress(cloud)
				first, err := cloud.MergeValues(cctx, "engine", heldBundle)
				require.NoError(b, err)
				require.Equal(b, n, first.Rows.Held)

				var prepared, committed, warm, hold time.Duration
				b.ResetTimer()
				for range b.N {
					start := time.Now()
					p, err := cloud.PrepareValueMerge(cctx, "engine", heldBundle)
					require.NoError(b, err)
					mid := time.Now()
					reply, err := cloud.CommitValueMerge(cctx, p)
					require.NoError(b, err)
					committed += time.Since(mid)
					prepared += mid.Sub(start)
					warm += reply.Warm
					hold += reply.CommitHold
				}
				per := func(d time.Duration) float64 { return float64(d) / float64(b.N) }
				b.ReportMetric(per(prepared)/1e6, "prepare-ms/op")
				b.ReportMetric(per(committed)/1e6, "commit-ms/op")
				b.ReportMetric(per(warm)/1e6, "warm-ms/op")
				b.ReportMetric(per(hold)/1e6, "hold-ms/op")
				b.ReportMetric(per(committed)/float64(n)/1e3, "commit-us/held-row")
				b.ReportMetric(per(hold)/float64(n)/1e3, "hold-us/held-row")
			})
		}
	}
}

// benchExportBundle is the bundle an export of roots carries.
func benchExportBundle(b *testing.B, ctx context.Context, c *Cache, roots ...AnyResult) ValueBundle {
	b.Helper()
	var bundle ValueBundle
	require.NoError(b, c.WithExportedValues(ctx, ValueSelection{Roots: roots}, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
		bundle = values.Bundle
		return nil
	}))
	return bundle
}

const (
	// waveEntries are the records an engine's set files merged before the
	// wave: the entries its held rows name.
	waveEntries = 37_537
	// waveHot of them are the entries the wave's merges name, as an engine
	// has them from earlier merges: each depends on waveHotDeps entries of
	// its own, and carries a complete part.
	waveHot     = 2_000
	waveHotDeps = 16
	// waveMerges are the merges of the wave. Each is one root over waveChain
	// new records, which name waveFan held rows each: 1,500 held rows a
	// merge, 99.8% of the merge's rows.
	waveMerges = 163
	waveChain  = 3
	waveFan    = 500
)

// BenchmarkMergeValuesHeldRows merges into an engine cache the bundles the
// remote cache service sends an engine late in a wave of merges: after its
// set files merged waveEntries records, waveMerges merges follow, each of
// which carries a root over waveChain new records, and the waveChain*waveFan
// rows the engine holds already that they name. The held rows make 99.8% of a
// merge's rows, which is what the service sends when the closure under a new
// root is already on the engine. The entries are installed as a set file
// installs them: unprepared, carrying their parts, so that their payloads are
// left as they came (mergedFirstUse).
//
// The held rows are waveHot entries that depend on waveHotDeps entries each
// and carry one complete part, as the entries an engine's earlier merges
// landed do: a merge's reply gives each held row's dependencies and parts.
//
// The shapes differ in the held rows a merge names:
//   - none names no held row, so that the merges' own cost is known;
//   - repeat names the same waveChain*waveFan held rows in every merge;
//   - spread names, in each merge, the next waveChain*waveFan of the waveHot
//     held rows, through all of them in turn.
//
// A shape's cost for its held rows is its cost less none's. It reports, over
// the wave: the bytes and the allocations a merge makes, and each per held row,
// the heap the wave leaves live after a collection (retained), each merge's
// time at the median, the 90th percentile and the longest, and per held row,
// and the commit's warming and hold of the graph lock a merge. The records
// here are smaller than a real record can be, and the recipes are as alike as
// the names of fields.
//
// With HELD_BENCH_PROFILES set to a directory, it writes the allocation
// profile of the process before and after the wave into it, <shape>-before.pb.gz
// and <shape>-after.pb.gz, the profile after a collection that follows,
// <shape>-live.pb.gz, the wave's CPU profile, <shape>-cpu.pb.gz, and its block
// and mutex profiles, <shape>-block.pb.gz and <shape>-mutex.pb.gz. A profile
// difference (pprof -base <shape>-before.pb.gz) turns the second into what the
// wave allocated by function (alloc_space), and the third into what it left
// live (inuse_space). Run it with -benchtime=1x and -memprofilerate=4096 for
// that. The runtime keeps the samples of the block and mutex profiles for the
// whole process, so the files of a shape that follows another in one process
// hold the earlier shape's waits too: run one shape in each process
// (-bench 'MergeValuesHeldRows/spread') to profile its waits.
//
// The metrics a held row reports (alloc-B/held-row and the others) divide the
// whole wave by its held rows. What a held row adds is the difference from
// none's wave, which is a calculation of the reader's.
//
// The timer runs around the waves only: the senders' entries and the bundles
// are built with it stopped, so that ns/op and the allocations the benchmark
// reports through it are the waves'.
func BenchmarkMergeValuesHeldRows(b *testing.B) {
	for _, shape := range []string{"none", "repeat", "spread"} {
		b.Run(shape, func(b *testing.B) { benchMergeHeldWave(b, shape) })
	}
}

// benchWithoutJudges turns off, for a benchmark, the checks TestMain installs
// on the cache: they copy and walk what a merge or a save leaves, and a
// benchmark of the merge would count what they allocate and time what they do.
func benchWithoutJudges(b *testing.B) {
	b.Helper()
	notesAlways, shared := testPersistNotesAlways, verifySharedValues
	notes, bodies, closing, fullSave, recipes := testPersistNotes, testPreparedBodies, testCacheClosing, testPersistFullSave, testMergedRecipes
	judge := mergeGraphJudge.Swap(nil)
	testPersistNotesAlways, verifySharedValues = false, false
	testPersistNotes, testPreparedBodies, testCacheClosing, testPersistFullSave, testMergedRecipes = nil, nil, nil, nil, nil
	b.Cleanup(func() {
		testPersistNotesAlways, verifySharedValues = notesAlways, shared
		testPersistNotes, testPreparedBodies, testCacheClosing, testPersistFullSave, testMergedRecipes = notes, bodies, closing, fullSave, recipes
		mergeGraphJudge.Store(judge)
	})
}

// requireHeldRowsReported checks that a merge's reply gives each of its held
// rows the dependencies and the part the merge reads off the entry.
func requireHeldRowsReported(b *testing.B, reply MergeReply, held int) {
	b.Helper()
	reported := 0
	for _, value := range reply.Values {
		if len(value.Deps) == waveHotDeps && len(value.Parts) == 1 {
			reported++
		}
	}
	require.Equal(b, held, reported, "the held rows the reply gives their dependencies and parts")
}

func benchMergeHeldWave(b *testing.B, shape string) {
	benchWithoutJudges(b)
	// The fixture below is not what the benchmark times; each wave starts
	// the timer itself.
	b.StopTimer()
	newCache := func(name string) (context.Context, *Cache, *Server) {
		ctx := cacheTestContext(context.Background())
		c, err := NewCache(ctx, filepath.Join(b.TempDir(), name+".db"), nil, nil)
		require.NoError(b, err)
		srv := newDagqlServerForTest(b, &persistCodecRoot{})
		srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
		return srvToContext(ContextWithCache(ctx, c), srv), c, srv
	}
	publish := func(ctx context.Context, c *Cache, srv *Server, field string, body []transferTestField) AnyResult {
		value := &transferTestValue{Text: field, Fields: body}
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(value.Type())}
		res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(value, frame)
		})
		require.NoError(b, err)
		return res
	}
	leaf := func(i int) string { return fmt.Sprintf("leaf-%d", i) }

	// One sender holds the entries the set files merge. The first waveHot
	// are the held rows' entries, each depending on waveHotDeps of the next.
	actx, a, asrv := newCache("set-sender")
	b.Cleanup(func() { require.NoError(b, a.CloseDiscardingPersistence()) })
	entries := make([]AnyResult, waveEntries)
	for i := range entries {
		entries[i] = publish(actx, a, asrv, leaf(i), nil)
	}
	hot := make(map[uint64]bool, waveHot)
	for i := range waveHot {
		hot[uint64(entries[i].cacheSharedResult().id)] = true
		for j := range waveHotDeps {
			transferTestDependency(a, actx, entries[i], entries[waveHot+i*waveHotDeps+j])
		}
	}
	// A set file's parts are some thousands of records each: those of
	// waveHot/8 held rows' entries with their dependencies, then the others.
	var base []ValueBundle
	addBase := func(roots []AnyResult) {
		bundle := benchExportBundle(b, actx, a, roots...)
		bundle.Values = slices.Clone(bundle.Values)
		for i := range bundle.Values {
			parts := &TransferredRecordParts{}
			if hot[bundle.Values[i].SenderNumber] {
				parts.Complete = []PersistedPartAddress{{Part: "snapshot"}}
			}
			bundle.Values[i].Parts = parts
		}
		base = append(base, bundle)
	}
	for lo := 0; lo < waveHot; lo += waveHot / 8 {
		addBase(entries[lo : lo+waveHot/8])
	}
	for lo := waveHot * (1 + waveHotDeps); lo < waveEntries; lo += 5_000 {
		addBase(entries[lo:min(lo+5_000, waveEntries)])
	}

	// Another sender builds each merge's bundle: it holds the held rows'
	// entries with no dependencies, as the service's bundle has none below a
	// held row, and names them by their recipes, which are the receiver's.
	bctx, bc, bsrv := newCache("wave-sender")
	b.Cleanup(func() { require.NoError(b, bc.CloseDiscardingPersistence()) })
	hotEntries := make([]AnyResult, waveHot)
	recipes := make(map[uint64]digest.Digest, waveHot)
	for i := range hotEntries {
		hotEntries[i] = publish(bctx, bc, bsrv, leaf(i), nil)
		recipe, err := hotEntries[i].cacheSharedResult().loadResultCall().deriveRecipeDigest(bc)
		require.NoError(b, err)
		recipes[uint64(hotEntries[i].cacheSharedResult().id)] = recipe
	}
	heldPerMerge := 0
	wave := make([]ValueBundle, waveMerges)
	for m := range wave {
		nodes := make([]AnyResult, waveChain)
		for k := range nodes {
			field := fmt.Sprintf("wave-%d-%d", m, k)
			nodes[k] = publish(bctx, bc, bsrv, field, mergeBenchBody(field, 4))
		}
		for k := range nodes {
			if k+1 < waveChain {
				transferTestDependency(bc, bctx, nodes[k], nodes[k+1])
			}
			if shape == "none" {
				continue
			}
			for j := range waveFan {
				idx := k*waveFan + j
				if shape == "spread" {
					idx = (m*waveChain*waveFan + idx) % waveHot
				}
				transferTestDependency(bc, bctx, nodes[k], hotEntries[idx])
			}
		}
		bundle := benchExportBundle(b, bctx, bc, nodes[0])
		bundle.Values = slices.Clone(bundle.Values)
		held := 0
		for i, row := range bundle.Values {
			if recipe, ok := recipes[row.SenderNumber]; ok {
				bundle.Values[i] = TransferredValue{Ordinal: row.Ordinal, SenderNumber: row.SenderNumber, SenderReplacements: row.SenderReplacements, Record: PersistedRecord{ResultID: row.SenderNumber}, ExpiresAtUnix: row.ExpiresAtUnix, Held: recipe}
				held++
			} else {
				bundle.Values[i].Parts = &TransferredRecordParts{}
			}
		}
		require.Equal(b, waveChain, len(bundle.Values)-held, "the new records of a merge")
		heldPerMerge = held
		wave[m] = bundle
	}
	if shape == "none" {
		require.Zero(b, heldPerMerge)
	} else {
		require.Equal(b, waveChain*waveFan, heldPerMerge)
	}

	profileDir := os.Getenv("HELD_BENCH_PROFILES")
	writeProfile := func(name, kind string) {
		f, err := os.Create(filepath.Join(profileDir, shape+"-"+name+".pb.gz"))
		require.NoError(b, err)
		require.NoError(b, pprof.Lookup(kind).WriteTo(f, 0))
		require.NoError(b, f.Close())
	}
	profile := func(name string) {
		if profileDir != "" {
			writeProfile(name, "allocs")
		}
	}

	var allocated, mallocs, retained uint64
	var tooks []time.Duration
	var warm, hold, commitWait, prepareWait time.Duration
	for range b.N {
		b.StopTimer()
		rctx, c, _ := newCache("receiver")
		for _, part := range base {
			reply, err := c.MergeServiceValues(rctx, part, MergeSource{Route: MergeRouteSetFile, File: "base"})
			require.NoError(b, err)
			require.True(b, reply.Committed)
		}
		c.egraphMu.RLock()
		held := len(c.resultsByID)
		c.egraphMu.RUnlock()
		require.Equal(b, waveEntries, held, "the set files' entries")
		var before, during, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		profile("before")
		var cpu *os.File
		if profileDir != "" {
			var err error
			cpu, err = os.Create(filepath.Join(profileDir, shape+"-cpu.pb.gz"))
			require.NoError(b, err)
			// A wave takes a second or two: sample faster than the default
			// 100 Hz (the runtime warns that the rate was set already).
			runtime.SetCPUProfileRate(1000)
			require.NoError(b, pprof.StartCPUProfile(cpu))
			// What the wave waits on: every blocking event and every
			// contended lock, from here to its end.
			runtime.SetBlockProfileRate(1)
			runtime.SetMutexProfileFraction(1)
		}
		b.StartTimer()
		for m, bundle := range wave {
			start := time.Now()
			reply, err := c.MergeServiceValues(rctx, bundle, MergeSource{Route: MergeRouteDeferred, Merge: uint64(m + 1)})
			tooks = append(tooks, time.Since(start))
			require.NoError(b, err)
			require.True(b, reply.Committed)
			require.Empty(b, reply.Stale)
			require.Equal(b, heldPerMerge, reply.Rows.Held)
			require.Equal(b, waveChain, reply.Rows.Created)
			if m == 0 && shape == "repeat" {
				requireHeldRowsReported(b, reply, heldPerMerge)
			}
			warm += reply.Warm
			hold += reply.CommitHold
			commitWait += reply.LockWait
			prepareWait += reply.PrepareLockWait
		}
		b.StopTimer()
		if cpu != nil {
			pprof.StopCPUProfile()
			require.NoError(b, cpu.Close())
			writeProfile("block", "block")
			writeProfile("mutex", "mutex")
			runtime.SetBlockProfileRate(0)
			runtime.SetMutexProfileFraction(0)
		}
		runtime.ReadMemStats(&during)
		profile("after")
		runtime.GC()
		runtime.ReadMemStats(&after)
		profile("live")
		allocated += during.TotalAlloc - before.TotalAlloc
		mallocs += during.Mallocs - before.Mallocs
		retained += after.HeapAlloc - before.HeapAlloc
		require.NoError(b, c.CloseDiscardingPersistence())
		b.StartTimer()
	}
	merges := float64(waveMerges * b.N)
	b.ReportMetric(float64(allocated)/merges, "alloc-B/merge")
	b.ReportMetric(float64(mallocs)/merges, "allocs/merge")
	b.ReportMetric(float64(retained)/float64(b.N)/(1<<20), "retained-MiB")
	slices.Sort(tooks)
	ms := func(d time.Duration) float64 { return float64(d) / 1e6 }
	b.ReportMetric(ms(tooks[len(tooks)/2]), "p50-ms/merge")
	b.ReportMetric(ms(tooks[len(tooks)*9/10]), "p90-ms/merge")
	b.ReportMetric(ms(tooks[len(tooks)-1]), "max-ms/merge")
	b.ReportMetric(ms(warm)/merges, "warm-ms/merge")
	b.ReportMetric(ms(hold)/merges, "hold-ms/merge")
	b.ReportMetric(ms(commitWait)/merges, "commit-wait-ms/merge")
	b.ReportMetric(ms(prepareWait)/merges, "prepare-wait-ms/merge")
	if heldPerMerge > 0 {
		b.ReportMetric(float64(allocated)/merges/float64(heldPerMerge), "alloc-B/held-row")
		b.ReportMetric(float64(mallocs)/merges/float64(heldPerMerge), "allocs/held-row")
		b.ReportMetric(float64(retained)/merges/float64(heldPerMerge), "retained-B/held-row")
		b.ReportMetric(float64(tooks[len(tooks)/2])/float64(heldPerMerge)/1e3, "p50-us/held-row")
		b.ReportMetric(ms(hold)/merges*1e3/float64(heldPerMerge), "hold-us/held-row")
	}
}
