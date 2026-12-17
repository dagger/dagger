package mac

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ExecutionProvider interface {
	MachinesServer
	InteractiveServer
}

// An execution socket must not expose any session attachables or VM
// management. Desktop also needs a tunnel to the CLI's own loopback port.
type socketMachines struct{ MachinesServer }

func (socketMachines) Desktop(Machines_DesktopServer) error {
	return status.Error(codes.PermissionDenied, "Mac desktop requires the default client provider")
}

// RegisterExecutionServer exposes only VM execution and terminal access.
func RegisterExecutionServer(s *grpc.Server, provider ExecutionProvider) {
	RegisterMachinesServer(s, socketMachines{provider})
	RegisterInteractiveServer(s, provider)
}

// WithExecutionSocket selects a provider for the session's existing Mac
// provisioning route. Inventory and machine management stay with the host.
func WithExecutionSocket(host VMHostAttachable, conn *grpc.ClientConn) VMHostAttachable {
	return &executionSocket{
		remoteVMHost: &remoteVMHost{conn: conn, machines: NewMachinesClient(conn), interactive: NewInteractiveClient(conn)},
		host:         host,
	}
}

type executionSocket struct {
	*remoteVMHost
	host VMHostAttachable
}

func (p *executionSocket) Register(s *grpc.Server) {
	RegisterExecutionServer(s, p)
	RegisterManagementServer(s, p.host)
}

func (p *executionSocket) Close() error {
	return errors.Join(p.remoteVMHost.Close(), p.host.Close())
}

// Like an explicit MacProvider, a socket cannot establish equivalence
// with the built-in provider's cached environments.
func (p *executionSocket) Resolve(ctx context.Context, req *Requirements) (*Environment, error) {
	env, err := p.remoteVMHost.Resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	env.Revision = ""
	return env, nil
}

func (*executionSocket) ResolveCache(context.Context, *Requirements) (*Environment, error) {
	return nil, status.Error(codes.Unimplemented, "socket providers have no shared cache")
}
