package mac

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The lease record still belongs to one provider for the lifetime of the VM.
// Separate activity locks let retained affinities be idle while they own it.
// A control lock serializes admission, fencing, and disposal across clients.
type dedicatedMacLease struct {
	record          string
	owner           string
	initialActivity *flock.Flock
}

const (
	dedicatedMacBooting  = "booting\n"
	dedicatedMacDraining = ".draining"
	dedicatedMacSnapshot = "snapshot\n"
)

func (g *guest) dedicatedLease() *dedicatedMacLease {
	if g == nil {
		return nil
	}
	if g.cuaAllocation != nil {
		return g.cuaAllocation.lease
	}
	if g.lumeAllocation != nil {
		return g.lumeAllocation.lease
	}
	return nil
}

func (d dedicatedMacLease) control() *flock.Flock {
	key := sha256.Sum256([]byte(filepath.Base(d.record)))
	return flock.New(filepath.Join(filepath.Dir(d.record), fmt.Sprintf("control-%02x.lock", key[0])))
}

func (d dedicatedMacLease) withControl(ctx context.Context, fn func() error) (rerr error) {
	lock := d.control()
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return err
	}
	return fn()
}

// begin runs under the control lock while the owner lock is held.
func (d *dedicatedMacLease) begin() error {
	activity := d.record + ".active"
	if err := os.WriteFile(activity, []byte(dedicatedMacBooting), 0600); err != nil {
		return err
	}
	lock := flock.New(activity, flock.SetFlag(os.O_RDONLY))
	if ok, err := lock.TryRLock(); !ok || err != nil {
		return errors.Join(errors.New("reserve Mac VM activity"), err, lock.Close())
	}
	d.initialActivity = lock
	return nil
}

func (d *dedicatedMacLease) ready(ctx context.Context) error {
	return d.withControl(ctx, func() error {
		forced, err := fileExists(d.record + ".forced")
		if err != nil {
			return err
		}
		if forced {
			return status.Error(codes.Aborted, "this Mac VM was stopped")
		}
		return os.WriteFile(d.record+".active", nil, 0600)
	})
}

func (d *dedicatedMacLease) preserveSnapshot(ctx context.Context) error {
	if d == nil {
		return nil
	}
	return d.withControl(ctx, func() error {
		owned, err := fileExists(d.record)
		if err != nil {
			return err
		}
		forced, err := fileExists(d.record + ".forced")
		if err != nil {
			return err
		}
		if !owned || forced {
			return status.Error(codes.Aborted, "this Mac VM was stopped before the snapshot was saved")
		}
		if err := os.WriteFile(d.record+".active", []byte(dedicatedMacSnapshot), 0600); err != nil {
			return err
		}
		return removeIfExists(d.record + dedicatedMacDraining)
	})
}

func (d *dedicatedMacLease) watchBoot(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			if forced, _ := fileExists(d.record + ".forced"); forced {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ctx, cancel
}

func (d *dedicatedMacLease) idle() error {
	if d == nil || d.initialActivity == nil {
		return nil
	}
	return d.initialActivity.Close()
}

func (d *dedicatedMacLease) admit(ctx context.Context) (_ func(), rerr error) {
	if d == nil {
		return func() {}, nil
	}
	var active *flock.Flock
	err := d.withControl(ctx, func() error {
		owned, err := fileExists(d.record)
		if err != nil {
			return err
		}
		draining, err := fileExists(d.record + dedicatedMacDraining)
		if err != nil {
			return err
		}
		if !owned || draining {
			return status.Error(codes.FailedPrecondition, "this Mac VM is draining or stopped")
		}
		active = flock.New(d.record+".active", flock.SetFlag(os.O_RDONLY))
		if ok, err := active.TryRLock(); !ok || err != nil {
			return errors.Join(errors.New("reserve Mac VM activity"), err)
		}
		return nil
	})
	if err != nil {
		if active != nil {
			err = errors.Join(err, active.Close())
		}
		return nil, err
	}
	return func() { _ = active.Close() }, nil
}

// remove runs under the control lock after the provider confirms deletion.
func (d dedicatedMacLease) remove() error {
	var err error
	for _, suffix := range []string{".active", ".forced", dedicatedMacDraining, ""} {
		err = errors.Join(err, removeIfExists(d.record+suffix))
	}
	return err
}

func (d dedicatedMacLease) dispose(ctx context.Context, dispose func() error) error {
	return d.withControl(ctx, func() error {
		owned, err := fileExists(d.record)
		if err != nil || !owned {
			return err
		}
		if err := dispose(); err != nil {
			return err
		}
		return d.remove()
	})
}

func (d dedicatedMacLease) stop(ctx context.Context, force bool, dispose func() error) (bool, error) {
	pending := false
	err := d.withControl(ctx, func() error {
		owned, err := fileExists(d.record)
		if err != nil || !owned {
			return err
		}
		activity := d.record + ".active"
		state, err := os.ReadFile(activity)
		if errors.Is(err, fs.ErrNotExist) {
			lock, free, err := observeLock(d.owner)
			if err != nil {
				return err
			}
			if !free {
				return status.Error(codes.FailedPrecondition, "this active Mac VM uses an older Dagger client. Stop its lease first")
			}
			defer lock.Close()
		} else if err != nil {
			return err
		} else if string(state) == dedicatedMacSnapshot {
			// A captured Lume preparation is already stopped. Keep it
			// available as an immutable source for future allocations.
			return nil
		} else {
			if err := os.WriteFile(d.record+dedicatedMacDraining, nil, 0600); err != nil {
				return err
			}
			if force {
				if err := os.WriteFile(d.record+".forced", nil, 0600); err != nil {
					return err
				}
			}
			if !force || string(state) == dedicatedMacBooting {
				lock := flock.New(activity)
				defer lock.Close()
				free, err := lock.TryLock()
				if err != nil || !free {
					pending = !free
					return err
				}
			}
		}
		if err := dispose(); err != nil {
			return err
		}
		return d.remove()
	})
	return !pending, err
}

func fileExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("invalid Mac VM record %s", filepath.Base(path))
	}
	return true, nil
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
