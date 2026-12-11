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
	"github.com/dagger/dagger/network"
	"github.com/opencontainers/go-digest"
	"github.com/sourcegraph/conc/pool"
)

// endpointPlacement says which address each endpoint of a composite service
// has.
//
// With one container backend, the service has the address of that
// container, and the other endpoints are listeners in its network
// namespace. Otherwise the service has a synthetic address, and each IP-level
// endpoint keeps the address of its own container.
type endpointPlacement struct {
	// primary is the container service whose address is the service
	// address. It is zero for a synthetic address.
	primary dagql.ObjectResult[*Service]
	// own holds the IP-level endpoints that keep the address of their own
	// container, by endpoint name.
	own map[string]dagql.ObjectResult[*Service]
}

func placeEndpoints(ctx context.Context, eps []NamedEndpoint) (*endpointPlacement, error) {
	placement := &endpointPlacement{own: map[string]dagql.ObjectResult[*Service]{}}
	containers := map[digest.Digest]dagql.ObjectResult[*Service]{}
	for _, ep := range eps {
		svc, ok := ep.Endpoint.ContainerService()
		if !ok {
			continue
		}
		dig, err := svc.ContentPreferredDigest(ctx)
		if err != nil {
			return nil, err
		}
		containers[dig] = svc
	}
	if len(containers) == 1 {
		for _, svc := range containers {
			placement.primary = svc
		}
		return placement, nil
	}
	for _, ep := range eps {
		if ep.Endpoint.ForwardLevel != ForwardLevelIP {
			continue
		}
		svc, _ := ep.Endpoint.ContainerService()
		placement.own[ep.Name] = svc
	}
	return placement, nil
}

// native reports whether the primary container serves the endpoint itself,
// at the TCP port of the endpoint.
func (p *endpointPlacement) native(ctx context.Context, ep *ServiceEndpoint) bool {
	if p.primary.Self() == nil || ep.Socket.Kind == SocketKindServiceUnix {
		return false
	}
	svc, ok := ep.ContainerService()
	if !ok {
		return false
	}
	if !sameResult(ctx, svc, p.primary) {
		return false
	}
	if ep.IsUDP() {
		return true
	}
	server, _ := ep.ServerPort()
	port := ep.EffectiveTCPPort()
	return port != nil && *port == server
}

func sameResult(ctx context.Context, a, b dagql.ObjectResult[*Service]) bool {
	da, err := a.ContentPreferredDigest(ctx)
	if err != nil {
		return false
	}
	db, err := b.ContentPreferredDigest(ctx)
	return err == nil && da == db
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
		placement, err = placeEndpoints(ctx, eps)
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
			dig, err := own.ContentPreferredDigest(ctx)
			if err != nil {
				return nil, false, err
			}
			target, err = own.Self().Hostname(ctx, dig)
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

func (svc *Service) startComposite(ctx context.Context, running *RunningService, dig digest.Digest) (rerr error) {
	if running == nil {
		return fmt.Errorf("running service is nil")
	}
	if len(svc.Endpoints) == 0 {
		return errors.New("service has no endpoints")
	}
	for _, ep := range svc.Endpoints {
		if err := ep.Endpoint.Validate(); err != nil {
			return fmt.Errorf("endpoint %q: %w", ep.Name, err)
		}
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
	placement, err := placeEndpoints(ctx, svc.Endpoints)
	if err != nil {
		return err
	}

	// The container backends run as long as the service runs.
	var backends []*RunningService
	detachBackends := func() {
		for _, b := range backends {
			svcs.Detach(context.WithoutCancel(ctx), b)
		}
	}
	defer func() {
		if rerr != nil {
			detachBackends()
		}
	}()
	started := map[digest.Digest]*RunningService{}
	for _, ep := range svc.Endpoints {
		backend, ok := ep.Endpoint.ContainerService()
		if !ok {
			continue
		}
		bdig, err := backend.ContentPreferredDigest(ctx)
		if err != nil {
			return err
		}
		if _, ok := started[bdig]; ok {
			continue
		}
		b, err := svcs.StartResult(ctx, backend, false)
		if err != nil {
			return fmt.Errorf("start endpoint %q: %w", ep.Name, err)
		}
		started[bdig] = b
		backends = append(backends, b)
	}

	var ns engineutil.Namespaced
	var host string
	release := func(context.Context) {}
	if placement.primary.Self() != nil {
		pdig, err := placement.primary.ContentPreferredDigest(ctx)
		if err != nil {
			return err
		}
		primary := started[pdig]
		ns = engineutil.NewDirectNS(primary.ContainerID)
		host = primary.Host
	} else {
		name, err := svc.Hostname(ctx, dig)
		if err != nil {
			return err
		}
		clientMetadata, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return err
		}
		host = name + "." + network.SessionDomain(clientMetadata.SessionID)
		netNS, err := bk.NewNetworkNamespace(ctx, host)
		if err != nil {
			return fmt.Errorf("new network namespace: %w", err)
		}
		ns = netNS
		release = func(ctx context.Context) { netNS.Release(ctx) }
	}

	// Check every port before any listener opens, so that a conflict
	// gives a clear error.
	used := map[int]string{}
	for _, ep := range svc.Endpoints {
		if _, ok := placement.own[ep.Name]; ok {
			continue
		}
		port := ep.Endpoint.EffectiveTCPPort()
		if port == nil {
			continue
		}
		if *port == 0 {
			release(context.WithoutCancel(ctx))
			return fmt.Errorf("endpoint %q: a random port works only with Host.tunnel", ep.Name)
		}
		if other, ok := used[*port]; ok {
			release(context.WithoutCancel(ctx))
			return fmt.Errorf("endpoints %q and %q use the same TCP port %d", other, ep.Name, *port)
		}
		used[*port] = ep.Name
	}

	svcCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	listeners := pool.New().WithContext(svcCtx)
	var listening []net.Listener
	closeAll := func() {
		for _, l := range listening {
			l.Close()
		}
	}
	for _, ep := range svc.Endpoints {
		if _, ok := placement.own[ep.Name]; ok {
			continue
		}
		port := ep.Endpoint.EffectiveTCPPort()
		if port == nil {
			continue
		}
		if placement.native(ctx, ep.Endpoint) {
			continue
		}
		var l net.Listener
		l, err = engineutil.RunInNetNS(ctx, bk, ns, func() (net.Listener, error) {
			return net.Listen("tcp", fmt.Sprintf(":%d", *port))
		})
		if err != nil {
			err = fmt.Errorf("endpoint %q: listen on TCP port %d: %w", ep.Name, *port, err)
			break
		}
		listening = append(listening, l)
		sock := ep.Endpoint.Socket
		listeners.Go(func(ctx context.Context) error {
			return ServeSocket(ctx, l, sock)
		})
	}
	if err != nil {
		closeAll()
		stop(err)
		release(context.WithoutCancel(ctx))
		return err
	}

	exited := make(chan struct{})
	var exitErr error
	go func() {
		defer close(exited)
		<-svcCtx.Done()
		closeAll()
		exitErr = listeners.Wait()
	}()

	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			stop(errors.New("service stop called"))
			waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			select {
			case <-exited:
			case <-waitCtx.Done():
			}
			release(waitCtx)
			detachBackends()
		})
	}

	ports, err := svc.Ports(ctx, dig)
	if err != nil {
		shutdown()
		return err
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

// ServeSocket accepts connections on the listener, and forwards each one to a
// new connection to the socket. It returns when the listener closes.
func ServeSocket(ctx context.Context, l net.Listener, sock *Socket) error {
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
			remote, err := sock.Connect(ctx)
			if err != nil {
				slog.WarnContext(ctx, "failed to connect to socket", "kind", sock.Kind, "err", err)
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
