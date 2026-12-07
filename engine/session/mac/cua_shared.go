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

	"go.opentelemetry.io/otel/attribute"
)

func (p *Provider) acquireSharedCua(ctx context.Context, m machine, environment string) (_ *guest, _ *sharedMacPoolRef, rerr error) {
	ctx, span := startSpan(ctx, "Acquire shared Mac VM")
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
	key := environment
	if m.sharedContainer {
		// These VMs run scoped provider setup and may hold nested credentials.
		// Keep them apart from legacy workers and other provider sessions.
		key = fmt.Sprintf("%x", sha256.Sum256([]byte("public-container-v1\x00"+p.session+"\x00"+environment)))
	}
	pool := sharedMacPool{dir: filepath.Join(dir, "shared"), key: key, cua: c}
	g, ref, err := pool.acquireWhenAvailable(ctx, p, m, "", c.capacityOccupied)
	if err == nil {
		span.SetAttributes(attribute.String("dagger.mac.vm", g.parent.vm))
	}
	return g, ref, err
}

func (pool sharedMacPool) bootCua(ctx context.Context, m machine) (sharedMacVM, error) {
	vm := sharedMacVM{Name: lumeSharedPrefix + strings.ToLower(rand.Text())}
	if err := pool.write(vm); err != nil {
		return vm, err
	}
	g, err := pool.cua.bootNamed(ctx, m, vm.Name, false)
	if err != nil {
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
