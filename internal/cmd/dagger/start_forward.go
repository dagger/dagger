package daggercmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
)

type startForward struct {
	port int
	ep   startEndpoint
}

type startTarget struct {
	uri        string
	path       string
	configured bool
	service    *core.Service
	endpoints  []startEndpoint
	forwards   []startForward
}

func resolveStartForward(targets []startTarget, rule string) (*startTarget, startForward, error) {
	host, name, ok := strings.Cut(rule, ":")
	frontend, err := strconv.ParseUint(host, 10, 16)
	if !ok || name == "" || err != nil || strings.Contains(name, ":") {
		return nil, startForward{}, fmt.Errorf("expected HOST_PORT:ENDPOINT, got %q", rule)
	}
	f := startForward{port: int(frontend)}
	port, _ := strconv.Atoi(name)
	var match *startTarget

	for i := range targets {
		for _, ep := range targets[i].endpoints {
			byPort := port > 0 && ep.TCPPort != nil && *ep.TCPPort == port && ep.ForwardLevel != core.ForwardLevelIp
			if ep.Name != name && !byPort {
				continue
			}
			if match != nil {
				return nil, f, fmt.Errorf("ambiguous endpoint %q (%s, %s): select one service and use the endpoint name", name, match.uri, targets[i].uri)
			}
			match = &targets[i]
			f.ep = ep
		}
	}
	if match == nil {
		return nil, f, fmt.Errorf("no matching endpoint %q", name)
	}
	switch f.ep.ForwardLevel {
	case core.ForwardLevelIp:
		return nil, f, fmt.Errorf("cannot forward IP endpoint %q", f.ep.Name)
	case core.ForwardLevelTcpSamePort:
		if f.ep.TCPPort == nil || f.port != *f.ep.TCPPort {
			return nil, f, fmt.Errorf("endpoint %q requires the same TCP port", f.ep.Name)
		}
	}

	return match, f, nil
}

func startServicePath(cfg *workspace.Config, key string) string {
	path := strings.ReplaceAll(key, ":", "/")
	if mod, rest, ok := strings.Cut(path, "/"); ok && cfg.Modules[mod].Main {
		return rest
	}
	return path
}

func startDefaults(cfg *workspace.Config, path string) ([]string, error) {
	var rules []string
	for _, host := range slices.Sorted(maps.Keys(cfg.Ports)) {
		m := cfg.Ports[host]
		if startServicePath(cfg, m.BackendService) != path {
			continue
		}
		if _, err := strconv.ParseUint(host, 10, 16); err != nil {
			return nil, fmt.Errorf("invalid host port %q", host)
		}
		rules = append(rules, host+":"+strconv.Itoa(m.BackendPort))
	}
	for key, configured := range cfg.Forwards {
		if startServicePath(cfg, key) != path {
			continue
		}
		if rules != nil {
			return nil, fmt.Errorf("multiple forwarding configurations for %q: use one [forwards] entry per service", path)
		}
		rules = configured
	}
	return rules, nil
}

func configureStartForwards(cfg *workspace.Config, targets []startTarget, flags []string) error {
	for _, rule := range flags {
		t, b, err := resolveStartForward(targets, rule)
		if err != nil {
			return fmt.Errorf("--forward %q: %w", rule, err)
		}
		t.forwards = append(t.forwards, b)
	}
	for i := range targets {
		t := &targets[i]
		rules, err := startDefaults(cfg, t.path)
		if err != nil {
			return err
		}
		if rules != nil && len(rules) == 0 {
			return fmt.Errorf("%s: no endpoints in [forwards]", t.uri)
		}
		t.configured = len(rules) > 0
		// A flag for port 80 can override a default for the same endpoint by name.
		overrides := t.forwards
		for _, rule := range rules {
			_, b, err := resolveStartForward(targets[i:i+1], rule)
			if err != nil {
				return fmt.Errorf("%s: forward %q: %w", t.uri, rule, err)
			}
			if hasForward(overrides, b.ep.Name) {
				continue
			}
			t.forwards = append(t.forwards, b)
		}
	}
	return nil
}

func reserveStartPorts(targets []startTarget) error {
	// Reserve explicit ports before automatic listeners can claim them.
	claimed := map[int]string{}
	for _, t := range targets {
		for _, f := range t.forwards {
			if f.port == 0 {
				continue
			}
			if owner, taken := claimed[f.port]; taken {
				return fmt.Errorf("%s: host port %d already mapped by %s", t.uri, f.port, owner)
			}
			if !hostPortFree(f.port) {
				return fmt.Errorf("%s: service needs port %d, which another process uses", t.uri, f.port)
			}
			claimed[f.port] = t.uri
		}
	}
	for i := range targets {
		t := &targets[i]
		if t.configured {
			continue
		}
		for _, ep := range t.endpoints {
			if ep.TCPPort == nil || ep.ForwardLevel == core.ForwardLevelIp || hasForward(t.forwards, ep.Name) {
				continue
			}
			port, err := automaticHostPort(t.uri, ep, claimed)
			if err != nil {
				return fmt.Errorf("%s: %w", t.uri, err)
			}
			t.forwards = append(t.forwards, startForward{port: port, ep: ep})
		}
		if len(t.forwards) == 0 {
			return fmt.Errorf("%s: no TCP endpoints", t.uri)
		}
	}
	return nil
}

func hasForward(bindings []startForward, name string) bool {
	return slices.ContainsFunc(bindings, func(b startForward) bool { return b.ep.Name == name })
}

func (t startTarget) start(ctx context.Context, q *core.Query) ([]string, error) {
	svc := q.Service()
	names := make([]string, len(t.forwards))
	for i, f := range t.forwards {
		names[i] = fmt.Sprintf("listener-%d", i)
		ep := t.service.EndpointByName(f.ep.Name)
		if f.ep.TCPPort == nil || *f.ep.TCPPort != f.port {
			ep = ep.WithTCPPort(f.port)
		}
		svc = svc.WithEndpoint(names[i], ep)
	}
	tunnel, err := q.Host().Tunnel(svc, core.HostTunnelOpts{AllInterfaces: startAllInterfaces}).Start(ctx)
	if err != nil {
		return nil, err
	}
	urls := make([]string, len(t.forwards))
	for i, f := range t.forwards {
		addr, err := tunnel.Address(ctx, names[i])
		if err != nil {
			return nil, err
		}
		urls[i] = f.ep.scheme(addr) + "://" + addr
	}
	return urls, nil
}
