// Package sockets routes reverse gRPC calls to SDK servers on the session port.
package sockets

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"

	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Router is the session's Socket attachable and the local endpoint where
// SDKs register. Each router belongs to one Dagger client.
type Router struct {
	streams.UnimplementedSocketServer
	streams.UnimplementedGitHTTPAuthServer
	streams.UnimplementedContainerRegistryAuthServer
	// A session proxy forwards calls to the original client.
	Upstream *grpc.ClientConn
	mu       sync.Mutex
	servers  map[string]*grpc.ClientConn
}

func (r *Router) Register(s *grpc.Server) {
	streams.RegisterSocketServer(s, r)
	streams.RegisterGitHTTPAuthServer(s, r)
	streams.RegisterContainerRegistryAuthServer(s, r)
}

type serverConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (c *serverConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// The SDK opens the connection, then serves gRPC on it. A random connection ID
// routes all its listeners. No process can choose another process's ID.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet || req.Header.Get("Upgrade") != streams.ServerProtocol {
		http.Error(w, "expected socket server upgrade", http.StatusBadRequest)
		return
	}
	raw, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "socket server needs HTTP/1.1", http.StatusBadRequest)
		return
	}
	conn := &serverConn{Conn: raw, done: make(chan struct{})}
	defer conn.Close()
	stop := context.AfterFunc(req.Context(), func() { conn.Close() })
	defer stop()
	id := rand.Text()
	var once sync.Once
	cc, err := grpc.NewClient("passthrough:///sdk",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		// A quiet listener must remain usable. This connection cannot redial.
		grpc.WithIdleTimeout(0),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			var c net.Conn
			once.Do(func() { c = conn })
			if c == nil {
				return nil, net.ErrClosed
			}
			return c, nil
		}))
	if err != nil {
		return
	}
	defer cc.Close()
	r.mu.Lock()
	if r.servers == nil {
		r.servers = make(map[string]*grpc.ClientConn)
	}
	r.servers[id] = cc
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.servers, id); r.mu.Unlock() }()

	// As in ConnectSessionAttachables, wait for the SDK to consume the
	// response before starting HTTP/2 so the HTTP reader cannot buffer it.
	if _, err := fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n%s: %s\r\n\r\n", streams.ServerProtocol, streams.ServerIDMetaKey, id); err != nil || rw.Flush() != nil {
		return
	}
	// Reading through rw could also consume the first HTTP/2 frame.
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil || ack[0] != 0 {
		return
	}
	cc.Connect()
	<-conn.done
}

func (r *Router) Lookup(id string) *grpc.ClientConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.servers[id]
}

// route forwards only the routing metadata to the selected process.
func (r *Router) route(ctx context.Context) (context.Context, *grpc.ClientConn, error) {
	ids := metadata.ValueFromIncomingContext(ctx, streams.ObjectIDMetaKey)
	if len(ids) != 1 || ids[0] == "" {
		return ctx, nil, status.Error(codes.InvalidArgument, "expected a listener ID")
	}
	servers := metadata.ValueFromIncomingContext(ctx, streams.ServerIDMetaKey)
	if len(servers) != 1 || servers[0] == "" {
		return ctx, nil, status.Error(codes.InvalidArgument, "expected an SDK server ID")
	}
	cc := r.Upstream
	if cc == nil {
		cc = r.Lookup(servers[0])
	}
	if cc == nil {
		return ctx, nil, status.Error(codes.Unavailable, "native socket: no server")
	}

	return routeContext(ctx, ids[0], servers[0]), cc, nil
}

func routeContext(ctx context.Context, id, server string) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs(streams.ObjectIDMetaKey, id, streams.ServerIDMetaKey, server))
}

func (r *Router) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	ctx, cc, err := r.route(ctx)
	if err != nil {
		return nil, err
	}
	return streams.NewGitHTTPAuthClient(cc).GetGitCredential(ctx, req)
}

func (r *Router) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	ctx, cc, err := r.route(ctx)
	if err != nil {
		return nil, err
	}
	return streams.NewContainerRegistryAuthClient(cc).GetRegistryCredential(ctx, req)
}

func (r *Router) Connect(stream streams.Socket_ConnectServer) error {
	ctx, cc, err := r.route(stream.Context())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	upstream, err := open(ctx, cc)
	if err != nil {
		return err
	}
	if err := stream.SendHeader(metadata.Pairs(streams.SocketConnectedMetaKey, "true")); err != nil {
		return err
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				_ = upstream.CloseSend()
				return
			}
			if err != nil {
				cancel()
				return
			}
			if err := upstream.Send(msg); err != nil {
				return
			} // Recv reports the status.
		}
	}()
	for {
		msg, err := upstream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
}

// Open starts a call on the owning client's reverse connection.
func Open(ctx context.Context, cc *grpc.ClientConn, id, server string) (streams.Socket_ConnectClient, error) {
	return open(routeContext(ctx, id, server), cc)
}
func open(ctx context.Context, cc *grpc.ClientConn) (streams.Socket_ConnectClient, error) {
	stream, err := streams.NewSocketClient(cc).Connect(ctx)
	if err != nil {
		return nil, err
	}
	header, err := stream.Header()
	if err != nil {
		return nil, err
	}
	if len(header.Get(streams.SocketConnectedMetaKey)) == 0 {
		if _, err := stream.Recv(); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, status.Error(codes.Unavailable, "native socket: no server")
	}
	return stream, nil
}
