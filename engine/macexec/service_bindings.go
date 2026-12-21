package macexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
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

// EndpointVariables converts recipe configuration to the provider's endpoint requests.
func EndpointVariables(endpoints map[string]ServiceEndpoint) []*mac.TerminalEndpointVariable {
	var variables []*mac.TerminalEndpointVariable
	for _, name := range slices.Sorted(maps.Keys(endpoints)) {
		e := endpoints[name]
		variables = append(variables, &mac.TerminalEndpointVariable{Name: name, Alias: e.Alias, Port: e.Port, Scheme: e.Scheme})
	}
	return variables
}

func (a *Action) applyServiceEndpoints(bindings []*mac.ServiceBinding) error {
	env, err := mac.ServiceEndpointEnv(a.Env, EndpointVariables(a.ServiceEndpoints), bindings)
	if err == nil {
		a.Env = env
	}
	return err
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

// StartReadyTerminalRelay connects the services and nested session requested by the terminal.
func StartReadyTerminalRelay(ctx context.Context, cancel context.CancelCauseFunc, client mac.MachinesClient, ready *mac.TerminalReady, bindings []*mac.ServiceBinding, nested bool) (func(), error) {
	port := ready.GetNestedPort()
	if ready.GetNestedLease() == "" || (port != 0) != nested || port > 65535 {
		return nil, errors.New("the Mac provider did not confirm the requested terminal relay")
	}
	if err := mac.ValidateServiceEndpoints(bindings, ready.GetServiceEndpoints(), port); err != nil {
		return nil, err
	}
	return startServiceBindingRelay(ctx, cancel, client, ready.NestedLease, bindings, port, true)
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
				if relayCtx.Err() == nil && (!terminal || !errors.Is(err, io.EOF)) {
					cancelAction(fmt.Errorf("the Mac service connection stream closed: %w", err))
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
