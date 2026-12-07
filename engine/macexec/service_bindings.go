package macexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"google.golang.org/grpc/metadata"
)

type serviceBindingDialerKey struct{}
type nestedSessionDialerKey struct{}
type serviceBindingDialer func(context.Context, string, uint32) (net.Conn, error)
type nestedSessionDialer func(context.Context) (net.Conn, error)

// ServiceEndpoint identifies the backend for an action environment variable.
type ServiceEndpoint struct {
	Alias  string
	Port   uint32
	Scheme string
}

func (a *Action) applyServiceEndpoints(bindings []*mac.ServiceBinding) error {
	if len(a.ServiceEndpoints) == 0 {
		return nil
	}
	byName := make(map[string]*mac.ServiceBinding)
	for _, binding := range bindings {
		byName[strings.ToLower(binding.GetAlias())] = binding
		for _, name := range binding.GetNames() {
			byName[strings.ToLower(name)] = binding
		}
	}
	env := make(map[string]string, len(a.Env)+len(a.ServiceEndpoints))
	maps.Copy(env, a.Env)
	for name, endpoint := range a.ServiceEndpoints {
		if _, exists := env[name]; exists {
			return fmt.Errorf("Mac service endpoint environment variable %q is already set", name)
		}
		binding := byName[strings.ToLower(endpoint.Alias)]
		i := slices.Index(binding.GetPorts(), endpoint.Port)
		if i < 0 {
			return fmt.Errorf("unknown Mac service endpoint %q port %d for environment variable %q", endpoint.Alias, endpoint.Port, name)
		}
		addr := net.JoinHostPort(endpoint.Alias, strconv.FormatUint(uint64(binding.GetFrontendPorts()[i]), 10))
		if endpoint.Scheme != "" {
			addr = (&url.URL{Scheme: endpoint.Scheme, Host: addr}).String()
		}
		env[name] = addr
	}
	a.Env = env
	return nil
}

// WithServiceBindingDialer supplies the engine-side dialer for a Mac action's
// authorized service destinations.
func WithServiceBindingDialer(ctx context.Context, dial func(context.Context, string, uint32) (net.Conn, error)) context.Context {
	return context.WithValue(ctx, serviceBindingDialerKey{}, serviceBindingDialer(dial))
}

// WithNestedSessionDialer supplies the Engine endpoint for a private Mac session.
func WithNestedSessionDialer(ctx context.Context, dial func(context.Context) (net.Conn, error)) context.Context {
	return context.WithValue(ctx, nestedSessionDialerKey{}, nestedSessionDialer(dial))
}

// StartNestedTerminalRelay attaches the Engine after the terminal workspace
// and its VM-side listener are ready.
func StartNestedTerminalRelay(ctx context.Context, cancelTerminal context.CancelCauseFunc, client mac.MachinesClient, terminal mac.Interactive_TerminalClient) (func(), error) {
	headers, err := terminal.Header()
	if err != nil {
		return nil, fmt.Errorf("read Mac terminal session headers: %w", err)
	}
	leases, ports := headers.Get(mac.NestedSessionLeaseHeader), headers.Get(mac.NestedSessionPortHeader)
	if len(leases) == 0 && len(ports) == 0 {
		// Header can return only transport metadata when startup fails. The
		// provider's status is available through Recv.
		if _, err := terminal.Recv(); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("start Mac terminal: %w", err)
		}
	}
	if len(leases) != 1 || leases[0] == "" || len(ports) != 1 {
		return nil, errors.New("the Mac provider did not offer a nested terminal session")
	}
	port, err := strconv.ParseUint(ports[0], 10, 16)
	if err != nil || port == 0 {
		return nil, errors.New("the Mac provider reported an invalid nested terminal port")
	}
	return startServiceBindingRelay(ctx, cancelTerminal, client, leases[0], nil, uint32(port), true)
}

// StartReadyNestedTerminalRelay attaches a terminal that negotiated progress records.
func StartReadyNestedTerminalRelay(ctx context.Context, cancelTerminal context.CancelCauseFunc, client mac.MachinesClient, ready *mac.TerminalReady) (func(), error) {
	if ready.GetNestedLease() == "" || ready.GetNestedPort() == 0 || ready.GetNestedPort() > 65535 {
		return nil, errors.New("the Mac provider did not offer a nested terminal session")
	}
	return startServiceBindingRelay(ctx, cancelTerminal, client, ready.NestedLease, nil, ready.NestedPort, true)
}

func startServiceBindingRelay(ctx context.Context, cancelAction context.CancelCauseFunc, client mac.MachinesClient, leaseID string, bindings []*mac.ServiceBinding, nestedPort uint32, terminal bool) (func(), error) {
	dial, _ := ctx.Value(serviceBindingDialerKey{}).(serviceBindingDialer)
	if len(bindings) != 0 && dial == nil {
		return nil, fmt.Errorf("missing Mac service binding dialer")
	}
	allowed := make(map[string]map[uint32]bool, len(bindings)+1)
	for _, binding := range bindings {
		ports := make(map[uint32]bool, len(binding.GetPorts()))
		for _, port := range binding.GetPorts() {
			ports[port] = true
		}
		allowed[binding.GetAlias()] = ports
	}
	if nestedPort != 0 {
		nested, _ := ctx.Value(nestedSessionDialerKey{}).(nestedSessionDialer)
		if nested == nil {
			return nil, errors.New("missing Mac nested session dialer")
		}
		allowed[mac.NestedSessionRoute] = map[uint32]bool{nestedPort: true}
		serviceDial := dial
		dial = func(ctx context.Context, alias string, port uint32) (net.Conn, error) {
			if alias == mac.NestedSessionRoute {
				return nested(ctx)
			}
			return serviceDial(ctx, alias, port)
		}
	}

	relayCtx, cancel := context.WithCancel(ctx)
	stream, err := client.ServiceConnections(relayCtx, &mac.ServiceConnectionsRequest{Lease: leaseID})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open Mac service connection stream: %w", err)
	}
	if err := confirmServiceStream(stream); err != nil {
		cancel()
		return nil, fmt.Errorf("attach Mac service connection stream: %w", err)
	}

	var relays sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer relays.Wait()
		defer cancel()
		for {
			event, err := stream.Recv()
			if err != nil {
				if relayCtx.Err() == nil && !(terminal && errors.Is(err, io.EOF)) {
					cancelAction(fmt.Errorf("Mac service connection stream closed: %w", err))
				}
				return
			}
			if event.GetId() == "" || !allowed[event.GetAlias()][event.GetPort()] {
				cancelAction(fmt.Errorf("provider requested an unauthorized Mac service destination %q port %d", event.GetAlias(), event.GetPort()))
				return
			}
			relays.Go(func() {
				if err := relayServiceConnection(relayCtx, client, leaseID, event, dial); err != nil && relayCtx.Err() == nil {
					slog.DebugContext(relayCtx, "Mac service connection closed", "alias", event.GetAlias(), "port", event.GetPort(), "err", err)
				}
			})
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

func relayServiceConnection(ctx context.Context, client mac.MachinesClient, leaseID string, event *mac.ServiceConnection, dial serviceBindingDialer) error {
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx,
		mac.ServiceLeaseHeader, leaseID, mac.ServiceConnectionHeader, event.GetId()))
	defer cancel()

	stream, err := client.ServiceConnect(ctx)
	if err != nil {
		return err
	}
	if err := confirmServiceStream(stream); err != nil {
		return err
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	upstream, err := dial(dialCtx, event.GetAlias(), event.GetPort())
	cancelDial()
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = upstream.Close() })
	defer stopClose()
	return sshforward.Copy(ctx, upstream, stream, stream.CloseSend)
}

func confirmServiceStream(stream interface{ Header() (metadata.MD, error) }) error {
	header, err := stream.Header()
	if err != nil {
		return err
	}
	if !slices.Contains(header.Get(mac.ServiceBindingHeader), "1") {
		return fmt.Errorf("the Mac provider did not approve the service connection stream")
	}
	return nil
}
