package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const lumeSharedPrefix = "dagger-shared-"
const lumeSharedStore = "mac-shared-v1"

var sharedKeyPattern = regexp.MustCompile("^[a-f0-9]{64}$")

type sharedMacPool struct {
	dir string
	key string
	cua *cuaMachines
}

type sharedMacVM struct {
	Name     string
	Endpoint string
	Cloned   bool
	Ready    bool
	Draining bool
}

type sharedMacPoolRef struct {
	pool sharedMacPool
	name string
	path string
	lock *flock.Flock
}

func (p *Provider) acquireSharedLume(ctx context.Context, environment, state string) (*guest, *sharedMacPoolRef, error) {
	m, parent, err := p.lookup(environment, state)
	if err != nil {
		return nil, nil, err
	}
	dir, err := openLumeStoreDirectory(lumeSharedStore)
	if err != nil {
		return nil, nil, err
	}
	scope := "session:" + p.session
	if m.TrustDomain != "" && m.stableRevision(p.host) && (state == "" || p.snapshotRecord(state).Persistent) {
		scope = "domain:" + m.TrustDomain
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(environment+"\x00"+state+"\x00"+scope)))
	pool := sharedMacPool{dir: dir, key: key}
	reapSharedLume(ctx, dir, false)
	retried := false
	for {
		g, ref, err := pool.acquire(ctx, p, m, parent)
		if !retried && status.Code(err) == codes.ResourceExhausted && reapSharedLume(ctx, dir, true) {
			retried = true
			continue
		}
		if !errors.Is(err, errSharedMacDraining) {
			return g, ref, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var errSharedMacDraining = errors.New("shared Mac is draining")

func (p *Provider) bootDedicatedLume(ctx context.Context, m machine, parent, name string) (*guest, error) {
	dir, openErr := openLumeStoreDirectory(lumeSharedStore)
	if openErr == nil {
		reapSharedLume(ctx, dir, false)
	}
	g, err := p.bootFromState(ctx, m, parent, name, nil)
	if status.Code(err) != codes.ResourceExhausted || ctx.Err() != nil {
		return g, err
	}
	if name != "" {
		exists, checkErr := vmExists(ctx, name)
		if checkErr != nil || exists {
			return nil, errors.Join(err, checkErr)
		}
	}
	if openErr == nil && reapSharedLume(ctx, dir, true) {
		return p.bootFromState(ctx, m, parent, name, nil)
	}
	return nil, err
}

func reapSharedLume(ctx context.Context, dir string, reclaimIdle bool) bool {
	return (sharedMacPool{dir: dir}).reapAll(ctx, reclaimIdle)
}

func (pool sharedMacPool) reapAll(ctx context.Context, reclaimIdle bool) bool {
	entries, err := os.ReadDir(pool.dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false
		}
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !sharedKeyPattern.MatchString(key) {
			continue
		}
		pool.key = key
		if pool.reap(ctx, reclaimIdle) && reclaimIdle {
			return true
		}
	}
	return false
}

func (pool sharedMacPool) lock() *flock.Flock {
	// Fixed lock paths preserve the inode used by other clients.
	return flock.New(filepath.Join(pool.dir, "pool-"+pool.key[:2]+".lock"))
}

func (pool sharedMacPool) path() string {
	return filepath.Join(pool.dir, pool.key+".json")
}

func (pool sharedMacPool) read() (sharedMacVM, error) {
	var vm sharedMacVM
	data, err := os.ReadFile(pool.path())
	if err != nil {
		return vm, err
	}
	if err := json.Unmarshal(data, &vm); err != nil {
		return vm, err
	}
	id, ok := strings.CutPrefix(vm.Name, lumeSharedPrefix)
	if pool.cua != nil && id == strings.ToLower(id) {
		id = strings.ToUpper(id)
	}
	if !ok || !affinityID.MatchString(id) {
		return vm, errors.New("invalid VM name in the shared Mac registry")
	}
	return vm, nil
}

func (pool sharedMacPool) write(vm sharedMacVM) error {
	// The pool lock serializes writers, including those replacing an
	// incomplete temporary file left by a terminated owner.
	data, err := json.Marshal(vm)
	if err != nil {
		return err
	}
	tmp := pool.path() + ".pending"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, pool.path())
}

func (pool sharedMacPool) acquire(ctx context.Context, p *Provider, m machine, parent string) (_ *guest, _ *sharedMacPoolRef, rerr error) {
	lock := pool.lock()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, nil, err
	}
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	vm, err := pool.collect(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	if vm.Name == "" {
		vm, err = pool.boot(ctx, p, m, parent)
		if err != nil {
			return nil, nil, err
		}
	}
	if vm.Draining || (!vm.Ready && vm.Endpoint == "") {
		return nil, nil, errSharedMacDraining
	}
	if err := pool.pin(p, vm.Name); err != nil {
		return nil, nil, err
	}
	g := newGuest(m)
	g.parent = &guest{config: m, vm: vm.Name}
	g.endpoint = vm.Endpoint
	g.shared = true
	if pool.cua != nil {
		if err := g.connectCuaSSH(pool.cua.dir, vm.Name); err != nil {
			return nil, nil, errors.Join(err, pool.drain(vm))
		}
	}
	ref, err := pool.ref(vm.Name, "op-"+g.id)
	if err != nil {
		g.cuaSSH.close()
		return nil, nil, err
	}
	return g, ref, nil
}

func (pool sharedMacPool) boot(ctx context.Context, p *Provider, m machine, parent string) (sharedMacVM, error) {
	if pool.cua != nil {
		return pool.bootCua(ctx, m)
	}
	vm := sharedMacVM{Name: lumeSharedPrefix + rand.Text()}
	exists, err := vmExists(ctx, vm.Name)
	if err != nil {
		return vm, err
	}
	if exists {
		return vm, errors.New("cannot reserve a unique shared Lume VM name")
	}
	if err := pool.write(vm); err != nil {
		return vm, err
	}
	g, err := p.bootFromState(ctx, m, parent, vm.Name, func() error {
		vm.Cloned = true
		return pool.write(vm)
	})
	if err != nil {
		// bootFromState has attempted cleanup. Keep the journal in case a
		// canceled clone outlives the command which started it.
		if vm.Cloned {
			_, cleanup := pool.collect(ctx, false)
			err = errors.Join(err, cleanup)
		}
		return vm, err
	}
	vm.Endpoint = g.endpoint
	if err := pool.write(vm); err != nil {
		return vm, errors.Join(err, g.dispose(ctx))
	}
	return vm, nil
}

func (pool sharedMacPool) ref(name, id string) (*sharedMacPoolRef, error) {
	dir := filepath.Join(pool.dir, name)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	path := filepath.Join(dir, id)
	lock := flock.New(path)
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("cannot take shared Lume reference lock")
	}
	return &sharedMacPoolRef{pool: pool, name: name, path: path, lock: lock}, nil
}

func (pool sharedMacPool) pin(p *Provider, name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.sharedPins[pool.key]
	if prev != nil {
		if prev.name == name {
			return nil
		}
		if err := prev.lock.Close(); err != nil {
			return err
		}
		delete(p.sharedPins, pool.key)
	}
	pin, err := pool.ref(name, "pin-"+p.session)
	if err != nil {
		return err
	}
	p.sharedPins[pool.key] = pin
	return nil
}

func (pool sharedMacPool) reap(ctx context.Context, reclaimIdle bool) bool {
	lock := pool.lock()
	if ok, err := lock.TryLock(); err != nil || !ok {
		return false
	}
	defer lock.Close()
	vm, err := pool.collect(ctx, reclaimIdle)
	return err == nil && vm.Name == ""
}

// collect runs with the pool lock held. A dead operation makes its VM
// ineligible immediately. Live operations may finish, but idle pins cannot
// prevent disposal of a draining VM.
func (pool sharedMacPool) collect(ctx context.Context, reclaimIdle bool) (sharedMacVM, error) {
	vm, err := pool.read()
	if errors.Is(err, fs.ErrNotExist) {
		return sharedMacVM{}, nil
	}
	if err != nil {
		return vm, err
	}
	if !vm.Cloned && pool.cua == nil {
		info, err := os.Stat(pool.path())
		if err != nil {
			return vm, err
		}
		if time.Since(info.ModTime()) < unsettledLumeCloneAge {
			return vm, nil
		}
	}
	dir := filepath.Join(pool.dir, vm.Name)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return vm, err
	}
	var pins, ops int
	for _, entry := range entries {
		id, operation := strings.CutPrefix(entry.Name(), "op-")
		if !operation {
			id = strings.TrimPrefix(entry.Name(), "pin-")
		}
		if !affinityID.MatchString(id) || !entry.Type().IsRegular() {
			return vm, fmt.Errorf("invalid shared Mac reference %q", entry.Name())
		}
		path := filepath.Join(dir, entry.Name())
		lock := flock.New(path)
		free, err := lock.TryLock()
		if err != nil {
			return vm, err
		}
		if free {
			// Record draining before removing the evidence of a dead action.
			if operation && !vm.Draining {
				vm.Draining = true
				if err := pool.write(vm); err != nil {
					return vm, errors.Join(err, lock.Close())
				}
			}
			if err := errors.Join(os.Remove(path), lock.Close()); err != nil {
				return vm, err
			}
		} else if operation {
			ops++
		} else {
			pins++
		}
	}
	if ops != 0 || (!vm.Draining && !reclaimIdle && pins != 0) {
		return vm, nil
	}
	// Persist the fence before stopping a VM. Even partial disposal cannot
	// leave a reusable generation behind.
	if !vm.Draining {
		vm.Draining = true
		if err := pool.write(vm); err != nil {
			return vm, err
		}
	}
	dispose := func(ctx context.Context) error { return (&guest{vm: vm.Name}).dispose(ctx) }
	if pool.cua != nil {
		dispose = func(ctx context.Context) error { return pool.cua.disposeShared(ctx, vm.Name) }
	}
	if err := dispose(ctx); err != nil {
		return vm, err
	}
	if err := errors.Join(os.RemoveAll(dir), os.Remove(pool.path())); err != nil {
		return vm, err
	}
	return sharedMacVM{}, nil
}

// Fence failed work before making remote cleanup calls. The operation lock
// remains held until cleanup completes so active work can finish safely.
func (r *sharedMacPoolRef) fence(ctx context.Context) error {
	return r.update(ctx, func(_ context.Context, vm sharedMacVM) error {
		return r.pool.drain(vm)
	})
}

func (pool sharedMacPool) drain(vm sharedMacVM) error {
	if vm.Draining {
		return nil
	}
	vm.Draining = true
	return pool.write(vm)
}

func (r *sharedMacPoolRef) release(ctx context.Context, clean bool) (rerr error) {
	defer func() { rerr = errors.Join(rerr, r.lock.Close()) }()
	return r.update(ctx, func(ctx context.Context, vm sharedMacVM) error {
		if !clean {
			if err := r.pool.drain(vm); err != nil {
				return err
			}
		}
		if err := os.Remove(r.path); err != nil {
			return err
		}
		_, err := r.pool.collect(ctx, false)
		return err
	})
}

func (r *sharedMacPoolRef) update(ctx context.Context, update func(context.Context, sharedMacVM) error) (rerr error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	lock := r.pool.lock()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	vm, err := r.pool.read()
	if errors.Is(err, fs.ErrNotExist) || (err == nil && vm.Name != r.name) {
		return nil
	}
	if err != nil {
		return err
	}
	return update(ctx, vm)
}
