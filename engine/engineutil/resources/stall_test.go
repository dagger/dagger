package resources

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
}

// ReadCgroupStall reads the stall totals, the limit counters, the throttling
// counters and the reclaim counters of a cgroup's files, and its sizes.
func TestReadCgroupStall(t *testing.T) {
	cgroup := t.TempDir()
	writeFiles(t, cgroup, map[string]string{
		"memory.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=111\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=22\n",
		"cpu.pressure":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=333\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"io.pressure":     "some avg10=0.00 avg60=0.00 avg300=0.00 total=44\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=5\n",
		"memory.events":   "low 0\nhigh 6\nmax 7\noom 8\noom_kill 9\noom_group_kill 1\n",
		"cpu.stat":        "usage_usec 100\nuser_usec 60\nsystem_usec 40\nnr_periods 10\nnr_throttled 3\nthrottled_usec 12000\n",
		"memory.stat":     "anon 1000\nfile 1800\nfile_dirty 40\nfile_writeback 50\npgfault 900\npgmajfault 15\nworkingset_refault_file 66\npgscan_direct 77\npgsteal_direct 88\npgscan_kswapd 99\n",
		"memory.current":  "3000\n",
		"memory.max":      "8000\n",
	})

	counters, sizes, err := ReadCgroupStall(cgroup)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{
		StallMemSomeUS:          111,
		StallMemFullUS:          22,
		StallCPUSomeUS:          333,
		StallIOSomeUS:           44,
		StallIOFullUS:           5,
		StallMemHigh:            6,
		StallMemMax:             7,
		StallMemOOM:             8,
		StallMemOOMKill:         9,
		StallCPUThrottled:       3,
		StallCPUThrottledTimeUS: 12000,
		StallPgScanDirect:       77,
		StallPgStealDirect:      88,
		StallRefaultFile:        66,
		StallMajorFaults:        15,
	}, counters)
	require.Equal(t, map[string]int64{
		StallMemCurrentBytes: 3000,
		StallMemMaxBytes:     8000,
		StallAnonBytes:       1000,
		StallFileBytes:       1800,
		StallFileDirtyBytes:  40,
		StallFileWBBytes:     50,
	}, sizes)
}

// A file that is missing costs only its own readings: the others are
// returned, and the error names the file and why it could not be read. A
// memory.max of "max" is no limit, not an error.
func TestReadCgroupStallMissingFiles(t *testing.T) {
	cgroup := t.TempDir()
	writeFiles(t, cgroup, map[string]string{
		"memory.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=111\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=22\n",
		"memory.stat":     "anon 1000\nfile 1800\npgmajfault 15\n",
		"memory.max":      "max\n",
	})

	counters, sizes, err := ReadCgroupStall(cgroup)
	require.Equal(t, map[string]int64{
		StallMemSomeUS:   111,
		StallMemFullUS:   22,
		StallMajorFaults: 15,
	}, counters)
	require.Equal(t, map[string]int64{StallAnonBytes: 1000, StallFileBytes: 1800}, sizes)
	require.Error(t, err)
	for _, name := range []string{"cpu.pressure", "io.pressure", "memory.events", "cpu.stat", "memory.current"} {
		require.ErrorContains(t, err, name+": no such file or directory")
	}
	for _, name := range []string{"memory.pressure", "memory.stat", "memory.max"} {
		require.NotContains(t, err.Error(), name)
	}
}

// A cgroup that has no files at all gives no readings and one error for each
// file.
func TestReadCgroupStallNoFiles(t *testing.T) {
	counters, sizes, err := ReadCgroupStall(t.TempDir())
	require.Empty(t, counters)
	require.Empty(t, sizes)
	require.ErrorContains(t, err, "memory.pressure: no such file or directory")
	require.ErrorContains(t, err, "memory.max: no such file or directory")
}

// ReadHostPressure reads the totals of the host's cpu, io and memory pressure
// files, and an unreadable file costs only its own totals.
func TestReadHostPressure(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"cpu":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=10\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"memory": "some avg10=0.00 avg60=0.00 avg300=0.00 total=30\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=40\n",
	})

	counters, err := ReadHostPressure(dir)
	require.Equal(t, map[string]int64{
		StallCPUSomeUS: 10,
		StallMemSomeUS: 30,
		StallMemFullUS: 40,
	}, counters)
	require.EqualError(t, err, "io: no such file or directory")
}
