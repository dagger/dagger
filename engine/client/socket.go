package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/util/grpcutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
)

type SocketProvider struct {
	EnableHostNetworkAccess bool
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
	connURL, err := url.Parse(v[0])
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid socket url %q: %s", v[0], err)
	}

	var network, addr string
	dialer := net.Dial
	switch connURL.Scheme {
	case "unix":
		network = "unix"
		addr = connURL.Path
	case "tcp", "udp":
		network = connURL.Scheme
		addr = connURL.Host
	default:
		return status.Errorf(codes.InvalidArgument, "invalid socket url: unsupported scheme %q", connURL.Scheme)
	}

	return (&socketProxy{
		network: network,
		addr:    addr,
		dialer:  dialer,
	}).ForwardAgent(stream)
}

type socketProxy struct {
	network, addr string
	dialer        func(network, addr string) (net.Conn, error)
}

var _ sshforward.SSHServer = &socketProxy{}

func (p *socketProxy) CheckAgent(ctx context.Context, req *sshforward.CheckAgentRequest) (*sshforward.CheckAgentResponse, error) {
	return &sshforward.CheckAgentResponse{}, nil
}

func (p *socketProxy) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	conn, err := p.dialer(p.network, p.addr)
	if err != nil {
		return fmt.Errorf("dialer failed: %w", err)
	}

	// A successful stream open only means that the RPC exists. A dial
	// completes after the host has connected, even for a silent peer.
	if err := stream.SendHeader(metadata.Pairs(streams.SocketConnectedMetaKey, "true")); err != nil {
		conn.Close()
		return err
	}
	err = sshforward.Copy(context.TODO(), conn, stream, nil)
	if err != nil {
		return fmt.Errorf("copy failed: %w", err)
	}
	return nil
}

// SocketSessionProxy is a proxy of a the grpc session attachable (as opposed to the above
// socketProxy which proxies to arbitrary net.Conns). It's used for engine scale-out.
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

	if len(metadata.ValueFromIncomingContext(ctx, engine.SocketWaitForDialKey)) > 0 {
		header, err := clientStream.Header()
		if err != nil {
			return err
		}
		if len(header.Get(streams.SocketConnectedMetaKey)) > 0 {
			if err := stream.SendHeader(header); err != nil {
				return err
			}
		}
	}
	return grpcutil.ProxyStream[anypb.Any](ctx, clientStream, stream)
}
