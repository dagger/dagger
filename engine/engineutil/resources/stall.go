package resources

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// What held a process up, from a cgroup's files and the host's: the totals of
// time that tasks stalled for CPU, I/O and memory, and the counters of the
// memory limit being reached, of CPU throttling and of reclaim. A reader
// takes what it can: a file that is missing or unreadable costs only its own
// readings, and the error that says why comes back beside the rest.

// Names of the counters that ReadCgroupStall and ReadHostPressure read. A
// name that ends in _us is in microseconds.
const (
	// Totals of the time that some or all tasks stalled.
	StallMemSomeUS = "mem_some_us"
	StallMemFullUS = "mem_full_us"
	StallCPUSomeUS = "cpu_some_us"
	StallIOSomeUS  = "io_some_us"
	StallIOFullUS  = "io_full_us"

	// How many times the memory limits were reached, from memory.events.
	StallMemHigh    = "mem_high"
	StallMemMax     = "mem_max"
	StallMemOOM     = "mem_oom"
	StallMemOOMKill = "mem_oom_kill"

	// CPU throttling, from cpu.stat: the periods in which the cgroup was
	// throttled, and the time it was.
	StallCPUThrottled       = "cpu_throttled"
	StallCPUThrottledTimeUS = "cpu_throttled_us"

	// From memory.stat: the pages that the cgroup's own tasks scanned and
	// reclaimed, rather than the kernel's reclaim thread, the pages of its
	// working set that were read again, and its major page faults.
	StallPgScanDirect  = "pgscan_direct"
	StallPgStealDirect = "pgsteal_direct"
	StallRefaultFile   = "workingset_refault_file"
	StallMajorFaults   = "pgmajfault"
)

// Names of the sizes that ReadCgroupStall reads, in bytes.
const (
	StallMemCurrentBytes = "mem_current_bytes"
	StallMemMaxBytes     = "mem_max_bytes"
	StallAnonBytes       = "anon_bytes"
	StallFileBytes       = "file_bytes"
	StallFileDirtyBytes  = "file_dirty_bytes"
	StallFileWBBytes     = "file_writeback_bytes"
)

// memory.stat's counters that ReadCgroupStall reads, by their names in the
// file, and its sizes.
var (
	stallMemoryStatCounters = map[string]string{
		"pgscan_direct":           StallPgScanDirect,
		"pgsteal_direct":          StallPgStealDirect,
		"workingset_refault_file": StallRefaultFile,
		"pgmajfault":              StallMajorFaults,
	}
	stallMemoryStatSizes = map[string]string{
		"anon":           StallAnonBytes,
		"file":           StallFileBytes,
		"file_dirty":     StallFileDirtyBytes,
		"file_writeback": StallFileWBBytes,
	}
	stallMemoryEvents = map[string]string{
		"high":     StallMemHigh,
		"max":      StallMemMax,
		"oom":      StallMemOOM,
		"oom_kill": StallMemOOMKill,
	}
)

// ReadCgroupStall reads a cgroup's stall readings. The counters only grow:
// they are totals since the cgroup was created, and what happened in a
// stretch of time is the difference between two readings of them. The sizes
// are the values now. The error lists every file that could not be read, and
// the counters and sizes it did read are returned with it.
func ReadCgroupStall(cgroupPath string) (counters, sizes map[string]int64, err error) {
	counters, sizes = map[string]int64{}, map[string]int64{}
	var failed []string
	read := func(name string) ([]byte, bool) {
		bs, err := os.ReadFile(filepath.Join(cgroupPath, name))
		if err != nil {
			failed = append(failed, name+": "+reason(err))
			return nil, false
		}
		return bs, true
	}

	if bs, ok := read("memory.pressure"); ok {
		p := parsePressure(bs)
		counters[StallMemSomeUS], counters[StallMemFullUS] = p.someTotal, p.fullTotal
	}
	if bs, ok := read("cpu.pressure"); ok {
		counters[StallCPUSomeUS] = parsePressure(bs).someTotal
	}
	if bs, ok := read("io.pressure"); ok {
		p := parsePressure(bs)
		counters[StallIOSomeUS], counters[StallIOFullUS] = p.someTotal, p.fullTotal
	}
	if bs, ok := read("memory.events"); ok {
		for key, value := range flatKeyValuesInt64(bs) {
			if name, ok := stallMemoryEvents[key]; ok {
				counters[name] = value
			}
		}
	}
	if bs, ok := read("cpu.stat"); ok {
		for key, value := range flatKeyValuesInt64(bs) {
			switch key {
			case "nr_throttled":
				counters[StallCPUThrottled] = value
			case "throttled_usec":
				counters[StallCPUThrottledTimeUS] = value
			}
		}
	}
	if bs, ok := read("memory.stat"); ok {
		for key, value := range flatKeyValuesInt64(bs) {
			if name, ok := stallMemoryStatCounters[key]; ok {
				counters[name] = value
			}
			if name, ok := stallMemoryStatSizes[key]; ok {
				sizes[name] = value
			}
		}
	}
	if bs, ok := read("memory.current"); ok {
		if value, err := singleValue(bs); err == nil {
			sizes[StallMemCurrentBytes] = value
		} else {
			failed = append(failed, "memory.current: "+err.Error())
		}
	}
	if bs, ok := read("memory.max"); ok {
		// "max" is no limit, and has no size
		if value, err := singleValue(bs); err == nil {
			sizes[StallMemMaxBytes] = value
		} else if strings.TrimSpace(string(bs)) != "max" {
			failed = append(failed, "memory.max: "+err.Error())
		}
	}
	return counters, sizes, joinFailures(failed)
}

// hostPressureFiles are the files of the host's pressure stall information,
// in a /proc/pressure directory, and the readings that each gives.
var hostPressureFiles = []struct {
	file       string
	some, full string
}{
	{"cpu", StallCPUSomeUS, ""},
	{"io", StallIOSomeUS, StallIOFullUS},
	{"memory", StallMemSomeUS, StallMemFullUS},
}

// ReadHostPressure reads the host's totals of stall time from the pressure
// directory of a /proc, such as "/proc/pressure". As with ReadCgroupStall, an
// error lists the files that could not be read and the totals of the others
// are returned with it.
func ReadHostPressure(pressureDir string) (counters map[string]int64, err error) {
	counters = map[string]int64{}
	var failed []string
	for _, f := range hostPressureFiles {
		bs, err := os.ReadFile(filepath.Join(pressureDir, f.file))
		if err != nil {
			failed = append(failed, f.file+": "+reason(err))
			continue
		}
		p := parsePressure(bs)
		counters[f.some] = p.someTotal
		if f.full != "" {
			counters[f.full] = p.fullTotal
		}
	}
	return counters, joinFailures(failed)
}

// reason is why a file could not be read, without the file's path.
func reason(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err.Error()
	}
	return err.Error()
}

func joinFailures(failed []string) error {
	if len(failed) == 0 {
		return nil
	}
	return errors.New(strings.Join(failed, "; "))
}
