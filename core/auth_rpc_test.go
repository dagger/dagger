package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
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
