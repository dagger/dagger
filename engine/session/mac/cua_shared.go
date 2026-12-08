package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	dagtel "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Hold a VM lease while waiting for an inherited workspace path. This keeps
// the VM alive across consecutive commands even when idle grace is zero.
func (p *Provider) acquireSharedCuaWorkspace(ctx context.Context, m machine, environment, state, root string) (*guest, *sharedMacPoolRef, func(), error) {
	for {
		g, ref, err := p.acquireSharedCua(ctx, m, environment, state)
		if err != nil || state == "" {
			return g, ref, nil, err
		}
		unlock, err := p.lockSnapshotWorkspace(ctx, ref.name, root)
		if err == nil {
			var vm sharedMacVM
			vm, err = ref.pool.read()
			if err == nil && vm.Name == ref.name && !vm.Draining {
				return g, ref, unlock, nil
			}
			unlock()
		}
		g.cuaSSH.close()
		if err := errors.Join(err, ref.release(ctx, true)); err != nil {
			return nil, nil, nil, err
		}
		// The prior command failed or was canceled. Start on a clean fork.
	}
}

func (p *Provider) lockSnapshotWorkspace(ctx context.Context, vm, root string) (func(), error) {
	for ctx.Err() == nil {
		unlock, wait := p.tryLockWorkspace(vm, root)
		if unlock != nil {
			return unlock, nil
		}
		if err := nestedWorkspaceConflict(ctx); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-wait:
		}
	}
	return nil, ctx.Err()
}

// A nested caller may already hold another workspace on the VM. Waiting
// for a busy path here can deadlock both commands.
func nestedWorkspaceConflict(ctx context.Context) error {
	if len(metadata.ValueFromIncomingContext(ctx, NestedMacAncestorHeader)) != 0 {
		return status.Error(codes.FailedPrecondition, "nested Mac command requested an active workspace; use an independent workspace")
	}
	return nil
}

func (p *Provider) tryLockWorkspace(vm, root string) (unlock func(), wait <-chan struct{}) {
	key := [2]string{vm, root}
	released := make(chan struct{})
	if prior, busy := p.sharedRoots.LoadOrStore(key, released); busy {
		return nil, prior.(chan struct{})
	}
	return func() {
		p.sharedRoots.Delete(key)
		close(released)
	}, nil
}

func (p *Provider) acquireSharedCua(ctx context.Context, m machine, environment, state string) (_ *guest, _ *sharedMacPoolRef, rerr error) {
	ctx, span := startSpan(ctx, "Acquire shared Mac VM", dagtel.Passthrough())
	defer endSpan(span, &rerr)
	defer sanitizeMacVMError(&rerr)
	c := &p.cua
	host, dir, err := c.init()
	if err != nil {
		return nil, nil, err
	}
	api, err := host.Connect(ctx)
	if err != nil {
		return nil, nil, err
	}
	c.reap(ctx, api, dir)
	if !sharedKeyPattern.MatchString(environment) {
		return nil, nil, errors.New("invalid shared Mac VM environment ID")
	}
	var catalog snapshotCatalog
	if state != "" {
		ref, lock, err := lockCapturedActionState(ctx, m, environment, state, false)
		if err != nil {
			return nil, nil, err
		}
		defer lock.Close()
		catalog = ref.catalog
	}
	key := environment
	if m.sharedContainer {
		// These VMs run scoped provider setup and may hold nested credentials.
		// Keep them apart from legacy workers and other provider sessions.
		version := "public-container-v2"
		if m.sharedWorker {
			version = "public-container-shared-worker-v1"
		}
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(version+"\x00"+p.session+"\x00"+environment+"\x00"+state)))
	}
	workerState := state
	if workerState == "" {
		workerState = environment
	}
	pool := sharedMacPool{dir: filepath.Join(dir, "shared"), key: key, cua: c, catalog: catalog, workerState: workerState}
	g, ref, err := pool.acquireWhenAvailable(ctx, p, m, state, c.capacityOccupied)
	if err == nil {
		span.SetAttributes(attribute.String("dagger.mac.vm", g.parent.vm))
	}
	return g, ref, err
}

func (pool sharedMacPool) bootCua(ctx context.Context, m machine, state string) (sharedMacVM, error) {
	vm := sharedMacVM{Name: lumeSharedPrefix + strings.ToLower(rand.Text())}
	if err := pool.write(vm); err != nil {
		return vm, err
	}
	var g *guest
	var err error
	if state == "" {
		g, err = pool.cua.bootNamed(ctx, m, vm.Name, false)
	} else {
		g, err = pool.cua.forkActionState(ctx, m, state, vm.Name, pool.catalog, false)
	}
	if err == nil && m.sharedWorker {
		err = g.installSharedWorkerGate(ctx)
		if err != nil {
			err = fmt.Errorf("install shared Mac worker gate: %w", err)
		} else {
			err = g.startSharedWorkerServices(ctx, pool.workerState)
		}
	}
	if err != nil {
		if g != nil {
			g.cuaSSH.close()
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cuaCleanupTimeout)
		defer cancel()
		_, cleanupErr := pool.collect(cleanup, false, nil)
		return vm, errors.Join(err, cleanupErr)
	}
	g.cuaSSH.close()
	vm.Ready = true
	if err := pool.write(vm); err != nil {
		return vm, errors.Join(err, g.release(ctx))
	}
	return vm, nil
}

func (c *cuaMachines) disposeShared(parent context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), cuaCleanupTimeout)
	defer cancel()
	host, dir, err := c.init()
	if err != nil {
		return err
	}
	api, err := host.Connect(ctx)
	if err != nil {
		return err
	}
	if err := deleteCuaSandbox(ctx, api, name, true); err != nil {
		return err
	}
	c.trackDisposed(name)
	return macVMError(os.RemoveAll(filepath.Join(dir, name)))
}

func (c *cuaMachines) reapShared(ctx context.Context, reclaimIdle bool) bool {
	_, dir, err := c.init()
	if err != nil {
		return false
	}
	return (sharedMacPool{dir: filepath.Join(dir, "shared"), cua: c}).reapAll(ctx, reclaimIdle)
}
