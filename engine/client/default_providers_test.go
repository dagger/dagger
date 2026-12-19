package client

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDefaultProviderAddresses(t *testing.T) {
	for _, addr := range []string{"unix:///tmp/mac.sock", "tcp://studio:4242", "tcp://[::1]:4242"} {
		require.NoError(t, DefaultProviders{Mac: addr}.Validate(), addr)
	}
	for _, addr := range []string{"http://studio:80", "tcp://studio", "tcp://studio:0", "tcp://:123",
		"tcp://host:65536", "tcp://host:30/name", "tcp://user@host:10", "tcp://host:10?secret",
		"unix:relative", "unix://other/path", "unix:///tmp/%00", "unix:///tmp/file#frag"} {
		err := DefaultProviders{GitAuth: addr}.Validate()
		require.ErrorContains(t, err, "git-auth", addr)
		require.NotContains(t, err.Error(), addr)
	}
}

func TestDefaultProvidersRespectHostPolicy(t *testing.T) {
	_, err := Connect(t.Context(), Params{DefaultProviders: DefaultProviders{Mac: "tcp://studio:4242"}, HostPolicy: &HostPolicy{}})
	require.ErrorContains(t, err, "host policy does not allow provider sockets")
}

// Each test server only implements its own half of the protocol.
type localMachineHost struct{ mac.VMHostAttachable }

func (localMachineHost) Inventory(context.Context, *mac.MachineInventoryRequest) (*mac.MachineInventoryResponse, error) {
	return &mac.MachineInventoryResponse{Warnings: []string{"local"}}, nil
}
func (localMachineHost) Close() error { return nil }

type socketMachineHost struct {
	mac.UnimplementedMachinesServer
}

func (socketMachineHost) Resolve(context.Context, *mac.Requirements) (*mac.Environment, error) {
	return &mac.Environment{Id: "studio", Revision: "shared"}, nil
}

func TestDefaultProviderMacExecutionOnly(t *testing.T) {
	// The default macOS temporary directory can exceed the Unix socket path limit.
	t.Setenv("TMPDIR", "/tmp")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serve := func(register func(*grpc.Server)) *grpc.ClientConn {
		t.Helper()
		listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "mac.sock"))
		require.NoError(t, err)
		server := grpc.NewServer()
		register(server)
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(server.Stop)
		conn, err := (&Client{}).providerDialer("unix://"+listener.Addr().String(), "mac").connect()
		require.NoError(t, err)
		return conn
	}
	upstream := serve(func(s *grpc.Server) { mac.RegisterMachinesServer(s, &socketMachineHost{}) })
	provider := mac.WithExecutionSocket(localMachineHost{}, upstream)
	defer provider.Close()
	session := serve(provider.Register)
	defer session.Close()
	machines := mac.NewMachinesClient(session)
	env, err := machines.Resolve(ctx, &mac.Requirements{})
	require.NoError(t, err)
	require.Equal(t, "studio", env.Id)
	require.Empty(t, env.Revision)
	_, err = machines.ResolveCache(ctx, &mac.Requirements{})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	inventory, err := mac.NewManagementClient(session).Inventory(ctx, &mac.MachineInventoryRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"local"}, inventory.Warnings)
}

func TestSharedProviderAddress(t *testing.T) {
	const peer = "sha256:feG6zZ-fmjaIgD2LEq9ONTb-IXaBkNtZSw2WyZODxUg"
	for _, address := range []string{peer + "::studio", peer + "::ci-2"} {
		p := DefaultProviders{Mac: address, GitAuth: address, RegistryAuth: address}
		require.NoError(t, p.Validate())
		require.True(t, p.shared())
	}
	for _, address := range []string{peer + "::", peer + "::-a", peer + "::a/b", peer + "::a#mac", "studio::mac", peer + "::a::b", peer + "::a\n"} {
		require.Error(t, DefaultProviders{Mac: address}.Validate())
	}
	_, err := Connect(t.Context(), Params{DefaultProviders: DefaultProviders{Mac: peer + "::studio"}, HostPolicy: &HostPolicy{}})
	require.ErrorContains(t, err, "host policy does not allow provider sockets")
}

type testWindowsBackend struct {
	windowsvm.UnimplementedProviderServer
}

func (testWindowsBackend) Execute(_ context.Context, p *windowsvm.Plan) (*windowsvm.Result, error) {
	if !p.Exclusive || len(p.Commands) != 1 || p.Commands[0].System {
		return nil, status.Error(codes.InvalidArgument, "wrong privileges or placement")
	}
	return &windowsvm.Result{Stdout: []byte("ok")}, nil
}

func TestDefaultProviderWindows(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "windows.sock"))
	require.NoError(t, err)
	backend := grpc.NewServer()
	windowsvm.RegisterProviderServer(backend, testWindowsBackend{})
	go func() { _ = backend.Serve(l) }()
	t.Cleanup(backend.Stop)
	c := &Client{}
	c.DefaultProviders.Windows = "unix://" + l.Addr().String()
	servers := sockets.HostProviders{}
	t.Setenv("HOME", t.TempDir())
	selected := c.configureWindows(servers)
	require.NotContains(t, servers, sockets.ProviderURL(sockets.Windows))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	proxy := selected.Register
	require.NotNil(t, proxy)
	cc, err := providerDialer(func(_ context.Context, _ string) (net.Conn, error) {
		return sockets.DialHostProvider(ctx, proxy), nil
	}).connect()
	require.NoError(t, err)
	defer cc.Close()
	result, err := windowsvm.NewProviderClient(cc).Execute(ctx, &windowsvm.Plan{Exclusive: true, Commands: []*windowsvm.Command{{Args: []string{"whoami"}}}})
	require.NoError(t, err)
	require.Equal(t, "ok", string(result.Stdout))
	stream, err := windowsvm.NewProviderClient(cc).Run(ctx)
	require.NoError(t, err)
	for i := range 2 {
		require.NoError(t, stream.Send(&windowsvm.Input{Bridge: &windowsvm.Bridge{Step: uint32(i)}}))
		frame, err := stream.Recv()
		require.NoError(t, err)
		require.EqualValues(t, i, frame.Bridge.Step)
	}
	require.NoError(t, stream.CloseSend())
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	_, err = Connect(ctx, Params{DefaultProviders: c.DefaultProviders, HostPolicy: &HostPolicy{}})
	require.ErrorContains(t, err, "host policy does not allow provider sockets")
}

func TestWindowsLocalProviderAndOverride(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".dagger-windows")
	require.NoError(t, os.Mkdir(dir, 0700))
	socket := filepath.Join(dir, "windows.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	require.True(t, HasLocalWindowsProvider())
	c := &Client{}
	servers := sockets.HostProviders{}
	require.NotNil(t, c.configureWindows(servers))
	require.NotNil(t, servers[sockets.ProviderURL(sockets.Windows)])
	c.DefaultProviders.Windows = "unix:///another-provider.sock"
	selected := c.configureWindows(servers)
	require.NotNil(t, selected)
	_, err = selected.dial(t.Context(), "")
	require.ErrorContains(t, err, "another-provider.sock")
	require.NoError(t, os.Chmod(dir, 0755))
	require.False(t, HasLocalWindowsProvider())
	servers = sockets.HostProviders{}
	c.configureWindows(servers)
	require.Empty(t, servers)
}

// The normal socket proxy must keep both halves of a live session open.
// A service can reply before the caller finishes sending the request.
func (testWindowsBackend) Run(stream windowsvm.Provider_RunServer) error {
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(&windowsvm.Output{Bridge: f.Bridge}); err != nil {
			return err
		}
	}
}
