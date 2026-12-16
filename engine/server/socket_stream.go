package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Keep the session's stream methods separate from the engine control API.
// grpc-go v1.86 and later bounds ServeHTTP's read-ahead when Recv stalls.
func (srv *Server) serveStream(w http.ResponseWriter, r *http.Request) {
	srv.streamGRPCOnce.Do(func() {
		srv.streamGRPC = grpc.NewServer(grpc.MaxRecvMsgSize(16 << 20))
		server := &socketServer{srv: srv}
		streams.RegisterSocketServer(srv.streamGRPC, server)
		streams.RegisterSocketListenerServer(srv.streamGRPC, server)
	})
	srv.streamGRPC.ServeHTTP(w, r)
}

type socketServer struct {
	streams.UnimplementedSocketServer
	streams.UnimplementedSocketListenerServer
	srv *Server
}

// Listen runs on the authenticated client-to-engine transport. The listener
// can be a later invocation of the same module as the creator.
func (s *socketServer) Listen(stream streams.SocketListener_ListenServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if req.ListenerId == "" || req.ServerId == "" {
		return status.Error(codes.InvalidArgument, "expected listener and server IDs")
	}
	ctx := stream.Context()
	client, err := s.srv.executableClientFromContext(ctx)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	ctx, listener, err := resolveStreamTarget[*core.SocketListener](ctx, s.srv, client, req.ListenerId)
	if err != nil {
		return err
	}
	// In a nested exec the engine owns the SDK connection. Otherwise the
	// registering client's session routes calls to the selected SDK process.
	cc := client.nativeServers.Lookup(req.ServerId)
	if cc == nil {
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cc, _, err = s.srv.SpecificClientAttachableConn(wait, client.clientID, core.SpecificClientAttachableConnOpts{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "reverse session: %v", err)
		}
	}
	release, err := listener.RegisterListener(ctx, cc, req.ListenerId, req.ServerId)
	if err != nil {
		return err
	}
	// Session shutdown can close the registration stream before the
	// service manager has called Stop. Check at release time.
	defer func() { release(client.daggerSession.closingCtx.Err() != nil) }()
	if err := stream.Send(&streams.Listening{}); err != nil {
		return err
	}
	_, err = stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return status.Error(codes.InvalidArgument, "one listener per registration")
}

func (s *socketServer) Connect(stream streams.Socket_ConnectServer) (rerr error) {
	ctx := stream.Context()
	ids := metadata.ValueFromIncomingContext(ctx, streams.ObjectIDMetaKey)
	if len(ids) != 1 || ids[0] == "" {
		return status.Errorf(codes.InvalidArgument, "expected one %s header", streams.ObjectIDMetaKey)
	}
	client, err := s.srv.executableClientFromContext(ctx)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if trace.SpanContextFromContext(ctx).IsValid() {
		var span trace.Span
		ctx, span = client.daggerSession.tracerProvider.Tracer(InstrumentationLibrary).Start(ctx, "connect socket",
			trace.WithAttributes(queryRequestSpanAttrs(ctx, client.clientMetadata)...),
		)
		defer func() {
			// EndWithCause can wrap the error. Preserve the RPC status.
			spanErr := rerr
			telemetry.EndWithCause(span, &spanErr)
		}()
	}

	ctx, sock, err := resolveStreamTarget[*core.Socket](ctx, s.srv, client, ids[0])
	if err != nil {
		return err
	}
	conn, err := sock.Connect(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "connect: %v", err)
	}
	return serveSocketConn(stream, conn)
}

func serveSocketConn(stream streams.Socket_ConnectServer, conn core.SocketConn) (rerr error) {
	defer func() {
		if err := conn.Close(); rerr == nil {
			rerr = err
		}
	}()
	ctx := stream.Context()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// Dial must return even when both peers wait for the other to write first.
	if err := stream.SendHeader(metadata.Pairs(streams.SocketConnectedMetaKey, "true")); err != nil {
		return err
	}

	// A slow socket blocks Recv and lets gRPC apply flow control.
	clientDone := make(chan error, 1)
	go func() {
		err := writeToSocket(stream, conn)
		clientDone <- err
		if err != nil {
			_ = conn.Close()
		}
	}()

	buf := make([]byte, 32*1024)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			// gRPC may retain the message after Send returns.
			if sendErr := stream.Send(&streams.ConnectionData{Data: bytes.Clone(buf[:n])}); sendErr != nil {
				return sendErr
			}
		}
		if errors.Is(err, io.EOF) {
			// The socket can still receive data after its last write.
			if err := stream.Send(&streams.ConnectionData{CloseWrite: true}); err != nil {
				return err
			}
			select {
			case err := <-clientDone:
				return err
			case <-ctx.Done():
				return status.FromContextError(ctx.Err()).Err()
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			select {
			case clientErr := <-clientDone:
				if clientErr != nil {
					return clientErr
				}
			default:
			}
			return status.Error(codes.Aborted, err.Error())
		}
	}
}

func writeToSocket(stream streams.Socket_ConnectServer, conn core.SocketConn) error {
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if err := conn.CloseWrite(); err != nil {
				return status.Error(codes.Aborted, err.Error())
			}
			return nil
		}
		if err != nil {
			return err
		}
		if len(msg.Data) > 0 {
			if _, err := conn.Write(msg.Data); err != nil {
				return status.Error(codes.Aborted, err.Error())
			}
		}
	}
}

// Use the authenticated client's schema for both RPCs. Check the ID type
// before loading and the actual object type before granting access.
func resolveStreamTarget[T dagql.Typed](ctx context.Context, srv *Server, client *clientRuntime, encoded string) (context.Context, T, error) {
	var zero T
	var id call.ID
	if err := id.Decode(encoded); err != nil {
		return ctx, zero, status.Errorf(codes.InvalidArgument, "decode ID: %v", err)
	}
	want := zero.Type().NamedType
	if typ := id.Type().NamedType(); typ != want {
		return ctx, zero, status.Errorf(codes.InvalidArgument, "expected %s ID, got %s", want, typ)
	}
	ctx = srv.clientRequestContext(ctx, client)
	schema, err := client.servedMods.Schema(ctx)
	if err != nil {
		return ctx, zero, status.Errorf(codes.Internal, "get schema: %v", err)
	}
	ctx = dagql.ContextWithServer(ctx, schema)
	res, err := schema.Load(ctx, &id)
	if err != nil {
		return ctx, zero, status.Errorf(codes.InvalidArgument, "load %s: %v", want, err)
	}
	target, ok := dagql.UnwrapAs[T](res)
	if !ok {
		return ctx, zero, status.Errorf(codes.InvalidArgument, "expected %s, got %T", want, res)
	}
	return ctx, target, nil
}
