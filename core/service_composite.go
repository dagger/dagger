package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"

	"github.com/opencontainers/go-digest"
	"github.com/sourcegraph/conc/pool"
)

// endpointPlacement says which address each endpoint of a composite service
// has.
//
// If one container serves every endpoint at its own port, the service has
// the address of that container: the placement is direct. Otherwise the
// service gets a new address, where a listener serves each TCP endpoint, and
// each IP-level endpoint keeps the address of its own container. Listeners
// never go in the network namespace of a container: other services can use
// the same container.
type endpointPlacement struct {
	// direct is the container service whose address is the service
	// address, for a direct placement.
	direct dagql.ObjectResult[*Service]
	// own holds the IP-level endpoints that keep the address of their own
	// container, by endpoint name.
	own map[string]dagql.ObjectResult[*Service]
}

func placeEndpoints(ctx context.Context, svc *Service) (*endpointPlacement, error) {
	placement := &endpointPlacement{own: map[string]dagql.ObjectResult[*Service]{}}
	var direct dagql.ObjectResult[*Service]
	var directDig digest.Digest
	isDirect := svc.CustomHostname == ""
	for _, ep := range svc.Endpoints {
		backend, ok := ep.Endpoint.ContainerService()
		if !ok {
			if ep.Endpoint.Socket.Kind == SocketKindModule || ep.Endpoint.EffectiveTCPPort() != nil {
				isDirect = false
			}
			continue
		}
		if ep.Endpoint.ForwardLevel == ForwardLevelIP {
			placement.own[ep.Name] = backend
		}
		bdig, err := backend.ContentPreferredDigest(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case directDig == "":
			direct, directDig = backend, bdig
		case bdig != directDig:
			isDirect = false
		}
		if !servedNatively(ep.Endpoint) {
			isDirect = false
		}
	}
	if isDirect && direct.Self() != nil {
		placement.direct = direct
		clear(placement.own)
	}
	return placement, nil
}

// servedNatively reports whether the container serves the endpoint at the
// TCP port of the endpoint, or the endpoint has no TCP binding.
func servedNatively(ep *ServiceEndpoint) bool {
	port := ep.EffectiveTCPPort()
	if port == nil {
		return true
	}
	server, ok := ep.ServerPort()
	return ok && ep.Socket.Kind == SocketKindServiceTCP && *port == server
}

// directHostname is the host name of a composite service with a direct
// placement: the host name of its container.
func (svc *Service) directHostname(ctx context.Context) (string, bool, error) {
	if !svc.Composite || svc.CustomHostname != "" {
		return "", false, nil
	}
	placement, err := placeEndpoints(ctx, svc)
	if err != nil {
		return "", false, err
	}
	if placement.direct.Self() == nil {
		return "", false, nil
	}
	host, err := backendHostname(ctx, placement.direct)
	return host, true, err
}

func backendHostname(ctx context.Context, backend dagql.ObjectResult[*Service]) (string, error) {
	dig, err := backend.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	return backend.Self().Hostname(ctx, dig)
}

// EndpointHostAliases returns the extra host names that a binding of the
// service under alias gives, by target host name: <endpoint>.<alias> for each
// endpoint with a TCP port. single is false if the endpoints have more than
// one address: then the alias alone does not resolve.
func EndpointHostAliases(ctx context.Context, svc dagql.ObjectResult[*Service], serviceHost, alias string) (_ map[string][]string, single bool, _ error) {
	eps, err := ServiceEndpoints(ctx, svc)
	if err != nil {
		return nil, false, err
	}
	aliases := map[string][]string{}
	single = true
	placement := &endpointPlacement{}
	if svc.Self().Composite {
		placement, err = placeEndpoints(ctx, svc.Self())
		if err != nil {
			return nil, false, err
		}
	}
	for _, ep := range eps {
		if ep.Endpoint.EffectiveTCPPort() == nil && !ep.Endpoint.IsUDP() {
			continue
		}
		target := serviceHost
		if own, ok := placement.own[ep.Name]; ok {
			target, err = backendHostname(ctx, own)
			if err != nil {
				return nil, false, err
			}
			single = false
		}
		aliases[target] = append(aliases[target], ep.Name+"."+alias)
	}
	return aliases, single, nil
}

// UnixEndpointMounts returns the unix socket bindings of the service: a
// socket for each endpoint with a unix path, by path.
func UnixEndpointMounts(ctx context.Context, svc dagql.ObjectResult[*Service]) (map[string]*Socket, error) {
	eps, err := ServiceEndpoints(ctx, svc)
	if err != nil {
		return nil, err
	}
	mounts := map[string]*Socket{}
	for _, ep := range eps {
		if ep.Endpoint.UnixPath == nil {
			continue
		}
		if ep.Endpoint.ForwardLevel != ForwardLevelAnyProtocol {
			return nil, fmt.Errorf("endpoint %q: forward level %s does not permit a unix socket binding", ep.Name, ep.Endpoint.ForwardLevel)
		}
		p := *ep.Endpoint.UnixPath
		if other, ok := mounts[p]; ok && other != nil {
			return nil, fmt.Errorf("endpoints bind the same unix path %s", p)
		}
		mounts[p] = ep.Endpoint.Socket
	}
	return mounts, nil
}

func (placement *endpointPlacement) validate(eps []NamedEndpoint) error {
	if len(eps) == 0 {
		return errors.New("service has no endpoints")
	}
	for _, ep := range eps {
		if err := ep.Endpoint.Validate(); err != nil {
			return fmt.Errorf("endpoint %q: %w", ep.Name, err)
		}
	}
	// Check every port before anything starts, so that a conflict gives a
	// clear error.
	if placement.direct.Self() == nil {
		used := map[int]string{}
		for _, ep := range eps {
			if _, ok := placement.own[ep.Name]; ok {
				continue
			}
			port := ep.Endpoint.EffectiveTCPPort()
			if port == nil {
				continue
			}
			if *port == 0 {
				return fmt.Errorf("endpoint %q: a random port works only with Host.tunnel", ep.Name)
			}
			if other, ok := used[*port]; ok {
				return fmt.Errorf("endpoints %q and %q use the same TCP port %d", other, ep.Name, *port)
			}
			used[*port] = ep.Name
		}
	}

	return nil
}

// A listener forwards to the instance acquired at startup. A late connection
// must not start a new instance after the original one stops.
type endpointBackends struct {
	services []*RunningService
	byName   map[string]*RunningService
}

// A composite or tunnel already has a detached service context. Restore
// caller cancellation while acquiring its backends, including when waiting
// for another caller to finish starting a module server.
func (opts ServiceStartOpts) backendStartupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if opts.startupDone != nil {
		go func() {
			select {
			case <-opts.startupDone:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

// startEndpointBackends starts each container and module server once. On failure, release
// every reference acquired before the failed start.
func (ss *Services) startEndpointBackends(ctx context.Context, eps []NamedEndpoint, opts ServiceStartOpts) (_ *endpointBackends, rerr error) {
	ctx, cancel := opts.backendStartupContext(ctx)
	defer cancel()
	backends := &endpointBackends{byName: make(map[string]*RunningService)}
	defer func() {
		if rerr != nil {
			for _, b := range backends.services {
				ss.Detach(context.WithoutCancel(ctx), b)
			}
		}
	}()
	started := map[digest.Digest]*RunningService{}
	for _, ep := range eps {
		var key digest.Digest
		var start func() (*RunningService, error)
		var err error
		if sock := ep.Endpoint.Socket; sock.Kind == SocketKindModule {
			server := moduleSocketServer{sock.Server}
			key, err = server.key(ctx)
			start = func() (*RunningService, error) { return ss.Start(ctx, key, server, false) }
		} else if backend, ok := ep.Endpoint.ContainerService(); ok {
			key, err = backend.ContentPreferredDigest(ctx)
			start = func() (*RunningService, error) { return ss.StartResult(ctx, backend, false) }
		} else {
			continue
		}
		if err != nil {
			return nil, err
		}
		b := started[key]
		if b == nil {
			b, err = start()
			if err != nil {
				return nil, fmt.Errorf("start endpoint %q: %w", ep.Name, err)
			}
			started[key] = b
			backends.services = append(backends.services, b)
		}
		backends.byName[ep.Name] = b
	}
	return backends, nil
}

// A service or tunnel ends when any of its backends exits.
func watchEndpointBackends(svcCtx context.Context, stop context.CancelCauseFunc, backends []*RunningService) {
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
}

func (svc *Service) startComposite(ctx context.Context, running *RunningService, dig digest.Digest, opts ServiceStartOpts) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return err
	}
	placement, err := placeEndpoints(ctx, svc)
	if err != nil {
		return err
	}

	if err := placement.validate(svc.Endpoints); err != nil {
		return err
	}
	backends, err := svcs.startEndpointBackends(ctx, svc.Endpoints, opts)
	if err != nil {
		return err
	}

	svcCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	release := func(context.Context) {}
	var listening []net.Listener
	closeListeners := func() {
		for _, l := range listening {
			l.Close()
		}
	}
	listeners := pool.New().WithContext(svcCtx)

	// The container backends run as long as the service runs.
	defer func() {
		if rerr != nil {
			stop(rerr)
			closeListeners()
			_ = listeners.Wait()
			release(context.WithoutCancel(ctx))
			for _, b := range backends.services {
				svcs.Detach(context.WithoutCancel(ctx), b)
			}
		}
	}()
	var host string
	if placement.direct.Self() != nil {
		// Direct placement has exactly one container.
		host = backends.services[0].Host
	} else {
		name, err := svc.Hostname(ctx, dig)
		if err != nil {
			return err
		}
		clientMetadata, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return err
		}
		domain, err := svc.networkDomain(ctx, query, clientMetadata.SessionID)
		if err != nil {
			return err
		}
		host = name + "." + domain
		if len(placement.own) > 0 {
			running.endpointFQDNs = make(map[string]string, len(placement.own))
			for endpoint, backend := range placement.own {
				name, err := backendHostname(ctx, backend)
				if err != nil {
					return err
				}
				running.endpointFQDNs[name] = backends.byName[endpoint].Host
			}
		}
		netNS, err := bk.NewNetworkNamespace(ctx, host)
		if err != nil {
			return fmt.Errorf("new network namespace: %w", err)
		}
		release = func(ctx context.Context) { netNS.Release(ctx) }
		for _, ep := range svc.Endpoints {
			if _, ok := placement.own[ep.Name]; ok {
				continue
			}
			port := ep.Endpoint.EffectiveTCPPort()
			if port == nil {
				continue
			}
			l, err := engineutil.RunInNetNS(ctx, bk, netNS, func() (net.Listener, error) {
				return net.Listen("tcp", fmt.Sprintf(":%d", *port))
			})
			if err != nil {
				return fmt.Errorf("endpoint %q: listen on TCP port %d: %w", ep.Name, *port, err)
			}
			listening = append(listening, l)
			listeners.Go(func(ctx context.Context) error {
				return backends.serve(ctx, l, ep)
			})
		}
	}

	ports, err := svc.Ports(ctx, dig)
	if err != nil {
		return err
	}

	watchEndpointBackends(svcCtx, stop, backends.services)

	stopErr := errors.New("service stop called")
	exited := make(chan struct{})
	var exitErr error
	go func() {
		defer close(exited)
		<-svcCtx.Done()
		closeListeners()
		_ = listeners.Wait()
		if cause := context.Cause(svcCtx); !errors.Is(cause, stopErr) {
			exitErr = cause
		}
	}()

	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			stop(stopErr)
			waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			select {
			case <-exited:
			case <-waitCtx.Done():
			}
			release(waitCtx)
			for _, b := range backends.services {
				svcs.Detach(waitCtx, b)
			}
		})
	}

	running.Host = host
	running.Ports = ports
	running.Stop = func(context.Context, bool) error {
		shutdown()
		return nil
	}
	running.Wait = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-exited:
			shutdown()
			return exitErr
		}
	}
	return nil
}

func (backends *endpointBackends) serve(ctx context.Context, l net.Listener, ep NamedEndpoint) error {
	sock := ep.Endpoint.Socket
	if running := backends.byName[ep.Name]; running != nil {
		if sock.Kind == SocketKindModule {
			return serveSocket(ctx, l, sock.Kind, running.moduleSocket.connectNative)
		}
		return serveSocket(ctx, l, sock.Kind, func(ctx context.Context) (SocketConn, error) {
			// The tunnel or composite service owns the reference.
			return sock.dialRunningService(ctx, running, func() {})
		})
	}
	return ServeSocket(ctx, l, sock)
}

// ServeSocket accepts connections on the listener, and forwards each one to a
// new connection to the socket. It returns when the listener closes.
func ServeSocket(ctx context.Context, l net.Listener, sock *Socket) error {
	return serveSocket(ctx, l, sock.Kind, sock.Connect)
}

func serveSocket(ctx context.Context, l net.Listener, kind SocketKind, connect func(context.Context) (SocketConn, error)) error {
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept: %w", err)
		}
		go func() {
			remote, err := connect(ctx)
			if err != nil {
				slog.WarnContext(ctx, "failed to connect to socket", "kind", kind, "err", err)
				_ = conn.Close()
				return
			}
			stop := context.AfterFunc(ctx, func() {
				conn.Close()
				remote.Close()
			})
			defer stop()
			PipeSocketConn(conn, remote)
		}()
	}
}

// endpointNames returns the names of the endpoints, sorted.
func endpointNames(eps []NamedEndpoint) []string {
	names := make([]string, 0, len(eps))
	for _, ep := range eps {
		names = append(names, ep.Name)
	}
	sort.Strings(names)
	return names
}

func joinEndpointNames(eps []NamedEndpoint) string {
	return strings.Join(endpointNames(eps), ", ")
}

// serviceUnixMount is a unix socket binding of a bound service.
type serviceUnixMount struct {
	path string
	sock *Socket
}

func (m serviceUnixMount) mountState() *execMountState {
	return &execMountState{
		Dest:      m.path,
		MountType: pb.MountType_SSH,
		SSH:       &execSSHMountConfig{Socket: m.sock, Mode: 0o666},
	}
}

// ServiceUnixMounts returns the unix socket bindings of the bound services,
// sorted by path.
func ServiceUnixMounts(ctx context.Context, bindings ServiceBindings) ([]serviceUnixMount, error) {
	var mounts []serviceUnixMount
	seen := map[string]bool{}
	for _, bnd := range bindings {
		socks, err := UnixEndpointMounts(ctx, bnd.Service)
		if err != nil {
			return nil, fmt.Errorf("service binding %q: %w", bnd.Hostname, err)
		}
		for p, sock := range socks {
			if seen[p] {
				return nil, fmt.Errorf("two service bindings use the unix path %s", p)
			}
			seen[p] = true
			mounts = append(mounts, serviceUnixMount{path: p, sock: sock})
		}
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].path < mounts[j].path })
	return mounts, nil
}
