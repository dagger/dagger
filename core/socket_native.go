package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc"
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
	return moduleSocketOwner(ctx, m)
}

func moduleSocketOwner(ctx context.Context, m dagql.ObjectResult[*Module]) (string, error) {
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

// SocketListener is the authority to serve a session socket. Only its
// connect-only Socket may be handed to consumers.
type SocketListener struct {
	Handle dagql.SessionResourceHandle
}

func (*SocketListener) Type() *ast.Type {
	return &ast.Type{NamedType: "SocketListener", NonNull: true}
}

func (*SocketListener) TypeDescription() string {
	return "The right to serve a socket in this session. Share its socket with clients."
}

func (l *SocketListener) EncodePersistedObject(context.Context, *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return encodePersistedObjectPayload(l.Handle)
}

func (*SocketListener) DecodePersistedObject(_ context.Context, _ *dagql.PersistDecodeContext, data json.RawMessage) (dagql.Typed, error) {
	var l SocketListener
	if err := json.Unmarshal(data, &l.Handle); err != nil {
		return nil, err
	}
	return &l, nil
}

func NewSocketListener(ctx context.Context) (*SocketListener, error) {
	if listener, ok := ctx.Value(moduleSocketListenerKey{}).(*SocketListener); ok {
		return listener, nil
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := socketOwner(ctx, md)
	if err != nil {
		return nil, err
	}
	listener, _, err := bindSocketListener(ctx, sockets.NewBinding(owner))
	return listener, err
}

// Client listeners live for the session. The engine owns a module listener
// only for the duration of its Serve call, including failed starts.
func bindSocketListener(ctx context.Context, binding *sockets.Binding) (*SocketListener, func(), error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, nil, err
	}
	handle := dagql.SessionResourceHandle(hashutil.HashStrings("native-socket", rand.Text()))
	concrete := &Socket{Kind: SocketKindNative, Native: binding}
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, concrete); err != nil {
		return nil, nil, err
	}
	release := func() { cache.ReleaseSessionResource(md.SessionID, md.ClientID, handle) }
	return &SocketListener{Handle: handle}, release, nil
}

func (l *SocketListener) Socket() *Socket {
	return &Socket{Kind: SocketKindNative, Handle: l.Handle}
}

// RegisterListener claims the socket until the registration stream ends.
// Resolving the session resource first also rejects handles from other sessions.
func (l *SocketListener) RegisterListener(ctx context.Context, cc *grpc.ClientConn, id, server string) (func(sessionClosing bool), error) {
	bound, err := ResolveSessionSocket(ctx, l.Socket())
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
	stream              streams.Socket_ConnectClient
	cancel              context.CancelFunc
	buf                 []byte
	eof                 bool
	readDone, writeDone atomic.Bool
	closeOnce           sync.Once
	closeErr            error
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
			c.readDone.Store(true)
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
	c.writeDone.Store(true)
	return nil
}

// Expose each half-close immediately. Only a graceful full close waits for
// final status, so a peer can wait for EOF before closing its connection.
func (c *nativeConn) Close() error {
	c.closeOnce.Do(func() {
		defer c.cancel()
		if !c.readDone.Load() || !c.writeDone.Load() {
			return
		}
		timer := time.AfterFunc(5*time.Second, c.cancel)
		defer timer.Stop()
		_, err := c.stream.Recv()
		if !errors.Is(err, io.EOF) {
			c.closeErr = err
		}
	})
	return c.closeErr
}
