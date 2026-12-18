package core

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
)

// SocketConn is one live connection to a socket. Its data goes in both
// directions.
//
// Read returns io.EOF when the other side closes its write direction or the
// connection. Any other error from Read means that the connection was
// aborted: for a stdio server, the process failed.
type SocketConn interface {
	io.ReadWriteCloser
	// CloseWrite closes the write direction of the connection: the other side
	// reads EOF. The connection can still read.
	CloseWrite() error
}

// Connect opens a new connection to the socket.
func (socket *Socket) Connect(ctx context.Context) (SocketConn, error) {
	if socket == nil {
		return nil, errors.New("socket is nil")
	}
	if socket.Owner.Self() == nil {
		return socket.connectBackend(ctx)
	}

	// Start the entire service even when the client dials just one endpoint.
	// Internal listeners use the backend directly, without starting it again.
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := svcs.StartResult(ctx, socket.Owner, false)
	if err != nil {
		return nil, fmt.Errorf("start endpoint service: %w", err)
	}
	detach := func() { svcs.Detach(context.WithoutCancel(ctx), owner) }
	conn, err := socket.connectBackend(ctx)
	if err != nil {
		detach()
		return nil, err
	}

	// A sibling can exit while the selected backend is still running.
	// Close this connection without stopping other users of the backend.
	watch, cancel := context.WithCancel(context.WithoutCancel(ctx))
	bound := &endpointConn{SocketConn: conn, release: func() {
		cancel()
		detach()
	}}
	go func() {
		_ = owner.Wait(watch)
		if watch.Err() == nil {
			_ = bound.Close()
		}
	}()
	return bound, nil
}

type endpointConn struct {
	SocketConn
	release func()
	once    sync.Once
	err     error
}

func (c *endpointConn) Close() error {
	c.once.Do(func() {
		c.err = c.SocketConn.Close()
		c.release()
	})
	return c.err
}

func (socket *Socket) connectBackend(ctx context.Context) (SocketConn, error) {
	switch socket.Kind {
	case SocketKindModule:
		return socket.connectModule(ctx)
	case SocketKindShared:
		bound, err := ResolveSessionSocket(ctx, socket)
		if err != nil {
			return nil, err
		}
		if bound.SharedDial == nil {
			return nil, errors.New("shared service unavailable")
		}
		return bound.SharedDial(ctx, socket.Path)
	case SocketKindNative:
		return socket.connectNative(ctx)
	case SocketKindServiceTCP, SocketKindServiceUnix:
		return socket.connectService(ctx)
	case SocketKindStdioServer:
		return socket.connectStdioServer(ctx)
	case SocketKindServiceUDP:
		return nil, errors.New("a UDP port cannot be a stream connection: bind its service at the IP layer")
	default:
		// A socket of the client's host, through its session attachables.
		ctx, cancel := context.WithCancelCause(ctx)
		stream, err := socket.openHostStream(ctx, sshforward.Dial)
		if err != nil {
			cancel(err)
			return nil, err
		}
		return &forwardConn{stream: stream, cancel: cancel}, nil
	}
}

// connectService connects to a TCP port or a unix socket of a service. The
// service starts if it does not run, and it stays attached until the
// connection closes.
//
// For a unix socket, the injected /.init connects in the container, and its
// stdio carries the connection. The container's mounts and symlinks then
// apply as they do for any process in it.
func (socket *Socket) connectService(ctx context.Context) (SocketConn, error) {
	if socket.Service.Self() == nil {
		return nil, fmt.Errorf("socket of kind %s has no service", socket.Kind)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return nil, err
	}
	running, err := svcs.StartResult(ctx, socket.Service, false)
	if err != nil {
		return nil, fmt.Errorf("start service: %w", err)
	}
	detach := sync.OnceFunc(func() { svcs.Detach(context.WithoutCancel(ctx), running) })
	return socket.dialRunningService(ctx, running, detach)
}

func (socket *Socket) dialRunningService(ctx context.Context, running *RunningService, detach func()) (SocketConn, error) {
	if socket.Kind == SocketKindServiceUnix {
		conn, err := dialContainerUnix(ctx, running, socket.Path, detach)
		if err != nil {
			detach()
			return nil, err
		}
		return conn, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		detach()
		return nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		detach()
		return nil, err
	}
	addr := net.JoinHostPort(running.Host, strconv.Itoa(socket.Port))
	conn, err := bk.Dialer.DialContext(ctx, "tcp", addr)
	// Only explicitly declared ports run startup health checks. Retry a
	// refused image-only port here, without probing unused EXPOSE entries.
	if errors.Is(err, syscall.ECONNREFUSED) && socket.imagePort() {
		wait, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		for errors.Is(err, syscall.ECONNREFUSED) && wait.Err() == nil {
			select {
			case <-wait.Done():
			case <-time.After(portCheckInterval):
				conn, err = bk.Dialer.DialContext(wait, "tcp", addr)
			}
		}
	}
	if err != nil {
		detach()
		return nil, err
	}
	return &serviceConn{Conn: conn, detach: detach}, nil
}

func (socket *Socket) imagePort() bool {
	ctr := socket.Service.Self().Container.Self()
	if ctr == nil || slices.ContainsFunc(ctr.Ports, func(p Port) bool { return p.Protocol == NetworkProtocolTCP && p.Port == socket.Port }) {
		return false
	}
	_, ok := ctr.Config.ExposedPorts[strconv.Itoa(socket.Port)+"/tcp"]
	return ok
}

// dialContainerUnix connects to a unix socket in the container of a running
// service, through the injected /.init.
func dialContainerUnix(ctx context.Context, running *RunningService, path string, detach func()) (SocketConn, error) {
	if running.Exec == nil {
		return nil, errors.New("service has no container")
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW := io.Pipe()
	stderr := &limitedBuffer{max: 4096}
	// The helper must not stop when the request that opened the connection
	// is done; Close stops it.
	execCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	done := make(chan struct{})
	var execErr error
	go func() {
		execErr = running.Exec(execCtx, []string{"/.init"}, []string{distconsts.InitDialUnixEnv + "=" + path}, &ServiceIO{
			Stdin:  stdinR,
			Stdout: stdoutW,
			Stderr: stderr,
		})
		if execErr != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				execErr = fmt.Errorf("%s: %w", msg, execErr)
			}
		}
		// Publish the error before the reader can see EOF.
		close(done)
		stdinR.Close()
		stdoutW.Close()
	}()
	conn := &procConn{
		stdin:  stdinW,
		stdout: stdoutR,
		// A helper exit before the end frame is an abort.
		wait: func() error {
			<-done
			if execErr != nil {
				return execErr
			}
			return io.ErrUnexpectedEOF
		},
		stop: func() error {
			cancel(errors.New("connection closed"))
			<-done
			detach()
			return nil
		},
	}
	// The dial context owns the helper until it confirms the connection.
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	var ready [1]byte
	_, err = io.ReadFull(stdoutR, ready[:])
	if !stop() || ctx.Err() != nil {
		conn.Close()
		return nil, context.Cause(ctx)
	}
	if err != nil || ready[0] != distconsts.InitDialUnixReady {
		conn.Close()
		if execErr != nil {
			err = execErr
		} else if err == nil {
			err = errors.New("unexpected output")
		}
		return nil, fmt.Errorf("connect to unix socket %s (the container needs the injected init): %w", path, err)
	}
	return &unixSocketConn{procConn: conn}, nil
}

// unixSocketConn decodes the output of /.init. An explicit end frame
// lets the caller see EOF and still send bytes to the Unix server.
type unixSocketConn struct {
	*procConn
	remaining uint32
	eof       bool
}

func (c *unixSocketConn) Read(p []byte) (int, error) {
	if c.eof {
		return 0, io.EOF
	}
	if c.remaining == 0 {
		var header [4]byte
		if _, err := io.ReadFull(c.procConn, header[:]); err != nil {
			return 0, err
		}
		c.remaining = binary.BigEndian.Uint32(header[:])
		if c.remaining == 0 {
			c.eof = true
			return 0, io.EOF
		}
	}
	n, err := c.procConn.Read(p[:min(len(p), int(c.remaining))])
	c.remaining -= uint32(n)
	return n, err
}

// limitedBuffer keeps the first bytes written to it.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(len(p), room)]...)
	}
	return len(p), nil
}

func (b *limitedBuffer) Close() error { return nil }

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

type serviceConn struct {
	net.Conn
	detach func()
}

func (c *serviceConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func (c *serviceConn) Close() error {
	err := c.Conn.Close()
	c.detach()
	return err
}

// connectStdioServer starts a new process of a stdio server. The connection
// is the stdin and the stdout of the process. Its stderr goes to the logs.
func (socket *Socket) connectStdioServer(ctx context.Context) (SocketConn, error) {
	if socket.Service.Self() == nil {
		return nil, errors.New("stdio server has no service")
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return nil, err
	}
	dig, err := socket.Service.ContentPreferredDigest(ctx)
	if err != nil {
		return nil, fmt.Errorf("stdio server digest: %w", err)
	}
	// Stdin is a file: with any other reader, the runtime waits for the
	// reader to end before it reports that the process exited.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW := io.Pipe()
	// The process must not stop when the request that opened the connection
	// is done; Close stops it.
	running, release, err := svcs.StartInteractive(context.WithoutCancel(ctx), dig, socket.Service.Self(), &ServiceIO{
		Stdin:           stdinR,
		Stdout:          stdoutW,
		SkipHealthcheck: true,
	})
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		return nil, fmt.Errorf("start stdio server: %w", err)
	}
	return &procConn{
		stdin:  stdinW,
		stdout: stdoutR,
		wait: func() error {
			return running.Wait(context.Background())
		},
		stop: func() error {
			defer release()
			return running.Stop(context.Background(), true)
		},
	}, nil
}

// procConn is a connection to the stdin and the stdout of a process.
type procConn struct {
	stdin  *os.File
	stdout *io.PipeReader
	// wait returns the error of the process, after its stdout ends.
	wait func() error
	// stop stops the process, if it still runs.
	stop func() error

	closeOnce sync.Once
	closeErr  error
}

func (c *procConn) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if errors.Is(err, io.EOF) {
		// The process closed its stdout. If it failed, that is an abort.
		if waitErr := c.wait(); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

func (c *procConn) Write(p []byte) (int, error) {
	return c.stdin.Write(p)
}

// CloseWrite closes the stdin of the process.
func (c *procConn) CloseWrite() error {
	return c.stdin.Close()
}

// Close stops the process, if it still runs.
func (c *procConn) Close() error {
	c.closeOnce.Do(func() {
		c.stdin.Close()
		c.stdout.Close()
		c.closeErr = c.stop()
	})
	return c.closeErr
}

// forwardConn is a connection to a socket of a client's host, through its
// session attachables.
type forwardConn struct {
	stream sshforward.SSH_ForwardAgentClient
	cancel context.CancelCauseFunc
	buf    []byte
	eof    bool
}

func (c *forwardConn) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.eof {
			return 0, io.EOF
		}
		msg, err := c.stream.Recv()
		if err != nil {
			return 0, err
		}
		c.buf = msg.Data
		c.eof = msg.Eof
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *forwardConn) Write(p []byte) (int, error) {
	if err := c.stream.Send(&sshforward.BytesMessage{Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *forwardConn) CloseWrite() error {
	return c.stream.CloseSend()
}

func (c *forwardConn) Close() error {
	c.cancel(errors.New("socket connection closed"))
	return nil
}

// A provider RPC can end while the server is still waiting for input.
// A half-close alone does not release a service-backed connection.
func pipeProviderConn(ctx context.Context, local net.Conn, remote SocketConn) {
	conn := &endpointConn{SocketConn: remote, release: func() {}}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	PipeSocketConn(local, conn)
}

// PipeSocketConn copies data in both directions between a local connection
// and a socket connection, then closes both. Each end of data closes the
// write direction of the other side. An abort closes both at once.
func PipeSocketConn(local net.Conn, remote SocketConn) {
	defer local.Close()
	defer remote.Close()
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
