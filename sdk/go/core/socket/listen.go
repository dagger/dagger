package socket

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Listen serves target. Each call to Accept returns a Conn.
// Close or cancel ctx to stop accepting connections. After Close returns,
// another invocation of the same module can serve the listener.
//
//	listener, err := dag.SocketListener(ctx)
//	if err != nil { return err }
//	ln, err := socket.Listen(ctx, listener)
//	if err != nil { return err }
//	go http.Serve(ln, handler)
//	sock := listener.Socket()
func Listen(ctx context.Context, target *core.SocketListener, opts ...Option) (net.Listener, error) {
	client, err := clientFor(ctx, opts)
	if err != nil {
		return nil, err
	}
	id, err := target.ID(ctx)
	if err != nil {
		return nil, fmt.Errorf("listener ID: %w", err)
	}
	accepting, cancel := context.WithCancel(ctx)
	ln := &listener{ctx: accepting, cancel: cancel, incoming: make(chan *conn)}
	reg, err := client.RegisterSocketListener(ctx, string(id), ln)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("listen: %w", err)
	}
	ln.registration = reg
	return ln, nil
}

type listener struct {
	streams.UnimplementedSocketServer
	ctx          context.Context
	cancel       context.CancelFunc
	incoming     chan *conn
	registration io.Closer
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.ctx.Done():
			return nil, net.ErrClosed
		case c := <-l.incoming:
			if c.stream.Context().Err() == nil {
				return c, nil
			}
		}
	}
}
func (l *listener) Addr() net.Addr { return addr{} }
func (l *listener) StopAccepting() { l.cancel() }
func (l *listener) Close() error   { l.cancel(); return l.registration.Close() }

type acceptedStream struct{ streams.Socket_ConnectServer }

func (s acceptedStream) CloseSend() error {
	return s.Send(&streams.ConnectionData{CloseWrite: true})
}

func (l *listener) Connect(stream streams.Socket_ConnectServer) error {
	if l.ctx.Err() != nil {
		return status.Error(codes.Unavailable, "native socket: no server")
	}
	if err := stream.SendHeader(metadata.Pairs(streams.SocketConnectedMetaKey, "true")); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	c := newConn(ctx, cancel, acceptedStream{stream})
	select {
	case l.incoming <- c:
	case <-l.ctx.Done():
		return status.Error(codes.Unavailable, "native socket: listener closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	// A net.Listener can close while previously accepted connections continue.
	<-ctx.Done()
	if err := stream.Context().Err(); err != nil {
		return err
	}
	// Close woke any blocked Write. Flush its last accepted chunk before the
	// handler returns and gRPC closes the stream.
	_ = c.CloseWrite()
	// Send uses the parent RPC context. If the peer stops reading, only
	// returning from this handler can release the blocked sender.
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case <-c.sendDone:
		return nil
	case <-stream.Context().Done():
		return stream.Context().Err()
	case <-c.writeDeadline.wait():
	case <-timer.C:
	}
	return status.Error(codes.DeadlineExceeded, "socket: timed out flushing accepted connection")
}
