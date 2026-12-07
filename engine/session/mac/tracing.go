package mac

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const instrumentationLibrary = "dagger.io/engine.session.mac"

type tracingMachinesClient struct {
	MachinesClient
	InteractiveClient
	nestedMacAncestor bool
}

// NewTracingMachinesClient carries the Engine operation's trace to the client
// attachable. Session attachables do not have a gRPC tracing interceptor.
func NewTracingMachinesClient(conn *grpc.ClientConn, nestedMacAncestor bool) Client {
	return tracingMachinesClient{
		MachinesClient: NewMachinesClient(conn), InteractiveClient: NewInteractiveClient(conn),
		nestedMacAncestor: nestedMacAncestor,
	}
}

func (c tracingMachinesClient) Resolve(ctx context.Context, in *Requirements, opts ...grpc.CallOption) (*Environment, error) {
	return c.MachinesClient.Resolve(injectTrace(ctx), in, opts...)
}

func (c tracingMachinesClient) ResolveCache(ctx context.Context, in *Requirements, opts ...grpc.CallOption) (*Environment, error) {
	return c.MachinesClient.ResolveCache(injectTrace(ctx), in, opts...)
}

func (c tracingMachinesClient) PinActionState(ctx context.Context, in *ActionStatePinRequest, opts ...grpc.CallOption) (*ActionStatePinResponse, error) {
	return c.MachinesClient.PinActionState(injectTrace(ctx), in, opts...)
}

func (c tracingMachinesClient) Prepare(ctx context.Context, in *Preparation, opts ...grpc.CallOption) (*State, error) {
	return c.MachinesClient.Prepare(injectTrace(ctx), in, opts...)
}

func (c tracingMachinesClient) StageFile(ctx context.Context, opts ...grpc.CallOption) (Machines_StageFileClient, error) {
	return c.MachinesClient.StageFile(injectTrace(ctx), opts...)
}

func (c tracingMachinesClient) Lease(ctx context.Context, opts ...grpc.CallOption) (Machines_LeaseClient, error) {
	if c.nestedMacAncestor {
		ctx = metadata.AppendToOutgoingContext(ctx, NestedMacAncestorHeader, "1")
	}
	return c.MachinesClient.Lease(injectTrace(ctx), opts...)
}

func (c tracingMachinesClient) ServiceConnections(ctx context.Context, req *ServiceConnectionsRequest, opts ...grpc.CallOption) (Machines_ServiceConnectionsClient, error) {
	return c.MachinesClient.ServiceConnections(injectTrace(ctx), req, opts...)
}

func (c tracingMachinesClient) Desktop(ctx context.Context, opts ...grpc.CallOption) (Machines_DesktopClient, error) {
	return c.MachinesClient.Desktop(injectTrace(ctx), opts...)
}

func (c tracingMachinesClient) Terminal(ctx context.Context, opts ...grpc.CallOption) (Interactive_TerminalClient, error) {
	return c.InteractiveClient.Terminal(injectTrace(ctx), opts...)
}

func injectTrace(ctx context.Context) context.Context {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return ctx
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	if md == nil {
		md = metadata.MD{}
	}
	for key, value := range carrier {
		md.Set(key, value)
	}
	return metadata.NewOutgoingContext(ctx, md)
}

func (p *Provider) startRPC(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	md, _ := metadata.FromIncomingContext(ctx)
	carrier := propagation.MapCarrier{}
	propagator := propagation.TraceContext{}
	for _, field := range propagator.Fields() {
		if vals := md.Get(field); len(vals) == 1 {
			carrier.Set(field, vals[0])
		}
	}
	opts = append(opts, trace.WithSpanKind(trace.SpanKindServer))
	return p.tracer.Start(propagator.Extract(ctx, carrier), name, opts...)
}

func startSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return trace.SpanFromContext(ctx).TracerProvider().Tracer(instrumentationLibrary).Start(ctx, name, opts...)
}

// Report the status without including errors that can contain VM output.
func endSpan(span trace.Span, err *error) {
	if *err != nil {
		span.SetStatus(codes.Error, status.Code(*err).String())
	}
	span.End()
}

func machineAttributes(m machine) []attribute.KeyValue {
	provider := m.Provider
	if provider == "cua" {
		provider = "managed"
	}
	return []attribute.KeyValue{
		attribute.String("dagger.mac.provider", provider),
		attribute.String("dagger.mac.arch", m.Arch),
	}
}
