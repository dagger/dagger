package core

import (
	"context"
	"net"
	"path/filepath"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/session/mac"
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
	checkHostProviderSockets(ctx, t, c)
}

func (ServiceSuite) TestHostProvidersExcludeDefaults(ctx context.Context, t *testctx.T) {
	c, serve := configuredProvider(ctx, t, "mac", "git-auth", "registry-auth")
	studio := &testMacProvider{name: "studio"}
	serve(func(s *grpc.Server) {
		mac.RegisterMachinesServer(s, studio)
		streams.RegisterGitHTTPAuthServer(s, gitCredentialService{remote: "https://example.com"})
		streams.RegisterContainerRegistryAuthServer(s, defaultRegistryServer{})
	})
	checkHostProviderSockets(ctx, t, c)
	checkLocalMacSocket(ctx, t, c)
	require.Zero(t, studio.resolves.Load())
}

func (ServiceSuite) TestHostProvidersExcludeSSH(ctx context.Context, t *testctx.T) {
	// An invalid SSH target makes an accidental forward fail without dialing.
	c := connect(ctx, t, dagger.WithEnvironmentVariable("DAGGER_MAC_HOST", "invalid host"),
		dagger.WithEnvironmentVariable("DAGGER_CONFIG", filepath.Join(t.TempDir(), "config.toml")))
	checkLocalMacSocket(ctx, t, c)
}

func checkLocalMacSocket(ctx context.Context, t *testctx.T, c *dagger.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sock := core.NewQuery(c).Host().Providers().EndpointByName("mac").Socket()
	m := mac.NewMachinesClient(dialHostProvider(ctx, t, c, sock))
	// Only the local provider reads the empty machine inventory in our config.
	_, err := m.Resolve(ctx, &mac.Requirements{})
	require.ErrorContains(t, err, "no matching [[machines]]")
}

func checkHostProviderSockets(ctx context.Context, t *testctx.T, c *dagger.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dag := core.NewQuery(c)
	providers := dag.Host().Providers()
	names, err := providers.Endpoints(ctx)
	require.NoError(t, err)
	require.Contains(t, names, "git-auth")
	require.Contains(t, names, "registry-auth")
	require.Contains(t, names, "secrets")
	secretSocket := dag.SecretProvider(providers.EndpointByName("secrets").Socket()).Socket()
	secretConn := dialHostProvider(ctx, t, c, secretSocket)
	_, err = streams.NewSecretProviderClient(secretConn).GetSecret(ctx, &streams.SecretRequest{Uri: "env://PATH"})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	gitSocket := dag.GitHTTPAuthProvider(providers.EndpointByName("git-auth").Socket()).Socket()
	registrySocket := dag.ContainerRegistryAuthProvider(providers.EndpointByName("registry-auth").Socket()).Socket()
	g := dialHostProvider(ctx, t, c, gitSocket)
	r := dialHostProvider(ctx, t, c, registrySocket)
	_, err = streams.NewGitHTTPAuthClient(g).GetGitCredential(ctx, &streams.GitCredentialRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	_, err = streams.NewContainerRegistryAuthClient(g).GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
	_, err = streams.NewContainerRegistryAuthClient(r).GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	_, err = streams.NewGitHTTPAuthClient(r).GetGitCredential(ctx, &streams.GitCredentialRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
}

func dialHostProvider(ctx context.Context, t *testctx.T, c *dagger.Client, sock *core.Socket) *grpc.ClientConn {
	t.Helper()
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
