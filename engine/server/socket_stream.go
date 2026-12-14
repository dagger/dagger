package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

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
		streams.RegisterSocketServer(srv.streamGRPC, &socketServer{srv: srv})
	})
	srv.streamGRPC.ServeHTTP(w, r)
}

type socketServer struct {
	streams.UnimplementedSocketServer
	srv *Server
}

func (s *socketServer) Connect(stream streams.Socket_ConnectServer) (rerr error) {
	ctx := stream.Context()
	ids := metadata.ValueFromIncomingContext(ctx, streams.SocketIDMetaKey)
	if len(ids) != 1 || ids[0] == "" {
		return status.Errorf(codes.InvalidArgument, "expected one %s header", streams.SocketIDMetaKey)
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

	ctx = s.srv.clientRequestContext(ctx, client)
	schema, err := client.servedMods.Schema(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "get schema: %v", err)
	}
	ctx = dagql.ContextWithServer(ctx, schema)
	sock, err := loadSocket(ctx, schema, ids[0])
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "load socket: %v", err)
	}
	conn, err := sock.Connect(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "connect: %v", err)
	}
	return serveSocketConn(stream, conn)
}

func serveSocketConn(stream streams.Socket_ConnectServer, conn core.SocketConn) error {
	defer conn.Close()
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

// loadSocket loads a Socket from its encoded ID, with the schema that the
// client is served.
func loadSocket(ctx context.Context, schema *dagql.Server, encodedID string) (*core.Socket, error) {
	var id call.ID
	if err := id.Decode(encodedID); err != nil {
		return nil, fmt.Errorf("decode ID: %w", err)
	}
	if typ := id.Type().NamedType(); typ != "Socket" {
		return nil, fmt.Errorf("ID is a %s, not a Socket", typ)
	}
	res, err := schema.Load(ctx, &id)
	if err != nil {
		return nil, err
	}
	sock, ok := dagql.UnwrapAs[*core.Socket](res)
	if !ok {
		return nil, fmt.Errorf("ID is a %T, not a Socket", res)
	}
	return sock, nil
}
