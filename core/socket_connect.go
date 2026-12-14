package core

import (
	"context"
	"errors"
	"io"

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
	// A socket of the client's host, through its session attachables.
	ctx, cancel := context.WithCancelCause(ctx)
	stream, err := socket.ForwardAgentClient(ctx)
	if err != nil {
		cancel(err)
		return nil, err
	}
	return &forwardConn{stream: stream, cancel: cancel}, nil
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
