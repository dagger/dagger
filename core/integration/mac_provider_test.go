package core

import (
	"context"
	"net"
	"sync/atomic"
	"time"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type testMacProvider struct {
	mac.UnimplementedMachinesServer
	name     string
	resolves atomic.Int32
}

func (p *testMacProvider) Resolve(context.Context, *mac.Requirements) (*mac.Environment, error) {
	p.resolves.Add(1)
	return &mac.Environment{Id: "same-image", PrivateMachine: true, Revision: "one"}, nil
}

func (p *testMacProvider) Lease(stream mac.Machines_LeaseServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return status.Errorf(codes.PermissionDenied, "%s denied the lease", p.name)
}

// Two servers can advertise the same VM image. Only the selected server
// should see the request. No macOS host or VM is needed for this test.
func (ServiceSuite) TestMacProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := core.NewQuery(c)
	serve := func(p *testMacProvider) *core.MacContainer {
		target, err := dag.SocketListener(ctx)
		require.NoError(t, err)
		ln, err := socket.Listen(ctx, target, socket.WithClient(c))
		require.NoError(t, err)
		server := grpc.NewServer()
		mac.RegisterMachinesServer(server, p)
		t.Cleanup(server.Stop)
		go func() { _ = server.Serve(ln) }()
		provider := dag.MacProvider(target.Socket())
		action := dag.Mac(core.MacOpts{Provider: provider}).WithExec([]string{"true"}, core.MacContainerWithExecOpts{DisableDaggerInDagger: true})
		_, err = action.ID(ctx)
		require.NoError(t, err)
		require.Zero(t, p.resolves.Load())
		return action
	}
	a, b := &testMacProvider{name: "studio"}, &testMacProvider{name: "mini"}
	first, second := serve(a), serve(b)
	_, err := first.Stdout(ctx)
	require.ErrorContains(t, err, "studio denied the lease")
	require.Zero(t, b.resolves.Load())
	_, err = second.Stdout(ctx)
	require.ErrorContains(t, err, "mini denied the lease")
}

// TestMacHostProviderSocket reaches the CLI's dedicated server without needing
// a Mac VM. Both management and desktop must stay off the execution socket.
func (ServiceSuite) TestMacHostProviderSocket(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dag := core.NewQuery(c)
	providers := dag.Host().Providers()
	names, err := providers.Endpoints(ctx)
	require.NoError(t, err)
	require.Contains(t, names, "mac")
	macProvider := dag.MacProvider(providers.EndpointByName("mac").Socket())
	sock := macProvider.Socket()
	_, err = sock.ID(ctx)
	require.NoError(t, err)
	conn, err := grpc.NewClient("passthrough:///host-mac",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return socket.Dial(ctx, sock, socket.WithClient(c))
		}))
	require.NoError(t, err)
	defer conn.Close()
	_, err = mac.NewManagementClient(conn).Inventory(ctx, &mac.MachineInventoryRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
	stream, err := mac.NewMachinesClient(conn).Desktop(ctx)
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
}
