package mac

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/trace"
)

const inventoryTestTrace = "1234567890abcdef1234567890abcdef"

func writeInventoryTestTrace(t *testing.T, path string) {
	t.Helper()
	id, err := trace.TraceIDFromHex(inventoryTestTrace)
	if err != nil {
		t.Fatal(err)
	}
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: id}))
	recordOwnerTrace(ctx, path)
}

func TestSharedMacInventory(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("a", 64)
	pool := sharedMacPool{dir: dir, key: key, cua: &cuaMachines{}}
	name := lumeSharedPrefix + strings.Repeat("b", 26)
	now := time.Now()
	until := now.Add(time.Minute)
	vm := sharedMacVM{Name: name, Ready: true, IdleUntil: until}
	if err := pool.write(vm); err != nil {
		t.Fatal(err)
	}
	assertStatus := func(consistent bool, state string, count int) {
		t.Helper()
		row, err := sharedAllocation(pool, "cua", consistent, now)
		if err != nil {
			t.Fatal(err)
		}
		if row.Name != name || row.Mode != "shared" || row.State != state {
			t.Fatalf("unexpected shared allocation %+v", row)
		}
		if count < 0 {
			if row.ActiveOperations != nil {
				t.Fatalf("unexpected operation count %d", *row.ActiveOperations)
			}
		} else if row.ActiveOperations == nil || *row.ActiveOperations != count {
			t.Fatalf("expected operation count %d, got %+v", count, row)
		}
		if state == "active" && (len(row.TraceIDs) != 1 || row.TraceIDs[0] != inventoryTestTrace) {
			t.Fatalf("expected a trace ID for live work, got %v", row.TraceIDs)
		}
		if state == "stale" && len(row.TraceIDs) != 0 {
			t.Fatalf("stale reference supplied an owner: %v", row.TraceIDs)
		}
		if state == "idle-grace" && (row.IdleUntil == nil || !row.IdleUntil.Equal(until)) {
			t.Fatalf("unexpected idle deadline %+v", row.IdleUntil)
		}
	}
	assertStatus(false, "unknown", -1)
	assertStatus(true, "idle-grace", 0)
	op, err := pool.ref(name, "op-"+strings.Repeat("C", 26))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = op.lock.Close() })
	writeInventoryTestTrace(t, op.path)
	assertStatus(true, "active", 1)
	if err := op.lock.Close(); err != nil {
		t.Fatal(err)
	}
	assertStatus(true, "stale", 0)
	if _, err := os.Stat(op.path); err != nil {
		t.Fatalf("inventory changed an operation record: %v", err)
	}
	vm.Draining = true
	if err := pool.write(vm); err != nil {
		t.Fatal(err)
	}
	assertStatus(true, "draining", 0)
}

func TestDedicatedMacInventory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := cuaGuestPrefix + strings.Repeat("a", 26)
	path := filepath.Join(dir, name+".lease")
	lock := flock.New(path)
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatalf("lock fixture: %v", err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	writeInventoryTestTrace(t, path)
	var inventory AllocationInventory
	inventory.dedicated(dir, "cua")
	if len(inventory.Warnings) != 0 || len(inventory.Allocations) != 1 || inventory.Allocations[0].State != "locked" {
		t.Fatalf("unexpected locked allocation %+v", inventory)
	}
	if row := inventory.Allocations[0]; len(row.TraceIDs) != 1 || row.TraceIDs[0] != inventoryTestTrace {
		t.Fatalf("unexpected dedicated owner: %v", row.TraceIDs)
	}
	if err := os.WriteFile(path+dedicatedMacDraining, nil, 0600); err != nil {
		t.Fatal(err)
	}
	inventory = AllocationInventory{}
	inventory.dedicated(dir, "cua")
	if len(inventory.Warnings) != 0 || len(inventory.Allocations) != 1 || inventory.Allocations[0].State != "draining" {
		t.Fatalf("unexpected draining allocation %+v", inventory)
	}
	if err := os.Remove(path + dedicatedMacDraining); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	inventory = AllocationInventory{}
	inventory.dedicated(dir, "cua")
	if len(inventory.Warnings) != 0 || len(inventory.Allocations) != 1 || inventory.Allocations[0].State != "stale" {
		t.Fatalf("unexpected stale allocation %+v", inventory)
	}
	missing := filepath.Join(dir, "missing.lock")
	if _, _, err := observeLock(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe missing lock: %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe created lock: %v", err)
	}
}

func TestSSHMacInventory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the remote inventory script uses macOS lockf")
	}
	dir := t.TempDir()
	pool := filepath.Join(dir, "reservation")
	query := func(expected, mode string, count int) {
		t.Helper()
		raw, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", inspectSSHReservation, "inspect-reservation", pool).Output()
		if err != nil {
			t.Fatal(err)
		}
		row := sshAllocation("ssh://operator:private@127.0.0.1:22/?private")
		if err := parseSSHAllocation(&row, string(raw)); err != nil {
			t.Fatal(err)
		}
		if mode == "shared" && (len(row.TraceIDs) != 1 || row.TraceIDs[0] != inventoryTestTrace) {
			t.Fatalf("unexpected reservation owner: %v", row.TraceIDs)
		}
		if row.Name != "operator@127.0.0.1:22" || row.State != expected || row.Mode != mode {
			t.Fatalf("unexpected SSH allocation %+v", row)
		}
		if count < 0 {
			if row.ActiveOperations != nil {
				t.Fatalf("unexpected operation count %d", *row.ActiveOperations)
			}
		} else if row.ActiveOperations == nil || *row.ActiveOperations != count {
			t.Fatalf("expected operation count %d, got %+v", count, row)
		}
	}
	query("unreserved", "unknown", 0)
	if _, err := os.Stat(pool); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("inspection created a pool: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(pool, "lease", "active"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pool, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("lock", "")
	query("quarantined", "unknown", -1)
	write("lease/ready", "")
	write("lease/active/test", "")
	write("lease/sharing", "\n")
	query("active", "exclusive", 1)
	write("lease/sharing", "test\n")
	write("lease/active/test", inventoryTestTrace+"\n")
	write("lease/active/second", "00000000000000000000000000000000\n")
	query("active", "shared", 2)
	write("lease/draining", "")
	query("draining", "shared", 2)

	lock := flock.New(filepath.Join(pool, "lock"))
	if ok, err := lock.TryLock(); err != nil || !ok {
		t.Fatalf("lock fixture: %v", err)
	}
	defer lock.Close()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", inspectSSHReservation, "inspect-reservation", pool)
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != sshPoolBusy {
		t.Fatalf("expected busy read while reservation lock is held, got %v", err)
	}
}
