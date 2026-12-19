package server

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/shareauth"
	"github.com/stretchr/testify/require"
)

func TestServiceShareRequiresVerifiedRoot(t *testing.T) {
	sess := &daggerSession{mainClientCallerID: "cli", attachables: newSessionAttachableManager()}
	client := &clientRuntime{clientRecord: &clientRecord{clientID: "cli", daggerSession: sess}}
	_, err := client.sharingPeer()
	require.Error(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	caller := &sessionAttachableCaller{ctx: ctx}
	sess.attachables.callers["cli"] = caller
	_, err = client.sharingPeer()
	require.Error(t, err)
	caller.verifiedIdentity = "alice"
	got, err := client.sharingPeer()
	require.NoError(t, err)
	require.Same(t, caller, got)
	nested := &clientRuntime{clientRecord: &clientRecord{clientID: "nested", daggerSession: sess}}
	sess.attachables.callers["nested"] = caller
	_, err = nested.sharingPeer()
	require.Error(t, err)
	cancel()
	_, err = client.sharingPeer()
	require.Error(t, err)
}

func TestServiceShareEndpointSelection(t *testing.T) {
	eps := []core.NamedEndpoint{
		{Name: "web", Endpoint: core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindServiceTCP, Port: 80})},
		{Name: "admin", Endpoint: core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindServiceTCP, Port: 9000})},
	}
	selected, err := sharedEndpoints(eps, []string{"web"})
	require.NoError(t, err)
	require.Equal(t, eps[:1], selected)
	for _, names := range [][]string{{"unknown"}, {"web", "web"}, {"web", "unknown"}} {
		_, err = sharedEndpoints(eps, names)
		require.Error(t, err)
	}
	eps[1].Endpoint = core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindServiceUnix, Path: "/run/admin.sock"})
	_, err = sharedEndpoints(eps, nil)
	require.ErrorContains(t, err, "--only-endpoint")
	selected, err = sharedEndpoints(eps, []string{"admin"})
	require.NoError(t, err)
	require.Equal(t, eps[1:], selected)
	for _, kind := range []core.SocketKind{core.SocketKindServiceUDP, core.SocketKindShared} {
		eps[1].Endpoint = core.NewServiceEndpoint(&core.Socket{Kind: kind})
		_, err = sharedEndpoints(eps, nil)
		require.Error(t, err)
		_, err = sharedEndpoints(eps, []string{"web"})
		require.NoError(t, err)
	}
}

const testPeerID = "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func testPeerPolicy(t *testing.T) *shareauth.Policy {
	t.Helper()
	policy, err := shareauth.New(testPeerID, "web", []shareauth.Rule{{Kind: "peer", ID: testPeerID}}, nil)
	require.NoError(t, err)
	return policy
}

func TestServiceShareIsolation(t *testing.T) {
	var registry serviceShares
	key := shareKey{"alice", "web"}
	bob := &sessionAttachableCaller{verifiedIdentity: testPeerID, ctx: t.Context()}
	ctx, cancel := context.WithCancel(t.Context())
	share := &serviceShare{ctx: ctx, policy: testPeerPolicy(t)}
	closeShare, err := registry.publish(key, share)
	require.NoError(t, err)
	_, err = registry.publish(key, share)
	require.Error(t, err)
	_, err = registry.lookup(t.Context(), shareKey{"other", "web"}, bob, nil)
	require.ErrorIs(t, err, errShareUnavailable)
	for _, id := range []string{"", "eve", "alice"} {
		_, err = registry.lookup(t.Context(), key, &sessionAttachableCaller{verifiedIdentity: id, ctx: t.Context()}, nil)
		require.ErrorIs(t, err, errShareUnavailable)
	}
	grant, err := registry.lookup(t.Context(), key, bob, nil)
	require.NoError(t, err)
	cancel()
	select {
	case <-grant.done:
	default:
		t.Fatal("watch did not end with the original grant")
	}
	_, err = registry.lookup(t.Context(), key, bob, nil)
	require.ErrorIs(t, err, errShareUnavailable)
	closeShare()
	next := &core.Socket{Kind: core.SocketKindShared, SharedDial: func(context.Context, string) (core.SocketConn, error) {
		t.Error("a revoked socket reached the new service")
		return nil, errShareUnavailable
	}}
	remove, err := registry.publish(key, &serviceShare{
		ctx: t.Context(), policy: testPeerPolicy(t),
		endpoints: []core.NamedEndpoint{{Name: "web", Endpoint: core.NewServiceEndpoint(next)}},
	})
	require.NoError(t, err)
	defer remove()
	_, err = grant.dial(t.Context(), "web")
	require.ErrorIs(t, err, errShareUnavailable)
}

type testShareConn struct{ net.Conn }

func (c testShareConn) CloseWrite() error { return c.Close() }

func TestServiceShareRevokesOpenConnections(t *testing.T) {
	for _, disconnect := range []string{"owner", "recipient"} {
		t.Run(disconnect, func(t *testing.T) {
			var registry serviceShares
			key := shareKey{"alice", "preview"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			recipient, leave := context.WithCancel(t.Context())
			defer leave()
			peer := &sessionAttachableCaller{ctx: recipient, verifiedIdentity: testPeerID}
			reader, writer := net.Pipe()
			defer reader.Close()
			defer writer.Close()
			sock := &core.Socket{Kind: core.SocketKindShared, SharedDial: func(context.Context, string) (core.SocketConn, error) {
				return testShareConn{writer}, nil
			}}
			share := &serviceShare{ctx: ctx, policy: testPeerPolicy(t), endpoints: []core.NamedEndpoint{{Name: "web", Endpoint: core.NewServiceEndpoint(sock)}}}
			remove, err := registry.publish(key, share)
			require.NoError(t, err)
			grant, err := registry.lookup(t.Context(), key, peer, nil)
			require.NoError(t, err)
			_, err = grant.dial(t.Context(), "admin")
			require.ErrorIs(t, err, errShareUnavailable)
			conn, err := grant.dial(t.Context(), "web")
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, reader.SetDeadline(time.Now().Add(5*time.Second)))
			if disconnect == "owner" {
				cancel()
			} else {
				leave()
			}
			_, err = reader.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
			_, err = grant.dial(t.Context(), "web")
			require.ErrorIs(t, err, errShareUnavailable)
			remove()
		})
	}
}

func TestServiceShareImport(t *testing.T) {
	srv := &Server{}
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	defer cache.Close(context.Background())
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "bob", SessionID: "guest"})
	root := core.NewRoot(srv)
	ctx = core.ContextWithQuery(ctx, root)
	base, err := srv.getCoreSchemaBase(ctx)
	require.NoError(t, err)
	dag, err := base.Fork(ctx, root, call.View(engine.ServiceEndpointsVersion))
	require.NoError(t, err)

	grant := serviceGrant{endpoints: []core.NamedEndpoint{
		{Name: "web", Endpoint: core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindServiceTCP, Port: 80})},
		{Name: "unix", Endpoint: core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindServiceUnix, Path: "/run/app.sock"})},
	}}
	req, stop := context.WithCancel(ctx)
	imported, err := grant.attach(req, dag)
	stop()
	require.NoError(t, err)
	require.Len(t, imported.Sockets, 2)
	var id call.ID
	require.NoError(t, id.Decode(imported.ServiceID))
	svc, err := dagql.NewID[*core.Service](&id).Load(ctx, dag)
	require.NoError(t, err)
	require.Len(t, svc.Self().Endpoints, 2)
	for _, name := range []string{"web", "unix"} {
		var id call.ID
		require.NoError(t, id.Decode(imported.Sockets[name]))
		socket, err := dagql.NewID[*core.Socket](&id).Load(ctx, dag)
		require.NoError(t, err)
		require.Equal(t, core.SocketKindShared, socket.Self().Kind)
		require.Equal(t, name, socket.Self().Path)
		_, err = core.ResolveSessionSocket(ctx, socket.Self())
		require.NoError(t, err)
	}
	var unauthorized dagql.ObjectResult[*core.Service]
	err = dag.Select(ctx, dag.Root(), &unauthorized, dagql.Selector{Field: "__sharedService"})
	require.ErrorContains(t, err, "shared service unavailable")
}
