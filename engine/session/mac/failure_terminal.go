package mac

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type failureTerminalLease struct {
	guest       *guest
	root        string
	asRoot      bool
	nestedToken string
	// Assigned once under Provider.mu, then closed by the terminal handler.
	done chan struct{}
}

func failureTerminalForLease(ctx context.Context, stream Machines_LeaseServer, g *guest, req *LeaseRequest) (*failureTerminalLease, error) {
	roots := metadata.ValueFromIncomingContext(ctx, DebugWorkspaceHeader)
	if len(roots) != 1 || !ValidContainerRoot(roots[0]) ||
		!req.GetPrivateMachine() || len(req.GetSecrets()) != 0 ||
		!g.config.AllowTerminal || !terminalPTYAvailable {
		return nil, nil
	}
	if err := stream.SetHeader(metadata.Pairs(DebugWorkspaceHeader, roots[0])); err != nil {
		return nil, err
	}
	return &failureTerminalLease{guest: g, root: roots[0], asRoot: req.GetRoot(), nestedToken: req.GetNestedSessionToken()}, nil
}

func (p *Provider) claimFailureTerminal(id, root string) (leaseSocket, chan struct{}, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	socket, ok := p.connections[id]
	if !ok || socket.debug == nil || socket.debug.root != root || socket.ctx.Err() != nil {
		return leaseSocket{}, nil, status.Error(codes.NotFound, "no failed Mac workspace for this lease")
	}
	if socket.debug.done != nil {
		return leaseSocket{}, nil, status.Error(codes.FailedPrecondition, "this Mac lease already opened its failure shell")
	}
	done := make(chan struct{})
	socket.debug.done = done
	return socket, done, nil
}

func (p *Provider) serveFailureTerminal(ctx context.Context, ids []string, req *TerminalStart, stream Interactive_TerminalServer) error {
	if len(ids) != 1 || req.WorkspaceRoot == "" || req.Workdir == "" ||
		req.Environment != "" || req.State != "" || req.Affinity != "" || len(req.Replay) != 0 || req.NestedSessionToken != "" ||
		len(req.ServiceEndpoints) != 0 || len(req.EndpointVariables) != 0 {
		return status.Error(codes.InvalidArgument, "invalid Mac failure terminal request")
	}
	socket, done, err := p.claimFailureTerminal(ids[0], req.WorkspaceRoot)
	if err != nil {
		return err
	}
	defer close(done)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(socket.ctx, cancel)
	defer stop()
	// The action launcher has already stopped its command group. Use its
	// workspace directly. The shell inherits only the originally approved
	// privilege on this disposable lease. This VM cannot be captured.
	return socket.debug.guest.serveTerminal(ctx, req, stream, socket.debug.asRoot, socket.debug.nestedToken)
}
