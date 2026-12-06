package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/docker/go-units"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	cuaPreparationRevision = "dagger-mac-cua-v2"
	cuaStateDirectory      = "mac-cua-v1"
	cuaGuestPrefix         = "dagger-"
	cuaCleanupTimeout      = 45 * time.Second
)

func supportsCuaHost() bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"
}

func (m machine) resolveCua(ctx context.Context, req *Requirements) (machine, error) {
	if !supportsCuaHost() {
		return machine{}, status.Error(codes.FailedPrecondition, "the local Cua Mac provider requires Apple silicon macOS")
	}
	if m.Image != "" || m.Revision != "" || m.MacOSBuild != "" || m.XcodeBuild != "" {
		return machine{}, status.Error(codes.InvalidArgument, "use macOS and Xcode versions to select a Cua image")
	}
	hostVersion, err := run(ctx, nil, "/usr/bin/sw_vers", "-productVersion")
	if err != nil {
		return machine{}, fmt.Errorf("read host macOS version: %w", err)
	}
	selector := req.GetMacosVersion()
	if selector == "" {
		selector = m.MacOSVersion
	}
	image, err := ResolveCUAImageForHost(selector, runtime.GOOS, runtime.GOARCH, hostVersion)
	if err != nil {
		return machine{}, status.Error(codes.NotFound, err.Error())
	}
	if !image.MatchesOSVersion(m.MacOSVersion) {
		return machine{}, status.Errorf(codes.NotFound, "Cua macOS %q does not match the configured version %q", image.OSVersion, m.MacOSVersion)
	}
	for _, version := range []string{req.GetXcodeVersion(), m.XcodeVersion} {
		if version != "" && version != image.XcodeVersion {
			available := image.XcodeVersion
			if available == "" {
				available = "none verified"
			}
			return machine{}, status.Errorf(codes.NotFound, "Cua macOS %s does not provide Xcode %q (available Xcode: %s)", image.OSVersion, version, available)
		}
	}
	if m.Memory != "" {
		const mib = 1 << 20
		bytes, err := units.RAMInBytes(strings.ReplaceAll(m.Memory, "iB", "B"))
		if err != nil || bytes < mib || bytes%mib != 0 {
			return machine{}, status.Error(codes.InvalidArgument, "configure Cua memory as a whole number of MiB")
		}
		m.Memory, m.MemoryMiB = "", uint64(bytes/mib)
	}
	m.Image, m.Revision = image.Reference, cuaPreparationRevision
	m.MacOSVersion, m.MacOSBuild = image.OSVersion, image.OSBuild
	m.XcodeVersion, m.XcodeBuild = image.XcodeVersion, image.XcodeBuild
	return m, nil
}

type cuaMachines struct {
	mu   sync.Mutex
	dir  string
	host *cuaBootstrap
	live map[*cuaAllocation]struct{}
}

type cuaAllocation struct {
	fleet            *cuaMachines
	api              *cuaTransport
	name             string
	keyDir           string
	proxy            *cuaSSHProxy
	lock             *flock.Flock
	createInProgress bool

	mu       sync.Mutex
	disposed bool
}

// init runs only on a cache miss, when a lease first needs a VM.
func (c *cuaMachines) init() (*cuaBootstrap, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.host != nil {
		return c.host, c.dir, nil
	}
	dir, err := openPrivateMacDirectory(cuaStateDirectory)
	if err != nil {
		return nil, "", err
	}
	if err := makePrivateCuaDir(filepath.Join(dir, "shared")); err != nil {
		return nil, "", err
	}
	c.host, c.dir = newCuaBootstrap(dir), dir
	c.live = make(map[*cuaAllocation]struct{})
	return c.host, c.dir, nil
}

func (c *cuaMachines) boot(ctx context.Context, m machine) (*guest, error) {
	return c.acquireWhenAvailable(ctx, func(ctx context.Context) (*guest, error) {
		return c.bootNamed(ctx, m, cuaGuestPrefix+strings.ToLower(rand.Text()), true)
	})
}

func (c *cuaMachines) acquireWhenAvailable(ctx context.Context, acquire func(context.Context) (*guest, error)) (*guest, error) {
	return acquireMacWhenAvailable(ctx, acquire, func(ctx context.Context) bool {
		return c.reapShared(ctx, true)
	}, c.capacityOccupied)
}

func cuaBootFailure(err error) error {
	message := status.Convert(err).Message()
	if reportsMacVMCountLimit(message) || strings.Contains(message, "this Mac is already running its limit of macOS VMs") {
		return &macCapacityError{err: err}
	}
	// The pinned daemon reports the VM limit in a gRPC error message. If
	// it identifies the VMs, query them before making another clone.
	_, listed, ok := strings.Cut(message, "this Mac already runs ")
	if ok {
		_, holders, ok := strings.Cut(listed, " macOS VMs (")
		if names, _, suffix := strings.Cut(holders, "); Apple allows "); ok && suffix && names != "" {
			return &macCapacityError{err: err, holders: strings.Split(names, ", ")}
		}
	}
	return err
}

func (c *cuaMachines) capacityOccupied(ctx context.Context, failure *macCapacityError) bool {
	if len(failure.holders) == 0 {
		return false
	}
	host, _, err := c.init()
	if err != nil {
		return false
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	api, err := host.Connect(check)
	if err != nil {
		return false
	}
	for _, holder := range failure.holders {
		var response CuaRPCSandboxResponse
		if err := api.conn.Invoke(check, cuaSandboxRPC+"GetSandbox", &CuaRPCSandboxRequest{Name: "local:" + holder}, &response); err != nil {
			return false
		}
		vm, err := unpackCuaSandbox(holder, response.Sandbox)
		if err != nil || vm.State != 1 && vm.State != 2 { // provisioning or running
			return false
		}
	}
	return true
}

func (c *cuaMachines) bootNamed(ctx context.Context, m machine, name string, dedicated bool) (_ *guest, rerr error) {
	ctx, span := startSpan(ctx, "Boot Cua Mac")
	defer endSpan(span, &rerr)
	span.SetAttributes(attribute.String("dagger.mac.image", m.Image))
	host, dir, err := c.init()
	if err != nil {
		return nil, err
	}
	api, err := host.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if dedicated {
		c.reap(ctx, api, dir)
		c.reapShared(ctx, false)
	}

	g := newGuest(m)
	g.vm = name
	a := &cuaAllocation{fleet: c, name: g.vm, api: api}
	if dedicated {
		lock := flock.New(filepath.Join(dir, g.vm+".lease"))
		if ok, err := lock.TryLock(); !ok {
			return nil, errors.Join(errors.New("reserve a Cua Mac name"), err, lock.Close())
		}
		a.lock = lock
		recordOwnerTrace(ctx, lock.Path())
		c.mu.Lock()
		c.live[a] = struct{}{}
		c.mu.Unlock()
	}
	g.cuaAllocation = a
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, a.dispose(ctx))
		}
	}()
	// The daemon caches one pulled Lume base per digest. Serialize the first
	// clone across CLI processes as well as within this provider.
	digest := sha256.Sum256([]byte(m.Image))
	base := flock.New(filepath.Join(dir, fmt.Sprintf("base-%x.lock", digest)))
	if err := lockSnapshot(ctx, base, false); err != nil {
		return nil, errors.Join(err, base.Close())
	}
	a.createInProgress = true
	_, err = api.CreateSandbox(ctx, a.name, m.Image, nil, m.CPUs, m.MemoryMiB)
	if err != nil {
		return nil, errors.Join(cuaBootFailure(err), a.dispose(ctx), base.Close())
	}
	a.createInProgress = false
	if err := base.Close(); err != nil {
		return nil, err
	}
	if err := verifyCuaDigest(dir, a.name, m.Image); err != nil {
		return nil, err
	}
	if err := g.prepareCuaGuest(ctx, host); err != nil {
		return nil, err
	}
	if err := g.connectCuaSSH(dir, name); err != nil {
		return nil, err
	}
	a.proxy = g.cuaSSH
	if err := g.verify(ctx); err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("dagger.mac.verified_os_build", m.MacOSBuild))
	if err := g.installCuaWorker(ctx, host); err != nil {
		return nil, err
	}
	return g, nil
}

func verifyCuaDigest(dir, name, image string) error {
	_, expected, _ := strings.Cut(image, "@")
	digest, err := os.ReadFile(filepath.Join(dir, "lume", name, ".manifest-digest"))
	if err != nil {
		return fmt.Errorf("read the Cua Mac image digest: %w", err)
	}
	if expected == "" || !strings.EqualFold(strings.TrimSpace(string(digest)), expected) {
		return fmt.Errorf("image digest for the Cua Mac does not match %q", expected)
	}
	return nil
}

func (a *cuaAllocation) dispose(parent context.Context) (rerr error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disposed {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), cuaCleanupTimeout)
	defer cancel()
	ctx, span := startSpan(ctx, "Delete Cua Mac")
	defer endSpan(span, &rerr)
	a.proxy.close()
	a.proxy = nil
	if a.keyDir != "" {
		rerr = os.RemoveAll(a.keyDir)
	}
	if err := deleteCuaSandbox(ctx, a.api, a.name, a.createInProgress); err != nil {
		return errors.Join(rerr, err)
	}
	a.disposed = true
	if a.lock == nil {
		return rerr
	}
	a.fleet.mu.Lock()
	delete(a.fleet.live, a)
	a.fleet.mu.Unlock()
	return errors.Join(rerr, removeCuaLease(a.lock))
}

func deleteCuaSandbox(ctx context.Context, api *cuaTransport, name string, cancelCreate bool) error {
	if cancelCreate {
		if err := api.CancelCreateSandbox(ctx, name); err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("cancel Cua Mac %q: %w", name, err)
		}
	}
	if err := api.DeleteSandbox(ctx, name); err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete Cua Mac %q: %w", name, err)
	}
	return nil
}

// Only lease files in Dagger's private Cua directory name VMs that Dagger
// owns. The OS releases the lock if an interrupted CLI cannot delete its VM.
func (c *cuaMachines) reap(parent context.Context, api *cuaTransport, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, cuaCleanupTimeout)
	defer cancel()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name, matched := strings.CutSuffix(entry.Name(), ".lease")
		id, prefix := strings.CutPrefix(name, cuaGuestPrefix)
		if !matched || !prefix || !entry.Type().IsRegular() || !affinityID.MatchString(strings.ToUpper(id)) {
			continue
		}
		lock := flock.New(filepath.Join(dir, entry.Name()))
		if ok, _ := lock.TryLock(); !ok {
			_ = lock.Close()
			continue
		}
		if _, err := os.Stat(lock.Path()); err != nil {
			_ = lock.Close()
			continue
		}
		if err := deleteCuaSandbox(ctx, api, name, true); err != nil {
			_ = lock.Close()
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, name))
		_ = removeCuaLease(lock)
	}
}

func removeCuaLease(lock *flock.Flock) error {
	err := os.Remove(lock.Path())
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, lock.Close())
}

func (c *cuaMachines) close(ctx context.Context) error {
	c.mu.Lock()
	host := c.host
	var allocations []*cuaAllocation
	for a := range c.live {
		allocations = append(allocations, a)
	}
	c.mu.Unlock()
	if host == nil {
		return nil
	}
	var err error
	for _, a := range allocations {
		err = errors.Join(err, a.dispose(ctx), a.lock.Close())
	}
	return errors.Join(err, host.Close())
}
