package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/network"
	"github.com/opencontainers/go-digest"
)

func validateMacServiceTarget(service dagql.ObjectResult[*Service]) error {
	if service.Self() == nil {
		return errors.New("Mac service binding requires a service")
	}
	if service.Self().TunnelUpstream.Self() != nil {
		return errors.New("a host.tunnel service listens on the client host. Bind the service passed to host.tunnel instead")
	}
	return nil
}

func loadMacServiceBindings(ctx context.Context, srv *dagql.Server, services []ServiceID, aliases []string) (ServiceBindings, error) {
	var bindings ServiceBindings
	indices := make(map[digest.Digest]int, len(services))
	for i, id := range services {
		service, err := id.Load(ctx, srv)
		if err != nil {
			return nil, err
		}
		if err := validateMacServiceTarget(service); err != nil {
			return nil, err
		}
		alias := strings.ToLower(aliases[i])
		if alias != "" && !mac.ValidServiceAlias(alias) {
			return nil, fmt.Errorf("invalid Mac service alias %q", alias)
		}
		binding, digest, err := newServiceBinding(ctx, service, alias)
		if err != nil {
			return nil, err
		}
		if index, exists := indices[digest]; exists {
			if alias != "" {
				bindings[index].Aliases = bindings[index].Aliases.With(alias)
			}
			continue
		}
		indices[digest] = len(bindings)
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

func startMacServiceBindings(ctx context.Context, bindings ServiceBindings) (context.Context, []*mac.ServiceBinding, func(), error) {
	if len(bindings) == 0 {
		return ctx, nil, func() {}, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	services, err := query.Services(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	detach, running, err := services.StartBindings(ctx, bindings)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("start Mac service bindings: %w", err)
	}
	requests, routes, err := macServiceRoutes(bindings, running)
	if err != nil {
		detach()
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	_, stopMonitors := monitorServiceBindings(ctx, bindings, running, cancel)
	ctx = macexec.WithServiceBindingDialer(ctx, func(ctx context.Context, alias string, port uint32) (net.Conn, error) {
		addr, ok := routes[alias][port]
		if !ok {
			return nil, fmt.Errorf("unbound Mac service destination %q port %d", alias, port)
		}
		return bk.Dialer.DialContext(ctx, "tcp", addr)
	})
	return ctx, requests, func() {
		stopMonitors()
		cancel(nil)
		detach()
	}, nil
}

func macServiceRoutes(bindings ServiceBindings, running []*RunningService) ([]*mac.ServiceBinding, map[string]map[uint32]string, error) {
	if len(bindings) != len(running) {
		return nil, nil, errors.New("Mac service binding count does not match the running services")
	}
	requests := make([]*mac.ServiceBinding, len(bindings))
	routes := make(map[string]map[uint32]string, len(bindings))
	explicit := make(map[string]int)
	canonical := make(map[string]int)
	for i, binding := range bindings {
		request := &mac.ServiceBinding{}
		for _, name := range binding.Aliases {
			name = strings.ToLower(name)
			if owner, exists := explicit[name]; exists && owner != i {
				return nil, nil, fmt.Errorf("duplicate Mac service alias %q", name)
			}
			explicit[name] = i
			request.Names = AliasSet(request.Names).With(name)
		}
		requests[i] = request
		name := strings.ToLower(binding.Hostname)
		if owner, exists := canonical[name]; exists && owner != i {
			// Bare names can be ambiguous across modules. The fully qualified
			// name and any explicit aliases still identify each service.
			canonical[name] = -1
		} else {
			canonical[name] = i
		}
	}
	qualified := make(map[string]bool, len(bindings))
	for i, binding := range bindings {
		svc := running[i]
		if svc == nil || svc.Host == "" {
			return nil, nil, fmt.Errorf("Mac service %q has no running destination", binding.Hostname)
		}
		host := strings.ToLower(svc.Host)
		if !strings.HasSuffix(host, network.DomainSuffix) || !mac.ValidServiceAlias(host) {
			return nil, nil, fmt.Errorf("Mac service %q does not have a destination on the Dagger engine network", binding.Hostname)
		}
		if qualified[host] {
			return nil, nil, fmt.Errorf("multiple Mac services use the same running hostname %q", host)
		}
		if owner, exists := explicit[host]; exists && owner != i {
			return nil, nil, fmt.Errorf("Mac service alias %q conflicts with a running service hostname", host)
		}
		qualified[host] = true
	}
	for i, binding := range bindings {
		request := requests[i]
		name := strings.ToLower(binding.Hostname)
		owner, exists := explicit[name]
		if canonical[name] == i && (!exists || owner == i) && !qualified[name] && mac.ValidServiceAlias(name) {
			request.Names = AliasSet(request.Names).With(name)
		}
		svc := running[i]
		request.Names = AliasSet(request.Names).With(strings.ToLower(svc.Host))
		request.Alias = request.Names[0]
		ports := make(map[uint32]string, len(svc.Ports))
		for _, port := range svc.Ports {
			if port.Protocol != "" && port.Protocol != NetworkProtocolTCP {
				continue
			}
			if port.Port < 1 || port.Port > 65535 {
				return nil, nil, fmt.Errorf("Mac service %q exposes an invalid TCP port %d", request.Alias, port.Port)
			}
			number := uint32(port.Port)
			if _, exists := ports[number]; exists {
				continue
			}
			ports[number] = net.JoinHostPort(svc.Host, strconv.Itoa(port.Port))
			request.Ports = append(request.Ports, number)
		}
		if len(request.Ports) == 0 {
			return nil, nil, fmt.Errorf("Mac service %q has no exposed TCP ports", request.Alias)
		}
		routes[request.Alias] = ports
	}
	return requests, routes, nil
}
