package server

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLockOwnProgram(t *testing.T) {
	t.Parallel()

	t.Cleanup(func() { require.NoError(t, unix.Munlockall()) })
	locked, err := lockOwnProgram()
	// Without CAP_IPC_LOCK a process may lock only up to RLIMIT_MEMLOCK.
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOMEM) {
		t.Skipf("this test may not lock memory: %v", err)
	}
	require.NoError(t, err)

	exe, err := os.Readlink("/proc/self/exe")
	require.NoError(t, err)
	smaps, err := os.ReadFile("/proc/self/smaps")
	require.NoError(t, err)

	// What the kernel says of each mapping of the program: its size, what of it
	// is locked in memory, and whether it is locked at all.
	var (
		ofProgram            bool
		perms                string
		sizeKB, lockedInCode uint64
		seen                 []string
	)
	for line := range strings.Lines(string(smaps)) {
		fields := strings.Fields(line)
		switch {
		case !strings.HasSuffix(fields[0], ":"):
			ofProgram = len(fields) >= 6 && fields[len(fields)-1] == exe
			perms = fields[1]
		case !ofProgram:
		case fields[0] == "Size:":
			kb, err := strconv.ParseUint(fields[1], 10, 64)
			require.NoError(t, err)
			sizeKB += kb
		case fields[0] == "Locked:" && strings.Contains(perms, "x"):
			kb, err := strconv.ParseUint(fields[1], 10, 64)
			require.NoError(t, err)
			lockedInCode += kb
		case fields[0] == "VmFlags:":
			require.Truef(t, slices.Contains(fields[1:], "lo"), "the %s mapping is not locked: %s", perms, line)
			seen = append(seen, perms)
		}
	}
	require.Contains(t, seen, "r-xp", "the code")
	require.Contains(t, seen, "r--p", "the read-only data")
	require.Equal(t, sizeKB<<10, locked)
	require.NotZero(t, lockedInCode, "the code that is running is in memory, so it is locked there")
}
