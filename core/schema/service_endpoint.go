package schema

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
)

type serviceEndpointSchema struct{}

var _ SchemaResolvers = &serviceEndpointSchema{}

var serviceEndpointsView = AfterVersion(engine.ServiceEndpointsVersion)

func (s *serviceEndpointSchema) Install(srv *dagql.Server) {
	core.ForwardLevels.Install(srv, serviceEndpointsView)
	srv.InstallObject(dagql.NewClass[*core.ServiceEndpoint](srv).View(serviceEndpointsView))
	srv.InstallObject(dagql.NewClass[*core.HostTunnel](srv).View(serviceEndpointsView))

	srv.InstallObject(dagql.NewClass[*core.SocketListener](srv).View(serviceEndpointsView))
	dagql.Fields[*core.SocketListener]{
		dagql.Func("socket", listenerSocket).
			View(serviceEndpointsView).
			Doc(`The socket that clients can connect to. It does not grant the right to serve.`),
	}.Install(srv)

	dagql.Fields[*core.Query]{
		dagql.Func("__newSocketListener", newSocketListener).
			View(serviceEndpointsView).
			WithInput(dagql.PerCallInput).World(dagql.WorldNeutral).
			NotReplayable("A socket listener belongs to the session that created it").
			Doc("Allocate the session object whose ID socketListener returns."),

		dagql.Func("socketListener", socketListener).
			View(serviceEndpointsView).
			WithInput(dagql.PerCallInput).World(dagql.WorldNeutral).
			NotReplayable("A socket listener belongs to the session that created it").
			Doc(`Allocate a socket listener and return its ID. The SDK registers the server separately.`),

		dagql.Func("service", s.service).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`A service with no endpoints. Add endpoints with Service.withEndpoint.`),
	}.Install(srv)

	dagql.Fields[*core.Socket]{
		dagql.Func("asServiceEndpoint", s.socketAsServiceEndpoint).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`An endpoint that connects to this socket. Add it to a service with Service.withEndpoint.`),
	}.Install(srv)

	dagql.Fields[*core.Service]{
		dagql.NodeFunc("endpoints", s.endpoints).
			View(serviceEndpointsView).
			Doc(`The names of the endpoints.`),

		dagql.NodeFunc("endpointByName", s.endpointByName).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`The endpoint with this name.`).
			Args(
				dagql.Arg("name").Doc(`The name of the endpoint. Example: "tcp-80"`),
			),

		dagql.NodeFunc("endpointByPort", s.endpointByPort).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`The endpoint with this TCP binding port. Fails if no endpoint or more than one endpoint matches.`).
			Args(dagql.Arg("port").Doc(`The TCP port on the service.`)),

		dagql.NodeFunc("endpointByPath", s.endpointByPath).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`The endpoint with this Unix socket binding path. Fails if no endpoint or more than one endpoint matches.`).
			Args(dagql.Arg("path").Doc(`The absolute path of the Unix socket on the service.`)),

		dagql.NodeFunc("withEndpoint", s.withEndpoint).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`Add an endpoint, or replace the endpoint with this name.`,
				`The endpoint keeps its backend: services that share endpoints of one container start that container one time.`).
			Args(
				dagql.Arg("name").Doc(`The name of the endpoint. Use a-z, 0-9 and hyphens.`),
				dagql.Arg("endpoint").Doc(`The endpoint.`),
			),

		dagql.NodeFunc("withEndpointName", s.withEndpointName).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`Rename an endpoint. The new name must not belong to another endpoint.`).
			Args(
				dagql.Arg("oldName").Doc(`The current name of the endpoint.`),
				dagql.Arg("newName").Doc(`The new name of the endpoint. Use a-z, 0-9 and hyphens.`),
			),

		dagql.NodeFunc("withTcpPort", s.withServiceTCPPort).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`Set the TCP binding port of an existing endpoint. The server port stays the same.`).
			Args(
				dagql.Arg("name").Doc(`The name of the endpoint.`),
				dagql.Arg("port").Doc(`The port. 0 is a random port, only for Host.tunnel.`),
			),

		dagql.NodeFunc("withoutEndpoint", s.withoutEndpoint).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`Remove the endpoint with this name.`).
			Args(
				dagql.Arg("name").Doc(`The name of the endpoint.`),
			),
	}.Install(srv)

	dagql.Fields[*core.ServiceEndpoint]{
		dagql.Func("appProtocol", s.appProtocol).
			Doc(`The IANA service name of the protocol, for example "http". It gives the URL scheme and the default TCP port.`),
		dagql.Func("withAppProtocol", s.withAppProtocol).FollowsFromInputs().
			Doc(`Set the IANA service name of the protocol.`).
			Args(dagql.Arg("protocol").Doc(`The IANA service name. Example: "http"`)),

		dagql.Func("tcpPort", s.tcpPort).
			Doc(`The port of a TCP binding. 0 is a random port. Null is no TCP binding.`,
				`Default: the port of the server, or the port of appProtocol.`),
		dagql.Func("withTcpPort", s.withTCPPort).FollowsFromInputs().
			Doc(`Set the port of a TCP binding.`).
			Args(dagql.Arg("port").Doc(`The port. 0 is a random port, only for Host.tunnel.`)),
		dagql.Func("withoutTcpPort", s.withoutTCPPort).FollowsFromInputs().
			Doc(`Remove the TCP binding.`),

		dagql.Func("unixPath", s.unixPath).
			Doc(`The path of a unix socket binding. Null is no unix socket binding.`,
				`Default: the path of the server, for a unix socket.`),
		dagql.Func("withUnixPath", s.withUnixPath).FollowsFromInputs().
			Doc(`Set the path of a unix socket binding.`).
			Args(dagql.Arg("path").Doc(`The absolute path. Example: "/run/docker.sock"`)),
		dagql.Func("withoutUnixPath", s.withoutUnixPath).FollowsFromInputs().
			Doc(`Remove the unix socket binding.`),

		dagql.Func("forwardLevel", s.forwardLevel).
			Doc(`How a binding can forward the endpoint. Default: ANY_PROTOCOL. A UDP port is always IP.`),
		dagql.Func("withForwardLevel", s.withForwardLevel).FollowsFromInputs().
			Doc(`Set how a binding can forward the endpoint. A setting that breaks the level fails.`).
			Args(dagql.Arg("level").Doc(`The forward level.`)),

		dagql.Func("socket", s.socket).FollowsFromInputs().
			Doc(`The socket of the endpoint. Connect to it from native code, or mount it with Container.withUnixSocket.`,
				`It fails at the forward level IP.`),
	}.Install(srv)

	dagql.Fields[*core.HostTunnel]{
		dagql.NodeFunc("address", s.tunnelAddress).
			DoNotCache("The address changes each time the tunnel starts.").World(dagql.WorldNeutral).
			Doc(`The local address of an endpoint, for example "127.0.0.1:54112", even when the tunnel listens on all interfaces. This starts the tunnel if needed.`).
			Args(dagql.Arg("endpoint").Doc(`The name of the endpoint.`)),

		dagql.NodeFunc("start", s.tunnelStart).
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Start the tunnel.`),

		dagql.NodeFunc("stop", s.tunnelStop).
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Stop the tunnel.`),
	}.Install(srv)

	dagql.Fields[*core.Container]{
		dagql.NodeFunc("withServiceEndpointVariable", s.withServiceEndpointVariable).FollowsFromInputs().
			View(serviceEndpointsView).
			Doc(`Set an environment variable to the URL of an endpoint of a bound service, for example "http://http.api:8080".`).
			Args(
				dagql.Arg("name").Doc(`The name of the environment variable.`),
				dagql.Arg("alias").Doc(`The alias of the service binding.`),
				dagql.Arg("endpoint").Doc(`The name of the endpoint.`),
				dagql.Arg("scheme").Doc(`The URL scheme. Default: the appProtocol of the endpoint. With no scheme, the value is "host:port".`),
			),
	}.Install(srv)
}

func (s *serviceEndpointSchema) service(ctx context.Context, _ *core.Query, _ struct{}) (*core.Service, error) {
	return &core.Service{Composite: true}, nil
}

func (s *serviceEndpointSchema) socketAsServiceEndpoint(ctx context.Context, parent *core.Socket, _ struct{}) (*core.ServiceEndpoint, error) {
	return core.NewServiceEndpoint(parent), nil
}

func (s *serviceEndpointSchema) endpoints(ctx context.Context, parent dagql.ObjectResult[*core.Service], _ struct{}) (dagql.Array[dagql.String], error) {
	eps, err := core.ServiceEndpoints(ctx, parent)
	if err != nil {
		return nil, err
	}
	names := make(dagql.Array[dagql.String], 0, len(eps))
	for _, ep := range eps {
		names = append(names, dagql.String(ep.Name))
	}
	return names, nil
}

func (s *serviceEndpointSchema) endpointByName(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Name string
}) (*core.ServiceEndpoint, error) {
	return core.LookupServiceEndpoint(ctx, parent, args.Name)
}

func (s *serviceEndpointSchema) endpointByPort(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Port int
}) (*core.ServiceEndpoint, error) {
	return core.LookupServiceEndpointByPort(ctx, parent, args.Port)
}

func (s *serviceEndpointSchema) endpointByPath(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Path string
}) (*core.ServiceEndpoint, error) {
	return core.LookupServiceEndpointByPath(ctx, parent, args.Path)
}

func (s *serviceEndpointSchema) withEndpoint(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Name     string
	Endpoint core.ServiceEndpointID
}) (*core.Service, error) {
	if err := core.ValidateEndpointName(args.Name); err != nil {
		return nil, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	inst, err := args.Endpoint.Load(ctx, srv)
	if err != nil {
		return nil, err
	}
	ep := inst.Self().Clone()
	if err := ep.Validate(); err != nil {
		return nil, fmt.Errorf("endpoint %q: %w", args.Name, err)
	}
	eps, err := core.ServiceEndpoints(ctx, parent)
	if err != nil {
		return nil, err
	}
	eps = slices.DeleteFunc(eps, func(e core.NamedEndpoint) bool { return e.Name == args.Name })
	eps = append(eps, core.NamedEndpoint{Name: args.Name, Endpoint: ep})
	return core.WithServiceEndpoints(parent.Self(), eps), nil
}

func (s *serviceEndpointSchema) withEndpointName(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	OldName string
	NewName string
}) (*core.Service, error) {
	if err := core.ValidateEndpointName(args.NewName); err != nil {
		return nil, err
	}
	eps, err := core.ServiceEndpoints(ctx, parent)
	if err != nil {
		return nil, err
	}
	idx := slices.IndexFunc(eps, func(ep core.NamedEndpoint) bool { return ep.Name == args.OldName })
	if idx < 0 {
		return nil, fmt.Errorf("service has no endpoint %q", args.OldName)
	}
	if args.OldName == args.NewName {
		return parent.Self().Clone(), nil
	}
	if slices.ContainsFunc(eps, func(ep core.NamedEndpoint) bool { return ep.Name == args.NewName }) {
		return nil, fmt.Errorf("service already has an endpoint %q", args.NewName)
	}
	eps[idx].Name = args.NewName
	return core.WithServiceEndpoints(parent.Self(), eps), nil
}

func (s *serviceEndpointSchema) withServiceTCPPort(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Name string
	Port int
}) (*core.Service, error) {
	eps, err := core.ServiceEndpoints(ctx, parent)
	if err != nil {
		return nil, err
	}
	for i, ep := range eps {
		if ep.Name == args.Name {
			updated, err := setTCPPort(ep.Endpoint, args.Port)
			if err != nil {
				return nil, err
			}
			eps[i].Endpoint = updated
			return core.WithServiceEndpoints(parent.Self(), eps), nil
		}
	}
	return nil, fmt.Errorf("service has no endpoint %q", args.Name)
}

func (s *serviceEndpointSchema) withoutEndpoint(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Name string
}) (*core.Service, error) {
	eps, err := core.ServiceEndpoints(ctx, parent)
	if err != nil {
		return nil, err
	}
	n := len(eps)
	eps = slices.DeleteFunc(eps, func(e core.NamedEndpoint) bool { return e.Name == args.Name })
	if len(eps) == n {
		return nil, fmt.Errorf("service has no endpoint %q", args.Name)
	}
	return core.WithServiceEndpoints(parent.Self(), eps), nil
}

// updateEndpoint returns a copy of the endpoint with fn applied. The result
// must agree with the forward level.
func updateEndpoint(parent *core.ServiceEndpoint, fn func(*core.ServiceEndpoint) error) (*core.ServiceEndpoint, error) {
	ep := parent.Clone()
	if err := fn(ep); err != nil {
		return nil, err
	}
	if err := ep.Validate(); err != nil {
		return nil, err
	}
	return ep, nil
}

func (s *serviceEndpointSchema) appProtocol(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (dagql.Nullable[dagql.String], error) {
	if parent.AppProtocol == "" {
		return dagql.Null[dagql.String](), nil
	}
	return dagql.NonNull(dagql.String(parent.AppProtocol)), nil
}

func (s *serviceEndpointSchema) withAppProtocol(ctx context.Context, parent *core.ServiceEndpoint, args struct {
	Protocol string
}) (*core.ServiceEndpoint, error) {
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		ep.AppProtocol = args.Protocol
		return nil
	})
}

func (s *serviceEndpointSchema) tcpPort(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (dagql.Nullable[dagql.Int], error) {
	port := parent.EffectiveTCPPort()
	if port == nil {
		return dagql.Null[dagql.Int](), nil
	}
	return dagql.NonNull(dagql.Int(*port)), nil
}

func (s *serviceEndpointSchema) withTCPPort(ctx context.Context, parent *core.ServiceEndpoint, args struct {
	Port int
}) (*core.ServiceEndpoint, error) {
	return setTCPPort(parent, args.Port)
}

func setTCPPort(parent *core.ServiceEndpoint, port int) (*core.ServiceEndpoint, error) {
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d", port)
	}
	if parent.IsUDP() {
		return nil, fmt.Errorf("a UDP port has no TCP binding")
	}
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		ep.TCPPort = &port
		ep.TCPRemoved = false
		return nil
	})
}

func (s *serviceEndpointSchema) withoutTCPPort(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (*core.ServiceEndpoint, error) {
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		ep.TCPPort = nil
		ep.TCPRemoved = true
		return nil
	})
}

func (s *serviceEndpointSchema) unixPath(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (dagql.Nullable[dagql.String], error) {
	if parent.UnixPath == nil {
		return dagql.Null[dagql.String](), nil
	}
	return dagql.NonNull(dagql.String(*parent.UnixPath)), nil
}

func (s *serviceEndpointSchema) withUnixPath(ctx context.Context, parent *core.ServiceEndpoint, args struct {
	Path string
}) (*core.ServiceEndpoint, error) {
	if !path.IsAbs(args.Path) {
		return nil, fmt.Errorf("unix path %q is not absolute", args.Path)
	}
	if parent.IsUDP() {
		return nil, fmt.Errorf("a UDP port has no unix socket binding")
	}
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		p := path.Clean(args.Path)
		ep.UnixPath = &p
		return nil
	})
}

func (s *serviceEndpointSchema) withoutUnixPath(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (*core.ServiceEndpoint, error) {
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		ep.UnixPath = nil
		return nil
	})
}

func (s *serviceEndpointSchema) forwardLevel(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (core.ForwardLevel, error) {
	return parent.ForwardLevel, nil
}

func (s *serviceEndpointSchema) withForwardLevel(ctx context.Context, parent *core.ServiceEndpoint, args struct {
	Level core.ForwardLevel
}) (*core.ServiceEndpoint, error) {
	return updateEndpoint(parent, func(ep *core.ServiceEndpoint) error {
		ep.ForwardLevel = args.Level
		return nil
	})
}

func (s *serviceEndpointSchema) socket(ctx context.Context, parent *core.ServiceEndpoint, _ struct{}) (*core.Socket, error) {
	if parent.ForwardLevel == core.ForwardLevelIP {
		return nil, fmt.Errorf("an endpoint at the forward level IP has no socket: bind its service with Container.withServiceBinding")
	}
	sock := *parent.Socket
	return &sock, nil
}

func (s *serviceEndpointSchema) tunnelStart(ctx context.Context, parent dagql.ObjectResult[*core.HostTunnel], _ struct{}) (res dagql.Result[core.HostTunnelID], _ error) {
	if _, err := startHostTunnel(ctx, parent); err != nil {
		return res, err
	}
	id, err := parent.ID()
	if err != nil {
		return res, err
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.NewID[*core.HostTunnel](id))
}

func startHostTunnel(ctx context.Context, tunnel dagql.ObjectResult[*core.HostTunnel]) (*core.RunningService, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return nil, err
	}
	dig, err := tunnel.ContentPreferredDigest(ctx)
	if err != nil {
		return nil, err
	}
	return svcs.StartWithOpts(ctx, dig, tunnel.Self(), core.ServiceStartOpts{ClientSpecific: true})
}

func (s *serviceEndpointSchema) tunnelAddress(ctx context.Context, parent dagql.ObjectResult[*core.HostTunnel], args struct {
	Endpoint string
}) (dagql.String, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return "", err
	}
	dig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	running, err := svcs.Get(ctx, dig, true)
	if err != nil {
		// Do not expose any host ports for an invalid address request.
		eps, lookupErr := core.ServiceEndpoints(ctx, parent.Self().Service)
		if lookupErr != nil {
			return "", lookupErr
		}
		if !slices.ContainsFunc(eps, func(ep core.NamedEndpoint) bool {
			return ep.Name == args.Endpoint && ep.Endpoint.EffectiveTCPPort() != nil
		}) {
			return "", fmt.Errorf("host tunnel has no TCP endpoint %q", args.Endpoint)
		}
		running, err = startHostTunnel(ctx, parent)
		if err != nil {
			return "", err
		}
	}
	addr, ok := running.EndpointAddrs[args.Endpoint]
	if !ok {
		return "", fmt.Errorf("host tunnel has no TCP endpoint %q", args.Endpoint)
	}
	return dagql.String(addr), nil
}

func (s *serviceEndpointSchema) tunnelStop(ctx context.Context, parent dagql.ObjectResult[*core.HostTunnel], _ struct{}) (core.Void, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return core.Void{}, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return core.Void{}, err
	}
	dig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return core.Void{}, err
	}
	return core.Void{}, svcs.Stop(ctx, dig, false, true)
}

type withServiceEndpointVariableArgs struct {
	Name     string
	Alias    string
	Endpoint string
	Scheme   string `default:""`
}

func (s *serviceEndpointSchema) withServiceEndpointVariable(ctx context.Context, parent dagql.ObjectResult[*core.Container], args withServiceEndpointVariableArgs) (*core.Container, error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	if err := cache.EvaluateParts(ctx, parent, core.ContainerPartMetadata); err != nil {
		return nil, err
	}
	var bound dagql.ObjectResult[*core.Service]
	for _, bnd := range parent.Self().Services {
		if slices.Contains(bnd.Aliases, args.Alias) {
			bound = bnd.Service
		}
	}
	if bound.Self() == nil {
		return nil, fmt.Errorf("no service binding with alias %q: bind it with withServiceBinding", args.Alias)
	}
	ep, err := core.LookupServiceEndpoint(ctx, bound, args.Endpoint)
	if err != nil {
		return nil, err
	}
	port := ep.EffectiveTCPPort()
	if port == nil || *port == 0 {
		return nil, fmt.Errorf("endpoint %q has no fixed TCP port", args.Endpoint)
	}
	value := args.Endpoint + "." + args.Alias + ":" + strconv.Itoa(*port)
	scheme := args.Scheme
	if scheme == "" {
		scheme = ep.AppProtocol
	}
	if scheme != "" {
		value = scheme + "://" + value
	}

	ctr, parentPendingLazy, err := cloneContainerForSchemaChild(ctx, parent)
	if err != nil {
		return nil, err
	}
	ctr, err = ctr.UpdateImageConfig(ctx, func(cfg dockerspec.DockerOCIImageConfig) dockerspec.DockerOCIImageConfig {
		cfg.Env = core.AddEnv(cfg.Env, args.Name, value)
		return cfg
	})
	if err != nil {
		return nil, err
	}
	if parentPendingLazy {
		ctr.Lazy = &core.ContainerWithEnvVariableLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Name:      args.Name,
			Value:     value,
		}
	}
	return ctr, nil
}
