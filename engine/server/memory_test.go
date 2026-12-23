package server

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/config"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
)

const gib = int64(1 << 30)

// memoryTree writes a synthetic /proc and cgroup mount under one directory
// and returns the two roots. Each key of files is a path under the directory.
func memoryTree(t *testing.T, files map[string]string) (procRoot, cgroupRoot string) {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return filepath.Join(root, "proc"), filepath.Join(root, "sys/fs/cgroup")
}

func meminfo(totalKiB int64) string {
	return "MemTotal:       " + strconv.FormatInt(totalKiB, 10) + " kB\nMemFree:         1000 kB\n"
}

func TestEngineMemoryAt(t *testing.T) {
	t.Parallel()

	totalKiB := 16 * gib / 1024

	t.Run("the container's limit sits above the engine's own cgroup", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                    meminfo(totalKiB),
			"proc/self/cgroup":                "0::/engine\n",
			"sys/fs/cgroup/engine/memory.max": "max\n",
			"sys/fs/cgroup/memory.max":        "8589934592\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 8*gib, info.bytes)
		require.Equal(t, "cgroup v2 memory.max of /", info.source)
	})

	t.Run("the lowest limit on the way up wins", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                      meminfo(totalKiB),
			"proc/self/cgroup":                  "0::/a/engine\n",
			"sys/fs/cgroup/a/engine/memory.max": "6442450944\n",
			"sys/fs/cgroup/a/memory.max":        "4294967296\n",
			"sys/fs/cgroup/memory.max":          "8589934592\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 4*gib, info.bytes)
		require.Equal(t, "cgroup v2 memory.max of /a", info.source)
	})

	t.Run("of equal limits the outer cgroup's is the engine's", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                    meminfo(totalKiB),
			"proc/self/cgroup":                "0::/engine\n",
			"sys/fs/cgroup/engine/memory.max": "4294967296\n",
			"sys/fs/cgroup/memory.max":        "4294967296\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, "cgroup v2 memory.max of /", info.source)
		require.Equal(t, memoryCgroupV2, info.kind)
		require.Equal(t, filepath.Clean(cg), info.cgroupDir)
	})

	t.Run("a leaf with no limit file lets an ancestor's limit stand", func(t *testing.T) {
		t.Parallel()
		// The parent's controller is not enabled for its children, so the
		// engine's own cgroup has no memory.max, while the parent's holds.
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                    meminfo(totalKiB),
			"proc/self/cgroup":                "0::/parent/engine\n",
			"sys/fs/cgroup/parent/memory.max": "4294967296\n",
			"sys/fs/cgroup/memory.max":        "max\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 4*gib, info.bytes)
		require.Equal(t, "cgroup v2 memory.max of /parent", info.source)
	})

	t.Run("a path outside the cgroup namespace is not read as one inside it", func(t *testing.T) {
		t.Parallel()
		// /../sibling would clean to /sibling, which is another cgroup.
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                     meminfo(totalKiB),
			"proc/self/cgroup":                 "0::/../sibling\n",
			"sys/fs/cgroup/sibling/memory.max": "1073741824\n",
			"sys/fs/cgroup/memory.max":         "2147483648\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 16*gib, info.bytes)
		require.Equal(t, "MemTotal", info.source)
	})

	t.Run("max at every level is MemTotal", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":                    meminfo(totalKiB),
			"proc/self/cgroup":                "0::/engine\n",
			"sys/fs/cgroup/engine/memory.max": "max\n",
			"sys/fs/cgroup/memory.max":        "max\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 16*gib, info.bytes)
		require.Equal(t, "MemTotal", info.source)
	})

	t.Run("a limit above MemTotal is MemTotal", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":             meminfo(totalKiB),
			"proc/self/cgroup":         "0::/\n",
			"sys/fs/cgroup/memory.max": "68719476736\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 16*gib, info.bytes)
		require.Equal(t, "MemTotal", info.source)
	})

	t.Run("cgroup v1", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":     meminfo(totalKiB),
			"proc/self/cgroup": "12:cpu,cpuacct:/docker/abc\n4:memory:/docker/abc\n1:name=systemd:/docker/abc\n",
			"sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes": "2147483648\n",
			"sys/fs/cgroup/memory/docker/memory.limit_in_bytes":     "9223372036854771712\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes":            "9223372036854771712\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 2*gib, info.bytes)
		require.Equal(t, "cgroup v1 memory.limit_in_bytes of /docker/abc", info.source)
	})

	t.Run("cgroup v1 without a limit is MemTotal", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo":     meminfo(totalKiB),
			"proc/self/cgroup": "4:memory:/\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes": "9223372036854771712\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 16*gib, info.bytes)
		require.Equal(t, "MemTotal", info.source)
	})

	t.Run("an unreadable cgroup leaves MemTotal", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo": meminfo(totalKiB),
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 16*gib, info.bytes)
		require.Equal(t, "MemTotal", info.source)
	})

	t.Run("an unreadable MemTotal leaves the cgroup's limit", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/self/cgroup":         "0::/\n",
			"sys/fs/cgroup/memory.max": "4294967296\n",
		})
		info, err := engineMemoryAt(proc, cg)
		require.NoError(t, err)
		require.Equal(t, 4*gib, info.bytes)
	})

	t.Run("nothing readable is an error", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{"proc/unrelated": ""})
		_, err := engineMemoryAt(proc, cg)
		require.ErrorContains(t, err, "MemTotal")
	})

	t.Run("a malformed MemTotal is an error", func(t *testing.T) {
		t.Parallel()
		proc, cg := memoryTree(t, map[string]string{
			"proc/meminfo": "MemTotal: lots kB\n",
		})
		_, err := engineMemoryAt(proc, cg)
		require.ErrorContains(t, err, "invalid value")
	})
}

func TestGoMemoryLimitFor(t *testing.T) {
	t.Parallel()

	limit, reason := goMemoryLimitFor(8*gib, "", math.MaxInt64)
	require.Equal(t, percentOf(8*gib, 90), limit)
	require.Equal(t, int64(7730941132), limit)
	require.Empty(t, reason)

	limit, reason = goMemoryLimitFor(8*gib, "4GiB", math.MaxInt64)
	require.Zero(t, limit)
	require.Contains(t, reason, "GOMEMLIMIT")

	// GOMEMLIMIT=off is not distinguishable from no limit by the runtime's
	// own value, so the variable's presence is what an operator's setting is.
	limit, reason = goMemoryLimitFor(8*gib, "off", math.MaxInt64)
	require.Zero(t, limit)
	require.Contains(t, reason, "GOMEMLIMIT")

	limit, reason = goMemoryLimitFor(8*gib, "", 4*gib)
	require.Zero(t, limit)
	require.Contains(t, reason, "already set")

	limit, reason = goMemoryLimitFor(0, "", math.MaxInt64)
	require.Zero(t, limit)
	require.Contains(t, reason, "unknown")
}

func TestPercentOf(t *testing.T) {
	t.Parallel()

	require.Equal(t, 2*gib, percentOf(8*gib, 25))
	require.Equal(t, int64(0), percentOf(0, 25))
	require.Equal(t, int64(0), percentOf(3, 25))
	require.Equal(t, int64(1), percentOf(4, 25))
	// No overflow where n*pct would overflow.
	require.Equal(t, int64(8301034833169298226), percentOf(math.MaxInt64, 90))
}

func TestResolveDagqlCacheGCConfigFromEngineMemory(t *testing.T) {
	t.Parallel()

	const (
		fixedMaximum = int64(4) << 30
		fixedTarget  = int64(3) << 30
	)

	// With neither limit set, they are shares of the engine's memory.
	enabled, maximum, target, err := resolveDagqlCacheGCConfig(config.GCConfig{}, bkconfig.GCConfig{}, 8*gib)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Equal(t, 2*gib, maximum)
	require.Equal(t, percentOf(8*gib, 20), target)
	require.Less(t, target, maximum)

	// With both set, they are exact, whatever the engine's memory.
	_, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{MaxEstimatedBytes: 1000, TargetEstimatedBytes: 700},
	}, bkconfig.GCConfig{}, 8*gib)
	require.NoError(t, err)
	require.Equal(t, int64(1000), maximum)
	require.Equal(t, int64(700), target)

	// With one set, the other is the fixed default as it is without a memory
	// to go by, so what is valid without one stays valid and means the same.
	// Both of these configurations are valid on an engine of any memory.
	_, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{MaxEstimatedBytes: fixedMaximum},
	}, bkconfig.GCConfig{}, 32*gib)
	require.NoError(t, err)
	require.Equal(t, fixedMaximum, maximum)
	require.Equal(t, fixedTarget, target)

	_, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{TargetEstimatedBytes: fixedTarget},
	}, bkconfig.GCConfig{}, 8*gib)
	require.NoError(t, err)
	require.Equal(t, fixedMaximum, maximum)
	require.Equal(t, fixedTarget, target)

	// A pair that is invalid without a memory to go by is invalid with one: a
	// maximum set at or under the fixed target, or a target at or over the
	// fixed maximum, or an explicit pair that is not ordered.
	for name, cfg := range map[string]config.DagqlCacheGCConfig{
		"maximum under the fixed target": {MaxEstimatedBytes: fixedTarget - 1},
		"target over the fixed maximum":  {TargetEstimatedBytes: fixedMaximum},
		"explicit pair out of order":     {MaxEstimatedBytes: 1000, TargetEstimatedBytes: 2000},
		"explicit pair equal":            {MaxEstimatedBytes: 1000, TargetEstimatedBytes: 1000},
	} {
		_, _, _, err = resolveDagqlCacheGCConfig(config.GCConfig{DagqlCache: cfg}, bkconfig.GCConfig{}, 8*gib)
		require.ErrorContains(t, err, "targetEstimatedBytes must be positive and lower", name)
		_, _, _, err = resolveDagqlCacheGCConfig(config.GCConfig{DagqlCache: cfg}, bkconfig.GCConfig{}, 0)
		require.ErrorContains(t, err, "targetEstimatedBytes must be positive and lower", name)
	}

	// An engine whose memory could not be read keeps the fixed limits.
	_, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{}, bkconfig.GCConfig{}, 0)
	require.NoError(t, err)
	require.Equal(t, fixedMaximum, maximum)
	require.Equal(t, fixedTarget, target)
}
