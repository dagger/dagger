package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/opencontainers/go-digest"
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

// Two engines each run the function that makes a provider of credentials. The two
// providers can give different credentials, so what a remote answered for one of
// them isn't given to the other, though both have one name.
func TestARemotesAnswerBelongsToOneProviderOfCredentials(t *testing.T) {
	t.Parallel()

	type answers struct {
		git, registry string
		names         [2]digest.Digest
	}
	made := func() (of answers) {
		env := newPersistedFamiliesTestEnv(t, "session")
		ctx, cache, srv := env.open(t)
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitHTTPAuthProvider]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ContainerRegistryAuthProvider]{}))
		socket := env.attach(t, ctx, cache, srv, "socket", &Socket{Kind: SocketKindModule}).(dagql.ObjectResult[*Socket])
		git := env.attach(t, ctx, cache, srv, "git", &GitHTTPAuthProvider{AuthProviderSocket{socket}}).(dagql.ObjectResult[*GitHTTPAuthProvider])
		registry := env.attach(t, ctx, cache, srv, "registry", &ContainerRegistryAuthProvider{AuthProviderSocket{socket}}).(dagql.ObjectResult[*ContainerRegistryAuthProvider])

		url, err := gitutil.ParseURL("https://example.com/repo.git")
		require.NoError(t, err)
		of.git, err = (&RemoteGitRepository{URL: url, AuthProvider: git}).remoteCacheKey(ctx)
		require.NoError(t, err)
		again, err := (&RemoteGitRepository{URL: url, AuthProvider: git}).remoteCacheKey(ctx)
		require.NoError(t, err)
		require.Equal(t, of.git, again, "a session lists the remote once for a provider")
		transport, err := WithRegistryAuth(ctx, serverresolver.RegistryTransport{}, registry, "registry.example.com/image", false)
		require.NoError(t, err)
		of.registry = transport.CacheKey()

		of.names[0], err = git.ContentPreferredDigest(ctx)
		require.NoError(t, err)
		of.names[1], err = registry.ContentPreferredDigest(ctx)
		require.NoError(t, err)
		return of
	}
	a, b := made(), made()
	require.Equal(t, a.names, b.names)
	require.NotEqual(t, a.git, b.git)
	require.NotEqual(t, a.registry, b.registry)
}
