package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const mebi = int64(1 << 20)

func TestReadCgroupMemoryUse(t *testing.T) {
	t.Parallel()

	read := func(t *testing.T, stat string) (int64, error) {
		t.Helper()
		_, cg := memoryTree(t, map[string]string{"sys/fs/cgroup/memory.stat": stat})
		return readCgroupMemoryUse(&rereadFile{path: cg + "/memory.stat"})
	}

	t.Run("the kernel's memory counts but for its reclaimable slab", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, "anon 1000\nfile 5000\nkernel 900\nkernel_stack 10\npagetables 20\nsec_pagetables 1\npercpu 30\n"+
			"sock 7\nshmem 200\nfile_mapped 3\nslab_reclaimable 600\nslab_unreclaimable 100\nslab 700\n")
		require.NoError(t, err)
		require.Equal(t, int64(1000+200+7+900-600), got)
	})

	t.Run("a kernel with no total of its own memory gives the parts it has", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, "anon 1000\nfile 5000\nkernel_stack 10\npagetables 20\npercpu 30\nsock 7\nshmem 200\n"+
			"slab_reclaimable 600\nslab_unreclaimable 100\n")
		require.NoError(t, err)
		require.Equal(t, int64(1000+200+7+10+20+30+100), got)
	})

	t.Run("a reclaimable slab read after the total doesn't take from the rest", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, "anon 1000\nshmem 0\nkernel 500\nslab_reclaimable 600\n")
		require.NoError(t, err)
		require.Equal(t, int64(1000), got)
	})

	t.Run("no anonymous memory line is an error", func(t *testing.T) {
		t.Parallel()
		_, err := read(t, "file 5000\nshmem 200\n")
		require.ErrorContains(t, err, "no anon or shmem line")
	})

	t.Run("a value that is no number is an error", func(t *testing.T) {
		t.Parallel()
		_, err := read(t, "anon max\nshmem 200\n")
		require.ErrorContains(t, err, "invalid anon")
	})
}

func TestMemoryUseReader(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"proc/meminfo":                  "MemTotal:       8000 kB\nMemFree:        1000 kB\nMemAvailable:   3000 kB\n",
		"sys/fs/cgroup/pod/memory.stat": "anon 4096\nshmem 4096\n",
	}

	t.Run("a cgroup v2 limit reads the memory.stat of the cgroup that has it", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, files)
		used, err := memoryUseReader(engineMemoryInfo{bytes: gib, kind: memoryCgroupV2, cgroupDir: cg + "/pod"}, proc)
		require.NoError(t, err)
		got, err := used()
		require.NoError(t, err)
		require.Equal(t, int64(8192), got)
	})

	t.Run("no limit reads what the host has no room for", func(t *testing.T) {
		t.Parallel()
		proc, _ := memoryTree(t, files)
		used, err := memoryUseReader(engineMemoryInfo{bytes: gib, kind: memoryHost}, proc)
		require.NoError(t, err)
		got, err := used()
		require.NoError(t, err)
		require.Equal(t, int64(5000*1024), got)
	})

	t.Run("a later read gives what the file holds then", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, files)
		used, err := memoryUseReader(engineMemoryInfo{bytes: gib, kind: memoryCgroupV2, cgroupDir: cg + "/pod"}, proc)
		require.NoError(t, err)
		_, err = used()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cg+"/pod/memory.stat", []byte("anon 100\nshmem 1\n"), 0o600))
		got, err := used()
		require.NoError(t, err)
		require.Equal(t, int64(101), got)
	})

	t.Run("a cgroup v1 limit and unknown memory are not read", func(t *testing.T) {
		t.Parallel()
		_, err := memoryUseReader(engineMemoryInfo{bytes: gib, kind: memoryCgroupV1}, "/proc")
		require.ErrorContains(t, err, "cgroup v1")
		_, err = memoryUseReader(engineMemoryInfo{}, "/proc")
		require.ErrorContains(t, err, "unknown")
	})
}

// shortageRig is a memoryShortage over a made-up engine: the test sets what
// the reads return, and sees what the watch does.
type shortageRig struct {
	w        *memoryShortage
	used     int64
	usedErr  error
	heap     goHeap
	gogc     []int // each value set
	releases int
	lines    []string
	now      time.Time
}

func newShortageRig(memory int64) *shortageRig {
	r := &shortageRig{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	log := func(msg string, _ ...any) { r.lines = append(r.lines, msg) }
	r.w = &memoryShortage{
		memory:    memory,
		used:      func() (int64, error) { return r.used, r.usedErr },
		heap:      func() goHeap { return r.heap },
		setGOGC:   func(v int) int { r.gogc = append(r.gogc, v); return 0 },
		startGOGC: 100,
		release:   func() { r.releases++ },
		now:       func() time.Time { return r.now },
		info:      log,
		warn:      log,
	}
	return r
}

// check runs one check, d after the last.
func (r *shortageRig) check(d time.Duration) {
	r.now = r.now.Add(d)
	r.w.check()
}

func TestMemoryShortageStartsAndEnds(t *testing.T) {
	t.Parallel()
	r := newShortageRig(8 * gib)
	r.heap = goHeap{held: gib, live: gib, garbage: 0}

	r.used = percentOf(8*gib, 75)
	r.check(time.Second)
	require.Empty(t, r.gogc, "75 % is not over 75 %")

	r.used = percentOf(8*gib, 75) + 1
	r.check(time.Second)
	require.Equal(t, []int{50}, r.gogc)

	r.used = percentOf(8*gib, 73)
	r.check(time.Second)
	require.Equal(t, []int{50}, r.gogc, "still short between 72 % and 75 %")

	// Under 72 %, but GOGC 100 would let the heap grow by the live heap less
	// the garbage it holds, and that would not fit.
	r.used = percentOf(8*gib, 70)
	r.check(time.Second)
	require.Equal(t, []int{50}, r.gogc, "short while the heap GOGC 100 allows would not fit")

	r.heap.garbage = gib
	r.check(time.Second)
	require.Equal(t, []int{50, 100}, r.gogc, "the heap has its garbage already, so what GOGC 100 allows fits")
	require.Equal(t, []string{"engine memory is short", "engine memory is no longer short"}, r.lines)
}

func TestMemoryShortageReleases(t *testing.T) {
	t.Parallel()

	short := func(live, garbage int64) int {
		r := newShortageRig(8 * gib)
		r.used = percentOf(8*gib, 80)
		r.heap = goHeap{live: live, garbage: garbage}
		r.check(time.Second)
		return r.releases
	}

	require.Equal(t, 0, short(100*mebi, 512*mebi), "512 MiB of garbage is not over 512 MiB")
	require.Equal(t, 1, short(100*mebi, 512*mebi+1))
	require.Equal(t, 0, short(2*gib, percentOf(2*gib, 60)), "60 % of a large live heap is not over it")
	require.Equal(t, 1, short(2*gib, percentOf(2*gib, 60)+1))

	t.Run("not while there is room", func(t *testing.T) {
		t.Parallel()
		r := newShortageRig(8 * gib)
		r.used = percentOf(8*gib, 70)
		r.heap = goHeap{live: gib, garbage: 4 * gib}
		r.check(time.Second)
		require.Zero(t, r.releases)
	})

	t.Run("once in ten seconds", func(t *testing.T) {
		t.Parallel()
		r := newShortageRig(8 * gib)
		r.used = percentOf(8*gib, 80)
		r.heap = goHeap{live: gib, garbage: 2 * gib}
		r.check(time.Second)
		require.Equal(t, 1, r.releases)
		for range 39 {
			r.check(250 * time.Millisecond)
		}
		require.Equal(t, 1, r.releases, "9.75 s after the last release")
		r.check(250 * time.Millisecond)
		require.Equal(t, 2, r.releases)
	})

	t.Run("with GOGC left as it is", func(t *testing.T) {
		t.Parallel()
		r := newShortageRig(8 * gib)
		r.w.setGOGC = nil
		r.used = percentOf(8*gib, 80)
		r.heap = goHeap{live: gib, garbage: 2 * gib}
		r.check(time.Second)
		require.Equal(t, 1, r.releases)
		require.Empty(t, r.gogc)
	})
}

// Lowering GOGC while the heap is over the goal it sets can start a collection
// before the release runs its own.
func TestMemoryShortageReleasesBeforeItLowersGOGC(t *testing.T) {
	t.Parallel()
	r := newShortageRig(8 * gib)
	var calls []string
	r.w.setGOGC = func(v int) int {
		calls = append(calls, fmt.Sprintf("GOGC %d", v))
		return 0
	}
	r.w.release = func() { calls = append(calls, "release") }

	r.used = percentOf(8*gib, 80)
	r.heap = goHeap{live: gib, garbage: 2 * gib}
	r.check(time.Second)
	require.Equal(t, []string{"release", "GOGC 50"}, calls)

	// A shortage that starts with no release due lowers GOGC all the same.
	r.used = percentOf(8*gib, 50)
	r.check(time.Second)
	r.used = percentOf(8*gib, 80)
	r.check(time.Second)
	require.Equal(t, []string{"release", "GOGC 50", "GOGC 100", "GOGC 50"}, calls)
}

// A check can run long after its tick was due, on a busy engine. The gap
// between releases counts from the release, not from the tick.
func TestMemoryShortageReleaseGapAfterALateCheck(t *testing.T) {
	t.Parallel()
	r := newShortageRig(8 * gib)
	r.used = percentOf(8*gib, 80)
	r.heap = goHeap{live: gib, garbage: 2 * gib}
	var delay time.Duration
	r.w.used = func() (int64, error) {
		r.now = r.now.Add(delay)
		return r.used, nil
	}

	delay = 4 * time.Second
	r.check(time.Second)
	require.Equal(t, 1, r.releases)

	delay = 0
	r.check(6 * time.Second)
	require.Equal(t, 1, r.releases, "6 s after the release, 10 s after the check was due")
	r.check(4 * time.Second)
	require.Equal(t, 2, r.releases)
}

// An engine whose heap is 4.44 GiB of which 2.22 GiB are live, beside 1.77 GiB
// of execs on 7.81 GiB. A release brings it under 72 %, but the heap GOGC 100
// allows does not fit, so the shortage goes on and one release is enough. An
// engine let back to GOGC 100 there grows into the shortage again, and releases
// every ten seconds.
func TestMemoryShortageDoesNotFlap(t *testing.T) {
	t.Parallel()
	const (
		memory = int64(8389222400)
		execs  = 1812 * mebi
		other  = 100 * mebi // the engine's memory that is not its heap
		live   = 2273 * mebi
		grow   = 64 * mebi // the heap's growth from one check to the next
	)
	r := newShortageRig(memory)
	heap, gogc := 2*live, int64(100)
	read := func() {
		r.used = execs + other + heap
		r.heap = goHeap{held: other + heap, live: live, garbage: heap - live}
	}
	r.w.setGOGC = func(v int) int {
		gogc = int64(v)
		r.gogc = append(r.gogc, v)
		return 0
	}
	r.w.release = func() {
		r.releases++
		heap = live
	}
	for range 480 { // two minutes
		read()
		r.check(250 * time.Millisecond)
		// The heap grows to its goal and keeps what it grew to.
		if goal := live + percentOf(live, gogc); heap < goal {
			heap = min(goal, heap+grow)
		}
	}
	require.Equal(t, 1, r.releases)
	require.Equal(t, []int{50}, r.gogc)
}

func TestMemoryShortageFailedRead(t *testing.T) {
	t.Parallel()
	r := newShortageRig(8 * gib)
	r.used = percentOf(8*gib, 80)
	r.heap = goHeap{live: gib, garbage: 0}
	r.check(time.Second)
	require.Equal(t, []int{50}, r.gogc)

	r.usedErr = errors.New("gone")
	r.heap.garbage = 4 * gib
	r.check(time.Minute)
	r.check(time.Minute)
	require.Equal(t, []int{50, 100}, r.gogc, "GOGC is back where it started")
	require.Zero(t, r.releases)
	require.Len(t, r.lines, 2, "one line when short, one for the failure: %v", r.lines)

	r.usedErr = nil
	r.check(time.Minute)
	require.Equal(t, []int{50, 100, 50}, r.gogc)
	require.Equal(t, 1, r.releases)
	require.Equal(t, "reading the memory in use again", r.lines[2])
}

func TestMemoryShortageRunsUntilShutdown(t *testing.T) {
	t.Parallel()
	r := newShortageRig(8 * gib)
	r.used = percentOf(8*gib, 80)
	r.heap = goHeap{live: gib, garbage: 2 * gib}

	ctx, cancel := context.WithCancel(t.Context())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.w.run(ctx, tick)
	}()
	tick <- r.now
	cancel()
	<-done
	require.Equal(t, 1, r.releases)
	require.Equal(t, []int{50, 100}, r.gogc, "a shutdown leaves GOGC where it started")
}

func TestKeepGOGC(t *testing.T) {
	t.Parallel()
	require.Empty(t, keepGOGC("", 100))
	require.Contains(t, keepGOGC("100", 100), "GOGC is set")
	require.Contains(t, keepGOGC("off", -1), "GOGC is set")
	require.Contains(t, keepGOGC("", 60), "already set")
}

// Not parallel: it counts the allocations of the whole process.
func TestMemoryShortageCheckAllocatesNothing(t *testing.T) {
	proc, cg := memoryTree(t, map[string]string{
		"proc/meminfo":              "MemTotal:       8000 kB\nMemFree:        1000 kB\nMemAvailable:   3000 kB\n",
		"sys/fs/cgroup/memory.stat": "anon 4096\nfile 5000\nkernel 900\nsock 7\nshmem 200\nslab_reclaimable 600\n",
	})
	for name, info := range map[string]engineMemoryInfo{
		"cgroup": {bytes: gib, kind: memoryCgroupV2, cgroupDir: cg},
		"host":   {bytes: gib, kind: memoryHost},
	} {
		t.Run(name, func(t *testing.T) {
			used, err := memoryUseReader(info, proc)
			require.NoError(t, err)
			w := &memoryShortage{memory: info.bytes, used: used, heap: goHeapReader(), now: time.Now}
			w.check() // the first read opens the file and sizes its buffer
			require.Zero(t, testing.AllocsPerRun(100, w.check))
		})
	}
}

// Not parallel: it changes GOGC, and reads the memory of the whole process.
func TestReadGoHeap(t *testing.T) {
	old := debug.SetGCPercent(60)
	defer debug.SetGCPercent(old)
	require.Equal(t, 60, currentGOGC())
	debug.SetGCPercent(-1)
	require.Equal(t, -1, currentGOGC())

	// With no collections, what is dropped stays garbage until a release.
	debug.FreeOSMemory()
	read := goHeapReader()
	before := read()
	require.Positive(t, before.held)
	require.Positive(t, before.live)
	func() {
		sink := make([][]byte, 64)
		for i := range sink {
			sink[i] = make([]byte, mebi)
		}
		runtime.KeepAlive(sink)
	}()
	require.GreaterOrEqual(t, read().garbage, before.garbage+32*mebi)
	debug.FreeOSMemory()
	require.Less(t, read().garbage, before.garbage+32*mebi)
}
