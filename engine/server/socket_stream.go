package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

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
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// serveStream serves the gRPC streams that a client opens on the session
// port (see engine/streams). Each one runs as a call of the client, as a
// query does.
//
// It speaks gRPC over net/http directly, not through a grpc-go server: the
// request body is then read only as fast as the socket takes the data, so
// HTTP/2 flow control holds back a fast client.
func (srv *Server) serveStream(w http.ResponseWriter, r *http.Request, client *clientRuntime) error {
	if r.ProtoMajor != 2 {
		return httpErr(errors.New("streams need HTTP/2"), http.StatusHTTPVersionNotSupported)
	}
	w.Header().Set("Content-Type", "application/grpc")
	code, err := srv.connectSocket(w, r, client)
	// The status goes in the trailers, after the data.
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", strconv.Itoa(int(code)))
	if err != nil {
		w.Header().Set(http.TrailerPrefix+"Grpc-Message", encodeGRPCMessage(err.Error()))
	}
	return nil
}

// socketConnectPath is the gRPC method that opens a connection to a socket.
const socketConnectPath = engine.StreamPathPrefix + "Socket/Connect"

// maxStreamMessage is the largest message that a client can send.
const maxStreamMessage = 16 << 20

// connectSocket opens a connection to the socket that the request names, and
// copies data in both directions until both sides are done. It returns the
// status of the call.
func (srv *Server) connectSocket(w http.ResponseWriter, r *http.Request, client *clientRuntime) (_ codes.Code, rerr error) {
	if r.URL.Path != socketConnectPath {
		return codes.Unimplemented, fmt.Errorf("unknown method %s", r.URL.Path)
	}
	id := r.Header.Get(engine.SocketIDMetaKey)
	if id == "" {
		return codes.InvalidArgument, fmt.Errorf("missing %s header", engine.SocketIDMetaKey)
	}

	ctx, span := srv.streamContext(r.Context(), client)
	if span != nil {
		defer func() {
			// EndWithCause can wrap the error, so give it a copy.
			spanErr := rerr
			telemetry.EndWithCause(span, &spanErr)
		}()
	}

	schema, err := client.servedMods.Schema(ctx)
	if err != nil {
		return codes.Internal, fmt.Errorf("get schema: %w", err)
	}
	ctx = dagql.ContextWithServer(ctx, schema)
	sock, err := loadSocket(ctx, schema, id)
	if err != nil {
		return codes.InvalidArgument, fmt.Errorf("load socket: %w", err)
	}
	conn, err := sock.Connect(ctx)
	if err != nil {
		return codes.Unavailable, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	// When the client goes away or the session closes, close the connection:
	// that ends the reads and writes below.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// The connection is open: say so in the headers, and send them now, so
	// that the client and the proxies between do not wait for the first data.
	w.Header().Set(engine.SocketConnectedMetaKey, "true")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	flush()

	// client -> socket: the end of the client's stream closes the write
	// direction of the connection. An error aborts the connection.
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		for {
			data, err := readStreamMessage(r.Body)
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = conn.CloseWrite()
				} else {
					conn.Close()
				}
				return
			}
			if len(data) > 0 {
				if _, err := conn.Write(data); err != nil {
					conn.Close()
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
			if werr := writeStreamMessage(w, &streams.ConnectionData{Data: buf[:n]}); werr != nil {
				return codes.Canceled, werr
			}
			flush()
		}
		if errors.Is(err, io.EOF) {
			// The socket closed its write direction. Tell the client, then
			// end the call when the client is done too.
			if werr := writeStreamMessage(w, &streams.ConnectionData{CloseWrite: true}); werr != nil {
				return codes.Canceled, werr
			}
			flush()
			select {
			case <-clientDone:
			case <-ctx.Done():
			}
			return codes.OK, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return codes.Canceled, context.Cause(ctx)
			}
			return codes.Aborted, err
		}
	}
}

// readStreamMessage reads the data of one ConnectionData message.
func readStreamMessage(r io.Reader) ([]byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	if header[0] != 0 {
		return nil, errors.New("compressed messages are not supported")
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxStreamMessage {
		return nil, fmt.Errorf("message of %d bytes is too large", size)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	var msg streams.ConnectionData
	if err := proto.Unmarshal(buf, &msg); err != nil {
		return nil, err
	}
	return msg.Data, nil
}

// writeStreamMessage writes one message, with its gRPC frame header.
func writeStreamMessage(w io.Writer, msg *streams.ConnectionData) error {
	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	frame := make([]byte, 5, 5+len(data))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(data)))
	_, err = w.Write(append(frame, data...))
	return err
}

// encodeGRPCMessage percent-encodes a grpc-message value, as the gRPC
// protocol asks.
func encodeGRPCMessage(msg string) string {
	var b strings.Builder
	for i := 0; i < len(msg); i++ {
		c := msg[i]
		if c >= 0x20 && c <= 0x7e && c != '%' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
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
