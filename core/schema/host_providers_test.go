package schema

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestHostProvidersCurrentClient(t *testing.T) {
	srv := &hostProviderTestServer{
		currentTypeDefsTestServer: &currentTypeDefsTestServer{},
		connections:               map[string]*grpc.ClientConn{"a": newHostProviderConn(t), "b": newHostProviderConn(t), "legacy": newHostProviderConn(t, sockets.Secrets, sockets.Windows)},
	}
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	root := core.NewRoot(srv)
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	caller := func(id string) context.Context {
		metadata := &engine.ClientMetadata{SessionID: "provider-session", ClientID: id}
		lease := newLease(engine.ClientLeaseRequest, id)
		t.Cleanup(lease.Release)
		scope, err := engine.NewClientScope(metadata, lease)
		require.NoError(t, err)
		ctx, err := engine.ContextWithClientScope(t.Context(), scope)
		require.NoError(t, err)
		return core.ContextWithQuery(dagql.ContextWithCache(ctx, cache), root)
	}
	ctxA := caller("a")
	ctxB := caller("b")
	ctxB = engine.ContextWithClientMetadata(ctxB, &engine.ClientMetadata{SessionID: "provider-session", ClientID: "a"})
	ctxInert := caller("inert")
	base, err := NewCoreSchemaBase(ctxA, srv)
	require.NoError(t, err)
	dag, err := base.Fork(ctxA, root, "v1.0.0")
	require.NoError(t, err)
	srv.dag = dag

	query := func(ctx context.Context, selection, expected string) {
		t.Helper()
		result, err := dag.Query(ctx, selection, nil)
		require.NoError(t, err)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		require.JSONEq(t, expected, string(encoded))
	}
	query(ctxA, `{host {providers {endpoints}}}`, `{"host":{"providers":{"endpoints":["git-auth","mac","registry-auth","secrets","windows"]}}}`)
	query(caller("legacy"), `{host {providers {endpoints}}}`, `{"host":{"providers":{"endpoints":["git-auth","mac","registry-auth"]}}}`)
	// Even when workspace metadata names A, only B can export a host
	// provider from B's held execution scope.
	gitSocket := func(ctx context.Context) dagql.ObjectResult[*core.Socket] {
		t.Helper()
		var socket dagql.ObjectResult[*core.Socket]
		require.NoError(t, dag.Select(ctx, dag.Root(), &socket,
			dagql.Selector{Field: "host"}, dagql.Selector{Field: "providers"},
			dagql.Selector{Field: "endpointByName", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("git-auth")}}},
			dagql.Selector{Field: "socket"},
		))
		return socket
	}
	socket := gitSocket(ctxB)
	require.NotEmpty(t, socket.Self().Handle)
	require.Equal(t, socket.Self().Handle, gitSocket(ctxB).Self().Handle)
	require.NotEqual(t, socket.Self().Handle, gitSocket(ctxA).Self().Handle)
	id, err := socket.ID()
	require.NoError(t, err)
	var exposed dagql.ObjectResult[*core.Socket]
	require.NoError(t, dag.Select(ctxB, dag.Root(), &exposed,
		dagql.Selector{Field: "gitHttpAuthProvider", Args: []dagql.NamedInput{{Name: "socket", Value: dagql.NewID[*core.Socket](id)}}},
		dagql.Selector{Field: "socket"},
	))
	resolved, err := core.ResolveSessionSocket(ctxB, exposed.Self())
	require.NoError(t, err)
	require.Equal(t, "b", resolved.SourceClientID)
	require.Equal(t, sockets.ProviderURL(sockets.GitAuth), resolved.URLVal)
	_, err = dag.Query(ctxInert, `{host {providers {endpoints}}}`, nil)
	require.ErrorContains(t, err, "provider attachable is unavailable")

	_, err = dag.Query(ctxA, `{host {providers {endpointByName(name:"git-auth"){socket{id}}}}}`, nil)
	require.NoError(t, err)
	var wrong dagql.ObjectResult[*core.Socket]
	err = dag.Select(ctxB, dag.Root(), &wrong,
		dagql.Selector{Field: "containerRegistryAuthProvider", Args: []dagql.NamedInput{{Name: "socket", Value: dagql.NewID[*core.Socket](id)}}},
		dagql.Selector{Field: "socket"})
	require.ErrorContains(t, err, "dedicated registry-auth")
}

type hostProviderTestServer struct {
	*currentTypeDefsTestServer
	connections map[string]*grpc.ClientConn
}

func (s *hostProviderTestServer) SpecificClientAttachableConn(_ context.Context, id string, opts core.SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	if conn := s.connections[id]; opts.CurrentClientOnly && conn != nil {
		return conn, true, nil
	}
	return nil, false, status.Error(codes.PermissionDenied, "provider attachable is unavailable")
}

func newHostProviderConn(t *testing.T, omit ...string) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	providers := sockets.HostProviders{}
	for _, name := range hostProviderNames {
		if slices.Contains(omit, name) {
			continue
		}
		providers[sockets.ProviderURL(name)] = func(*grpc.Server) {}
	}
	engineclient.SocketProvider{EnableHostNetworkAccess: true, Providers: providers}.Register(server)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:provider",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		server.Stop()
		_ = listener.Close()
	})
	return conn
}

func TestDefaultProviderKeepsExplicitCredentials(t *testing.T) {
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{DefaultGitAuth: true, DefaultRegistryAuth: true})
	var root dagql.ObjectResult[*core.Query]
	var ctr dagql.ObjectResult[*core.Container]
	// These calls must not select a host socket. There is no client connection.
	for _, a := range []gitArgs{
		// Git tries HTTPS and SSH separately when the protocol is missing.
		{URL: "example.org/org/repo.git"},
		{URL: "git@example.org:org/repo.git"},
		{URL: "https://user@example.org/repo"},
		{URL: "https://example.org/repo", HTTPAuthToken: dagql.Opt(core.SecretID{})},
		{URL: "https://example.org/repo", HTTPAuthHeader: dagql.Opt(core.SecretID{})},
		{URL: "https://example.org/repo", HTTPAuthProvider: dagql.Opt(core.GitHTTPAuthProviderID{})},
	} {
		require.NoError(t, defaultGitAuth(ctx, root, a, nil))
	}
	explicit := dagql.Opt(core.ContainerRegistryAuthProviderID{})
	require.NoError(t, defaultPullAuth(ctx, ctr, containerFromArgs{RegistryAuthProvider: explicit}, nil))
	require.NoError(t, defaultPushAuth(ctx, ctr, containerPublishArgs{RegistryAuthProvider: explicit}, nil))
}
