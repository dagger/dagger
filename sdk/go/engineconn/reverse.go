package engineconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"

	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// SocketRegistrar shares one reverse gRPC connection across the listeners
// of a client. Closing the returned registration releases the socket.
type SocketRegistrar interface {
	RegisterSocketListener(context.Context, string, streams.ListenerHandler) (io.Closer, error)
}

type reverseServer struct {
	streams.UnimplementedSocketServer
	streams.UnimplementedGitHTTPAuthServer
	streams.UnimplementedContainerRegistryAuthServer
	net.Conn
	serverID  string
	handlers  sync.Map
	done      chan struct{}
	closeOnce sync.Once
	accepted  bool
}

func (s *sessionStreams) reverseServer(ctx context.Context) (*reverseServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	if s.reverse != nil {
		select {
		case <-s.reverse.done:
			s.reverse = nil
		default:
		}
	}
	if s.reverse == nil {
		server, err := openReverse(ctx, s.params)
		if err != nil {
			return nil, err
		}
		s.reverse = server
		g := grpc.NewServer()
		streams.RegisterSocketServer(g, server)
		streams.RegisterGitHTTPAuthServer(g, server)
		streams.RegisterContainerRegistryAuthServer(g, server)
		go func() {
			_ = g.Serve(server)
			g.Stop()
		}()
	}
	return s.reverse, nil
}

type registration struct {
	done  chan struct{}
	close func() error
}

func (r *registration) Close() error { return r.close() }

func (s *sessionStreams) RegisterSocketListener(ctx context.Context, id string, h streams.ListenerHandler) (io.Closer, error) {
	cc, err := s.GRPCConn()
	if err != nil {
		return nil, err
	}
	server, err := s.reverseServer(ctx)
	if err != nil {
		return nil, err
	}
	if _, loaded := server.handlers.LoadOrStore(id, h); loaded {
		return nil, status.Error(codes.AlreadyExists, "socket already has a listener")
	}
	ctx, cancel := context.WithCancel(ctx)
	cleanup := func() { server.handlers.Delete(id); cancel() }
	stream, err := streams.NewSocketListenerClient(cc).Listen(ctx)
	if err == nil {
		err = stream.Send(&streams.ListenRequest{ListenerId: id, ServerId: server.serverID})
		if err == nil || errors.Is(err, io.EOF) {
			_, err = stream.Recv()
		}
	}
	if err != nil {
		cleanup()
		return nil, err
	}

	r := &registration{done: make(chan struct{})}
	r.close = sync.OnceValue(func() error {
		// The final status confirms the engine has released this socket.
		err := stream.CloseSend()
		<-r.done
		return err
	})
	go func() {
		select {
		case <-ctx.Done():
		case <-server.done:
			cancel()
		}
	}()
	go func() {
		_, _ = stream.Recv()
		cleanup()
		close(r.done)
		if closer, ok := h.(interface{ StopAccepting() }); ok {
			closer.StopAccepting()
		}
	}()
	return r, nil
}

func (s *reverseServer) handler(ctx context.Context) any {
	ids := metadata.ValueFromIncomingContext(ctx, streams.ObjectIDMetaKey)
	if len(ids) != 1 {
		return nil
	}
	handler, _ := s.handlers.Load(ids[0])
	return handler
}

func (s *reverseServer) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	if provider, ok := s.handler(ctx).(streams.GitHTTPAuthServer); ok {
		return provider.GetGitCredential(ctx, req)
	}
	return nil, status.Error(codes.Unimplemented, "listener does not serve GitHTTPAuth")
}

func (s *reverseServer) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	if provider, ok := s.handler(ctx).(streams.ContainerRegistryAuthServer); ok {
		return provider.GetRegistryCredential(ctx, req)
	}
	return nil, status.Error(codes.Unimplemented, "listener does not serve ContainerRegistryAuth")
}

func (s *reverseServer) Connect(stream streams.Socket_ConnectServer) error {
	if server, ok := s.handler(stream.Context()).(streams.SocketServer); ok {
		return server.Connect(stream)
	}
	return status.Error(codes.Unavailable, "native socket: no server")
}

// Serve the connection we opened, without opening any listening port.
func (s *reverseServer) Accept() (net.Conn, error) {
	if !s.accepted {
		s.accepted = true
		return s, nil
	}
	<-s.done
	return nil, net.ErrClosed
}
func (s *reverseServer) Addr() net.Addr { return s.LocalAddr() }
func (s *reverseServer) Close() error {
	s.closeOnce.Do(func() { close(s.done); s.Conn.Close() })
	return nil
}

func openReverse(ctx context.Context, p ConnectParams) (*reverseServer, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", p.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+streams.ServerPath, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(p.SessionToken, "")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", streams.ServerProtocol)
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	defer resp.Body.Close()
	serverID := resp.Header.Get(streams.ServerIDMetaKey)
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != streams.ServerProtocol || serverID == "" {
		conn.Close()
		return nil, fmt.Errorf("socket server upgrade: %s", resp.Status)
	}
	if _, err := conn.Write([]byte{0}); err != nil {
		conn.Close()
		return nil, err
	}
	if !stop() {
		conn.Close()
		return nil, context.Cause(ctx)
	}
	return &reverseServer{Conn: conn, serverID: serverID, done: make(chan struct{})}, nil
}
