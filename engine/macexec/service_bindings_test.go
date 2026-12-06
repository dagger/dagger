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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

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
		name string
		port uint32
	}{
		{name: "authorized", port: 2375},
		{name: "unauthorized", port: 2376},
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
			stop, err := startServiceBindingRelay(ctx, cancel, mac.NewMachinesClient(conn), "lease", []*mac.ServiceBinding{{Alias: "dockerd", Ports: []uint32{2375}}}, 0, false)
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
