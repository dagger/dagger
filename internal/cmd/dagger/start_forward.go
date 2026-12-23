package daggercmd

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/engine/client"
	"golang.org/x/sync/errgroup"
)

// A listener without an explicit IP or Unix path uses Host.tunnel.
type startForward struct {
	host     string
	port     int
	path     string
	endpoint string
}

func parseStartForward(rule string) (startForward, error) {
	var f startForward
	i := strings.LastIndexByte(rule, ':')
	if i <= 0 || i == len(rule)-1 {
		return f, fmt.Errorf("expected LISTENER:ENDPOINT, got %q", rule)
	}
	addr := rule[:i]
	f.endpoint = rule[i+1:]
	if filepath.IsAbs(addr) {
		f.path = addr
		return f, nil
	}
	if strings.Contains(addr, ":") {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil {
			return f, fmt.Errorf("invalid TCP listener %q: %w", addr, err)
		}
		f.host = ap.Addr().String()
		f.port = int(ap.Port())
		return f, nil
	}
	port, err := strconv.ParseUint(addr, 10, 16)
	if err != nil {
		return f, fmt.Errorf("invalid listener %q: use a TCP port, IP:port or absolute Unix socket path", addr)
	}
	f.port = int(port)
	return f, nil
}

type startTarget struct {
	uri        string
	path       string
	configured bool
	service    *core.Service
	tunnel     *core.Service
	endpoints  []startEndpoint
	forwards   []startBinding
}

type startBinding struct {
	startForward
	ep startEndpoint
}

func (f startForward) matches(ep startEndpoint) bool {
	if port, err := strconv.Atoi(f.endpoint); err == nil {
		return port > 0 && ep.TCPPort != nil && *ep.TCPPort == port && ep.ForwardLevel != core.ForwardLevelIp
	}
	return ep.Name == f.endpoint
}

// A CLI rule must identify a single endpoint across the selected services.
// Workspace rules are scoped to one service. Resolve names and numbers before
// replacing defaults so that 3000:http and 4000:80 can refer to the same endpoint.
func resolveStartForward(targets []startTarget, rule string) (*startTarget, startBinding, error) {
	f, err := parseStartForward(rule)
	if err != nil {
		return nil, startBinding{}, err
	}
	var match *startTarget
	var selected startEndpoint
	for i := range targets {
		for _, ep := range targets[i].endpoints {
			if !f.matches(ep) {
				continue
			}
			if match != nil {
				return nil, startBinding{}, fmt.Errorf("ambiguous endpoint %q (%s, %s): select one service and use the endpoint name", f.endpoint, match.uri, targets[i].uri)
			}
			match = &targets[i]
			selected = ep
		}
	}
	if match == nil {
		return nil, startBinding{}, fmt.Errorf("no matching endpoint %q", f.endpoint)
	}
	switch selected.ForwardLevel {
	case core.ForwardLevelIp:
		return nil, startBinding{}, fmt.Errorf("cannot forward IP endpoint %q", selected.Name)
	case core.ForwardLevelTcpSamePort, core.ForwardLevelTcpAnyPort:
		if f.path != "" {
			return nil, startBinding{}, fmt.Errorf("endpoint %q requires TCP", selected.Name)
		}
		if selected.ForwardLevel == core.ForwardLevelTcpSamePort && (selected.TCPPort == nil || f.port != *selected.TCPPort) {
			return nil, startBinding{}, fmt.Errorf("endpoint %q requires the same TCP port", selected.Name)
		}
	}
	return match, startBinding{f, selected}, nil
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
		t.configured = len(rules) > 0
		overrides := t.forwards
		for _, rule := range rules {
			_, b, err := resolveStartForward(targets[i:i+1], rule)
			if err != nil {
				return fmt.Errorf("%s: forward %q: %w", t.uri, rule, err)
			}
			if hasStartBinding(overrides, b.ep.Name) {
				continue
			}
			if b.host != "" && !net.ParseIP(b.host).IsLoopback() && !startAllInterfaces {
				return fmt.Errorf("forward %q in dagger.toml requires --all-interfaces to listen outside localhost", rule)
			}
			t.forwards = append(t.forwards, b)
		}
	}
	return nil
}

func hasStartBinding(bindings []startBinding, name string) bool {
	return slices.ContainsFunc(bindings, func(b startBinding) bool { return b.ep.Name == name })
}

// Build a tunnel with a distinct name per listener, even if several
// listeners select the same endpoint or request a free port.
func (t *startTarget) prepare(query *core.Query, claimed map[int]string) error {
	// A workspace mapping selects a subset of endpoints. Without a mapping,
	// keep the automatic TCP listeners for endpoints the flags did not name.
	if !t.configured {
		for _, ep := range t.endpoints {
			if ep.TCPPort == nil || ep.ForwardLevel == core.ForwardLevelIp || hasStartBinding(t.forwards, ep.Name) {
				continue
			}
			port, err := automaticHostPort(t.uri, ep, claimed)
			if err != nil {
				return err
			}
			t.forwards = append(t.forwards, startBinding{startForward: startForward{port: port}, ep: ep})
		}
	}
	if len(t.forwards) == 0 {
		return fmt.Errorf("no TCP endpoints")
	}
	t.tunnel = query.Service()
	t.endpoints = nil
	for i, b := range t.forwards {
		if b.host != "" || b.path != "" {
			continue
		}
		ep := b.ep
		endpoint := t.service.EndpointByName(ep.Name)
		if ep.TCPPort == nil || *ep.TCPPort != b.port {
			endpoint = endpoint.WithTCPPort(b.port)
		}
		ep.Name = fmt.Sprintf("listener-%d", i)
		t.tunnel = t.tunnel.WithEndpoint(ep.Name, endpoint)
		t.endpoints = append(t.endpoints, ep)
	}
	return nil
}

// Host.tunnel supports loopback and wildcard TCP listeners. For other
// addresses use the SDK to forward a local listener to the same socket.
func (t *startTarget) runLocalForwards(ctx context.Context, jobs *errgroup.Group, sdk *client.Client) ([]string, error) {
	var urls []string
	// Keep the backing services running between connections.
	local := core.NewQuery(sdk.Dagger()).Service()
	selected := map[string]bool{}
	for _, b := range t.forwards {
		if b.host == "" && b.path == "" || selected[b.ep.Name] {
			continue
		}
		if sdk.HostPolicy != nil {
			return nil, fmt.Errorf("host policy does not permit forwarding")
		}
		ep := t.service.EndpointByName(b.ep.Name)
		if b.ep.ForwardLevel == core.ForwardLevelAnyProtocol {
			ep = ep.WithoutTCPPort()
		}
		local = local.WithEndpoint(b.ep.Name, ep)
		selected[b.ep.Name] = true
	}
	if len(selected) > 0 {
		if _, err := local.Start(ctx); err != nil {
			return nil, err
		}
	}
	for _, b := range t.forwards {
		if b.host == "" && b.path == "" {
			continue
		}
		network, addr := "unix", b.path
		if b.host != "" {
			network, addr = "tcp", net.JoinHostPort(b.host, strconv.Itoa(b.port))
		}
		ln, err := net.Listen(network, addr)
		if err != nil {
			return nil, err
		}
		if b.path != "" {
			urls = append(urls, "unix://"+addr)
		} else {
			urls = append(urls, b.ep.scheme(ln.Addr().String())+"://"+ln.Addr().String())
		}
		sock := t.service.EndpointByName(b.ep.Name).Socket()
		jobs.Go(func() error {
			defer ln.Close()
			return sdk.ForwardSocket(ctx, ln, sock)
		})
	}
	return urls, nil
}
