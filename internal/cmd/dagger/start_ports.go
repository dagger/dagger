package daggercmd

import (
	"fmt"
	"slices"
	"strings"

	"dagger.io/dagger/core"
)

// parseStartPortOverrides uses the same HOST:SERVICE syntax as Service.up's
// --ports flag. Protocols are resolved from the selected services.
func parseStartPortOverrides(values []string) ([]core.PortForward, error) {
	var ports []core.PortForward
	for _, value := range values {
		var port portForwardValue
		if err := port.Set(value); err != nil {
			return nil, fmt.Errorf("invalid --port %q: %w", value, err)
		}
		if port.frontend < 0 || port.frontend > 65535 {
			return nil, fmt.Errorf("invalid --port %q: host port must be between 0 and 65535", value)
		}
		if port.backend < 1 || port.backend > 65535 {
			return nil, fmt.Errorf("invalid --port %q: service port must be between 1 and 65535", value)
		}
		ports = append(ports, core.PortForward{
			Frontend: port.frontend,
			Backend:  port.backend,
		})
	}
	return ports, nil
}

type startServicePorts struct {
	uri        string
	declared   []core.PortForward
	configured []core.PortForward
}

// startServicePortMappings resolves every override before checking host port
// collisions, so an override can resolve a conflict in the workspace config.
func startServicePortMappings(services []startServicePorts, overrides []core.PortForward) ([]core.HostTunnelOpts, error) {
	selected := make([][]core.PortForward, len(services))
	for _, override := range overrides {
		match := -1
		for i, service := range services {
			if !slices.ContainsFunc(service.declared, func(port core.PortForward) bool {
				return port.Backend == override.Backend
			}) {
				continue
			}
			if match != -1 {
				return nil, fmt.Errorf("service port %d is exposed by multiple selected services (%q and %q); select one service with 'dagger start <service> --port %d:%d'",
					override.Backend, services[match].uri, service.uri, override.Frontend, override.Backend)
			}
			match = i
		}
		if match == -1 {
			return nil, fmt.Errorf("no selected service exposes port %d", override.Backend)
		}
		for _, port := range services[match].declared {
			if port.Backend == override.Backend {
				mapping := override
				mapping.Protocol = port.Protocol
				selected[match] = append(selected[match], mapping)
			}
		}
	}

	opts := make([]core.HostTunnelOpts, len(services))
	claimed := map[string]string{}
	for i, service := range services {
		opts[i] = core.HostTunnelOpts{
			Ports:  slices.Clone(service.configured),
			Native: len(service.configured) == 0,
		}
		if len(selected[i]) > 0 {
			if opts[i].Native {
				// Native plus explicit ports is additive. Materialize the native
				// mappings so overrides replace the old host bindings instead.
				opts[i].Ports = slices.Clone(service.declared)
				opts[i].Native = false
			}
			opts[i].Ports = slices.DeleteFunc(opts[i].Ports, func(port core.PortForward) bool {
				return slices.ContainsFunc(selected[i], func(override core.PortForward) bool {
					return port.Backend == override.Backend
				})
			})
			// Preserve repeated explicit mappings, including multiple host
			// aliases for the same service port, as Service.up does.
			opts[i].Ports = append(opts[i].Ports, selected[i]...)
		}

		ports := opts[i].Ports
		if opts[i].Native {
			ports = service.declared
		}
		for _, port := range ports {
			if port.Frontend == 0 {
				// Each listener will allocate its own free port.
				continue
			}
			key := fmt.Sprintf("%d/%s", port.Frontend, strings.ToLower(string(port.Protocol)))
			if owner, exists := claimed[key]; exists {
				return nil, fmt.Errorf("port collision detected: port %s is exposed by both %q and %q", key, owner, service.uri)
			}
			claimed[key] = service.uri
		}
	}
	return opts, nil
}
