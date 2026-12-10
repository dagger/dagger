package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/streams"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// serveStream serves the gRPC streams that a client opens on the session
// port (see engine/streams). Each one runs as a call of the client, as a
// query does.
func (srv *Server) serveStream(w http.ResponseWriter, r *http.Request, client *clientRuntime) error {
	srv.streamGRPCOnce.Do(func() {
		srv.streamGRPC = grpc.NewServer()
		streams.RegisterSocketServer(srv.streamGRPC, &socketStreamServer{srv: srv})
	})
	ctx := context.WithValue(r.Context(), streamClientKey{}, client)
	srv.streamGRPC.ServeHTTP(w, r.WithContext(ctx))
	return nil
}

type streamClientKey struct{}

type socketStreamServer struct {
	streams.UnimplementedSocketServer
	srv *Server
}

// Connect opens a connection to the socket that the request names, and
// copies data in both directions until both sides are done.
func (s *socketStreamServer) Connect(stream streams.Socket_ConnectServer) (rerr error) {
	ctx := stream.Context()
	client, ok := ctx.Value(streamClientKey{}).(*clientRuntime)
	if !ok {
		return status.Error(codes.Internal, "no client for stream")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	ids := md.Get(engine.SocketIDMetaKey)
	if len(ids) != 1 {
		return status.Errorf(codes.InvalidArgument, "need exactly one %s header", engine.SocketIDMetaKey)
	}

	ctx, span := s.srv.streamContext(ctx, client)
	if span != nil {
		defer func() {
			// EndWithCause can wrap the error; the status must stay as it is.
			spanErr := rerr
			telemetry.EndWithCause(span, &spanErr)
		}()
	}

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
	defer conn.Close()
	// The connection is open: say so in the headers, and send them now, so
	// that the client and the proxies between do not wait for the first data.
	if err := stream.SendHeader(metadata.Pairs(engine.SocketConnectedMetaKey, "true")); err != nil {
		return err
	}

	// client -> socket: the end of the client's stream closes the write
	// direction of the connection.
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		for {
			msg, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = conn.CloseWrite()
				}
				// Else the client is gone: the handler returns, which closes
				// the connection.
				return
			}
			if len(msg.Data) > 0 {
				if _, err := conn.Write(msg.Data); err != nil {
					return
				}
			}
		}
	}()

	// socket -> client.
	buf := make([]byte, 32*1024)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if sendErr := stream.Send(&streams.ConnectionData{Data: buf[:n]}); sendErr != nil {
				return sendErr
			}
		}
		if errors.Is(err, io.EOF) {
			// The socket closed its write direction. Tell the client, then
			// end the call when the client is done too.
			if err := stream.Send(&streams.ConnectionData{CloseWrite: true}); err != nil {
				return err
			}
			select {
			case <-clientDone:
			case <-ctx.Done():
			}
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Aborted, "%v", err)
		}
	}
}

// streamContext returns the context to serve a stream of client in, as
// serveQuery does for a query.
func (srv *Server) streamContext(ctx context.Context, client *clientRuntime) (context.Context, trace.Span) {
	sess := client.daggerSession
	ctx = sess.withClosingCancel(ctx)
	var span trace.Span
	if trace.SpanContextFromContext(ctx).IsValid() {
		ctx, span = sess.tracerProvider.Tracer(InstrumentationLibrary).Start(ctx, "connect socket",
			trace.WithAttributes(queryRequestSpanAttrs(ctx, client.clientMetadata)...),
		)
	}
	ctx = telemetry.WithLoggerProvider(ctx, sess.loggerProvider)
	ctx = telemetry.WithMeterProvider(ctx, client.meterProvider)
	ctx = enginetel.WithWorkloadReadings(ctx, client.workloadReadings)
	ctx = enginetel.WithWorkloadTracer(ctx, sess.workloadTracerProvider)
	ctx = enginetel.WithWorkloadUses(ctx, sess.workloadUses)
	ctx = dagql.ContextWithOperationLeaseProvider(ctx, dagql.OperationLeaseProviderFunc(func(ctx context.Context) (context.Context, func(context.Context) error, error) {
		if leaseID, ok := leases.FromContext(ctx); ok && leaseID != "" {
			return ctx, func(context.Context) error { return nil }, nil
		}
		return bkcache.WithLazyLease(ctx, srv.leaseManager, bkcache.MakeTemporary)
	}))
	ctx = core.ContextWithQuery(ctx, client.dagqlRoot)
	if client.fnCall != nil && client.fnCall.ResultScope != nil {
		ctx = dagql.WithResultScope(ctx, client.fnCall.ResultScope)
	}
	if caller := client.fnCall.CallerRecipe(); caller != "" {
		ctx = dagql.ContextWithCallerRecipe(ctx, caller)
	}
	ctx = dagql.ContextWithReadScope(ctx, client.fnCall.ReadScope())
	ctx = client.withModuleNaming(ctx)
	return ctx, span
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
