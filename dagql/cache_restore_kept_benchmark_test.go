//go:build unix

package dagql

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// An engine restores a set file part by part (engine/remotecache/restore.go):
// it decodes a part (DecodeSetFilePart), checks it (CheckRestoreValues),
// merges it (RestoreCheckedValues), notes the entries its records landed on
// (restoreFile.noteEntries), and when the file ends it packs the complete
// parts of its entries (protocol.PackCompleteParts). The benchmarks here play
// that sequence on a set file of the Cloud's stored records, whose records all
// carry their parts, into an engine cache that holds none of the file's rows
// and into one that holds 80% of them, to say what a restore costs for rows
// the engine already has.
//
// The file's parts are built as a Cloud builds a set file's: each is the
// closure of its own roots, of about 5,000 records, over a chain of records
// that every part repeats. A root has restoreKeptShape.own records of its own
// below it, and each record is about 10 KB of JSON, the size of a module
// session's records (mergeBenchBody). The Cloud stores a part of eight layers
// on every root and every fourth record of the chain.

// restoreKeptProfile is a directory to write the benchmarks' profiles to: for
// each measured restore, its CPU profile and the allocation profiles before
// and after it, whose difference is what the restore allocated
// (go tool pprof -base before after).
var restoreKeptProfile = flag.String("restorekept.profile", "", "directory for the restore benchmarks' profiles")

// restoreKeptProfiles counts the restores whose profiles were written.
var restoreKeptProfiles atomic.Int64

// restoreKeptShape is the shape of a set file.
type restoreKeptShape struct {
	// parts are the file's parts, and roots the roots each carries.
	parts, roots int
	// own is the records below each root of its own, chain the records every
	// part repeats, and fields the fields in each record's body.
	own, chain, fields int
}

// restoreKeptShapes are the files the benchmarks restore. A part carries
// 4,864 records.
var restoreKeptShapes = map[string]restoreKeptShape{
	"file=20k": {parts: 4, roots: 1_200, own: 3, chain: 64, fields: 44},
	"file=75k": {parts: 15, roots: 1_200, own: 3, chain: 64, fields: 44},
}

// restoreKeptPool is a set file as a Cloud publishes it.
type restoreKeptPool struct {
	// full are the file's parts, each the zstd frame of its bundle's JSON,
	// and held the parts of the same file without every fifth root: what an
	// engine holds when 80% of the file's rows are in its cache.
	full, held [][]byte
	// fullRecords and heldRecords are the records of each, jsonBytes the
	// full file's JSON, and encodedBytes its parts' bytes.
	fullRecords, heldRecords int
	jsonBytes, encodedBytes  int
}

var (
	restoreKeptPoolsMu sync.Mutex
	restoreKeptPools   = map[restoreKeptShape]*restoreKeptPool{}
)

// restoreKeptPoolFor returns the file of a shape, built once.
func restoreKeptPoolFor(b *testing.B, s restoreKeptShape) *restoreKeptPool {
	b.Helper()
	restoreKeptPoolsMu.Lock()
	defer restoreKeptPoolsMu.Unlock()
	if pool := restoreKeptPools[s]; pool != nil {
		return pool
	}
	pool := newRestoreKeptPool(b, s)
	restoreKeptPools[s] = pool
	return pool
}

// newRestoreKeptPool computes the file's records in an engine cache, merges
// them part by part into a Cloud that stores their parts, and encodes the
// Cloud's stored bundles as a set file's parts are encoded.
func newRestoreKeptPool(b *testing.B, s restoreKeptShape) *restoreKeptPool {
	b.Helper()
	ctx := cacheTestContext(context.Background())
	a, err := NewCache(ctx, filepath.Join(b.TempDir(), "a.db"), nil, nil)
	require.NoError(b, err)
	srv := newDagqlServerForTest(b, &persistCodecRoot{})
	srv.InstallObject(NewClass(srv, ClassOpts[*storedBenchValue]{}))
	actx := srvToContext(ContextWithCache(ctx, a), srv)
	stored := map[uint64]bool{}
	publish := func(field string, child AnyResult, store bool) AnyResult {
		value := &storedBenchValue{Text: field, Fields: mergeBenchBody(field, s.fields)}
		if child != nil {
			value.Child = uint64(child.cacheSharedResult().id)
		}
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(value.Type())}
		res, err := a.GetOrInitCall(actx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(value, frame)
		})
		require.NoError(b, err)
		if child != nil {
			transferTestDependency(a, actx, res, child)
		}
		stored[uint64(res.cacheSharedResult().id)] = store
		return res
	}
	var top AnyResult
	for i := range s.chain {
		top = publish(fmt.Sprintf("chain-%d", i), top, i%4 == 0)
	}

	cctx := cacheTestContext(context.Background())
	cloud, err := NewCache(cctx, "", nil, nil, WithBlobStore())
	require.NoError(b, err)
	setStored := map[uint64]bool{}
	rootNumbers := make([][]uint64, s.parts)
	for p := range s.parts {
		var roots []AnyResult
		for j := range s.roots {
			prev := top
			for k := range s.own {
				prev = publish(fmt.Sprintf("own-%d-%d-%d", p, j, k), prev, false)
			}
			roots = append(roots, publish(fmt.Sprintf("root-%d-%d", p, j), prev, true))
		}
		bundle := benchExportBundle(b, actx, a, roots...)
		reply, err := cloud.MergeValues(cctx, "cache-a", bundle)
		require.NoError(b, err)
		require.True(b, reply.Committed)
		numbers := map[TransferOrdinal]uint64{}
		for _, value := range reply.Values {
			numbers[value.Ordinal] = value.Number
		}
		ordinals := map[uint64]TransferOrdinal{}
		for _, value := range bundle.Values {
			ordinals[value.SenderNumber] = value.Ordinal
			if stored[value.SenderNumber] && !setStored[value.SenderNumber] {
				ok, _, err := cloud.SetStoredPart(cctx, numbers[value.Ordinal], storedBenchPart(value.SenderNumber), 0)
				require.NoError(b, err)
				require.True(b, ok)
				setStored[value.SenderNumber] = true
			}
		}
		for _, root := range roots {
			rootNumbers[p] = append(rootNumbers[p], numbers[ordinals[uint64(root.cacheSharedResult().id)]])
		}
	}
	require.NoError(b, a.CloseDiscardingPersistence())
	// The Cloud's records are compressed, as a busy Cloud's are by the time
	// it builds a set file.
	storedTestCompress(cloud)

	enc, err := zstd.NewWriter(nil, zstd.WithWindowSize(1<<20), zstd.WithLowerEncoderMem(true), zstd.WithEncoderConcurrency(1))
	require.NoError(b, err)
	defer enc.Close()
	pool := &restoreKeptPool{}
	encode := func(roots []uint64) (part []byte, records, jsonLen int) {
		got, err := cloud.StoredBundle(cctx, roots, time.Now().Unix(), nil)
		require.NoError(b, err)
		require.Empty(b, got.Gone)
		require.Empty(b, got.NoValue)
		shared, err := ShareChainLayers(got.Bundle)
		require.NoError(b, err)
		raw, err := json.Marshal(shared)
		require.NoError(b, err)
		return enc.EncodeAll(raw, nil), len(got.Bundle.Values), len(raw)
	}
	for p := range s.parts {
		part, records, jsonLen := encode(rootNumbers[p])
		pool.full = append(pool.full, part)
		pool.fullRecords += records
		pool.jsonBytes += jsonLen
		pool.encodedBytes += len(part)
		var heldRoots []uint64
		for j, number := range rootNumbers[p] {
			if j%5 != 4 {
				heldRoots = append(heldRoots, number)
			}
		}
		held, heldRecords, _ := encode(heldRoots)
		pool.held = append(pool.held, held)
		pool.heldRecords += heldRecords
	}
	// The pool is the encoded parts alone: the Cloud that stored the records
	// does not stay live under the measured restores.
	require.NoError(b, cloud.CloseDiscardingPersistence())
	runtime.GC()
	return pool
}

// newRestoreKeptEngine is an engine's cache, saved as an engine's is, that
// knows the benchmark's values.
func newRestoreKeptEngine(b *testing.B) (context.Context, *Cache, *Server) {
	b.Helper()
	ctx := cacheTestContext(context.Background())
	c, err := NewCache(ctx, filepath.Join(b.TempDir(), "engine.db"), nil, nil)
	require.NoError(b, err)
	srv := newDagqlServerForTest(b, &persistCodecRoot{})
	srv.InstallObject(NewClass(srv, ClassOpts[*storedBenchValue]{}))
	return srvToContext(ContextWithCache(ctx, c), srv), c, srv
}

// restoreKeptCompute is an engine that ran the calls of 80% of the file's
// roots itself, as an engine does that runs its checks before a restore's files
// come: each root with the records below it, and the chain, the same calls as
// the file's records, so that their recipes are the file's. The entries have
// never had their parts captured, which a restore that lands on them does
// (the merge's warming, warmMergeTargetParts).
func restoreKeptCompute(ctx context.Context, b *testing.B, c *Cache, srv *Server, s restoreKeptShape) {
	b.Helper()
	publish := func(field string, child AnyResult) AnyResult {
		value := &storedBenchValue{Text: field, Fields: mergeBenchBody(field, s.fields)}
		if child != nil {
			value.Child = uint64(child.cacheSharedResult().id)
		}
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(value.Type())}
		res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(value, frame)
		})
		require.NoError(b, err)
		if child != nil {
			transferTestDependency(c, ctx, res, child)
		}
		return res
	}
	var top AnyResult
	for i := range s.chain {
		top = publish(fmt.Sprintf("chain-%d", i), top)
	}
	for p := range s.parts {
		for j := range s.roots {
			if j%5 == 4 {
				continue
			}
			prev := top
			for k := range s.own {
				prev = publish(fmt.Sprintf("own-%d-%d-%d", p, j, k), prev)
			}
			publish(fmt.Sprintf("root-%d-%d", p, j), prev)
		}
	}
}

// restoreStage is what one stage of a restore took: its time, the process's
// CPU time during it (the collector's workers in it), and the bytes and
// objects the process allocated during it (runtime.MemStats' TotalAlloc and
// Mallocs). What the process's other goroutines do meanwhile is in them; the
// benchmark runs nothing else.
type restoreStage struct {
	wall, cpu time.Duration
	alloc     uint64
	mallocs   uint64
}

// run runs f as a stage.
func (s *restoreStage) run(f func()) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start, cpuStart := time.Now(), processCPU()
	f()
	s.wall += time.Since(start)
	s.cpu += processCPU() - cpuStart
	runtime.ReadMemStats(&after)
	s.alloc += after.TotalAlloc - before.TotalAlloc
	s.mallocs += after.Mallocs - before.Mallocs
}

// restoreRun is one restore of a file, with what it measured and what the
// restorer keeps of it (restoreFile).
type restoreRun struct {
	records, parts int
	// decode is DecodeSetFilePart's work, check CheckRestoreValues,
	// restore RestoreCheckedValues (prepare and commit, as the reply times
	// them), note noteEntries, and pack PackCompleteParts.
	decode, check, restore, note, pack restoreStage
	prepare, commit, warm              time.Duration
	// holds are each part's commit hold of the graph lock.
	holds []time.Duration
	rows  MergeRowCounts

	// wall, cpu and peak are of the whole restore: its time, the process's
	// CPU time during it (user and system, the collector's workers in it),
	// and the highest heap the process held in it (heap objects, dead
	// ones not yet swept among them).
	wall, cpu time.Duration
	peak      uint64
	// goal is the highest heap goal the collector set during the restore, and
	// cycles the collections that completed in it.
	goal, cycles uint64

	// entries, complete and placed are the restorer's (restoreFile), and
	// releases release the holds its parts took.
	entries  []uint64
	complete [][]PersistedPartAddress
	placed   map[uint64]int
	releases []func(context.Context) error
}

// noteEntries is restoreFile.noteEntries (engine/remotecache/restore.go).
func (r *restoreRun) noteEntries(part ValueBundle, reply MergeReply) {
	if r.placed == nil {
		r.placed = map[uint64]int{}
	}
	landed := make(map[TransferOrdinal]MergedValue, len(reply.Values))
	for _, value := range reply.Values {
		landed[value.Ordinal] = value
	}
	for _, value := range part.Values {
		if value.Held != "" {
			continue
		}
		merged := landed[value.Ordinal]
		if i, ok := r.placed[value.SenderNumber]; ok {
			if merged.Number != 0 {
				r.entries[i], r.complete[i] = merged.Number, merged.Parts
			}
			continue
		}
		r.placed[value.SenderNumber] = len(r.entries)
		r.entries = append(r.entries, merged.Number)
		r.complete = append(r.complete, merged.Parts)
	}
}

// packCompleteParts is protocol.PackCompleteParts
// (engine/remotecache/protocol/entries.go), which this package's tests can't
// import: it imports this package.
func packCompleteParts(parts [][]PersistedPartAddress) ([]PersistedPartAddress, []byte) {
	var table []PersistedPartAddress
	index := map[string]uint64{}
	var packed []byte
	last := 0
	for position, addresses := range parts {
		if len(addresses) == 0 {
			continue
		}
		packed = binary.AppendUvarint(packed, uint64(position-last))
		last = position
		packed = binary.AppendUvarint(packed, uint64(len(addresses)))
		for _, address := range addresses {
			key := fmt.Sprintf("%#v", address)
			i, ok := index[key]
			if !ok {
				i = uint64(len(table))
				index[key] = i
				table = append(table, address)
			}
			packed = binary.AppendUvarint(packed, i)
		}
	}
	return table, packed
}

// restoreKeptDecode is DecodeSetFilePart with the decoder of its own that the
// restorer gives each part (decodePart).
func restoreKeptDecode(b *testing.B, encoded []byte) ValueBundle {
	b.Helper()
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	require.NoError(b, err)
	defer dec.Close()
	raw, err := dec.DecodeAll(encoded, nil)
	require.NoError(b, err)
	var bundle ValueBundle
	require.NoError(b, json.Unmarshal(raw, &bundle))
	return bundle
}

// restoreKeptFile restores a file's parts into c, one after the other.
func restoreKeptFile(ctx context.Context, b *testing.B, c *Cache, parts [][]byte, run *restoreRun) {
	b.Helper()
	for _, encoded := range parts {
		var bundle ValueBundle
		run.decode.run(func() { bundle = restoreKeptDecode(b, encoded) })
		var checked *CheckedValues
		run.check.run(func() {
			var err error
			checked, err = c.CheckRestoreValues(bundle)
			require.NoError(b, err)
		})
		var reply MergeReply
		run.restore.run(func() {
			var err error
			reply, err = c.RestoreCheckedValues(ctx, checked, nil, "bench")
			require.NoError(b, err)
		})
		require.True(b, reply.Committed)
		run.note.run(func() { run.noteEntries(bundle, reply) })
		run.records += len(bundle.Values)
		run.parts++
		run.prepare += reply.Prepare
		run.commit += reply.Commit
		run.warm += reply.Warm
		run.holds = append(run.holds, reply.CommitHold)
		run.rows.Held += reply.Rows.Held
		run.rows.Kept += reply.Rows.Kept
		run.rows.Created += reply.Rows.Created
		run.rows.Stored += reply.Rows.Stored
		run.rows.Replaced += reply.Rows.Replaced
		run.rows.Retired += reply.Rows.Retired
		run.rows.Unchanged += reply.Rows.Unchanged
		if reply.Release != nil {
			run.releases = append(run.releases, reply.Release)
		}
	}
	run.pack.run(func() { packCompleteParts(run.complete) })
}

// release releases the holds the restore took, and drops what the restorer
// keeps of its file.
func (r *restoreRun) release(ctx context.Context, b *testing.B) {
	b.Helper()
	for _, release := range r.releases {
		require.NoError(b, release(ctx))
	}
	r.releases, r.entries, r.complete, r.placed = nil, nil, nil, nil
}

// processCPU is the process's CPU time so far, user and system.
func processCPU() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// processPeakRSS is the process's peak resident memory (VmHWM) in bytes, or 0.
func processPeakRSS() uint64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			var kb uint64
			if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d kB", &kb); err == nil {
				return kb << 10
			}
		}
	}
	return 0
}

// restoreKeptLive is the heap the process holds after a collection, in bytes.
func restoreKeptLive() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// heapPeak watches the heap's highest size, and the highest goal the collector
// has set, every millisecond.
type heapPeak struct {
	stop chan struct{}
	done chan [2]uint64
}

// watchHeapPeak starts watching the heap objects: live objects and dead ones
// the collector has not freed yet, which the runtime counts against its
// memory limit.
func watchHeapPeak() *heapPeak {
	p := &heapPeak{stop: make(chan struct{}), done: make(chan [2]uint64, 1)}
	go func() {
		sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/goal:bytes"}}
		var peak, goal uint64
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > peak {
				peak = v
			}
			if v := sample[1].Value.Uint64(); v > goal {
				goal = v
			}
			select {
			case <-p.stop:
				p.done <- [2]uint64{peak, goal}
				return
			case <-tick.C:
			}
		}
	}()
	return p
}

// end stops the watch, and returns the highest heap it saw and the highest
// goal.
func (p *heapPeak) end() (peak, goal uint64) {
	close(p.stop)
	got := <-p.done
	return got[0], got[1]
}

// startRestoreKeptProfiles starts the profiles of one measured restore, when
// the profile directory is set, and returns what ends them.
func startRestoreKeptProfiles(b *testing.B, name string) func() {
	b.Helper()
	dir := *restoreKeptProfile
	if dir == "" {
		return func() {}
	}
	require.NoError(b, os.MkdirAll(dir, 0o755))
	// Every restore of the process has files of its own: a benchmark that
	// runs again (-count) restores again under the same name.
	name = fmt.Sprintf("%s-%d", strings.NewReplacer("/", "_", "=", "").Replace(name), restoreKeptProfiles.Add(1))
	writeAllocs := func(kind string) {
		runtime.GC()
		f, err := os.Create(filepath.Join(dir, name+"-allocs-"+kind+".pb.gz"))
		require.NoError(b, err)
		require.NoError(b, pprof.Lookup("allocs").WriteTo(f, 0))
		require.NoError(b, f.Close())
	}
	writeAllocs("before")
	cpu, err := os.Create(filepath.Join(dir, name+"-cpu.pb.gz"))
	require.NoError(b, err)
	require.NoError(b, pprof.StartCPUProfile(cpu))
	return func() {
		pprof.StopCPUProfile()
		require.NoError(b, cpu.Close())
		writeAllocs("after")
	}
}

// restoreKeptBallastNode is a node of a heap that the collector has to mark:
// eight pointers into the rest of it, as a cache's entries point at each
// other.
type restoreKeptBallastNode struct {
	next [8]*restoreKeptBallastNode
}

// newRestoreKeptBallast is a heap of bytes bytes of such nodes, the live heap
// of an engine that has run for a while.
func newRestoreKeptBallast(bytes int64) [][]restoreKeptBallastNode {
	const chunk = 1 << 20
	var chunks [][]restoreKeptBallastNode
	for left := int(bytes / 64); left > 0; left -= chunk {
		chunks = append(chunks, make([]restoreKeptBallastNode, min(chunk, left)))
	}
	for i, nodes := range chunks {
		for j := range nodes {
			for k := range nodes[j].next {
				other := chunks[(i*7+k+1)%len(chunks)]
				nodes[j].next[k] = &other[(j*31+k*17+1)%len(other)]
			}
		}
	}
	return chunks
}

// restoreSpreads are figures of a restore, one value for each restore the
// benchmark made.
type restoreSpreads struct {
	// cpu, wall and alloc are a record's CPU time and time in microseconds
	// and its allocated bytes; peak and retained are the highest heap above
	// the heap before the restore and the heap it leaves live, in MB; cycles
	// are the collections; hold is the longest commit hold, in milliseconds.
	cpu, wall, alloc, peak, cycles, retained, hold []float64
}

// report reports the lowest and highest value of each figure and its standard
// deviation, as the unit of the figure's mean with -min, -max and -sd added.
func (r restoreSpreads) report(b *testing.B) {
	b.Helper()
	for _, figure := range []struct {
		unit   string
		values []float64
	}{{"cpu-us/record", r.cpu}, {"wall-us/record", r.wall}, {"alloc-B/record", r.alloc}, {"peak-heap-MB", r.peak}, {"gc-cycles", r.cycles}, {"retained-MB", r.retained}, {"longest-hold-ms", r.hold}} {
		if len(figure.values) == 0 {
			continue
		}
		lowest, highest, total := figure.values[0], figure.values[0], 0.0
		for _, v := range figure.values {
			if v < lowest {
				lowest = v
			}
			if v > highest {
				highest = v
			}
			total += v
		}
		mean := total / float64(len(figure.values))
		var squares float64
		for _, v := range figure.values {
			squares += (v - mean) * (v - mean)
		}
		var sd float64
		if len(figure.values) > 1 {
			sd = math.Sqrt(squares / float64(len(figure.values)-1))
		}
		b.ReportMetric(lowest, figure.unit+"-min")
		b.ReportMetric(highest, figure.unit+"-max")
		b.ReportMetric(sd, figure.unit+"-sd")
	}
}

// BenchmarkRestoreKept restores a set file of the Cloud's stored records into
// an engine cache, part by part as an engine does, and reports what the restore
// costs per record: the time and CPU, the bytes and objects it allocates, in
// all and by stage, and the mean and the longest of the parts' commit holds of
// the graph lock. The cache starts as one of:
//
//   - empty: it holds none of the file's rows;
//   - kept80: it holds 80% of them, from a restore of the same file without
//     every fifth root;
//   - local80: it holds 80% of them, from the same calls run by the engine
//     itself, so that no entry has had its parts captured.
//
// With ballast=2GiB the engine also holds 2 GiB of live heap besides its
// cache, as an engine that has run for a while does, and the benchmark's own
// process runs with the memory limit the engine sets on an 8 GiB cap, when run
// with GOMEMLIMIT=7730941132. It also reports the heap the restore leaves live
// once its holds are released (retained-MB), the highest heap and the highest
// collector goal it reaches, and the collections it causes. The records land
// on kept-share of the entries.
func BenchmarkRestoreKept(b *testing.B) {
	for _, name := range []string{"file=20k", "file=75k"} {
		for _, into := range []string{"empty", "kept80", "local80"} {
			for _, ballast := range []int64{0, 2 << 30} {
				label := "ballast=0"
				if ballast > 0 {
					label = fmt.Sprintf("ballast=%dGiB", ballast>>30)
				}
				b.Run(name+"/into="+into+"/"+label, func(b *testing.B) {
					benchmarkRestoreKept(b, restoreKeptShapes[name], into, ballast)
				})
			}
		}
	}
}

func benchmarkRestoreKept(b *testing.B, s restoreKeptShape, into string, ballastBytes int64) {
	kept := into != "empty"
	if *restoreKeptProfile != "" {
		runtime.MemProfileRate = 4096
	}
	pool := restoreKeptPoolFor(b, s)
	var ballast [][]restoreKeptBallastNode
	if ballastBytes > 0 {
		started := time.Now()
		ballast = newRestoreKeptBallast(ballastBytes)
		built := time.Since(started)
		started = time.Now()
		runtime.GC()
		b.Logf("ballast %d GiB: built in %s, a collection of it takes %s", ballastBytes>>30, built.Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
	}

	var sum restoreRun
	var runs int
	var retained int64
	var longestHold time.Duration
	var spreads restoreSpreads
	for b.Loop() {
		b.StopTimer()
		ctx, c, srv := newRestoreKeptEngine(b)
		var held restoreRun
		switch into {
		case "kept80":
			restoreKeptFile(ctx, b, c, pool.held, &held)
			require.Equal(b, pool.heldRecords, held.records)
			// What the seed restore keeps of its file (its holds, its
			// entries' numbers and parts) goes before the baseline: the
			// measured restore starts from the cache's entries alone.
			held.release(ctx, b)
			held = restoreRun{}
		case "local80":
			restoreKeptCompute(ctx, b, c, srv, s)
		}
		before := restoreKeptLive()
		stopProfiles := startRestoreKeptProfiles(b, b.Name())
		watch := watchHeapPeak()
		cpuBefore := processCPU()
		var gcBefore, gcAfter runtime.MemStats
		runtime.ReadMemStats(&gcBefore)
		var run restoreRun
		b.StartTimer()
		started := time.Now()
		restoreKeptFile(ctx, b, c, pool.full, &run)
		run.wall = time.Since(started)
		b.StopTimer()
		run.cpu = processCPU() - cpuBefore
		runtime.ReadMemStats(&gcAfter)
		run.cycles = uint64(gcAfter.NumGC - gcBefore.NumGC)
		run.peak, run.goal = watch.end()
		stopProfiles()

		require.Equal(b, pool.fullRecords, run.records)
		share := float64(run.rows.Kept) / float64(run.records)
		if kept {
			require.Greater(b, share, 0.75, "the cache holds 80% of the file's rows")
		} else {
			require.Less(b, share, 0.05, "the cache holds none of the file's rows but the parts' shared chain")
		}
		run.release(ctx, b)
		left := int64(restoreKeptLive()) - int64(before)
		retained += left
		require.NoError(b, c.CloseDiscardingPersistence())

		var allocated uint64
		var longest time.Duration
		for _, stage := range []restoreStage{run.decode, run.check, run.restore, run.note, run.pack} {
			allocated += stage.alloc
		}
		for _, hold := range run.holds {
			if hold > longest {
				longest = hold
			}
		}
		records := float64(run.records)
		spreads.cpu = append(spreads.cpu, float64(run.cpu.Nanoseconds())/1000/records)
		spreads.wall = append(spreads.wall, float64(run.wall.Nanoseconds())/1000/records)
		spreads.alloc = append(spreads.alloc, float64(allocated)/records)
		spreads.peak = append(spreads.peak, float64(int64(run.peak)-int64(before))/(1<<20))
		spreads.cycles = append(spreads.cycles, float64(run.cycles))
		spreads.retained = append(spreads.retained, float64(left)/(1<<20))
		spreads.hold = append(spreads.hold, float64(longest.Microseconds())/1000)

		sum.records += run.records
		sum.parts += run.parts
		for _, pair := range []struct{ to, from *restoreStage }{{&sum.decode, &run.decode}, {&sum.check, &run.check}, {&sum.restore, &run.restore}, {&sum.note, &run.note}, {&sum.pack, &run.pack}} {
			pair.to.wall += pair.from.wall
			pair.to.cpu += pair.from.cpu
			pair.to.alloc += pair.from.alloc
			pair.to.mallocs += pair.from.mallocs
		}
		sum.prepare += run.prepare
		sum.commit += run.commit
		sum.warm += run.warm
		sum.wall += run.wall
		sum.cpu += run.cpu
		sum.peak += run.peak - min(run.peak, before)
		sum.goal += run.goal
		sum.cycles += run.cycles
		sum.rows.Kept += run.rows.Kept
		sum.rows.Created += run.rows.Created
		sum.rows.Unchanged += run.rows.Unchanged
		for _, hold := range run.holds {
			sum.holds = append(sum.holds, hold)
			if hold > longestHold {
				longestHold = hold
			}
		}
		runs++
		// b.Loop wants the timer running when it is called.
		b.StartTimer()
	}
	runtime.KeepAlive(ballast)

	n := float64(sum.records)
	perRecord := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1000 / n }
	bytesPerRecord := func(v uint64) float64 { return float64(v) / n }
	var holds time.Duration
	for _, hold := range sum.holds {
		holds += hold
	}
	total := sum.decode.alloc + sum.check.alloc + sum.restore.alloc + sum.note.alloc + sum.pack.alloc
	mallocs := sum.decode.mallocs + sum.check.mallocs + sum.restore.mallocs + sum.note.mallocs + sum.pack.mallocs
	b.ReportMetric(float64(sum.records)/float64(runs), "records")
	b.ReportMetric(float64(sum.rows.Kept)/n, "kept-share")
	b.ReportMetric(float64(sum.rows.Unchanged)/n, "unchanged-share")
	b.ReportMetric(perRecord(sum.wall), "wall-us/record")
	b.ReportMetric(perRecord(sum.cpu), "cpu-us/record")
	b.ReportMetric(bytesPerRecord(total), "alloc-B/record")
	b.ReportMetric(float64(mallocs)/n, "allocs/record")
	for _, stage := range []struct {
		name string
		s    restoreStage
	}{{"decode", sum.decode}, {"check", sum.check}, {"restore", sum.restore}, {"note", sum.note}, {"pack", sum.pack}} {
		b.ReportMetric(perRecord(stage.s.wall), stage.name+"-us/record")
		b.ReportMetric(perRecord(stage.s.cpu), stage.name+"-cpu-us/record")
		b.ReportMetric(bytesPerRecord(stage.s.alloc), stage.name+"-B/record")
		b.ReportMetric(float64(stage.s.mallocs)/n, stage.name+"-allocs/record")
	}
	b.ReportMetric(perRecord(sum.prepare), "prepare-us/record")
	b.ReportMetric(perRecord(sum.commit), "commit-us/record")
	// Warm is the commit's warming alone; the preparation warms too
	// (prepareCheckedMerge), and its time is in prepare-us/record.
	b.ReportMetric(float64(sum.warm.Microseconds())/1000/float64(sum.parts), "commit-warm-ms/part")
	b.ReportMetric(float64(holds.Microseconds())/1000/float64(len(sum.holds)), "hold-ms/part")
	b.ReportMetric(float64(longestHold.Microseconds())/1000, "longest-hold-ms")
	b.ReportMetric(float64(sum.peak)/float64(runs)/(1<<20), "peak-heap-MB")
	b.ReportMetric(float64(sum.goal)/float64(runs)/(1<<20), "goal-max-MB")
	b.ReportMetric(float64(sum.cycles)/float64(runs), "gc-cycles")
	b.ReportMetric(float64(retained)/float64(runs)/(1<<20), "retained-MB")
	// The spread over the restores: each figure's lowest, highest and
	// standard deviation (n-1) beside its mean above.
	spreads.report(b)
	b.ReportMetric(float64(runs), "restores")
	b.Logf("process peak RSS %d MB, GOMAXPROCS %d", processPeakRSS()>>20, runtime.GOMAXPROCS(0))
	b.Logf("file: %d records in %d parts, %.0f B of JSON and %.0f B encoded a record; rows over %d restores: %d created, %d kept (%d unchanged)",
		pool.fullRecords, len(pool.full), float64(pool.jsonBytes)/float64(pool.fullRecords), float64(pool.encodedBytes)/float64(pool.fullRecords), runs, sum.rows.Created, sum.rows.Kept, sum.rows.Unchanged)
}

// BenchmarkRestoreKeptPartLive restores the first part of a file stage by
// stage, and reports the heap that is live after each stage, a collection
// after it, above what the cache held before the part: what one part in flight
// holds while the stage after it runs. The bundle stays live to the end as it
// does in the restorer, which notes the entries from it after the merge. Each
// figure is the mean over the restores the benchmark made.
func BenchmarkRestoreKeptPartLive(b *testing.B) {
	s := restoreKeptShapes["file=20k"]
	for _, into := range []string{"empty", "kept80", "local80"} {
		b.Run("into="+into, func(b *testing.B) {
			pool := restoreKeptPoolFor(b, s)
			// live are the figures of every restore: the records, the part's
			// encoded bytes a record, and the heap above the baseline after
			// each stage, in MB.
			var live struct {
				records, encoded, decoded, checked, prepared, committed float64
				decodedB, checkAddsB, prepareAddsB                      float64
			}
			var restores float64
			for b.Loop() {
				b.StopTimer()
				ctx, c, srv := newRestoreKeptEngine(b)
				switch into {
				case "kept80":
					var held restoreRun
					restoreKeptFile(ctx, b, c, pool.held, &held)
					held.release(ctx, b)
				case "local80":
					restoreKeptCompute(ctx, b, c, srv, s)
				}
				part := pool.full[0]
				base := restoreKeptLive()
				b.StartTimer()

				bundle := restoreKeptDecode(b, part)
				afterDecode := restoreKeptLive()
				checked, err := c.CheckRestoreValues(bundle)
				require.NoError(b, err)
				afterCheck := restoreKeptLive()
				// RestoreCheckedValues, a stage at a time.
				mctx := withCacheWork(ctx, workRestore)
				p, err := c.prepareCheckedMerge(mctx, cloudCacheID, checked.input, checked.prep)
				require.NoError(b, err)
				checked.prep = nil
				afterPrepare := restoreKeptLive()
				p.restore, p.hold = true, true
				p.Source(MergeSource{Route: MergeRouteSetFile, File: "bench"})
				reply, err := c.CommitValueMerge(mctx, p)
				require.NoError(b, err)
				require.True(b, reply.Committed)
				p, checked = nil, nil
				afterCommit := restoreKeptLive()
				records := float64(len(bundle.Values))
				runtime.KeepAlive(bundle)

				b.StopTimer()
				if share := float64(reply.Rows.Kept) / records; into == "empty" {
					require.Less(b, share, 0.05, "the cache holds none of the part's rows but the shared chain")
				} else {
					require.Greater(b, share, 0.75, "the cache holds 80% of the part's rows")
				}
				mb := func(v uint64) float64 { return float64(int64(v)-int64(base)) / (1 << 20) }
				live.records += records
				live.encoded += float64(len(part)) / records
				live.decoded += mb(afterDecode)
				live.checked += mb(afterCheck)
				live.prepared += mb(afterPrepare)
				live.committed += mb(afterCommit)
				live.decodedB += float64(int64(afterDecode)-int64(base)) / records
				live.checkAddsB += float64(int64(afterCheck)-int64(afterDecode)) / records
				live.prepareAddsB += float64(int64(afterPrepare)-int64(afterCheck)) / records
				restores++
				require.NoError(b, reply.Release(ctx))
				require.NoError(b, c.CloseDiscardingPersistence())
				// b.Loop wants the timer running when it is called.
				b.StartTimer()
			}
			b.ReportMetric(live.records/restores, "records")
			b.ReportMetric(live.encoded/restores, "encoded-B/record")
			b.ReportMetric(live.decoded/restores, "decoded-MB")
			b.ReportMetric(live.checked/restores, "checked-MB")
			b.ReportMetric(live.prepared/restores, "prepared-MB")
			b.ReportMetric(live.committed/restores, "committed-MB")
			b.ReportMetric(live.decodedB/restores, "decoded-B/record")
			b.ReportMetric(live.checkAddsB/restores, "check-adds-B/record")
			b.ReportMetric(live.prepareAddsB/restores, "prepare-adds-B/record")
			b.ReportMetric(restores, "restores")
		})
	}
}
