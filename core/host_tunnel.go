package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/opencontainers/go-digest"
	"github.com/sourcegraph/conc/pool"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// HostTunnel makes the TCP endpoints of a service available on the host of
// the client, at their TCP ports.
type HostTunnel struct {
	Service       dagql.ObjectResult[*Service]
	AllInterfaces bool
	Ports         []PortForward
	Random        bool
}

func (*HostTunnel) Type() *ast.Type {
	return &ast.Type{NamedType: "HostTunnel", NonNull: true}
}

func (*HostTunnel) TypeDescription() string {
	return "The TCP endpoints of a service, available on the host of the client."
}

var _ Startable = (*HostTunnel)(nil)

func tunnelBindHost(allInterfaces bool) string {
	if allInterfaces {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// Endpoints returns the TCP mapping candidates for this tunnel.
// Explicit mappings select a backend by port. They never change the service
// itself or lift a forwarding restriction from an endpoint.
func (t *HostTunnel) Endpoints(ctx context.Context) ([]NamedEndpoint, error) {
	eps, err := ServiceEndpoints(ctx, t.Service)
	if err != nil {
		return nil, err
	}
	if len(t.Ports) == 0 {
		if t.Random {
			for _, ep := range eps {
				if ep.Endpoint.EffectiveTCPPort() != nil {
					ep.Endpoint.TCPPort = new(int)
				}
			}
		}
		return eps, nil
	}
	mapped := make([]NamedEndpoint, 0, len(t.Ports))
	seen := map[int]bool{}
	for _, pf := range t.Ports {
		if pf.Protocol != "" && pf.Protocol != NetworkProtocolTCP {
			return nil, fmt.Errorf("host tunnel supports TCP mappings only")
		}
		front := 0
		if pf.Frontend != nil {
			front = *pf.Frontend
		}
		if front < 0 || front > 65535 || pf.Backend < 1 || pf.Backend > 65535 {
			return nil, fmt.Errorf("invalid TCP mapping %d:%d", front, pf.Backend)
		}
		if seen[front] {
			return nil, fmt.Errorf("duplicate mapped frontend port %d", front)
		}
		seen[front] = true
		var endpoint *ServiceEndpoint
		for _, ep := range eps {
			if p := ep.Endpoint.EffectiveTCPPort(); p != nil && *p == pf.Backend {
				if endpoint != nil {
					return nil, fmt.Errorf("multiple TCP endpoints on port %d", pf.Backend)
				}
				endpoint = ep.Endpoint.Clone()
			}
		}
		if endpoint == nil {
			if t.Service.Self().Container.Self() == nil {
				return nil, fmt.Errorf("no TCP endpoint on port %d", pf.Backend)
			}
			endpoint = NewServiceEndpoint(&Socket{Kind: SocketKindServiceTCP, Service: t.Service, Port: pf.Backend})
		}
		endpoint.TCPPort = &front
		mapped = append(mapped, NamedEndpoint{Name: "tcp-" + strconv.Itoa(front), Endpoint: endpoint})
	}
	return mapped, nil
}

// Start listens on the host for each TCP endpoint. Each connection goes to
// a new connection to the socket of the endpoint, through a listener in the
// engine. The container backends run as long as the tunnel runs.
func (t *HostTunnel) Start(ctx context.Context, running *RunningService, _ digest.Digest, opts ServiceStartOpts) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	eps, err := t.Endpoints(ctx)
	if err != nil {
		return err
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return err
	}
	svcCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	svcCtx = engine.ContextWithClientMetadata(svcCtx, clientMetadata)
	defer func() {
		if rerr != nil {
			stop(rerr)
		}
	}()

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}

	var cleanups []func()
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	defer func() {
		if rerr != nil {
			cleanup()
		}
	}()

	var tcp []NamedEndpoint
	for _, ep := range eps {
		if err := ep.Endpoint.Validate(); err != nil {
			return fmt.Errorf("endpoint %q: %w", ep.Name, err)
		}
		if ep.Endpoint.IsUDP() {
			continue
		}
		if ep.Endpoint.ForwardLevel == ForwardLevelIP {
			return fmt.Errorf("endpoint %q: forward level IP: a host tunnel forwards only TCP", ep.Name)
		}
		if ep.Endpoint.EffectiveTCPPort() != nil {
			tcp = append(tcp, ep)
		}
	}
	if len(tcp) == 0 {
		return fmt.Errorf("service has no TCP endpoints (endpoints: %s)", joinEndpointNames(eps))
	}

	backends, err := svcs.startEndpointBackends(svcCtx, tcp, opts)
	if err != nil {
		return err
	}
	for _, b := range backends.services {
		cleanups = append(cleanups, func() { svcs.Detach(context.WithoutCancel(svcCtx), b) })
	}

	bindHost := tunnelBindHost(t.AllInterfaces)
	// A client may resolve localhost to ::1, where the IPv4 listener is unreachable.
	const dialHost = "127.0.0.1"
	proxies := pool.New().WithContext(svcCtx)
	addrs := map[string]string{}
	ports := make([]Port, 0, len(tcp))
	for _, ep := range tcp {
		port := *ep.Endpoint.EffectiveTCPPort()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return fmt.Errorf("endpoint %q: listen in engine: %w", ep.Name, err)
		}
		cleanups = append(cleanups, func() { l.Close() })
		proxies.Go(func(ctx context.Context) error {
			return backends.serve(ctx, l, ep)
		})
		// Cleanup closes the stream and waits for the host to release the port.
		// Canceling it with the proxies would skip that handshake.
		res, closeListener, err := bk.ListenHostToContainer(context.WithoutCancel(svcCtx), net.JoinHostPort(bindHost, strconv.Itoa(port)), "tcp", l.Addr().String())
		if err != nil {
			return fmt.Errorf("endpoint %q: listen on host port %d: %w", ep.Name, port, err)
		}
		cleanups = append(cleanups, func() { _ = closeListener() })
		_, portStr, err := net.SplitHostPort(res.GetAddr())
		if err != nil {
			return fmt.Errorf("split host port: %w", err)
		}
		frontend, err := strconv.Atoi(portStr)
		if err != nil {
			return fmt.Errorf("parse port: %w", err)
		}
		addrs[ep.Name] = net.JoinHostPort(dialHost, portStr)
		desc := fmt.Sprintf("tunnel %s -> endpoint %s", addrs[ep.Name], ep.Name)
		ports = append(ports, Port{Port: frontend, Protocol: NetworkProtocolTCP, Description: &desc})
	}

	watchEndpointBackends(svcCtx, stop, backends.services)

	stopErr := errors.New("host tunnel stop called")
	var once sync.Once
	shutdown := func(cause error) {
		once.Do(func() {
			stop(cause)
			cleanup()
			_ = proxies.Wait()
		})
	}
	running.Host = dialHost
	running.Ports = ports
	running.EndpointAddrs = addrs
	running.Stop = func(context.Context, bool) error {
		shutdown(stopErr)
		return nil
	}
	running.Wait = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-svcCtx.Done():
			cause := context.Cause(svcCtx)
			shutdown(cause)
			if errors.Is(cause, stopErr) {
				return nil
			}
			return cause
		}
	}
	return nil
}

type persistedHostTunnelPayload struct {
	Ports           []PortForward `json:"ports,omitempty"`
	Random          bool          `json:"random,omitempty"`
	ServiceResultID uint64        `json:"serviceResultID,omitempty"`
	AllInterfaces   bool          `json:"allInterfaces,omitempty"`
}

var _ dagql.PersistedObject = (*HostTunnel)(nil)
var _ dagql.PersistedObjectDecoder = (*HostTunnel)(nil)
var _ dagql.HasDependencyResults = (*HostTunnel)(nil)

func (t *HostTunnel) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	id, err := encodePersistedObjectRef(enc, t.Service, "host tunnel service")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(persistedHostTunnelPayload{ServiceResultID: id, AllInterfaces: t.AllInterfaces, Ports: t.Ports, Random: t.Random})
}

func (*HostTunnel) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedHostTunnelPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted host tunnel payload: %w", err)
	}
	svc, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, persisted.ServiceResultID, "host tunnel service")
	if err != nil {
		return nil, err
	}
	return &HostTunnel{Service: svc, AllInterfaces: persisted.AllInterfaces, Ports: persisted.Ports, Random: persisted.Random}, nil
}

func (t *HostTunnel) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	if t == nil || t.Service.Self() == nil {
		return nil, nil
	}
	svc, err := attachServiceResult(attach, t.Service, "attach host tunnel service")
	if err != nil {
		return nil, err
	}
	t.Service = svc
	return []dagql.AnyResult{svc}, nil
}
