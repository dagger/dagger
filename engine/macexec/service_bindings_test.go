package macexec

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestApplyServiceEndpoints(t *testing.T) {
	bindings := []*mac.ServiceBinding{{
		Alias: "service", Names: []string{"service", "db.example"},
		Ports: []uint32{5432, 5433}, FrontendPorts: []uint32{60123, 60890},
	}}
	original := map[string]string{"USER": "guest"}
	action := Action{
		Env: original,
		ServiceEndpoints: map[string]ServiceEndpoint{
			"DATABASE_URL":  {Alias: "db.example", Port: 5432, Scheme: "postgres"},
			"DATABASE_HOST": {Alias: "service", Port: 5433},
		},
	}
	require.NoError(t, action.applyServiceEndpoints(bindings))
	require.Equal(t, map[string]string{
		"USER": "guest", "DATABASE_URL": "postgres://db.example:60123", "DATABASE_HOST": "service:60890",
	}, action.Env)
	require.Equal(t, map[string]string{"USER": "guest"}, original)
	for _, endpoint := range []ServiceEndpoint{{Alias: "missing", Port: 5432}, {Alias: "service", Port: 5434}} {
		action := Action{ServiceEndpoints: map[string]ServiceEndpoint{"ENDPOINT": endpoint}}
		require.Error(t, action.applyServiceEndpoints(bindings))
		require.Empty(t, action.Env)
	}
}

type terminalHandshakeTestServer struct {
	mac.UnimplementedInteractiveServer
	legacy      bool
	flushHeader bool
}

func (s terminalHandshakeTestServer) Terminal(stream mac.Interactive_TerminalServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if s.flushHeader {
		if err := stream.SendHeader(metadata.MD{}); err != nil {
			return err
		}
	}
	if s.legacy {
		return stream.Send(&mac.TerminalResponse{Message: &mac.TerminalResponse_Output{Output: []byte("prompt")}})
	}
	return status.Error(codes.Unavailable, "Mac VM did not become ready")
}

func TestNestedMacTerminalHandshake(t *testing.T) {
	for _, tc := range []struct {
		name        string
		legacy      bool
		flushHeader bool
		want        string
		code        codes.Code
	}{
		{name: "startup failure", want: "Mac VM did not become ready", code: codes.Unavailable},
		{name: "startup failure after transport headers", flushHeader: true, want: "Mac VM did not become ready", code: codes.Unavailable},
		{name: "legacy provider", legacy: true, want: "did not offer a nested terminal session", code: codes.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, timeout := context.WithTimeout(t.Context(), 3*time.Second)
			defer timeout()
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			mac.RegisterInteractiveServer(server, terminalHandshakeTestServer{legacy: tc.legacy, flushHeader: tc.flushHeader})
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()
			conn, err := grpc.NewClient("passthrough:///mac", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
			require.NoError(t, err)
			defer conn.Close()
			terminal, err := mac.NewInteractiveClient(conn).Terminal(ctx)
			require.NoError(t, err)
			require.NoError(t, terminal.Send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Start{Start: &mac.TerminalStart{}}}))
			_, err = StartNestedTerminalRelay(ctx, nil, mac.NewMachinesClient(conn), terminal)
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, tc.code, status.Code(err))
		})
	}
}

type serviceRelayTestServer struct {
	mac.UnimplementedMachinesServer
	port   uint32
	result chan error
}

func (s *serviceRelayTestServer) ServiceConnections(req *mac.ServiceConnectionsRequest, stream mac.Machines_ServiceConnectionsServer) error {
	if req.GetLease() != "lease" {
		return fmt.Errorf("unexpected lease %q", req.GetLease())
	}
	if err := stream.SendHeader(metadata.Pairs(mac.ServiceBindingHeader, "1")); err != nil {
		return err
	}
	if err := stream.Send(&mac.ServiceConnection{Id: "connection", Alias: "dockerd", Port: s.port}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (s *serviceRelayTestServer) ServiceConnect(stream mac.Machines_ServiceConnectServer) (err error) {
	defer func() { s.result <- err }()
	info, _ := metadata.FromIncomingContext(stream.Context())
	if !slices.Equal(info.Get(mac.ServiceLeaseHeader), []string{"lease"}) || !slices.Equal(info.Get(mac.ServiceConnectionHeader), []string{"connection"}) {
		return fmt.Errorf("invalid service stream headers: %v", info)
	}
	if err := stream.SendHeader(metadata.Pairs(mac.ServiceBindingHeader, "1")); err != nil {
		return err
	}
	if err := stream.Send(&mac.Bytes{Data: []byte("ping")}); err != nil {
		return err
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if string(msg.GetData()) != "pong" {
		return fmt.Errorf("unexpected service response %q", msg.GetData())
	}
	return nil
}

func TestMacServiceBindingRelay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		port     uint32
		terminal bool
	}{
		{name: "authorized", port: 2375},
		{name: "unauthorized", port: 2376},
		{name: "terminal without nesting", port: 2375, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, timeout := context.WithTimeout(t.Context(), 3*time.Second)
			defer timeout()
			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			provider := &serviceRelayTestServer{port: tc.port, result: make(chan error, 1)}
			mac.RegisterMachinesServer(server, provider)
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()
			conn, err := grpc.NewClient("passthrough:///mac", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
			require.NoError(t, err)
			defer conn.Close()
			dialed := make(chan struct{}, 1)
			ctx = WithServiceBindingDialer(ctx, func(_ context.Context, alias string, port uint32) (net.Conn, error) {
				dialed <- struct{}{}
				if alias != "dockerd" || port != 2375 {
					return nil, fmt.Errorf("unexpected service dial %q port %d", alias, port)
				}
				upstream, target := net.Pipe()
				go func() {
					defer target.Close()
					buf := make([]byte, 4)
					if _, err := io.ReadFull(target, buf); err == nil && string(buf) == "ping" {
						_, _ = io.WriteString(target, "pong")
					}
				}()
				return upstream, nil
			})
			client := mac.NewMachinesClient(conn)
			bindings := []*mac.ServiceBinding{{Alias: "dockerd", Ports: []uint32{2375}}}
			var stop func()
			if tc.terminal {
				ready := &mac.TerminalReady{NestedLease: "lease", ServiceEndpoints: []*mac.ServiceBinding{{
					Alias: "dockerd", Ports: []uint32{2375}, FrontendPorts: []uint32{45123},
				}}}
				stop, err = StartReadyTerminalRelay(ctx, cancel, client, ready, bindings, false)
			} else {
				stop, err = startServiceBindingRelay(ctx, cancel, client, "lease", bindings, 0, false)
			}
			require.NoError(t, err)
			defer stop()
			if tc.port != 2375 {
				<-ctx.Done()
				require.ErrorContains(t, context.Cause(ctx), "unauthorized Mac service destination")
				require.Empty(t, dialed)
				return
			}
			select {
			case err := <-provider.result:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(context.Cause(ctx))
			}
			require.Len(t, dialed, 1)
		})
	}
}
