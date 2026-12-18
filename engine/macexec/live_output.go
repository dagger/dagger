package macexec

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/dagger/dagger/engine/session/mac"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

type publicCallSpanKey struct{}

// WithPublicCallOrigin associates a lazy Mac action with its public API call.
func WithPublicCallOrigin(ctx context.Context, digest string, span trace.SpanContext) context.Context {
	return context.WithValue(WithCallDigest(ctx, digest), publicCallSpanKey{}, span)
}

// PublicCallSpan reports the public call span in this execution's trace.
func PublicCallSpan(ctx context.Context) trace.SpanContext {
	if span, _ := ctx.Value(publicCallSpanKey{}).(trace.SpanContext); span.TraceID() == trace.SpanContextFromContext(ctx).TraceID() {
		return span
	}
	return trace.SpanContext{}
}

type macLiveOutput struct {
	client mac.MachinesClient
	lease  string
}

type macOutputStream struct {
	name   string
	dst    io.Writer
	sent   int
	prefix []byte
}

func (live macLiveOutput) connect(ctx context.Context, channel string) (mac.Machines_ConnectClient, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, mac.LeaseHeader, live.lease, mac.OutputChannelHeader, channel)
	stream, err := live.client.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.CloseSend(); err != nil {
		return nil, err
	}
	return stream, nil
}

func (s *macOutputStream) follow(ctx context.Context, live macLiveOutput) {
	stream, err := live.connect(ctx, s.name)
	if err != nil {
		return
	}
	for {
		chunk, err := stream.Recv()
		if err != nil {
			return
		}
		n, err := s.dst.Write(chunk.GetData())
		s.sent += n
		if skip := min(n, (16<<10)-len(s.prefix)); skip > 0 {
			s.prefix = append(s.prefix, chunk.GetData()[:skip]...)
		}
		if err != nil {
			return
		}
	}
}

func followMacOutput(parent context.Context, live macLiveOutput, stdout, stderr *macOutputStream) func() {
	if live.client == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	workers.Go(func() { stdout.follow(ctx, live) })
	workers.Go(func() { stderr.follow(ctx, live) })
	return func() {
		cancel()
		workers.Wait()
	}
}

func (s *macOutputStream) finish(output string) {
	// Buildbarn's complete stdout/stderr is authoritative. Supply bytes
	// missed by an unavailable tap, a short command, or a broken connection.
	remaining := output
	if len(s.prefix) > 0 {
		if prefix := strings.Index(output, string(s.prefix)); prefix >= 0 {
			// The result SDK can prepend action details to stderr. Keep
			// those diagnostics without repeating the live file bytes.
			end := prefix + min(s.sent, len(output)-prefix)
			remaining = output[:prefix] + output[end:]
		}
	}
	for len(remaining) != 0 {
		const maxRecord = 16 << 10
		part := remaining[:min(maxRecord, len(remaining))]
		if _, err := io.WriteString(s.dst, part); err != nil {
			return
		}
		remaining = remaining[len(part):]
	}
}
