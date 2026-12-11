package mac

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStopSharedMacDrainsAcrossOwners(t *testing.T) {
	ctx := t.Context()
	log := fakeStopLume(t)
	pool := sharedMacPool{dir: t.TempDir(), key: strings.Repeat("a", 64)}
	require.NoError(t, os.Chmod(pool.dir, 0700))
	vm := sharedMacVM{Name: lumeSharedPrefix + strings.Repeat("B", 26), Cloned: true, Ready: true}
	require.NoError(t, pool.write(vm))
	ref, err := pool.ref(vm.Name, "op-"+strings.Repeat("C", 26))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ref.lock.Close() })

	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan error, 1)
	go func() {
		_, err := stopSharedMac(wait, pool, vm.Name, false)
		stopped <- err
	}()
	require.Eventually(t, func() bool {
		current, err := pool.read()
		return err == nil && current.Draining
	}, 3*time.Second, 10*time.Millisecond)
	_, _, err = pool.acquire(ctx, nil, machine{}, "")
	require.ErrorIs(t, err, errSharedMacDraining)
	require.NoFileExists(t, log)

	cancel()
	require.ErrorIs(t, <-stopped, context.Canceled)
	require.NoError(t, ref.release(ctx, true))
	require.NoFileExists(t, pool.path())
	requireLumeStop(t, log, vm.Name)
}

func TestForceStopsActiveSharedMacByName(t *testing.T) {
	ctx := t.Context()
	log := fakeStopLume(t)
	pool := sharedMacPool{dir: t.TempDir(), key: strings.Repeat("a", 64)}
	require.NoError(t, os.Chmod(pool.dir, 0700))
	vm := sharedMacVM{Name: lumeSharedPrefix + strings.Repeat("B", 26), Cloned: true, Ready: true}
	require.NoError(t, pool.write(vm))
	ref, err := pool.ref(vm.Name, "op-"+strings.Repeat("C", 26))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ref.lock.Close() })

	found, err := stopSharedMac(ctx, pool, vm.Name, true)
	require.NoError(t, err)
	require.True(t, found)
	require.NoFileExists(t, pool.path())
	require.NoError(t, ref.release(ctx, false))
	requireLumeStop(t, log, vm.Name)
}

func TestDedicatedMacStopFencesRetainedOperations(t *testing.T) {
	ctx := t.Context()
	lease := newTestDedicatedLease(t)
	require.NoError(t, lease.ready(ctx))
	require.NoError(t, lease.idle())
	release, err := lease.admit(ctx)
	require.NoError(t, err)
	defer release()

	deleted := false
	dispose := func() error { deleted = true; return nil }
	done, err := lease.stop(ctx, false, dispose)
	require.NoError(t, err)
	require.False(t, done)
	require.False(t, deleted)
	_, err = lease.admit(ctx)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	release()
	done, err = lease.stop(ctx, false, dispose)
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, deleted)
	require.NoFileExists(t, lease.record)
}

func TestDedicatedMacForceCancelsBootBeforeDeletion(t *testing.T) {
	ctx := t.Context()
	lease := newTestDedicatedLease(t)
	boot, cancel := lease.watchBoot(ctx)
	defer cancel()
	deleted := false
	dispose := func() error { deleted = true; return nil }
	done, err := lease.stop(ctx, true, dispose)
	require.NoError(t, err)
	require.False(t, done)
	require.False(t, deleted)
	select {
	case <-boot.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the VM boot continued after force stop")
	}
	require.Equal(t, codes.Aborted, status.Code(lease.ready(ctx)))

	require.NoError(t, lease.idle())
	done, err = lease.stop(ctx, true, dispose)
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, deleted)
}

func TestDedicatedMacForcePreservesCapturedSnapshot(t *testing.T) {
	ctx := t.Context()
	lease := newTestDedicatedLease(t)
	require.NoError(t, lease.ready(ctx))
	require.NoError(t, lease.preserveSnapshot(ctx))

	done, err := lease.stop(ctx, true, func() error {
		t.Fatal("machine stop must preserve the captured snapshot")
		return nil
	})
	require.NoError(t, err)
	require.True(t, done)
	require.FileExists(t, lease.record)
}

func TestDedicatedMacForceStopsActiveOperation(t *testing.T) {
	ctx := t.Context()
	lease := newTestDedicatedLease(t)
	require.NoError(t, lease.ready(ctx))
	deleted := false
	done, err := lease.stop(ctx, true, func() error { deleted = true; return nil })
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, deleted)
	_, err = lease.admit(ctx)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestStopLocalMachineUsesOnlyCurrentLumeRecords(t *testing.T) {
	ctx := t.Context()
	log := fakeStopLume(t)
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	journal, err := openLumeAllocationJournal()
	require.NoError(t, err)
	allocation, err := journal.begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = allocation.close() })
	require.NoError(t, allocation.cloned())
	require.NoError(t, allocation.lease.ready(ctx))
	require.NoError(t, allocation.lease.idle())

	for _, name := range []string{"user@host", durableVMNamePrefix + strings.Repeat("X", 26), lumeAllocationPrefix + strings.Repeat("Y", 26)} {
		require.Equal(t, codes.NotFound, status.Code(stopLocalMachine(ctx, name, true)), name)
	}
	require.NoFileExists(t, log)
	require.NoError(t, stopLocalMachine(ctx, allocation.vm, false))
	require.NoFileExists(t, journal.path(allocation.vm))
	requireLumeStop(t, log, allocation.vm)
}

func TestDedicatedMacStopLeavesLiveLegacyRecord(t *testing.T) {
	ctx := t.Context()
	record := filepath.Join(t.TempDir(), "vm.lease")
	owner := flock.New(record)
	require.NoError(t, owner.Lock())
	t.Cleanup(func() { _ = owner.Close() })
	lease := dedicatedMacLease{record: record, owner: record}
	_, err := lease.stop(ctx, true, func() error {
		t.Fatal("stop must leave the legacy VM active")
		return nil
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.FileExists(t, record)
}

func newTestDedicatedLease(t *testing.T) *dedicatedMacLease {
	t.Helper()
	record := filepath.Join(t.TempDir(), "vm.lease")
	owner := flock.New(record)
	require.NoError(t, owner.Lock())
	lease := &dedicatedMacLease{record: record, owner: record}
	require.NoError(t, lease.withControl(t.Context(), lease.begin))
	t.Cleanup(func() { require.NoError(t, lease.idle()); require.NoError(t, owner.Close()) })
	return lease
}

func fakeStopLume(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(dir, "calls")
	t.Setenv("DAGGER_TEST_LUME_STOP_LOG", log)
	const script = `#!/bin/sh
case "$1" in
    ls) printf '[]' ;;
    stop|delete) printf '%s %s\n' "$1" "$2" >> "$DAGGER_TEST_LUME_STOP_LOG" ;;
    *) exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lume"), []byte(script), 0700))
	return log
}

func requireLumeStop(t *testing.T, log, name string) {
	t.Helper()
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, "stop "+name+"\ndelete "+name+"\n", string(calls))
}
