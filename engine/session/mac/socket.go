package mac

import (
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
