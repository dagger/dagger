package core

// Helpers for tests that used Service.endpoint(port, scheme) and
// Host.tunnel(service, native, ports), the forms before v1.0.0-beta.33.

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"dagger.io/dagger/core"
)

// serviceEndpointURL returns "host:port", or "scheme://host:port", for a port
// of the service, as Service.endpoint(port, scheme) did. The host is the
// hostname of the service: it resolves in a container that binds the service.
// Port 0 is the first port of the service.
func serviceEndpointURL(ctx context.Context, svc *core.Service, port int, scheme string) (string, error) {
	host, err := svc.Hostname(ctx)
	if err != nil {
		return "", err
	}
	if port == 0 {
		// Do not use Service.ports: it needs a running service. The
		// declared ports of a container, and the endpoints of other
		// services, do not.
		ports, err := svc.Ports(ctx, core.ServicePortsOpts{Declared: true})
		if err != nil {
			return "", err
		}
		if len(ports) > 0 {
			port, err = ports[0].Port(ctx)
			if err != nil {
				return "", err
			}
		} else {
			names, err := svc.Endpoints(ctx)
			if err != nil {
				return "", err
			}
			for _, name := range names {
				p, err := svc.EndpointByName(name).TCPPort(ctx)
				if err != nil {
					return "", err
				}
				if p > 0 {
					port = p
					break
				}
			}
		}
		if port == 0 {
			return "", fmt.Errorf("service has no ports")
		}
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if scheme != "" {
		addr = scheme + "://" + addr
	}
	return addr, nil
}

// startTunnel makes TCP ports of the service available on the host, at random
// host ports, as Host.tunnel(service) did. With no ports, it tunnels each TCP
// endpoint of the service. It returns the address ("127.0.0.1:<port>") of each
// port, in order, and the tunnel. Stop the tunnel with tunnel.Stop.
func startTunnel(ctx context.Context, q *core.Query, svc *core.Service, ports ...int) (*core.HostTunnel, []string, error) {
	var names []string
	if len(ports) == 0 {
		all, err := svc.Endpoints(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, name := range all {
			if len(name) > 4 && name[:4] == "tcp-" {
				names = append(names, name)
			}
		}
	} else {
		for _, port := range ports {
			names = append(names, fmt.Sprintf("tcp-%d", port))
		}
	}
	random := q.Service()
	for _, name := range names {
		random = random.WithEndpoint(name, svc.EndpointByName(name).WithTCPPort(0))
	}
	tunnel, err := q.Host().Tunnel(random).Start(ctx)
	if err != nil {
		return nil, nil, err
	}
	addrs := make([]string, 0, len(names))
	for _, name := range names {
		addr, err := tunnel.Address(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		addrs = append(addrs, addr)
	}
	return tunnel, addrs, nil
}

// startTunnelURL is startTunnel for one port, with a URL scheme. Port 0 is the
// first TCP endpoint of the service.
func startTunnelURL(ctx context.Context, q *core.Query, svc *core.Service, port int, scheme string) (*core.HostTunnel, string, error) {
	var ports []int
	if port != 0 {
		ports = []int{port}
	}
	tunnel, addrs, err := startTunnel(ctx, q, svc, ports...)
	if err != nil {
		return nil, "", err
	}
	if len(addrs) == 0 {
		return nil, "", fmt.Errorf("service has no TCP endpoints")
	}
	addr := addrs[0]
	if scheme != "" {
		addr = scheme + "://" + addr
	}
	return tunnel, addr, nil
}
