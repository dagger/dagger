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
	Service dagql.ObjectResult[*Service]
}

func (*HostTunnel) Type() *ast.Type {
	return &ast.Type{NamedType: "HostTunnel", NonNull: true}
}

func (*HostTunnel) TypeDescription() string {
	return "The TCP endpoints of a service, available on the host of the client."
}

var _ Startable = (*HostTunnel)(nil)

// Start listens on the host for each TCP endpoint. Each connection goes to
// a new connection to the socket of the endpoint, through a listener in the
// engine. The container backends run as long as the tunnel runs.
func (t *HostTunnel) Start(ctx context.Context, running *RunningService, _ digest.Digest, _ ServiceStartOpts) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	eps, err := ServiceEndpoints(ctx, t.Service)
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

	started := map[digest.Digest]bool{}
	var backends []*RunningService
	for _, ep := range tcp {
		backend, ok := ep.Endpoint.ContainerService()
		if !ok {
			continue
		}
		bdig, err := backend.ContentPreferredDigest(ctx)
		if err != nil {
			return err
		}
		if started[bdig] {
			continue
		}
		started[bdig] = true
		b, err := svcs.StartResult(svcCtx, backend, false)
		if err != nil {
			return fmt.Errorf("start endpoint %q: %w", ep.Name, err)
		}
		cleanups = append(cleanups, func() { svcs.Detach(context.WithoutCancel(svcCtx), b) })
		backends = append(backends, b)
	}

	const bindHost = "0.0.0.0"
	const dialHost = "localhost"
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
		sock := ep.Endpoint.Socket
		proxies.Go(func(ctx context.Context) error {
			return ServeSocket(ctx, l, sock)
		})
		res, closeListener, err := bk.ListenHostToContainer(svcCtx, net.JoinHostPort(bindHost, strconv.Itoa(port)), "tcp", l.Addr().String())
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

	// When a backend exits, the tunnel exits.
	for _, b := range backends {
		if b.Wait == nil {
			continue
		}
		go func() {
			err := b.Wait(svcCtx)
			if svcCtx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("exited")
			}
			stop(fmt.Errorf("endpoint backend %s: %w", b.Host, err))
		}()
	}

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
	ServiceResultID uint64 `json:"serviceResultID,omitempty"`
}

var _ dagql.PersistedObject = (*HostTunnel)(nil)
var _ dagql.PersistedObjectDecoder = (*HostTunnel)(nil)
var _ dagql.HasDependencyResults = (*HostTunnel)(nil)

func (t *HostTunnel) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	id, err := encodePersistedObjectRef(enc, t.Service, "host tunnel service")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(persistedHostTunnelPayload{ServiceResultID: id})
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
	return &HostTunnel{Service: svc}, nil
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
