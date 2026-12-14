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
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	dagger "dagger.io/dagger"
	"dagger.io/dagger/core"
	"google.golang.org/protobuf/encoding/protowire"
)

// Conn is a connection to a socket.
//
// Read returns io.EOF when the other side closes its write direction or the
// connection. Any other error from Read means that the connection was
// aborted: for a stdio server, the process failed.
//
// Deadlines apply to pending and future reads and writes.
type Conn interface {
	net.Conn
	// CloseWrite closes the write direction of the connection: the other side
	// reads EOF. The connection can still read.
	CloseWrite() error
}

// Option changes how Dial and Forward connect.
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
	return dial(ctx, client, id)
}

func resolve(ctx context.Context, sock *core.Socket, opts []Option) (*dagger.Client, string, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	client := o.client
	if client == nil {
		var err error
		client, err = dagger.Default(ctx)
		if err != nil {
			return nil, "", err
		}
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
			defer remote.Close()
			stop := context.AfterFunc(ctx, func() {
				local.Close()
				remote.Close()
			})
			defer stop()
			pipe(local, remote)
		})
	}
}

// pipe copies data until both sides finish or one fails. The caller closes both.
func pipe(local net.Conn, remote Conn) {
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

// The gRPC method that opens a connection. See engine/streams/stream.proto.
const (
	connectPath     = "/dagger.stream.v1.Socket/Connect"
	idHeader        = "dagger-socket-id"
	connectedHeader = "Dagger-Socket-Connected"
)

func dial(ctx context.Context, client *dagger.Client, id string) (rc Conn, rerr error) {
	// The connection has its own context, with the values of ctx, such as
	// the trace. ctx cancels it only until the connection is open.
	connCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer func() {
		if !stop() && rerr == nil {
			// ctx was done before the connection was handed over.
			rc.Close()
			rc, rerr = nil, context.Cause(ctx)
		}
		if rerr != nil {
			cancel(rerr)
		}
	}()
	body := &requestBody{frames: make(chan []byte), done: make(chan struct{})}
	req, err := http.NewRequestWithContext(connCtx, http.MethodPost, "http://dagger"+connectPath, body)
	if err != nil {
		cancel(err)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	req.Header.Set(idHeader, id)
	resp, err := client.DoStream(req)
	if err != nil {
		cancel(err)
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		err := fmt.Errorf("connect: HTTP status %s: %s", resp.Status, body)
		cancel(err)
		return nil, err
	}
	// A call that fails before it starts has its status in the headers.
	if err := grpcStatus(resp.Header); err != nil {
		resp.Body.Close()
		cancel(err)
		return nil, err
	}
	if resp.Header.Get(connectedHeader) == "" {
		// The engine failed to connect: the status is in the trailers.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		err := grpcStatus(resp.Trailer)
		if err == nil {
			err = errors.New("connect: no connection and no error status")
		}
		cancel(err)
		return nil, err
	}
	c := &conn{
		resp:          resp,
		body:          body,
		cancel:        cancel,
		msgs:          make(chan message),
		closed:        make(chan struct{}),
		readDeadline:  newDeadline(),
		writeDeadline: newDeadline(),
	}
	go c.receive()
	return c, nil
}

type conn struct {
	resp   *http.Response
	body   *requestBody
	cancel context.CancelCauseFunc

	// msgs carries the messages that receive reads, so that Read can stop
	// at a deadline.
	msgs      chan message
	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error

	readMu sync.Mutex
	buf    []byte
	end    error // io.EOF, or the error that aborted the connection

	writeMu     sync.Mutex
	writeClosed bool

	readDeadline  *deadline
	writeDeadline *deadline
}

type message struct {
	data []byte
	end  error
}

// receive reads the messages of the call, until the call is over or the
// other side closes its write direction.
func (c *conn) receive() {
	for {
		data, closeWrite, err := readMessage(c.resp.Body)
		msg := message{data: data}
		switch {
		case err != nil:
			if errors.Is(err, io.EOF) {
				// The call is over: its status says how.
				err = grpcStatus(c.resp.Trailer)
				if err == nil {
					err = io.EOF
				}
			}
			msg.end = err
		case closeWrite:
			msg.end = io.EOF
		}
		select {
		case c.msgs <- msg:
		case <-c.closed:
			return
		}
		if msg.end != nil {
			return
		}
	}
}

func (c *conn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for len(c.buf) == 0 {
		if c.end != nil {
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

// requestBody accepts a complete gRPC frame when the transport is ready
// to read it. A deadline can interrupt the handoff without leaving a partial
// frame on the stream. Only the HTTP transport reads pending.
type requestBody struct {
	frames  chan []byte
	pending []byte
	done    chan struct{}
	once    sync.Once
}

func (b *requestBody) Read(p []byte) (int, error) {
	if len(b.pending) == 0 {
		select {
		case frame, ok := <-b.frames:
			if !ok {
				return 0, io.EOF
			}
			b.pending = frame
		case <-b.done:
			return 0, io.ErrClosedPipe
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *requestBody) Close() error {
	b.once.Do(func() { close(b.done) })
	return nil
}

// maxWrite is the most data in one message. The engine accepts larger
// messages, but small ones keep memory low on each side.
const maxWrite = 64 << 10

func (c *conn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeClosed {
		return 0, io.ErrClosedPipe
	}
	var n int
	for len(p) > 0 {
		select {
		case <-c.writeDeadline.wait():
			return n, os.ErrDeadlineExceeded
		default:
		}
		chunk := p[:min(len(p), maxWrite)]
		msg := protowire.AppendTag(nil, 1, protowire.BytesType)
		msg = protowire.AppendBytes(msg, chunk)
		frame := make([]byte, 5, 5+len(msg))
		binary.BigEndian.PutUint32(frame[1:], uint32(len(msg)))
		frame = append(frame, msg...)
		select {
		case c.body.frames <- frame:
			n += len(chunk)
		case <-c.body.done:
			return n, io.ErrClosedPipe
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
	if !c.writeClosed {
		c.writeClosed = true
		close(c.body.frames)
	}
	return nil
}

func (c *conn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.cancel(errors.New("connection closed"))
		c.body.Close()
		c.closeErr = c.resp.Body.Close()
	})
	return c.closeErr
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

// readMessage reads one ConnectionData message from a gRPC stream.
func readMessage(r io.Reader) (data []byte, closeWrite bool, err error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, false, err
	}
	if header[0] != 0 {
		return nil, false, errors.New("compressed gRPC message not supported")
	}
	msg := make([]byte, binary.BigEndian.Uint32(header[1:]))
	if _, err := io.ReadFull(r, msg); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, false, err
	}
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return nil, false, protowire.ParseError(n)
		}
		msg = msg[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(msg)
			if n < 0 {
				return nil, false, protowire.ParseError(n)
			}
			data = v
			msg = msg[n:]
		case num == 2 && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(msg)
			if n < 0 {
				return nil, false, protowire.ParseError(n)
			}
			closeWrite = v != 0
			msg = msg[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, msg)
			if n < 0 {
				return nil, false, protowire.ParseError(n)
			}
			msg = msg[n:]
		}
	}
	return data, closeWrite, nil
}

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

// grpcStatus returns the error of a gRPC status, if any.
func grpcStatus(h http.Header) error {
	s := h.Get("Grpc-Status")
	if s == "" {
		return nil
	}
	code, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("invalid grpc-status %q", s)
	}
	if code == 0 {
		return nil
	}
	msg, err := url.PathUnescape(h.Get("Grpc-Message"))
	if err != nil {
		msg = h.Get("Grpc-Message")
	}
	return &StatusError{Code: code, Message: msg}
}
