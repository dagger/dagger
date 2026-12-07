package mac

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const waiterDirectory = "mac-capacity-waiters-v1"

// Each blocked request holds one exclusive file lock. The kernel releases
// it on process exit. Reuse unlocked files so the count survives CLI crashes
// and disk use tracks peak concurrency.
func registerCapacityWaiter(ctx context.Context) (*flock.Flock, error) {
	dir, err := openPrivateMacDirectory(waiterDirectory)
	if err != nil {
		return nil, err
	}
	for slot := 0; ctx.Err() == nil; slot++ {
		lock := flock.New(filepath.Join(dir, strconv.Itoa(slot)), flock.SetPermissions(0600))
		held, err := lock.TryLock()
		if held {
			return lock, nil
		}
		_ = lock.Close()
		if err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

func countCapacityWaiters(dir string) (int32, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return -1, err
	}
	var waiting int32
	for _, file := range files {
		if _, err := strconv.ParseUint(file.Name(), 10, 32); err != nil || !file.Type().IsRegular() {
			continue
		}
		lock, free, err := observeLock(filepath.Join(dir, file.Name()))
		if err != nil {
			return -1, err
		}
		if free {
			_ = lock.Close()
		} else {
			waiting++
		}
	}
	return waiting, nil
}

func (p *Provider) Capacity(ctx context.Context, _ *MachineCapacityRequest) (*MachineCapacity, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	result := &MachineCapacity{Host: host, Limit: -1, ObservedRunning: -1, Waiting: -1}
	root, err := os.UserCacheDir()
	if err != nil {
		result.Warnings = append(result.Warnings, err.Error())
		return result, ctx.Err()
	}
	root = filepath.Join(root, "dagger")
	if result.Waiting, err = countCapacityWaiters(filepath.Join(root, waiterDirectory)); err != nil {
		result.Warnings = append(result.Warnings, "could not read Mac capacity waiters")
	}
	if supportsCuaHost() {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if raw, err := exec.CommandContext(probe, "/usr/sbin/sysctl", "-n", "kern.hv_support").Output(); err == nil && strings.TrimSpace(string(raw)) == "1" {
			result.Limit = 2
		}
		result.ObservedRunning, result.Warnings = observeRunningMacs(probe, filepath.Join(root, cuaStateDirectory), result.Warnings)
	}
	return result, ctx.Err()
}

// Read both the managed runtime's VM store and the user's configured store.
// Names shared between views count once. Other hypervisors may own more slots.
func observeRunningMacs(ctx context.Context, stateDir string, warnings []string) (int32, []string) {
	running := make(map[string]struct{})
	observed := false
	query := func(bin string, env []string) {
		cmd := exec.CommandContext(ctx, bin, "ls", "--format", "json")
		cmd.Env = append(os.Environ(), env...)
		cmd.Env = append(cmd.Env, "LUME_TELEMETRY_ENABLED=false")
		data, err := cmd.Output()
		var guests []vmState
		if err != nil || json.Unmarshal(data, &guests) != nil {
			warnings = append(warnings, "could not read running guests from a Mac VM store")
			return
		}
		observed = true
		for _, vm := range guests {
			if vm.activeMac() {
				running[vm.Name] = struct{}{}
			}
		}
	}
	// The pinned runtime installs its CLI and isolated storage configuration
	// together. Never start or install a runtime to answer a capacity query.
	bundled := filepath.Join(stateDir, "home", "runtimes", "lume", "0.7.0", "lume")
	_, statErr := os.Stat(bundled)
	if statErr == nil {
		query(bundled, []string{
			"LUME_HOME=" + filepath.Join(stateDir, "lume"),
			"XDG_CONFIG_HOME=" + filepath.Join(stateDir, "home", "vmm", "lume", "xdg"),
		})
	} else if !errors.Is(statErr, os.ErrNotExist) {
		warnings = append(warnings, "could not inspect the managed Mac VM store")
	}
	if binary, err := exec.LookPath("lume"); err == nil {
		query(binary, nil)
	} else if statErr == nil {
		query(bundled, nil)
	}
	if !observed {
		return -1, warnings
	}
	return int32(len(running)), warnings
}
