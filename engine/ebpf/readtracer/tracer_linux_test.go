//go:build linux && (amd64 || arm64)

package readtracer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/engine/observer"
)

// testOverlay mounts an overlay whose lower directory holds files, each with
// its path as contents, and returns where.
func testOverlay(t *testing.T, files ...string) string {
	t.Helper()
	// An overlay can't keep its upper directory on another overlay.
	dir := t.TempDir()
	require.NoError(t, unix.Mount("tmpfs", dir, "tmpfs", 0, ""))
	t.Cleanup(func() { require.NoError(t, unix.Unmount(dir, unix.MNT_DETACH)) })
	lower, upper, work, merged := filepath.Join(dir, "lower"), filepath.Join(dir, "upper"), filepath.Join(dir, "work"), filepath.Join(dir, "merged")
	for _, d := range []string{lower, upper, work, merged} {
		require.NoError(t, os.Mkdir(d, 0o755))
	}
	for _, file := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(lower, file)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(lower, file), []byte(file), 0o644))
	}
	require.NoError(t, os.Symlink("a/read", filepath.Join(lower, "link")))
	require.NoError(t, unix.Mount("overlay", merged, "overlay", 0, fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lower, upper, work)))
	t.Cleanup(func() { require.NoError(t, unix.Unmount(merged, unix.MNT_DETACH)) })
	return merged
}

func TestReadTracer(t *testing.T) {
	if os.Getenv("DAGGER_TEST_EBPF") != "1" {
		t.Skip("set DAGGER_TEST_EBPF=1 on a privileged Linux runner")
	}
	tracer, err := Load()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tracer.Close()) })
	ctx := context.Background()

	t.Run("every way of reading", func(t *testing.T) {
		root := testOverlay(t, "a/read", "a/unread", "d/one", "d/two", "unread")
		other := testOverlay(t, "elsewhere")
		o, err := tracer.Observe(root)
		require.NoError(t, err)

		contents, err := os.ReadFile(filepath.Join(root, "link"))
		require.NoError(t, err)
		require.Equal(t, "a/read", string(contents))
		_, err = os.Lstat(filepath.Join(root, "a/missing"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(filepath.Join(root, "gone/deeper"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.ReadDir(filepath.Join(root, "d"))
		require.NoError(t, err)
		_, err = os.ReadDir(root)
		require.NoError(t, err)
		// Another overlay's reads are not this one's.
		_, err = os.ReadFile(filepath.Join(other, "elsewhere"))
		require.NoError(t, err)

		reads, err := o.Stop(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a", "a/missing", "a/read", "d", "gone", "link"}, reads.Looked)
		require.Equal(t, []string{".", "d"}, reads.Listed)
	})

	t.Run("a mount of a subdirectory", func(t *testing.T) {
		root := testOverlay(t, "sub/read", "sub/unread")
		bound := t.TempDir()
		require.NoError(t, unix.Mount(filepath.Join(root, "sub"), bound, "", unix.MS_BIND, ""))
		t.Cleanup(func() { require.NoError(t, unix.Unmount(bound, unix.MNT_DETACH)) })
		o, err := tracer.Observe(bound)
		require.NoError(t, err)
		_, err = os.ReadFile(filepath.Join(bound, "read"))
		require.NoError(t, err)
		reads, err := o.Stop(ctx)
		require.NoError(t, err)
		// Paths are from the filesystem's root.
		require.Equal(t, []string{"sub/read"}, reads.Looked)
	})

	t.Run("a renamed directory", func(t *testing.T) {
		root := testOverlay(t, "a/read")
		o, err := tracer.Observe(root)
		require.NoError(t, err)
		require.NoError(t, os.Mkdir(filepath.Join(root, "made"), 0o755))
		require.NoError(t, os.Rename(filepath.Join(root, "made"), filepath.Join(root, "moved")))
		_, err = o.Stop(ctx)
		require.ErrorIs(t, err, observer.ErrIncomplete)
		require.ErrorContains(t, err, "; kernel ", "the error names the kernel")
	})

	t.Run("more paths than are recorded", func(t *testing.T) {
		root := testOverlay(t)
		o, err := tracer.Observe(root)
		require.NoError(t, err)
		for i := range maxPaths + 1 {
			_, err = os.Lstat(filepath.Join(root, fmt.Sprint(i)))
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		_, err = o.Stop(ctx)
		require.ErrorIs(t, err, observer.ErrIncomplete)
		require.ErrorContains(t, err, "; kernel ", "the error names the kernel")
	})

	t.Run("not an overlay", func(t *testing.T) {
		_, err := tracer.Observe("/proc")
		require.ErrorContains(t, err, "not an overlay")
	})
}

func TestMissedSince(t *testing.T) {
	require.Empty(t, missedSince(map[string]uint64{"a": 4, "b": 0}, map[string]uint64{"a": 4, "b": 0}))
	require.Equal(t, "a 2, c 1", missedSince(
		map[string]uint64{"a": 4, "b": 7},
		map[string]uint64{"a": 6, "b": 7, "c": 1},
	))
}

func TestNotDrained(t *testing.T) {
	err := notDrained("/m", "")
	require.ErrorIs(t, err, observer.ErrIncomplete)
	require.Equal(t, "observation may have missed reads: events of /m didn't drain", err.Error())

	err = notDrained("/m", "a 2, c 1")
	require.ErrorIs(t, err, observer.ErrIncomplete)
	require.ErrorContains(t, err, "events of /m didn't drain")
	require.ErrorContains(t, err, "programs skipped events of the machine meanwhile: a 2, c 1")
}

func TestIncompleteNamesTheKernel(t *testing.T) {
	require.Equal(t, "kernel 6.12.121, preemption PREEMPT_DYNAMIC (the mode is set at boot) (from uname -v), preempt=full on its command line",
		describeKernel("6.12.121", "PREEMPT_DYNAMIC (the mode is set at boot)", "uname -v", "full"))
	kernel := describeKernel("6.12.121", "full", "/sys/kernel/debug/sched/preempt", "")
	require.Equal(t, "kernel 6.12.121, preemption full (from /sys/kernel/debug/sched/preempt)", kernel)

	// The kernel is described when the error is made, so a mode that changed
	// meanwhile is the mode the error names.
	described := kernel
	describe := func() string { return described }
	err := withKernel(notDrained("/m", "a 2"), describe)
	require.ErrorIs(t, err, observer.ErrIncomplete)
	require.Equal(t, "observation may have missed reads: events of /m didn't drain, and programs skipped events of the machine meanwhile: a 2; "+kernel, err.Error())
	described = "kernel 6.12.121, preemption none (from /sys/kernel/debug/sched/preempt)"
	err = withKernel(notDrained("/m", ""), describe)
	require.Equal(t, "observation may have missed reads: events of /m didn't drain; "+described, err.Error())

	// An error that isn't about missed reads is not about the kernel, and the
	// kernel is not read for it.
	asked := false
	require.Equal(t, context.Canceled, withKernel(context.Canceled, func() string { asked = true; return kernel }))
	require.False(t, asked)
}

func TestPreemption(t *testing.T) {
	require.Equal(t, "", preemptParam("console=ttyS0 quiet"))
	require.Equal(t, "full", preemptParam("console=ttyS0 preempt=full quiet\n"))
	require.Equal(t, "voluntary", preemptParam("preempt=none preempt=voluntary\n"))
	require.Equal(t, "", preemptParam("nopreempt=full"))

	require.Equal(t, "voluntary", preemptionInForce("none (voluntary) full\n"))
	require.Equal(t, "full", preemptionInForce("none voluntary (full)\n"))
	require.Equal(t, "", preemptionInForce("none voluntary full\n"))

	require.Equal(t, "unknown", preemptionOfBuild(""))
	require.Equal(t, "none or voluntary (no PREEMPT flag)", preemptionOfBuild("#1 SMP Debian 6.1.0-1 (2026-01-01)"))
	require.Equal(t, "PREEMPT", preemptionOfBuild("#1 SMP PREEMPT Fri Jan 1 00:00:00 UTC 2026"))
	require.Equal(t, "PREEMPT_RT", preemptionOfBuild("#1 SMP PREEMPT_RT Fri Jan 1 00:00:00 UTC 2026"))
	require.Equal(t, "PREEMPT_DYNAMIC (the mode is set at boot)", preemptionOfBuild("#1 SMP PREEMPT_DYNAMIC Debian 6.12.121-1 (2026-12-06)"))
}
