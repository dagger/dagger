package server

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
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
	for _, kind := range []core.SocketKind{core.SocketKindServiceUDP, core.SocketKindShared} {
		eps[1].Endpoint = core.NewServiceEndpoint(&core.Socket{Kind: kind})
		_, err = sharedEndpoints(eps, nil)
		require.Error(t, err)
		_, err = sharedEndpoints(eps, []string{"web"})
		require.NoError(t, err)
	}
}

func TestServiceShareIsolation(t *testing.T) {
	var registry serviceShares
	key := shareKey{"alice", "web"}
	bob := &sessionAttachableCaller{verifiedIdentity: "bob", ctx: t.Context()}
	ctx, cancel := context.WithCancel(t.Context())
	share := &serviceShare{ctx: ctx, peer: "bob"}
	closeShare, err := registry.publish(key, share)
	require.NoError(t, err)
	_, err = registry.publish(key, share)
	require.Error(t, err)
	_, _, err = registry.lookup(shareKey{"other", "web"}, bob)
	require.ErrorIs(t, err, errShareUnavailable)
	for _, id := range []string{"", "eve", "alice"} {
		_, _, err = registry.lookup(key, &sessionAttachableCaller{verifiedIdentity: id, ctx: t.Context()})
		require.ErrorIs(t, err, errShareUnavailable)
	}
	_, dial, err := registry.lookup(key, bob)
	require.NoError(t, err)
	cancel()
	_, _, err = registry.lookup(key, bob)
	require.ErrorIs(t, err, errShareUnavailable)
	closeShare()
	next := &core.Socket{Kind: core.SocketKindShared, SharedDial: func(context.Context, string) (core.SocketConn, error) {
		t.Error("a revoked socket reached the new service")
		return nil, errShareUnavailable
	}}
	remove, err := registry.publish(key, &serviceShare{
		ctx: t.Context(), peer: "bob",
		endpoints: []core.NamedEndpoint{{Name: "web", Endpoint: core.NewServiceEndpoint(next)}},
	})
	require.NoError(t, err)
	defer remove()
	_, err = dial(t.Context(), "web")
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
			peer := &sessionAttachableCaller{ctx: recipient, verifiedIdentity: "bob"}
			reader, writer := net.Pipe()
			defer reader.Close()
			defer writer.Close()
			sock := &core.Socket{Kind: core.SocketKindShared, SharedDial: func(context.Context, string) (core.SocketConn, error) {
				return testShareConn{writer}, nil
			}}
			share := &serviceShare{ctx: ctx, peer: "bob", endpoints: []core.NamedEndpoint{{Name: "web", Endpoint: core.NewServiceEndpoint(sock)}}}
			remove, err := registry.publish(key, share)
			require.NoError(t, err)
			_, dial, err := registry.lookup(key, peer)
			require.NoError(t, err)
			_, err = dial(t.Context(), "admin")
			require.ErrorIs(t, err, errShareUnavailable)
			conn, err := dial(t.Context(), "web")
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
			_, err = dial(t.Context(), "web")
			require.ErrorIs(t, err, errShareUnavailable)
			remove()
		})
	}
}
