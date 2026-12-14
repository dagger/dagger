package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync/atomic"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/util/hashutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func socketOwner(ctx context.Context, md *engine.ClientMetadata) (string, error) {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	m, err := q.CurrentModule(ctx)
	if errors.Is(err, ErrNoCurrentModule) {
		return "client:" + md.ClientID, nil
	}
	if err != nil {
		return "", err
	}
	if m.Self() == nil {
		return "client:" + md.ClientID, nil
	}
	scoped, err := ImplementationScopedModule(ctx, m)
	if err != nil {
		return "", err
	}
	digest, err := scoped.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	return "module:" + digest.String(), nil
}

func NewNativeSocket(ctx context.Context) (*Socket, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := socketOwner(ctx, md)
	if err != nil {
		return nil, err
	}
	handle := dagql.SessionResourceHandle(hashutil.HashStrings("native-socket", rand.Text()))
	concrete := &Socket{Kind: SocketKindNative, Native: sockets.NewBinding(owner)}
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, concrete); err != nil {
		return nil, err
	}
	return &Socket{Kind: SocketKindNative, Handle: handle}, nil
}

// RegisterListener claims the socket until the registration stream ends.
// Resolving the session resource first also rejects handles from other sessions.
func (socket *Socket) RegisterListener(ctx context.Context, cc *grpc.ClientConn, id, server string) (func(), error) {
	if socket.Kind != SocketKindNative || socket.Owner.Self() != nil {
		return nil, status.Error(codes.InvalidArgument, "only a native socket can have a listener")
	}
	bound, err := ResolveSessionSocket(ctx, socket)
	if err != nil {
		return nil, err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := socketOwner(ctx, md)
	if err != nil {
		return nil, err
	}
	return bound.Native.Register(owner, cc, id, server)
}

func (socket *Socket) connectNative(ctx context.Context) (SocketConn, error) {
	bound, err := ResolveSessionSocket(ctx, socket)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := bound.Native.Open(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	return &nativeConn{stream: stream, cancel: cancel}, nil
}

type nativeConn struct {
	stream     streams.Socket_ConnectClient
	cancel     context.CancelFunc
	buf        []byte
	eof        bool
	halfClosed atomic.Bool
}

func (c *nativeConn) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.eof {
			return 0, io.EOF
		}
		msg, err := c.stream.Recv()
		if err != nil {
			return 0, err
		}
		c.buf, c.eof = msg.Data, msg.CloseWrite
		if c.eof {
			if err := c.finishHalf(); err != nil {
				return 0, err
			}
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *nativeConn) Write(p []byte) (int, error) {
	if err := c.stream.Send(&streams.ConnectionData{Data: bytes.Clone(p)}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *nativeConn) CloseWrite() error {
	if err := c.stream.CloseSend(); err != nil {
		return err
	}
	return c.finishHalf()
}

// Once both sides have sent EOF, wait for the SDK to consume the last
// write. Otherwise Close can cancel the RPC while the data is in flight.
func (c *nativeConn) finishHalf() error {
	if !c.halfClosed.Swap(true) {
		return nil
	}
	_, err := c.stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (c *nativeConn) Close() error { c.cancel(); return nil }
