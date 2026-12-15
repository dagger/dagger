// Package socket connects native code to Dagger sockets.
//
// A socket is a target that a client can connect to: a port or a unix socket
// of a service, a stdio server, or a socket of the host. Each connection is a
// new, live stream of bytes in both directions.
//
//	sock := dag.Container().From("redis").WithExposedPort(6379).AsService().Endpoint("tcp-6379").Socket()
//	conn, err := socket.Dial(ctx, sock)
//
// A connection is a gRPC stream on the session port of the engine connection.
package socket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	dagger "dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Conn is a connection to a socket.
//
// Read returns io.EOF when the other side closes its write direction or the
// connection. Any other error from Read means that the connection was
// aborted: for a stdio server, the process failed.
//
// Deadlines apply to pending and future reads and writes. After Read
// returns EOF and CloseWrite is called, Close waits up to five seconds
// for the final status, or until the write deadline if it comes first.
type Conn interface {
	net.Conn
	// CloseWrite closes the write direction of the connection: the other side
	// reads EOF. The connection can still read.
	CloseWrite() error
}

// Option configures Dial, Forward and Listen.
type Option func(*options)

type options struct {
	client *dagger.Client
}

// WithClient connects through client, instead of the default engine
// connection. Use it when sock comes from client.
func WithClient(client *dagger.Client) Option {
	return func(o *options) { o.client = client }
}

// Dial opens a new connection to sock. Like net.Dialer.DialContext, ctx
// limits only the time to connect: once Dial returns, the connection lives
// until Close.
func Dial(ctx context.Context, sock *core.Socket, opts ...Option) (Conn, error) {
	client, id, err := resolve(ctx, sock, opts)
	if err != nil {
		return nil, err
	}
	c, err := dial(ctx, client, id)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func clientFor(ctx context.Context, opts []Option) (*dagger.Client, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if o.client != nil {
		return o.client, nil
	}
	return dagger.Default(ctx)
}

func resolve(ctx context.Context, sock *core.Socket, opts []Option) (*dagger.Client, string, error) {
	client, err := clientFor(ctx, opts)
	if err != nil {
		return nil, "", err
	}
	id, err := sock.ID(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("socket ID: %w", err)
	}
	return client, string(id), nil
}

// Forward accepts connections on ln, and connects each one to sock, until ctx
// is done or ln is closed. It closes active connections before it returns.
func Forward(ctx context.Context, ln net.Listener, sock *core.Socket, opts ...Option) error {
	client, id, err := resolve(ctx, sock, opts)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	defer active.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		local, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		active.Go(func() {
			defer local.Close()
			remote, err := dial(ctx, client, id)
			if err != nil {
				return
			}
			stop := context.AfterFunc(ctx, func() {
				local.Close()
				remote.cancel()
			})
			defer stop()
			defer remote.Close()
			pipe(local, remote)
		})
	}
}

// pipe copies data until both sides finish or one fails. The caller closes both.
func pipe(local net.Conn, remote *conn) {
	errs := make(chan error, 2)
	go func() {
		_, err := io.Copy(remote, local)
		if err == nil {
			err = remote.CloseWrite()
		}
		errs <- err
	}()
	go func() {
		_, err := io.Copy(local, remote)
		if err == nil {
			if cw, ok := local.(interface{ CloseWrite() error }); ok {
				err = cw.CloseWrite()
			} else {
				err = local.Close()
			}
		}
		errs <- err
	}()
	for range 2 {
		if err := <-errs; err != nil {
			return
		}
	}
}

func dial(ctx context.Context, client *dagger.Client, id string) (*conn, error) {
	cc, err := client.GRPCConn()
	if err != nil {
		return nil, err
	}
	// The caller's context limits the dial only. After the engine confirms
	// the connection, Close owns the lifetime of the RPC.
	connCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	rpcCtx := metadata.AppendToOutgoingContext(connCtx, streams.SocketIDMetaKey, id)
	stream, err := streams.NewSocketClient(cc).Connect(rpcCtx)
	if err == nil {
		err = waitConnected(stream)
	}
	if !stop() || ctx.Err() != nil {
		cancel()
		return nil, context.Cause(ctx)
	}
	if err != nil {
		cancel()
		return nil, socketError(err)
	}
	return newConn(connCtx, cancel, stream), nil
}

// Client and server streams differ only in how they close the write side.
type socketStream interface {
	Context() context.Context
	Send(*streams.ConnectionData) error
	Recv() (*streams.ConnectionData, error)
	CloseSend() error
}

func newConn(connCtx context.Context, cancel context.CancelFunc, stream socketStream) *conn {
	c := &conn{
		stream:        stream,
		cancel:        cancel,
		closed:        connCtx.Done(),
		msgs:          make(chan message),
		recvDone:      make(chan struct{}),
		writes:        make(chan []byte),
		sendDone:      make(chan struct{}),
		readDeadline:  newDeadline(),
		writeDeadline: newDeadline(),
	}
	go c.receive()
	go c.send()
	return c
}

func waitConnected(stream streams.Socket_ConnectClient) error {
	header, err := stream.Header()
	if err != nil {
		return err
	}
	if len(header.Get(streams.SocketConnectedMetaKey)) == 0 {
		// When the server rejects a dial before sending headers, Recv
		// returns the RPC status.
		if _, err := stream.Recv(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return errors.New("connect: engine did not confirm the socket connection")
	}
	return nil
}

type conn struct {
	stream socketStream
	cancel context.CancelFunc
	closed <-chan struct{}

	msgs     chan message
	recvDone chan struct{}
	finalErr error // set before recvDone closes
	readEOF  atomic.Bool
	readMu   sync.Mutex
	buf      []byte
	end      error

	writes      chan []byte
	sendDone    chan struct{}
	writeMu     sync.Mutex
	writeClosed atomic.Bool

	readDeadline  *deadline
	writeDeadline *deadline
}

type message struct {
	data []byte
	end  error
}

func (c *conn) receive() {
	defer close(c.recvDone)
	for {
		data, err := c.stream.Recv()
		msg := message{data: data.GetData(), end: socketError(err)}
		if data.GetCloseWrite() {
			msg.end = io.EOF
		}
		select {
		case c.msgs <- msg:
		case <-c.closed:
			return
		}
		if data.GetCloseWrite() {
			// Read has seen EOF, but the RPC stays open for writes.
			// Receive the final status so gRPC can release the stream
			// when the engine has consumed the last write.
			_, err = c.stream.Recv()
			if !errors.Is(err, io.EOF) {
				c.finalErr = socketError(err)
			}
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *conn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for len(c.buf) == 0 {
		if c.end != nil {
			if c.end == io.EOF {
				c.readEOF.Store(true)
			}
			return 0, c.end
		}
		select {
		case msg := <-c.msgs:
			c.buf, c.end = msg.data, msg.end
		case <-c.readDeadline.wait():
			return 0, os.ErrDeadlineExceeded
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// Only this goroutine calls Send and CloseSend. A deadline can interrupt
// Write while it waits to hand off the next chunk, without aborting the RPC.
func (c *conn) send() {
	defer close(c.sendDone)
	for {
		select {
		case data, ok := <-c.writes:
			if !ok {
				_ = c.stream.CloseSend()
				return
			}
			if err := c.stream.Send(&streams.ConnectionData{Data: data}); err != nil {
				// Recv reports the final RPC status to the reader.
				return
			}
		case <-c.stream.Context().Done():
			return
		}
	}
}

// maxWrite is the most data in one message. The engine accepts larger
// messages, but small ones keep memory low on each side.
const maxWrite = 64 << 10

func (c *conn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeClosed.Load() {
		return 0, io.ErrClosedPipe
	}
	var n int
	for len(p) > 0 {
		select {
		case <-c.closed:
			return n, net.ErrClosed
		case <-c.writeDeadline.wait():
			return n, os.ErrDeadlineExceeded
		default:
		}
		chunk := p[:min(len(p), maxWrite)]
		select {
		case c.writes <- bytes.Clone(chunk):
			n += len(chunk)
		case <-c.closed:
			return n, net.ErrClosed
		case <-c.sendDone:
			return n, net.ErrClosed
		case <-c.writeDeadline.wait():
			return n, os.ErrDeadlineExceeded
		}
		p = p[len(chunk):]
	}
	return n, nil
}

func (c *conn) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if !c.writeClosed.Swap(true) {
		close(c.writes)
	}
	return nil
}

// A peer that stops reading must not hold a closing connection forever.
const closeTimeout = 5 * time.Second

func (c *conn) Close() error {
	defer c.cancel()
	// Close normally aborts outstanding I/O. After both half-closes, wait
	// for the engine to consume the last write and report the RPC status.
	if !c.readEOF.Load() || !c.writeClosed.Load() {
		return nil
	}
	select {
	case <-c.recvDone:
		return c.finalErr
	default:
	}
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case <-c.recvDone:
		return c.finalErr
	case <-c.closed:
		return net.ErrClosed
	case <-c.writeDeadline.wait():
		return os.ErrDeadlineExceeded
	case <-timer.C:
		return os.ErrDeadlineExceeded
	}
}

func (c *conn) LocalAddr() net.Addr  { return addr{} }
func (c *conn) RemoteAddr() net.Addr { return addr{} }

func (c *conn) SetDeadline(t time.Time) error {
	c.readDeadline.set(t)
	c.writeDeadline.set(t)
	return nil
}

func (c *conn) SetReadDeadline(t time.Time) error {
	c.readDeadline.set(t)
	return nil
}

func (c *conn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.set(t)
	return nil
}

// deadline is a channel that closes at a time, as in net.Pipe.
type deadline struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel chan struct{}
}

func newDeadline() *deadline {
	return &deadline{cancel: make(chan struct{})}
}

// set sets the time. A zero time is no deadline.
func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil && !d.timer.Stop() {
		<-d.cancel // the timer fired: wait until it closed cancel
	}
	d.timer = nil
	closed := false
	select {
	case <-d.cancel:
		closed = true
	default:
	}
	if t.IsZero() {
		if closed {
			d.cancel = make(chan struct{})
		}
		return
	}
	if dur := time.Until(t); dur > 0 {
		if closed {
			d.cancel = make(chan struct{})
		}
		cancel := d.cancel
		d.timer = time.AfterFunc(dur, func() { close(cancel) })
		return
	}
	if !closed {
		close(d.cancel)
	}
}

// wait returns a channel that is closed when the deadline is past.
func (d *deadline) wait() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel
}

type addr struct{}

func (addr) Network() string { return "dagger" }
func (addr) String() string  { return "dagger-socket" }

// StatusError is the error status of a connection: for example, the failure
// of a stdio server process.
type StatusError struct {
	// Code is the gRPC status code.
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("socket connection aborted: %s (gRPC code %d)", e.Message, e.Code)
}

// Keep the socket API independent of gRPC status types.
func socketError(err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}
	if st, ok := status.FromError(err); ok {
		return &StatusError{Code: int(st.Code()), Message: st.Message()}
	}
	return err
}
