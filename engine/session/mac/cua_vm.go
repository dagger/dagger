package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	dagtel "github.com/dagger/otel-go"
	"github.com/docker/go-units"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	cuaPreparationRevision = "dagger-mac-cua-v3"
	cuaStateDirectory      = "mac-cua-v1"
	cuaGuestPrefix         = "dagger-"
	cuaCleanupTimeout      = 45 * time.Second
)

func supportsCuaHost() bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"
}

func (m machine) resolveCua(ctx context.Context, req *Requirements) (machine, error) {
	if !supportsCuaHost() {
		return machine{}, status.Error(codes.FailedPrecondition, "the managed Mac VM provider requires Apple silicon macOS")
	}
	if m.Image != "" || m.Revision != "" || m.MacOSBuild != "" || (m.XcodeBuild != "" && m.Xcode == nil) {
		return machine{}, status.Error(codes.InvalidArgument, "use macOS and Xcode versions to select a managed macOS image")
	}
	hostVersion, err := run(ctx, nil, "/usr/bin/sw_vers", "-productVersion")
	if err != nil {
		return machine{}, fmt.Errorf("read host macOS version: %w", err)
	}
	selector := req.GetMacosVersion()
	if selector == "" {
		selector = m.MacOSVersion
	}
	version := req.GetXcodeVersion()
	if version == "" {
		m.Xcode, m.XcodeVersion, m.XcodeBuild = nil, "", ""
	} else if !req.GetPrivateMachine() || m.XcodeVersion != "" && m.XcodeVersion != version {
		return machine{}, status.Errorf(codes.NotFound, "no matching managed VM for Xcode %q", version)
	} else if m.Xcode != nil {
		if m.XcodeVersion == "" {
			return machine{}, status.Error(codes.InvalidArgument, "set xcodeVersion for the configured Xcode archive")
		}
		if err := m.Xcode.validate(); err != nil {
			return machine{}, status.Error(codes.InvalidArgument, err.Error())
		}
	} else {
		release, ok := managedXcodeReleases[version]
		if !ok {
			versions := strings.Join(slices.Sorted(maps.Keys(managedXcodeReleases)), ", ")
			return machine{}, status.Errorf(codes.NotFound, "no automatic download for Xcode %q. Choose one of %s or configure machines.xcode on the VM host", version, versions)
		}
		// Of the two managed images, only Sequoia supports Xcode 16
		// and only Tahoe supports Xcode 26.
		compatible := "26"
		if strings.HasPrefix(version, "16.") {
			compatible = "15"
		}
		if selector == "" {
			selector = compatible
		} else if selector != compatible && !strings.HasPrefix(selector, compatible+".") {
			return machine{}, status.Errorf(codes.NotFound, "Xcode %s requires the managed macOS %s image. Remove macOSVersion or select %s", version, compatible, compatible)
		}
		m.Xcode, m.XcodeVersion, m.XcodeBuild = &xcodeSetup{}, version, release.build
	}
	image, err := ResolveCUAImageForHost(selector, runtime.GOOS, runtime.GOARCH, hostVersion)
	if err != nil {
		return machine{}, status.Error(codes.NotFound, err.Error())
	}
	if !image.MatchesOSVersion(m.MacOSVersion) {
		return machine{}, status.Errorf(codes.NotFound, "managed macOS image %q does not match the configured version %q", image.OSVersion, m.MacOSVersion)
	}
	m.Image, m.Revision = image.Reference, cuaPreparationRevision
	if x := m.Xcode; x != nil {
		m.Revision = actionStateHash(m.Revision, installXcodeScript, x.ArchiveSHA256, x.SimulatorRuntimeSHA256)
	}
	if m.Memory != "" {
		const mib = 1 << 20
		bytes, err := units.RAMInBytes(strings.ReplaceAll(m.Memory, "iB", "B"))
		if err != nil || bytes < mib || bytes%mib != 0 {
			return machine{}, status.Error(codes.InvalidArgument, "configure Mac VM memory as a whole number of MiB")
		}
		m.Memory, m.MemoryMiB = "", uint64(bytes/mib)
	}
	m.MacOSVersion, m.MacOSBuild = image.OSVersion, image.OSBuild
	return m, nil
}

type cuaMachines struct {
	confirmXcode  ConfirmXcodeFunc
	declinedXcode sync.Map // build IDs declined during this session

	mu   sync.Mutex
	dir  string
	host *cuaBootstrap
	live map[*cuaAllocation]struct{}

	running         map[string]struct{}
	capacityChanged chan struct{}
	nextProbe       time.Time
	probing         bool
}

type cuaAllocation struct {
	fleet            *cuaMachines
	api              *cuaTransport
	name             string
	keyDir           string
	proxy            *cuaSSHProxy
	lock             *flock.Flock
	lease            *dedicatedMacLease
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
		return nil, "", macVMError(err)
	}
	if err := makePrivateCuaDir(filepath.Join(dir, "shared")); err != nil {
		return nil, "", macVMError(err)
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

func (c *cuaMachines) bootNamed(ctx context.Context, m machine, name string, dedicated bool) (*guest, error) {
	if m.Xcode != nil {
		return c.bootXcode(ctx, m, name, dedicated)
	}
	return c.bootBase(ctx, m, name, dedicated)
}

func (c *cuaMachines) bootBase(ctx context.Context, m machine, name string, dedicated bool) (_ *guest, rerr error) {
	defer sanitizeMacVMError(&rerr)
	host, dir, err := c.init()
	if err != nil {
		return nil, err
	}
	terminalProvisioningStage(ctx, "Starting the Mac VM runtime")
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
		if err := a.claim(ctx, dir); err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = a.lease.watchBoot(ctx)
		defer cancel()
	}
	g.cuaAllocation = a
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, a.dispose(ctx))
		}
	}()
	if err := g.bootCua(ctx, host, dir); err != nil {
		return nil, err
	}
	if err := g.installCuaWorker(ctx, host); err != nil {
		return nil, err
	}
	if m.sharedContainer {
		if err := g.installSharedContainerWorker(ctx); err != nil {
			return nil, err
		}
	}
	if dedicated {
		if err := a.lease.ready(ctx); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (g *guest) bootCua(ctx context.Context, host *cuaBootstrap, dir string) (rerr error) {
	ctx, span := startSpan(ctx, "Boot Mac VM", dagtel.Reveal())
	defer endSpan(span, &rerr)
	m, a := g.config, g.cuaAllocation
	span.SetAttributes(attribute.String("dagger.mac.image", path.Base(m.Image)))
	// The daemon caches one pulled Lume base per digest. Serialize the first
	// clone across CLI processes as well as within this provider.
	digest := sha256.Sum256([]byte(m.Image))
	base := flock.New(filepath.Join(dir, fmt.Sprintf("base-%x.lock", digest)))
	if err := lockSnapshot(ctx, base, false); err != nil {
		return errors.Join(err, base.Close())
	}
	a.createInProgress = true
	started := time.Now()
	terminalProvisioningStage(ctx, "Starting the Mac VM. The first start can download a large macOS image.")
	_, err := a.api.CreateSandbox(ctx, a.name, m.Image, nil, m.CPUs, m.MemoryMiB)
	if err != nil {
		return errors.Join(a.fleet.bootFailure(dir, a.name, started, err), a.dispose(ctx), base.Close())
	}
	a.createInProgress = false
	a.fleet.trackRunning(a.name)
	if err := base.Close(); err != nil {
		return err
	}
	if err := verifyCuaDigest(dir, a.name, m.Image); err != nil {
		return err
	}
	terminalProvisioningStage(ctx, "Connecting to the Mac VM")
	if err := g.prepareCuaGuest(ctx, host); err != nil {
		return err
	}
	if err := g.connectCuaSSH(dir, a.name); err != nil {
		return err
	}
	a.proxy = g.cuaSSH
	if m.Xcode != nil {
		if err := g.installXcode(ctx, host); err != nil {
			return err
		}
	}
	if err := g.verify(ctx); err != nil {
		return err
	}
	span.SetAttributes(attribute.String("dagger.mac.verified_os_build", m.MacOSBuild))
	return nil
}

func (a *cuaAllocation) claim(ctx context.Context, dir string) error {
	record := filepath.Join(dir, a.name+".lease")
	lease := &dedicatedMacLease{record: record, owner: record}
	err := lease.withControl(ctx, func() error {
		file, err := os.OpenFile(record, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return errors.Join(err, lease.remove())
		}
		lock := flock.New(record)
		if ok, err := lock.TryLock(); !ok || err != nil {
			return errors.Join(errors.New("reserve a Mac VM name"), err, lock.Close(), lease.remove())
		}
		if err := lease.begin(); err != nil {
			return errors.Join(err, lock.Close(), lease.remove())
		}
		a.lease, a.lock = lease, lock
		recordOwnerTrace(ctx, record)
		return nil
	})
	if err != nil {
		return err
	}
	a.fleet.mu.Lock()
	a.fleet.live[a] = struct{}{}
	a.fleet.mu.Unlock()
	return nil
}

func verifyCuaDigest(dir, name, image string) error {
	_, expected, _ := strings.Cut(image, "@")
	digest, err := os.ReadFile(filepath.Join(dir, "lume", name, ".manifest-digest"))
	if err != nil {
		return fmt.Errorf("read the Mac VM image digest: %w", err)
	}
	if expected == "" || !strings.EqualFold(strings.TrimSpace(string(digest)), expected) {
		return fmt.Errorf("Mac VM image digest does not match %q", expected)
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
	ctx, span := startSpan(ctx, "Delete Mac VM")
	defer endSpan(span, &rerr)
	defer sanitizeMacVMError(&rerr)
	a.proxy.close()
	a.proxy = nil
	if a.keyDir != "" {
		rerr = os.RemoveAll(a.keyDir)
	}
	deleteVM := func() error { return deleteCuaSandbox(ctx, a.api, a.name, a.createInProgress) }
	var err error
	if a.lease == nil {
		err = deleteVM()
	} else {
		err = a.lease.dispose(ctx, deleteVM)
		rerr = errors.Join(rerr, a.lease.idle())
	}
	if err != nil {
		return errors.Join(rerr, err)
	}
	a.disposed = true
	a.fleet.trackDisposed(a.name)
	if a.lock == nil {
		return rerr
	}
	a.fleet.mu.Lock()
	delete(a.fleet.live, a)
	a.fleet.mu.Unlock()
	return errors.Join(rerr, a.lock.Close())
}

// Unlike creation, a restore continues in the daemon when its caller goes
// away. Keep the call open during cancellation so normal cleanup can delete
// the VM after it starts. A separate lock records a lost reply or CLI exit
// without preventing the shared pool from starting a replacement.
func (api *cuaTransport) forkSandbox(ctx context.Context, source, name string) (*CuaRPCSandboxResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pending, err := lockCua(ctx, filepath.Join(api.stateDir, name+".fork"))
	if err != nil {
		return nil, err
	}
	defer pending.Close()
	forkCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-forkCtx.Done():
		case <-time.After(cuaCleanupTimeout):
			cancel()
		}
	})
	defer stop()
	var response CuaRPCSandboxResponse
	request := &CuaRPCForkRequest{Source: source, Name: name}
	err = api.conn.Invoke(forkCtx, cuaSandboxRPC+"ForkSandbox", request, &response)
	switch status.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		return nil, err
	}
	if removeErr := os.Remove(pending.Path()); removeErr != nil {
		return nil, errors.Join(err, removeErr)
	}
	return &response, err
}

func deleteCuaSandbox(ctx context.Context, api *cuaTransport, name string, cancelCreate bool) error {
	if cancelCreate {
		if err := api.CancelCreateSandbox(ctx, name); err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("cancel Mac VM %q: %w", name, err)
		}
	}
	if err := api.DeleteSandbox(ctx, name); err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete Mac VM %q: %w", name, err)
	}
	return nil
}

// A restore may not be visible yet. Retry on later allocations for the
// same interval used for interrupted local clones.
func (api *cuaTransport) reapFork(ctx context.Context, name string) {
	record := filepath.Join(api.stateDir, name+".fork")
	lock := flock.New(record, flock.SetFlag(os.O_RDWR))
	defer lock.Close()
	if ok, _ := lock.TryLock(); !ok {
		return
	}
	// The owner removes this record before unlocking on a normal reply.
	info, err := os.Lstat(record)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	err = api.DeleteSandbox(ctx, name)
	if err == nil || status.Code(err) == codes.NotFound && time.Since(info.ModTime()) >= unsettledLumeCloneAge {
		_ = os.Remove(record)
	}
}

// The OS releases the locks if an interrupted CLI cannot delete its VMs.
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
		if name, ok := strings.CutSuffix(entry.Name(), ".fork"); ok && entry.Type().IsRegular() {
			id, owned := strings.CutPrefix(name, lumeSharedPrefix)
			if !owned {
				id, owned = strings.CutPrefix(name, cuaGuestPrefix)
			}
			if owned && affinityID.MatchString(strings.ToUpper(id)) {
				api.reapFork(ctx, name)
			}
			continue
		}
		name, matched := strings.CutSuffix(entry.Name(), ".lease")
		id, prefix := strings.CutPrefix(name, cuaGuestPrefix)
		if !matched || !prefix || !entry.Type().IsRegular() || !affinityID.MatchString(strings.ToUpper(id)) {
			continue
		}
		record := filepath.Join(dir, entry.Name())
		lease := dedicatedMacLease{record: record, owner: record}
		lock := flock.New(record, flock.SetFlag(os.O_RDWR))
		if ok, _ := lock.TryLock(); !ok {
			_ = lock.Close()
			continue
		}
		_ = lease.dispose(ctx, func() error {
			if err := deleteCuaSandbox(ctx, api, name, true); err != nil {
				return err
			}
			return os.RemoveAll(filepath.Join(dir, name))
		})
		_ = lock.Close()
	}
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
