package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// MacProvider retains the socket recipe. A live connection belongs to one
// operation, from Resolve through the final lease or terminal response.
type MacProvider struct{ ProviderSocket }

func (*MacProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "MacProvider", NonNull: true}
}

func (*MacProvider) TypeDescription() string {
	return "A server that supplies macOS virtual machines."
}

func (*MacProvider) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	sock, err := decodeProviderSocket(ctx, dec, payload)
	if err != nil {
		return nil, err
	}
	return &MacProvider{sock}, nil
}

func (m *Mac) openProvider(ctx context.Context) (mac.Client, func(), error) {
	provider := m.Provider.Self()
	if provider == nil {
		client, err := macClientForMethod(ctx, "/dagger.mac.Machines/Resolve")
		return client, nil, err
	}

	// Serve the Mac protocol on a regular byte stream. In particular an SDK
	// listener need not install Mac-specific handlers on the session itself.
	// Do not reconnect halfway through a lease to a new server on this socket.
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(ctx, nil))
	var connected atomic.Bool
	cc, err := grpc.NewClient("passthrough:///mac-provider",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			if !connected.CompareAndSwap(false, true) {
				return nil, errors.New("Mac provider disconnected")
			}
			remote, err := provider.Socket.Self().Connect(ctx)
			if err != nil {
				return nil, err
			}
			client, server := net.Pipe()
			go pipeProviderConn(ctx, server, remote)
			return client, nil
		}))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return mac.NewTracingMachinesClient(cc, engine.HasNativeMacAncestor(ctx)), func() {
		cancel()
		_ = cc.Close()
	}, nil
}
