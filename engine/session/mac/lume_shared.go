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
)

const lumeSharedPrefix = "dagger-shared-"
const lumeSharedStore = "mac-shared-v1"

var sharedKeyPattern = regexp.MustCompile("^[a-f0-9]{64}$")

type sharedMacPool struct {
	dir         string
	key         string
	cua         *cuaMachines
	catalog     snapshotCatalog
	workerState string
}

type sharedMacVM struct {
	Name      string
	Endpoint  string
	Cloned    bool
	Ready     bool
	Draining  bool
	IdleUntil time.Time `json:",omitzero"`
}

type sharedMacPoolRef struct {
	pool            sharedMacPool
	name            string
	path            string
	lock            *flock.Flock
	operation       bool
	proxy           *cuaSSHProxy
	controlDir      string
	registrationPin string
	grace           time.Duration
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
	return pool.acquireWhenAvailable(ctx, p, m, parent, lumeCapacityOccupied)
}

var errSharedMacDraining = errors.New("shared Mac is draining")

func (p *Provider) bootDedicatedLume(ctx context.Context, m machine, parent, name string) (*guest, error) {
	dir, openErr := openLumeStoreDirectory(lumeSharedStore)
	if openErr == nil {
		reapSharedLume(ctx, dir, false)
	}
	return acquireMacWhenAvailable(ctx, func(ctx context.Context) (*guest, error) {
		g, err := p.bootFromState(ctx, m, parent, name, nil)
		if name != "" && macCapacityFailure(err) != nil && ctx.Err() == nil {
			exists, checkErr := vmExists(ctx, name)
			if checkErr != nil {
				return nil, errors.Join(err, checkErr)
			}
			if exists {
				return nil, errors.Join(err, fmt.Errorf("the Lume Mac %q still exists after cleanup", name))
			}
		}
		return g, err
	}, func(ctx context.Context) bool {
		return openErr == nil && reapSharedLume(ctx, dir, true)
	}, lumeCapacityOccupied)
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

func (pool sharedMacPool) acquireWhenAvailable(
	ctx context.Context,
	p *Provider,
	m machine,
	parent string,
	occupied func(context.Context, *macCapacityError) bool,
) (*guest, *sharedMacPoolRef, error) {
	pool.reapAll(ctx, false)
	var ref *sharedMacPoolRef
	g, err := acquireMacWhenAvailable(ctx, func(ctx context.Context) (*guest, error) {
		g, acquired, err := pool.acquire(ctx, p, m, parent)
		ref = acquired
		return g, err
	}, func(ctx context.Context) bool {
		// Another client may have booted our VM while we waited.
		if vm, err := pool.read(); err == nil && !vm.Draining && (vm.Ready || vm.Endpoint != "") {
			return true
		}
		return pool.reapAll(ctx, true)
	}, occupied)
	return g, ref, err
}

func (pool sharedMacPool) acquire(ctx context.Context, p *Provider, m machine, parent string) (_ *guest, _ *sharedMacPoolRef, rerr error) {
	lock := pool.lock()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, nil, err
	}
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	vm, err := pool.collect(ctx, false, nil)
	if err != nil {
		return nil, nil, err
	}
	reused := vm.Name != ""
	if !reused {
		vm, err = pool.boot(ctx, p, m, parent)
		if err != nil {
			return nil, nil, err
		}
	}
	if vm.Draining || (!vm.Ready && vm.Endpoint == "") {
		return nil, nil, errSharedMacDraining
	}
	pin, err := pool.pin(p, vm.Name)
	if err != nil {
		return nil, nil, err
	}
	if !vm.IdleUntil.IsZero() {
		vm.IdleUntil = time.Time{}
		if err := pool.write(vm); err != nil {
			return nil, nil, err
		}
	}
	g := newGuest(m)
	g.parent = &guest{config: m, vm: vm.Name}
	g.vmReused = reused
	g.endpoint = vm.Endpoint
	g.shared = true
	if pin.proxy != nil {
		if err := g.configureCuaSSH(pool.cua.dir, vm.Name, pin.proxy); err != nil {
			return nil, nil, errors.Join(err, pool.drain(vm))
		}
		if pin.registrationPin == "" {
			pin.registrationPin = g.config.RegistrationPin
		}
		if g.config.RegistrationPin != pin.registrationPin {
			return nil, nil, errors.Join(errors.New("shared Mac VM SSH keys changed"), pool.drain(vm))
		}
		g.controlDir = pin.controlDir
	}
	ref, err := pool.ref(vm.Name, "op-"+g.id)
	if err != nil {
		g.cuaSSH.close()
		return nil, nil, err
	}
	recordOwnerTrace(ctx, ref.path)
	ref.operation, ref.grace = true, p.idleGracePeriod
	return g, ref, nil
}

func (pool sharedMacPool) boot(ctx context.Context, p *Provider, m machine, parent string) (sharedMacVM, error) {
	if pool.cua != nil {
		return pool.bootCua(ctx, m, parent)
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
			_, cleanup := pool.collect(ctx, false, nil)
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

func (pool sharedMacPool) pin(p *Provider, name string) (*sharedMacPoolRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.sharedPins[pool.key]
	if prev != nil {
		if prev.name == name {
			return prev, nil
		}
		if err := prev.close(); err != nil {
			return nil, err
		}
		delete(p.sharedPins, pool.key)
	}
	pin, err := pool.ref(name, "pin-"+p.session)
	if err != nil {
		return nil, err
	}
	if pool.cua != nil {
		pin.controlDir, err = os.MkdirTemp("/tmp", "dagger-mux-")
		if err == nil {
			pin.proxy, err = startCuaSSHProxy(cuaSSHDialer(pool.cua.dir, name))
		}
		if err != nil {
			return nil, errors.Join(err, pin.close())
		}
	}
	p.sharedPins[pool.key] = pin
	if !p.closed && !p.sharedReaper {
		p.sharedReaper = true
		p.active.Go(p.reapSharedIdle)
	}
	return pin, nil
}

func (p *Provider) reapSharedIdle() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	const abandonedCheckPeriod = 2 * time.Second
	nextAbandonedCheck := time.Now().Add(abandonedCheckPeriod)
	for {
		var checkOperations bool
		select {
		case <-p.root.Done():
			return
		case now := <-ticker.C:
			checkOperations = !now.Before(nextAbandonedCheck)
			if checkOperations {
				nextAbandonedCheck = now.Add(abandonedCheckPeriod)
			}
		}
		p.mu.Lock()
		if len(p.sharedPins) == 0 {
			p.sharedReaper = false
			p.mu.Unlock()
			return
		}
		pins := make([]*sharedMacPoolRef, 0, len(p.sharedPins))
		for _, pin := range p.sharedPins {
			pins = append(pins, pin)
		}
		p.mu.Unlock()
		for _, pin := range pins {
			if p.root.Err() != nil {
				return
			}
			if !pin.reapIdle(p.root, checkOperations) {
				continue
			}
			p.mu.Lock()
			if p.sharedPins[pin.pool.key] == pin {
				_ = pin.close()
				delete(p.sharedPins, pin.pool.key)
			}
			p.mu.Unlock()
		}
	}
}

// reapIdle reports when this pin's generation is gone. A different client may
// have set its deadline, so each live pin watches the journal.
func (r *sharedMacPoolRef) reapIdle(ctx context.Context, checkOperations bool) bool {
	lock := r.pool.lock()
	defer lock.Close()
	if ok, err := lock.TryLock(); err != nil || !ok {
		return false
	}
	vm, err := r.pool.read()
	if errors.Is(err, fs.ErrNotExist) || err == nil && vm.Name != r.name {
		return true
	}
	if err != nil || vm.IdleUntil.After(time.Now()) && !vm.Draining {
		return false
	}
	if vm.IdleUntil.IsZero() && !checkOperations {
		return false
	}
	vm, err = r.pool.collect(ctx, false, nil)
	return err == nil && vm.Name == ""
}

func (pool sharedMacPool) reap(ctx context.Context, reclaimIdle bool) bool {
	lock := pool.lock()
	if ok, err := lock.TryLock(); err != nil || !ok {
		return false
	}
	defer lock.Close()
	vm, err := pool.collect(ctx, reclaimIdle, nil)
	return err == nil && vm.Name == ""
}

// collect runs with the pool lock held. A dead operation makes its VM
// ineligible immediately. Live operations may finish, but idle pins cannot
// prevent disposal of a draining VM.
func (pool sharedMacPool) collect(ctx context.Context, reclaimIdle bool, releasedGrace *time.Duration) (sharedMacVM, error) {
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
	pins, ops, err := pool.scanReferences(&vm, dir)
	if err != nil || ops != 0 {
		return vm, err
	}
	if !vm.Draining && !reclaimIdle && pins != 0 {
		now := time.Now()
		if releasedGrace != nil {
			vm.IdleUntil = now.Add(*releasedGrace)
			if *releasedGrace > 0 {
				return vm, pool.write(vm)
			}
		}
		if vm.IdleUntil.After(now) {
			return vm, nil
		}
	}
	// Persist the fence before stopping a VM. Even partial disposal cannot
	// leave a reusable generation behind.
	if err := pool.drain(vm); err != nil {
		return vm, err
	}
	if err := pool.dispose(ctx, vm); err != nil {
		return vm, err
	}
	return sharedMacVM{}, nil
}

// dispose runs under the pool lock, after the generation is fenced.
func (pool sharedMacPool) dispose(ctx context.Context, vm sharedMacVM) error {
	var err error
	if pool.cua != nil {
		err = pool.cua.disposeShared(ctx, vm.Name)
	} else {
		err = (&guest{vm: vm.Name}).dispose(ctx)
	}
	if err != nil {
		return err
	}
	return errors.Join(os.RemoveAll(filepath.Join(pool.dir, vm.Name)), os.Remove(pool.path()))
}

func (pool sharedMacPool) scanReferences(vm *sharedMacVM, dir string) (pins, ops int, rerr error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, 0, err
	}
	for _, entry := range entries {
		id, operation := strings.CutPrefix(entry.Name(), "op-")
		if !operation {
			id = strings.TrimPrefix(entry.Name(), "pin-")
		}
		if !affinityID.MatchString(id) || !entry.Type().IsRegular() {
			return 0, 0, fmt.Errorf("invalid shared Mac reference %q", entry.Name())
		}
		path := filepath.Join(dir, entry.Name())
		lock := flock.New(path)
		free, err := lock.TryLock()
		if err != nil {
			return 0, 0, err
		}
		if free {
			// Record draining before removing the evidence of a dead action.
			if operation && !vm.Draining {
				vm.Draining = true
				if err := pool.write(*vm); err != nil {
					return 0, 0, errors.Join(err, lock.Close())
				}
			}
			if err := errors.Join(os.Remove(path), lock.Close()); err != nil {
				return 0, 0, err
			}
		} else if operation {
			ops++
		} else {
			pins++
		}
	}
	return pins, ops, nil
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

func (r *sharedMacPoolRef) close() error {
	r.proxy.close()
	var err error
	if r.controlDir != "" {
		err = os.RemoveAll(r.controlDir)
	}
	return errors.Join(err, r.lock.Close())
}

func (r *sharedMacPoolRef) release(ctx context.Context, clean bool) (rerr error) {
	defer func() { rerr = errors.Join(rerr, r.close()) }()
	return r.update(ctx, func(ctx context.Context, vm sharedMacVM) error {
		if !clean {
			if err := r.pool.drain(vm); err != nil {
				return err
			}
		}
		if err := os.Remove(r.path); err != nil {
			return err
		}
		var grace *time.Duration
		if clean && r.operation {
			grace = &r.grace
		}
		_, err := r.pool.collect(ctx, false, grace)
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
