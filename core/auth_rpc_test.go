package core

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/dagql"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type providerStartupServer struct {
	*mockServer
	deadline time.Time
}

func (s *providerStartupServer) Services(ctx context.Context) (*Services, error) {
	s.deadline, _ = ctx.Deadline()
	return nil, errors.New("stop before starting the module")
}

func TestAuthProviderDeadlines(t *testing.T) {
	server := &providerStartupServer{mockServer: &mockServer{}}
	ctx, cancel := context.WithTimeout(ContextWithQuery(t.Context(), &Query{Server: server}), time.Hour)
	defer cancel()
	callerDeadline, _ := ctx.Deadline()

	socket := &Socket{Kind: SocketKindModule}
	var provider AuthProviderSocket
	result, err := dagql.NewResultForCall(socket, moduleObjectTestSyntheticCall("provider", socket))
	require.NoError(t, err)
	provider.Socket.Result = result
	err = provider.lookup(ctx, nil)
	require.ErrorContains(t, err, "stop before starting the module")
	require.Equal(t, callerDeadline, server.deadline)

	// A running module provides a native socket. Its RPC still has a deadline.
	socket.Kind = SocketKindNative
	socket.Native = sockets.NewBinding("provider")
	release, err := socket.Native.Register("provider", nil, "listener", "server")
	require.NoError(t, err)
	defer release(false)
	start := time.Now()
	err = provider.lookup(ctx, func(rpc context.Context, _ grpc.ClientConnInterface) error {
		deadline, ok := rpc.Deadline()
		require.True(t, ok)
		require.WithinRange(t, deadline, start.Add(30*time.Second), time.Now().Add(30*time.Second))
		return nil
	})
	require.NoError(t, err)
}

type registryCredentialTestServer struct {
	streams.UnimplementedContainerRegistryAuthServer
}

func (*registryCredentialTestServer) GetRegistryCredential(_ context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	switch req.Host {
	case "public.example":
		return nil, status.Error(codes.NotFound, "no credential")
	case "denied.example":
		return nil, status.Error(codes.PermissionDenied, "sensitive denial")
	case "failed.example":
		return nil, status.Error(codes.Unauthenticated, "sensitive error")
	case "empty.example":
		return &streams.RegistryCredential{}, nil
	default:
		return &streams.RegistryCredential{Username: "user", Password: "token"}, nil
	}
}

func TestRegistryAuthAnonymousPull(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	streams.RegisterContainerRegistryAuthServer(server, &registryCredentialTestServer{})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	cc, err := grpc.NewClient("passthrough:///registry",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer cc.Close()
	socket := &Socket{Kind: SocketKindNative, Native: sockets.NewBinding("registry")}
	release, err := socket.Native.Register("registry", cc, "listener", "server")
	require.NoError(t, err)
	defer release(false)
	provider := &ContainerRegistryAuthProvider{}
	provider.Socket.Result, err = dagql.NewResultForCall(socket, moduleObjectTestSyntheticCall("socket", socket))
	require.NoError(t, err)
	var obj dagql.ObjectResult[*ContainerRegistryAuthProvider]
	obj.Result, err = dagql.NewResultForCall(provider, moduleObjectTestSyntheticCall("registry", provider))
	require.NoError(t, err)
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	defer cache.Close(context.Background())
	ctx := dagql.ContextWithCache(t.Context(), cache)
	for _, push := range []bool{false, true} {
		transport, err := WithRegistryAuth(ctx, serverresolver.RegistryTransport{}, obj, "public.example/org/image", push)
		require.NoError(t, err)
		user, token, err := transport.Auth.Credentials("public.example")
		if push {
			require.ErrorContains(t, err, "NotFound")
		} else {
			require.NoError(t, err)
		}
		require.Empty(t, user)
		require.Empty(t, token)
		for _, host := range []string{"denied.example", "failed.example", "empty.example"} {
			_, _, err := transport.Auth.Credentials(host)
			require.Error(t, err, host)
			require.NotContains(t, err.Error(), "sensitive")
		}
		user, token, err = transport.Auth.Credentials("private.example")
		require.NoError(t, err)
		require.Equal(t, "user", user)
		require.Equal(t, "token", token)
	}
}
