package core

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type socketMacServer struct {
	mac.UnimplementedMachinesServer
	mac.UnimplementedInteractiveServer
}

func (*socketMacServer) Resolve(_ context.Context, req *mac.Requirements) (*mac.Environment, error) {
	if req.Arch != "arm64" {
		return nil, status.Error(codes.PermissionDenied, "architecture denied")
	}
	return &mac.Environment{Id: "studio", PrivateMachine: true, Revision: "one"}, nil
}

func (*socketMacServer) Lease(stream mac.Machines_LeaseServer) error {
	if len(metadata.ValueFromIncomingContext(stream.Context(), mac.NestedMacAncestorHeader)) == 0 {
		return status.Error(codes.FailedPrecondition, "missing nested Mac marker")
	}
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if err := stream.Send(&mac.LeaseResponse{Id: req.Environment + "-lease"}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (*socketMacServer) Terminal(stream mac.Interactive_TerminalServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	return stream.Send(&mac.TerminalResponse{Message: &mac.TerminalResponse_Output{Output: []byte(req.GetStart().Environment)}})
}

func TestMacProviderSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mac.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := grpc.NewServer()
	host := &socketMacServer{}
	mac.RegisterMachinesServer(server, host)
	mac.RegisterInteractiveServer(server, host)
	go server.Serve(listener)
	defer server.Stop()

	// The client supplies a socket but no Mac session service.
	conn := newTestAttachableConn(t, func(s *grpc.Server) {
		engineclient.SocketProvider{EnableHostNetworkAccess: true}.Register(s)
	})
	ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{"source": conn})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sock := &Socket{URLVal: "unix://" + path, SourceClientID: "source"}
	testProviderSocket(t, ctx, sock)
}

func TestMacProviderHostSocket(t *testing.T) {
	conn := newTestAttachableConn(t, func(s *grpc.Server) {
		engineclient.SocketProvider{EnableHostNetworkAccess: true, Providers: sockets.HostProviders{sockets.ProviderURL(sockets.Mac): func(g *grpc.Server) { mac.RegisterExecutionServer(g, &socketMacServer{}) }}}.Register(s)
	})
	ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{"source": conn})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	testProviderSocket(t, ctx, &Socket{Kind: SocketKindHostProvider, URLVal: sockets.ProviderURL(sockets.Mac), SourceClientID: "source"})
}

func testProviderSocket(t *testing.T, ctx context.Context, sock *Socket) {
	t.Helper()
	var err error
	provider := &MacProvider{}
	provider.Socket.Result, err = dagql.NewResultForCall(sock, moduleObjectTestSyntheticCall("socket", sock))
	require.NoError(t, err)
	m := &Mac{privateMachine: true}
	m.Provider.Result, err = dagql.NewResultForCall(provider, moduleObjectTestSyntheticCall("macProvider", provider))
	require.NoError(t, err)

	_, err = resolveMacState(ctx, m)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	m.Requirements.Arch = "arm64"
	// A nested command must not wait for the VM held by its parent.
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	lease := engine.NewClientLifecycleLease(engine.ClientLeaseRequest, md.ClientID, nil, nil)
	defer lease.Release()
	scope, err := engine.NewClientScope(md, lease)
	require.NoError(t, err)
	ctx, err = engine.ContextWithClientScope(ctx, scope.WithMacProvisioningRoute(nil, true))
	require.NoError(t, err)
	state, err := resolveMacState(ctx, m)
	require.NoError(t, err)
	stream, err := state.client.Lease(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(state.lease))
	reply, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "studio-lease", reply.Id)
	terminal, err := openMacTerminalStream(ctx, state.client, &mac.TerminalStart{Environment: state.lease.Environment})
	require.NoError(t, err)
	output, err := terminal.Recv()
	require.NoError(t, err)
	require.Equal(t, "studio", string(output.GetOutput()))
	require.NoError(t, state.close())
	_, err = stream.Recv()
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "closing the operation must release the stream before the caller exits")
}
