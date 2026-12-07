package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ctdleases "github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/mount"
	containerdfs "github.com/containerd/continuity/fs"
	"github.com/dagger/dagger/engine/distconsts"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/internal/buildkit/executor"
	bkgw "github.com/dagger/dagger/internal/buildkit/frontend/gateway/client"
	gwpb "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/network"
	"github.com/dagger/dagger/util/cleanups"
	telemetry "github.com/dagger/otel-go"
)

const (
	ShimEnableTTYEnvVar = "_DAGGER_ENABLE_TTY"
)

type Service struct {
	// MacDesktop describes the machine whose screen-sharing port this service exposes.
	MacDesktop          *Mac
	MacDesktopAffinity  string
	MacDesktopContainer dagql.ObjectResult[*MacContainer]

	// A custom hostname set by the user.
	CustomHostname string

	// Container is the container to run as a service.
	Container                     dagql.ObjectResult[*Container]
	Args                          []string
	ExperimentalPrivilegedNesting bool
	DaggerInDaggerNewSession      bool
	InsecureRootCapabilities      bool
	NoInit                        bool
	ExecMD                        *engineutil.ExecutionMetadata
	ModuleContext                 dagql.ObjectResult[*Module]
	ExecMeta                      *executor.Meta

	// TunnelUpstream is the service that this service is tunnelling to.
	TunnelUpstream dagql.ObjectResult[*Service]
	// TunnelPorts configures the port forwarding rules for the tunnel.
	TunnelPorts         []PortForward
	TunnelAllInterfaces bool

	// The sockets on the host to reverse tunnel
	HostSockets []*Socket

	// Composite is set for a service made of endpoints (Query.service,
	// Service.withEndpoint). It has no backend of its own: each endpoint
	// keeps its backend.
	Composite bool
	Endpoints []NamedEndpoint
}

func (*Service) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Service",
		NonNull:   true,
	}
}

func (*Service) TypeDefinition(view call.View) *ast.Definition {
	description := "A content-addressed service providing TCP connectivity."
	if AfterVersion(engine.ServiceEndpointsVersion).Contains(view) {
		description = "A set of named endpoints with one lifecycle. The service starts when a client needs one of its endpoints, and stops when no client needs it."
	}
	return &ast.Definition{Kind: ast.Object, Name: "Service", Description: description}
}

var _ dagql.PersistedObject = (*Service)(nil)
var _ dagql.PersistedObjectDecoder = (*Service)(nil)
var _ dagql.HasDependencyResults = (*Service)(nil)

type persistedServicePayload struct {
	MacDesktop                    *persistedMac                 `json:"macDesktop,omitempty"`
	MacDesktopAffinity            string                        `json:"macDesktopAffinity,omitempty"`
	MacDesktopContainerResultID   uint64                        `json:"macDesktopContainerResultID,omitempty"`
	CustomHostname                string                        `json:"customHostname,omitempty"`
	ContainerResultID             uint64                        `json:"containerResultID,omitempty"`
	Args                          []string                      `json:"args,omitempty"`
	ExperimentalPrivilegedNesting bool                          `json:"experimentalPrivilegedNesting,omitempty"`
	DaggerInDaggerNewSession      bool                          `json:"daggerInDaggerNewSession,omitempty"`
	InsecureRootCapabilities      bool                          `json:"insecureRootCapabilities,omitempty"`
	NoInit                        bool                          `json:"noInit,omitempty"`
	ExecMD                        *engineutil.ExecutionMetadata `json:"execMD,omitempty"`
	ModuleContextResultID         uint64                        `json:"moduleContextResultID,omitempty"`
	ExecMeta                      *executor.Meta                `json:"execMeta,omitempty"`
	TunnelUpstreamResultID        uint64                        `json:"tunnelUpstreamResultID,omitempty"`
	TunnelAllInterfaces           bool                          `json:"tunnelAllInterfaces,omitempty"`
	TunnelPorts                   []PortForward                 `json:"tunnelPorts,omitempty"`
	HostSockets                   []persistedServiceHostSocket  `json:"hostSockets,omitempty"`
	Composite                     bool                          `json:"composite,omitempty"`
	Endpoints                     []persistedNamedEndpoint      `json:"endpoints,omitempty"`
}

type persistedServiceHostSocket struct {
	Kind           SocketKind                  `json:"kind,omitempty"`
	Handle         dagql.SessionResourceHandle `json:"handle,omitempty"`
	URLVal         string                      `json:"urlVal,omitempty"`
	PortForwardVal PortForward                 `json:"portForwardVal,omitempty"`
	SourceClientID string                      `json:"sourceClientID,omitempty"`
}

type persistedServiceBinding struct {
	ServiceResultID uint64   `json:"serviceResultID"`
	Hostname        string   `json:"hostname"`
	Aliases         AliasSet `json:"aliases,omitempty"`
}

func (svc *Service) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if svc == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted service: nil service")
	}
	payload := persistedServicePayload{
		MacDesktopAffinity:            svc.MacDesktopAffinity,
		CustomHostname:                svc.CustomHostname,
		Args:                          slices.Clone(svc.Args),
		ExperimentalPrivilegedNesting: svc.ExperimentalPrivilegedNesting,
		DaggerInDaggerNewSession:      svc.DaggerInDaggerNewSession,
		InsecureRootCapabilities:      svc.InsecureRootCapabilities,
		NoInit:                        svc.NoInit,
		ExecMD:                        svc.ExecMD,
		ExecMeta:                      svc.ExecMeta,
		TunnelPorts:                   slices.Clone(svc.TunnelPorts),
		TunnelAllInterfaces:           svc.TunnelAllInterfaces,
		HostSockets:                   make([]persistedServiceHostSocket, 0, len(svc.HostSockets)),
	}
	if svc.MacDesktop != nil {
		desktop, err := svc.MacDesktop.persisted(enc)
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.MacDesktop = &desktop
	}
	var err error
	if svc.MacDesktopContainer.Self() != nil {
		payload.MacDesktopContainerResultID, err = encodePersistedObjectRef(enc, svc.MacDesktopContainer, "Mac desktop container")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	if svc.Container.Self() != nil {
		payload.ContainerResultID, err = encodePersistedObjectRef(enc, svc.Container, "service container")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	if svc.ModuleContext.Self() != nil {
		payload.ModuleContextResultID, err = encodePersistedObjectRef(enc, svc.ModuleContext, "service module context")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	if svc.TunnelUpstream.Self() != nil {
		payload.TunnelUpstreamResultID, err = encodePersistedObjectRef(enc, svc.TunnelUpstream, "service tunnel upstream")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	for i, sock := range svc.HostSockets {
		if sock == nil {
			return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted service host socket %d: nil socket", i)
		}
		payload.HostSockets = append(payload.HostSockets, persistedServiceHostSocket{
			Kind:           sock.Kind,
			Handle:         sock.Handle,
			URLVal:         sock.URLVal,
			PortForwardVal: sock.PortForwardVal,
			SourceClientID: sock.SourceClientID,
		})
	}
	payload.Composite = svc.Composite
	for _, ep := range svc.Endpoints {
		epPayload, err := encodeServiceEndpointPayload(enc, ep.Endpoint)
		if err != nil {
			return dagql.PersistedObjectEncoding{}, fmt.Errorf("service endpoint %q: %w", ep.Name, err)
		}
		payload.Endpoints = append(payload.Endpoints, persistedNamedEndpoint{Name: ep.Name, Endpoint: epPayload})
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted service payload: %w", err)
	}
	return encodePersistedObjectRawJSON(encoded), nil
}

func (*Service) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedServicePayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted service payload: %w", err)
	}
	container, err := loadPersistedObjectResultByResultID[*Container](ctx, dec, persisted.ContainerResultID, "service container")
	if err != nil {
		return nil, err
	}
	moduleContext, err := loadPersistedObjectResultByResultID[*Module](ctx, dec, persisted.ModuleContextResultID, "service module context")
	if err != nil {
		return nil, err
	}
	tunnelUpstream, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, persisted.TunnelUpstreamResultID, "service tunnel upstream")
	if err != nil {
		return nil, err
	}
	hostSockets := make([]*Socket, 0, len(persisted.HostSockets))
	for _, sock := range persisted.HostSockets {
		hostSockets = append(hostSockets, &Socket{
			Kind:           sock.Kind,
			Handle:         sock.Handle,
			URLVal:         sock.URLVal,
			PortForwardVal: sock.PortForwardVal,
			SourceClientID: sock.SourceClientID,
		})
	}
	var desktop *Mac
	if persisted.MacDesktop != nil {
		desktop, err = persisted.MacDesktop.decode(ctx, dec)
		if err != nil {
			return nil, err
		}
	}
	var endpoints []NamedEndpoint
	for _, ep := range persisted.Endpoints {
		decoded, err := decodeServiceEndpointPayload(ctx, dec, ep.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("service endpoint %q: %w", ep.Name, err)
		}
		endpoints = append(endpoints, NamedEndpoint{Name: ep.Name, Endpoint: decoded})
	}
	desktopContainer, err := loadPersistedObjectResultByResultID[*MacContainer](ctx, dec, persisted.MacDesktopContainerResultID, "Mac desktop container")
	if err != nil {
		return nil, err
	}
	return &Service{
		Composite:                     persisted.Composite,
		Endpoints:                     endpoints,
		MacDesktop:                    desktop,
		MacDesktopAffinity:            persisted.MacDesktopAffinity,
		MacDesktopContainer:           desktopContainer,
		CustomHostname:                persisted.CustomHostname,
		Container:                     container,
		Args:                          slices.Clone(persisted.Args),
		ExperimentalPrivilegedNesting: persisted.ExperimentalPrivilegedNesting,
		DaggerInDaggerNewSession:      persisted.DaggerInDaggerNewSession,
		InsecureRootCapabilities:      persisted.InsecureRootCapabilities,
		NoInit:                        persisted.NoInit,
		ExecMD:                        persisted.ExecMD,
		ModuleContext:                 moduleContext,
		ExecMeta:                      persisted.ExecMeta,
		TunnelUpstream:                tunnelUpstream,
		TunnelPorts:                   slices.Clone(persisted.TunnelPorts),
		TunnelAllInterfaces:           persisted.TunnelAllInterfaces,
		HostSockets:                   hostSockets,
	}, nil
}

func (svc *Service) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if svc == nil {
		return nil, nil
	}
	var owned []dagql.AnyResult
	if svc.MacDesktop != nil {
		desktop := *svc.MacDesktop
		deps, err := desktop.AttachDependencyResults(ctx, nil, attach)
		if err != nil {
			return nil, err
		}
		svc.MacDesktop = &desktop
		owned = append(owned, deps...)
	}
	if err := attachMacInput(&svc.MacDesktopContainer, &owned, attach); err != nil {
		return nil, err
	}
	if svc.Container.Self() != nil {
		container, err := attachContainerResult(attach, svc.Container, "attach service container")
		if err != nil {
			return nil, err
		}
		svc.Container = container
		owned = append(owned, container)
	}
	if svc.ModuleContext.Self() != nil {
		attached, err := attach(svc.ModuleContext)
		if err != nil {
			return nil, fmt.Errorf("attach service module context: %w", err)
		}
		moduleContext, ok := attached.(dagql.ObjectResult[*Module])
		if !ok {
			return nil, fmt.Errorf("attach service module context: expected %T, got %T", svc.ModuleContext, attached)
		}
		svc.ModuleContext = moduleContext
		owned = append(owned, moduleContext)
	}
	if svc.TunnelUpstream.Self() != nil {
		upstream, err := attachServiceResult(attach, svc.TunnelUpstream, "attach service tunnel upstream")
		if err != nil {
			return nil, err
		}
		svc.TunnelUpstream = upstream
		owned = append(owned, upstream)
	}
	for _, ep := range svc.Endpoints {
		deps, err := ep.Endpoint.AttachDependencyResults(ctx, nil, attach)
		if err != nil {
			return nil, fmt.Errorf("attach service endpoint %q: %w", ep.Name, err)
		}
		owned = append(owned, deps...)
	}
	return owned, nil
}

func encodePersistedServiceBindings(enc *dagql.PersistEncodeContext, owner string, bindings ServiceBindings) ([]persistedServiceBinding, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	persisted := make([]persistedServiceBinding, 0, len(bindings))
	for _, binding := range bindings {
		serviceID, err := encodePersistedObjectRef(enc, binding.Service, fmt.Sprintf("%s service %q", owner, binding.Hostname))
		if err != nil {
			return nil, err
		}
		persisted = append(persisted, persistedServiceBinding{
			ServiceResultID: serviceID,
			Hostname:        binding.Hostname,
			Aliases:         slices.Clone(binding.Aliases),
		})
	}
	return persisted, nil
}

func decodePersistedServiceBindings(ctx context.Context, dec *dagql.PersistDecodeContext, owner string, persisted []persistedServiceBinding) (ServiceBindings, error) {
	if len(persisted) == 0 {
		return nil, nil
	}
	bindings := make(ServiceBindings, 0, len(persisted))
	for _, binding := range persisted {
		service, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, binding.ServiceResultID, fmt.Sprintf("%s service %q", owner, binding.Hostname))
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, ServiceBinding{
			Service:  service,
			Hostname: binding.Hostname,
			Aliases:  slices.Clone(binding.Aliases),
		})
	}
	return bindings, nil
}

// Clone returns a deep copy of the container suitable for modifying in a
// WithXXX method.
func (svc *Service) Clone() *Service {
	cp := *svc
	cp.Args = slices.Clone(cp.Args)
	cp.TunnelPorts = slices.Clone(cp.TunnelPorts)
	cp.HostSockets = slices.Clone(cp.HostSockets)
	cp.Endpoints = make([]NamedEndpoint, len(svc.Endpoints))
	for i, ep := range svc.Endpoints {
		cp.Endpoints[i] = NamedEndpoint{Name: ep.Name, Endpoint: ep.Endpoint.Clone()}
	}
	return &cp
}

func (svc *Service) Evaluate(ctx context.Context) error {
	return nil
}

func (svc *Service) Sync(ctx context.Context) error {
	return svc.Evaluate(ctx)
}

func (svc *Service) WithHostname(hostname string) *Service {
	svc = svc.Clone()
	svc.CustomHostname = hostname
	return svc
}

func (svc *Service) Hostname(ctx context.Context, dig digest.Digest) (string, error) {
	if host, ok, err := svc.directHostname(ctx); ok || err != nil {
		return host, err
	}
	if svc.CustomHostname != "" {
		return svc.CustomHostname, nil
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", err
	}

	switch {
	case svc.TunnelUpstream.Self() != nil: // host=>container (127.0.0.1)
		svcs, err := query.Services(ctx)
		if err != nil {
			return "", err
		}
		upstream, err := svcs.Get(ctx, dig, true)
		if err != nil {
			return "", err
		}

		return upstream.Host, nil
	case svc.MacDesktop != nil, svc.Container.Self() != nil, // container=>container
		len(svc.HostSockets) > 0, // container=>host
		svc.Composite:            // endpoints
		if dig == "" {
			return "", errors.New("service digest is empty")
		}
		return network.HostHash(dig), nil
	default:
		return "", errors.New("unknown service type")
	}
}

// DeclaredPorts reports ports known before a service starts.
func (svc *Service) DeclaredPorts() []Port {
	if svc.MacDesktop != nil {
		return []Port{{Port: macDesktopPort, Protocol: NetworkProtocolTCP}}
	}
	if c := svc.Container.Self(); c != nil {
		return c.Ports
	}
	return nil
}

func (svc *Service) Ports(ctx context.Context, dig digest.Digest) ([]Port, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}

	switch {
	case svc.MacDesktop != nil:
		return svc.DeclaredPorts(), nil
	case svc.TunnelUpstream.Self() != nil, len(svc.HostSockets) > 0:
		svcs, err := query.Services(ctx)
		if err != nil {
			return nil, err
		}
		running, err := svcs.Get(ctx, dig, svc.TunnelUpstream.Self() != nil)
		if err != nil {
			return nil, err
		}

		return running.Ports, nil
	case svc.Container.Self() != nil:
		return svc.Container.Self().Ports, nil
	case svc.Composite:
		var ports []Port
		for _, ep := range svc.Endpoints {
			if port := ep.Endpoint.EffectiveTCPPort(); port != nil {
				ports = append(ports, Port{Port: *port, Protocol: NetworkProtocolTCP})
			} else if server, ok := ep.Endpoint.ServerPort(); ok && ep.Endpoint.IsUDP() {
				ports = append(ports, Port{Port: server, Protocol: NetworkProtocolUDP})
			}
		}
		return ports, nil
	default:
		return nil, errors.New("unknown service type")
	}
}

func (svc *Service) Endpoint(ctx context.Context, dig digest.Digest, port int, scheme string) (string, error) {
	var host string

	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", err
	}

	switch {
	case svc.MacDesktop != nil:
		host, err = svc.Hostname(ctx, dig)
		if err != nil {
			return "", err
		}
		if port == 0 {
			port = macDesktopPort
		}
	case svc.Container.Self() != nil:
		host, err = svc.Hostname(ctx, dig)
		if err != nil {
			return "", err
		}

		if port == 0 {
			if len(svc.Container.Self().Ports) == 0 {
				return "", fmt.Errorf("no ports exposed")
			}

			port = svc.Container.Self().Ports[0].Port
		}
	case svc.TunnelUpstream.Self() != nil:
		svcs, err := query.Services(ctx)
		if err != nil {
			return "", err
		}
		tunnel, err := svcs.Get(ctx, dig, true)
		if err != nil {
			return "", err
		}

		host = tunnel.Host

		if port == 0 {
			if len(tunnel.Ports) == 0 {
				return "", fmt.Errorf("no ports")
			}

			port = tunnel.Ports[0].Port
		}
	case len(svc.HostSockets) > 0:
		host, err = svc.Hostname(ctx, dig)
		if err != nil {
			return "", err
		}

		if port == 0 {
			portForward, err := svc.HostSockets[0].PortForward(ctx)
			if err != nil {
				return "", fmt.Errorf("service endpoint: socket port forward: %w", err)
			}
			port = portForward.FrontendOrBackendPort()
		}
	case svc.Composite:
		host, err = svc.Hostname(ctx, dig)
		if err != nil {
			return "", err
		}
		if port == 0 {
			ports, err := svc.Ports(ctx, dig)
			if err != nil {
				return "", err
			}
			if len(ports) == 0 {
				return "", fmt.Errorf("no ports")
			}
			port = ports[0].Port
		}
		// A legacy caller needs the address that actually serves this port.
		placement, err := placeEndpoints(ctx, svc)
		if err != nil {
			return "", err
		}
		for _, ep := range svc.Endpoints {
			if backend, ok := placement.own[ep.Name]; ok {
				if p, ok := ep.Endpoint.ServerPort(); ok && p == port {
					host, err = backendHostname(ctx, backend)
					if err != nil {
						return "", err
					}
					break
				}
			}
		}
	default:
		return "", fmt.Errorf("unknown service type")
	}

	endpoint := fmt.Sprintf("%s:%d", host, port)
	if scheme != "" {
		endpoint = scheme + "://" + endpoint
	}

	return endpoint, nil
}

func (svc *Service) Stop(ctx context.Context, dig digest.Digest, kill bool) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return err
	}
	return svcs.Stop(ctx, dig, kill, svc.TunnelUpstream.Self() != nil)
}

type ServiceIO struct {
	Stdin       io.ReadCloser
	Stdout      io.WriteCloser
	Stderr      io.WriteCloser
	ResizeCh    chan bkgw.WinSize
	Interactive bool
	// SkipHealthcheck makes the service ready as soon as its process starts,
	// as for a stdio server: its process talks only through its stdio, and
	// can exit before a health check runs.
	SkipHealthcheck bool
}

func (io *ServiceIO) Close() error {
	if io == nil {
		return nil
	}

	var errs []error
	if io.Stdin != nil {
		if err := io.Stdin.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if io.Stdout != nil {
		if err := io.Stdout.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if io.Stderr != nil {
		if err := io.Stderr.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// firstValidSpanContext returns the first IsValid() context from spans, or a
// zero SpanContext if none are valid.
func firstValidSpanContext(spans []trace.SpanContext) trace.SpanContext {
	for _, s := range spans {
		if s.IsValid() {
			return s
		}
	}
	return trace.SpanContext{}
}

// trackOriginIfMissing stamps the given origin onto err's message (as
// [traceparent:...]) unless err is nil or already carries an origin. The
// receiving span's EndWithCause will then add the origin as an error-origin
// link.
func trackOriginIfMissing(err error, origin trace.SpanContext) error {
	if err == nil || !origin.IsValid() {
		return err
	}
	if len(telemetry.ParseErrorOrigins(err.Error())) > 0 {
		return err
	}
	return telemetry.TrackOrigin(err, origin)
}

func (svc *Service) Start(
	ctx context.Context,
	running *RunningService,
	dig digest.Digest,
	opts ServiceStartOpts,
) error {
	switch {
	case svc.Container.Self() != nil:
		return svc.startContainer(ctx, running, dig, opts)
	case svc.TunnelUpstream.Self() != nil:
		return svc.startTunnel(ctx, running, opts)
	case len(svc.HostSockets) > 0:
		return svc.startReverseTunnel(ctx, running, dig, opts)
	case svc.Composite:
		return svc.startComposite(ctx, running, dig, opts)
	case svc.MacDesktop != nil:
		return svc.startMacDesktop(ctx, running, dig, opts)
	default:
		return fmt.Errorf("unknown service type")
	}
}

func (svc *Service) networkDomain(ctx context.Context, query *Query, session string) (string, error) {
	if svc.CustomHostname != "" {
		if mod, err := query.ModuleParent(ctx); err == nil {
			scoped, err := ImplementationScopedModule(ctx, mod)
			if err != nil {
				return "", fmt.Errorf("get implementation-scoped module: %w", err)
			}
			dig, err := scoped.ContentPreferredDigest(ctx)
			if err != nil {
				return "", fmt.Errorf("get implementation-scoped module digest: %w", err)
			}
			return network.ModuleDomain(dig, session), nil
		} else if !errors.Is(err, ErrNoCurrentModule) {
			return "", err
		}
	}
	return network.SessionDomain(session), nil
}

//nolint:gocyclo
func (svc *Service) startContainer(
	ctx context.Context,
	running *RunningService,
	dig digest.Digest,
	opts ServiceStartOpts,
) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}

	var cleanup cleanups.Cleanups
	defer func() {
		if rerr != nil {
			cleanup.Run()
		}
	}()

	slog := slog.With("service", dig.String())

	host, err := svc.Hostname(ctx, dig)
	if err != nil {
		return err
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return err
	}

	cacheCtr, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	srv := dagql.CurrentDagqlServer(ctx)
	if srv == nil {
		return fmt.Errorf("failed to get dagql server")
	}
	attachedAny, err := cacheCtr.AttachResult(ctx, clientMetadata.SessionID, srv, svc.Container)
	if err != nil {
		return fmt.Errorf("attach service container: %w", err)
	}
	attached, ok := attachedAny.(dagql.ObjectResult[*Container])
	if !ok {
		return fmt.Errorf("attach service container: expected %T, got %T", svc.Container, attachedAny)
	}
	if err := cacheCtr.Evaluate(ctx, attached); err != nil {
		return err
	}
	ctr := attached.Self()
	if ctr == nil {
		return fmt.Errorf("service container is nil")
	}

	if svc.NoInit && len(ctr.ExposedUnixSockets()) > 0 {
		// The injected init checks and dials exposed unix sockets.
		return fmt.Errorf("a service that exposes unix sockets cannot use noInit")
	}
	execMD := svc.ExecMD
	if execMD == nil {
		execMD, err = ctr.execMeta(ctx, ContainerExecOpts{
			ExperimentalPrivilegedNesting: svc.ExperimentalPrivilegedNesting,
			DaggerInDaggerNewSession:      svc.DaggerInDaggerNewSession,
			NoInit:                        svc.NoInit,
		}, nil, svc.ModuleContext)
		if err != nil {
			return err
		}
	} else {
		cloned := *execMD
		cloned.ExtraSearchDomains = slices.Clone(execMD.ExtraSearchDomains)
		execMD = &cloned
	}
	if opts.IO != nil && opts.IO.Interactive {
		// Interactive services ignore dependency exits (see
		// propagateDependencyExits below), so a bound service that has already
		// exited must not fail the exec's setup either.
		execMD.SkipUnresolvableHostAliases = true
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	var runningDeps []*RunningService
	if len(ctr.Services) > 0 {
		svcs, err := query.Services(ctx)
		if err != nil {
			return err
		}
		startup, cancel := opts.backendStartupContext(ctx)
		var detachDeps func()
		detachDeps, runningDeps, err = svcs.StartBindings(startup, ctr.Services)
		cancel()
		if err != nil {
			return fmt.Errorf("start dependent services: %w", err)
		}
		cleanup.Add("detach deps", cleanups.Infallible(detachDeps))
		if err := recordServiceAliases(ctx, execMD, ctr.Services, runningDeps); err != nil {
			return err
		}
	}
	SetExecutionIdentity(ctx, execMD)
	// For the executor's "starting container" line, as for withExec.
	execMD.CacheMounts = cacheMountCount(ctr.Mounts)

	propagateDependencyExits := len(runningDeps) > 0 &&
		running.Key.Kind != ServiceRuntimeInteractive &&
		(opts.IO == nil || !opts.IO.Interactive)
	var dependencyErrCh <-chan error
	if propagateDependencyExits {
		var stopDependencyMonitors func()
		dependencyErrCh, stopDependencyMonitors = monitorServiceBindings(ctx, ctr.Services, runningDeps, nil)
		cleanup.Add("stop dependent service monitors", cleanups.Infallible(stopDependencyMonitors))
	}

	domain, err := svc.networkDomain(ctx, query, clientMetadata.SessionID)
	if err != nil {
		return err
	}
	if domain != network.SessionDomain(clientMetadata.SessionID) && !slices.Contains(execMD.ExtraSearchDomains, domain) {
		// A returned service can receive a new custom hostname in its caller.
		execMD.ExtraSearchDomains = append(execMD.ExtraSearchDomains, domain)
	}

	fullHost := host + "." + domain

	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}
	cache := query.SnapshotManager()

	svcID := rand.Text()
	serviceResourceLeaseID := "dagger-service-" + svcID
	_, err = query.LeaseManager().Create(ctx,
		ctdleases.WithID(serviceResourceLeaseID),
		ctdleases.WithLabel("dagger.io/lease.type", "service"),
		ctdleases.WithLabel("dagger.io/service.id", svcID),
		ctdleases.WithLabel("dagger.io/service.digest", dig.String()),
	)
	if err != nil {
		return fmt.Errorf("create service resource lease: %w", err)
	}
	running.setResourceLease(cache, serviceResourceLeaseID)
	ctx = ctdleases.WithLease(ctx, serviceResourceLeaseID)

	releaseLockedCaches, err := lockMountedCaches(ctx, ctr.Mounts, true)
	if err != nil {
		return fmt.Errorf("lock mounted caches: %w", err)
	}
	cleanup.Add("release locked cache volume access", func() error {
		releaseLockedCaches()
		return nil
	})

	p, err := prepareMounts(ctx, ctr, nil, nil, nil, cache, "", runtime.GOOS, func(_ string, ref bkcache.ImmutableRef) (bkcache.MutableRef, error) {
		return cache.New(ctx, ref)
	})
	if err != nil {
		return fmt.Errorf("prepare mounts: %w", err)
	}

	cleanup.Add("release active refs", func() error {
		return p.releaseActives(context.WithoutCancel(ctx))
	})
	cleanup.Add("release output refs", func() error {
		return p.releaseOutputRefs(context.WithoutCancel(ctx))
	})
	protectedSnapshots := make(map[string]struct{})
	for _, state := range p.States {
		for _, ref := range []bkcache.Ref{
			state.SourceRef,
			state.ActiveRef,
			state.OutputMutable,
			state.OutputImmutable,
		} {
			if ref == nil {
				continue
			}
			snapshotID := ref.SnapshotID()
			if _, ok := protectedSnapshots[snapshotID]; ok {
				continue
			}
			protectedSnapshots[snapshotID] = struct{}{}
			if err := running.ProtectRef(ctx, ref); err != nil {
				return fmt.Errorf("protect service mount snapshot %s: %w", snapshotID, err)
			}
		}
	}

	meta := svc.ExecMeta
	if meta == nil {
		meta, err = ctr.metaSpec(ctx, ContainerExecOpts{
			Args:                          svc.Args,
			ExperimentalPrivilegedNesting: svc.ExperimentalPrivilegedNesting,
			InsecureRootCapabilities:      svc.InsecureRootCapabilities,
			NoInit:                        svc.NoInit,
		}, nil)
		if err != nil {
			return err
		}
		meta.Hostname = fullHost
	} else {
		cloned := *meta
		cloned.Env = slices.Clone(meta.Env)
		meta = &cloned
	}
	if opts.IO != nil && opts.IO.Interactive {
		meta.Tty = true
		meta.Env = addDefaultEnvvar(meta.Env, "TERM", "xterm")
	}

	attrs := []attribute.KeyValue{
		// Mark this as a running-service span so trace consumers (service
		// surfacing in the TUI, log tooling) can discover service instances
		// cheaply deep within a trace. The cause links below tie it back to
		// the API spans that installed the Service value.
		attribute.Bool(telemetryattrs.ServiceAttr, true),
		attribute.String(telemetryattrs.ServiceNameAttr, fullHost),
		// Hide the synthetic service exec span from the UI; its failure
		// status propagates up to the installing API span (e.g. .asService)
		// via the cause link below, and its stdio logs are routed there via
		// DagDigestAttr from executor_spec.
		attribute.Bool(telemetry.UIPassthroughAttr, true),
	}

	originSpanContexts := running.originSpanContextsSnapshot()
	if len(originSpanContexts) == 0 {
		originSpanContexts = normalizeSpanContexts(opts.OriginSpanContexts)
		running.addOriginSpanContexts(originSpanContexts)
	}

	spanOpts := []trace.SpanStartOption{trace.WithAttributes(attrs...)}
	// Cause-link the service exec span to the API spans that installed the
	// Service value. If this service exits with an error, dagui will then
	// surface the failure on the installing API span (e.g. .asService).
	for _, originCtx := range originSpanContexts {
		spanOpts = append(spanOpts, trace.WithLinks(serviceOriginLink(originCtx)))
	}

	ctx, span := Tracer(ctx).Start(
		// The parent is the call site that triggered it to start.
		ctx,
		// Match naming scheme of normal exec span.
		fmt.Sprintf("exec %s", strings.Join(svc.Args, " ")),
		spanOpts...,
	)
	running.setServiceSpan(span, originSpanContexts)
	// Pick a single install-span context as the canonical "error origin" for
	// the running service so binding-exit errors can carry a traceparent
	// pointing at it. Fall back to the service span itself when no install
	// span is known (e.g. for direct startResult calls outside a dagql call).
	originCtx := firstValidSpanContext(originSpanContexts)
	if !originCtx.IsValid() {
		originCtx = span.SpanContext()
	}
	running.setErrorOrigin(originCtx)
	defer func() {
		if rerr != nil {
			// NB: this is intentionally conditional; we only complete if there was
			// an error starting. span.End is called when the service exits.
			telemetry.EndWithCause(span, &rerr)
		}
	}()

	// capture stdout/stderr while the service is starting so we can include it in
	// the exec error
	stdoutBuf := new(strings.Builder)
	stderrBuf := new(strings.Builder)
	// buffer stdout/stderr so we can return a nice error
	outBufWC := discardOnClose(stdoutBuf)
	errBufWC := discardOnClose(stderrBuf)
	// stop buffering service logs once it's started
	defer outBufWC.Close()
	defer errBufWC.Close()

	var stdinReader io.ReadCloser
	if opts.IO != nil && opts.IO.Stdin != nil {
		stdinReader = opts.IO.Stdin
	}
	stdoutWriters := multiWriteCloser{outBufWC}
	if opts.IO != nil && opts.IO.Stdout != nil {
		stdoutWriters = append(stdoutWriters, opts.IO.Stdout)
	}
	stderrWriters := multiWriteCloser{errBufWC}
	if opts.IO != nil && opts.IO.Stderr != nil {
		stderrWriters = append(stderrWriters, opts.IO.Stderr)
	}

	started := make(chan struct{})

	signal := make(chan syscall.Signal)
	var resize <-chan executor.WinSize
	if opts.IO != nil {
		resize = convertResizeChannel(ctx, opts.IO.ResizeCh)
	}

	secretEnv, err := ctr.secretEnvValues(ctx)
	if err != nil {
		return err
	}
	meta.Env = append(meta.Env, secretEnv...)

	var nestedClientMetadata *engine.ClientMetadata
	if svc.ExperimentalPrivilegedNesting {
		nestedClientMetadata = &engine.ClientMetadata{
			ClientID:          rand.Text(),
			ClientVersion:     engine.Version,
			SessionID:         clientMetadata.SessionID,
			AllowedLLMModules: slices.Clone(clientMetadata.AllowedLLMModules),
		}
		// As for a withExec (see inheritedAgentHandle): the agent the
		// service's clients spawn under is the one whose context started
		// it; installers that join a running service inherit nothing.
		nestedClientMetadata.LineageAgent = lineageAgentHandle(ctx)
	}

	moduleContext, err := query.ProcessModuleContext(ctx, svc.ModuleContext)
	if err != nil {
		return err
	}

	exited := make(chan struct{})
	// Route the service's stdio logs to the installing API call's row by
	// passing its span context as the executor cause context. setupOTel uses
	// that as the active span for SpanStdio, so log records get tied to the
	// install span ID — the same way a normal withExec's logs are tied to
	// its dagql call span.
	logTargetCtx := originCtx
	if !logTargetCtx.IsValid() {
		logTargetCtx = span.SpanContext()
	}
	runErr := make(chan error)
	go func() {
		err := bk.Run(
			engine.WithoutInheritedMacProvisioning(ctx),
			svcID,
			p.Root,
			p.Mounts,
			executor.ProcessInfo{
				Meta:   *meta,
				Stdin:  stdinReader,
				Stdout: stdoutWriters,
				Stderr: stderrWriters,
				Resize: resize,
				Signal: signal,
			},
			nil,
			started,
			logTargetCtx,
			execMD,
			clientMetadata.SessionID,
			clientMetadata.ClientID,
			nestedClientMetadata,
			moduleContext,
			nil,
		)
		runErr <- err
	}()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-started:
	}

	checked := make(chan error, 1)

	// Each exposed unix socket must accept connections too. The injected
	// init waits for it in the container.
	// checkUnixSockets waits until each exposed unix socket accepts a
	// connection, for at most unixSocketCheckTimeout, as port checks do.
	checkUnixSockets := func(ctx context.Context) (rerr error) {
		socks := ctr.ExposedUnixSockets()
		if len(socks) == 0 {
			return nil
		}
		paths := slices.Sorted(maps.Values(socks))
		ctx, span := Tracer(ctx).Start(ctx, "wait for unix sockets "+strings.Join(paths, " "))
		defer telemetry.EndWithCause(span, &rerr)
		ctx, cancel := context.WithTimeout(ctx, unixSocketCheckTimeout)
		defer cancel()
		for _, sockPath := range paths {
			probe := *meta
			probe.Args = []string{"/.init"}
			probe.Env = append(slices.Clone(meta.Env), distconsts.InitProbeUnixEnv+"="+sockPath)
			if err := bk.Exec(ctx, svcID, executor.ProcessInfo{Meta: probe}); err != nil {
				return fmt.Errorf("unix socket %s: %w", sockPath, err)
			}
		}
		return nil
	}

	skipHealthcheck := opts.IO != nil && opts.IO.SkipHealthcheck
	if skipHealthcheck {
		checked <- nil
	} else {
		check := newPortHealth(bk, engineutil.NewDirectNS(svcID), fullHost, ctr.Ports).Check
		if ctr.Config.Healthcheck != nil {
			dockerHealthcheck, err := newDockerHealthcheck(bk, svcID, ctr, span.SpanContext())
			if err != nil {
				return fmt.Errorf("failed to setup docker healthcheck: %w", err)
			}
			check = dockerHealthcheck.Check
		}
		go func() {
			err := check(ctx)
			if err == nil {
				err = checkUnixSockets(ctx)
			}
			checked <- err
		}()
	}

	var stopped atomic.Bool
	var serviceErrMu sync.Mutex
	var serviceErr error
	setServiceErr := func(err error) {
		if err == nil {
			return
		}
		serviceErrMu.Lock()
		defer serviceErrMu.Unlock()
		if serviceErr == nil {
			serviceErr = err
		}
	}
	getServiceErr := func() error {
		serviceErrMu.Lock()
		defer serviceErrMu.Unlock()
		return serviceErr
	}

	var exitErr error
	var cleanupErr error
	go func() {
		defer func() {
			opts.IO.Close()
			close(exited)
		}()

		runResult := <-runErr
		exitErr = trackOriginIfMissing(runResult, originCtx)
		slog.Info("service exited", "err", exitErr)

		// show the exit status; doing so won't fail anything, and is
		// helpful for troubleshooting
		var telemetryErr error
		defer telemetry.EndWithCause(span, &telemetryErr)
		defer func() {
			if err := getServiceErr(); err != nil {
				telemetryErr = err
			} else if cleanupErr != nil {
				telemetryErr = cleanupErr
			} else if !stopped.Load() {
				// we only care about the exit result (likely 137) if we weren't stopped
				telemetryErr = exitErr
			}
		}()

		// Publish cleanup failures before exited closes. A requested signal may
		// explain the process exit, but it cannot excuse resource cleanup.
		exitErr, cleanupErr = classifyContainerServiceExit(runResult, cleanup.Run(), originCtx)
	}()

	signalSvc := func(ctx context.Context, sig syscall.Signal) error {
		select {
		case <-ctx.Done():
			slog.Info("service signal interrupted", "err", ctx.Err())
			return ctx.Err()
		case <-exited:
			slog.Info("service exited in signal")
		case signal <- sig:
			// close stdio, else we hang waiting on i/o piping goroutines
			opts.IO.Close()
		}
		return nil
	}

	waitSvc := func(ctx context.Context) error {
		_, err := waitContainerServiceResult(ctx, exited, func() error {
			if err := getServiceErr(); err != nil {
				return err
			}
			return exitErr
		})
		return err
	}

	stopSvc := func(ctx context.Context, force bool) error {
		stopped.Store(true)
		sig := syscall.SIGTERM
		if force {
			sig = syscall.SIGKILL
		}
		err := signalSvc(ctx, sig)
		if err != nil {
			return err
		}
		finished, err := waitContainerServiceStop(ctx, exited, &cleanupErr)
		if finished {
			slog.Info("service exited in stop", "err", exitErr)
		} else {
			slog.Info("service stop interrupted", "err", err)
		}
		return err
	}

	stopDueToDependencyExit := func(depErr error) error {
		if depErr == nil {
			depErr = fmt.Errorf("dependent service exited")
		}
		setServiceErr(depErr)
		if err := stopSvc(context.Background(), true); err != nil {
			return errors.Join(depErr, err)
		}
		return depErr
	}

	// If a dependency exits while exit propagation is suppressed (e.g. during a
	// service terminal), remember it and stop this service when suppression lifts.
	var pendingDependencyErr error
	var havePendingDependencyErr bool
	deferDependencyExitIfSuppressed := func(depErr error) bool {
		if !running.isDependencyExitPropagationSuppressed() {
			return false
		}
		pendingDependencyErr = depErr
		havePendingDependencyErr = true
		return true
	}

	propagateDependencyExitAfterSuppression := func(depErr error, haveDepErr bool, depErrCh <-chan error) {
		if !haveDepErr {
			var ok bool
			depErr, ok = <-depErrCh
			if !ok {
				return
			}
		}
		if err := running.waitDependencyExitPropagationUnsuppressed(context.Background()); err != nil {
			return
		}
		_ = stopDueToDependencyExit(depErr)
	}

	execSvc := func(ctx context.Context, cmd []string, env []string, sio *ServiceIO) error {
		meta := *meta
		meta.Args = cmd
		meta.Env = append(slices.Clone(meta.Env), env...)
		if sio != nil && sio.Interactive {
			meta.Tty = true
			meta.Env = addDefaultEnvvar(meta.Env, "TERM", "xterm")
		}

		var stdinReader io.ReadCloser
		var stdoutWriter io.WriteCloser
		var stderrWriter io.WriteCloser
		var resizeCh <-chan executor.WinSize
		if sio != nil {
			stdinReader = sio.Stdin
			stdoutWriter = sio.Stdout
			stderrWriter = sio.Stderr
			resizeCh = convertResizeChannel(ctx, sio.ResizeCh)
		}
		// Execs can run at the same time: do not share an error variable.
		return bk.Exec(ctx, svcID, executor.ProcessInfo{
			Meta:   meta,
			Stdin:  stdinReader,
			Stdout: stdoutWriter,
			Stderr: stderrWriter,
			Resize: resizeCh,
		})
	}

	for {
		select {
		case err := <-checked:
			if err != nil {
				return fmt.Errorf("health check errored: %w", err)
			}

			running.Host = fullHost
			running.Ports = ctr.Ports
			running.Stop = stopSvc
			running.Wait = waitSvc
			running.Exec = execSvc
			running.ContainerID = svcID
			if havePendingDependencyErr || dependencyErrCh != nil {
				go propagateDependencyExitAfterSuppression(pendingDependencyErr, havePendingDependencyErr, dependencyErrCh)
			}
			return nil
		case depErr, ok := <-dependencyErrCh:
			if !ok {
				dependencyErrCh = nil
				continue
			}
			if deferDependencyExitIfSuppressed(depErr) {
				dependencyErrCh = nil
				continue
			}
			return stopDueToDependencyExit(depErr)
		case <-exited:
			if skipHealthcheck {
				// The process did its work already; Wait gives its result.
				running.Host = fullHost
				running.Stop = stopSvc
				running.Wait = waitSvc
				running.Exec = execSvc
				running.ContainerID = svcID
				return nil
			}
			if exitErr != nil {
				var gwErr *gwpb.ExitError
				if errors.As(exitErr, &gwErr) {
					// Create ExecError with available service information
					return &ExecError{
						Err:      telemetry.TrackOrigin(gwErr, span.SpanContext()),
						Cmd:      meta.Args,
						ExitCode: int(gwErr.ExitCode),
						Stdout:   stdoutBuf.String(),
						Stderr:   stderrBuf.String(),
					}
				}
				return exitErr
			}
			return fmt.Errorf("service exited before healthcheck")
		}
	}
}

func convertResizeChannel(ctx context.Context, in <-chan bkgw.WinSize) <-chan executor.WinSize {
	if in == nil {
		return nil
	}
	out := make(chan executor.WinSize)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case winSize, open := <-in:
				if !open {
					return
				}
				select {
				case <-ctx.Done():
					return
				case out <- executor.WinSize{
					Rows: winSize.Rows,
					Cols: winSize.Cols,
				}:
				}
			}
		}
	}()
	return out
}

func discardOnClose(w io.Writer) io.WriteCloser {
	return &discardWriteCloser{w: w}
}

type discardWriteCloser struct {
	w      io.Writer
	closed bool
}

func (d *discardWriteCloser) Write(p []byte) (n int, err error) {
	if d.closed {
		return 0, nil
	}
	return d.w.Write(p)
}

func (d *discardWriteCloser) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	return nil
}

type multiWriteCloser []io.WriteCloser

func (mwc multiWriteCloser) Write(p []byte) (int, error) {
	var errs error
	for _, wc := range mwc {
		_, err := wc.Write(p)
		if err != nil {
			errs = errors.Join(errs, err)
		}
	}
	if errs != nil {
		return 0, errs
	}
	return len(p), nil
}

func (mwc multiWriteCloser) Close() error {
	var errs error
	for _, wc := range mwc {
		errs = errors.Join(errs, wc.Close())
	}
	return errs
}

func (svc *Service) startTunnel(ctx context.Context, running *RunningService, opts ServiceStartOpts) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	svcCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	defer func() {
		if rerr != nil {
			stop(fmt.Errorf("tunnel start error: %w", rerr))
		}
	}()

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return err
	}
	svcCtx = engine.ContextWithClientMetadata(svcCtx, clientMetadata)

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return fmt.Errorf("failed to get services: %w", err)
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}

	// Service.up and Container.up use this tunnel for port mappings even in
	// the new API. Only older client views default to all interfaces.
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	bindHost := tunnelBindHost(svc.TunnelAllInterfaces || BeforeVersion(engine.ServiceEndpointsVersion).Contains(srv.View))
	startup, cancel := opts.backendStartupContext(ctx)
	upstream, err := svcs.StartResult(startup, svc.TunnelUpstream, svc.TunnelUpstream.Self().TunnelUpstream.Self() != nil)
	cancel()
	if err != nil {
		return fmt.Errorf("start upstream: %w", err)
	}
	if svc.TunnelUpstream.Self().MacDesktop != nil {
		bindHost = "127.0.0.1"
	}
	const dialHost = "127.0.0.1"
	stopErr := errors.New("service stop called")
	upstreamExitedErr := errors.New("upstream exited")

	closers := make([]func() error, len(svc.TunnelPorts))
	ports := make([]Port, len(svc.TunnelPorts))

	for i, forward := range svc.TunnelPorts {
		var frontend int
		if forward.Frontend != nil {
			frontend = *forward.Frontend
		} else {
			frontend = 0 // allow OS to choose
		}
		res, closeListener, err := bk.ListenHostToContainer(
			svcCtx,
			fmt.Sprintf("%s:%d", bindHost, frontend),
			forward.Protocol.Network(),
			fmt.Sprintf("%s:%d", upstream.Host, forward.Backend),
		)
		if err != nil {
			return fmt.Errorf("host to container: %w", err)
		}

		_, portStr, err := net.SplitHostPort(res.GetAddr())
		if err != nil {
			return fmt.Errorf("split host port: %w", err)
		}

		frontend, err = strconv.Atoi(portStr)
		if err != nil {
			return fmt.Errorf("parse port: %w", err)
		}

		desc := fmt.Sprintf("tunnel %s:%d -> %s:%d", bindHost, frontend, upstream.Host, forward.Backend)

		ports[i] = Port{
			Port:        frontend,
			Protocol:    forward.Protocol,
			Description: &desc,
		}

		closers[i] = closeListener
	}

	var shutdownOnce sync.Once
	var shutdownErr error
	shutdown := func(cause error) error {
		shutdownOnce.Do(func() {
			stop(cause)
			svcs.Detach(svcCtx, upstream)
			var errs []error
			for _, closeListener := range closers {
				errs = append(errs, closeListener())
			}
			shutdownErr = errors.Join(errs...)
		})
		return shutdownErr
	}

	go func() {
		if upstream.Wait == nil {
			return
		}
		err := upstream.Wait(context.Background())
		if err != nil {
			_ = shutdown(fmt.Errorf("%w: %w", upstreamExitedErr, err))
			return
		}
		_ = shutdown(upstreamExitedErr)
	}()

	running.Host = dialHost
	running.Ports = ports
	running.Stop = func(_ context.Context, _ bool) error {
		return shutdown(stopErr)
	}
	running.Wait = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-svcCtx.Done():
			if errors.Is(context.Cause(svcCtx), stopErr) {
				return nil
			}
			return context.Cause(svcCtx)
		}
	}
	return nil
}

func (svc *Service) startReverseTunnel(ctx context.Context, running *RunningService, dig digest.Digest, _ ServiceStartOpts) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	host, err := svc.Hostname(ctx, dig)
	if err != nil {
		return err
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return err
	}

	fullHost := host + "." + network.SessionDomain(clientMetadata.SessionID)

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}

	// we don't need a full container, just a CNI provisioned network namespace to listen in
	netNS, err := bk.NewNetworkNamespace(ctx, fullHost)
	if err != nil {
		return fmt.Errorf("new network namespace: %w", err)
	}

	checkPorts := []Port{}
	descs := make([]string, 0, len(svc.HostSockets))
	for _, sock := range svc.HostSockets {
		port, err := sock.PortForward(ctx)
		if err != nil {
			return fmt.Errorf("service reverse tunnel: socket port forward: %w", err)
		}
		desc := fmt.Sprintf("tunnel %s %d -> %d", port.Protocol, port.FrontendOrBackendPort(), port.Backend)
		descs = append(descs, desc)
		checkPorts = append(checkPorts, Port{
			Port:        port.FrontendOrBackendPort(),
			Protocol:    port.Protocol,
			Description: &desc,
		})
	}

	ctx, span := Tracer(ctx).Start(ctx, strings.Join(descs, ", "))
	defer func() {
		if rerr != nil {
			// NB: this is intentionally conditional; we only complete if there was
			// an error starting. span.End is called when the service exits.
			telemetry.EndWithCause(span, &rerr)
		}
	}()

	tunnel := &c2hTunnel{
		bk:    bk,
		ns:    netNS,
		socks: svc.HostSockets,
	}

	// NB: decouple from the incoming ctx cancel and add our own
	svcCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	stopErr := errors.New("service stop called")
	proxyExitedErr := errors.New("proxy exited")

	exited := make(chan struct{}, 1)
	var exitErr error
	go func() {
		defer close(exited)
		exitErr = tunnel.Tunnel(svcCtx)
	}()

	checked := make(chan error, 1)
	go func() {
		checked <- newPortHealth(bk, netNS, fullHost, checkPorts).Check(svcCtx)
	}()

	select {
	case err := <-checked:
		if err != nil {
			netNS.Release(svcCtx)
			err = fmt.Errorf("health check errored: %w", err)
			stop(err)
			return err
		}

		var shutdownOnce sync.Once
		var shutdownErr error
		shutdown := func(cause error, ignoreExitErr bool) error {
			shutdownOnce.Do(func() {
				stop(cause)
				waitCtx, waitCancel := context.WithTimeout(context.WithoutCancel(svcCtx), 10*time.Second)
				defer waitCancel()
				netNS.Release(waitCtx)
				select {
				case <-waitCtx.Done():
					shutdownErr = fmt.Errorf("timeout waiting for tunnel to stop: %w", waitCtx.Err())
				case <-exited:
					if !ignoreExitErr && exitErr != nil {
						shutdownErr = exitErr
					}
				}
				telemetryErr := shutdownErr
				telemetry.EndWithCause(span, &telemetryErr)
			})
			return shutdownErr
		}

		running.Host = fullHost
		running.Ports = checkPorts
		running.Stop = func(context.Context, bool) (rerr error) {
			return shutdown(stopErr, true)
		}
		running.Wait = func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-exited:
				return shutdown(proxyExitedErr, false)
			}
		}
		return nil
	case <-exited:
		netNS.Release(svcCtx)
		stop(errors.New("proxy exited"))
		if exitErr != nil {
			return fmt.Errorf("proxy exited: %w", exitErr)
		}
		return fmt.Errorf("proxy exited before healthcheck")
	}
}

// runAndSnapshotChanges mounts the given source directory into the given
// container at the given target path, runs the given function, and then
// snapshots any changes made to the directory during the function's execution.
// It returns an immutable ref to the snapshot of the changes.
//
// After the function completes, a mutable copy of the snapshot is remounted
// into the service to ensure further changes cannot be made to the
// ImmutableRef. However there is still inherently a window of time where the
// service may write asynchronously after the immutable ref is created and
// before the new mutable copy is remounted.
func (svc *Service) runAndSnapshotChanges(
	ctx context.Context,
	running *RunningService,
	target string,
	source dagql.ObjectResult[*Directory],
	f func() error,
) (res dagql.ObjectResult[*Directory], hasChanges bool, rerr error) {
	if running == nil {
		return res, false, fmt.Errorf("running service is nil")
	}
	running.workspaceMu.Lock()
	defer running.workspaceMu.Unlock()

	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return res, false, err
	}
	if err := cache.Evaluate(ctx, source); err != nil {
		return res, false, fmt.Errorf("failed to evaluate source directory: %w", err)
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return res, false, err
	}

	ref, err := source.Self().Snapshot.GetOrEval(ctx, source.Result)
	if err != nil {
		return res, false, fmt.Errorf("failed to get ref for source directory: %w", err)
	}
	sourceDirPath, err := source.Self().Dir.GetOrEval(ctx, source.Result)
	if err != nil {
		return res, false, fmt.Errorf("failed to get path for source directory: %w", err)
	}

	bk, err := query.Engine(ctx)
	if err != nil {
		return res, false, fmt.Errorf("failed to get engine client: %w", err)
	}

	mutableRef, err := query.SnapshotManager().New(ctx, ref,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("mcp remount"))
	if err != nil {
		return res, false, fmt.Errorf("failed to create new ref for source directory: %w", err)
	}
	defer func() {
		if mutableRef != nil {
			_ = mutableRef.Release(ctx)
		}
	}()

	err = MountRef(ctx, mutableRef, func(root string, _ *mount.Mount) (rerr error) {
		resolvedDir, err := containerdfs.RootPath(root, sourceDirPath)
		if err != nil {
			return err
		}
		if err := mountIntoContainer(ctx, running.ContainerID, resolvedDir, target); err != nil {
			return fmt.Errorf("remount container: %w", err)
		}
		return f()
	})
	if err != nil {
		return res, false, err
	}

	usage, err := bk.Snapshotter.Usage(ctx, mutableRef.SnapshotID())
	if err != nil {
		return res, false, fmt.Errorf("failed to check for changes: %w", err)
	}
	hasChanges = usage.Inodes > 1 || usage.Size > 0
	if !hasChanges {
		slog.Debug("mcp: no changes made to directory")
		return res, false, nil
	}

	immutableRef, err := mutableRef.Commit(ctx)
	if err != nil {
		return res, false, fmt.Errorf("failed to commit remounted ref for %s: %w", target, err)
	}
	mutableRef = nil

	// Create a new mutable ref to leave the service with, to prevent further
	// changes from mutating the now-immutable ref
	//
	// NOTE: there's technically a race here, for sure, but we can least prevent
	// mutation outside of the bounds of this func
	abandonedRef, err := query.SnapshotManager().New(ctx, immutableRef,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("mcp remount"))
	if err != nil {
		return res, false, fmt.Errorf("failed to create new ref for source directory: %w", err)
	}

	defer func() {
		if rerr != nil && abandonedRef != nil {
			// Only release this on error, otherwise leave it to be released when the
			// service cleans up.
			_ = abandonedRef.Release(ctx)
		}
	}()

	// Mount the mutable ref of their changes over the target path.
	err = MountRef(ctx, abandonedRef, func(root string, _ *mount.Mount) (rerr error) {
		resolvedDir, err := containerdfs.RootPath(root, sourceDirPath)
		if err != nil {
			return err
		}
		return mountIntoContainer(ctx, running.ContainerID, resolvedDir, target)
	})
	if err != nil {
		return res, false, fmt.Errorf("failed to remount mutable copy: %w", err)
	}

	if err := running.TrackRef(ctx, abandonedRef); err != nil {
		return res, false, fmt.Errorf("track mcp remount ref: %w", err)
	}
	abandonedRef = nil

	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		_ = immutableRef.Release(ctx)
		return res, false, fmt.Errorf("get dagql server: %w", err)
	}

	snapshot := &Directory{
		Platform: source.Self().Platform,
		Services: slices.Clone(source.Self().Services),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	snapshot.SetPath(sourceDirPath)
	snapshot.SetSnapshot(immutableRef)

	inst, err := dagql.NewObjectResultForCurrentCall(ctx, srv, snapshot)
	if err != nil {
		_ = snapshot.OnRelease(context.WithoutCancel(ctx))
		return res, false, err
	}

	return inst, true, nil
}

func mountIntoContainer(ctx context.Context, containerID, sourcePath, targetPath string) error {
	fdMnt, err := unix.OpenTree(unix.AT_FDCWD, sourcePath, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open tree %s: %w", sourcePath, err)
	}
	defer unix.Close(fdMnt)
	return engineutil.GetGlobalNamespaceWorkerPool().RunInNamespaces(ctx, containerID, []specs.LinuxNamespace{
		{Type: specs.MountNamespace},
	}, func() error {
		// Create target directory if it doesn't exist
		if _, err := os.Stat(targetPath); os.IsNotExist(err) {
			if err := os.MkdirAll(targetPath, 0755); err != nil && !os.IsExist(err) {
				return fmt.Errorf("mkdir %s: %w", targetPath, err)
			}
		}

		// Unmount any existing mount at the target path
		err = unix.Unmount(targetPath, unix.MNT_DETACH)
		if err != nil && err != unix.EINVAL && err != unix.ENOENT {
			slog.Warn("unmount failed during container remount", "path", targetPath, "error", err)
			// Continue anyway, might not be mounted
		}

		err = unix.MoveMount(fdMnt, "", unix.AT_FDCWD, targetPath, unix.MOVE_MOUNT_F_EMPTY_PATH)
		if err != nil {
			return fmt.Errorf("move mount to %s: %w", targetPath, err)
		}

		return nil
	})
}

type ServiceBindings []ServiceBinding

type ServiceBinding struct {
	Service  dagql.ObjectResult[*Service]
	Hostname string
	Aliases  AliasSet
}

func newServiceBinding(ctx context.Context, svc dagql.ObjectResult[*Service], alias string) (ServiceBinding, digest.Digest, error) {
	svcDigest, err := svc.ContentPreferredDigest(ctx)
	if err != nil {
		return ServiceBinding{}, "", err
	}
	host, err := svc.Self().Hostname(ctx, svcDigest)
	if err != nil {
		return ServiceBinding{}, "", err
	}
	binding := ServiceBinding{Service: svc, Hostname: host}
	if alias != "" {
		binding.Aliases = AliasSet{alias}
	}
	return binding, svcDigest, nil
}

// Build aliases only after StartBindings has paired each binding with its
// running service. Two modules can register the same short hostname in
// different DNS domains. Only the running service knows which one it used.
func recordServiceAliases(ctx context.Context, md *engineutil.ExecutionMetadata, bindings ServiceBindings, running []*RunningService) error {
	if md == nil || len(bindings) == 0 {
		return nil
	}
	aliases := map[string][]string{}
	for i, b := range bindings {
		if len(b.Aliases) == 0 || i >= len(running) || running[i] == nil {
			continue
		}
		svc := running[i]
		host := svc.Host
		if !strings.HasSuffix(host, network.DomainSuffix) {
			// A host tunnel reports a host-side address. Resolve its advertised
			// name through the consumer's normal search domains instead.
			host = b.Hostname
		}
		eps, err := ServiceEndpoints(ctx, b.Service)
		if err != nil {
			return fmt.Errorf("service binding %q: %w", b.Hostname, err)
		}
		for _, alias := range b.Aliases {
			// The bare alias only exists for services with one address.
			if len(svc.endpointFQDNs) == 0 {
				aliases[host] = append(aliases[host], alias)
			}
			for _, ep := range eps {
				if ep.Endpoint.EffectiveTCPPort() == nil && !ep.Endpoint.IsUDP() {
					continue
				}
				target := svc.endpointFQDNs[ep.Name]
				if target == "" {
					target = host
				}
				aliases[target] = append(aliases[target], ep.Name+"."+alias)
			}
		}
	}
	md.ServiceAliases = aliases
	return nil
}

func (bndp ServiceBindings) AttachDependencyResults(
	owner string,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.DependencyResult, error) {
	owned := make([]dagql.DependencyResult, 0, len(bndp))
	for i := range bndp {
		binding := &bndp[i]
		if binding.Service.Self() == nil {
			continue
		}
		attached, err := attach(binding.Service)
		if err != nil {
			return nil, fmt.Errorf("attach %s service %q: %w", owner, binding.Hostname, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Service])
		if !ok {
			return nil, fmt.Errorf("attach %s service %q: unexpected result %T", owner, binding.Hostname, attached)
		}
		binding.Service = typed
		owned = append(owned, dagql.DependencyResult{
			Result: typed,
			Owned:  false,
		})
	}
	return owned, nil
}

type AliasSet []string

func (set AliasSet) String() string {
	if len(set) == 0 {
		return "no aliases"
	}

	return fmt.Sprintf("aliased as %s", strings.Join(set, ", "))
}

func (set AliasSet) With(alias string) AliasSet {
	if slices.Contains(set, alias) {
		return set
	}
	// Child containers can share the backing array with their parent.
	return append(slices.Clip(set), alias)
}

// classifyContainerServiceExit keeps expected process status available to Wait,
// while Stop receives only failures to release resources.
func classifyContainerServiceExit(runErr, localCleanupErr error, origin trace.SpanContext) (error, error) {
	cleanupErr := trackOriginIfMissing(errors.Join(engineutil.ExecCleanupErrors(runErr), localCleanupErr), origin)
	exitErr := trackOriginIfMissing(errors.Join(runErr, localCleanupErr), origin)
	return exitErr, cleanupErr
}

// waitContainerServiceStop observes the cleanup result only after exited closes.
func waitContainerServiceStop(ctx context.Context, exited <-chan struct{}, cleanupErr *error) (bool, error) {
	return waitContainerServiceResult(ctx, exited, func() error { return *cleanupErr })
}

func waitContainerServiceResult(ctx context.Context, exited <-chan struct{}, result func() error) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-exited:
		return true, result()
	}
}
