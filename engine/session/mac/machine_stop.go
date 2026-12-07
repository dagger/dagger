package mac

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const machineStopPoll = 100 * time.Millisecond

func stopLocalMachine(ctx context.Context, name string, force bool) (rerr error) {
	defer sanitizeMacVMError(&rerr)
	sharedID, shared := strings.CutPrefix(name, lumeSharedPrefix)
	lumeID, lume := strings.CutPrefix(name, lumeAllocationPrefix)
	cuaID, cua := strings.CutPrefix(name, cuaGuestPrefix)
	if shared {
		lumeID, cuaID = sharedID, sharedID
	}
	lume = (shared || lume) && affinityID.MatchString(lumeID)
	cua = (shared || cua) && cuaID == strings.ToLower(cuaID) && affinityID.MatchString(strings.ToUpper(cuaID))
	if !lume && !cua {
		return status.Errorf(codes.NotFound, "%q is not a Dagger-managed Mac VM name", name)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	root := filepath.Join(cache, "dagger")
	if cua {
		dir := filepath.Join(root, cuaStateDirectory)
		if present, err := privateMachineDirectory(dir); err != nil {
			return err
		} else if present {
			fleet := &cuaMachines{dir: dir, host: newCuaBootstrap(dir)}
			defer fleet.host.Close()
			if shared {
				found, err := stopSharedMac(ctx, sharedMacPool{dir: filepath.Join(dir, "shared"), cua: fleet}, name, force)
				if found || err != nil {
					return err
				}
			} else {
				record := filepath.Join(dir, name+".lease")
				lease := dedicatedMacLease{record: record, owner: record}
				found, err := stopDedicatedMac(ctx, lease, force, func() error { return fleet.disposeShared(ctx, name) })
				if found || err != nil {
					return err
				}
			}
		}
	}
	if lume {
		key, err := lumeStoreKey()
		if err != nil {
			return fmt.Errorf("find the Lume installation that owns %q: %w", name, err)
		}
		if shared {
			pool := sharedMacPool{dir: filepath.Join(root, lumeSharedStore, key)}
			found, err := stopSharedMac(ctx, pool, name, force)
			if found || err != nil {
				return err
			}
		} else {
			dir := filepath.Join(root, "mac-allocations-v1", key)
			if present, err := privateMachineDirectory(dir); err != nil {
				return err
			} else if present {
				journal := lumeAllocationJournal(dir)
				lease := dedicatedMacLease{record: journal.path(name), owner: journal.lock(name).Path()}
				found, err := stopDedicatedMac(ctx, lease, force, func() error {
					info, err := os.Stat(lease.record)
					if err != nil {
						return err
					}
					if info.Size() == 0 && time.Since(info.ModTime()) < unsettledLumeCloneAge {
						return status.Error(codes.FailedPrecondition, "this Lume VM clone is still settling. Stop it again after the clone settles")
					}
					return (&guest{vm: name}).dispose(ctx)
				})
				if found || err != nil {
					return err
				}
			}
		}
	}
	return status.Errorf(codes.NotFound, "no Dagger-managed Mac VM named %q on this host", name)
}

func privateMachineDirectory(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, ok := defaultMacOwner(info)
	if !ok || owner != os.Geteuid() || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return false, fmt.Errorf("use a private user-owned Mac VM directory: %s", dir)
	}
	return true, nil
}

func stopDedicatedMac(ctx context.Context, lease dedicatedMacLease, force bool, dispose func() error) (bool, error) {
	found, err := fileExists(lease.record)
	if !found || err != nil {
		return false, err
	}
	return true, waitForMachineStop(ctx, func() (bool, error) { return lease.stop(ctx, force, dispose) })
}

func stopSharedMac(ctx context.Context, pool sharedMacPool, name string, force bool) (bool, error) {
	if present, err := privateMachineDirectory(pool.dir); !present || err != nil {
		return false, err
	}
	entries, err := os.ReadDir(pool.dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !sharedKeyPattern.MatchString(key) {
			continue
		}
		pool.key = key
		vm, err := pool.read()
		if err == nil && vm.Name == name {
			return true, waitForMachineStop(ctx, func() (bool, error) { return pool.stop(ctx, name, force) })
		}
	}
	return false, ctx.Err()
}

func (pool sharedMacPool) stop(ctx context.Context, name string, force bool) (_ bool, rerr error) {
	lock := pool.lock()
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return false, err
	}
	vm, err := pool.read()
	if errors.Is(err, fs.ErrNotExist) || err == nil && vm.Name != name {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// A Lume clone can outlive the CLI that launched it. Preserve its
	// original journal timestamp until it is safe to dispose of the VM.
	if pool.cua == nil && !vm.Cloned {
		info, err := os.Stat(pool.path())
		if err != nil {
			return false, err
		}
		if time.Since(info.ModTime()) < unsettledLumeCloneAge {
			return false, status.Error(codes.FailedPrecondition, "this Lume VM clone is still settling. Stop it again after the clone settles")
		}
	}
	if err := pool.drain(vm); err != nil {
		return false, err
	}
	vm.Draining = true
	if !force {
		_, active, err := pool.scanReferences(&vm, filepath.Join(pool.dir, vm.Name))
		if err != nil || active != 0 {
			return false, err
		}
	}
	return true, pool.dispose(ctx, vm)
}

func waitForMachineStop(ctx context.Context, stop func() (bool, error)) error {
	for ctx.Err() == nil {
		done, err := stop()
		if done || err != nil {
			return err
		}
		if err := waitMacRetry(ctx, machineStopPoll); err != nil {
			return err
		}
	}
	return ctx.Err()
}
