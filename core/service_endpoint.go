package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// ForwardLevel says how a binding can forward an endpoint. Each level permits
// less forwarding than the level before it.
type ForwardLevel string

var ForwardLevels = dagql.NewEnum[ForwardLevel]()

var (
	ForwardLevelAnyProtocol = ForwardLevels.Register("ANY_PROTOCOL",
		`Forwarding is permitted to a unix socket, to any TCP port, or to a native connection.`)
	ForwardLevelTCPAnyPort = ForwardLevels.Register("TCP_ANY_PORT",
		`Forwarding is permitted only to a TCP port.`,
		`Use this for servers whose clients connect again to the same address, for example to follow URLs.`)
	ForwardLevelTCPSamePort = ForwardLevels.Register("TCP_SAME_PORT",
		`Forwarding is permitted only to a TCP port with the same number.`,
		`Use this for servers that tell clients their port.`)
	ForwardLevelIP = ForwardLevels.Register("IP",
		`Forwarding is permitted only at the IP layer: all ports, UDP, and the IP address of the client are kept.`,
		`Use this for FTP, SIP, and access control by IP address. Only a port of a container can have this level.`)
)

func (ForwardLevel) Type() *ast.Type {
	return &ast.Type{NamedType: "ForwardLevel", NonNull: true}
}

func (ForwardLevel) TypeDescription() string {
	return "How a binding can forward a service endpoint. Each level permits less forwarding than the level before it."
}

func (ForwardLevel) Decoder() dagql.InputDecoder { return ForwardLevels }

func (level ForwardLevel) ToLiteral() call.Literal { return ForwardLevels.Literal(level) }

func (level ForwardLevel) rank() int {
	switch level {
	case ForwardLevelTCPAnyPort:
		return 1
	case ForwardLevelTCPSamePort:
		return 2
	case ForwardLevelIP:
		return 3
	default:
		return 0
	}
}

// SocketKindServiceUDP is a UDP port of a service. A client cannot connect to
// it as a stream: only a binding at the IP layer reaches it.
const SocketKindServiceUDP SocketKind = "service_udp"

// ServiceEndpoint is one way to connect to a service. Its socket is the
// backend. The other fields configure bindings.
type ServiceEndpoint struct {
	Socket *Socket

	AppProtocol string
	// TCPPort is the port of a TCP binding. 0 is a random port.
	TCPPort *int
	// TCPRemoved is set by withoutTcpPort: appProtocol does not give a port.
	TCPRemoved bool
	// UnixPath is the path of a unix socket binding.
	UnixPath *string

	ForwardLevel ForwardLevel
}

func (*ServiceEndpoint) Type() *ast.Type {
	return &ast.Type{NamedType: "ServiceEndpoint", NonNull: true}
}

func (*ServiceEndpoint) TypeDescription() string {
	return "One way to connect to a service: a port, a unix socket, a stdio server, or any socket. A backend serves it, and a binding puts it in a network."
}

// NewServiceEndpoint returns an endpoint for the socket, with the defaults of
// its kind.
func NewServiceEndpoint(sock *Socket) *ServiceEndpoint {
	cp := *sock
	ep := &ServiceEndpoint{Socket: &cp, ForwardLevel: ForwardLevelAnyProtocol}
	switch sock.Kind {
	case SocketKindServiceTCP:
		port := sock.Port
		ep.TCPPort = &port
	case SocketKindServiceUDP:
		ep.ForwardLevel = ForwardLevelIP
	case SocketKindServiceUnix:
		p := sock.Path
		ep.UnixPath = &p
	case SocketKindHostIP:
		port := sock.PortForwardVal.FrontendOrBackendPort()
		ep.TCPPort = &port
	}
	return ep
}

func (ep *ServiceEndpoint) Clone() *ServiceEndpoint {
	cp := *ep
	if ep.Socket != nil {
		sock := *ep.Socket
		cp.Socket = &sock
	}
	if ep.TCPPort != nil {
		p := *ep.TCPPort
		cp.TCPPort = &p
	}
	if ep.UnixPath != nil {
		p := *ep.UnixPath
		cp.UnixPath = &p
	}
	return &cp
}

// ServerPort is the port where a container serves the endpoint.
func (ep *ServiceEndpoint) ServerPort() (int, bool) {
	switch ep.Socket.Kind {
	case SocketKindServiceTCP, SocketKindServiceUDP:
		return ep.Socket.Port, true
	}
	return 0, false
}

func (ep *ServiceEndpoint) IsUDP() bool {
	return ep.Socket.Kind == SocketKindServiceUDP
}

// ContainerService returns the container service that serves the endpoint,
// if a container serves it.
func (ep *ServiceEndpoint) ContainerService() (dagql.ObjectResult[*Service], bool) {
	switch ep.Socket.Kind {
	case SocketKindServiceTCP, SocketKindServiceUDP, SocketKindServiceUnix:
		svc := ep.Socket.Service
		if svc.Self() != nil && svc.Self().Container.Self() != nil {
			return svc, true
		}
	}
	return dagql.ObjectResult[*Service]{}, false
}

// serviceBackend returns the service that must run before a listener accepts
// connections. A Mac desktop also sends its login to the client at startup.
func (ep *ServiceEndpoint) serviceBackend() (dagql.ObjectResult[*Service], bool) {
	if ep.isMacDesktop() {
		return ep.Socket.Service, true
	}
	return ep.ContainerService()
}

func (ep *ServiceEndpoint) isMacDesktop() bool {
	svc := ep.Socket.Service.Self()
	return ep.Socket.Kind == SocketKindServiceTCP && svc != nil && svc.MacDesktop != nil
}

// EffectiveTCPPort is the port of a TCP binding, or nil for no TCP binding.
func (ep *ServiceEndpoint) EffectiveTCPPort() *int {
	if ep.TCPRemoved || ep.IsUDP() {
		return nil
	}
	if ep.TCPPort != nil {
		return ep.TCPPort
	}
	if port, ok := AppProtocolPort(ep.AppProtocol); ok {
		return &port
	}
	return nil
}

// Validate checks the settings against the forward level.
func (ep *ServiceEndpoint) Validate() error {
	level := ep.ForwardLevel
	if ep.IsUDP() && level != ForwardLevelIP {
		return fmt.Errorf("a UDP port has the forward level IP")
	}
	if level.rank() >= ForwardLevelTCPAnyPort.rank() && !ep.IsUDP() {
		if ep.EffectiveTCPPort() == nil {
			return fmt.Errorf("forward level %s needs a TCP port", level)
		}
		if ep.UnixPath != nil {
			return fmt.Errorf("forward level %s does not permit a unix socket binding", level)
		}
	}
	if level.rank() >= ForwardLevelTCPSamePort.rank() && !ep.IsUDP() {
		if server, ok := ep.ServerPort(); ok && *ep.EffectiveTCPPort() != server {
			return fmt.Errorf("forward level %s needs the TCP port of the server (%d)", level, server)
		}
		if *ep.EffectiveTCPPort() == 0 {
			return fmt.Errorf("forward level %s does not permit a random port", level)
		}
	}
	if level == ForwardLevelIP {
		if _, ok := ep.ContainerService(); !ok || ep.Socket.Kind == SocketKindServiceUnix {
			return fmt.Errorf("only a port of a container can have the forward level IP")
		}
	}
	return nil
}

var appProtocolPorts = map[string]int{
	"http": 80, "https": 443, "ftp": 21, "ssh": 22, "smtp": 25, "dns": 53,
	"postgresql": 5432, "mysql": 3306, "redis": 6379, "mongodb": 27017,
	"amqp": 5672, "mqtt": 1883, "ldap": 389, "grpc": 443, "ws": 80, "wss": 443,
}

// AppProtocolPort is the default TCP port of an IANA service name.
func AppProtocolPort(proto string) (int, bool) {
	if proto == "" {
		return 0, false
	}
	if port, ok := appProtocolPorts[strings.ToLower(proto)]; ok {
		return port, true
	}
	if port, err := net.LookupPort("tcp", proto); err == nil {
		return port, true
	}
	return 0, false
}

var endpointNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func ValidateEndpointName(name string) error {
	if len(name) > 63 || !endpointNameRe.MatchString(name) {
		return fmt.Errorf("invalid endpoint name %q: use a-z, 0-9 and hyphens, at most 63 characters", name)
	}
	return nil
}

// UnixSocketLabelPrefix is the prefix of the OCI labels that expose unix
// sockets: io.dagger.unix-socket.<endpoint name>=<path>.
const UnixSocketLabelPrefix = "io.dagger.unix-socket."

// UnixSocketEndpointName is the endpoint name of an exposed unix socket: its
// file name without extension.
func UnixSocketEndpointName(sockPath string) string {
	base := path.Base(sockPath)
	if ext := path.Ext(base); ext != "" && ext != base {
		base = strings.TrimSuffix(base, ext)
	}
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "unix"
	}
	return name
}

// ExposedUnixSockets returns the unix sockets that the container exposes, by
// endpoint name.
func (container *Container) ExposedUnixSockets() map[string]string {
	socks := map[string]string{}
	for k, v := range container.Config.Labels {
		if name, ok := strings.CutPrefix(k, UnixSocketLabelPrefix); ok && v != "" {
			socks[name] = v
		}
	}
	return socks
}

// NamedEndpoint is an endpoint of a service, with its name.
type NamedEndpoint struct {
	Name     string
	Endpoint *ServiceEndpoint
}

func (p Port) defaultEndpointName() string {
	return fmt.Sprintf("%s-%d", p.Protocol.Network(), p.Port)
}

// ServiceEndpoints returns the endpoints of the service, sorted by name.
func ServiceEndpoints(ctx context.Context, svc dagql.ObjectResult[*Service]) ([]NamedEndpoint, error) {
	self := svc.Self()
	var eps []NamedEndpoint
	switch {
	case self.Composite:
		for _, ep := range self.Endpoints {
			eps = append(eps, NamedEndpoint{Name: ep.Name, Endpoint: ep.Endpoint.Clone()})
		}
		return eps, nil
	case self.MacDesktop != nil:
		sock := &Socket{Kind: SocketKindServiceTCP, Service: svc, Port: macDesktopPort}
		return []NamedEndpoint{{Name: "vnc", Endpoint: NewServiceEndpoint(sock)}}, nil
	case self.Container.Self() != nil:
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return nil, err
		}
		if err := cache.EvaluateParts(ctx, self.Container, ContainerPartMetadata); err != nil {
			return nil, err
		}
		ctr := self.Container.Self()
		// Merge by protocol and port before applying names. A port declared
		// with WithExposedPort also appears in the OCI image configuration.
		ports := make(map[string]Port, len(ctr.Config.ExposedPorts))
		for ociPort := range ctr.Config.ExposedPorts {
			if p, err := NewPortFromOCI(ociPort); err == nil {
				ports[p.defaultEndpointName()] = p
			}
		}
		for _, p := range ctr.Ports {
			ports[p.defaultEndpointName()] = p
		}
		seen := map[string]bool{}
		for name, p := range ports {
			if p.EndpointName != nil {
				name = *p.EndpointName
			}
			if seen[name] {
				return nil, fmt.Errorf("multiple ports have the endpoint name %q", name)
			}
			seen[name] = true
			kind := SocketKindServiceTCP
			if p.Protocol == NetworkProtocolUDP {
				kind = SocketKindServiceUDP
			}
			eps = append(eps, NamedEndpoint{Name: name, Endpoint: NewServiceEndpoint(&Socket{Kind: kind, Service: svc, Port: p.Port})})
		}
		for name, sockPath := range ctr.ExposedUnixSockets() {
			if seen[name] {
				return nil, fmt.Errorf("unix socket %s has the endpoint name %q, which a port also has", sockPath, name)
			}
			seen[name] = true
			eps = append(eps, NamedEndpoint{Name: name, Endpoint: NewServiceEndpoint(&Socket{Kind: SocketKindServiceUnix, Service: svc, Path: sockPath})})
		}
	case len(self.HostSockets) > 0:
		for _, sock := range self.HostSockets {
			pf := sock.PortForwardVal
			if pf.Protocol == NetworkProtocolUDP {
				continue
			}
			eps = append(eps, NamedEndpoint{
				Name:     "tcp-" + strconv.Itoa(pf.FrontendOrBackendPort()),
				Endpoint: NewServiceEndpoint(sock),
			})
		}
	}
	sort.Slice(eps, func(i, j int) bool { return eps[i].Name < eps[j].Name })
	return eps, nil
}

// LookupServiceEndpoint returns the endpoint with this name.
func LookupServiceEndpoint(ctx context.Context, svc dagql.ObjectResult[*Service], name string) (*ServiceEndpoint, error) {
	return lookupServiceEndpoint(ctx, svc, fmt.Sprintf("%q", name), func(ep NamedEndpoint) bool {
		return ep.Name == name
	})
}

// LookupServiceEndpointByPort matches the TCP binding, even when it differs
// from the port on the original server.
func LookupServiceEndpointByPort(ctx context.Context, svc dagql.ObjectResult[*Service], port int) (*ServiceEndpoint, error) {
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid TCP port %d", port)
	}
	return lookupServiceEndpoint(ctx, svc, fmt.Sprintf("on TCP port %d", port), func(ep NamedEndpoint) bool {
		p := ep.Endpoint.EffectiveTCPPort()
		return p != nil && *p == port
	})
}

// LookupServiceEndpointByPath matches the Unix binding on the service.
func LookupServiceEndpointByPath(ctx context.Context, svc dagql.ObjectResult[*Service], socketPath string) (*ServiceEndpoint, error) {
	if !path.IsAbs(socketPath) {
		return nil, fmt.Errorf("unix path %q is not absolute", socketPath)
	}
	socketPath = path.Clean(socketPath)
	return lookupServiceEndpoint(ctx, svc, fmt.Sprintf("at Unix socket %q", socketPath), func(ep NamedEndpoint) bool {
		p := ep.Endpoint.UnixPath
		return p != nil && *p == socketPath
	})
}

func lookupServiceEndpoint(ctx context.Context, svc dagql.ObjectResult[*Service], description string, matches func(NamedEndpoint) bool) (*ServiceEndpoint, error) {
	eps, err := ServiceEndpoints(ctx, svc)
	if err != nil {
		return nil, err
	}
	var found *ServiceEndpoint
	var name string
	for _, ep := range eps {
		if !matches(ep) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("service has multiple endpoints %s (%q and %q)", description, name, ep.Name)
		}
		found, name = ep.Endpoint, ep.Name
	}
	if found == nil {
		return nil, fmt.Errorf("service has no endpoint %s (endpoints: %s)", description, joinEndpointNames(eps))
	}
	if svc.Self().Composite {
		found.Socket.Owner = svc
	}
	return found, nil
}

// WithServiceEndpoints returns a service with these endpoints. A service with
// a container or host backend becomes a composite service whose endpoints
// keep that backend: the backend keeps its own identity, so it runs once.
//
// A custom host name stays only on a composite parent. The host name of a
// container parent stays with the container: if the new service also had
// it, two addresses would have one name.
func WithServiceEndpoints(parent *Service, eps []NamedEndpoint) *Service {
	// Reuse the backend without starting the service it came from.
	// LookupServiceEndpoint sets the owner when a client selects it.
	for i := range eps {
		ep := eps[i].Endpoint
		if ep.Socket.Owner.Self() != nil {
			ep = ep.Clone()
			ep.Socket.Owner = dagql.ObjectResult[*Service]{}
			eps[i].Endpoint = ep
		}
	}
	slices.SortFunc(eps, func(a, b NamedEndpoint) int { return strings.Compare(a.Name, b.Name) })
	svc := &Service{Composite: true, Endpoints: eps}
	if parent.Composite {
		svc.CustomHostname = parent.CustomHostname
	}
	return svc
}

// Persistence.

type persistedServiceEndpointPayload struct {
	Socket       persistedSocketPayload `json:"socket"`
	AppProtocol  string                 `json:"appProtocol,omitempty"`
	TCPPort      *int                   `json:"tcpPort,omitempty"`
	TCPRemoved   bool                   `json:"tcpRemoved,omitempty"`
	UnixPath     *string                `json:"unixPath,omitempty"`
	ForwardLevel ForwardLevel           `json:"forwardLevel,omitempty"`
}

type persistedNamedEndpoint struct {
	Name     string                          `json:"name"`
	Endpoint persistedServiceEndpointPayload `json:"endpoint"`
}

func encodeServiceEndpointPayload(enc *dagql.PersistEncodeContext, ep *ServiceEndpoint) (persistedServiceEndpointPayload, error) {
	sock, err := encodeSocketPayload(enc, ep.Socket)
	if err != nil {
		return persistedServiceEndpointPayload{}, err
	}
	return persistedServiceEndpointPayload{
		Socket:       sock,
		AppProtocol:  ep.AppProtocol,
		TCPPort:      ep.TCPPort,
		TCPRemoved:   ep.TCPRemoved,
		UnixPath:     ep.UnixPath,
		ForwardLevel: ep.ForwardLevel,
	}, nil
}

func decodeServiceEndpointPayload(ctx context.Context, dec *dagql.PersistDecodeContext, p persistedServiceEndpointPayload) (*ServiceEndpoint, error) {
	sock, err := decodeSocketPayload(ctx, dec, p.Socket)
	if err != nil {
		return nil, err
	}
	level := p.ForwardLevel
	if level == "" {
		level = ForwardLevelAnyProtocol
	}
	return &ServiceEndpoint{
		Socket:       sock,
		AppProtocol:  p.AppProtocol,
		TCPPort:      p.TCPPort,
		TCPRemoved:   p.TCPRemoved,
		UnixPath:     p.UnixPath,
		ForwardLevel: level,
	}, nil
}

var _ dagql.PersistedObject = (*ServiceEndpoint)(nil)
var _ dagql.PersistedObjectDecoder = (*ServiceEndpoint)(nil)
var _ dagql.HasDependencyResults = (*ServiceEndpoint)(nil)

func (ep *ServiceEndpoint) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload, err := encodeServiceEndpointPayload(enc, ep)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*ServiceEndpoint) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedServiceEndpointPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted service endpoint payload: %w", err)
	}
	return decodeServiceEndpointPayload(ctx, dec, persisted)
}

func (ep *ServiceEndpoint) AttachDependencyResults(ctx context.Context, self dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	if ep == nil || ep.Socket == nil {
		return nil, nil
	}
	return ep.Socket.AttachDependencyResults(ctx, self, attach)
}
