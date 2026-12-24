package server

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/engine/slog"
)

// holdEngineProgram keeps the engine's program in memory: its code, its
// read-only data, which holds Go's stack tables and type descriptions, and its
// initialized data. A page is held from when it is first used, so the engine
// holds no more of its program than it has run or read.
//
// A machine without swap that runs out of memory makes room by dropping pages
// of files, the engine's program among them, and reads them back as soon as
// they are used again. Dropping them counts as progress, so this can go on for
// minutes, with the engine and its execs standing still, before the kernel's
// out-of-memory killer runs. With the engine's program held, the engine keeps
// running and the killer ends a process sooner.
//
// An engine that may not lock memory runs as it would without this.
func holdEngineProgram() {
	mapped, err := lockOwnProgram()
	if err != nil {
		slog.Warn("cannot hold the engine's program in memory, so the engine can stall when the machine runs out of memory", "error", err)
		return
	}
	slog.Info("holding the engine's program in memory", "mappedBytes", mapped)
}

// lockOwnProgram locks every mapping of this process's executable as its pages
// are first used, and returns how many bytes it locked.
func lockOwnProgram() (locked uint64, _ error) {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return 0, fmt.Errorf("find the engine's program: %w", err)
	}
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return 0, fmt.Errorf("read the engine's mappings: %w", err)
	}
	for line := range strings.Lines(string(maps)) {
		// A line is "start-end perms offset device inode path".
		line = strings.TrimSuffix(line, "\n")
		if !strings.HasSuffix(line, " "+exe) {
			continue
		}
		addresses, _, _ := strings.Cut(line, " ")
		from, to, _ := strings.Cut(addresses, "-")
		start, err := strconv.ParseUint(from, 16, 64)
		if err != nil {
			return locked, fmt.Errorf("read the engine's mappings: %q: %w", line, err)
		}
		end, err := strconv.ParseUint(to, 16, 64)
		if err != nil {
			return locked, fmt.Errorf("read the engine's mappings: %q: %w", line, err)
		}
		if _, _, errno := unix.Syscall(unix.SYS_MLOCK2, uintptr(start), uintptr(end-start), unix.MLOCK_ONFAULT); errno != 0 {
			return locked, fmt.Errorf("lock %d bytes of %s: %w", end-start, exe, errno)
		}
		locked += end - start
	}
	if locked == 0 {
		return 0, fmt.Errorf("no mapping of %s", exe)
	}
	return locked, nil
}
