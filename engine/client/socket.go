package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/util/grpcutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type SocketProvider struct {
	EnableHostNetworkAccess bool
	Providers               sockets.HostProviders
}

func (p SocketProvider) Register(server *grpc.Server) {
	sshforward.RegisterSSHServer(server, p)
}

func (p SocketProvider) CheckAgent(ctx context.Context, req *sshforward.CheckAgentRequest) (*sshforward.CheckAgentResponse, error) {
	if !p.EnableHostNetworkAccess {
		return nil, status.Errorf(codes.PermissionDenied, "host access is disabled")
	}
	if req.ID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "id is not set")
	}
	if p.Providers[req.ID] != nil {
		return &sshforward.CheckAgentResponse{}, nil
	}
	u, err := url.Parse(req.ID)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid id: %s", err)
	}
	switch u.Scheme {
	case "unix":
		path := u.Path
		stat, err := os.Stat(path)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "socket %s not found: %s", u.Path, err)
		}
		if stat.Mode()&os.ModeSocket == 0 {
			return nil, status.Errorf(codes.InvalidArgument, "not a socket: %s", u.Path)
		}
	case "tcp", "udp":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "invalid id: unsupported scheme %s", u.Scheme)
	}
	return &sshforward.CheckAgentResponse{}, nil
}

func (p SocketProvider) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	return p.forward(stream, false)
}

func (p SocketProvider) Dial(stream sshforward.SSH_DialServer) error {
	return p.forward(stream, true)
}

func (p SocketProvider) forward(stream sshforward.SSH_ForwardAgentServer, acknowledge bool) error {
	if !p.EnableHostNetworkAccess {
		return status.Errorf(codes.PermissionDenied, "host access is disabled")
	}
	opts, ok := metadata.FromIncomingContext(stream.Context())
	if !ok {
		return status.Errorf(codes.InvalidArgument, "no metadata")
	}
	v := opts.Get(engine.SocketURLEncodedKey)
	if len(v) == 0 || v[0] == "" {
		return status.Errorf(codes.InvalidArgument, "missing socket url")
	}
	conn, err := p.dial(stream.Context(), v[0])
	if err != nil {
		return err
	}
	if acknowledge {
		if err := stream.Send(&sshforward.BytesMessage{}); err != nil {
			conn.Close()
			return err
		}
	}
	err = sshforward.Copy(stream.Context(), conn, stream, nil)
	if err != nil {
		return fmt.Errorf("copy failed: %w", err)
	}
	return nil
}

func (p SocketProvider) dial(ctx context.Context, address string) (net.Conn, error) {
	if register := p.Providers[address]; register != nil {
		return sockets.DialHostProvider(ctx, register), nil
	}
	connURL, err := url.Parse(address)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid socket url %q: %s", address, err)
	}

	var network, addr string
	switch connURL.Scheme {
	case "unix":
		network = "unix"
		addr = connURL.Path
	case "tcp", "udp":
		network = connURL.Scheme
		addr = connURL.Host
	default:
		return nil, status.Errorf(codes.InvalidArgument, "invalid socket url: unsupported scheme %q", connURL.Scheme)
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("dialer failed: %w", err)
	}
	return conn, nil
}

// SocketSessionProxy forwards socket requests to the original client during scale-out.
type SocketSessionProxy struct {
	client sshforward.SSHClient
}

func NewSocketSessionProxy(client sshforward.SSHClient) *SocketSessionProxy {
	return &SocketSessionProxy{
		client: client,
	}
}

func (p *SocketSessionProxy) Register(server *grpc.Server) {
	sshforward.RegisterSSHServer(server, p)
}

func (p *SocketSessionProxy) CheckAgent(ctx context.Context, req *sshforward.CheckAgentRequest) (*sshforward.CheckAgentResponse, error) {
	return p.client.CheckAgent(grpcutil.IncomingToOutgoingContext(ctx), req)
}

func (p *SocketSessionProxy) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(errors.New("proxy stream closed"))

	clientStream, err := p.client.ForwardAgent(grpcutil.IncomingToOutgoingContext(ctx))
	if err != nil {
		return fmt.Errorf("create client stream: %w", err)
	}

	return grpcutil.ProxyStream[sshforward.BytesMessage](ctx, clientStream, stream)
}

func (p *SocketSessionProxy) Dial(stream sshforward.SSH_DialServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	clientStream, err := p.client.Dial(grpcutil.IncomingToOutgoingContext(ctx))
	if err != nil {
		return err
	}
	return grpcutil.ProxyStream[sshforward.BytesMessage](ctx, clientStream, stream)
}
