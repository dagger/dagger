package core

import (
	"context"
	"net"
	"time"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// Exercise the CLI's real host socket transport. Invalid requests verify
// dispatch without invoking a credential helper or reading any credentials.
func (ServiceSuite) TestHostProviderSockets(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dag := core.NewQuery(c)
	providers := dag.Host().Providers()
	names, err := providers.Endpoints(ctx)
	require.NoError(t, err)
	require.Contains(t, names, "git-auth")
	require.Contains(t, names, "registry-auth")
	gitSocket := dag.GitHTTPAuthProvider(providers.EndpointByName("git-auth").Socket()).Socket()
	registrySocket := dag.ContainerRegistryAuthProvider(providers.EndpointByName("registry-auth").Socket()).Socket()
	dial := func(sock *core.Socket) *grpc.ClientConn {
		_, err := sock.ID(ctx)
		require.NoError(t, err)
		conn, err := grpc.NewClient("passthrough:///host-provider",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return socket.Dial(ctx, sock, socket.WithClient(c))
			}))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	g, r := dial(gitSocket), dial(registrySocket)
	_, err = streams.NewGitHTTPAuthClient(g).GetGitCredential(ctx, &streams.GitCredentialRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	_, err = streams.NewContainerRegistryAuthClient(g).GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
	_, err = streams.NewContainerRegistryAuthClient(r).GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	_, err = streams.NewGitHTTPAuthClient(r).GetGitCredential(ctx, &streams.GitCredentialRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
}
