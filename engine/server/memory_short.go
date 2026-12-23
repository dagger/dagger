package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"time"

	"github.com/dagger/dagger/engine/slog"
)

// The engine gives up its garbage while its memory is short.
//
// The engine shares its memory M with its execs, and the Go memory limit, 90 %
// of M, does not count theirs. So the heap grows to the goal GOGC sets, twice
// the live heap, however much the execs need, and an engine that allocates
// little collects nothing for up to two minutes. When the engine's garbage and
// the execs together reach M, the kernel kills a process of an exec.
//
// So the engine reads what the kernel can't take back where M is, and while
// that is over 75 % of M:
//
//   - it collects at GOGC 50, so an engine that is busy holds less garbage, and
//   - it collects and returns the freed memory (debug.FreeOSMemory) once the
//     garbage is large, since a quiet engine reaches no goal, and the pages a
//     heap has grown to come back only slowly without that.
//
// A check that starts a shortage with the garbage already large releases before
// it lowers GOGC. Lowered first, GOGC 50 puts the goal under the heap, so a
// collection can start at the next allocation, and the release's collection
// then repeats it.
//
// A check that changes nothing allocates nothing. The runtime's pacer learns
// from each collection how fast the program allocates while it marks, and it
// learns nothing from a forced collection during which the heap doesn't grow. A
// small allocation can make it count that collection, as one of a program that
// barely allocates, and after a few of those the next collection starts only
// once the heap has reached its goal, so the goroutines allocating then have to
// do its work.
//
// The shortage ends once the heap that GOGC 100 allows would fit under 72 % of
// M, not merely once a release has brought the reading under it: an engine let
// back to GOGC 100 before that grows into the shortage again and releases over
// and over. So an engine whose live heap is large for its M stays at GOGC 50
// for as long as that holds, even when the execs are small.

const (
	// memoryShortPercent is the share of M that what can't be taken back must
	// be over for the engine to be short. The rest is what the execs can take
	// while a collection and a release run.
	memoryShortPercent = 75
	// memoryShortEndPercent is the share of M that ends the shortage, a little
	// lower so that readings around one value don't start and end it.
	memoryShortEndPercent = 72

	// memoryShortGOGC is GOGC while the engine is short. It lets the garbage
	// reach half the live heap, under what forces a release, so a busy engine's
	// own collections come first.
	memoryShortGOGC = 50

	// A release is forced once the garbage is over both of these: a fixed
	// size, since a release costs a full collection, and a share of the live
	// heap, which is what that collection has to mark.
	memoryShortMinGarbage           = 512 << 20
	memoryShortGarbagePercentOfLive = 60

	// memoryShortReleaseGap is the least time between forced releases.
	memoryShortReleaseGap = 10 * time.Second

	memoryShortCheckEvery = 250 * time.Millisecond
)

// memoryUseReader returns what reads the memory the kernel can't take back
// where the engine's memory M is, the cgroup that has the limit or the host, or
// why the engine can't read it.
func memoryUseReader(info engineMemoryInfo, procRoot string) (func() (int64, error), error) {
	switch {
	case info.bytes <= 0:
		return nil, errors.New("the engine's memory is unknown")
	case info.kind == memoryCgroupV2:
		stat := &rereadFile{path: filepath.Join(info.cgroupDir, "memory.stat")}
		return func() (int64, error) { return readCgroupMemoryUse(stat) }, nil
	case info.kind == memoryHost:
		meminfo := &rereadFile{path: filepath.Join(procRoot, "meminfo")}
		return func() (int64, error) { return readHostMemoryUse(meminfo) }, nil
	}
	return nil, errors.New("the engine's memory is a cgroup v1 limit, whose use is not read")
}

// rereadFile reads one file of /proc or of a cgroup again and again. It keeps
// the file open and reads into the same memory, so a read allocates nothing.
type rereadFile struct {
	path string
	file *os.File
	buf  []byte
}

// read returns what the file holds now, until the next read.
func (f *rereadFile) read() ([]byte, error) {
	if f.file == nil {
		file, err := os.Open(f.path)
		if err != nil {
			return nil, err
		}
		f.file = file
	}
	for {
		// The kernel writes such a file anew for a read from its start.
		n, err := f.file.ReadAt(f.buf, 0)
		switch {
		case errors.Is(err, io.EOF):
			return f.buf[:n], nil
		case err != nil:
			_ = f.file.Close()
			f.file = nil
			return nil, err
		}
		// The buffer is full, so the file may hold more.
		f.buf = make([]byte, max(2*len(f.buf), 8<<10))
	}
}

// readCgroupMemoryUse returns what the kernel can't take back of the memory a
// cgroup v2 memory.stat counts, for the cgroup and all below it: anonymous
// memory, shared memory (file memory with no file to write it back to), socket
// buffers, and the kernel's own memory but for the slab it can reclaim. A
// kernel that has no total of its own memory gives the parts it has.
func readCgroupMemoryUse(f *rereadFile) (int64, error) {
	path := f.path
	data, err := f.read()
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	var (
		anon, shmem, sock, kernel, reclaimableSlab, kernelParts int64
		hasAnon, hasShmem, hasKernel                            bool
	)
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		name, value, ok := bytes.Cut(line, []byte{' '})
		if !ok {
			continue
		}
		var add *int64
		var found *bool
		switch string(name) {
		case "anon":
			add, found = &anon, &hasAnon
		case "shmem":
			add, found = &shmem, &hasShmem
		case "sock":
			add = &sock
		case "kernel":
			add, found = &kernel, &hasKernel
		case "slab_reclaimable":
			add = &reclaimableSlab
		case "slab_unreclaimable", "kernel_stack", "pagetables", "sec_pagetables", "percpu":
			add = &kernelParts
		default:
			continue
		}
		n, err := strconv.ParseInt(string(value), 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("read %s: invalid %s %q", path, name, value)
		}
		*add += n
		if found != nil {
			*found = true
		}
	}
	if !hasAnon || !hasShmem {
		return 0, fmt.Errorf("read %s: no anon or shmem line", path)
	}
	own := kernelParts
	if hasKernel {
		// The two are counted apart and can be read a moment apart.
		own = max(0, kernel-reclaimableSlab)
	}
	return anon + shmem + sock + own, nil
}

// readHostMemoryUse returns MemTotal less MemAvailable of a meminfo file: what
// the host holds that the kernel can't take back, as the kernel estimates it
// (MemAvailable counts the page cache and the reclaimable slab as free).
func readHostMemoryUse(f *rereadFile) (int64, error) {
	path := f.path
	data, err := f.read()
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	var total, available int64
	var hasTotal, hasAvailable bool
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		name, rest, ok := bytes.Cut(line, []byte{':'})
		if !ok {
			continue
		}
		var dst *int64
		var found *bool
		switch string(name) {
		case "MemTotal":
			dst, found = &total, &hasTotal
		case "MemAvailable":
			dst, found = &available, &hasAvailable
		default:
			continue
		}
		value, ok := bytes.CutSuffix(bytes.TrimSpace(rest), []byte(" kB"))
		if !ok {
			return 0, fmt.Errorf("read %s: unexpected line %q", path, line)
		}
		kb, err := strconv.ParseInt(string(value), 10, 64)
		if err != nil || kb < 0 {
			return 0, fmt.Errorf("read %s: invalid value %q", path, value)
		}
		*dst, *found = kb*1024, true
	}
	if !hasTotal || !hasAvailable {
		return 0, fmt.Errorf("read %s: no MemTotal or MemAvailable line", path)
	}
	return max(0, total-available), nil
}

// goHeap is what the Go runtime says of its memory.
type goHeap struct {
	// held is all the runtime has mapped, less what it returned to the
	// operating system.
	held int64
	// live is the heap the last collection marked.
	live int64
	// garbage is what a collection and a release would give back: the heap's
	// objects beyond the live ones, and its free spans not yet returned.
	garbage int64
}

// goHeapReader returns what reads the Go runtime's memory, into the same
// samples each time, so a read allocates nothing.
func goHeapReader() func() goHeap {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/gc/heap/live:bytes"},
	}
	return func() goHeap {
		metrics.Read(samples)
		var v [5]int64
		for i, s := range samples {
			if s.Value.Kind() == metrics.KindUint64 {
				v[i] = int64(s.Value.Uint64())
			}
		}
		total, released, objects, free, live := v[0], v[1], v[2], v[3], v[4]
		return goHeap{held: total - released, live: live, garbage: max(0, objects+free-live)}
	}
}

// keepGOGC says why the engine leaves GOGC as it is, or "" if it may change it:
// env is the GOGC environment variable and current the value the runtime has.
func keepGOGC(env string, current int) string {
	switch {
	case env != "":
		return fmt.Sprintf("GOGC is set to %q", env)
	case current != 100:
		return "GOGC is already set"
	}
	return ""
}

func currentGOGC() int {
	sample := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int(int64(sample[0].Value.Uint64()))
}

// memoryShortage watches the engine's memory and gives up garbage while it is
// short.
type memoryShortage struct {
	memory int64
	used   func() (int64, error)
	heap   func() goHeap
	// setGOGC is nil when GOGC is left as it is, and startGOGC is what it was.
	setGOGC   func(int) int
	startGOGC int
	// release collects and returns the freed memory, on the calling goroutine.
	release     func()
	now         func() time.Time
	info, warn  func(msg string, args ...any)
	short       bool
	shortSince  time.Time
	releases    int
	lastRelease time.Time
	failed      bool // the last read failed, and has been logged

	// The reads since the last line that reported them.
	reads               int
	readTotal, readPeak time.Duration
}

// watchMemoryShortage watches for a shortage of the engine's memory until ctx
// ends, if the engine can read its use. An engine that can't keeps the Go
// runtime's defaults, and says why.
func watchMemoryShortage(ctx context.Context, info engineMemoryInfo, returner *memoryReturner) {
	used, err := memoryUseReader(info, defaultProcRoot)
	if err != nil {
		slog.Info("not watching for a shortage of the engine's memory", "reason", err.Error())
		return
	}
	w := &memoryShortage{
		memory:  info.bytes,
		used:    used,
		heap:    goHeapReader(),
		release: func() { returner.freeNow("memory short") },
		now:     time.Now,
		info:    slog.Info,
		warn:    slog.Warn,
	}
	current := currentGOGC()
	if reason := keepGOGC(os.Getenv("GOGC"), current); reason != "" {
		slog.Info("a shortage of the engine's memory leaves GOGC as it is", "reason", reason)
	} else {
		w.setGOGC, w.startGOGC = debug.SetGCPercent, current
	}
	go func() {
		ticker := time.NewTicker(memoryShortCheckEvery)
		defer ticker.Stop()
		w.run(ctx, ticker.C)
	}()
}

// run checks the memory on each tick until ctx ends.
func (w *memoryShortage) run(ctx context.Context, tick <-chan time.Time) {
	defer w.end()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			w.check()
		}
	}
}

// check reads the memory and acts on it.
func (w *memoryShortage) check() {
	started := time.Now()
	used, err := w.used()
	took := time.Since(started)
	if err != nil {
		if !w.failed {
			w.failed = true
			w.end()
			w.warn("cannot read the memory in use: not watching for a shortage until it can be read", "error", err.Error())
		}
		return
	}
	if w.failed {
		w.failed = false
		w.info("reading the memory in use again")
	}
	w.reads++
	w.readTotal += took
	w.readPeak = max(w.readPeak, took)

	heap := w.heap()
	starts := false
	switch {
	case !w.short && used > percentOf(w.memory, memoryShortPercent):
		w.short, w.shortSince, w.releases = true, w.now(), 0
		starts = true
		w.report("engine memory is short", used, heap)
	case w.short && used+max(0, heap.live-heap.garbage) < percentOf(w.memory, memoryShortEndPercent):
		shortFor, releases := w.now().Sub(w.shortSince), w.releases
		w.end()
		w.report("engine memory is no longer short", used, heap, "shortFor", shortFor, "releases", releases)
	}
	if !w.short {
		return
	}
	w.releaseIfDue(heap)
	if starts && w.setGOGC != nil {
		w.setGOGC(memoryShortGOGC)
	}
}

// releaseIfDue releases if the garbage is large and the last release is not
// too recent.
func (w *memoryShortage) releaseIfDue(heap goHeap) {
	if heap.garbage <= max(memoryShortMinGarbage, percentOf(heap.live, memoryShortGarbagePercentOfLive)) {
		return
	}
	// The clock is read here, and the time a tick carries is not used: a tick
	// delivered late carries the time it was due, which would shorten the gap
	// that follows.
	if now := w.now(); w.lastRelease.IsZero() || now.Sub(w.lastRelease) >= memoryShortReleaseGap {
		w.lastRelease = now
		w.releases++
		w.release()
	}
}

// end leaves a shortage, with GOGC back where it was.
func (w *memoryShortage) end() {
	if w.short && w.setGOGC != nil {
		w.setGOGC(w.startGOGC)
	}
	w.short = false
}

// report logs a change of the shortage, with what the reads since the last one
// cost.
func (w *memoryShortage) report(msg string, used int64, heap goHeap, more ...any) {
	args := append([]any{"used", used, "memory", w.memory, "held", heap.held, "live", heap.live}, more...)
	if w.reads > 0 {
		args = append(args, "reads", w.reads, "readMean", w.readTotal/time.Duration(w.reads), "readMax", w.readPeak)
	}
	w.info(msg, args...)
	w.reads, w.readTotal, w.readPeak = 0, 0, 0
}
