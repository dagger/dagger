package mac

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestFailureTerminalClaimsOnlyItsLiveWorkspace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const root = "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container"
	p := &Provider{connections: map[string]leaseSocket{
		"failure":  {ctx: ctx, debug: &failureTerminalLease{root: root, asRoot: true}},
		"ordinary": {ctx: ctx},
	}}
	_, _, err := p.claimFailureTerminal("ordinary", root)
	require.Equal(t, codes.NotFound, status.Code(err))
	_, _, err = p.claimFailureTerminal("failure", "/somewhere-else")
	require.Equal(t, codes.NotFound, status.Code(err))

	socket, done, err := p.claimFailureTerminal("failure", root)
	require.NoError(t, err)
	require.Equal(t, root, socket.debug.root)
	require.True(t, socket.debug.asRoot)
	require.NotNil(t, done)
	_, _, err = p.claimFailureTerminal("failure", root)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	cancel()
	_, _, err = p.claimFailureTerminal("failure", root)
	require.Equal(t, codes.NotFound, status.Code(err))
	close(done)
}

type debugCaptureStream struct {
	Machines_LeaseServer
	commit bool
}

func (s *debugCaptureStream) Recv() (*LeaseRequest, error) {
	if s.commit {
		return nil, io.EOF
	}
	s.commit = true
	return &LeaseRequest{CaptureMachine: true}, nil
}

func TestFailureTerminalPreventsMachineCapture(t *testing.T) {
	p := &Provider{connections: map[string]leaseSocket{
		"failure": {ctx: t.Context(), debug: &failureTerminalLease{done: make(chan struct{})}},
	}}
	err := p.commitMachineState(t.Context(), &debugCaptureStream{}, &guest{id: "failure"}, &LeaseRequest{}, func() error {
		t.Fatal("failure shell reached capture cleanup")
		return nil
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), err)
}

func TestFailureTerminalRunsAtOriginalPrivilege(t *testing.T) {
	g := &guest{}
	start := &TerminalStart{
		Args: []string{"/bin/zsh"}, Workdir: ".",
		WorkspaceRoot: "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container",
	}
	require.NotContains(t, g.terminalCommand(start, false, false), "sudo")
	require.Contains(t, g.terminalCommand(start, true, false), "/usr/bin/sudo")
	require.Contains(t, g.terminalCommand(start, true, false), start.WorkspaceRoot)
}
