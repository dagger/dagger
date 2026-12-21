package mac

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	maxServiceBindings = 64
	maxServiceNames    = maxServiceBindings * 3
	maxServicePorts    = 128
	serviceAttachTime  = 15 * time.Second
)

var macServiceLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidServiceAlias reports whether an alias can be used as a VM hostname.
func ValidServiceAlias(alias string) bool {
	name := strings.ToLower(alias)
	if len(name) == 0 || len(name) > 253 ||
		name == "localhost" || strings.HasSuffix(name, ".localhost") ||
		name == "broadcasthost" || name == "ip6-localhost" || name == "ip6-loopback" ||
		!strings.ContainsAny(name, "abcdefghijklmnopqrstuvwxyz") {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !macServiceLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validateServiceBindings(lease *LeaseRequest) error {
	if len(lease.ServiceBindings) != 0 {
		return status.Error(codes.FailedPrecondition, "Mac service bindings require a client that supports allocated frontend ports")
	}
	return validateRequestedServiceEndpoints(lease.ServiceEndpoints, lease.PrivateMachine && lease.Affinity == "")
}

func validateRequestedServiceEndpoints(bindings []*ServiceBinding, private bool) error {
	if len(bindings) == 0 {
		return nil
	}
	if !private {
		return status.Error(codes.InvalidArgument, "Mac service bindings require a private VM lease")
	}
	if len(bindings) > maxServiceBindings {
		return status.Errorf(codes.InvalidArgument, "Mac service bindings allow at most %d endpoints", maxServiceBindings)
	}
	seenNames := map[string]bool{}
	portCount := 0
	for _, binding := range bindings {
		alias := strings.ToLower(binding.GetAlias())
		if len(binding.GetFrontendPorts()) != 0 {
			return status.Errorf(codes.InvalidArgument, "the Mac provider allocates frontend ports for service %q", alias)
		}
		if max(1, len(binding.GetNames())) > maxServiceNames-len(seenNames) {
			return status.Errorf(codes.InvalidArgument, "Mac service bindings allow at most %d names", maxServiceNames)
		}
		names := serviceBindingNames(binding)
		if !slices.Contains(names, alias) {
			return status.Errorf(codes.InvalidArgument, "Mac service alias %q is missing from its endpoint names", alias)
		}
		for _, name := range names {
			if !ValidServiceAlias(name) || seenNames[name] {
				return status.Errorf(codes.InvalidArgument, "invalid or duplicate Mac service name %q", name)
			}
			seenNames[name] = true
		}
		if len(binding.Ports) == 0 {
			return status.Errorf(codes.InvalidArgument, "Mac service alias %q needs a TCP port", alias)
		}
		portCount += len(binding.Ports)
		if portCount > maxServicePorts {
			return status.Errorf(codes.InvalidArgument, "Mac service bindings allow at most %d TCP ports", maxServicePorts)
		}
		ports := map[uint32]bool{}
		for _, port := range binding.Ports {
			if port == 0 || port > 65535 || ports[port] {
				return status.Errorf(codes.InvalidArgument, "invalid or duplicate TCP port %d for Mac service alias %q", port, alias)
			}
			ports[port] = true
		}
	}
	return nil
}

// ValidateServiceEndpoints checks that the provider assigned one unique VM
// port per backend, without reusing any backend port or the nested session port.
func ValidateServiceEndpoints(requested, allocated []*ServiceBinding, nestedPort uint32) error {
	if len(allocated) != len(requested) {
		return errors.New("the Mac provider did not allocate all requested service endpoints")
	}
	used := make(map[uint32]bool)
	for _, binding := range requested {
		for _, port := range binding.GetPorts() {
			used[port] = true
		}
	}
	if nestedPort != 0 {
		if used[nestedPort] {
			return errors.New("the Mac provider allocated a backend port to the nested session")
		}
		used[nestedPort] = true
	}
	for i, binding := range allocated {
		want := requested[i]
		if binding.GetAlias() != want.GetAlias() || !slices.Equal(binding.GetNames(), want.GetNames()) ||
			!slices.Equal(binding.GetPorts(), want.GetPorts()) || len(binding.GetFrontendPorts()) != len(want.GetPorts()) {
			return fmt.Errorf("the Mac provider did not allocate all VM ports for service %q", want.GetAlias())
		}
		for _, port := range binding.GetFrontendPorts() {
			if port == 0 || port > 65535 || used[port] {
				return fmt.Errorf("the Mac provider allocated an invalid or conflicting VM port %d for service %q", port, want.GetAlias())
			}
			used[port] = true
		}
	}
	return nil
}

// ServiceEndpointEnv sets each endpoint variable to the address allocated in this VM.
func ServiceEndpointEnv(env map[string]string, variables []*TerminalEndpointVariable, bindings []*ServiceBinding) (map[string]string, error) {
	if len(variables) == 0 {
		return env, nil
	}
	byName := make(map[string]*ServiceBinding)
	for _, binding := range bindings {
		for _, name := range serviceBindingNames(binding) {
			byName[strings.ToLower(name)] = binding
		}
	}
	result := make(map[string]string, len(env)+len(variables))
	maps.Copy(result, env)
	for _, v := range variables {
		name := v.GetName()
		if _, exists := result[name]; exists {
			return nil, fmt.Errorf("the Mac service endpoint environment variable %q is already set", name)
		}
		b := byName[strings.ToLower(v.GetAlias())]
		i := slices.Index(b.GetPorts(), v.GetPort())
		if i < 0 || i >= len(b.GetFrontendPorts()) {
			return nil, fmt.Errorf("unknown Mac service endpoint %q port %d for environment variable %q", v.GetAlias(), v.GetPort(), name)
		}
		addr := net.JoinHostPort(v.GetAlias(), strconv.FormatUint(uint64(b.FrontendPorts[i]), 10))
		if v.GetScheme() != "" {
			addr = (&url.URL{Scheme: v.Scheme, Host: addr}).String()
		}
		result[name] = addr
	}
	return result, nil
}

func serviceBindingNames(binding *ServiceBinding) []string {
	if len(binding.GetNames()) == 0 {
		return []string{strings.ToLower(binding.GetAlias())}
	}
	names := make([]string, len(binding.Names))
	for i, name := range binding.Names {
		names[i] = strings.ToLower(name)
	}
	return names
}

const serviceBindingAddress = "127.0.0.1"

//go:embed worker/service-relay.pl
var serviceRelayScript string

type serviceRelayEvent struct {
	route    int
	socketID string
}

type pendingServiceConnection struct {
	socketID string
	expires  time.Time
}

type serviceRelay struct {
	ctx        context.Context
	cancel     context.CancelCauseFunc
	path       string
	input      io.WriteCloser
	output     io.ReadCloser
	cmd        *exec.Cmd
	events     chan serviceRelayEvent
	done       chan struct{}
	routes     []ServiceConnection
	endpoints  []*ServiceBinding
	nestedPort uint32
	err        error

	mu        sync.Mutex
	attached  bool
	pending   map[string]pendingServiceConnection
	stopOnce  sync.Once
	stopErr   error
	stopDNS   func() error
	stopNames func() error
}

func (g *guest) serviceRelayCommand(operation string, bindings []*ServiceBinding, rootAuthorized, nested bool) (string, string, error) {
	var args []string
	password := ""
	if len(bindings) > 0 && operation != "listen" {
		args = []string{"/usr/bin/sudo", "-n", "--"}
		if !rootAuthorized && g.config.usesScopedCuaRoot() {
			var err error
			password, err = g.scopedCuaPassword()
			if err != nil {
				return "", "", err
			}
			args = []string{"/usr/bin/sudo", "-S", "-k", "-p", "", "--"}
		}
	}
	args = append(args, "/usr/bin/perl", "-e", serviceRelayScript, "--", operation, g.dir)
	if nested {
		args = append(args, "--nested")
	}
	for _, binding := range bindings {
		ports := make([]string, len(binding.Ports))
		for i, port := range binding.Ports {
			ports[i] = strconv.FormatUint(uint64(port), 10)
		}
		args = append(args, serviceBindingAddress, strings.Join(serviceBindingNames(binding), ","), strings.Join(ports, ","))
	}
	return argv(args), password, nil
}

func (g *guest) startServiceRelay(ctx context.Context, bindings []*ServiceBinding, rootAuthorized, nested bool) (_ *serviceRelay, rerr error) {
	if len(bindings) == 0 && !nested {
		return nil, nil
	}
	operation := "start"
	var stopNames func() error
	if len(bindings) > 0 {
		stopNames = sync.OnceValue(func() error {
			return g.updateServiceBindings(context.WithoutCancel(ctx), "remove", bindings, rootAuthorized)
		})
	}
	if g.sharedContainer != nil {
		operation = "listen"
		if stopNames != nil {
			defer func() {
				if rerr != nil {
					rerr = errors.Join(rerr, stopNames())
				}
			}()
			if err := g.updateServiceBindings(ctx, "add", bindings, rootAuthorized); err != nil {
				return nil, err
			}
		}
	}
	script, password, err := g.serviceRelayCommand(operation, bindings, rootAuthorized, nested)
	if err != nil {
		return nil, err
	}
	opts, err := g.sshOptions()
	if err != nil {
		return nil, err
	}
	if g.localDir == "" {
		g.localDir, err = os.MkdirTemp("/private/tmp", "dagger-mac-")
		if err != nil {
			return nil, err
		}
	}
	path := filepath.Join(g.localDir, "service")
	opts = append([]string{"-o", "ClearAllForwardings=no"}, opts...)
	opts = append(opts, "-o", "ExitOnForwardFailure=yes", "-L", path+":"+g.dir+"/service", "--", g.endpoint, g.leaseScript(script))

	relayCtx, cancel := context.WithCancelCause(ctx)
	relay := &serviceRelay{
		ctx: relayCtx, cancel: cancel, path: path,
		cmd:    exec.CommandContext(ctx, g.sshProgram(), opts...),
		events: make(chan serviceRelayEvent), done: make(chan struct{}), pending: map[string]pendingServiceConnection{},
	}
	for _, binding := range bindings {
		for _, port := range binding.Ports {
			relay.routes = append(relay.routes, ServiceConnection{Alias: binding.Alias, Port: port})
		}
	}
	defer func() {
		if rerr != nil {
			cancel(rerr)
		}
	}()

	var stderr bytes.Buffer
	relay.cmd.Stderr = &stderr
	relay.cmd.WaitDelay = 2 * time.Second
	relay.output, err = relay.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	relay.input, err = relay.cmd.StdinPipe()
	if err != nil {
		_ = relay.output.Close()
		return nil, err
	}
	if err := relay.cmd.Start(); err != nil {
		_ = relay.input.Close()
		_ = relay.output.Close()
		return nil, err
	}
	relay.stopNames = stopNames
	ready := make(chan struct{})
	go relay.readEvents(&stderr, ready, nested, bindings)
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, relay.stop())
		}
	}()
	if password != "" {
		if _, err := io.WriteString(relay.input, password); err != nil {
			return nil, err
		}
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ready:
		if len(bindings) > 0 {
			relay.stopDNS, err = g.startServiceDNS(ctx, rootAuthorized)
			if err != nil {
				return nil, err
			}
		}
		return relay, nil
	case <-relay.done:
		if relay.err == nil {
			return nil, errors.New("the Mac service relay exited before setup completed")
		}
		return nil, relay.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-timer.C:
		return nil, errors.New("timed out starting the Mac service relay")
	}
}

var errServiceRelayStopped = errors.New("the Mac service relay stopped")

func (r *serviceRelay) readEvents(stderr *bytes.Buffer, ready chan<- struct{}, nested bool, bindings []*ServiceBinding) {
	defer close(r.done)
	defer r.cancel(errors.New("the Mac service relay exited"))
	scanner := bufio.NewScanner(r.output)
	if scanner.Scan() && r.readReady(scanner.Text(), nested, bindings) {
		close(ready)
		for scanner.Scan() {
			index, token, ok := strings.Cut(scanner.Text(), " ")
			route, err := strconv.Atoi(index)
			_, tokenErr := strconv.ParseUint(token, 16, 64)
			if !ok || err != nil || route < 0 || route >= len(r.routes) || len(token) != 16 || tokenErr != nil {
				r.err = errors.New("invalid Mac service relay event")
				break
			}
			select {
			case r.events <- serviceRelayEvent{route: route, socketID: token}:
			case <-r.ctx.Done():
			}
		}
	} else if scanner.Text() != "" {
		r.err = errors.New("invalid Mac service relay startup response")
	}
	if err := errors.Join(r.err, scanner.Err()); err != nil {
		r.err = err
		_ = r.cmd.Process.Kill()
	}
	_ = r.output.Close()
	if err := r.cmd.Wait(); err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("the Mac service relay: %w: %s", err, strings.TrimSpace(stderr.String())))
	}
}

func (r *serviceRelay) readReady(line string, nested bool, bindings []*ServiceBinding) bool {
	fields := strings.Fields(line)
	if len(fields) != len(r.routes)+2 || fields[0] != "READY" {
		return false
	}
	port, err := strconv.ParseUint(fields[1], 10, 16)
	if err != nil || nested != (port != 0) {
		return false
	}
	frontends := fields[2:]
	endpoints := make([]*ServiceBinding, 0, len(bindings))
	for _, binding := range bindings {
		endpoint := &ServiceBinding{Alias: binding.Alias, Names: binding.Names, Ports: binding.Ports}
		for _, value := range frontends[:len(binding.Ports)] {
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil {
				return false
			}
			endpoint.FrontendPorts = append(endpoint.FrontendPorts, uint32(port))
		}
		frontends = frontends[len(binding.Ports):]
		endpoints = append(endpoints, endpoint)
	}
	if err := ValidateServiceEndpoints(bindings, endpoints, uint32(port)); err != nil {
		return false
	}
	r.endpoints = endpoints
	if nested {
		r.nestedPort = uint32(port)
		r.routes = append(r.routes, ServiceConnection{Alias: NestedSessionRoute, Port: r.nestedPort})
	}
	return true
}

func (r *serviceRelay) stop() error {
	r.stopOnce.Do(func() {
		r.cancel(errServiceRelayStopped)
		if r.stopDNS != nil {
			r.stopErr = r.stopDNS()
		}
		_ = r.input.Close()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-r.done:
			r.stopErr = errors.Join(r.stopErr, r.err)
		case <-timer.C:
			_ = r.cmd.Process.Kill()
			_ = r.output.Close()
			<-r.done
			r.stopErr = errors.Join(r.stopErr, errors.New("timed out stopping the Mac service relay"))
		}
		if r.stopNames != nil {
			r.stopErr = errors.Join(r.stopErr, r.stopNames())
		}
	})
	return r.stopErr
}

func (g *guest) updateServiceBindings(ctx context.Context, operation string, bindings []*ServiceBinding, rootAuthorized bool) error {
	script, password, err := g.serviceRelayCommand(operation, bindings, rootAuthorized, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := g.runOnProviderLease(ctx, script, strings.NewReader(password)); err != nil {
		return fmt.Errorf("%s Mac service aliases: %w", operation, err)
	}
	return nil
}

func (p *Provider) serviceRelay(lease string) (*serviceRelay, error) {
	p.mu.Lock()
	socket, ok := p.connections[lease]
	p.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "unknown or released Mac lease")
	}
	if socket.services == nil || socket.services.ctx.Err() != nil {
		return nil, status.Error(codes.FailedPrecondition, "the Mac lease has no active service relay")
	}
	return socket.services, nil
}

func (p *Provider) ServiceConnections(req *ServiceConnectionsRequest, stream Machines_ServiceConnectionsServer) error {
	relay, err := p.serviceRelay(req.GetLease())
	if err != nil {
		return err
	}
	relay.mu.Lock()
	if relay.attached {
		relay.mu.Unlock()
		return status.Error(codes.AlreadyExists, "the Mac lease already has a service connection stream")
	}
	relay.attached = true
	relay.mu.Unlock()
	if err := stream.SendHeader(metadata.Pairs(ServiceBindingHeader, "1")); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	stop := context.AfterFunc(relay.ctx, cancel)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(context.Cause(relay.ctx), errServiceRelayStopped) {
				return nil
			}
			return context.Cause(ctx)
		case <-relay.ctx.Done():
			if errors.Is(context.Cause(relay.ctx), errServiceRelayStopped) {
				return nil
			}
			return status.Error(codes.Unavailable, "the Mac service relay stopped")
		case event := <-relay.events:
			connection := relay.routes[event.route]
			connection.Id = rand.Text()
			relay.addPending(connection.Id, event.socketID)
			if err := send(ctx, func() error { return stream.Send(&connection) }); err != nil {
				if errors.Is(context.Cause(relay.ctx), errServiceRelayStopped) {
					return nil
				}
				return err
			}
		}
	}
}

func (r *serviceRelay) addPending(id, socketID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for key, connection := range r.pending {
		if !connection.expires.After(now) {
			delete(r.pending, key)
		}
	}
	r.pending[id] = pendingServiceConnection{socketID: socketID, expires: now.Add(serviceAttachTime)}
}

func (p *Provider) ServiceConnect(stream Machines_ServiceConnectServer) error {
	ctx := stream.Context()
	lease := metadata.ValueFromIncomingContext(ctx, ServiceLeaseHeader)
	connection := metadata.ValueFromIncomingContext(ctx, ServiceConnectionHeader)
	if len(lease) != 1 || len(connection) != 1 {
		return status.Error(codes.InvalidArgument, "a Mac service stream requires a lease and connection ID")
	}
	relay, err := p.serviceRelay(lease[0])
	if err != nil {
		return err
	}
	relay.mu.Lock()
	pending, ok := relay.pending[connection[0]]
	delete(relay.pending, connection[0])
	relay.mu.Unlock()
	if !ok || !pending.expires.After(time.Now()) {
		return status.Error(codes.NotFound, "unknown or expired Mac service connection")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(relay.ctx, cancel)
	defer stop()
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", relay.path)
	if err != nil {
		return err
	}
	defer conn.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer closeOnCancel()
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, pending.socketID); err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	if err := stream.SendHeader(metadata.Pairs(ServiceBindingHeader, "1")); err != nil {
		return err
	}
	return send(ctx, func() error { return sshforward.Copy(ctx, conn, stream, nil) })
}
