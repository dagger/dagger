package mac

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (p *Provider) acquireSharedCua(ctx context.Context, m machine, environment string) (_ *guest, _ *sharedMacPoolRef, rerr error) {
	ctx, span := startSpan(ctx, "Acquire shared Cua Mac")
	defer endSpan(span, &rerr)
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
		return nil, nil, errors.New("invalid shared Cua Mac environment ID")
	}
	pool := sharedMacPool{dir: filepath.Join(dir, "shared"), key: environment, cua: c}
	pool.reapAll(ctx, false)
	retried := false
	for {
		g, ref, err := pool.acquire(ctx, p, m, "")
		if !retried && status.Code(err) == codes.ResourceExhausted && pool.reapAll(ctx, true) {
			retried = true
			continue
		}
		if !errors.Is(err, errSharedMacDraining) {
			if err == nil {
				span.SetAttributes(attribute.String("dagger.mac.vm", g.parent.vm))
			}
			return g, ref, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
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
	return os.RemoveAll(filepath.Join(dir, name))
}

func (c *cuaMachines) reapShared(ctx context.Context, reclaimIdle bool) bool {
	_, dir, err := c.init()
	if err != nil {
		return false
	}
	return (sharedMacPool{dir: filepath.Join(dir, "shared"), cua: c}).reapAll(ctx, reclaimIdle)
}
