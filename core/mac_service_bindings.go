package core

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
)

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
	requests := make([]*mac.ServiceBinding, 0, len(bindings))
	routes := make(map[string]map[uint32]string, len(bindings))
	for i, binding := range bindings {
		alias := binding.Hostname
		if i >= len(running) || running[i] == nil || running[i].Host == "" {
			return nil, nil, fmt.Errorf("Mac service %q has no running destination", alias)
		}
		if _, exists := routes[alias]; exists {
			return nil, nil, fmt.Errorf("duplicate Mac service alias %q", alias)
		}
		svc := running[i]
		ports := make(map[uint32]string, len(svc.Ports))
		request := &mac.ServiceBinding{Alias: alias}
		for _, port := range svc.Ports {
			if port.Protocol != "" && port.Protocol != NetworkProtocolTCP {
				continue
			}
			if port.Port < 1 || port.Port > 65535 {
				return nil, nil, fmt.Errorf("Mac service %q exposes an invalid TCP port %d", alias, port.Port)
			}
			number := uint32(port.Port)
			if _, exists := ports[number]; exists {
				continue
			}
			ports[number] = net.JoinHostPort(svc.Host, strconv.Itoa(port.Port))
			request.Ports = append(request.Ports, number)
		}
		if len(request.Ports) == 0 {
			return nil, nil, fmt.Errorf("Mac service %q has no exposed TCP ports", alias)
		}
		requests = append(requests, request)
		routes[alias] = ports
	}
	return requests, routes, nil
}
