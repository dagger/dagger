package client

import (
	"context"
	"encoding/base64"
	"net"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"github.com/dagger/dagger/engine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// ForwardSocket connects a CLI listener to a socket in the current session.
// The embedded SDK normally only has a GraphQL transport. Socket.Connect
// needs a gRPC channel with the same credentials and client scope.
func (c *Client) ForwardSocket(ctx context.Context, ln net.Listener, sock *core.Socket) error {
	if c.hostPolicy != nil {
		return c.hostPolicy.deny("listening on host ports is not allowed")
	}
	creds := streamCredentials{
		"authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(c.engineToken()+":")),
		strings.ToLower(engine.ClientMetadataMetaKey): c.httpClient.headers.Get(engine.ClientMetadataMetaKey),
	}
	cc, err := grpc.NewClient("passthrough:///dagger", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(creds),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return c.dialContextNoClientClose(ctx) }))
	if err != nil {
		return err
	}
	defer cc.Close()
	sdk, err := dagger.Connect(ctx, dagger.WithConn(streamConn{EngineConn(c), cc}))
	if err != nil {
		return err
	}
	defer sdk.Close()
	return socket.Forward(ctx, ln, sock, socket.WithClient(sdk))
}

type streamConn struct {
	DirectConn
	conn *grpc.ClientConn
}

func (c streamConn) GRPCConn() (grpc.ClientConnInterface, error) { return c.conn, nil }

type streamCredentials map[string]string

func (s streamCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return s, nil
}
func (s streamCredentials) RequireTransportSecurity() bool { return false }
