// Package mac supplies client-owned Macs to the engine from local Cua VMs,
// registered Macs, or user infrastructure configuration.
package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/adrg/xdg"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/internal/userconfig"
	dagtel "github.com/dagger/otel-go"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

//go:embed worker/install.sh
var installWorker string

//go:embed worker/start.sh
var startWorker string

//go:embed worker/cluster.libsonnet
var cluster string

type machine struct {
	Xcode                                                             *xcodeSetup `json:"-"`
	OS, Provider, Arch, Flavor, MacOSVersion, XcodeVersion            string
	Revision, Image, User, IdentityFile, KnownHostsFile, HostKeyAlias string
	MacOSBuild, XcodeBuild, TrustDomain, Network                      string
	RegistrationPin                                                   string `toml:"-" json:",omitempty"`
	Endpoints, Reset                                                  []string
	AllowSystem, AllowRoot, AllowTerminal                             bool
	CacheSystemSnapshots                                              bool
	CPUs                                                              uint32 `json:",omitempty"`
	Memory                                                            string `json:",omitempty"`
	MemoryMiB                                                         uint64 `toml:"-" json:",omitempty"`
	CASSizeMiB                                                        uint32
	DesktopPort                                                       uint16
	managedDefault, privateAction, sharedContainer                    bool
	sharedWorker                                                      bool
	actionStateRoot                                                   bool
}

type Provider struct {
	desktopCredentials DesktopCredentialsHandler
	root               context.Context
	cancel             context.CancelFunc
	host, session      string
	configPath         string
	config             []machine
	configErr          error
	idleGracePeriod    time.Duration
	useDefault         bool
	defaultMac         machine
	defaultErr         error
	tracer             trace.Tracer
	mu                 sync.Mutex
	closed             bool
	active             sync.WaitGroup
	closeOnce          sync.Once
	closeErr           error
	collectSnapshots   sync.Once
	machines           map[string]machine
	cacheMachines      map[string]machine
	snapshots          map[string]snapshotRecord // stopped VM name to environment
	actionStatePins    map[string]*flock.Flock
	preparations       map[string]*preparation
	stagedFiles        map[stagedMacFile]string
	connections        map[string]leaseSocket
	affinities         map[string]*guestAffinity
	sharedPins         map[string]*sharedMacPoolRef
	sharedRoots        sync.Map
	sharedReaper       bool
	hostBlobsEnabled   bool
	hostBlobsOnce      sync.Once
	hostBlobs          *hostBlobStore
	hostBlobsErr       error
	cua                cuaMachines
}

type preparation struct {
	done chan struct{}
	id   string
	err  error
}

type leaseSocket struct {
	ctx         context.Context
	path        string
	desktopPath string
	debug       *failureTerminalLease
	output      *guest
	services    *serviceRelay
	hostBlobs   *hostBlobLease
}

func NewProvider(ctx context.Context, host string) *Provider {
	return newProvider(ctx, host, userconfig.Path(), os.Getenv("DAGGER_CONFIG") != "", xdg.DataHome)
}

// WithDesktopCredentials sets a local callback before the provider is registered.
func (p *Provider) WithDesktopCredentials(handler DesktopCredentialsHandler) *Provider {
	p.desktopCredentials = handler
	return p
}

func newProvider(ctx context.Context, host, path string, explicit bool, dataHome string) *Provider {
	ctx, cancel := context.WithCancel(ctx)
	// Pin the user configuration before any module can request host services.
	config, configErr := readConfig(path)
	p := &Provider{
		root: ctx, cancel: cancel, host: host, session: rand.Text(),
		configPath: path, config: config.Machines, configErr: configErr, idleGracePeriod: config.idleGracePeriod,
		tracer:   trace.SpanFromContext(ctx).TracerProvider().Tracer(instrumentationLibrary),
		machines: make(map[string]machine), snapshots: make(map[string]snapshotRecord),
		cacheMachines: make(map[string]machine), actionStatePins: make(map[string]*flock.Flock),
		preparations: make(map[string]*preparation), connections: make(map[string]leaseSocket),
		affinities: make(map[string]*guestAffinity), sharedPins: make(map[string]*sharedMacPoolRef),
		hostBlobsEnabled: os.Getenv(hostBlobOptIn) == "1",
	}
	if (!explicit || config.Mac.IdleGracePeriod != nil && len(config.Machines) == 0) && configErr == nil {
		p.useDefault = true
		for _, m := range config.Machines {
			if m.OS == "macos" {
				p.useDefault = false
				break
			}
		}
		if p.useDefault {
			p.defaultMac, p.defaultErr = readDefaultMac(dataHome)
		}
	}
	return p
}

func (p *Provider) Register(s *grpc.Server) {
	RegisterMachinesServer(s, p)
	RegisterInteractiveServer(s, p)
	RegisterManagementServer(s, p)
}

// begin joins an operation to the client lifecycle without racing Close.
func (p *Provider) begin(ctx context.Context) (context.Context, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.root.Err() != nil {
		return nil, nil, status.Error(codes.Unavailable, "Mac provider is closed")
	}
	p.active.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.root, cancel)
	return ctx, func() {
		stop()
		cancel()
		p.active.Done()
	}, nil
}

func (p *Provider) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		p.cancel()
		p.active.Wait()
		var group sync.WaitGroup
		slots := make(chan struct{}, 4)
		// Taking a copy also keeps cleanup free to update the affinity map.
		var affinities []string
		for id := range p.affinities {
			affinities = append(affinities, id)
		}
		clean := func(cleanup func() error) {
			slots <- struct{}{}
			group.Go(func() {
				defer func() { <-slots }()
				if err := cleanup(); err != nil {
					p.mu.Lock()
					p.closeErr = errors.Join(p.closeErr, err)
					p.mu.Unlock()
				}
			})
		}
		for _, id := range affinities {
			clean(func() error { return p.releaseAffinity(p.root, id) })
		}
		for _, pin := range p.sharedPins {
			clean(func() error { return pin.release(p.root, true) })
		}
		for _, pin := range p.actionStatePins {
			clean(pin.Close)
		}
		for id, snapshot := range p.snapshots {
			if snapshot.Persistent {
				continue
			}
			clean(func() error {
				if err := (&guest{vm: id, lumeAllocation: snapshot.Allocation}).dispose(p.root); err != nil {
					return fmt.Errorf("remove Mac snapshot %q: %w", id, err)
				}
				return nil
			})
		}
		group.Wait()
		for _, file := range p.stagedFiles {
			p.closeErr = errors.Join(p.closeErr, os.Remove(file))
		}
		p.closeErr = errors.Join(p.closeErr, p.cua.close(p.root))
	})
	return p.closeErr
}

type providerConfig struct {
	Machines []machine
	Mac      struct {
		IdleGracePeriod *string
	}
	idleGracePeriod time.Duration
}

func readConfig(path string) (providerConfig, error) {
	cfg := providerConfig{idleGracePeriod: 30 * time.Second}
	if !filepath.IsAbs(path) {
		return cfg, errors.New("use an absolute path for the Mac user configuration")
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("check Mac configuration: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&022 != 0 {
		return cfg, errors.New("use a regular Mac configuration file writable only by its owner")
	}
	file, err := os.Open(path)
	if err != nil {
		return cfg, fmt.Errorf("open Mac configuration: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return cfg, fmt.Errorf("check open Mac configuration: %w", err)
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm()&022 != 0 {
		return cfg, errors.New("detected a change to the Mac configuration while opening it")
	}
	if _, err := toml.NewDecoder(file).Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("read Mac configuration: %w", err)
	}
	if cfg.Mac.IdleGracePeriod != nil {
		grace, err := time.ParseDuration(*cfg.Mac.IdleGracePeriod)
		if err != nil || grace < 0 {
			return cfg, errors.New("configure mac.idleGracePeriod as a non-negative duration, such as \"30s\"")
		}
		cfg.idleGracePeriod = grace
	}
	return cfg, nil
}

func (m machine) validate() error {
	if m.Arch != "arm64" && m.Arch != "x86_64" {
		return errors.New("configure arch as arm64 or x86_64")
	}
	for _, keyPath := range []string{m.IdentityFile, m.KnownHostsFile} {
		if keyPath != "" && !filepath.IsAbs(keyPath) {
			return errors.New("configure absolute paths for Mac SSH keys and known hosts")
		}
	}
	switch m.Provider {
	case "lume":
		if m.Image == "" || strings.HasPrefix(m.Image, "-") || m.User == "" || strings.HasPrefix(m.User, "-") {
			return errors.New("configure a stopped image and SSH user for Lume")
		}
	case "ssh":
		if len(m.Endpoints) == 0 || len(m.Reset) == 0 || m.Reset[0] == "" {
			return errors.New("SSH pools require endpoints and a reset command on the Mac")
		}
	case "cua":
		if m.Arch != "arm64" || m.Image == "" || m.Revision == "" || m.MacOSBuild == "" {
			return errors.New("use a supported Apple silicon macOS image with the managed Mac VM provider")
		}
	default:
		return fmt.Errorf("unsupported Mac provider %q", m.Provider)
	}
	return nil
}

func (p *Provider) Resolve(ctx context.Context, req *Requirements) (*Environment, error) {
	return p.resolve(ctx, req, false)
}

func (p *Provider) ResolveCache(ctx context.Context, req *Requirements) (*Environment, error) {
	return p.resolve(ctx, req, true)
}

func (p *Provider) resolve(ctx context.Context, req *Requirements, cacheOnly bool) (_ *Environment, rerr error) {
	name := "Resolve Mac environment"
	var opts []trace.SpanStartOption
	if cacheOnly {
		name = "Resolve Mac cache identity"
		opts = append(opts, dagtel.Internal())
	}
	ctx, span := p.startRPC(ctx, name, opts...)
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if p.configErr != nil {
		return nil, p.configErr
	}
	machines := p.config
	if p.useDefault {
		if req.GetPrivateMachine() && supportsCuaHost() {
			machines = []machine{managedDefaultMac()}
		} else {
			m, err := p.resolveDefaultMac(ctx, cacheOnly)
			if err != nil {
				return nil, err
			}
			machines = []machine{m}
		}
	}
	var cuaErr error
	var directSSH bool
	for _, m := range machines {
		if m.OS != "macos" || req.Flavor != "" && m.Flavor != req.Flavor {
			continue
		}
		if req.GetPrivateMachine() && m.Provider == "ssh" {
			directSSH = true
			continue
		}
		if m.Provider == "cua" && m.Arch == "" {
			m.Arch = "arm64"
		}
		if req.Arch != "" && m.Arch != req.Arch {
			continue
		}
		if m.Provider == "cua" {
			var err error
			m, err = m.resolveCua(ctx, req)
			if err != nil {
				cuaErr = err
				continue
			}
		} else if req.MacosVersion != "" && m.MacOSVersion != req.MacosVersion || req.XcodeVersion != "" && m.XcodeVersion != req.XcodeVersion {
			continue
		}
		return p.environment(ctx, m, cacheOnly, req.PrivateMachine)
	}
	if cuaErr != nil {
		return nil, cuaErr
	}
	if directSSH {
		return nil, status.Error(codes.FailedPrecondition, "MacContainer requires a disposable VM. Configure a managed Mac VM or Lume host")
	}
	if p.useDefault {
		if errors.Is(p.defaultErr, errNoPreparedDefaultMac) {
			return nil, status.Errorf(codes.NotFound, "the default managed Mac VM uses arch %q and flavor %q", "arm64", "default")
		}
		return nil, status.Errorf(codes.NotFound, "the prepared default Mac does not match arch %q, flavor %q, macOS %q, Xcode %q", req.Arch, req.Flavor, req.MacosVersion, req.XcodeVersion)
	}
	return nil, fmt.Errorf("no matching [[machines]] in %s for arch %q, flavor %q, macOS %q, Xcode %q", p.configPath, req.Arch, req.Flavor, req.MacosVersion, req.XcodeVersion)
}

func (p *Provider) environment(ctx context.Context, m machine, cacheOnly, private bool) (*Environment, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	scope, rev := p.session, ""
	if m.stableRevision(p.host) {
		scope, rev = p.host, m.Revision
	}
	if m.Provider == "cua" {
		scope, rev = "cua", m.Revision
	}
	if cacheOnly && rev == "" {
		return nil, status.Error(codes.FailedPrecondition, "no stable revision for the selected Mac")
	}
	identity := []any{scope, m, cluster, installWorker, startWorker}
	if private && runtime.GOOS == "darwin" {
		cli, err := nestedCLI()
		if err != nil {
			return nil, fmt.Errorf("resolve Mac VM CLI: %w", err)
		}
		identity = append(identity, cli.digest)
	}
	if m.Provider == "cua" {
		identity = append(identity, configureCuaSSH, m.managedDefault)
		if private && !m.allowsPrivateRoot() {
			// An older checkpoint for this configuration lacks the provider's
			// scoped administrator credentials.
			identity = append(identity, "cua-private-setup-v1")
		}
	}
	data, err := json.Marshal(identity)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("%x", sha256.Sum256(data))
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(machineAttributes(m)...)
	span.SetAttributes(attribute.Bool("dagger.mac.stable_base", rev != ""))
	var stateScope string
	if private {
		stateScope = p.actionStateScope(m)
	}
	p.mu.Lock()
	if !cacheOnly {
		p.machines[id] = m
	}
	if stateScope != "" {
		p.cacheMachines[id] = m
	}
	p.mu.Unlock()
	privateMachine := m.Provider == "cua" || m.Provider == "lume"
	return &Environment{
		Id: id, Snapshot: m.Provider == "lume", Arch: m.Arch,
		MacosBuild: m.MacOSBuild, XcodeBuild: m.XcodeBuild, Revision: rev,
		CaptureMachine: m.supportsActionCapture(p.host), PrivateMachine: privateMachine,
		ActionStateScope: stateScope, RootAllowed: privateMachine && m.allowsPrivateRoot(),
	}, nil
}

func managedDefaultMac() machine {
	return machine{OS: "macos", Provider: "cua", Arch: "arm64", Flavor: "default", AllowTerminal: true, managedDefault: true}
}

func (p *Provider) resolveDefaultMac(ctx context.Context, cacheOnly bool) (machine, error) {
	if errors.Is(p.defaultErr, errNoPreparedDefaultMac) {
		if supportsCuaHost() {
			return managedDefaultMac(), nil
		}
		return machine{}, status.Error(codes.FailedPrecondition, "the managed Mac VM provider requires Apple silicon macOS")
	}
	if p.defaultErr != nil {
		return machine{}, fmt.Errorf("read the default Mac registration: %w", p.defaultErr)
	}
	p.mu.Lock()
	m := p.defaultMac
	p.mu.Unlock()
	if m.Arch != "" {
		return m, nil
	}
	if cacheOnly {
		return machine{}, status.Error(codes.FailedPrecondition, "no registered Mac platform metadata")
	}
	m, err := m.probeDefaultMac(ctx)
	if err != nil {
		return m, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.defaultMac.Arch == "" {
		p.defaultMac = m
	}
	return p.defaultMac, nil
}

func (p *Provider) lookup(environment, state string) (machine, string, error) {
	p.mu.Lock()
	m, ok := p.machines[environment]
	record, found := p.snapshots[state]
	p.mu.Unlock()
	if !ok {
		return m, "", status.Error(codes.FailedPrecondition, "unknown Mac environment")
	}
	if state == "" {
		return m, m.Image, nil
	}
	if found && record.Environment == environment {
		if record.RequiresRoot && !m.allowsPrivateRoot() {
			return m, "", actionRootDenied()
		}
		m.actionStateRoot = record.RequiresRoot
		return m, state, nil
	}
	if m.supportsActionCapture(p.host) {
		_, record, err := findCapturedActionState(m, environment, state)
		if err == nil {
			m.actionStateRoot = record.RequiresRoot
			return m, state, nil
		}
		if status.Code(err) != codes.NotFound {
			return m, "", err
		}
	}
	return m, "", status.Error(codes.NotFound, "unknown prepared Mac state")
}

func (p *Provider) Prepare(ctx context.Context, r *Preparation) (_ *State, rerr error) {
	ctx, span := p.startRPC(ctx, "Prepare Mac state")
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	m, parent, err := p.lookup(r.Environment, r.Parent)
	if err != nil {
		return nil, err
	}
	if m.Provider != "lume" {
		return nil, status.Error(codes.Unimplemented, "this Mac requires reset and replay")
	}
	if err := p.checkOperation(m, r.Environment, r.Command); err != nil {
		return nil, err
	}
	m.actionStateRoot = m.actionStateRoot || r.Command.Root
	if r.Parent != "" && p.snapshotRecord(r.Parent).Environment == "" {
		_, lock, err := lockCapturedActionState(ctx, m, r.Environment, r.Parent, false)
		if err != nil {
			return nil, err
		}
		defer lock.Close()
	}
	key, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if p.permitsDurablePreparation(m, r) {
		return p.prepareDurable(ctx, m, parent, r, key)
	}
	for {
		p.mu.Lock()
		saved, ok := p.preparations[string(key)]
		if !ok {
			saved = &preparation{done: make(chan struct{})}
			p.preparations[string(key)] = saved
			p.mu.Unlock()
			var g *guest
			g, saved.err = p.capture(ctx, m, parent, r, "")
			if saved.err == nil {
				saved.id = g.vm
				p.recordSnapshot(saved.id, snapshotRecord{Environment: r.Environment, Allocation: g.lumeAllocation, RequiresRoot: m.actionStateRoot})
			}
			p.mu.Lock()
			if saved.err != nil {
				delete(p.preparations, string(key))
			}
			close(saved.done)
			p.mu.Unlock()
			return &State{Id: saved.id}, saved.err
		}
		p.mu.Unlock()
		select {
		case <-saved.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if saved.err != nil {
			return nil, saved.err
		}
		err := requireStoppedVM(ctx, saved.id)
		code := status.Code(err)
		if err == nil {
			span.SetAttributes(attribute.Bool("dagger.mac.snapshot_reused", true))
		}
		if code != codes.NotFound && code != codes.FailedPrecondition {
			return &State{Id: saved.id}, err
		}
		var discarded *lumeAllocation
		p.mu.Lock()
		if p.preparations[string(key)] == saved {
			delete(p.preparations, string(key))
			if code == codes.NotFound {
				discarded = p.snapshots[saved.id].Allocation
				delete(p.snapshots, saved.id)
			}
		}
		p.mu.Unlock()
		if discarded != nil {
			if err := discarded.lease.dispose(ctx, func() error { return nil }); err != nil {
				return nil, errors.Join(err, discarded.close())
			}
			if err := discarded.close(); err != nil {
				return nil, err
			}
		}
	}
}

func (p *Provider) capture(ctx context.Context, m machine, parent string, r *Preparation, name string) (_ *guest, rerr error) {
	ctx, span := startSpan(ctx, "Capture Mac snapshot")
	defer endSpan(span, &rerr)
	g, err := p.bootDedicatedLume(ctx, m, parent, name)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, g.dispose(ctx))
		}
	}()
	if err := p.runOperation(ctx, g, r.Environment, r.Command); err != nil {
		return nil, err
	}
	if err := g.verify(ctx); err != nil {
		return nil, err
	}
	if err := g.shutdown(ctx); err != nil {
		return nil, err
	}
	if err := g.dedicatedLease().preserveSnapshot(ctx); err != nil {
		return nil, err
	}
	g.gateway.close()
	return g, nil
}

func (p *Provider) allocate(ctx context.Context, environment, state string, replay []*Command, exclusive bool) (_ *guest, rerr error) {
	return p.allocateMachine(ctx, environment, state, replay, exclusive, false)
}

func (p *Provider) allocateMachine(ctx context.Context, environment, state string, replay []*Command, exclusive, private bool) (_ *guest, rerr error) {
	ctx, span := startSpan(ctx, "Acquire Mac", dagtel.Passthrough())
	defer endSpan(span, &rerr)
	m, parent, err := p.lookup(environment, state)
	if err != nil {
		return nil, err
	}
	var actionStateCatalog snapshotCatalog
	if state != "" && p.snapshotRecord(state).Environment == "" {
		ref, lock, err := lockCapturedActionState(ctx, m, environment, state, false)
		if err != nil {
			return nil, err
		}
		defer lock.Close()
		actionStateCatalog = ref.catalog
		private = true
	}
	m.privateAction = private
	span.SetAttributes(machineAttributes(m)...)
	span.SetAttributes(attribute.Bool("dagger.mac.exclusive_requested", exclusive), attribute.Int("dagger.mac.replay_steps", len(replay)))
	for _, cmd := range replay {
		if err := p.checkOperation(m, environment, cmd); err != nil {
			return nil, err
		}
		m.actionStateRoot = m.actionStateRoot || cmd.Root
	}
	var g *guest
	switch m.Provider {
	case "lume":
		g, err = p.bootDedicatedLume(ctx, m, parent, "")
	case "cua":
		g, err = p.cua.bootFromActionState(ctx, m, state, actionStateCatalog)
	default:
		g, err = m.reserve(ctx, environment, exclusive || len(replay) > 0)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, g.release(ctx))
		}
	}()
	for _, cmd := range replay {
		if err := p.runOperation(ctx, g, environment, cmd); err != nil {
			return nil, err
		}
	}
	if len(replay) > 0 {
		if err := g.verify(ctx); err != nil {
			return nil, err
		}
	}
	return g, nil
}

type streamResult[T any] struct {
	value T
	err   error
}

func receive[T any](ctx context.Context, recv func() (T, error)) (T, error) {
	result := make(chan streamResult[T], 1)
	go func() {
		value, err := recv()
		result <- streamResult[T]{value, err}
	}()
	select {
	case r := <-result:
		return r.value, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func send(ctx context.Context, fn func() error) error {
	_, err := receive(ctx, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

func waitForRelease[T any](ctx context.Context, recv func() (T, error)) error {
	_, err := receive(ctx, recv)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return status.Error(codes.InvalidArgument, "unexpected message on an active Mac lease")
	}
	return err
}

//nolint:gocyclo // The lease owns the VM and releases resources in reverse order on every exit.
func (p *Provider) Lease(stream Machines_LeaseServer) (rerr error) {
	ctx, span := p.startRPC(stream.Context(), "Mac worker lease", dagtel.Passthrough())
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	r, err := receive(ctx, stream.Recv)
	if err != nil {
		return err
	}
	if err := validateSecrets(r.Secrets); err != nil {
		return err
	}
	if err := validateServiceBindings(r); err != nil {
		return err
	}
	if err := validateNestedSession(r.NestedSessionToken, r.NestedSessionClientId, r.PrivateMachine); err != nil {
		return err
	}
	if r.PrivateMachine || r.CaptureMachine || r.Root {
		if err := p.checkPrivateLease(r); err != nil {
			return err
		}
	}
	use := guestBatch
	if len(r.Secrets) > 0 {
		use = guestSecret
	}
	var g *guest
	var releaseGuest func() error
	var released bool
	m, useShared := p.sharedMachine(ctx, r)
	workspaceRoot := sharedContainerRequestRoot(ctx)
	var workspaceBusy bool
	if useShared && m.sharedContainer && r.State == "" {
		unlock, _ := p.tryLockWorkspace(r.Environment, workspaceRoot)
		workspaceBusy = unlock == nil
		if unlock != nil {
			defer unlock()
		}
	}
	switch {
	case useShared && workspaceBusy:
		if err := nestedWorkspaceConflict(ctx); err != nil {
			return err
		}
		// Identical roots cannot coexist in one VM. Keep the same isolated
		// execution policy for this command on a disposable VM.
		g, err = p.cua.boot(ctx, m)
		if err != nil {
			return err
		}
		defer func() { rerr = errors.Join(rerr, g.release(ctx)) }()
	case useShared:
		var ref *sharedMacPoolRef
		switch m.Provider {
		case "lume":
			g, ref, err = p.acquireSharedLume(ctx, r.Environment, r.State)
		case "cua":
			var releaseRoot func()
			g, ref, releaseRoot, err = p.acquireSharedCuaWorkspace(ctx, m, r.Environment, r.State, workspaceRoot)
			if releaseRoot != nil {
				defer releaseRoot()
			}
		}
		if err != nil {
			return err
		}
		defer func() {
			workerCleanup := g.sharedContainer != nil && !g.sharedContainer.retire &&
				(g.sharedContainer.workerReady || g.sharedContainer.workerBusy)
			clean := rerr == nil && ctx.Err() == nil
			if !clean && !workerCleanup {
				rerr = errors.Join(rerr, ref.fence(ctx))
			}
			cleanup := g.release(ctx)
			rerr = errors.Join(rerr, cleanup, ref.release(ctx, cleanup == nil && (clean || workerCleanup)))
		}()
	default:
		if r.PrivateMachine || r.CaptureMachine || r.Root {
			g, err = p.allocateMachine(ctx, r.Environment, r.State, r.Replay, true, true)
			releaseGuest = func() error { return g.release(ctx) }
		} else {
			ctx, g, releaseGuest, err = p.acquireGuest(ctx, r.Environment, r.State, r.Replay, r.Exclusive || use == guestSecret, r.Affinity, use)
		}
		if err != nil {
			return err
		}
		defer func() {
			if !released {
				rerr = errors.Join(rerr, releaseGuest())
			}
		}()
	}
	if useShared {
		header := metadata.Pairs(SharedLeaseHeader, "1")
		if m.sharedContainer {
			if err := g.prepareSharedContainer(ctx, workspaceRoot); err != nil {
				return err
			}
			header.Set(SharedContainerHeader, "1")
		}
		if err := stream.SetHeader(header); err != nil {
			return err
		}
	}
	state := r.State
	if state == "" {
		state = r.Environment
	}
	if g.config.usesScopedCuaRoot() && !g.config.sharedContainer {
		if err := g.configureActionRoot(ctx, r.Root); err != nil {
			return err
		}
	}
	if err := g.start(ctx, state, r.Secrets); err != nil {
		return err
	}
	header := metadata.MD{}
	if vm := g.vmName(); vm != "" {
		dispatch := "new"
		if g.vmReused {
			dispatch = "reused"
		}
		header.Set(MacVMHeader, vm)
		header.Set(MacVMDispatchHeader, dispatch)
	}
	if g.sharedContainer != nil && g.sharedContainer.workerSlot != "" {
		header.Set(SharedWorkerSlotHeader, g.sharedContainer.workerSlot)
		header.Set(SharedWorkerSlotsHeader, strconv.Itoa(sharedWorkerSlots))
	}
	if len(header) > 0 {
		if err := stream.SetHeader(header); err != nil {
			return err
		}
	}
	nested := r.NestedSessionToken != ""
	services, err := g.startServiceRelay(ctx, r.ServiceEndpoints, r.Root, nested)
	if err != nil {
		return err
	}
	if services != nil {
		defer func() {
			cleanup := services.stop()
			if cleanup != nil && g.sharedContainer != nil {
				g.sharedContainer.retire = true
			}
			rerr = errors.Join(rerr, cleanup)
		}()
		if err := stream.SetHeader(metadata.Pairs(ServiceBindingHeader, "1")); err != nil {
			return err
		}
		if len(r.ServiceEndpoints) > 0 {
			if err := stream.SetHeader(metadata.Pairs(ServiceBindingNamesHeader, "1")); err != nil {
				return err
			}
		}
	}
	if nested {
		if err := g.stageNestedSession(ctx, r.NestedSessionToken, r.NestedSessionClientId, services.nestedPort, len(r.Secrets) != 0); err != nil {
			return err
		}
		defer func() {
			if !released {
				cleanup := g.stopNestedSession(ctx, r.Root)
				if cleanup != nil && g.sharedContainer != nil {
					g.sharedContainer.retire = true
				}
				rerr = errors.Join(rerr, cleanup)
			}
		}()
	}
	if err := advertisePrivateLease(ctx, stream, g, r); err != nil {
		return err
	}
	debug, err := failureTerminalForLease(ctx, stream, g, r)
	if err != nil {
		return err
	}
	hostBlobs := p.openHostBlobLease(ctx, r, g)
	if hostBlobs != nil {
		defer hostBlobs.close()
		if err := stream.SetHeader(metadata.Pairs(HostBlobsHeader, "1")); err != nil {
			return err
		}
	}
	connCtx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	socket := leaseSocket{ctx: connCtx, path: g.socket, debug: debug, services: services, hostBlobs: hostBlobs}
	if allowsLiveOutput(r) {
		socket.output = g
	}
	p.connections[g.id] = socket
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.connections, g.id)
		var terminalDone <-chan struct{}
		if debug != nil {
			terminalDone = debug.done
		}
		p.mu.Unlock()
		cancel()
		if terminalDone != nil {
			select {
			case <-terminalDone:
			case <-time.After(5 * time.Second):
			}
		}
	}()
	ready := &LeaseResponse{Id: g.id}
	if services != nil {
		ready.ServiceEndpoints = services.endpoints
	}
	if use == guestSecret {
		ready.SecretFile = g.dir + "/secrets"
	}
	if nested {
		ready.SecretFile = g.nestedSessionEnv()
		ready.NestedSessionPort = services.nestedPort
	}
	if err := send(ctx, func() error { return stream.Send(ready) }); err != nil {
		return err
	}
	if g.sharedContainer != nil && g.sharedContainer.workerSlot != "" {
		g.sharedContainer.workerReady = true
	}
	if r.CaptureMachine {
		return p.commitMachineState(ctx, stream, g, r, func() error {
			released = true
			return releaseGuest()
		})
	}
	return waitForRelease(ctx, stream.Recv)
}

func (p *Provider) sharedMachine(ctx context.Context, r *LeaseRequest) (machine, bool) {
	if r.Exclusive || r.CaptureMachine || r.Root || r.Affinity != "" || len(r.Secrets) != 0 || len(r.Replay) != 0 {
		return machine{}, false
	}
	if !slices.Equal(metadata.ValueFromIncomingContext(ctx, SafeReuseHeader), []string{"1"}) {
		return machine{}, false
	}
	m, _, err := p.lookup(r.Environment, r.State)
	if r.PrivateMachine {
		// CoreSimulator writes outside the workspace. A runtime can come
		// from the host configuration or a module's withSystemExec snapshot.
		if m.Xcode != nil && (m.Xcode.SimulatorRuntime != "" || r.State != "") {
			return machine{}, false
		}
		if err != nil || m.Provider != "cua" || (r.State != "" && p.snapshotRecord(r.State).Environment != "") ||
			sharedContainerRequestRoot(ctx) == "" ||
			len(metadata.ValueFromIncomingContext(ctx, DebugWorkspaceHeader)) != 0 {
			return machine{}, false
		}
		m.privateAction, m.sharedContainer = true, true
		m.sharedWorker = slices.Equal(metadata.ValueFromIncomingContext(ctx, SharedWorkerSlotHeader), []string{"1"})
		return m, true
	}
	if r.State != "" && p.snapshotRecord(r.State).Environment == "" {
		return machine{}, false
	}
	return m, err == nil && (m.Provider == "lume" || m.Provider == "cua" && !m.AllowRoot)
}

func sharedContainerRequestRoot(ctx context.Context) string {
	roots := metadata.ValueFromIncomingContext(ctx, SharedContainerHeader)
	if len(roots) != 1 || !ValidContainerRoot(roots[0]) {
		return ""
	}
	return roots[0]
}

func (p *Provider) Connect(stream Machines_ConnectServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	ids := md.Get(LeaseHeader)
	if len(ids) != 1 {
		return status.Error(codes.InvalidArgument, "missing Mac lease ID")
	}
	desktop := md.Get(DesktopStreamHeader)
	channels := md.Get(OutputChannelHeader)
	hostBlob := len(md.Get(HostBlobHeader)) != 0 || len(md.Get(HostBlobDigestHeader)) != 0 || len(md.Get(HostBlobSizeHeader)) != 0
	if hostBlob && (len(desktop) != 0 || len(channels) != 0) {
		return status.Error(codes.InvalidArgument, "Mac host blob transfer requires its own connection")
	}
	if len(desktop) != 0 && (!slices.Equal(desktop, []string{"1"}) || len(channels) != 0) {
		return status.Error(codes.InvalidArgument, "invalid Mac desktop stream mode")
	}
	p.mu.Lock()
	socket, ok := p.connections[ids[0]]
	p.mu.Unlock()
	if !ok || socket.ctx.Err() != nil {
		return status.Error(codes.NotFound, "unknown or released Mac lease")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	stop := context.AfterFunc(socket.ctx, cancel)
	defer stop()
	if hostBlob {
		if socket.hostBlobs == nil {
			return status.Error(codes.FailedPrecondition, "this Mac lease does not support host blob transfers")
		}
		return socket.hostBlobs.transfer(ctx, md, stream)
	}
	if len(channels) != 0 {
		if len(channels) != 1 || !slices.Contains([]string{"cpu", "stdout", "stderr"}, channels[0]) {
			return status.Error(codes.InvalidArgument, "invalid Mac command output channel")
		}
		if socket.output == nil {
			return status.Error(codes.FailedPrecondition, "live output requires a private Mac action without secrets")
		}
		return socket.output.watchOutput(ctx, channels[0], stream)
	}
	path := socket.path
	if len(desktop) != 0 {
		path = socket.desktopPath
		if path == "" {
			return status.Error(codes.FailedPrecondition, "a Mac desktop stream requires a desktop lease")
		}
	} else if path == "" {
		return status.Error(codes.FailedPrecondition, "this Mac lease does not provide a command stream")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if len(desktop) != 0 {
		if err := send(ctx, func() error { return stream.SendHeader(metadata.Pairs(DesktopStreamHeader, "1")) }); err != nil {
			return err
		}
	}
	return send(ctx, func() error { return sshforward.Copy(ctx, conn, stream, nil) })
}

type guest struct {
	config                   machine
	parent                   *guest // retained allocation for this operation
	gateway                  *lumeGateway
	lumeAllocation           *lumeAllocation
	cuaAllocation            *cuaAllocation
	cuaSSH                   *cuaSSHProxy
	controlDir               string // private to one shared VM and provider
	sharedContainer          *sharedContainerUser
	id, endpoint, vm, socket string
	dir, localDir            string
	tunnel                   *exec.Cmd
	tunnelDone               chan struct{}
	tunnelErr                error
	shared                   bool
	vmReused                 bool
}

func newGuest(m machine) *guest {
	id := rand.Text()
	return &guest{config: m, id: id, dir: "/private/tmp/dagger-mac-" + id}
}

func (g *guest) vmName() string {
	if g.parent != nil {
		return g.parent.vm
	}
	return g.vm
}

func run(ctx context.Context, input io.Reader, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = input
	// Keep the caller's arguments and stdin out of errors. They can contain secrets.
	data, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(data)), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func argv(args []string) string {
	quoted := make([]string, len(args))
	for i, s := range args {
		quoted[i] = quote(s)
	}
	return strings.Join(quoted, " ")
}

func (g *guest) sshOptions() ([]string, error) {
	return g.sshOptionsAt(g.endpoint)
}

func (g *guest) sshOptionsAt(endpoint string) ([]string, error) {
	opts := []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ForwardAgent=no", "-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3"}
	m := g.config
	if m.RegistrationPin != "" {
		if err := m.verifyRegistrationPin(); err != nil {
			return nil, err
		}
		opts = append([]string{"-F", "none", "-o", "IdentityAgent=none", "-o", "GlobalKnownHostsFile=none", "-o", "UpdateHostKeys=no", "-o", "VerifyHostKeyDNS=no"}, opts...)
	}
	if g.sharedContainer != nil && g.sharedContainer.identityDir != "" && endpoint != g.providerEndpoint() {
		opts = append(opts, "-o", "IdentityFile="+filepath.Join(g.sharedContainer.identityDir, "key"), "-o", "IdentitiesOnly=yes")
	} else if m.IdentityFile != "" {
		if m.RegistrationPin != "" {
			opts = append(opts, "-o", "IdentityFile="+bootstrapSSHPath(m.IdentityFile))
		} else {
			opts = append(opts, "-i", m.IdentityFile)
		}
		opts = append(opts, "-o", "IdentitiesOnly=yes")
	}
	if m.HostKeyAlias != "" {
		opts = append(opts, "-o", "HostKeyAlias="+m.HostKeyAlias)
	}
	if m.KnownHostsFile != "" {
		knownHosts := m.KnownHostsFile
		if m.RegistrationPin != "" {
			knownHosts = bootstrapSSHPath(knownHosts)
		}
		opts = append(opts, "-o", "UserKnownHostsFile="+knownHosts)
	}
	return opts, nil
}
func (g *guest) run(ctx context.Context, cmd string, stdin io.Reader) (string, error) {
	return g.runAt(ctx, g.endpoint, cmd, stdin)
}

func (g *guest) runAt(ctx context.Context, endpoint, cmd string, stdin io.Reader) (string, error) {
	// Client locales such as C.UTF-8 need not exist on macOS. Set the locale
	// before running VM tools, including the worker integrity checks.
	opts, err := g.sshOptionsAt(endpoint)
	if err != nil {
		return "", err
	}
	if g.controlDir != "" && endpoint == g.providerEndpoint() {
		// Only command channels may reuse this login. Forwarding processes
		// own their listeners and must close them when their leases end.
		opts = append([]string{"-o", "ControlMaster=auto", "-o", "ControlPersist=30s", "-o", "ControlPath=" + filepath.Join(g.controlDir, "%C")}, opts...)
	}
	return run(ctx, stdin, g.sshProgram(), append(opts, "--", endpoint, "export LC_ALL=C LANG=C; "+cmd)...)
}

func (g *guest) sshProgram() string {
	if g.config.Provider == "cua" {
		return "/usr/bin/ssh"
	}
	return "ssh"
}
func (m machine) checkSystem(cmd *Command) error {
	if !m.AllowSystem || cmd == nil || len(cmd.Args) == 0 || cmd.Args[0] == "" {
		return errors.New("system preparation requires allowSystem and a command")
	}
	for _, arg := range cmd.Args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("invalid null byte in a Mac system command argument")
		}
	}
	if cmd.Root && !m.AllowRoot {
		return errors.New("root system preparation requires allowRoot")
	}
	return nil
}
func (g *guest) system(ctx context.Context, cmd *Command) (rerr error) {
	ctx, span := startSpan(ctx, "Run Mac system command")
	defer endSpan(span, &rerr)
	args := cmd.Args
	if cmd.Root {
		args = append([]string{"sudo", "-n", "--"}, args...)
	}
	_, err := g.runOnLease(ctx, argv(args), nil)
	return err
}
func (m machine) verifyScript() string {
	script := "test \"$(uname -s)\" = Darwin && test \"$(uname -m)\" = " + quote(m.Arch)
	if v := m.MacOSVersion; v != "" {
		script += " && test \"$(sw_vers -productVersion)\" = " + quote(v)
	}
	if v := m.MacOSBuild; v != "" {
		script += " && test \"$(sw_vers -buildVersion)\" = " + quote(v)
	}
	if v := m.XcodeVersion; v != "" {
		script += " && test \"$(xcodebuild -version | head -1)\" = " + quote("Xcode "+v)
	}
	if v := m.XcodeBuild; v != "" {
		script += " && test \"$(xcodebuild -version | tail -1)\" = " + quote("Build version "+v)
	}
	return script
}

func (g *guest) verify(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Verify Mac environment")
	defer endSpan(span, &rerr)
	if _, err := g.run(ctx, g.config.verifyScript(), nil); err != nil {
		return fmt.Errorf("verify Mac architecture and toolchain: %w", err)
	}
	return nil
}

func (m machine) boot(ctx context.Context, parent, name string, onCloned func() error) (_ *guest, rerr error) {
	if err := requireStoppedVM(ctx, parent); err != nil {
		return nil, err
	}
	g := newGuest(m)
	journal, err := openLumeAllocationJournal()
	if err != nil {
		return nil, err
	}
	journal.reap(ctx)
	if name == "" {
		g.lumeAllocation, err = journal.begin(ctx)
		if err != nil {
			return nil, err
		}
		name = g.lumeAllocation.vm
	}
	g.vm = name
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, g.dispose(ctx))
		}
	}()
	cloneCtx, cancel := context.WithTimeout(ctx, unsettledLumeCloneAge)
	defer cancel()
	if err := g.clone(cloneCtx, parent); err != nil {
		return nil, err
	}
	if g.lumeAllocation != nil {
		if err := g.lumeAllocation.cloned(); err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = g.lumeAllocation.lease.watchBoot(ctx)
		defer cancel()
	}
	if onCloned != nil {
		if err := onCloned(); err != nil {
			return nil, err
		}
	}
	if err := g.bootLume(ctx); err != nil {
		return nil, err
	}
	if g.lumeAllocation != nil {
		if err := g.lumeAllocation.lease.ready(ctx); err != nil {
			return nil, err
		}
	}
	return g, nil
}

var envName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func validateSecrets(secrets map[string]string) error {
	for name, val := range secrets {
		if !envName.MatchString(name) || strings.ContainsRune(val, 0) {
			return status.Error(codes.InvalidArgument, "invalid Mac secret environment variable")
		}
	}
	return nil
}

func (g *guest) start(ctx context.Context, state string, secrets map[string]string) (rerr error) {
	ctx, span := startSpan(ctx, "Start Mac worker")
	defer endSpan(span, &rerr)
	if vm := g.vmName(); vm != "" {
		span.SetAttributes(attribute.String("dagger.mac.vm", vm))
	}
	if g.config.sharedWorker && g.sharedContainer != nil && g.parent != nil {
		return g.startPersistentWorker(ctx)
	}
	// Secrets travel over SSH stdin, outside the REAPI command and CAS.
	var script strings.Builder
	script.WriteString("set -eu\numask 077\n")
	worker := startWorker
	if g.sharedContainer != nil {
		script.WriteString("cd " + quote(g.dir) + "\nexport TMPDIR=" + quote(g.dir+"/tmp") + "\n")
		worker = strings.ReplaceAll(worker, "$HOME/Library/Caches/dagger/mac-worker-v1", sharedContainerWorkerDir)
	} else {
		script.WriteString("mkdir " + quote(g.dir) + "\ncd " + quote(g.dir) + "\n" + installWorker + "\n")
	}
	script.WriteString("cat > cluster.libsonnet <<'DAGGER_CLUSTER'\n" + cluster + "\nDAGGER_CLUSTER\n")
	for name, val := range secrets {
		script.WriteString("printf '%s\\n' " + quote("export "+name+"="+quote(val)) + " >> secrets\n")
	}
	if g.config.CASSizeMiB != 0 {
		fmt.Fprintf(&script, "export DAGGER_MAC_CAS_MIB=%d\n", g.config.CASSizeMiB)
	}
	script.WriteString("export MAC_STATE=" + quote(state) + "\n" + worker)
	if _, err := g.runOnLease(ctx, "/bin/sh -s", strings.NewReader(script.String())); err != nil {
		return fmt.Errorf("start Mac worker: %w", err)
	}
	return g.openTunnel(ctx, g.dir+"/api")
}

func (g *guest) openTunnel(ctx context.Context, target string) error {
	return g.openTunnelAt(ctx, g.endpoint, target)
}

func (g *guest) openTunnelAt(ctx context.Context, endpoint, target string) error {
	temp := ""
	if g.config.Provider == "cua" {
		temp = "/private/tmp"
	}
	dir, err := os.MkdirTemp(temp, "dagger-mac-")
	if err != nil {
		return err
	}
	g.localDir = dir
	g.socket = filepath.Join(dir, "api")
	// Darwin's per-user temporary directory can exceed the UNIX socket path limit.
	if len(g.socket) > 95 {
		return errors.New("temporary socket path too long; set TMPDIR to a shorter directory")
	}
	ready := g.socket
	forwards := []string{g.socket + ":" + target}
	if g.config.sharedWorker && g.sharedContainer != nil && g.parent != nil {
		ready = filepath.Join(dir, "gate")
		forwards = append(forwards, ready+":"+sharedGuestWorkerRoot+"/admin/gate")
	}
	if err := g.startTunnel(endpoint, forwards...); err != nil {
		return err
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(ready); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.tunnelDone:
			if g.tunnelErr != nil {
				return fmt.Errorf("lost the Mac SSH tunnel during startup: %w", g.tunnelErr)
			}
			return errors.New("lost the Mac SSH tunnel during startup")
		case <-deadline.C:
			return errors.New("timed out opening Mac SSH tunnel")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (g *guest) startTunnel(endpoint string, forwards ...string) error {
	opts, err := g.sshOptionsAt(endpoint)
	if err != nil {
		return err
	}
	opts = append([]string{"-o", "ClearAllForwardings=no"}, opts...)
	opts = append(opts, "-o", "ExitOnForwardFailure=yes")
	for _, forward := range forwards {
		opts = append(opts, "-L", forward)
	}
	opts = append(opts, "-N", "--", endpoint)
	cmd := exec.Command(g.sshProgram(), opts...)
	if err := cmd.Start(); err != nil {
		return err
	}
	g.tunnel = cmd
	g.tunnelDone = make(chan struct{})
	go func() {
		g.tunnelErr = cmd.Wait()
		close(g.tunnelDone)
	}()
	return nil
}

func (g *guest) release(ctx context.Context) (rerr error) {
	ctx, span := startSpan(context.WithoutCancel(ctx), "Release Mac lease")
	defer endSpan(span, &rerr)
	defer g.cuaSSH.close()
	var err error
	if g.sharedContainer != nil {
		// Revoke the slot while its control socket is still reachable.
		err = g.cleanupSharedContainer(ctx)
	}
	if g.tunnel != nil {
		_ = g.tunnel.Process.Kill()
		<-g.tunnelDone
	}
	if g.localDir != "" {
		err = errors.Join(err, os.RemoveAll(g.localDir))
	}
	if g.parent != nil {
		if g.sharedContainer != nil {
			return err
		}
		return errors.Join(err, g.cleanupOperation(ctx))
	}
	if g.cuaAllocation != nil {
		return errors.Join(err, g.cuaAllocation.dispose(ctx))
	}
	if g.vm != "" {
		return errors.Join(err, g.dispose(ctx))
	}
	return errors.Join(err, g.releaseReservation(ctx))
}
