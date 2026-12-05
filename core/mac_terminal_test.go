package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestOpenMacFailureShellUsesHeldLease(t *testing.T) {
	client := &macFailureShellTestClient{}
	action := macexec.Action{
		Root:    "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container",
		Workdir: "build",
		Env:     map[string]string{"MODE": "debug"},
	}
	args := []string{"/bin/zsh", "-l"}
	size := &mac.TerminalSize{Rows: 24, Cols: 80}

	stream, err := openMacFailureShell(t.Context(), client, "live-lease", action, args, size)
	require.NoError(t, err)
	require.Same(t, &client.stream, stream)
	require.Equal(t, []string{"live-lease"}, client.metadata.Get(mac.DebugLeaseHeader))
	require.Len(t, client.stream.requests, 1)
	require.Equal(t, &mac.TerminalStart{
		Args: args, InitialSize: size,
		WorkspaceRoot: action.Root, Workdir: action.Workdir, Env: action.Env,
	}, client.stream.requests[0].GetStart())
}

type macFailureShellTestClient struct {
	metadata metadata.MD
	stream   macFailureShellTestStream
}

func (c *macFailureShellTestClient) Terminal(ctx context.Context, _ ...grpc.CallOption) (mac.Interactive_TerminalClient, error) {
	c.metadata, _ = metadata.FromOutgoingContext(ctx)
	return &c.stream, nil
}

type macFailureShellTestStream struct {
	mac.Interactive_TerminalClient
	requests []*mac.TerminalRequest
}

func (s *macFailureShellTestStream) Send(req *mac.TerminalRequest) error {
	s.requests = append(s.requests, req)
	return nil
}
