package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const lumeAllocationPrefix = "dagger-lease-"

// An interrupted clone can outlive its CLI briefly. Reap completed clones
// immediately, but leave an incomplete claim until the clone has had time to
// settle. Its journal remains visible to the next allocation.
const unsettledLumeCloneAge = 5 * time.Minute
const clonedLumeAllocation = "cloned\n"

type lumeAllocationJournal string

type lumeAllocation struct {
	journal lumeAllocationJournal
	vm      string
	lock    *flock.Flock
	lease   *dedicatedMacLease
}

func openLumeAllocationJournal() (lumeAllocationJournal, error) {
	dir, err := openLumeStoreDirectory("mac-allocations-v1")
	return lumeAllocationJournal(dir), err
}

func openLumeStoreDirectory(kind string) (string, error) {
	key, err := lumeStoreKey()
	if err != nil {
		return "", err
	}
	return openPrivateMacDirectory(filepath.Join(kind, key))
}

func lumeStoreKey() (string, error) {
	bin, err := exec.LookPath("lume")
	if err != nil {
		return "", err
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return "", err
	}
	// Keep a local Lume installation separate from remote CLI wrappers.
	key := sha256.Sum256([]byte(bin))
	return fmt.Sprintf("%x", key), nil
}

func (j lumeAllocationJournal) path(vm string) string {
	return filepath.Join(string(j), vm+".lease")
}

func (j lumeAllocationJournal) lock(vm string) *flock.Flock {
	// Lock paths stay on disk to keep their inodes stable across processes.
	key := sha256.Sum256([]byte(vm))
	return flock.New(filepath.Join(string(j), fmt.Sprintf("allocation-%02x.lock", key[0])))
}

func (j lumeAllocationJournal) begin(ctx context.Context) (*lumeAllocation, error) {
	for range 256 {
		vm := lumeAllocationPrefix + rand.Text()
		lock := j.lock(vm)
		ok, err := lock.TryLock()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		exists, err := vmExists(ctx, vm)
		if err != nil {
			return nil, errors.Join(err, lock.Close())
		}
		if exists {
			_ = lock.Close()
			continue
		}
		lease := &dedicatedMacLease{record: j.path(vm), owner: lock.Path()}
		err = lease.withControl(ctx, func() error {
			file, err := os.OpenFile(j.path(vm), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			if err := errors.Join(file.Sync(), file.Close()); err != nil {
				return errors.Join(err, lease.remove())
			}
			if err := lease.begin(); err != nil {
				return errors.Join(err, lease.remove())
			}
			return nil
		})
		if errors.Is(err, fs.ErrExist) {
			_ = lock.Close()
			continue
		}
		if err != nil {
			return nil, errors.Join(err, lock.Close())
		}
		return &lumeAllocation{journal: j, vm: vm, lock: lock, lease: lease}, nil
	}
	return nil, errors.New("cannot reserve a unique Lume allocation record")
}

func (a *lumeAllocation) cloned() error {
	return os.WriteFile(a.journal.path(a.vm), []byte(clonedLumeAllocation), 0600)
}

func (a *lumeAllocation) close() error {
	return errors.Join(a.lease.idle(), a.lock.Close())
}

func (j lumeAllocationJournal) reap(ctx context.Context) {
	entries, err := os.ReadDir(string(j))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		vm, record := strings.CutSuffix(entry.Name(), ".lease")
		id, owned := strings.CutPrefix(vm, lumeAllocationPrefix)
		if !record || !owned || !affinityID.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		j.reapVM(ctx, vm)
	}
}

func (j lumeAllocationJournal) reapVM(ctx context.Context, vm string) {
	lock := j.lock(vm)
	if ok, err := lock.TryLock(); err != nil || !ok {
		return
	}
	defer lock.Close()
	info, err := os.Stat(j.path(vm))
	if err != nil {
		return
	}
	if info.Size() == 0 {
		if time.Since(info.ModTime()) < unsettledLumeCloneAge {
			return
		}
	} else {
		if info.Size() != int64(len(clonedLumeAllocation)) {
			return
		}
		state, err := os.ReadFile(j.path(vm))
		if err != nil || string(state) != clonedLumeAllocation {
			return
		}
	}
	lease := dedicatedMacLease{record: j.path(vm), owner: lock.Path()}
	_ = lease.dispose(ctx, func() error { return (&guest{vm: vm}).dispose(ctx) })
}
