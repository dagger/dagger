package server

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/dagger/dagger/engine/slog"
)

const (
	// The ceiling of the dagql cache's memory estimate, and what a prune
	// brings it down to, as percentages of the engine's memory.
	dagqlCacheMaxMemoryPercent    = 25
	dagqlCacheTargetMemoryPercent = 20

	// goMemoryLimitPercent is the share of the engine's memory that the Go
	// runtime's soft memory limit is set to when no operator has set one.
	goMemoryLimitPercent = 90

	defaultProcRoot   = "/proc"
	defaultCgroupRoot = "/sys/fs/cgroup"
)

// engineMemoryInfo is the memory available to the engine's container, and
// where it came from.
type engineMemoryInfo struct {
	bytes  int64
	source string
	// kind says what limits the engine: the host's MemTotal, a cgroup v2
	// memory.max, or a cgroup v1 limit.
	kind memoryKind
	// cgroupDir is the cgroup v2 directory whose memory.max is bytes. It is
	// empty unless kind is memoryCgroupV2.
	cgroupDir string
}

type memoryKind int

const (
	memoryHost memoryKind = iota
	memoryCgroupV2
	memoryCgroupV1
)

// engineMemory returns the memory available to the engine's container: the
// lowest cgroup memory limit from the engine's own cgroup up to the root of
// its cgroup namespace, capped at the host's MemTotal. With no cgroup limit,
// it returns MemTotal. An engine nested in another one sees none of the outer
// container's limit, so it gets MemTotal.
func engineMemory() (engineMemoryInfo, error) {
	return engineMemoryAt(defaultProcRoot, defaultCgroupRoot)
}

// engineMemoryAt is engineMemory with the roots of /proc and of the cgroup
// mount given.
func engineMemoryAt(procRoot, cgroupRoot string) (engineMemoryInfo, error) {
	var errs error
	total, totalErr := readMemTotal(filepath.Join(procRoot, "meminfo"))
	if totalErr != nil {
		errs = errors.Join(errs, totalErr)
	}

	limit, limitErr := readCgroupMemoryLimit(procRoot, cgroupRoot)
	if limitErr != nil {
		errs = errors.Join(errs, limitErr)
	}

	switch {
	case limit.bytes > 0 && (totalErr != nil || limit.bytes < total):
		return limit, nil //nolint:nilerr // a cgroup limit stands for the engine's memory when MemTotal can't be read
	case totalErr == nil:
		return engineMemoryInfo{bytes: total, source: "MemTotal", kind: memoryHost}, nil
	}
	return engineMemoryInfo{}, fmt.Errorf("read engine memory: %w", errs)
}

// readMemTotal reads the host's MemTotal from a meminfo file, in bytes.
func readMemTotal(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("read MemTotal: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		rest, ok := strings.CutPrefix(scanner.Text(), "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("read MemTotal: unexpected line %q", scanner.Text())
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb <= 0 || kb > math.MaxInt64/1024 {
			return 0, fmt.Errorf("read MemTotal: invalid value %q", fields[0])
		}
		return kb * 1024, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read MemTotal: %w", err)
	}
	return 0, errors.New("read MemTotal: no MemTotal line")
}

// readCgroupMemoryLimit returns the lowest memory limit set on the engine's
// cgroup or one of its ancestors up to the root of the cgroup namespace, and
// where it was set. It returns 0 bytes when no level has a limit, and an error
// when no level has a file to read. A cgroup v2 hierarchy is read first, and a
// v1 memory hierarchy when there is none.
func readCgroupMemoryLimit(procRoot, cgroupRoot string) (engineMemoryInfo, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup"))
	if err != nil {
		return engineMemoryInfo{}, fmt.Errorf("read cgroup of the engine process: %w", err)
	}
	var v2Path, v1Path string
	for line := range strings.SplitSeq(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			v2Path = parts[2]
		case slices.Contains(strings.Split(parts[1], ","), "memory"):
			v1Path = parts[2]
		}
	}

	var errs error
	if v2Path != "" {
		limit, source, dir, err := lowestLimit(cgroupRoot, v2Path, "memory.max", "cgroup v2")
		if err == nil {
			return engineMemoryInfo{bytes: limit, source: source, kind: memoryCgroupV2, cgroupDir: dir}, nil
		}
		errs = errors.Join(errs, err)
	}
	if v1Path != "" {
		limit, source, _, err := lowestLimit(filepath.Join(cgroupRoot, "memory"), v1Path, "memory.limit_in_bytes", "cgroup v1")
		if err == nil {
			return engineMemoryInfo{bytes: limit, source: source, kind: memoryCgroupV1}, nil
		}
		errs = errors.Join(errs, err)
	}
	if errs == nil {
		errs = errors.New("no cgroup memory hierarchy found")
	}
	return engineMemoryInfo{}, errs
}

// lowestLimit reads the file named file in the cgroup directory root+path and
// in each ancestor up to root, and returns the lowest number any of them
// holds, with where it is and the directory that holds it. When two levels hold
// the same number, it is the outer one's: that cgroup enforces the limit on
// everything below it, the engine's siblings included. A file that says "max"
// has no limit. A level with no such file, as one whose memory controller its
// parent has not enabled has, is passed over, since a limit above it still
// holds for the engine. It fails when no level has the file, and when the path
// leaves the cgroup namespace, which a process outside the namespace's root
// has.
func lowestLimit(root, path, file, kind string) (limit int64, source, limitDir string, _ error) {
	if slices.Contains(strings.Split(path, "/"), "..") {
		return 0, "", "", fmt.Errorf("%s memory limit: cgroup %q is outside the engine's cgroup namespace", kind, path)
	}
	root = filepath.Clean(root)
	dir := filepath.Join(root, filepath.Clean("/"+path))
	var (
		readable bool
		firstErr error
	)
	for {
		n, err := readLimitFile(filepath.Join(dir, file))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			readable = true
			if n > 0 && (limit == 0 || n <= limit) {
				limit, limitDir = n, dir
				rel, relErr := filepath.Rel(root, dir)
				if relErr != nil || rel == "." {
					rel = "/"
				} else {
					rel = "/" + rel
				}
				source = fmt.Sprintf("%s %s of %s", kind, file, rel)
			}
		}
		if dir == root || dir == filepath.Dir(dir) {
			break
		}
		dir = filepath.Dir(dir)
	}
	if !readable {
		return 0, "", "", fmt.Errorf("%s memory limit: %w", kind, firstErr)
	}
	return limit, source, limitDir, nil
}

// readLimitFile reads a cgroup limit file: 0 for "max", the number otherwise.
func readLimitFile(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	if text == "max" {
		return 0, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid limit %q in %s", text, path)
	}
	return n, nil
}

// configureEngineMemory reads the engine's memory M, logs it with where it
// came from, and sets the Go runtime's soft memory limit from it unless an
// operator has set one. It returns M, with 0 bytes when it can't be read, in
// which case the engine keeps its fixed cache limits and sets no Go limit.
// Nothing here stops the engine from starting.
func configureEngineMemory() engineMemoryInfo {
	memory, err := engineMemory()
	if err != nil {
		slog.Warn("cannot read the engine's memory: keeping the fixed dagql cache limits and setting no Go memory limit", "error", err)
		return engineMemoryInfo{}
	}
	slog.Info("engine memory", "bytes", memory.bytes, "source", memory.source)

	limit, reason := goMemoryLimitFor(memory.bytes, os.Getenv("GOMEMLIMIT"), debug.SetMemoryLimit(-1))
	if limit == 0 {
		slog.Info("keeping the Go memory limit", "reason", reason)
		return memory
	}
	debug.SetMemoryLimit(limit)
	slog.Info("set the Go memory limit", "bytes", limit, "percentOfEngineMemory", goMemoryLimitPercent)
	return memory
}

// goMemoryLimitFor returns the Go soft memory limit to set for an engine with
// memory bytes, given the GOMEMLIMIT environment variable and the limit the
// runtime has now, or 0 and why none is set.
func goMemoryLimitFor(memory int64, env string, current int64) (limit int64, reason string) {
	switch {
	case env != "":
		return 0, fmt.Sprintf("GOMEMLIMIT is set to %q", env)
	case current != math.MaxInt64:
		return 0, "a Go memory limit is already set"
	case memory <= 0:
		return 0, "the engine's memory is unknown"
	}
	return percentOf(memory, goMemoryLimitPercent), ""
}

// percentOf returns pct percent of n, rounded down, without overflowing.
func percentOf(n, pct int64) int64 {
	return n/100*pct + n%100*pct/100
}

// memoryReturner hands the heap pages that work freed back to the operating
// system, since the Go runtime keeps them until its scavenger returns them. Two
// kinds of work leave such pages.
//
// A prune that removed results also left the metadata databases of containerd
// with a part of their entries, spread over the spans that those entries were
// made in, so the pages cannot be returned while the survivors keep the spans:
// that return begins by copying the databases that let go of enough into new
// allocations, which can fill the holes of spans in use (bolt.CompactDue).
//
// A burst of restores from the remote cache leaves garbage that nothing
// allocates enough to collect once the burst is over, and freed spans that the
// runtime holds. That return only frees: a database is due once enough of its
// entries were deleted or replaced by any committed write, not only a prune's,
// and its copy holds the database's writer lock for the copy's whole duration
// (bolt.Compaction.Hold).
//
// The zero value is ready to use. free is debug.FreeOSMemory unless a test sets
// it, and copyDatabases is copyMetadataDatabases unless a test sets it.
type memoryReturner struct {
	free          func()
	copyDatabases func()

	mu      sync.Mutex
	running bool
	// again is set by a request made while a run goes, and copyAgain by one
	// of them that asks for the copy.
	again, copyAgain bool
}

// returnNow copies the databases that are due and returns the memory, on the
// calling goroutine.
func (r *memoryReturner) returnNow() {
	copyDatabases := r.copyDatabases
	if copyDatabases == nil {
		copyDatabases = copyMetadataDatabases
	}
	copyDatabases()
	r.freeNow("prune")
}

// freeNow returns the memory without copying the databases, on the calling
// goroutine. reason is what asked, for the log.
func (r *memoryReturner) freeNow(reason string) {
	free := r.free
	if free == nil {
		free = debug.FreeOSMemory
	}
	held := goMemoryHeld()
	started := time.Now()
	free()
	duration := time.Since(started)
	slog.Info("returned freed memory to the operating system", "reason", reason, "duration", duration,
		"heldBefore", held, "heldAfter", goMemoryHeld())
}

// goMemoryHeld is what the Go runtime has mapped and not returned to the
// operating system.
func goMemoryHeld() int64 {
	samples := [...]metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples[:])
	var v [len(samples)]int64
	for i, s := range samples {
		if s.Value.Kind() == metrics.KindUint64 {
			v[i] = int64(s.Value.Uint64())
		}
	}
	return v[0] - v[1]
}

// copyMetadataDatabases copies each metadata database that has let go of as many
// bytes of entries as it holds (bolt.CompactDue), and logs each copy: the time its
// writer lock was held, and copyBytes, the bytes the copy's objects take by the
// count's model, which estimates what the heap holds twice while the old version
// and the new one are both live.
func copyMetadataDatabases() {
	for _, c := range bolt.CompactDue() {
		slog.Info("prune copied a metadata database",
			"database", filepath.Base(c.Path),
			"entries", c.Entries,
			"buckets", c.Buckets,
			"freedBytes", c.Freed,
			"heldBytes", c.Held,
			"copyBytes", c.Bytes,
			"lockWait", c.Wait,
			"lockHeld", c.Hold)
	}
}

// returnLater copies the databases that are due and returns the memory on
// another goroutine, and never makes its caller wait. A request that comes
// while a return runs is answered by one more run after it, since the running
// one may have started before the work that asked; however many such requests
// come, that is one run.
func (r *memoryReturner) returnLater() {
	r.later(true)
}

// freeLater returns the memory without copying the databases, as returnLater
// returns it otherwise: on another goroutine, with the requests that come
// while a return runs answered by one more run. Its requests share returnLater's
// runs, and the one more run copies the databases if a request for it came.
func (r *memoryReturner) freeLater() {
	r.later(false)
}

// later returns the memory on another goroutine, copying the databases first
// if copyFirst.
func (r *memoryReturner) later(copyFirst bool) {
	r.mu.Lock()
	if r.running {
		r.again = true
		r.copyAgain = r.copyAgain || copyFirst
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()

	go func() {
		for {
			if copyFirst {
				r.returnNow()
			} else {
				r.freeNow("restores idle")
			}
			r.mu.Lock()
			if !r.again {
				r.running = false
				r.mu.Unlock()
				return
			}
			copyFirst = r.copyAgain
			r.again, r.copyAgain = false, false
			r.mu.Unlock()
		}
	}()
}
